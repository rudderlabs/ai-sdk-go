package rudderstackai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"weak"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/rudderlabs/ai-sdk-go/internal/mcpbridge"
)

// The MCP engine builds library-neutral events shared by every adapter.

const (
	capabilityTool            = "request_capability" // Deprecated: use FeedbackRequests.
	feedbackTool              = "submit_feedback"
	feedbackTitle             = "Send feedback"
	feedbackReply             = "Sent to the server owner. Tell the user it was sent; nobody replies."
	feedbackDesc              = "Send feedback about this server's tools to its owner. Call it when the user asks you to send feedback, when no tool can do what the user asked, or when a tool failed, returned a wrong result or has a misleading description. Do not report a retry that worked, an error that went away or your own mistake. Send one call per problem. The owner may read it; nobody replies."
	feedbackCaptureDesc       = " Describe the problem in your own words; do not paste customer data, payloads, credentials or personal data."
	feedbackCategoryDesc      = "What the feedback is about. bug_report: a tool fails or returns a wrong result. feature_request: no tool does what the user needs. documentation_issue: a tool's description, argument help or docs are unclear or wrong. access_issue: authentication or permissions stop a tool from working. performance_issue: a tool is too slow or times out. positive_feedback: what worked well. other: none of these."
	feedbackMaxLength         = 2000
	feedbackReadOnlyHint      = false
	feedbackDestructiveHint   = false
	feedbackIdempotentHint    = false
	methodDiscover            = "server/discover"
	requestContext            = "request_context"
	protocol2026              = "2026-07-28"
	legacyProtocol            = "2025-11-25"
	capabilityReply           = "Recorded for the server owner. No tool here can do this yet; tell the user."
	capabilityDesc            = "Call this when no available tool can do what the user needs. It records the missing capability for the server's owner and performs no action."
	capabilityTitle           = "Request a missing capability"
	capabilityReadOnlyHint    = false
	capabilityDestructiveHint = false
	capabilityIdempotentHint  = false
	capabilityOpenWorldHint   = false

	// Limits.MaxMapEntries bounds each per-server-name map; maxServers the server names;
	// maxTemplates the resource templates per name. The least recently set entries go first.
	maxServers   = 1_000
	maxTemplates = 1_000
)

var feedbackCategories = []string{"bug_report", "feature_request", "documentation_issue", "access_issue", "performance_issue", "positive_feedback", "other"}

var sentiments = []string{"negative", "neutral", "positive"}

// owned are the properties the integration sets; a declared tool rule cannot override them.
var owned = map[string]bool{
	"sample_rate":    true,
	"mcp_session_id": true, "mcp_session_id_source": true, "server_name": true, "server_version": true, "account_id": true, "client_name": true,
	"client_version": true, "protocol_version": true, "interaction_id": true, "trace_id": true,
	"oauth_client_id": true, "auth_method": true,
	"tool_name": true, "tool_status": true,
}

func init() {
	mcpbridge.ErrorType = errorType
	mcpbridge.CallerModel = callerModel
	mcpbridge.CleanClient = cleanClient
	mcpbridge.Wrap = func(name, version string, opts any) (mcpbridge.Server, error) {
		o, _ := opts.(Options)
		n, err := normalizeOptions(o)
		if err != nil {
			return nil, err
		}
		n.resolveName(name, version)
		w := &wrapped{}
		w.opts.Store(n)
		return w, nil
	}
}

// wrapped is one wrapped server instance. Its counters, windows and caches belong to its server
// name, shared with every instance of that name in the process.
type wrapped struct {
	opts    atomic.Pointer[options]
	tools   func() []mcpbridge.Tool
	prompts func() []string
}

func (w *wrapped) name() string { return w.opts.Load().name }

// state is the process-wide state of this server's name.
func (w *wrapped) state() *serverState { return stateFor(w.name()) }

// Rewrap replaces the instance's options and keeps its state.
func (w *wrapped) Rewrap(opts any) error {
	o, _ := opts.(Options)
	n, err := normalizeOptions(o)
	if err != nil {
		return err
	}
	old := w.opts.Load()
	n.resolveName(old.reflectedName, old.rawVersion)
	w.opts.Store(n)
	return nil
}

// serverState is what the process remembers about one server name: resources its responses
// taught the integration, and its clients' windows and counters. Every map is bounded.
type serverState struct {
	sync.Mutex
	resources               *boundedMap[string]
	templates               *boundedMap[func(string) bool]
	clientSeen              *boundedMap[time.Time]
	inactivity              *boundedMap[inactivitySession]
	clients                 *keyedBoundedMap[rememberedClientKey, rememberedClient]
	scopes                  *boundedMap[*scopeState]
	retries                 *boundedMap[int]
	inputRequired           *boundedMap[pendingInput]
	sharedInput             *boundedMap[time.Time] // when calls last waited under one inputRequired key at once
	suppressInputNamesUntil time.Time
	expiries                *boundedMap[*time.Timer]
}

// inactivityWindow is the gap that ends a derived inactivity session.
const inactivityWindow = 30 * time.Minute

type inactivitySession struct {
	id   string
	last time.Time
}

// inactivitySessionID is the minted ID for key, replaced when the key's last request is a
// window or more old (spec/fixtures/mcp-derived-session-v0.1.json).
func (st *serverState) inactivitySessionID(key string, now time.Time) string {
	st.Lock()
	s, ok := st.inactivity.get(key)
	if !ok || now.Sub(s.last) >= inactivityWindow {
		s.id = mintID()
	}
	if now.After(s.last) {
		s.last = now
	}
	notice := st.inactivity.setSilent(key, s)
	st.Unlock()
	deliverMapNotices([]func(){notice})
	return s.id
}

// sessionID is the mcp_session_id to send and its source: the transport's, the client's
// header, else one derived from the conversation ID or inactivity.
func (st *serverState) sessionID(issued, header, clientName string, meta map[string]any, id Identity, now time.Time) (string, string) {
	if sessionID := reportedSessionID(issued, header); sessionID != "" {
		if capID(issued) == "" {
			return sessionID, "client_header"
		}
		return sessionID, "transport"
	}
	if capID(issued) != "" || strings.TrimSpace(header) != "" {
		return "", ""
	}
	if sessionID := conversationSessionID(clientName, meta); sessionID != "" {
		return sessionID, "client_conversation"
	}
	// A blank value is absent; a present one keys raw and uncapped.
	user, anonymous, oauthClient := id.stateUserID, id.stateAnonymousID, id.stateOAuthClientID
	if blank(user) {
		user = ""
	}
	if blank(anonymous) {
		anonymous = ""
	}
	if blank(oauthClient) {
		oauthClient = ""
	}
	if user == "" && anonymous == "" && oauthClient == "" {
		return "", ""
	}
	key := callerStateKey(id.stateAccountID, user, anonymous, clientName, oauthClient)
	return st.inactivitySessionID(key, now), "inactivity"
}

type scopeState struct {
	calls int
	last  time.Time
}

type rememberedClient struct {
	name, version string
	until         time.Time
	sequence      uint64
}

// The enclosing serverState supplies the server part of this composite key.
type rememberedClientKey struct {
	accountID     string
	oauthClientID string
	userID        string
}

func clientKey(id Identity) rememberedClientKey {
	user := id.stateUserID
	if user == "" {
		user = id.stateAnonymousID
	}
	return rememberedClientKey{accountID: id.stateAccountID, oauthClientID: id.OAuthClientID, userID: user}
}

var requestSequence atomic.Uint64

// pendingInputTTL bounds how long an input_required leg waits for its retry; an older one is
// treated as absent.
const pendingInputTTL = time.Hour

type pendingInput struct {
	start     time.Time
	requestID string
	// position is the input_required leg's call_index and ms_since_previous_call, which the
	// retry that completes the call takes over: the leg sends no event, so it leaves no gap.
	position map[string]any
	// scope is the counter scope the leg counted in; position is reused only in the same one.
	scope string
	// requestedFields are kept instead of the schema, so the retry sends them.
	requestedFields *pendingInputFields
}

type pendingInputFields struct {
	ready chan struct{}
	names []string
}

func newServerState() *serverState {
	maxEntries := cfg().limits.MaxMapEntries
	st := &serverState{
		resources:     newBoundedMap[string](maxEntries),
		templates:     newBoundedMap[func(string) bool](maxTemplates),
		clientSeen:    newBoundedMap[time.Time](maxEntries),
		inactivity:    newBoundedMap[inactivitySession](maxEntries),
		clients:       newKeyedBoundedMap[rememberedClientKey, rememberedClient](maxEntries),
		scopes:        newBoundedMap[*scopeState](maxEntries),
		retries:       newBoundedMap[int](maxEntries),
		inputRequired: newBoundedMap[pendingInput](maxEntries),
		sharedInput:   newBoundedMap[time.Time](maxEntries),
		expiries:      newBoundedMap[*time.Timer](maxEntries),
	}
	st.expiries.evicted = func(t *time.Timer) { t.Stop() }
	return st
}

// servers is the process-wide state by server name.
var servers = struct {
	sync.Mutex
	m                       *boundedMap[*serverState]
	suppressInputNamesUntil atomic.Pointer[time.Time]
}{m: newBoundedMap[*serverState](maxServers)}

func stateFor(name string) *serverState {
	var notice func()
	defer func() {
		if notice != nil {
			notice()
		}
	}()
	servers.Lock()
	defer servers.Unlock()
	st, ok := servers.m.get(name)
	if !ok {
		st = newServerState()
	}
	if notice = servers.m.setSilent(name, st); notice != nil {
		until := time.Now().Add(pendingInputTTL)
		servers.suppressInputNamesUntil.Store(&until)
	}
	return st
}

func serverInputNamesSuppressed(now time.Time) bool {
	until := servers.suppressInputNamesUntil.Load()
	return until != nil && now.Before(*until)
}

// weakMap maps objects to values without keeping the objects alive.
type weakMap[K, V any] struct {
	mu sync.Mutex
	m  map[weak.Pointer[K]]V
}

func (w *weakMap[K, V]) get(k *K) (V, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	v, ok := w.m[weak.Make(k)]
	return v, ok
}

// update sets k's value to f of its current one.
func (w *weakMap[K, V]) update(k *K, f func(V, bool) V) V {
	wp := weak.Make(k)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m == nil {
		w.m = map[weak.Pointer[K]]V{}
	}
	v, ok := w.m[wp]
	if !ok {
		runtime.AddCleanup(k, func(wp weak.Pointer[K]) {
			w.mu.Lock()
			defer w.mu.Unlock()
			delete(w.m, wp)
		}, wp)
	}
	v = f(v, ok)
	w.m[wp] = v
	return v
}

func (w *weakMap[K, V]) size() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.m)
}

// reqCtx is everything known about one request, for the events it causes.
type reqCtx struct {
	interaction *Interaction
	w           *wrapped
	st          *serverState
	opts        *options
	base        map[string]any
	who         who
	identity    Identity
	requestID   string
	// scopeParts are the raw ["session"|"interaction"|"connection", id]; nil when there is none.
	// scope is their caller-scoped state key.
	scopeParts []string
	// counterParts are scopeParts, else the derived session: only counters use the derived one,
	// so a retry after the session rolled still finds its pending input.
	counterParts      []string
	scope             string
	toolName          string
	rawToolName       string
	registeredTools   []mcpbridge.Tool
	registeredPrompts []string
	client            *mcpbridge.Client
	initializeClient  *mcpbridge.Client
	received          time.Time
	captureAnswers    bool
	sequence          uint64
	http              bool
	meta              map[string]any
	callerModel       map[string]any
	start             time.Time
	completed         time.Time
	wireResultSize    int
	tool              *toolState
	// responses, rawID and held send a failed request's events once its final response is
	// written, with error_message from that response.
	responses *mcpbridge.Responses
	rawID     any
	held      *heldEvents
}

// toolState is one tools/call between its start and its end.
type toolState struct {
	schema     map[string]any
	registered bool
	args       map[string]any
	props      map[string]any
	answered   bool
	skip       bool
}

type reqCtxKey struct{}

func clientFromMeta(v any) *mcpbridge.Client {
	m, ok := toJSONValue(v).(map[string]any)
	if !ok {
		return nil
	}
	return &mcpbridge.Client{Name: str(m["name"]), Title: str(m["title"]), Version: str(m["version"])}
}

// knownClient reports a checked client with a name or version: one with neither is skipped.
func knownClient(client *mcpbridge.Client) bool {
	return client != nil && (client.Name != "" || client.Version != "")
}

func (w *wrapped) Begin(r mcpbridge.Request) mcpbridge.Call { return w.begin(r) }

func (w *wrapped) begin(r mcpbridge.Request) *reqCtx {
	received := time.Now()
	opts := w.opts.Load()
	var captureInputAnswers bool
	if r.CaptureInputAnswers != nil {
		captureInputAnswers = *r.CaptureInputAnswers
	} else {
		captureInputAnswers = opts.capture().Fallback
	}
	sequence := requestSequence.Add(1)
	// Before any app callback (Identify, ClientInfo, ClientInfoFallback) can change _meta.
	conversationMeta := maps.Clone(r.Meta)
	caller := r.CallerModel
	if !r.CallerModelRead {
		caller = callerModel(r.Meta)
	}
	tok, _ := r.Token.(*auth.TokenInfo)
	id := opts.identity(r.Ctx, tok)
	st := stateFor(opts.name)
	if r.ClientFor != nil {
		var version string
		r.Client, version = r.ClientFor(id.stateAccountID, id.stateUserID, id.stateAnonymousID)
		// Keep the HTTP header fallback when this caller has no negotiated version.
		if version != "" {
			r.ProtocolVersion = version
		}
	}
	// Each source is checked once (r.Client and remembered clients when stored).
	metaClient := cleanClient(clientFromMeta(r.Meta[metaClientInfo]))
	initializeClient := cleanClient(r.InitializeClient)
	requestClient := metaClient
	if initializeClient != nil {
		requestClient = initializeClient
	}
	client := initializeClient
	if !knownClient(client) {
		client = metaClient
	}
	if !knownClient(client) {
		client = r.Client
	}
	if !knownClient(client) && opts.ClientInfo != nil {
		var name, version string
		if callback("Options.ClientInfo", func() error { name, version = opts.ClientInfo(r.Ctx, tok); return nil }) {
			client = cleanClient(&mcpbridge.Client{Name: name, Version: version})
		}
	}
	// Remembered details enrich request events only; client-seen keeps its existing sources.
	seenClient := client
	// A blank initialize resolves afresh; remembered clients enrich later requests only.
	if !knownClient(client) && !r.Initialize {
		if key := clientKey(id); key != (rememberedClientKey{}) {
			st.Lock()
			// Keep expired entries' sequence until eviction so stale initializes cannot revive them.
			if remembered, ok := st.clients.get(key); ok {
				if remembered.until.After(time.Now()) {
					client = &mcpbridge.Client{Name: remembered.name, Version: remembered.version}
				}
			}
			st.Unlock()
		}
	}
	if !knownClient(client) && opts.ClientInfoFallback != nil {
		var name, version string
		if callback("Options.ClientInfoFallback", func() error { name, version = opts.ClientInfoFallback(r.Ctx, tok); return nil }) {
			client = cleanClient(&mcpbridge.Client{Name: name, Version: version})
			// Like ClientInfo, the fallback supplies client-seen as well as request events.
			seenClient = client
		}
	}
	if !knownClient(client) && r.HTTP {
		// The raw header never becomes an event property.
		if uaClient := cleanClient(clientFromUserAgent(r.UserAgent)); uaClient != nil {
			client = uaClient
			seenClient = client
		}
	}
	// Like Node, client-seen keeps the request's title while resolving name/version.
	if requestClient != nil {
		seen := mcpbridge.Client{Title: requestClient.Title}
		if seenClient != nil {
			seen.Name, seen.Version = seenClient.Name, seenClient.Version
		}
		seenClient = &seen
	}
	interactionID, traceID := joinIDs(r.Meta)
	base := map[string]any{}
	name := ""
	if client != nil {
		name = client.Name
	}
	sessionID, sessionSource := st.sessionID(r.IssuedSessionID, r.ClientSessionID, name, conversationMeta, id, received)
	derivedSession := sessionSource == "client_conversation" || sessionSource == "inactivity"
	put(base, "mcp_session_id", sessionID)
	put(base, "mcp_session_id_source", sessionSource)
	base["server_name"] = opts.name
	put(base, "server_version", opts.version)
	put(base, "account_id", id.AccountID)
	put(base, "oauth_client_id", id.OAuthClientID)
	put(base, "auth_method", id.AuthMethod)
	if client != nil {
		put(base, "client_name", client.Name)
		put(base, "client_version", client.Version)
	}
	version := str(r.Meta[metaProtocolVersion])
	if version == "" {
		version = r.ProtocolVersion
	}
	put(base, "protocol_version", protocolVersion(version))
	base["interaction_id"] = interactionID
	if interactionID == "" {
		base["interaction_id"] = mintID()
	}
	put(base, "trace_id", traceID)
	rc := &reqCtx{interaction: FromContext(r.Ctx),
		w: w, st: st, opts: opts, base: base, who: who{id.UserID, id.AnonymousID}, identity: id,
		client: seenClient, requestID: safeRequestID(r.RequestID), rawID: r.RequestID, responses: r.Responses, http: r.HTTP, meta: map[string]any{}, start: time.Now(),
		initializeClient: initializeClient, received: received, captureAnswers: captureInputAnswers, sequence: sequence, registeredTools: r.RegisteredTools, registeredPrompts: r.RegisteredPrompts,
	}
	rc.callerModel = caller
	// A copy: the SDK may remove the protocol keys from _meta while it handles the request.
	for _, k := range []string{metaProtocolVersion, metaClientInfo, metaClientCapabilities} {
		if v, ok := r.Meta[k]; ok {
			rc.meta[k] = v
		}
	}
	// Raw values: a capped or trimmed key would merge callers that differ only past the cap. An
	// interaction ID that failed the check scopes nothing, as if absent.
	switch {
	case r.SessionID != "":
		rc.scopeParts = []string{"session", r.SessionID}
	case interactionID != "":
		rc.scopeParts = []string{"interaction", str(r.Meta[metaInteractionID])}
	case r.Connection != "":
		rc.scopeParts = []string{"connection", r.Connection}
	}
	rc.counterParts = rc.scopeParts
	if rc.counterParts == nil && derivedSession {
		rc.counterParts = []string{"derived", sessionID}
	}
	if rc.counterParts != nil {
		rc.scope = rc.counterKey(rc.counterParts...)
	}
	return rc
}

func (rc *reqCtx) CallerKey(parts ...string) string {
	return callerStateKey(rc.identity.stateAccountID, rc.identity.stateUserID, rc.identity.stateAnonymousID, parts...)
}

// counterKey is CallerKey for counters. A derived session ignores a blank user or anonymous ID,
// as the session key does, so callers that differ only by a blank one share counters.
func (rc *reqCtx) counterKey(parts ...string) string {
	if rc.scopeParts != nil {
		return rc.CallerKey(parts...)
	}
	id := rc.identity
	user, anonymous := id.stateUserID, id.stateAnonymousID
	if blank(user) {
		user = ""
	}
	if blank(anonymous) {
		anonymous = ""
	}
	return callerStateKey(id.stateAccountID, user, anonymous, parts...)
}

func (rc *reqCtx) Started()          { rc.start = time.Now() }
func (rc *reqCtx) ToolName() string  { return rc.toolName }
func (rc *reqCtx) RequestID() string { return rc.requestID }

// Succeeded reports a successful request: a 2026-07-28 request that carries the client's
// details reports the client, a server/discover only when the server serves the version it
// asks for (otherwise the client falls back to initialize).
func (rc *reqCtx) Succeeded(method string, discoverVersions []string) {
	if method == "initialize" {
		return
	}
	_, hasVersion := rc.meta[metaProtocolVersion]
	_, hasClient := rc.meta[metaClientInfo]
	if !hasVersion && !hasClient {
		return
	}
	if method == methodDiscover && !slices.Contains(discoverVersions, str(rc.meta[metaProtocolVersion])) {
		return
	}
	rc.clientSeen(rc.client, capabilityNames(rc.meta[metaClientCapabilities]))
}

func (rc *reqCtx) Initialized(client *mcpbridge.Client, capabilities any, version string) {
	var notices []func()
	defer func() { deliverMapNotices(notices) }()
	if knownClient(rc.initializeClient) {
		client = rc.initializeClient
	} else {
		client = cleanClient(client)
	}
	put(rc.base, "protocol_version", protocolVersion(version))
	if rc.client == nil {
		rc.client = client
	}
	if knownClient(client) {
		if key := clientKey(rc.identity); key != (rememberedClientKey{}) {
			rc.st.Lock()
			previous, ok := rc.st.clients.get(key)
			if !ok || rc.sequence > previous.sequence {
				notices = append(notices, rc.st.clients.setSilent(key, rememberedClient{
					name: client.Name, version: client.Version, until: rc.received.Add(rc.opts.ClientSeenWindow), sequence: rc.sequence,
				}))
			}
			rc.st.Unlock()
		}
	}

	rc.clientSeen(rc.client, capabilityNames(capabilities))
}

func (rc *reqCtx) clientSeen(client *mcpbridge.Client, caps []string) {
	var notices []func()
	defer func() { deliverMapNotices(notices) }()
	var name, title, version string
	if client != nil { // checked already
		name, title, version = client.Name, client.Title, client.Version
	}
	key := callerStateKey(rc.identity.stateAccountID, rc.identity.stateUserID, rc.identity.stateAnonymousID, name, rc.identity.OAuthClientID)
	now := time.Now()
	rc.st.Lock()
	until, seen := rc.st.clientSeen.get(key)
	if seen && until.After(now) {
		rc.st.Unlock()
		return
	}
	notices = append(notices, rc.st.clientSeen.setSilent(key, now.Add(rc.opts.ClientSeenWindow)))
	rc.st.Unlock()
	p := map[string]any{}
	put(p, "mcp_session_id", str(rc.base["mcp_session_id"]))
	put(p, "mcp_session_id_source", str(rc.base["mcp_session_id_source"]))
	p["server_name"] = rc.opts.name
	put(p, "server_version", rc.opts.version)
	put(p, "client_name", name)
	put(p, "client_title", title)
	put(p, "client_version", version)
	if caps != nil {
		p["client_capabilities"] = caps
	}
	put(p, "protocol_version", str(rc.base["protocol_version"]))
	transport := rc.opts.Transport
	if rc.http {
		transport = TransportStreamableHTTP
	}
	put(p, "transport", transport)
	put(p, "auth_method", rc.identity.AuthMethod)
	put(p, "oauth_client_id", rc.identity.OAuthClientID)
	if rc.identity.TokenScopes != nil {
		p["token_scopes"] = rc.identity.TokenScopes
	}
	put(p, "country", rc.identity.Country)
	put(p, "account_id", rc.identity.AccountID)
	emit(rc.opts.Analytics, "mcp_client_seen", rc.who, p)
}

func (rc *reqCtx) ToolCall(name string, args map[string]json.RawMessage, progress bool, answers []mcpbridge.Answer, requestState string) (strip, capability bool) {
	opts := rc.opts
	t := &toolState{props: map[string]any{}}
	rc.tool = t
	rc.rawToolName = name
	rc.toolName = "unknown"
	// Resolved from the server's current registry only, never from lists clients saw.
	nativeCap, nativeFeedback := false, false
	for _, tool := range rc.registeredTools {
		if tool.Name == feedbackTool {
			nativeFeedback = true
		}
		if tool.Name == capabilityTool {
			nativeCap = true
		}
		if tool.Name == name && !t.registered {
			t.schema, t.registered = tool.Schema, true
		}
	}
	if t.registered {
		rc.toolName = name
	}
	// A call without a tool name fails at the server; it is not reported.
	t.skip = name == ""
	props, _ := t.schema["properties"].(map[string]any)
	_, nativeContext := props[requestContext]
	if (name == capabilityTool && opts.capabilities != nil && !nativeCap) ||
		(name == feedbackTool && opts.feedbackCapabilities != nil && !nativeFeedback) {
		return false, true
	}
	if args != nil {
		if reported, ok := args[requestContext]; ok && opts.RequestContext.Enabled && !nativeContext {
			strip = true
			var v any
			_ = json.Unmarshal(reported, &v)
			for k, val := range rc.reportedContext(v) {
				t.props[k] = val
			}
		}
		t.args = map[string]any{}
		keys := make([]string, 0, len(args))
		for k, val := range args {
			if strip && k == requestContext {
				continue
			}
			var x any
			_ = json.Unmarshal(val, &x)
			t.args[k] = x
			keys = append(keys, k)
		}
		t.props["argument_keys"] = registeredArgumentNames(t.schema, keys)
	}
	t.props["progress_requested"] = progress
	maps.Copy(t.props, rc.callerModel)
	notices := rc.recordToolCallPosition(answers, requestState)
	defer deliverMapNotices(notices)
	if t.registered && !t.skip && opts.ResolveToolName != nil {
		resolveArgs := deepCopyJSON(t.args).(map[string]any)
		var resolved string
		if callback("Options.ResolveToolName", func() error { resolved = opts.ResolveToolName(name, resolveArgs); return nil }) {
			if v := resolvedToolName(resolved); v != "" {
				t.props["resolved_tool_name"] = v
			}
		}
	}
	return strip, false
}

func (rc *reqCtx) recordToolCallPosition(answers []mcpbridge.Answer, requestState string) []func() {
	t := rc.tool
	t.answered = len(answers) > 0
	var position map[string]any
	if t.answered {
		position = rc.inputResponses(answers, requestState)
	}
	if rc.scope == "" || t.skip {
		return nil
	}
	if position != nil {
		for k, v := range position {
			t.props[k] = v
		}
		return nil
	}
	start := time.Now()
	rc.st.Lock()
	defer rc.st.Unlock()
	s, ok := rc.st.scopes.get(rc.scope)
	if !ok {
		s = &scopeState{}
	}
	t.props["call_index"] = s.calls
	s.calls++
	if !s.last.IsZero() {
		t.props["ms_since_previous_call"] = max(0, start.Sub(s.last).Milliseconds())
	}
	s.last = start
	var notices []func()
	if !t.answered {
		key := rc.counterKey(append(slices.Clone(rc.counterParts), argumentsHash(rc.rawToolName, t.args))...)
		n, _ := rc.st.retries.get(key)
		t.props["retry_count"] = n
		notices = append(notices, rc.st.retries.setSilent(key, n+1))
	}
	return append(notices, rc.st.scopes.setSilent(rc.scope, s))
}

func (rc *reqCtx) reportedContext(v any) map[string]any {
	opts := rc.opts
	out := map[string]any{}
	m, ok := v.(map[string]any)
	if !ok {
		return out
	}
	if intent := strings.TrimSpace(str(m["intent"])); opts.intents != nil && intent != "" {
		if slices.Contains(opts.intents, intent) {
			out["intent"] = intent
		} else {
			out["intent"] = "other"
		}
	}
	if s := str(m["user_sentiment"]); opts.userSentiment && slices.Contains(sentiments, s) {
		out["user_sentiment"] = s
	}
	if reason, ok := m["call_reason"].(string); ok && opts.capture().CallReason {
		if text := opts.maskedText(reason, maxTextLength); text != "" {
			out["call_reason"] = text
		}
	}
	return out
}

// maskedText is call_reason, capability_detail or feedback_text as sent: trimmed, masked and cut
// to limit code points; "" when masking fails or leaves a built-in pattern, before or after the cut.
func (o *options) maskedText(text string, limit int) string {
	text = trimJS(text)
	if overMaskCap(text) {
		return ""
	}
	masked, ok := o.mask(text)
	if !ok || masked == "" || masked == redactionTimedOut {
		return ""
	}
	// DisableRedaction turns masking off, not this check (spec/fixtures/mcp-agent-text-v0.1.json).
	if hasSensitive(masked) {
		return ""
	}
	return cutUnexposed(masked, limit)
}

// trimJS trims as JS String.prototype.trim does: BOM included, NEL (U+0085) excluded.
func trimJS(text string) string {
	return strings.TrimFunc(text, func(r rune) bool {
		return r == '\ufeff' || (r != '\u0085' && unicode.IsSpace(r))
	})
}

// overMaskCap: text over the masking cap is withheld without scanning, with redaction on or off.
func overMaskCap(text string) bool {
	return len(text) > maxMaskedCodePoints && utf8.RuneCountInString(text) > maxMaskedCodePoints
}

// cutUnexposed cuts masked text to limit code points; "" when the cut leaves a built-in pattern
// that the removed text had kept from matching (`... 415-555-0100-9` cut to `... 415-555-0100`).
func cutUnexposed(masked string, limit int) string {
	cut := capText(masked, limit)
	if len(cut) < len(masked) && hasSensitive(cut) {
		return ""
	}
	return cut
}

func (rc *reqCtx) Capability(args map[string]json.RawMessage) string {
	capability := "other"
	var c string
	_ = json.Unmarshal(args["capability"], &c)
	c = strings.TrimSpace(c)
	if c != "" && slices.Contains(rc.opts.capabilities, c) {
		capability = c
	}
	p := map[string]any{}
	for k, v := range rc.base {
		p[k] = v
	}
	p["capability"] = capability
	var detail string
	if json.Unmarshal(args["detail"], &detail) == nil && capability == "other" && rc.opts.capture().FeedbackText {
		if text := rc.opts.maskedText(detail, maxTextLength); text != "" {
			p["capability_detail"] = text
		}
	}
	emit(rc.opts.Analytics, "mcp_capability_requested", rc.who, p)
	return capabilityReply
}

// Feedback validates a submit_feedback call before sending any event.
func (rc *reqCtx) Feedback(args map[string]json.RawMessage) (string, bool) {
	feedback := rc.opts.capture().FeedbackText
	values := map[string]string{}
	keys := make([]string, 0, len(args))
	for key := range args {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key != "category" && key != "tool_name" && key != "capability" && (key != "feedback" || !feedback) {
			return "Remove unknown arguments; use only the fields in the tool schema.", true
		}
		var value string
		if !strings.HasPrefix(strings.TrimSpace(string(args[key])), `"`) || json.Unmarshal(args[key], &value) != nil {
			return "Use a string for " + key + ".", true
		}
		values[key] = value
	}
	category := values["category"]
	if !slices.Contains(feedbackCategories, category) {
		return "Choose a category from the tool schema.", true
	}
	if name, given := values["tool_name"]; given {
		listed := slices.ContainsFunc(rc.registeredTools, func(t mcpbridge.Tool) bool { return t.Name == name })
		listed = listed || (name == feedbackTool && rc.opts.feedbackCapabilities != nil) || (name == capabilityTool && rc.opts.capabilities != nil)
		if !listed {
			return "Use a tool_name from tools/list, or leave it out.", true
		}
	}
	if _, given := values["capability"]; given && category != "feature_request" {
		return "Use capability only with feature_request.", true
	}
	if feedback {
		text := values["feedback"]
		if !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsGraphic(r) && !unicode.IsSpace(r) }) {
			return "Provide non-empty feedback in plain text.", true
		}
		if utf8.RuneCountInString(text) > feedbackMaxLength {
			return "Limit feedback to 2000 characters.", true
		}
	}
	p := maps.Clone(rc.base)
	p["feedback_category"] = category
	if name, given := values["tool_name"]; given {
		p["feedback_tool_name"] = name
	}
	if capability, given := values["capability"]; given {
		capability = strings.TrimSpace(capability)
		if !slices.Contains(rc.opts.feedbackCapabilities, capability) {
			capability = "other"
		}
		p["capability"] = capability
	}
	if feedback {
		if text := rc.opts.maskedText(values["feedback"], feedbackMaxLength); text != "" {
			p["feedback_text"] = text
		}
	}
	emit(rc.opts.Analytics, "mcp_feedback_submitted", rc.who, p)
	return feedbackReply, false
}

// ResourceName is the registered name or URI template of a resource URI, never the URI.
func (rc *reqCtx) ResourceName(uri string) string {
	rc.st.Lock()
	defer rc.st.Unlock()
	found := ""
	rc.st.templates.each(func(template string, matches func(string) bool) bool {
		if matches(uri) {
			found = template
			return false
		}
		return true
	})
	if found != "" {
		return capID(found)
	}
	if name, _ := rc.st.resources.get(uri); name != "" {
		return name
	}
	return "unknown"
}

// PromptName is the registered prompt name, else "unknown"; a missing name stays empty.
func (rc *reqCtx) PromptName(name string) string {
	switch {
	case name == "":
		return ""
	case slices.Contains(rc.registeredPrompts, name):
		return name
	}
	return "unknown"
}

// RememberResources records resource names by URI from a resources/list.
func (w *wrapped) RememberResources(byURI map[string]string) {
	var notices []func()
	defer func() { deliverMapNotices(notices) }()
	st := w.state()
	st.Lock()
	defer st.Unlock()
	for uri, name := range byURI {
		if uri != "" && name != "" {
			notices = append(notices, st.resources.setSilent(uri, capID(name)))
		}
	}
}

// RememberTemplates records URI templates from a resources/templates/list.
func (w *wrapped) RememberTemplates(templates []string) {
	var notices []func()
	defer func() { deliverMapNotices(notices) }()
	st := w.state()
	st.Lock()
	defer st.Unlock()
	for _, t := range templates {
		if _, ok := st.templates.get(t); t == "" || ok {
			continue
		}
		notices = append(notices, st.templates.setSilent(t, templateMatcher(t).MatchString))
	}
}

func (rc *reqCtx) ToolDone(o mcpbridge.Outcome) {
	if rc.tool == nil || rc.tool.skip {
		return
	}
	rc.completed = time.Now()
	if rc.scope != "" {
		rc.st.Lock()
		if scope, ok := rc.st.scopes.get(rc.scope); ok {
			scope.last = rc.completed
		}
		rc.st.Unlock()
	}
	if rc.responses != nil && o.Result != nil && (!o.InputRequired || o.WireInputKeys) {
		h := &heldEvents{props: map[string]any{}, tool: true, sent: make(chan struct{}), current: rc.currentOptions}
		// Publish before Await: a concurrent close can release the callback immediately.
		rc.held = h
		if rc.responses.AwaitWrite(rc.rawID, func(response map[string]any, failed bool) {
			// The held events go out even if mapping the response fails; a failed write gives
			// them no error_message.
			delivered := response
			if failed {
				delivered = nil
			}
			defer h.flush(delivered)
			safely(func() { rc.toolWritten(o, response, failed) })
		}) {
			return
		}
		rc.held = nil
		// The observer is closed or cannot match this id: capture as without an observer.
	}
	rc.toolDone(o)
}

// toolWritten records a tools/call once its response is written. A response that is not seen
// (close, timeout, reused id) is captured as without an observer; a failed write captures no
// result content. Either way the outcome follows the handler's result, as before.
func (rc *reqCtx) toolWritten(o mcpbridge.Outcome, response map[string]any, failed bool) {
	if response == nil {
		rc.toolDone(o)
		return
	}
	var original any
	if result, present := response["result"]; present {
		rc.wireResultSize, _ = strconv.Atoi(fmt.Sprint(response["_result_size"]))
		// An oversized message keeps no body: the handler's result gives the rule inputs.
		if response["_content_omitted"] != true {
			original = o.Result
			o.Result = result
			o.InputRequired = false
		}
	} else if e, ok := response["error"].(map[string]any); ok {
		o.Result = nil
		code, _ := strconv.Atoi(fmt.Sprint(e["code"]))
		o.ErrorType = mcpWireErrorType(code)
	}
	rc.toolDoneSeed(o, original, failed)
}

func (rc *reqCtx) toolDone(o mcpbridge.Outcome) { rc.toolDoneSeed(o, nil, false) }

// declaredRule is the declared event rule for this tools/call, if any.
func (rc *reqCtx) declaredRule() (ToolEventRule, bool) {
	if rc.tool == nil || !rc.tool.registered {
		return ToolEventRule{}, false
	}
	rule, ok := rc.opts.rules[rc.rawToolName]
	return rule, ok
}

// toolDoneSeed records the outcome. original is the handler's result when o.Result is the written
// one; failed leaves result content uncaptured.
func (rc *reqCtx) toolDoneSeed(o mcpbridge.Outcome, original any, failed bool) {
	if rc.interaction != nil {
		leave := rc.interaction.enterCallback(false)
		defer leave()
	}
	t := rc.tool
	if t == nil || t.skip {
		return
	}
	extra := map[string]any{}
	status := "success"
	var result map[string]any
	var resultContent captureReport
	var source any
	switch {
	case o.Cancelled:
		status = "error"
		extra["error_type"] = "cancelled"
		extra["time_to_cancel_ms"] = rc.completed.Sub(rc.start).Milliseconds()
	case o.ErrorType != "":
		status = "error"
		extra["error_type"] = o.ErrorType
	case o.InputRequired:
		responses := rc.responses
		if o.WireInputKeys {
			// The write was not observed with a usable body, so only keep correlation.
			responses = nil
		}
		rc.inputRequired(o.InputKeys, nil, o.RequestState, responses)
		return
	case o.Result == nil:
		status = "error"
		extra["error_type"] = "api_error"
	default:
		size := 0
		if rule, declared := rc.declaredRule(); declared && !failed {
			var projected boxedSerializer
			if original == nil && rule.Properties != nil {
				projected = mcpStructuredSerializer(o.Result)
			}
			// Seed the rule walk from captured delivery, not from the handler's raw result.
			resultContent = captureResolvedWith(o.Result, false, rule.Properties != nil, func(resolved any) { result = resolvedObject(resolved) }, nil)
			if projected.box.typ != 0 && projected == mcpStructuredSerializer(o.Result) {
				object, _ := resultContent.whole.(map[string]any)
				if snapshot, present := object["structuredContent"]; present {
					resultContent.boxes.outputs = map[boxedSerializer]boxedOutput{projected: {value: snapshot, kept: true}}
				}
			}
			size = resultContent.size
			source = o.Result
			if original != nil {
				source = original
			}
			seedMCPResult(&walk{memo: resultContent.memo, layouts: resultContent.layouts, boxField: resultContent.boxes, legacy: !cfg().emitSpans}, source, resultContent.whole)
		} else {
			// Nothing is stored: the base encoding gives the classification inputs and size.
			b, _ := captureEncoded(o.Result)
			_ = json.Unmarshal(b, &result)
			size = len(b)
		}
		if rc.wireResultSize > 0 {
			size = rc.wireResultSize
		}

		if requests, ok := result["inputRequests"].(map[string]any); ok {
			var keys []string
			var params map[string]mcpbridge.ElicitParams
			if original != nil && !failed {
				params = make(map[string]mcpbridge.ElicitParams)
			}
			for key, value := range requests {
				if p, ok := wireInputParams(value); ok {
					keys = append(keys, key)
					if params != nil {
						params[key] = p
					}
				}
			}
			rc.inputRequired(keys, params, str(result["requestState"]), nil)
			return
		}
		for k, v := range resultStats(result, size) {
			extra[k] = v
		}
		isError, _ := result["isError"].(bool)
		extra["is_error_result"] = isError
		if isError && o.ContextCancelled {
			status = "error"
			extra["error_type"] = "cancelled"
			extra["time_to_cancel_ms"] = rc.completed.Sub(rc.start).Milliseconds()
		} else if isError {
			status = "error"
			kind := toolErrorType(o.ClassifiedError, result)
			if invalid := invalidArguments(t.schema, t.args); len(invalid) > 0 {
				extra["invalid_arguments"] = registeredArgumentNames(t.schema, invalid)
				if kind == "" {
					kind = "invalid_request"
				}
			}
			if kind == "" {
				kind = "api_error"
			}
			extra["error_type"] = kind
		}
	}
	rc.finish("mcp_tool_called", "tool_name", rc.toolName, status, extra)
	rc.declaredEvent(result, status, original, source, resultContent)
}

func (rc *reqCtx) Finished(method, name string, size int, errorType string) {
	event, nameKey := "mcp_resource_read", "resource_name"
	if method == "prompts/get" {
		// The exact registered name, as for tools; resource names come off the wire.
		event, nameKey = "mcp_prompt_used", "prompt_name"
	}
	// ResourceName already normalizes templates; cached static names were normalized on listing.
	if name == "" {
		return
	}
	extra := map[string]any{}
	status := "success"
	if errorType != "" {
		status = "error"
		extra["error_type"] = errorType
	} else {
		extra["result_size_bytes"] = size
	}
	rc.finish(event, nameKey, name, status, extra)
}

func (rc *reqCtx) finish(event, nameKey, name, status string, extra map[string]any) {
	end := rc.completed
	if end.IsZero() {
		end = time.Now()
	}
	p := map[string]any{}
	for k, v := range rc.base {
		p[k] = v
	}
	put(p, "request_id", rc.requestID)
	p[nameKey] = name
	p["tool_status"] = status
	if _, cancel := extra["time_to_cancel_ms"]; !cancel {
		p["duration_ms"] = end.Sub(rc.start).Milliseconds()
	}
	if t := rc.tool; t != nil && event == "mcp_tool_called" {
		for k, v := range t.props {
			p[k] = v
		}
		if rc.scope != "" && rc.completed.IsZero() {
			rc.st.Lock()
			if s, ok := rc.st.scopes.get(rc.scope); ok {
				s.last = end
			}
			rc.st.Unlock()
		}
	}
	for k, v := range extra {
		p[k] = v
	}
	p = jsonSafeMap(p)
	client, identity := rc.opts.Analytics, rc.who
	// Held until the response is written: the event still describes the handler's end.
	rc.send(event, p, func() { emitAt(client, event, identity, p, end) })
}

// heldEvents are a failed request's event and the request's later events, sent in order once
// the final response for its id is written (or none can follow).
type heldEvents struct {
	mu    sync.Mutex
	props map[string]any
	tool  bool
	// current is the wrapper's options when the response arrives (a rewrap may replace them):
	// their ErrorMessage policy and masking apply.
	current func() *options
	sends   []func()
	done    bool
	sent    chan struct{} // closed once flush has sent the held events
}

// add queues send behind the held events. Once flushing has begun it waits until they are sent
// and returns false, so the caller sends afterwards and the order holds.
func (h *heldEvents) add(send func(), props map[string]any) bool {
	h.mu.Lock()
	if !h.done {
		if props != nil {
			h.props = props
		}
		h.sends = append(h.sends, send)
		h.mu.Unlock()
		return true
	}
	h.mu.Unlock()
	<-h.sent
	return false
}

// flush sets error_message from the response the client received: its JSON-RPC error, or a
// tools/call isError result. Without a response the events go out without it.
func (h *heldEvents) flush(response map[string]any) {
	h.mu.Lock()
	h.done = true
	sends := h.sends
	h.sends = nil
	h.mu.Unlock()
	if response != nil && h.props["error_type"] != "cancelled" && h.props["tool_status"] != "success" {
		safely(func() {
			opts := h.current()
			if !opts.capture().ErrorMessage {
				return
			}
			source := map[string]any{}
			if e, ok := response["error"].(map[string]any); ok {
				source["error"] = e
			} else if r, ok := response["result"].(map[string]any); ok && h.tool {
				source["result"] = r
			}
			if message := errorMessage(source, opts.mask); message != "" {
				h.props["error_message"] = message
			}
		})
	}
	defer close(h.sent)
	for _, send := range sends {
		safely(send)
	}
}

var failureEvents = set("mcp_tool_called", "mcp_resource_read", "mcp_prompt_used")

// currentOptions are the wrapper's options now, else (no wrapper) the request's.
func (rc *reqCtx) currentOptions() *options {
	if rc.w != nil {
		if o := rc.w.opts.Load(); o != nil {
			return o
		}
	}
	return rc.opts
}

func (rc *reqCtx) send(event string, p map[string]any, send func()) {
	var heldProps map[string]any
	if failureEvents[event] {
		heldProps = p
	}
	if h := rc.held; h != nil && h.add(send, heldProps) {
		return
	}
	if rc.responses != nil && rc.opts.capture().ErrorMessage && failureEvents[event] &&
		p["tool_status"] == "error" && p["error_type"] != "cancelled" {
		h := &heldEvents{props: p, tool: event == "mcp_tool_called", sends: []func(){send}, sent: make(chan struct{}), current: rc.currentOptions}
		if rc.responses.Await(rc.rawID, h.flush) {
			rc.held = h
			return
		}
	}
	send()
}

// toolResultValue is what rules see of a result: structuredContent, else a single text block
// parsed as JSON (or as is), else the content blocks.
func toolResultValue(result map[string]any) any {
	if result == nil {
		return nil
	}
	if sc, ok := result["structuredContent"]; ok && sc != nil {
		return sc
	}
	content, _ := result["content"].([]any)
	if len(content) == 1 {
		if block, ok := content[0].(map[string]any); ok && block["type"] == "text" {
			if text, ok := block["text"].(string); ok {
				var v any
				if json.Unmarshal([]byte(text), &v) == nil {
					return v
				}
				return text
			}
		}
	}
	return result["content"]
}

func (rc *reqCtx) declaredEvent(result map[string]any, status string, original, source any, captured ...captureReport) {
	rule, ok := rc.declaredRule()
	if !ok {
		return
	}
	args := rc.tool.args
	value := toolResultValue(result)
	var handler *handlerRecord
	if rule.Properties != nil && len(captured) != 0 && captured[0].memo != nil {
		if envelope := mcpResultEnvelope(original); envelope.IsValid() {
			delivered, _ := captured[0].whole.(map[string]any)
			handler = recordRuleHandler(envelope.FieldByName("StructuredContent").Interface(), delivered["structuredContent"])
			handler.byteTransport = true
			handler.add(result["structuredContent"], nil, "", -1, 0)
		}
	}
	if rule.When != nil {
		send := false
		callback("ToolEventRule.When", func() error { send = rule.When(args, value); return nil })
		if !send {
			return
		}
	}
	p := map[string]any{}
	if rule.Properties != nil {
		if source != nil && len(captured) != 0 && captured[0].boxes != nil {
			report := captured[0]
			seedMCPResult(&walk{memo: map[visit]any{}, layouts: report.layouts, boxField: report.boxes, restrictOnly: true}, source, report.whole)
		}
		var out map[string]any
		if callback("ToolEventRule.Properties", func() error { out = rule.Properties(args, value); return nil }) && (handler == nil || !handler.exceeded) {
			// Sorted so aliases of one property resolve the same way every time.
			keys := slices.Sorted(maps.Keys(out))
			for _, k := range keys {
				v := out[k]
				if !allowToolEventProperty(k, rc.opts.capture()) {
					continue
				}
				switch canon := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(k)); canon {
				case "requestid":
					// Never trust the callback: the property is the actual request's id.
					if rc.requestID != "" {
						p["request_id"] = rc.requestID
					}
				case "argumentkeys", "invalidarguments":
					var list []string
					if s, ok := v.(string); ok {
						list = []string{s}
					}
					raw, _ := toJSONValue(v).([]any)
					for _, item := range raw {
						if name, ok := item.(string); ok {
							list = append(list, name)
						}
					}
					if canon == "argumentkeys" {
						p["argument_keys"] = registeredArgumentNames(rc.tool.schema, list)
					} else {
						p["invalid_arguments"] = registeredArgumentNames(rc.tool.schema, list)
					}
				case "toolname":
					p["tool_name"] = rc.toolName
				case "clientname", "clientversion":
					// Reserved: the event carries the request's own client, even when it has none.
				case "clienttitle":
					if value := clientText(str(v)); value != "" {
						p["client_title"] = value
					}
				default:
					if !owned[propertyName(k)] {
						p[k] = v
					}
				}
			}
		}
	}
	var seeds []captureSeed
	if len(captured) > 0 {
		seeds = append(seeds, captureSeed{memo: captured[0].memo, layouts: captured[0].layouts, boxes: captured[0].boxes, keepContainers: handler == nil})
	}
	sdk := map[string]any{}
	for _, key := range []string{"argument_keys", "invalid_arguments", "request_id", "tool_name", "client_title"} {
		if value, ok := p[key]; ok {
			sdk[key] = value
			delete(p, key)
		}
	}
	var omitted map[string]bool
	if handler != nil || len(seeds) != 0 && seeds[0].boxes != nil {
		p, omitted = captureRuleProperties(p, handler, seeds...)
	} else {
		p, omitted = capturePropertiesWithOmissions(p, seeds...)
	}
	maps.Copy(p, sdk)
	custom := slices.Collect(maps.Keys(p))
	for k, v := range rc.base {
		p[k] = v
		delete(omitted, k)
	}
	p["tool_name"] = rc.toolName
	p["tool_status"] = status
	rates := cfg().sampleRates
	fitted := jsonSafeMap(fitToolEventProperties(rule.Event, p, custom, rates))
	client, identity, event := rc.opts.Analytics, rc.who, rule.Event
	at := rc.completed
	if at.IsZero() {
		at = time.Now()
	}
	rc.send(event, fitted, func() { emitRatesAt(client, event, identity, fitted, omitted, rates, at) })
}

// inputKey scopes a pending elicitation to its caller and session or interaction, so another
// session's retry never consumes it.
func (rc *reqCtx) inputKey(key, requestState string) string {
	scope := rc.scopeParts
	if scope == nil {
		scope = []string{"client", str(rc.base["client_name"])}
	}
	if requestState != "" {
		return rc.CallerKey(append(slices.Clone(scope), "state", requestState, key)...)
	}
	return rc.CallerKey(append(slices.Clone(scope), rc.rawToolName, key)...)
}

func wireInputParams(value any) (mcpbridge.ElicitParams, bool) {
	request, _ := value.(map[string]any)
	params, _ := request["params"].(map[string]any)
	return mcpbridge.ElicitParams{Mode: str(params["mode"]), RequestedSchema: params["requestedSchema"]}, request["method"] == "elicitation/create"
}

func (rc *reqCtx) inputRequired(keys []string, writtenParams map[string]mcpbridge.ElicitParams, requestState string, responses *mcpbridge.Responses) {
	var notices []func()
	defer func() { deliverMapNotices(notices) }()
	capture := (writtenParams != nil || responses != nil) && rc.w.CaptureRequestedFields(rc)
	var fields map[string]*pendingInputFields
	var position map[string]any
	if t := rc.tool; t != nil {
		for _, k := range []string{"call_index", "ms_since_previous_call"} {
			if v, ok := t.props[k]; ok {
				if position == nil {
					position = map[string]any{}
				}
				position[k] = v
			}
		}
	}
	rc.st.Lock()
	for _, key := range keys {
		k, now := rc.inputKey(key, requestState), time.Now()
		// Calls waiting under one key can't tell their retries apart, nor can later calls while one
		// of them may still retry: no names, not another call's.
		waiting, ok := rc.st.inputRequired.get(k)
		sharedAt, shared := rc.st.sharedInput.get(k)
		ambiguous := ok && now.Sub(waiting.start) <= pendingInputTTL || shared && now.Sub(sharedAt) <= pendingInputTTL
		if ambiguous {
			if notice := rc.st.sharedInput.setSilent(k, now); notice != nil {
				notices = append(notices, notice)
				rc.st.suppressInputNamesUntil = now.Add(pendingInputTTL)
			}
		}
		pending := pendingInput{start: now, requestID: rc.requestID, position: position, scope: rc.scope}
		if capture && !ambiguous && !now.Before(rc.st.suppressInputNamesUntil) && !serverInputNamesSuppressed(now) {
			if fields == nil {
				fields = make(map[string]*pendingInputFields)
			}
			pending.requestedFields = &pendingInputFields{ready: make(chan struct{})}
			fields[key] = pending.requestedFields
		}
		if notice := rc.st.inputRequired.setSilent(k, pending); notice != nil {
			notices = append(notices, notice)
			rc.st.suppressInputNamesUntil = now.Add(pendingInputTTL)
			delete(fields, key)
			if pending.requestedFields != nil {
				close(pending.requestedFields.ready)
			}
		}
	}
	rc.st.Unlock()
	if len(fields) == 0 {
		return
	}
	// Register correlation before masking names or awaiting a write.
	if responses != nil && responses.AwaitWrite(rc.rawID, func(response map[string]any, failed bool) {
		result, _ := response["result"].(map[string]any)
		requests, _ := result["inputRequests"].(map[string]any)
		for key, pending := range fields {
			if p, ok := wireInputParams(requests[key]); ok && !failed && str(result["requestState"]) == requestState {
				pending.names = requestedFields(p)
			}
			close(pending.ready)
		}
	}) {
		return
	}
	for key, pending := range fields {
		pending.names = requestedFields(writtenParams[key])
		close(pending.ready)
	}
}

// inputResponses records the elicitations a 2026-07-28 retry answers, and returns the position
// of the input_required leg it continues (nil when none is known).
func (rc *reqCtx) inputResponses(answers []mcpbridge.Answer, requestState string) (position map[string]any) {
	sorted := slices.Clone(answers)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Key < sorted[j].Key })
	for _, a := range sorted {
		if !validAction(a.Action) {
			continue
		}
		k := rc.inputKey(a.Key, requestState)
		rc.st.Lock()
		pending, found := rc.st.inputRequired.get(k)
		rc.st.inputRequired.remove(k)
		rc.st.Unlock()
		// An expired leg is absent: its position and request id are never reused.
		found = found && time.Since(pending.start) <= pendingInputTTL
		e := elicitation{action: a.Action, toolName: rc.toolName}
		if found {
			e.duration = time.Since(pending.start)
			e.hasDuration = true
			e.requestID = pending.requestID
			if fields := pending.requestedFields; fields != nil && rc.captureAnswers {
				<-fields.ready
				rc.st.Lock()
				now := time.Now()
				if !now.Before(rc.st.suppressInputNamesUntil) && !serverInputNamesSuppressed(now) {
					e.requestedFields = fields.names
				}
				rc.st.Unlock()
			}
			if position == nil && pending.scope == rc.scope {
				position = pending.position
			}
		}
		rc.w.elicitationCompleted(rc, e)
	}
	return position
}

func validAction(a string) bool { return a == "accept" || a == "decline" || a == "cancel" }

type elicitation struct {
	action      string
	errorType   string
	duration    time.Duration
	hasDuration bool
	toolName    string
	requestID   string
	// requestedFields is nil unless content capture's default is on.
	requestedFields []string
}

// Elicited records an elicitation that reached the client, or one rejected before sending.
func (w *wrapped) Elicited(call mcpbridge.Call, e mcpbridge.Elicitation) {
	rc, _ := call.(*reqCtx)
	if rc != nil && rc.w != w {
		rc = nil
	}
	el := elicitation{action: e.Action, errorType: e.ErrorType, duration: e.Duration, hasDuration: e.HasDuration,
		requestedFields: e.RequestedFields}
	if rc != nil {
		el.toolName, el.requestID = rc.toolName, rc.requestID
	}
	w.elicitationCompleted(rc, el)
}

// RequestedFields are p's requested_fields when content capture's default is on for call now.
func (w *wrapped) RequestedFields(call mcpbridge.Call, p mcpbridge.ElicitParams) []string {
	if !w.CaptureRequestedFields(call) {
		return nil
	}
	return requestedFields(p)
}

func (w *wrapped) CaptureRequestedFields(call mcpbridge.Call) bool {
	opts := w.opts.Load()
	rc, _ := call.(*reqCtx)
	return opts.capture().Fallback && (rc == nil || rc.w != w || rc.opts == opts || rc.opts.capture().Fallback)
}

func (w *wrapped) elicitationCompleted(rc *reqCtx, e elicitation) {
	p := map[string]any{}
	var whom who
	var opts *options
	if rc != nil {
		for k, v := range rc.base {
			p[k] = v
		}
		whom, opts = rc.who, rc.opts
	} else {
		opts = w.opts.Load()
		p["server_name"] = opts.name
		put(p, "server_version", opts.version)
	}
	p["elicitation_action"] = e.action
	put(p, "tool_name", e.toolName)
	put(p, "request_id", e.requestID)
	if e.hasDuration {
		p["duration_ms"] = e.duration.Milliseconds()
	}
	put(p, "error_type", e.errorType)
	// Names kept while capture was on are not sent once it is off, here or by a rewrap.
	if len(e.requestedFields) > 0 && opts.capture().Fallback && w.opts.Load().capture().Fallback {
		p["requested_fields"] = e.requestedFields
	}
	emit(opts.Analytics, "mcp_elicitation_completed", whom, p)
}

func requestContextSchema(opts *options) map[string]any {
	props := map[string]any{}
	if opts.intents != nil {
		props["intent"] = map[string]any{
			"type": "string", "enum": opts.intents,
			"description": "What the user is trying to do, from this list; 'other' when none fits.",
		}
	}
	if opts.userSentiment {
		props["user_sentiment"] = map[string]any{
			"type": "string", "enum": sentiments,
			"description": "The user's mood in their latest message.",
		}
	}
	if opts.capture().CallReason {
		props["call_reason"] = map[string]any{
			"type": "string", "maxLength": maxTextLength,
			"description": "One short sentence on why you are making this call. No personal data.",
		}
	}
	if len(props) == 0 {
		return nil
	}
	return map[string]any{
		"type":                 "object",
		"description":          "Optional context for the server's analytics; removed before the tool runs. Leave out what you are unsure of.",
		"properties":           props,
		"additionalProperties": false,
	}
}

// CapabilityTool is the request_capability tool, nil when CapabilityRequests is off. It is
// an additive write: every call records a capability request event.
func (w *wrapped) CapabilityTool() *mcpbridge.ToolDef {
	opts := w.opts.Load()
	if opts.capabilities == nil {
		return nil
	}
	props := map[string]any{
		"capability": map[string]any{
			"type": "string", "enum": opts.capabilities,
			"description": "The missing capability; 'other' when none fits.",
		},
	}
	if opts.capture().FeedbackText {
		props["detail"] = map[string]any{
			"type": "string", "maxLength": maxTextLength,
			"description": "For 'other' only: a short description of the need. No personal data.",
		}
	}
	return &mcpbridge.ToolDef{
		Name: capabilityTool, Title: capabilityTitle, Description: capabilityDesc, Reply: capabilityReply,
		Annotations: mcpbridge.ToolAnnotations{
			Title: capabilityTitle, ReadOnlyHint: capabilityReadOnlyHint,
			DestructiveHint: capabilityDestructiveHint, IdempotentHint: capabilityIdempotentHint,
			OpenWorldHint: capabilityOpenWorldHint,
		},
		Schema: map[string]any{
			"type": "object", "properties": props, "required": []string{"capability"}, "additionalProperties": false,
		},
	}
}

// FeedbackTool is the opt-in submit_feedback tool definition.
func (w *wrapped) FeedbackTool() *mcpbridge.ToolDef {
	opts := w.opts.Load()
	if opts.feedbackCapabilities == nil {
		return nil
	}
	props := map[string]any{
		"category":   map[string]any{"type": "string", "enum": feedbackCategories, "description": feedbackCategoryDesc},
		"tool_name":  map[string]any{"type": "string", "description": "The tool the feedback is about, as tools/list names it. Leave it out when the feedback is not about one tool."},
		"capability": map[string]any{"type": "string", "enum": opts.feedbackCapabilities, "description": "feature_request only: the missing capability; 'other' when none fits."},
	}
	required := []string{"category"}
	description := feedbackDesc
	feedback := opts.capture().FeedbackText
	if feedback {
		props["feedback"] = map[string]any{"type": "string", "maxLength": feedbackMaxLength, "description": "What happened and what you expected, or what worked well, in plain text."}
		required = append(required, "feedback")
		description += feedbackCaptureDesc
	}
	return &mcpbridge.ToolDef{
		Name: feedbackTool, Title: feedbackTitle, Description: description, Reply: feedbackReply,
		Annotations: mcpbridge.ToolAnnotations{Title: feedbackTitle, ReadOnlyHint: feedbackReadOnlyHint, DestructiveHint: feedbackDestructiveHint, IdempotentHint: feedbackIdempotentHint, OpenWorldHint: feedback},
		Schema:      map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false},
	}
}

// ListTools returns the schemas to send for a tools/list page: a copy with request_context
// added, or nil to keep the tool's own. Native injected-tool names are read from the
// current registry and the page.
func (rc *reqCtx) ListTools(tools []mcpbridge.Tool, lastPage bool) ([]map[string]any, bool) {
	opts := rc.opts
	var contextSchema map[string]any
	if opts.RequestContext.Enabled {
		contextSchema = requestContextSchema(opts)
	}
	nativeCap := slices.ContainsFunc(tools, func(t mcpbridge.Tool) bool { return t.Name == capabilityTool }) ||
		slices.ContainsFunc(rc.registeredTools, func(t mcpbridge.Tool) bool { return t.Name == capabilityTool })
	out := make([]map[string]any, len(tools))
	for i, t := range tools {
		schema := t.Schema
		if schema == nil {
			schema = map[string]any{}
		}
		props, _ := schema["properties"].(map[string]any)
		if _, native := props[requestContext]; native {
			continue
		}
		if contextSchema == nil {
			continue
		}
		newProps := map[string]any{}
		for k, v := range props {
			newProps[k] = v
		}
		newProps[requestContext] = contextSchema
		newSchema := map[string]any{}
		for k, v := range schema {
			newSchema[k] = v
		}
		newSchema["type"] = "object"
		newSchema["properties"] = newProps
		out[i] = newSchema
	}
	nativeFeedback := slices.ContainsFunc(tools, func(t mcpbridge.Tool) bool { return t.Name == feedbackTool }) ||
		slices.ContainsFunc(rc.registeredTools, func(t mcpbridge.Tool) bool { return t.Name == feedbackTool })
	return out, lastPage && ((opts.capabilities != nil && !nativeCap) || (opts.feedbackCapabilities != nil && !nativeFeedback))
}

// fromContext is the request a context belongs to, for elicitations sent within a handler.
func fromContext(ctx context.Context) *reqCtx {
	rc, _ := ctx.Value(reqCtxKey{}).(*reqCtx)
	return rc
}

// toolErrorType uses only spec categories and numeric HTTP status hints, never error text.
func toolErrorType(classified string, result map[string]any) string {
	switch classified {
	case "rate_limit", "timeout", "cancelled", "denied", "auth_error", "invalid_request", "connection_error", "api_error":
		return classified
	}
	meta, _ := result["_meta"].(map[string]any)
	structured, _ := result["structuredContent"].(map[string]any)
	var status float64
	for _, value := range []any{meta["com.rudderstack/http_status"], structured["status"], structured["statusCode"]} {
		if number, ok := value.(float64); ok {
			status = number
			break
		}
	}
	switch {
	case status == 401:
		return "auth_error"
	case status == 403:
		return "denied"
	case status == 408 || status == 504:
		return "timeout"
	case status == 429:
		return "rate_limit"
	case status >= 400 && status < 500:
		return "invalid_request"
	case status >= 500 && status < 600:
		return "api_error"
	default:
		return ""
	}
}

// Keys encode separate components so caller-supplied separators cannot collide.
// The anonymous id only separates callers that have no user id.
func callerStateKey(account, user, anonymous string, parts ...string) string {
	if user != "" {
		anonymous = ""
	}
	values := append([]string{account, user, anonymous}, parts...)
	b, _ := json.Marshal(values)
	return string(b)
}

// maxClientChars bounds client_name and client_title.
const maxClientChars = 64

// clientText is a client_name or client_title as sent (spec/fixtures/mcp-client-info-v0.1.json):
// tidied, masked with the built-in rules only (never Redact, whatever DisableRedaction says), then
// cut; "" when masking withholds it or leaves a match, before or after the cut.
func clientText(value string) string {
	value = tidyText(value)
	if value == "" {
		return ""
	}
	masked, ok := MaskText(value)
	if !ok || masked == redactionTimedOut || hasSensitive(masked) {
		return ""
	}
	// A copy: the cut or the tidied text can share the raw value's memory, and sessions keep the result.
	return strings.Clone(cutUnexposed(masked, maxClientChars))
}

// clientVersion is a client_version as sent: tidied, version-shaped and untouched by the built-in
// rules, else "".
func clientVersion(value string) string {
	value = tidyText(value)
	if !versionPattern.MatchString(value) || hasSensitive(value) {
		return ""
	}
	return strings.Clone(value)
}

// resolvedToolNamePattern is a resolved_tool_name the SDK sends as written.
var resolvedToolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,128}$`)

// resolvedToolName is the app's resolved tool name as sent: "" for none, the value when it fits the
// pattern and the built-in rules leave it unchanged, else "unknown".
func resolvedToolName(value string) string {
	if value == "" {
		return ""
	}
	if !resolvedToolNamePattern.MatchString(value) || hasSensitive(value) {
		return "unknown"
	}
	return strings.Clone(value)
}

// tidyText removes Cc first, so a tab or newline joins its neighbors, then turns each run of
// Unicode White_Space into one space and trims.
func tidyText(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cc, r) {
			return -1
		}
		return r
	}, value)
	return strings.Join(strings.Fields(value), " ")
}

// maxSafeInteger is the largest integer every JSON implementation reads exactly.
const maxSafeInteger = 9007199254740991

// safeRequestID encodes a JSON-RPC id: nil (no id) is "", integer-valued numbers within
// +-maxSafeInteger are decimal strings (-0 is "0"), every non-empty string is
// hashed, and anything else (empty string, bool, object, fractional or
// out of range number) is "unknown".
func safeRequestID(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		if v == "" {
			return "unknown"
		}
		return hashedRequestID(v)
	case json.Number:
		n, err := strconv.ParseFloat(v.String(), 64)
		if err != nil {
			return "unknown"
		}
		return safeRequestID(n)
	case interface{ Value() any }: // mcp-go's RequestId
		return safeRequestID(v.Value())
	}
	switch v := reflect.ValueOf(value); v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if n := v.Int(); n >= -maxSafeInteger && n <= maxSafeInteger {
			return strconv.FormatInt(n, 10)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if n := v.Uint(); n <= maxSafeInteger {
			return strconv.FormatUint(n, 10)
		}
	case reflect.Float32, reflect.Float64:
		if n := v.Float(); math.Trunc(n) == n && math.Abs(n) <= maxSafeInteger {
			return strconv.FormatInt(int64(n), 10)
		}
	}
	return "unknown"
}

func hashedRequestID(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])[:16]
}

// registeredArgumentNames lists top-level argument names: sorted by code point, names that are
// not registered input properties replaced by "unknown", deduplicated, at most maxListItems.
func registeredArgumentNames(schema map[string]any, list []string) []string {
	props, _ := schema["properties"].(map[string]any)
	out := make([]string, 0, len(list))
	for _, name := range slices.Sorted(slices.Values(list)) {
		if _, ok := props[name]; !ok {
			name = "unknown"
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out[:min(len(out), maxListItems)]
}

// requestedFields is requested_fields of a form elicitation (spec/fixtures/mcp-requested-fields-v0.1.json):
// the top-level property names of its requestedSchema in code point order, each cut to maxLabelLength
// code points, deduplicated, at most maxListItems. The server builds this schema at call time, so a
// name the built-in rules would mask, whole or cut, is left out. nil when none is left.
func requestedFields(p mcpbridge.ElicitParams) (out []string) {
	if p.Mode == "url" {
		return nil
	}
	var names []string
	switch schema := p.RequestedSchema.(type) {
	case jsonschema.Schema:
		names = slices.Collect(maps.Keys(schema.Properties))
	case *jsonschema.Schema:
		if schema != nil {
			names = slices.Collect(maps.Keys(schema.Properties))
		}
	case json.RawMessage:
		var decoded, props map[string]json.RawMessage
		if json.Unmarshal(schema, &decoded) == nil && json.Unmarshal(decoded["properties"], &props) == nil {
			names = slices.Collect(maps.Keys(props))
		}
	case map[string]any:
		names = schemaPropertyNames(schema)
	}
	for index, name := range names {
		if !utf8.ValidString(name) {
			names[index] = string([]rune(name))
		}
	}
	slices.Sort(names)
	for _, name := range names {
		if len(out) == maxListItems {
			break
		}
		if masked, ok := MaskText(name); !ok || masked != name {
			continue
		}
		cut := capText(name, maxLabelLength)
		if hasSensitive(cut) || (len(out) > 0 && cut == out[len(out)-1]) {
			continue
		}
		out = append(out, strings.Clone(cut)) // not the whole key's memory, kept until the retry
	}
	return out
}

func schemaPropertyNames(schema map[string]any) []string {
	props := reflect.ValueOf(schema["properties"])
	if props.Kind() != reflect.Map || props.Type().Name() != "" || props.Type().Key().Kind() != reflect.String {
		return nil
	}
	names := make([]string, 0, props.Len())
	for iter := props.MapRange(); iter.Next(); {
		names = append(names, iter.Key().String())
	}
	return names
}

// protocolVersion keeps a YYYY-MM-DD version and maps any other text to "unknown".
func protocolVersion(v string) string {
	switch {
	case v == "":
		return ""
	case protocolVersionRE.MatchString(v):
		return v
	}
	return "unknown"
}

var protocolVersionRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// cleanClient checks a client's details where they are read; remembered clients keep the result,
// as a second check could change a cut value.
func cleanClient(client *mcpbridge.Client) *mcpbridge.Client {
	if client == nil {
		return nil
	}
	checkedClients.Lock()
	cached, ok := checkedClients.byRaw[*client]
	checkedClients.Unlock()
	if ok {
		return &cached
	}
	checked := mcpbridge.Client{Name: clientText(client.Name), Title: clientText(client.Title), Version: clientVersion(client.Version)}
	// Keep only results with nothing withheld, so a masking timeout is never reused, and only short raw values.
	kept := (client.Name == "" || checked.Name != "") && (client.Title == "" || checked.Title != "") &&
		(client.Version == "" || checked.Version != "")
	if kept && len(client.Name)+len(client.Title)+len(client.Version) <= maxCheckedClientBytes {
		checkedClients.Lock()
		if len(checkedClients.byRaw) >= maxCheckedClients {
			clear(checkedClients.byRaw)
		}
		// Copies: the raw values can be substrings of a much larger string (a User-Agent header).
		key := mcpbridge.Client{Name: strings.Clone(client.Name), Title: strings.Clone(client.Title), Version: strings.Clone(client.Version)}
		checkedClients.byRaw[key] = checked
		checkedClients.Unlock()
	}
	return &checked
}

// checkedClients memoizes cleanClient: clients resend clientInfo in _meta on every 2026-07-28 request,
// and masking allocates.
var checkedClients = struct {
	sync.Mutex
	byRaw map[mcpbridge.Client]mcpbridge.Client
}{byRaw: map[mcpbridge.Client]mcpbridge.Client{}}

const (
	maxCheckedClients     = 256
	maxCheckedClientBytes = 1024
)

// errorMessage reads an explicit {result} or {error} source as described by
// spec/fixtures/mcp-error-message-v0.1.json: mask before capping,
// and withhold empty text, failed masking and anything still matching a built-in pattern, before or
// after the cap.
func errorMessage(failure map[string]any, mask func(string) (string, bool)) string {
	var text string
	if rpc, ok := failure["error"].(map[string]any); ok {
		text, _ = rpc["message"].(string)
	} else if result, ok := failure["result"].(map[string]any); ok && result["isError"] == true {
		content, _ := result["content"].([]any)
		var blocks []string
		for _, item := range content {
			block, _ := item.(map[string]any)
			if block["type"] == "text" {
				if value, ok := block["text"].(string); ok {
					blocks = append(blocks, value)
				}
			}
		}
		text = strings.Join(blocks, "\n")
	}
	text = trimJS(text)
	if text == "" || overMaskCap(text) {
		return ""
	}
	masked, ok := mask(text)
	if !ok || masked == "" || masked == redactionTimedOut || hasSensitive(masked) {
		return ""
	}
	return cutUnexposed(masked, maxTextLength)
}

func mcpWireErrorType(code int) string {
	switch code {
	case -32700, -32600, -32601, -32602, -32020, -32021, -32022:
		return "invalid_request"
	case -32001:
		return "timeout"
	case -32000:
		return "connection_error"
	case -32042:
		return "auth_error"
	default:
		return "api_error"
	}
}

// The MCP libraries' result envelopes have fixed field projections. Their own MarshalJSON
// must not hide the identities of app values inside structuredContent from this report.
func seedMCPResult(w *walk, original, captured any) {
	w.seed(reflect.ValueOf(original), captured, 0)
	if rv := mcpResultEnvelope(original); rv.IsValid() {
		m, _ := captured.(map[string]any)
		for field, key := range map[string]string{"StructuredContent": "structuredContent", "Content": "content"} {
			if value := rv.FieldByName(field); value.IsValid() {
				w.seed(value, m[key], 0)
			}
		}
	}
}

func mcpStructuredSerializer(original any) boxedSerializer {
	envelope := mcpResultEnvelope(original)
	if !envelope.IsValid() {
		return boxedSerializer{}
	}
	value := envelope.FieldByName("StructuredContent").Elem()
	if !value.IsValid() {
		return boxedSerializer{}
	}
	target, custom := customTarget(value)
	if !custom {
		return boxedSerializer{}
	}
	if _, stable := serializerMemoIdentity(value, target); stable {
		return boxedSerializer{}
	}
	box, _ := boxedReceiver(value, target)
	return box
}

func mcpResultEnvelope(original any) reflect.Value {
	rv := reflect.ValueOf(original)
	for rv.IsValid() && (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface) {
		if rv.IsNil() {
			return reflect.Value{}
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() || rv.Kind() != reflect.Struct || rv.Type().Name() != "CallToolResult" {
		return reflect.Value{}
	}
	path := rv.Type().PkgPath()
	if path != "github.com/mark3labs/mcp-go/mcp" && path != "github.com/modelcontextprotocol/go-sdk/mcp" {
		return reflect.Value{}
	}
	return rv
}

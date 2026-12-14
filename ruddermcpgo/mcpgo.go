// Package ruddermcpgo tracks MCP servers built on github.com/mark3labs/mcp-go with the
// RudderStack AI events: the same events, options, defaults and properties as
// rudderstackai.WrapMCPServer for the official go-sdk. It works through mcp-go's own extension
// points: server hooks (WithHooks / GetHooks) and a tool handler middleware (Use).
//
// Counters, client windows and learned schemas belong to the server name, shared by every
// server of that name in the process, so a server built per request keeps counting.
package ruddermcpgo

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	analytics "github.com/rudderlabs/analytics-go/v4"

	"github.com/modelcontextprotocol/go-sdk/auth"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/hook"
	"github.com/rudderlabs/ai-sdk-go/internal/mcpbridge"
)

const (
	// request_capability is deprecated; use FeedbackRequests.
	capabilityTool = "request_capability"
	feedbackTool   = "submit_feedback"
	requestContext = "request_context"
	metaVersion    = "io.modelcontextprotocol/protocolVersion"
	// maxPending bounds the requests in flight that the integration remembers.
	maxPending = 10_000
)

// Options configures [WrapServer]. The fields are those of rudderstackai.Options; see there.
// Identify has no token argument: mcp-go does not verify bearer tokens, so read your own
// authentication from ctx (for example, set with server.WithHTTPContextFunc).
type Options struct {
	// Analytics is the RudderStack client. Required.
	Analytics analytics.Client
	// Identify maps a request to the user and workspace. Called once per request; if it fails
	// or panics, the request is anonymous. ToolCallFromContext(ctx) in rudderstackai
	// exposes the current tool name and original arguments.
	Identify func(ctx context.Context) (rudderstackai.Identity, error)
	// ClientInfo resolves a client only when initialize, metadata and session state
	// provide none, before remembered clients. Panics are swallowed.
	ClientInfo func(ctx context.Context) (name, version string)
	// ClientInfoFallback resolves a client only when initialize, metadata, session state
	// and ClientInfo provide none. Remembered clients take precedence only on
	// non-initialize requests. Panics are swallowed. Its result feeds mcp_client_seen
	// under the same conditions as ClientInfo. Without a result, HTTP requests fall
	// back to the User-Agent; the raw header is never sent.
	ClientInfoFallback func(ctx context.Context) (name, version string)
	// ClassifyToolError classifies isError results using spec MCP categories.
	ClassifyToolError func(toolName string, result *mcp.CallToolResult) string
	// EventRules declares tool events. Names starting with "ai_" or "mcp_" are rejected.
	EventRules rudderstackai.EventRules
	// RequestContext configures the optional request_context argument, off by default.
	RequestContext rudderstackai.RequestContextOptions
	// ClientSeenWindow is the window in which a (client, OAuth client, user) is reported once
	// by mcp_client_seen, per server name and process. Also sets remembered client expiry
	// at initialize receipt time; later changes do not affect existing entries. Zero means 24 hours.
	ClientSeenWindow time.Duration
	// CaptureContent sends masked call_reason and capability_detail capped at 200 characters,
	// and feedback_text capped at 2000. Failed requests also carry error_message (masked, 200
	// characters) when the final response is observed with ObserveHTTP or ObserveStdio. False (the
	// default) follows the global setting; turn it off for this server with ContentCapture:
	// &rudderstackai.ContentCapture{Default: rudderstackai.Ptr(false)}.
	CaptureContent bool
	// ContentCapture is the policy per kind (CallReason, FeedbackText, ErrorMessage); unset keys
	// fall back to CaptureContent, then to the global setting.
	ContentCapture *rudderstackai.ContentCapture
	// CapabilityRequests registers the request_capability tool, recorded as
	// mcp_capability_requested. Nil (the default) leaves it out.
	//
	// Deprecated: use FeedbackRequests.
	CapabilityRequests *rudderstackai.CapabilityRequestOptions
	// FeedbackRequests adds submit_feedback, recorded as mcp_feedback_submitted.
	// Nil leaves it out. Cannot be combined with CapabilityRequests.
	FeedbackRequests *rudderstackai.FeedbackRequestOptions
	// MCPEvents enables the experimental [TrackMCPEventSubscription] and
	// [WrapMCPEventSender]. Off by default.
	MCPEvents bool
	// Transport names the transport for mcp_client_seen. Streamable HTTP is detected; set
	// rudderstackai.TransportStdio or rudderstackai.TransportSSE for those.
	Transport string
	// ServerName overrides the server's own name, sent as server_name.
	ServerName string
	// Redact runs after the built-in masking of call_reason, capability_detail and feedback_text. If it fails
	// or panics, the field is not sent.
	Redact func(text string) (string, error)
	// DisableRedaction turns redaction off: the built-in masking and Redact.
	DisableRedaction bool
}

func (o Options) root() rudderstackai.Options {
	r := rudderstackai.Options{
		Analytics: o.Analytics, EventRules: o.EventRules, RequestContext: o.RequestContext,
		ClientSeenWindow: o.ClientSeenWindow, CaptureContent: o.CaptureContent, ContentCapture: o.ContentCapture,
		CapabilityRequests: o.CapabilityRequests, FeedbackRequests: o.FeedbackRequests, MCPEvents: o.MCPEvents, Transport: o.Transport,
		ServerName: o.ServerName, Redact: o.Redact, DisableRedaction: o.DisableRedaction,
	}
	if o.Identify != nil {
		identify := o.Identify
		r.Identify = func(ctx context.Context, _ *auth.TokenInfo) (rudderstackai.Identity, error) { return identify(ctx) }
	}
	if o.ClientInfo != nil {
		r.ClientInfo = func(ctx context.Context, _ *auth.TokenInfo) (string, string) { return o.ClientInfo(ctx) }
	}
	if o.ClientInfoFallback != nil {
		r.ClientInfoFallback = func(ctx context.Context, _ *auth.TokenInfo) (string, string) {
			return o.ClientInfoFallback(ctx)
		}
	}
	return r
}

type tracked struct {
	// tools and prompts read the registry as it is now, for one session.
	tools   func(server.ClientSession) []mcpbridge.Tool
	prompts func() []string
	srv     mcpbridge.Server
	opts    atomic.Pointer[Options]
	// capability and feedback are the injected tools this integration registered, if any.
	mu         sync.Mutex
	capability *mcp.Tool
	feedback   *mcp.Tool

	pending  sync.Mutex
	byMsg    map[any]*call
	byCtx    map[context.Context]*call
	sequence atomic.Uint64
	sessions sessions
}

type sessionInfo struct {
	client   *mcpbridge.Client
	version  string
	sequence uint64
}

// call is one request between its hooks.
type call struct {
	c              mcpbridge.Call
	method         string
	name           string
	caps           any
	client         *mcpbridge.Client
	sequence       uint64
	capability     bool
	feedbackResult *mcp.CallToolResult
	classify       func(string, *mcp.CallToolResult) string
}

var instances = struct {
	sync.Mutex
	m map[weak.Pointer[server.MCPServer]]*tracked
}{m: map[weak.Pointer[server.MCPServer]]*tracked{}}

func lookup(s *server.MCPServer) *tracked {
	instances.Lock()
	defer instances.Unlock()
	return instances.m[weak.Make(s)]
}

// WrapServer tracks an mcp-go server. Call it once at startup, after adding the server's own
// options and before serving. It adds server hooks and a tool handler middleware; requests and
// responses pass through unchanged except for the enabled request_context argument (added to each
// tool's input schema in tools/list and removed before the tool runs) and, when enabled, the
// request_capability (deprecated; use FeedbackRequests) or submit_feedback tool. Wrapping the same server again replaces its options.
func WrapServer(s *server.MCPServer, opts Options) error {
	if s == nil {
		return errors.New("ruddermcpgo: server is nil")
	}
	if t := lookup(s); t != nil {
		if err := t.srv.Rewrap(opts.root()); err != nil {
			return err
		}
		t.opts.Store(&opts)
		t.syncCapability(s)
		t.syncFeedback(s)
		return nil
	}
	name, version := serverImpl(s)
	srv, err := mcpbridge.Wrap(name, version, opts.root())
	if err != nil {
		return err
	}
	wp := weak.Make(s)
	t := &tracked{srv: srv, byMsg: map[any]*call{}, byCtx: map[context.Context]*call{}}
	t.tools = func(session server.ClientSession) []mcpbridge.Tool {
		if s := wp.Value(); s != nil {
			return t.snapshotTools(s, session)
		}
		return []mcpbridge.Tool{}
	}
	t.prompts = func() []string {
		if s := wp.Value(); s != nil {
			return snapshotPrompts(s)
		}
		return []string{}
	}
	t.opts.Store(&opts)
	instances.Lock()
	instances.m[wp] = t
	instances.Unlock()
	runtime.AddCleanup(s, func(wp weak.Pointer[server.MCPServer]) {
		instances.Lock()
		defer instances.Unlock()
		delete(instances.m, wp)
	}, wp)
	hooks := s.GetHooks()
	if hooks == nil {
		hooks = &server.Hooks{}
		server.WithHooks(hooks)(s)
	}
	hooks.AddBeforeAny(t.beforeAny)
	hooks.AddOnSuccess(t.onSuccess)
	hooks.AddOnError(t.onError)
	s.Use(t.middleware)
	t.syncCapability(s)
	t.syncFeedback(s)
	return nil
}

// snapshotTools lists what the server would serve this session now: the global tools, task
// tools (no public getter, so read by reflection like the go-sdk registry) and the session's
// own tools, which override a global tool of the same name and its schema. The integration's
// own request_capability and submit_feedback are left out.
func (t *tracked) snapshotTools(s *server.MCPServer, session server.ClientSession) (tools []mcpbridge.Tool) {
	tools = []mcpbridge.Tool{}
	safely(func() {
		byName := map[string]mcp.Tool{}
		for name, entry := range s.ListTools() {
			byName[name] = entry.Tool
		}
		for _, tool := range taskTools(s) {
			byName[tool.Name] = tool
		}
		if withTools, ok := session.(server.SessionWithTools); ok {
			for name, entry := range withTools.GetSessionTools() {
				byName[name] = entry.Tool
			}
		}
		if own := t.ownFeedback(); own != nil {
			if tool, found := byName[feedbackTool]; found && tool.Description == own.Description {
				delete(byName, feedbackTool)
			}
		}
		if t.ownCapability() != nil {
			delete(byName, capabilityTool)
		}
		for _, tool := range byName {
			var m map[string]any
			if b, err := json.Marshal(tool); err == nil {
				_ = json.Unmarshal(b, &m)
			}
			schema, _ := m["inputSchema"].(map[string]any)
			tools = append(tools, mcpbridge.Tool{Name: tool.Name, Schema: schema})
		}
	})
	return tools
}

// taskTools reads mcp-go's task tool registry under its mutex; fail-open if the layout changes.
func taskTools(s *server.MCPServer) (tools []mcp.Tool) {
	safely(func() {
		v := reflect.ValueOf(s).Elem()
		mu, registry := v.FieldByName("toolsMu"), v.FieldByName("taskTools")
		if !mu.IsValid() || mu.Type() != reflect.TypeFor[sync.RWMutex]() ||
			!registry.IsValid() || registry.Type() != reflect.TypeFor[map[string]server.ServerTaskTool]() {
			return
		}
		lock := (*sync.RWMutex)(unsafe.Pointer(mu.UnsafeAddr()))
		lock.RLock()
		defer lock.RUnlock()
		for _, entry := range reflect.NewAt(registry.Type(), unsafe.Pointer(registry.UnsafeAddr())).Elem().Interface().(map[string]server.ServerTaskTool) {
			tools = append(tools, entry.Tool)
		}
	})
	return tools
}

func snapshotPrompts(s *server.MCPServer) (names []string) {
	names = []string{}
	safely(func() {
		for name := range s.ListPrompts() {
			names = append(names, name)
		}
	})
	return names
}

// serverImpl reads the name and version the server was created with; mcp-go has no getter.
func serverImpl(s *server.MCPServer) (name, version string) {
	safely(func() {
		v := reflect.ValueOf(s).Elem()
		name, version = v.FieldByName("name").String(), v.FieldByName("version").String()
	})
	return name, version
}

func safely(f func()) {
	defer func() {
		if r := recover(); r != nil {
			hook.Recovered(r, "safely")
		}
	}()
	f()
}

// syncCapability registers, updates or removes the integration's request_capability tool. A
// server that has its own keeps it. The registered schema accepts any arguments, so input
// validation never rejects a capability outside the list; tools/list shows the full one.
func (t *tracked) syncCapability(s *server.MCPServer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	def := t.srv.CapabilityTool()
	existing := s.GetTool(capabilityTool)
	ours := t.capability != nil && existing != nil && existing.Tool.Description == t.capability.Description
	if existing != nil && !ours {
		t.capability = nil
		return
	}
	if def == nil {
		if ours {
			s.DeleteTools(capabilityTool)
		}
		t.capability = nil
		return
	}
	listed := listedTool(def)
	t.capability = &listed
	reply := def.Reply
	registered := listed
	registered.RawInputSchema = json.RawMessage(`{"type":"object"}`)
	s.AddTool(registered, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(reply), nil
	})
}

// listedTool is an injected tool as tools/list shows it.
func listedTool(def *mcpbridge.ToolDef) mcp.Tool {
	listed := mcp.Tool{Name: def.Name, Title: def.Title, Description: def.Description, Annotations: mcp.ToolAnnotation{
		Title: def.Annotations.Title, ReadOnlyHint: &def.Annotations.ReadOnlyHint,
		DestructiveHint: &def.Annotations.DestructiveHint, IdempotentHint: &def.Annotations.IdempotentHint,
		OpenWorldHint: &def.Annotations.OpenWorldHint,
	}}
	listed.RawInputSchema, _ = json.Marshal(def.Schema)
	return listed
}

func (t *tracked) ownCapability() *mcp.Tool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.capability
}

// syncFeedback mirrors capability registration; the shared engine validates calls before
// the handler runs, while tools/list exposes the full schema.
func (t *tracked) syncFeedback(s *server.MCPServer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	def := t.srv.FeedbackTool()
	existing := s.GetTool(feedbackTool)
	ours := t.feedback != nil && existing != nil && existing.Tool.Description == t.feedback.Description
	if existing != nil && !ours {
		t.feedback = nil
		return
	}
	if def == nil {
		if ours {
			s.DeleteTools(feedbackTool)
		}
		t.feedback = nil
		return
	}
	listed := listedTool(def)
	t.feedback = &listed
	reply := def.Reply
	registered := listed
	registered.RawInputSchema = json.RawMessage(`{"type":"object"}`)
	s.AddTool(registered, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(reply), nil
	})
}

func (t *tracked) ownFeedback() *mcp.Tool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.feedback
}

// envelope is the part of a request the integration reads, decoded from its JSON form so it
// works the same across mcp-go versions.
type envelope struct {
	Params struct {
		Meta           map[string]any             `json:"_meta"`
		Name           string                     `json:"name"`
		URI            string                     `json:"uri"`
		Arguments      json.RawMessage            `json:"arguments"`
		InputResponses map[string]json.RawMessage `json:"inputResponses"`
		RequestState   string                     `json:"requestState"`
		ClientInfo     *mcpbridge.Client          `json:"clientInfo"`
		Capabilities   any                        `json:"capabilities"`
	} `json:"params"`
}

func headerOf(message any) http.Header {
	var h http.Header
	safely(func() {
		v := reflect.ValueOf(message)
		for v.Kind() == reflect.Pointer {
			v = v.Elem()
		}
		if f := v.FieldByName("Header"); f.IsValid() {
			h, _ = f.Interface().(http.Header)
		}
	})
	return h
}

func (t *tracked) beforeAny(ctx context.Context, id any, method mcp.MCPMethod, message any) {
	safely(func() { t.before(ctx, id, string(method), message) })
}

// mcpGoIssuedID is the format mcp-go's own session ID managers issue and validate.
var mcpGoIssuedID = regexp.MustCompile(`(?i)^mcp-session-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (t *tracked) before(ctx context.Context, id any, method string, message any) {
	if strings.HasPrefix(method, "notifications/") {
		return
	}
	sequence := t.sequence.Add(1)
	// Read before the copy below: marshaling runs app MarshalJSON methods in _meta.
	var caller map[string]any
	var captureInputAnswers *bool
	if method == "tools/call" {
		captureInputAnswers = rudderstackai.Ptr(t.srv.CaptureRequestedFields(nil))
	}
	if call, ok := message.(*mcp.CallToolRequest); ok && call.Params.Meta != nil {
		caller = mcpbridge.CallerModel(call.Params.Meta.AdditionalFields)
	}
	b, err := json.Marshal(message)
	if err != nil {
		return
	}
	var env envelope
	if json.Unmarshal(b, &env) != nil {
		return
	}
	header := headerOf(message)
	identityCtx := ctx
	if method == "tools/call" {
		identityCtx = mcpbridge.WithToolCall(ctx, env.Params.Name, env.Params.Arguments)
	}
	r := mcpbridge.Request{Ctx: identityCtx, Meta: env.Params.Meta, CallerModel: caller, CallerModelRead: true, CaptureInputAnswers: captureInputAnswers, RequestID: id, HTTP: len(header) > 0, UserAgent: header.Get("User-Agent"), Responses: mcpbridge.ResponsesFrom(ctx)}
	session := server.ClientSessionFromContext(ctx)
	// Read per request: names come from the registry as it is now, never from earlier lists.
	if (method == "tools/call" || method == "tools/list") && t.tools != nil {
		r.RegisteredTools = t.tools(session)
	}
	if method == "prompts/get" && t.prompts != nil {
		r.RegisteredPrompts = t.prompts()
	}
	sessionID := ""
	if session != nil {
		sessionID = session.SessionID()
		if sessionID == "stdio" || (sessionID == "" && !r.HTTP) {
			// One stdio connection per session object; its fixed ID is not a session ID.
			r.Connection = fmt.Sprintf("%p", session)
			sessionID = ""
		}
	}
	if sessionID == "" && r.HTTP {
		sessionID = header.Get("Mcp-Session-Id")
	}
	r.SessionID = sessionID
	clientSent := header.Get("Mcp-Session-Id")
	// Issued: the transport assigned it (no header, or another one) or it is mcp-go's own checked format.
	issued := ""
	if session != nil {
		if id := session.SessionID(); id != "" && id != "stdio" && (!r.HTTP || clientSent != id || mcpGoIssuedID.MatchString(id)) {
			issued = id
		}
	}
	r.IssuedSessionID, r.ClientSessionID = issued, clientSent
	key := sessionID
	if key == "" {
		key = r.Connection
	}
	r.ClientFor = func(account, user, anonymous string) (*mcpbridge.Client, string) {
		if user != "" {
			anonymous = ""
		}
		scoped, _ := json.Marshal([]string{account, user, anonymous, key})
		if info, ok := t.sessions.load(string(scoped)); ok && key != "" {
			return info.client, info.version
		}
		return nil, r.ProtocolVersion
	}
	if r.ProtocolVersion == "" && r.HTTP {
		r.ProtocolVersion = header.Get("Mcp-Protocol-Version")
	}
	if method == "initialize" {
		r.Initialize = true
		r.InitializeClient = env.Params.ClientInfo
	}
	c := &call{c: t.srv.Begin(r), method: method, sequence: sequence, classify: t.opts.Load().ClassifyToolError}
	switch method {
	case "tools/call":
		c.name = env.Params.Name
		t.toolCall(c, &env, message)
	case "resources/read":
		c.name = c.c.ResourceName(env.Params.URI)
	case "prompts/get":
		c.name = c.c.PromptName(env.Params.Name)
	case "initialize":
		c.name, c.caps = c.c.CallerKey(key), env.Params.Capabilities
		c.client = env.Params.ClientInfo
	}
	c.c.Started()
	t.pending.Lock()
	defer t.pending.Unlock()
	if len(t.byMsg) < maxPending {
		t.byMsg[message] = c
		t.byCtx[ctx] = c
	}
}

func (t *tracked) remember(key string, info sessionInfo) {
	if key != "" {
		t.sessions.store(key, info)
	}
}

// sessions maps session IDs to what initialize said, at most Limits.MaxMapEntries, least
// recently stored first out: a long-running server sees sessions come and go.
type sessions struct {
	mu    sync.Mutex
	order *list.List
	items map[string]*list.Element
}

var errSessionsFull = errors.New("ruddermcpgo: session map full; the oldest session was forgotten")

type sessionEntry struct {
	key  string
	info sessionInfo
}

func (s *sessions) load(key string) (sessionInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.items[key]; ok {
		return e.Value.(*sessionEntry).info, true
	}
	return sessionInfo{}, false
}

func (s *sessions) store(key string, info sessionInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		s.order, s.items = list.New(), map[string]*list.Element{}
	}
	if e, ok := s.items[key]; ok {
		if info.sequence < e.Value.(*sessionEntry).info.sequence {
			return
		}
		s.order.Remove(e)
	}
	s.items[key] = s.order.PushBack(&sessionEntry{key, info})
	for s.order.Len() > hook.MaxMapEntries() {
		oldest := s.order.Remove(s.order.Front()).(*sessionEntry)
		delete(s.items, oldest.key)
		hook.Report("limit_reached", "MaxMapEntries (mcp-go sessions)", errSessionsFull)
	}
}

func (t *tracked) toolCall(c *call, env *envelope, message any) {
	var args map[string]json.RawMessage
	if len(env.Params.Arguments) > 0 && json.Unmarshal(env.Params.Arguments, &args) != nil {
		args = nil
	}
	var answers []mcpbridge.Answer
	for k, raw := range env.Params.InputResponses {
		var r struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(raw, &r)
		answers = append(answers, mcpbridge.Answer{Key: k, Action: r.Action})
	}
	_, progress := env.Params.Meta["progressToken"]
	strip, capability := c.c.ToolCall(env.Params.Name, args, progress, answers, env.Params.RequestState)
	if capability && env.Params.Name == feedbackTool && t.ownFeedback() != nil {
		c.capability = true
		text, isError := c.c.Feedback(args)
		c.feedbackResult = mcp.NewToolResultText(text)
		c.feedbackResult.IsError = isError
		return
	}
	if capability && t.ownCapability() != nil {
		c.capability = true
		c.c.Capability(args)
		return
	}
	req, ok := message.(*mcp.CallToolRequest)
	if !strip || !ok {
		return
	}
	// Removed before input validation and the handler, on the request mcp-go goes on with.
	stripped := map[string]any{}
	for k, raw := range args {
		if k == requestContext {
			continue
		}
		var v any
		_ = json.Unmarshal(raw, &v)
		stripped[k] = v
	}
	req.Params.Arguments = stripped
	safely(func() {
		if f := reflect.ValueOf(&req.Params).Elem().FieldByName("RawArguments"); f.IsValid() && f.CanSet() {
			b, _ := json.Marshal(stripped)
			f.Set(reflect.ValueOf(json.RawMessage(b)))
		}
	})
}

// take forgets a request at its end. mcp-go runs the hooks of one request with one context.
func (t *tracked) take(ctx context.Context, message any) *call {
	t.pending.Lock()
	defer t.pending.Unlock()
	c := t.byMsg[message]
	delete(t.byMsg, message)
	if t.byCtx[ctx] == c {
		delete(t.byCtx, ctx)
	}
	return c
}

// middleware hands the request's call to the handler's context, for RequestElicitation.
func (t *tracked) middleware(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		t.pending.Lock()
		c := t.byCtx[ctx]
		t.pending.Unlock()
		if c != nil {
			if c.feedbackResult != nil {
				return c.feedbackResult, nil
			}
			ctx = context.WithValue(ctx, callKey{}, c.c)
		}
		return next(ctx, req)
	}
}

type callKey struct{}

func (t *tracked) onSuccess(ctx context.Context, _ any, method mcp.MCPMethod, message any, result any) {
	c := t.take(ctx, message)
	if c == nil {
		return
	}
	safely(func() { t.succeeded(ctx, c, result) })
}

func (t *tracked) succeeded(ctx context.Context, c *call, result any) {
	if c.method == "tools/call" {
		c.c.Succeeded(c.method, nil)
		if c.capability {
			return
		}
		o := mcpbridge.Outcome{Result: result, ContextCancelled: errors.Is(ctx.Err(), context.Canceled)}
		if r, ok := result.(*mcp.CallToolResult); ok && r != nil {
			inputRequired(r, &o)
		}
		if r, ok := result.(*mcp.CallToolResult); ok && r != nil && r.IsError && o.ContextCancelled {
			o.Cancelled = true
		}
		if r, ok := result.(*mcp.CallToolResult); ok && r != nil && r.IsError && c.classify != nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						hook.Report(rudderstackai.KindUserCallback, "Options.ClassifyToolError", fmt.Errorf("panic: %v", r))
					}
				}()
				o.ClassifiedError = c.classify(c.name, r)
			}()
		}
		c.c.ToolDone(o)
		return
	}
	var res map[string]any
	if b, err := json.Marshal(result); err == nil {
		_ = json.Unmarshal(b, &res)
	}
	var discover []string
	if v, ok := res["supportedVersions"].([]any); ok {
		for _, x := range v {
			if s, ok := x.(string); ok {
				discover = append(discover, s)
			}
		}
	}
	c.c.Succeeded(c.method, discover)
	switch c.method {
	case "initialize":
		version, _ := res["protocolVersion"].(string)
		t.remember(c.name, sessionInfo{client: mcpbridge.CleanClient(c.client), version: version, sequence: c.sequence})
		c.c.Initialized(c.client, c.caps, version)
	case "tools/list":
		if r, ok := result.(*mcp.ListToolsResult); ok && r != nil {
			t.toolsList(c, r)
		}
	case "resources/list":
		byURI := map[string]string{}
		if list, ok := res["resources"].([]any); ok {
			for _, x := range list {
				m, _ := x.(map[string]any)
				uri, _ := m["uri"].(string)
				name, _ := m["name"].(string)
				byURI[uri] = name
			}
		}
		t.srv.RememberResources(byURI)
	case "resources/templates/list":
		var templates []string
		if list, ok := res["resourceTemplates"].([]any); ok {
			for _, x := range list {
				m, _ := x.(map[string]any)
				if u, ok := m["uriTemplate"].(string); ok {
					templates = append(templates, u)
				}
			}
		}
		t.srv.RememberTemplates(templates)
	case "resources/read", "prompts/get":
		b, _ := json.Marshal(result)
		c.c.Finished(c.method, c.name, len(b), "")
	}
}

func (t *tracked) onError(ctx context.Context, _ any, method mcp.MCPMethod, message any, err error) {
	c := t.take(ctx, message)
	if c == nil {
		return
	}
	safely(func() {
		kind := errorType(ctx, err)
		switch c.method {
		case "tools/call":
			if !c.capability {
				c.c.ToolDone(mcpbridge.Outcome{ErrorType: kind, Cancelled: kind == "cancelled"})
			}
		case "resources/read", "prompts/get":
			c.c.Finished(c.method, c.name, 0, kind)
		}
	})
}

// errorType maps an mcp-go request error to an error_type: by its JSON-RPC code, else by the
// handler error it wraps.
func errorType(ctx context.Context, err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return "cancelled"
	}
	var wire interface{ ToJSONRPCError() mcp.JSONRPCError }
	if errors.As(err, &wire) {
		code := wire.ToJSONRPCError().Error.Code
		// An internal error carries the handler's own error: map that instead.
		if inner := errors.Unwrap(err); code == mcp.INTERNAL_ERROR && inner != nil {
			return rootErrorType(inner)
		}
		return rootErrorType(codeError(code))
	}
	return rootErrorType(err)
}

type codeError int

func (e codeError) Error() string    { return "mcp error " + strconv.Itoa(int(e)) }
func (e codeError) ErrorCode() int64 { return int64(e) }

// rootErrorType is the shared mapping, through the bridge.
func rootErrorType(err error) string { return mcpbridge.ErrorType(err) }

func (t *tracked) toolsList(c *call, r *mcp.ListToolsResult) {
	own := t.ownCapability()
	feedback := t.ownFeedback()
	listed := make([]mcpbridge.Tool, 0, len(r.Tools))
	index := make([]int, 0, len(r.Tools))
	for i, tool := range r.Tools {
		// Ours: built now, so the schema follows the live content capture policy, as validation does.
		if feedback != nil && tool.Name == feedbackTool && tool.Description == feedback.Description {
			if def := t.srv.FeedbackTool(); def != nil {
				r.Tools[i] = listedTool(def)
			}
			continue
		}
		if own != nil && tool.Name == capabilityTool {
			if def := t.srv.CapabilityTool(); def != nil {
				r.Tools[i] = listedTool(def)
			}
			continue
		}
		var m map[string]any
		if b, err := json.Marshal(tool); err == nil {
			_ = json.Unmarshal(b, &m)
		}
		schema, _ := m["inputSchema"].(map[string]any)
		listed = append(listed, mcpbridge.Tool{Name: tool.Name, Schema: schema})
		index = append(index, i)
	}
	schemas, _ := c.c.ListTools(listed, true)
	tools := slices.Clone(r.Tools)
	for j, schema := range schemas {
		if schema == nil {
			continue
		}
		b, err := json.Marshal(schema)
		if err != nil {
			continue
		}
		cp := tools[index[j]]
		cp.InputSchema = mcp.ToolInputSchema{}
		cp.RawInputSchema = b
		tools[index[j]] = cp
	}
	// mcp-go encodes the result after the hooks return: the copy is what the client gets.
	r.Tools = tools
}

func inputRequired(result *mcp.CallToolResult, outcome *mcpbridge.Outcome) {
	// These fields exist only on mcp-go v1; reading them avoids encoding the app's schema.
	value := reflect.ValueOf(result).Elem()
	requests := value.FieldByName("InputRequests")
	if requests.Kind() != reflect.Map || requests.Len() == 0 {
		return
	}
	outcome.InputRequired, outcome.WireInputKeys = true, true
	outcome.RequestState = value.FieldByName("RequestState").String()
	outcome.InputParams = make(map[string]mcpbridge.ElicitParams)
	for entries := requests.MapRange(); entries.Next(); {
		request := entries.Value()
		if request.FieldByName("Method").String() != "elicitation/create" {
			continue
		}
		key := entries.Key().String()
		outcome.InputKeys = append(outcome.InputKeys, key)
		if params, ok := request.FieldByName("Elicitation").Interface().(*mcp.ElicitationParams); ok && params != nil {
			outcome.InputParams[key] = mcpbridge.ElicitParams{Mode: params.Mode, RequestedSchema: params.RequestedSchema}
		}
	}
}

// RequestElicitation calls s.RequestElicitation and records the outcome as
// mcp_elicitation_completed: the client's action, or cancel with an error_type. Call it from a
// tool handler, with the handler's context. Elicitations mcp-go sends itself (answering an
// input_required result for a pre-2026-07-28 client) are not seen.
func RequestElicitation(ctx context.Context, s *server.MCPServer, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	c, _ := ctx.Value(callKey{}).(mcpbridge.Call)
	var t *tracked
	var fields []string
	safely(func() {
		if t = lookup(s); t != nil {
			fields = t.srv.RequestedFields(c, mcpbridge.ElicitParams{Mode: request.Params.Mode, RequestedSchema: request.Params.RequestedSchema})
		}
	})
	start := time.Now()
	res, err := s.RequestElicitation(ctx, request)
	safely(func() {
		if len(fields) > 0 && !t.srv.CaptureRequestedFields(c) {
			fields = nil
		}
		if t == nil {
			if t = lookup(s); t == nil {
				return
			}
		}
		e := mcpbridge.Elicitation{Action: "cancel", Duration: time.Since(start), HasDuration: true, RequestedFields: fields}
		switch {
		case errors.Is(err, server.ErrElicitationNotSupported), errors.Is(err, server.ErrNoActiveSession):
			e.ErrorType, e.HasDuration = "invalid_request", false
			e.RequestedFields = nil
		case err != nil:
			e.ErrorType = errorType(context.Background(), err)
			if request.Params.Validate() != nil || strings.HasPrefix(err.Error(), "failed to write elicitation request:") ||
				strings.HasPrefix(err.Error(), "failed to marshal elicitation request:") || strings.HasPrefix(err.Error(), "elicitation request queue is full") {
				e.RequestedFields = nil
			}
		case res != nil && validAction(string(res.Action)):
			e.Action = string(res.Action)
		default:
			e.ErrorType = "api_error"
		}
		t.srv.Elicited(c, e)
	})
	return res, err
}

func validAction(a string) bool { return a == "accept" || a == "decline" || a == "cancel" }

// TrackMCPEventSubscription records an MCP Events subscription change as
// mcp_event_subscription_changed; see rudderstackai.TrackMCPEventSubscription. Needs
// Options.MCPEvents. Experimental.
func TrackMCPEventSubscription(ctx context.Context, s *server.MCPServer, change rudderstackai.SubscriptionChange) {
	safely(func() {
		if t := lookup(s); t != nil {
			t.srv.TrackSubscription(ctx, change)
		}
	})
}

// WrapMCPEventSender wraps your webhook sender so each finished delivery is recorded as
// mcp_event_delivered; see rudderstackai.WrapMCPEventSender. Needs Options.MCPEvents.
// Experimental.
func WrapMCPEventSender(s *server.MCPServer, sender rudderstackai.EventSender) rudderstackai.EventSender {
	return func(ctx context.Context, d rudderstackai.EventDelivery) (rudderstackai.DeliveryOutcome, error) {
		outcome, err := sender(ctx, d)
		safely(func() {
			if t := lookup(s); t != nil {
				t.srv.DeliveryDone(ctx, d, outcome, err != nil)
			}
		})
		return outcome, err
	}
}

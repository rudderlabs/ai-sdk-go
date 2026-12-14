package rudderstackai

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rudderlabs/ai-sdk-go/internal/mcpbridge"
)

// instances are the wrapped go-sdk servers, without keeping them alive.
var instances weakMap[mcp.Server, *wrapped]

// sessionInfo is what the integration keeps per go-sdk session: the protocol version it
// negotiated at successful initialize, the client, and, for stdio and in-memory connections,
// the ID that scopes its call counters.
type sessionInfo struct {
	version    string
	connection string
	client     *mcpbridge.Client
	responses  *mcpbridge.Responses
	sequence   uint64
	callers    *boundedMap[sessionInfo]
	// seen and issued record, at the session's first request, whether the transport assigned
	// ss.ID() (the client's header was absent or different) rather than the client supplying it.
	seen, issued bool
}

var (
	sessions    weakMap[mcp.ServerSession, sessionInfo]
	connections atomic.Uint64
)

// WrapMCPServer tracks an MCP server built on github.com/modelcontextprotocol/go-sdk. Call it
// once at startup, before serving. It adds a receiving and a sending middleware; requests and
// responses pass through unchanged except for the enabled request_context argument (added to each
// tool's input schema and removed before the tool runs) and, when enabled, the
// request_capability (deprecated; use FeedbackRequests) or submit_feedback tool. Wrapping the same server again replaces its options.
//
// Counters, client windows and learned schemas belong to the server name (Options.ServerName,
// else the name the server was created with), shared by every server of that name in the
// process: a server built per request keeps counting.
//
// It returns an error for invalid options, such as a missing client or a declared tool event
// named with a reserved prefix.
func WrapMCPServer(server *mcp.Server, opts Options) error {
	if server == nil {
		return errors.New("rudderstackai: server is nil")
	}
	n, err := normalizeOptions(opts)
	if err != nil {
		return err
	}
	if w, ok := instances.get(server); ok {
		n.resolveName(w.opts.Load().reflectedName, w.opts.Load().rawVersion)
		w.opts.Store(n)
		return nil
	}
	n.resolveName(serverImpl(server))
	wp := weak.Make(server)
	w := &wrapped{tools: func() []mcpbridge.Tool {
		if s := wp.Value(); s != nil {
			return registeredTools(s)
		}
		return []mcpbridge.Tool{}
	}, prompts: func() []string {
		if s := wp.Value(); s != nil {
			return registeredPrompts(s)
		}
		return []string{}
	}}
	w.opts.Store(n)
	instances.update(server, func(*wrapped, bool) *wrapped { return w })
	server.AddReceivingMiddleware(w.receiving)
	server.AddSendingMiddleware(w.sending)
	return nil
}

// registeredTools snapshots go-sdk v1.8.0's tool registry; see registered.
func registeredTools(s *mcp.Server) (tools []mcpbridge.Tool) {
	items := registered[mcp.Tool](s, "tools", "tool")
	// Marshal outside the SDK lock: a schema can provide its own MarshalJSON.
	safely(func() {
		for _, tool := range items {
			schema, _ := toJSONValue(tool.InputSchema).(map[string]any)
			tools = append(tools, mcpbridge.Tool{Name: tool.Name, Schema: schema})
		}
	})
	return tools
}

// registeredPrompts lists the names in go-sdk v1.8.0's prompt registry.
func registeredPrompts(s *mcp.Server) (names []string) {
	for _, p := range registered[mcp.Prompt](s, "prompts", "prompt") {
		names = append(names, p.Name)
	}
	return names
}

// registered snapshots one of go-sdk v1.8.0's feature registries under its mutex. The SDK has
// neither a public getter nor a registration hook. Reflection confines this dependency on its
// internals to one fail-open reader: a changed layout reports no names, so names are unknown.
func registered[T any](s *mcp.Server, registryField, itemField string) (items []*T) {
	safely(func() {
		v := reflect.ValueOf(s).Elem()
		muField := v.FieldByName("mu")
		registry := v.FieldByName(registryField)
		if !muField.IsValid() || muField.Type() != reflect.TypeFor[sync.Mutex]() ||
			!registry.IsValid() || registry.Kind() != reflect.Pointer || registry.IsNil() {
			return
		}
		mu := (*sync.Mutex)(unsafe.Pointer(muField.UnsafeAddr()))
		mu.Lock()
		defer mu.Unlock()
		features := registry.Elem().FieldByName("features")
		if !features.IsValid() || features.Kind() != reflect.Map {
			return
		}
		for _, key := range features.MapKeys() {
			entry := features.MapIndex(key)
			if entry.Kind() != reflect.Pointer || entry.IsNil() {
				continue
			}
			field := entry.Elem().FieldByName(itemField)
			if !field.IsValid() || field.Type() != reflect.TypeFor[*T]() || field.IsNil() {
				continue
			}
			items = append(items, reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Interface().(*T))
		}
	})
	return items
}

// serverImpl reads the name and version the server was created with; the SDK has no getter.
func serverImpl(s *mcp.Server) (name, version string) {
	safely(func() {
		impl := reflect.ValueOf(s).Elem().FieldByName("impl")
		if !impl.IsValid() || impl.Kind() != reflect.Pointer || impl.IsNil() {
			return
		}
		name = impl.Elem().FieldByName("Name").String()
		version = impl.Elem().FieldByName("Version").String()
	})
	return name, version
}

// elicitFlagKey marks a context in which an elicitation/create request reached the client.
type elicitFlagKey struct{}

// handling is the state of one request between the two halves of the middleware.
type handling struct {
	rc      *reqCtx
	method  string
	name    string
	req     mcp.Request // replaces the request, when request_context was stripped
	reply   mcp.Result  // answers the request without calling the server
	init    *mcp.InitializeParams
	session *mcp.ServerSession
}

func (w *wrapped) receiving(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		var h *handling
		safely(func() { h = w.before(ctx, method, req) })
		if h == nil {
			return next(ctx, method, req)
		}
		if h.reply != nil {
			safely(func() { h.rc.Succeeded(method, nil) })
			return h.reply, nil
		}
		if h.req != nil {
			req = h.req
		}
		ctx = context.WithValue(ctx, reqCtxKey{}, h.rc)
		safely(h.rc.Started)
		res, err := next(ctx, method, req)
		// Read now: the transport may cancel the context after the call returned.
		ctxErr := ctx.Err()
		safely(func() {
			if replaced := w.after(h, res, err, ctxErr); replaced != nil {
				res = replaced
			}
		})
		return res, err
	}
}

// metaOf reads a request's _meta. Methods whose params may be omitted (ping, the list
// methods) arrive with a typed-nil Params, which reads as no _meta.
func metaOf(p mcp.Params) (meta map[string]any) {
	safely(func() {
		if p != nil && !reflect.ValueOf(p).IsNil() {
			meta = p.GetMeta()
		}
	})
	return meta
}

func (w *wrapped) before(ctx context.Context, method string, req mcp.Request) *handling {
	if strings.HasPrefix(method, "notifications/") {
		return nil
	}
	ss, _ := req.GetSession().(*mcp.ServerSession)
	extra := req.GetExtra()
	params := req.GetParams()
	if tool, ok := req.(*mcp.CallToolRequest); ok && tool.Params != nil {
		ctx = mcpbridge.WithToolCall(ctx, tool.Params.Name, tool.Params.Arguments)
	}
	meta := metaOf(params)
	r := mcpbridge.Request{Ctx: ctx, Meta: meta, CallerModelRead: true, RequestID: requestIDOf(ctx)}
	if method == "tools/call" { // read now: listing the registered tools below can run app schema marshalers
		r.CaptureInputAnswers = Ptr(w.CaptureRequestedFields(nil))
		r.CallerModel = callerModel(meta)
	}
	// Read per request: names come from the registry as it is now, never from earlier lists.
	if (method == "tools/call" || method == "tools/list") && w.tools != nil {
		r.RegisteredTools = w.tools()
	}
	if method == "prompts/get" && w.prompts != nil {
		r.RegisteredPrompts = w.prompts()
	}
	if extra != nil {
		r.Token = extra.TokenInfo
		r.HTTP = extra.Header != nil
		r.UserAgent = extra.Header.Get("User-Agent")
	}
	r.SessionID = sessionIDOf(ss, extra)
	r.Responses = mcpbridge.ResponsesFrom(ctx)
	var info sessionInfo
	var issued, header string
	if extra != nil && extra.Header != nil {
		header = extra.Header.Get("Mcp-Session-Id")
	}
	if ss != nil {
		info = sessions.update(ss, func(i sessionInfo, _ bool) sessionInfo {
			if !i.seen {
				i.seen, i.issued = true, ss.ID() != "" && header != ss.ID()
				i.responses = r.Responses
			}
			return i
		})
		if info.issued {
			issued = ss.ID()
		}
		r.ClientFor = func(account, user, anonymous string) (*mcpbridge.Client, string) {
			var known sessionInfo
			sessions.update(ss, func(i sessionInfo, _ bool) sessionInfo {
				if i.callers != nil {
					known, _ = i.callers.get(callerStateKey(account, user, anonymous))
				}
				return i
			})
			return known.client, known.version
		}
		if r.SessionID == "" && !r.HTTP {
			info = sessions.update(ss, func(i sessionInfo, _ bool) sessionInfo {
				if i.connection == "" {
					i.connection = strconv.FormatUint(connections.Add(1), 10)
				}
				return i
			})
			r.Connection = info.connection
		}
	}
	r.IssuedSessionID, r.ClientSessionID = issued, header
	r.ProtocolVersion = info.version
	if r.ProtocolVersion == "" && r.HTTP {
		r.ProtocolVersion = extra.Header.Get("Mcp-Protocol-Version")
	}
	if method == "initialize" {
		r.Initialize = true
		if init, ok := params.(*mcp.InitializeParams); ok && init.ClientInfo != nil {
			r.InitializeClient = &mcpbridge.Client{Name: init.ClientInfo.Name, Title: init.ClientInfo.Title, Version: init.ClientInfo.Version}
		}
	}
	rc := w.begin(r)
	h := &handling{rc: rc, method: method, session: ss}
	if method == "initialize" {
		h.init, _ = params.(*mcp.InitializeParams)
		return h
	}
	switch x := req.(type) {
	case *mcp.CallToolRequest:
		w.toolCall(h, x)
	case *mcp.ReadResourceRequest:
		h.name = rc.ResourceName(x.Params.URI)
	case *mcp.GetPromptRequest:
		h.name = rc.PromptName(x.Params.Name)
	}
	return h
}

func sessionIDOf(ss *mcp.ServerSession, extra *mcp.RequestExtra) string {
	if ss != nil {
		if id := ss.ID(); id != "" {
			return id
		}
	}
	if extra != nil && extra.Header != nil {
		return extra.Header.Get("Mcp-Session-Id")
	}
	return ""
}

func (w *wrapped) toolCall(h *handling, r *mcp.CallToolRequest) {
	p := r.Params
	h.name = p.Name
	var raw map[string]json.RawMessage
	if len(p.Arguments) > 0 && json.Unmarshal(p.Arguments, &raw) != nil {
		raw = nil
	}
	var answers []mcpbridge.Answer
	for k, v := range p.InputResponses {
		er, _ := v.(*mcp.ElicitResult)
		a := mcpbridge.Answer{Key: k}
		if er != nil {
			a.Action = er.Action
		}
		answers = append(answers, a)
	}
	_, progress := p.Meta["progressToken"]
	strip, capability := h.rc.ToolCall(p.Name, raw, progress, answers, p.RequestState)
	if capability {
		var reply string
		var isError bool
		if p.Name == feedbackTool {
			reply, isError = h.rc.Feedback(raw)
		} else {
			reply = h.rc.Capability(raw)
		}
		h.reply = &mcp.CallToolResult{IsError: isError, Content: []mcp.Content{&mcp.TextContent{Text: reply}}}
		return
	}
	if strip {
		delete(raw, requestContext)
		if stripped, err := json.Marshal(raw); err == nil {
			cp := *p
			cp.Arguments = stripped
			h.req = &mcp.CallToolRequest{Session: r.Session, Params: &cp, Extra: r.Extra}
		}
	}
}

func rememberInitialized(ss *mcp.ServerSession, client *mcpbridge.Client, version string, sequence uint64, caller string) {
	if ss == nil {
		return
	}
	sessions.update(ss, func(i sessionInfo, _ bool) sessionInfo {
		if i.callers == nil {
			i.callers = newBoundedMap[sessionInfo](cfg().limits.MaxMapEntries)
		}
		old, _ := i.callers.get(caller)
		if sequence > old.sequence {
			i.callers.set(caller, sessionInfo{version: version, client: cleanClient(client), sequence: sequence})
		}
		return i
	})
}

// idKeyType is the go-sdk's unexported context key type for the JSON-RPC request ID.
var idKeyType atomic.Pointer[reflect.Type]

// requestIDOf reads the raw JSON-RPC request ID the go-sdk stores in the request context (a
// string or int64; nil for none). Its key type is unexported, so it is found once by walking the
// context chain. Limit: the go-sdk decodes every numeric ID to int64 (fractions truncated, huge
// values overflowing) before any middleware runs and offers no hook on the raw message, so 1.5
// arrives as 1 and 1e21 as an out-of-range integer; the original number cannot be recovered.
func requestIDOf(ctx context.Context) (id any) {
	safely(func() {
		t := idKeyType.Load()
		if t == nil {
			found := findIDKeyType(ctx)
			if found == nil {
				return
			}
			idKeyType.Store(&found)
			t = &found
		}
		if v, ok := ctx.Value(reflect.Zero(*t).Interface()).(jsonrpc.ID); ok && v.IsValid() {
			id = v.Raw()
		}
	})
	return id
}

func findIDKeyType(ctx context.Context) reflect.Type {
	v := reflect.ValueOf(ctx)
	for range 1000 {
		for v.IsValid() && (v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer) {
			if v.IsNil() {
				return nil
			}
			v = v.Elem()
		}
		if !v.IsValid() || v.Kind() != reflect.Struct {
			return nil
		}
		if k := v.FieldByName("key"); k.IsValid() && k.Kind() == reflect.Interface && !k.IsNil() {
			t := k.Elem().Type()
			if t.Name() == "idContextKey" && t.PkgPath() == "github.com/modelcontextprotocol/go-sdk/mcp" {
				return t
			}
		}
		v = v.FieldByName("Context")
	}
	return nil
}

// failure is the error_type of a failed request, or "" when it succeeded. A request is
// cancelled only when it failed (an error, or an error result) while its context was cancelled:
// a call that succeeded stays a success.
func failure(err, ctxErr error, errorResult bool) (kind string, cancelled bool) {
	if err == nil && !errorResult {
		return "", false
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctxErr, context.Canceled) {
		return "cancelled", true
	}
	if err == nil {
		return "", false
	}
	return errorType(err), false
}

func (w *wrapped) after(h *handling, res mcp.Result, err, ctxErr error) mcp.Result {
	rc := h.rc
	var discover []string
	if r, ok := res.(*mcp.DiscoverResult); ok && r != nil {
		discover = r.SupportedVersions
	}
	if err == nil {
		rc.Succeeded(h.method, discover)
	}
	r, _ := res.(*mcp.CallToolResult)
	errType, cancelled := failure(err, ctxErr, r != nil && r.IsError)
	switch h.method {
	case "initialize":
		if r, ok := res.(*mcp.InitializeResult); ok && err == nil && r != nil {
			var client *mcpbridge.Client
			var caps any
			if h.init != nil {
				if ci := h.init.ClientInfo; ci != nil {
					client = &mcpbridge.Client{Name: ci.Name, Title: ci.Title, Version: ci.Version}
				}
				caps = h.init.Capabilities
			}
			rememberInitialized(h.session, client, r.ProtocolVersion, rc.sequence, rc.CallerKey())
			rc.Initialized(client, caps, r.ProtocolVersion)
		}
	case "tools/list":
		if r, ok := res.(*mcp.ListToolsResult); ok && err == nil && r != nil {
			return toolsList(rc, w, r)
		}
	case "resources/list":
		if r, ok := res.(*mcp.ListResourcesResult); ok && err == nil && r != nil {
			byURI := map[string]string{}
			for _, x := range r.Resources {
				if x != nil {
					byURI[x.URI] = x.Name
				}
			}
			w.RememberResources(byURI)
		}
	case "resources/templates/list":
		if r, ok := res.(*mcp.ListResourceTemplatesResult); ok && err == nil && r != nil {
			var templates []string
			for _, x := range r.ResourceTemplates {
				if x != nil {
					templates = append(templates, x.URITemplate)
				}
			}
			w.RememberTemplates(templates)
		}
	case "tools/call":
		o := mcpbridge.Outcome{ErrorType: errType, Cancelled: cancelled}
		if r, ok := res.(*mcp.CallToolResult); ok && r != nil && err == nil {
			o.Result = r
			if r.IsError && rc.opts.ClassifyToolError != nil {
				callback("Options.ClassifyToolError", func() error { o.ClassifiedError = rc.opts.ClassifyToolError(h.name, r); return nil })
			}
			if r.InputRequests != nil {
				o.InputRequired, o.RequestState = true, r.RequestState
				o.InputParams = map[string]mcpbridge.ElicitParams{}
				for key, ir := range r.InputRequests {
					if p, ok := ir.(*mcp.ElicitParams); ok {
						o.InputKeys = append(o.InputKeys, key)
						o.InputParams[key] = elicitParams(p)
					}
				}
			}
		}
		rc.ToolDone(o)
	case "resources/read", "prompts/get":
		size := 0
		if err == nil {
			size = byteSize(res)
		}
		rc.Finished(h.method, h.name, size, errType)
	}
	return nil
}

func (w *wrapped) sending(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "elicitation/create" {
			return next(ctx, method, req)
		}
		if flag, ok := ctx.Value(elicitFlagKey{}).(*atomic.Bool); ok {
			flag.Store(true)
		}
		var call mcpbridge.Call
		if rc := fromContext(ctx); rc != nil {
			call = rc
		}
		p, _ := req.GetParams().(*mcp.ElicitParams)
		params := elicitParams(p)
		var observed *mcpbridge.ElicitationWrite
		capture := w.CaptureRequestedFields(call)
		if form, ok := req.(*mcp.ServerRequest[mcp.Params]); ok && p != nil && params.Mode == "form" && p.RequestedSchema != nil {
			if info, _ := sessions.get(form.Session); info.responses != nil {
				observed = &mcpbridge.ElicitationWrite{Responses: info.responses, Schema: p.RequestedSchema}
				if capture {
					observed.Names = func(raw json.RawMessage) []string {
						return requestedFields(mcpbridge.ElicitParams{RequestedSchema: raw})
					}
				}
				copyParams, copyRequest := *p, *form
				copyParams.RequestedSchema, copyRequest.Params = observed, &copyParams
				req = &copyRequest
				defer observed.Finish()
			}
		}
		var fields []string
		if observed == nil && capture {
			safely(func() { fields = requestedFields(params) })
		}
		start := time.Now()
		res, err := next(ctx, method, req)
		capture = capture && w.CaptureRequestedFields(call)
		safely(func() {
			if observed != nil {
				fields = observed.Finish()
			} else if err != nil && strings.HasPrefix(err.Error(), `calling "elicitation/create": marshaling call parameters:`) {
				fields = nil
			}
			if !capture {
				fields = nil
			}
			e := mcpbridge.Elicitation{Duration: time.Since(start), HasDuration: true, Action: "cancel", RequestedFields: fields}
			r, _ := res.(*mcp.ElicitResult)
			switch {
			case err != nil:
				e.ErrorType = errorType(err)
			case r != nil && validAction(r.Action):
				e.Action = r.Action
			default:
				e.ErrorType = "api_error"
			}
			w.Elicited(call, e)
		})
		return res, err
	}
}

// Elicit calls session.Elicit and records an elicitation the session rejects before sending
// it, such as for a client without elicitation support (mcp_elicitation_completed with
// elicitation_action "cancel" and error_type "invalid_request"). Elicitations that reach the
// client are recorded by the wrapped server whether or not they go through Elicit.
func Elicit(ctx context.Context, session *mcp.ServerSession, params *mcp.ElicitParams) (*mcp.ElicitResult, error) {
	sent := &atomic.Bool{}
	res, err := session.Elicit(context.WithValue(ctx, elicitFlagKey{}, sent), params)
	if err != nil && !sent.Load() {
		safely(func() {
			if rc := fromContext(ctx); rc != nil {
				rc.w.Elicited(rc, mcpbridge.Elicitation{Action: "cancel", ErrorType: "invalid_request"})
			}
		})
	}
	return res, err
}

// elicitParams are the parts of go-sdk elicitation params that requested_fields reads.
func elicitParams(p *mcp.ElicitParams) mcpbridge.ElicitParams {
	if p == nil {
		return mcpbridge.ElicitParams{}
	}
	mode := p.Mode
	if mode == "" && (p.URL != "" || p.ElicitationID != "") {
		mode = "url" // as the go-sdk infers it
	}
	return mcpbridge.ElicitParams{Mode: mode, RequestedSchema: p.RequestedSchema}
}

// toolsList adds request_context and the enabled injected tool to a copy of a tools/list page.
func toolsList(rc *reqCtx, w *wrapped, r *mcp.ListToolsResult) mcp.Result {
	listed := make([]mcpbridge.Tool, 0, len(r.Tools))
	index := make([]int, 0, len(r.Tools))
	for i, t := range r.Tools {
		if t == nil {
			continue
		}
		schema, _ := toJSONValue(t.InputSchema).(map[string]any)
		listed = append(listed, mcpbridge.Tool{Name: t.Name, Schema: schema})
		index = append(index, i)
	}
	schemas, addCapability := rc.ListTools(listed, r.NextCursor == "")
	changed := false
	tools := slices.Clone(r.Tools)
	for j, schema := range schemas {
		if schema == nil {
			continue
		}
		cp := *tools[index[j]]
		cp.InputSchema = schema
		tools[index[j]] = &cp
		changed = true
	}
	def := w.CapabilityTool()
	if def == nil {
		def = w.FeedbackTool()
	}
	if addCapability && def != nil {
		tools = append(tools, &mcp.Tool{
			Name: def.Name, Title: def.Title, Description: def.Description, InputSchema: def.Schema,
			Annotations: &mcp.ToolAnnotations{
				Title: def.Annotations.Title, ReadOnlyHint: def.Annotations.ReadOnlyHint,
				DestructiveHint: &def.Annotations.DestructiveHint, IdempotentHint: def.Annotations.IdempotentHint,
				OpenWorldHint: &def.Annotations.OpenWorldHint,
			},
		})
		changed = true
	}
	if !changed {
		return nil
	}
	cp := *r
	cp.Tools = tools
	return &cp
}

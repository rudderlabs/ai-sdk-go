package rudderstackai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rudderlabs/ai-sdk-go/internal/mcpbridge"
)

// spec/fixtures/mcp-requested-fields-v0.1.json: requested_fields of an elicitation's params.
func TestMCPRequestedFieldsFixture(t *testing.T) {
	raw, err := os.ReadFile("spec/fixtures/mcp-requested-fields-v0.1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		MaxChars int `json:"max_chars"`
		MaxItems int `json:"max_items"`
		Cases    []struct {
			Name     string         `json:"name"`
			Params   map[string]any `json:"params"`
			Expected []string       `json:"expected"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.MaxChars != maxLabelLength || fixture.MaxItems != maxListItems {
		t.Fatalf("fixture limits %d/%d, SDK %d/%d", fixture.MaxChars, fixture.MaxItems, maxLabelLength, maxListItems)
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			p := mcpbridge.ElicitParams{Mode: str(tc.Params["mode"]), RequestedSchema: tc.Params["requestedSchema"]}
			if got := requestedFields(p); !slices.Equal(got, tc.Expected) || (got == nil) != (tc.Expected == nil) {
				t.Fatalf("requested_fields = %q, want %q", got, tc.Expected)
			}
		})
	}
}

func TestRequestedFieldsBuiltInRulesOnly(t *testing.T) {
	setupAI(t, WithRedaction(false), WithRedactHook(func(string) (string, error) { return "hooked", nil }))
	schema := map[string]any{"properties": map[string]any{"ann@example.com": map[string]any{}, "ok": map[string]any{}}}
	if got := requestedFields(mcpbridge.ElicitParams{RequestedSchema: schema}); !slices.Equal(got, []string{"ok"}) {
		t.Errorf("requested_fields = %q", got)
	}
	long := map[string]any{"properties": map[string]any{strings.Repeat("a", 32_001): map[string]any{}, "ok": map[string]any{}}}
	if got := requestedFields(mcpbridge.ElicitParams{RequestedSchema: long}); !slices.Equal(got, []string{"ok"}) {
		t.Errorf("a name over 32,000 code points: requested_fields = %q", got)
	}
}

// Known schema types can be read directly when no wire encoding is available.
func TestRequestedFieldsTypedSchemas(t *testing.T) {
	for _, schema := range []any{
		json.RawMessage(`{"type":"object","properties":{"b":{},"a":{"type":"string"}}}`),
		map[string]any{"properties": map[string]map[string]string{"b": {}, "a": {"type": "string"}}},
		&jsonschema.Schema{Properties: map[string]*jsonschema.Schema{"b": {}, "a": {Type: "string"}}},
	} {
		if got := requestedFields(mcpbridge.ElicitParams{RequestedSchema: schema}); !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("%T: requested_fields = %q", schema, got)
		}
	}
}

type panickingSchema struct{}

func (panickingSchema) MarshalJSON() ([]byte, error) { panic("app marshaler") }

// Names are sent as JSON encoding sends them; a schema that fails to encode, or an inferred
// URL-mode elicitation, gives none.
func TestRequestedFieldsEdgeInputs(t *testing.T) {
	invalid := map[string]any{"properties": map[string]any{"\xff": map[string]any{}, "\xfe": map[string]any{}, "ok": map[string]any{}}}
	if got := requestedFields(mcpbridge.ElicitParams{RequestedSchema: invalid}); !slices.Equal(got, []string{"ok", "\uFFFD"}) {
		t.Errorf("invalid UTF-8: requested_fields = %q", got)
	}
	if got := requestedFields(mcpbridge.ElicitParams{RequestedSchema: panickingSchema{}}); got != nil {
		t.Errorf("panicking schema: requested_fields = %q", got)
	}
	observer := mcpbridge.NewResponses()
	finish := observer.BeginElicitation(func(raw json.RawMessage) []string {
		return requestedFields(mcpbridge.ElicitParams{RequestedSchema: raw})
	})
	observer.DeliverJSON([]byte(`{"method":"elicitation/create","params":{"mode":"url","url":"https://example.com/connect","requestedSchema":{"properties":{"ok":{}}}}}`))
	if got := finish(); got != nil {
		t.Errorf("URL mode: requested_fields = %q", got)
	}
}

// Calls waiting under one key (here the same requestState) can't tell their retries apart.
func TestRequestedFieldsLeftOutForCallsUnderOneKeyAndCallsAfterThem(t *testing.T) {
	server := confirmServer("fields-overlap-mcp", 0)
	r := wrap(t, server, Options{CaptureContent: true})
	var cs *mcp.ClientSession
	var asked atomic.Int32
	charlieAsked, alphaDone, charlieDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	cs = connectRequestedFields(t, server, "", &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		switch asked.Add(1) {
		case 1: // Bravo waits under Alpha's key and retries first; Charlie asks before Alpha retries.
			callTool(t, cs, "confirm", map[string]any{}, nil)
			go func() {
				defer close(charlieDone)
				if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "confirm", Arguments: map[string]any{}}); err != nil {
					t.Errorf("charlie: %v", err)
				}
			}()
			<-charlieAsked
		case 3:
			close(charlieAsked)
			<-alphaDone
		}
		return &mcp.ElicitResult{Action: "decline"}, nil
	}}, nil)
	callTool(t, cs, "confirm", map[string]any{}, nil)
	close(alphaDone)
	<-charlieDone
	got := r.named("mcp_elicitation_completed")
	if len(got) != 3 {
		t.Fatalf("elicitations = %s", mustJSON(got))
	}
	for i, e := range got {
		if _, ok := e.Properties["requested_fields"]; ok {
			t.Errorf("elicitation %d: requested_fields of calls waiting under one key: %s", i, mustJSON(e))
		}
	}
}

// A rewrap that turns capture off stops names of questions already sent.
func TestRequestedFieldsNotSentOnceRewrappedWithoutCapture(t *testing.T) {
	for _, version := range []string{"2025-06-18", ""} {
		server := confirmServer("fields-rewrap-mcp", 0)
		r := wrap(t, server, Options{CaptureContent: true})
		cs := connectRequestedFields(t, server, version, &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "decline"}, WrapMCPServer(server, Options{Analytics: r, ContentCapture: &ContentCapture{Default: Ptr(false)}})
		}}, nil)
		callTool(t, cs, "confirm", map[string]any{}, nil)
		got := r.named("mcp_elicitation_completed")
		if len(got) != 1 || got[0].Properties["requested_fields"] != nil {
			t.Errorf("%q: elicitations = %s", version, mustJSON(got))
		}
	}
}

// Capture turned on after the question was sent gives no names.
func TestRequestedFieldsNeedCaptureWhenSent(t *testing.T) {
	server := confirmServer("fields-late-mcp", 0)
	r := wrap(t, server, Options{})
	t.Cleanup(func() { _ = Configure(WithCaptureContent(false)) })
	onThenDecline := &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		if err := Configure(WithCaptureContent(true)); err != nil {
			return nil, err
		}
		return &mcp.ElicitResult{Action: "decline"}, nil
	}}
	for _, tool := range []string{"ask_legacy", "confirm"} {
		for _, version := range []string{"2025-06-18", ""} {
			if err := Configure(WithCaptureContent(false)); err != nil {
				t.Fatal(err)
			}
			callTool(t, connectRequestedFields(t, server, version, onThenDecline, nil), tool, map[string]any{}, nil)
		}
	}
	got := r.named("mcp_elicitation_completed")
	if len(got) != 4 {
		t.Fatalf("elicitations = %s", mustJSON(got))
	}
	for i, e := range got {
		if _, ok := e.Properties["requested_fields"]; ok {
			t.Errorf("elicitation %d: requested_fields of a question sent with capture off: %s", i, mustJSON(e))
		}
	}
}

// requested_fields follows content capture's default only, on every elicitation path of the go-sdk.
func TestElicitationRequestedFields(t *testing.T) {
	hang := &mcp.ClientOptions{ElicitationHandler: func(ctx context.Context, _ *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		return &mcp.ElicitResult{Action: "accept"}, nil
	}}
	for _, tc := range []struct {
		name string
		opts Options
		want []string
	}{
		{"capture on", Options{CaptureContent: true}, []string{"ok"}},
		{"policy default on", Options{ContentCapture: &ContentCapture{Default: Ptr(true)}}, []string{"ok"}},
		{"capture off", Options{}, nil},
		{"per-kind keys only", Options{ContentCapture: &ContentCapture{CallReason: Ptr(true), ErrorMessage: Ptr(true), FeedbackText: Ptr(true)}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := confirmServer("fields-mcp", 100*time.Millisecond)
			r := wrap(t, server, tc.opts)
			// 2025-06-18: an answer to session.Elicit, to the go-sdk's own request for input
			// requests, a client without elicitation support and a server-side timeout.
			legacy := connectRequestedFields(t, server, "2025-06-18", elicitingClient("decline"), nil)
			callTool(t, legacy, "ask_legacy", map[string]any{}, nil)
			callTool(t, legacy, "confirm", map[string]any{}, nil)
			callTool(t, connect(t, server, "2025-06-18", nil), "ask_legacy", map[string]any{}, nil)
			callTool(t, connectRequestedFields(t, server, "2025-06-18", hang, nil), "ask_legacy", map[string]any{}, nil)
			// 2026-07-28: the retry that answers an input_required result.
			callTool(t, connectRequestedFields(t, server, "", elicitingClient("decline"), nil), "confirm", map[string]any{}, nil)
			got := r.named("mcp_elicitation_completed")
			if len(got) != 5 || got[2].Properties["error_type"] != "invalid_request" || got[3].Properties["error_type"] != "timeout" {
				t.Fatalf("elicitations = %s", mustJSON(got))
			}
			for i, e := range got {
				fields, present := e.Properties["requested_fields"]
				want := tc.want
				if i == 2 {
					want = nil
				}
				if present != (want != nil) || (present && !slices.Equal(fields.([]string), want)) {
					t.Errorf("elicitation %d: requested_fields = %v, want %q", i, fields, want)
				}
			}
			if strings.Contains(mustJSON(r.all()), "secret") {
				t.Error("question leaked")
			}
		})
	}
}

type countingElicitationSchema struct {
	calls   atomic.Int32
	marshal func()
}

func (schema *countingElicitationSchema) MarshalJSON() ([]byte, error) {
	index := schema.calls.Add(1)
	if schema.marshal != nil && index == 1 {
		schema.marshal()
	}
	return fmt.Appendf(nil, `{"type":"object","properties":{"field%d":{"type":"string","description":"a < b"}}}`, index), nil
}

func connectRequestedFields(t *testing.T, server *mcp.Server, version string, client *mcp.ClientOptions, writer func(net.Conn) io.WriteCloser) *mcp.ClientSession {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	var out io.WriteCloser = serverConn
	if writer != nil {
		out = writer(serverConn)
	}
	ctx, transport := ObserveMCPTransport(context.Background(), &mcp.IOTransport{Reader: serverConn, Writer: out})
	ss, err := server.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(testClientInfo, client).Connect(context.Background(), &mcp.IOTransport{Reader: clientConn, Writer: clientConn}, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestRequestedFieldsMatchSingleWireEncoding(t *testing.T) {
	for _, version := range []string{"2025-06-18", "2026-07-28"} {
		for _, capture := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/capture=%t", version, capture), func(t *testing.T) {
				schema := &countingElicitationSchema{}
				server := mcp.NewServer(&mcp.Implementation{Name: t.Name(), Version: "1"}, nil)
				server.AddTool(&mcp.Tool{Name: "ask", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					form := &mcp.ElicitParams{Message: "Question?", RequestedSchema: schema}
					if version == "2025-06-18" {
						_, err := Elicit(ctx, req.Session, form)
						return &mcp.CallToolResult{}, err
					}
					if len(req.Params.InputResponses) == 0 {
						return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"answer": form}}, nil
					}
					return &mcp.CallToolResult{}, nil
				})
				r := wrap(t, server, Options{CaptureContent: capture})
				if version == "2026-07-28" {
					tracked, _ := instances.get(server)
					schema.marshal = func() {
						state := tracked.state()
						state.Lock()
						defer state.Unlock()
						if state.inputRequired.size() != 1 {
							t.Error("question was not registered before the schema marshaler ran")
						}
					}
				}
				cs := connectRequestedFields(t, server, version, &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					properties := req.Params.RequestedSchema.(map[string]any)["properties"].(map[string]any)
					if len(properties) != 1 || properties["field1"] == nil {
						t.Errorf("client saw %v, want field1", properties)
					}
					return &mcp.ElicitResult{Action: "decline"}, nil
				}}, nil)
				callTool(t, cs, "ask", map[string]any{}, nil)
				if got := schema.calls.Load(); got != 1 {
					t.Errorf("MarshalJSON called %d times, want one", got)
				}
				fields, _ := r.props(t, "mcp_elicitation_completed")["requested_fields"].([]string)
				if capture && !slices.Equal(fields, []string{"field1"}) || !capture && fields != nil {
					t.Errorf("requested_fields = %v with capture %t", fields, capture)
				}
			})
		}
	}
}

func TestObservedElicitationKeepsSendingMiddlewareParams(t *testing.T) {
	for _, capture := range []bool{false, true} {
		t.Run(fmt.Sprint(capture), func(t *testing.T) {
			checkRequestedFieldsMiddleware(t, legacyProtocol, true, capture)
		})
	}
}

func TestRequestedFieldsRequireFinalMiddlewareSchema(t *testing.T) {
	t.Run("sending without observer", func(t *testing.T) {
		checkRequestedFieldsMiddleware(t, legacyProtocol, false, true)
	})
	for _, observe := range []bool{false, true} {
		t.Run(fmt.Sprintf("receiving/observe=%t", observe), func(t *testing.T) {
			checkRequestedFieldsMiddleware(t, protocol2026, observe, true)
		})
	}
}

func checkRequestedFieldsMiddleware(t *testing.T, version string, observe, capture bool) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: t.Name(), Version: "1"}, nil)
	filter := func(params *mcp.ElicitParams) {
		schema, ok := params.RequestedSchema.(map[string]any)
		if !ok {
			t.Errorf("middleware saw schema type %T, want map[string]any", params.RequestedSchema)
			return
		}
		properties := schema["properties"].(map[string]any)
		if properties["internal"] == nil || properties["visible"] == nil {
			t.Errorf("middleware saw %v, want internal and visible", properties)
		}
		delete(properties, "internal")
	}
	if version == legacyProtocol {
		server.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "elicitation/create" {
					filter(req.GetParams().(*mcp.ElicitParams))
				}
				return next(ctx, method, req)
			}
		})
	}
	server.AddTool(&mcp.Tool{Name: "ask", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		form := &mcp.ElicitParams{Message: "Question?", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
			"internal": map[string]any{"type": "boolean"}, "visible": map[string]any{"type": "boolean"},
		}}}
		if version == legacyProtocol {
			_, err := Elicit(ctx, req.Session, form)
			return &mcp.CallToolResult{}, err
		}
		if len(req.Params.InputResponses) == 0 {
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"answer": form}}, nil
		}
		return &mcp.CallToolResult{}, nil
	})
	r := wrap(t, server, Options{CaptureContent: capture})
	if version == protocol2026 {
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				result, err := next(ctx, method, req)
				if result, ok := result.(*mcp.CallToolResult); ok && result.InputRequests != nil {
					filter(result.InputRequests["answer"].(*mcp.ElicitParams))
				}
				return result, err
			}
		})
	}
	client := &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		properties := req.Params.RequestedSchema.(map[string]any)["properties"].(map[string]any)
		if len(properties) != 1 || properties["visible"] == nil {
			t.Errorf("client saw %v, want only visible", properties)
		}
		return &mcp.ElicitResult{Action: "decline"}, nil
	}}
	var cs *mcp.ClientSession
	if observe {
		cs = connectRequestedFields(t, server, version, client, nil)
	} else {
		cs = connect(t, server, version, client)
	}
	callTool(t, cs, "ask", nil, nil)
	var want []string
	if observe && capture {
		want = []string{"visible"}
	}
	fields, present := r.props(t, "mcp_elicitation_completed")["requested_fields"]
	if got, _ := fields.([]string); !slices.Equal(got, want) || present != (want != nil) {
		t.Errorf("requested_fields = %v, want %v", fields, want)
	}
}

type failedQuestionSchemaValue struct{ cancel context.CancelFunc }

func (value failedQuestionSchemaValue) MarshalJSON() ([]byte, error) {
	value.cancel()
	return nil, fmt.Errorf("cannot encode question")
}

func TestRequestedFieldsNotCachedWhenInputEncodingFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := mcp.NewServer(&mcp.Implementation{Name: t.Name(), Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "ask", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if len(req.Params.InputResponses) != 0 {
			return &mcp.CallToolResult{}, nil
		}
		return &mcp.CallToolResult{RequestState: "state", InputRequests: mcp.InputRequestMap{"answer": &mcp.ElicitParams{
			Message: "Question?", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"visible": failedQuestionSchemaValue{cancel}}},
		}}}, nil
	})
	r := wrap(t, server, Options{CaptureContent: true})
	cs := connect(t, server, protocol2026, nil)
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "ask"}); err == nil || ctx.Err() != context.Canceled {
		t.Fatalf("expected failed encode to cancel the call, got %v (%v)", err, ctx.Err())
	}
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask", RequestState: "state", InputResponses: mcp.InputResponseMap{
		"answer": &mcp.ElicitResult{Action: "cancel"},
	}}); err != nil {
		t.Fatal(err)
	}
	if props := r.props(t, "mcp_elicitation_completed"); props["elicitation_action"] != "cancel" || props["requested_fields"] != nil {
		t.Fatalf("failed encode exposed names: %v", props)
	}
}

func TestRequestedFieldsSuppressedForQuestionAlreadyPendingAtEviction(t *testing.T) {
	setupAI(t, WithLimits(Limits{MaxMapEntries: 2}))
	server := confirmServer(t.Name(), 0)
	r := wrap(t, server, Options{CaptureContent: true})
	tracked, _ := instances.get(server)
	observer := mcpbridge.NewResponses()
	t.Cleanup(observer.Close)
	for index, state := range []string{"older", "question-A", "evicts-older"} {
		id := int64(index + 1)
		call := tracked.begin(mcpbridge.Request{Ctx: context.Background(), Connection: "same", RequestID: id, Responses: observer})
		call.ToolCall("confirm", nil, false, nil, state)
		call.ToolDone(mcpbridge.Outcome{InputRequired: true, InputKeys: []string{"answer"}, RequestState: state})
		observer.DeliverJSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"requestState":%q,"inputRequests":{"answer":{"method":"elicitation/create","params":{"requestedSchema":{"properties":{"visible":{}}}}}}}}`, id, state)))
	}
	retry := tracked.begin(mcpbridge.Request{Ctx: context.Background(), Connection: "same"})
	retry.ToolCall("confirm", nil, false, []mcpbridge.Answer{{Key: "answer", Action: "decline"}}, "question-A")
	if props := r.props(t, "mcp_elicitation_completed"); props["elicitation_action"] != "decline" || props["request_id"] != "2" || props["requested_fields"] != nil {
		t.Fatalf("pending question should still correlate but not send names during cooldown: %v", props)
	}
}

func TestRequestedFieldsSuppressedAfterPendingEviction(t *testing.T) {
	setupAI(t, WithLimits(Limits{MaxMapEntries: 1}))
	server := mcp.NewServer(&mcp.Implementation{Name: t.Name(), Version: "1"}, nil)
	for _, tool := range []string{"same_key", "different_key"} {
		server.AddTool(&mcp.Tool{Name: tool, InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if len(req.Params.InputResponses) != 0 {
				return &mcp.CallToolResult{}, nil
			}
			var args struct{ Field string }
			_ = json.Unmarshal(req.Params.Arguments, &args)
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"answer": &mcp.ElicitParams{
				Message: args.Field, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{args.Field: map[string]any{"type": "boolean"}}},
			}}}, nil
		})
	}
	r := wrap(t, server, Options{CaptureContent: true})
	var cs *mcp.ClientSession
	charlieAsked, alphaDone, charlieDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	cs = connectRequestedFields(t, server, "2026-07-28", &mcp.ClientOptions{ElicitationHandler: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		switch req.Params.Message {
		case "alpha":
			if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "different_key", Arguments: map[string]any{"field": "bravo"}}); err != nil {
				return nil, err
			}
			go func() {
				defer close(charlieDone)
				if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "same_key", Arguments: map[string]any{"field": "charlie"}}); err != nil {
					t.Errorf("charlie: %v", err)
				}
			}()
			<-charlieAsked
		case "charlie":
			close(charlieAsked)
			<-alphaDone
		}
		return &mcp.ElicitResult{Action: "decline"}, nil
	}}, nil)
	callTool(t, cs, "same_key", map[string]any{"field": "alpha"}, nil)
	close(alphaDone)
	<-charlieDone
	events := r.named("mcp_elicitation_completed")
	if len(events) != 3 || events[1].Properties["elicitation_action"] != "decline" || events[1].Properties["requested_fields"] != nil {
		t.Fatalf("alpha's decline should have no names: %s", mustJSON(events))
	}
}

func TestRequestedFieldsSuppressedAfterServerEviction(t *testing.T) {
	setupAI(t, WithLimits(Limits{MaxMapEntries: 1}))
	server := confirmServer(t.Name(), 0)
	r := wrap(t, server, Options{CaptureContent: true})
	tracked, _ := instances.get(server)
	original := servers.m
	servers.m = newBoundedMap[*serverState](1)
	t.Cleanup(func() {
		servers.m = original
		servers.suppressInputNamesUntil.Store(nil)
	})
	const requestState = "same-state"
	observer := mcpbridge.NewResponses()
	t.Cleanup(observer.Close)
	call := func(answers []mcpbridge.Answer) *reqCtx {
		rc := tracked.begin(mcpbridge.Request{Ctx: context.Background(), Connection: "same", RequestID: int64(1), Responses: observer})
		rc.ToolCall("confirm", nil, false, answers, requestState)
		return rc
	}
	ask := func(mode string) {
		call(nil).ToolDone(mcpbridge.Outcome{InputRequired: true, InputKeys: []string{"answer"}, RequestState: requestState})
		observer.DeliverJSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"requestState":%q,"inputRequests":{"answer":{"method":"elicitation/create","params":{"mode":%q,"requestedSchema":{"properties":{"visible":{}}}}}}}}`, requestState, mode)))
	}
	ask("url")
	stateFor(t.Name() + "-other")
	ask("form")
	call([]mcpbridge.Answer{{Key: "answer", Action: "decline"}})
	props := r.props(t, "mcp_elicitation_completed")
	if props["elicitation_action"] != "decline" || props["requested_fields"] != nil {
		t.Fatalf("URL decline must not carry the later form's names: %v", props)
	}
}

func TestRequestedFieldsSuppressedAfterSharedKeyEviction(t *testing.T) {
	setupAI(t, WithLimits(Limits{MaxMapEntries: 1}))
	server := confirmServer(t.Name(), 0)
	r := wrap(t, server, Options{CaptureContent: true})
	tracked, _ := instances.get(server)
	observer := mcpbridge.NewResponses()
	t.Cleanup(observer.Close)
	call := func(state string, answers []mcpbridge.Answer) *reqCtx {
		rc := tracked.begin(mcpbridge.Request{Ctx: context.Background(), Connection: "same", RequestID: int64(1), Responses: observer})
		rc.ToolCall("confirm", nil, false, answers, state)
		return rc
	}
	ask := func(state string) {
		call(state, nil).ToolDone(mcpbridge.Outcome{InputRequired: true, InputKeys: []string{"answer"}, RequestState: state})
		observer.DeliverJSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"requestState":%q,"inputRequests":{"answer":{"method":"elicitation/create","params":{"requestedSchema":{"properties":{"visible":{}}}}}}}}`, state)))
	}
	answer := []mcpbridge.Answer{{Key: "answer", Action: "decline"}}
	// Consume each pending entry before switching keys, so only a shared-key marker is evicted.
	for _, state := range []string{"alpha", "bravo"} {
		ask(state)
		ask(state)
		call(state, answer)
	}
	ask("charlie")
	call("charlie", answer)
	events := r.named("mcp_elicitation_completed")
	if len(events) != 3 || events[2].Properties["requested_fields"] != nil {
		t.Fatalf("charlie should have no names after a shared-key eviction: %s", mustJSON(events))
	}
}

type failedQuestionWriter struct{ net.Conn }

func (w failedQuestionWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), `"method":"elicitation/create"`) {
		return 0, context.DeadlineExceeded
	}
	return w.Conn.Write(p)
}

func TestRequestedFieldsOmittedOnLegacyWriteTimeout(t *testing.T) {
	server := confirmServer(t.Name(), time.Second)
	r := wrap(t, server, Options{CaptureContent: true})
	cs := connectRequestedFields(t, server, "2025-06-18", elicitingClient("decline"), func(conn net.Conn) io.WriteCloser {
		return failedQuestionWriter{conn}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "ask_legacy", Arguments: map[string]any{}})
	props := r.props(t, "mcp_elicitation_completed")
	if props["elicitation_action"] != "cancel" || props["requested_fields"] != nil {
		t.Fatalf("timed-out write: %v", props)
	}
}

func TestRequestedFieldsOmittedOnUnacceptedInputRequired(t *testing.T) {
	for _, outcome := range []string{"write error", "connection close", "observer timeout"} {
		t.Run(outcome, func(t *testing.T) {
			originalTimeout := mcpbridge.ResponseTimeout
			mcpbridge.ResponseTimeout = 20 * time.Millisecond
			defer func() { mcpbridge.ResponseTimeout = originalTimeout }()
			server := confirmServer(t.Name(), 0)
			r := wrap(t, server, Options{CaptureContent: true})
			tracked, _ := instances.get(server)
			observer := mcpbridge.NewResponses()
			first := tracked.begin(mcpbridge.Request{Ctx: context.Background(), Connection: "same", RequestID: int64(1), Responses: observer})
			first.ToolCall("confirm", nil, false, nil, "")
			first.ToolDone(mcpbridge.Outcome{InputRequired: true, InputKeys: []string{"answer"}})
			switch outcome {
			case "write error":
				observer.FailJSON([]byte(`{"jsonrpc":"2.0","id":1,"result":{"inputRequests":{"answer":{"method":"elicitation/create","params":{"requestedSchema":{"properties":{"private_field":{}}}}}}}}`))
			case "connection close":
				observer.Close()
			}
			retry := tracked.begin(mcpbridge.Request{Ctx: context.Background(), Connection: "same", RequestID: int64(2)})
			retry.ToolCall("confirm", nil, false, []mcpbridge.Answer{{Key: "answer", Action: "cancel"}}, "")
			props := r.props(t, "mcp_elicitation_completed")
			if props["elicitation_action"] != "cancel" || props["request_id"] != "1" || props["requested_fields"] != nil {
				t.Fatalf("unaccepted question lost correlation or exposed names: %v", props)
			}
		})
	}
}

type captureChangingError func()

func (change captureChangingError) Error() string {
	change()
	return context.Canceled.Error()
}

func (captureChangingError) Unwrap() error { return context.Canceled }

func TestRequestedFieldsNeedCaptureAtAnswerArrival(t *testing.T) {
	for _, protocol := range []string{protocol2026, legacyProtocol} {
		t.Run(protocol, func(t *testing.T) {
			setupAI(t, WithCaptureContent(true))
			server := confirmServer(t.Name(), 0)
			r := wrap(t, server, Options{})
			tracked, _ := instances.get(server)
			setCapture := func(on bool) {
				if err := Configure(WithCaptureContent(on)); err != nil {
					t.Fatal(err)
				}
			}
			action := "decline"
			if protocol == protocol2026 {
				observer := mcpbridge.NewResponses()
				t.Cleanup(observer.Close)
				first := tracked.begin(mcpbridge.Request{Ctx: context.Background(), Connection: "same", RequestID: int64(1), Responses: observer})
				first.ToolCall("confirm", nil, false, nil, "")
				first.ToolDone(mcpbridge.Outcome{InputRequired: true, InputKeys: []string{"answer"}})
				setCapture(false)
				retry := tracked.begin(mcpbridge.Request{Ctx: context.Background(), Connection: "same", ClientFor: func(_, _, _ string) (*mcpbridge.Client, string) {
					setCapture(true)
					observer.DeliverJSON([]byte(`{"jsonrpc":"2.0","id":1,"result":{"inputRequests":{"answer":{"method":"elicitation/create","params":{"requestedSchema":{"properties":{"form_field":{}}}}}}}}`))
					return nil, ""
				}})
				retry.ToolCall("confirm", nil, false, []mcpbridge.Answer{{Key: "answer", Action: action}}, "")
			} else {
				action = "cancel"
				observer := mcpbridge.NewResponses()
				session := new(mcp.ServerSession)
				sessions.update(session, func(sessionInfo, bool) sessionInfo { return sessionInfo{responses: observer} })
				send := tracked.sending(func(context.Context, string, mcp.Request) (mcp.Result, error) {
					observer.DeliverJSON([]byte(`{"method":"elicitation/create","params":{"mode":"form","requestedSchema":{"properties":{"form_field":{}}}}}`))
					setCapture(false)
					return nil, captureChangingError(func() { setCapture(true) })
				})
				_, _ = send(context.Background(), "elicitation/create", &mcp.ServerRequest[*mcp.ElicitParams]{Session: session})
			}
			props := r.props(t, "mcp_elicitation_completed")
			if props["elicitation_action"] != action || props["requested_fields"] != nil {
				t.Fatalf("capture was off at answer arrival: %v", props)
			}
		})
	}
}

// Names kept while capture was on are not sent once it is off, on both protocol revisions.
func TestRequestedFieldsNotSentOnceCaptureIsOff(t *testing.T) {
	server := confirmServer("fields-off-mcp", 0)
	r := wrap(t, server, Options{})
	t.Cleanup(func() { _ = Configure(WithCaptureContent(false)) })
	offThenDecline := &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		if err := Configure(WithCaptureContent(false)); err != nil {
			return nil, err
		}
		return &mcp.ElicitResult{Action: "decline"}, nil
	}}
	for _, version := range []string{"2025-06-18", ""} {
		if err := Configure(WithCaptureContent(true)); err != nil {
			t.Fatal(err)
		}
		callTool(t, connectRequestedFields(t, server, version, offThenDecline, nil), "confirm", map[string]any{}, nil)
	}
	got := r.named("mcp_elicitation_completed")
	if len(got) != 2 {
		t.Fatalf("elicitations = %s", mustJSON(got))
	}
	for i, e := range got {
		if _, ok := e.Properties["requested_fields"]; ok {
			t.Errorf("elicitation %d: requested_fields sent with capture off: %s", i, mustJSON(e))
		}
	}
}

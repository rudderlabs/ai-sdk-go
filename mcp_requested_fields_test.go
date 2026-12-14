package rudderstackai

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// A schema the app builds with its own types is read as the library sends it.
func TestRequestedFieldsTypedSchemas(t *testing.T) {
	for _, schema := range []any{
		json.RawMessage(`{"type":"object","properties":{"b":{},"a":{"type":"string"}}}`),
		map[string]any{"properties": map[string]map[string]string{"b": {}, "a": {"type": "string"}}},
		struct {
			Properties map[string]any `json:"properties"`
		}{map[string]any{"b": nil, "a": nil}},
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
	form := map[string]any{"properties": map[string]any{"ok": map[string]any{}}}
	if got := requestedFields(elicitParams(&mcp.ElicitParams{URL: "https://example.com/connect", RequestedSchema: form})); got != nil {
		t.Errorf("inferred URL mode: requested_fields = %q", got)
	}
}

// Calls waiting under one key (here the same requestState) can't tell their retries apart.
func TestRequestedFieldsLeftOutForCallsUnderOneKeyAndCallsAfterThem(t *testing.T) {
	server := confirmServer("fields-overlap-mcp", 0)
	r := wrap(t, server, Options{CaptureContent: true})
	var cs *mcp.ClientSession
	var asked atomic.Int32
	charlieAsked, alphaDone, charlieDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	cs = connect(t, server, "", &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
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
	}})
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
		cs := connect(t, server, version, &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "decline"}, WrapMCPServer(server, Options{Analytics: r, ContentCapture: &ContentCapture{Default: Ptr(false)}})
		}})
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
			callTool(t, connect(t, server, version, onThenDecline), tool, map[string]any{}, nil)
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
			legacy := connect(t, server, "2025-06-18", elicitingClient("decline"))
			callTool(t, legacy, "ask_legacy", map[string]any{}, nil)
			callTool(t, legacy, "confirm", map[string]any{}, nil)
			callTool(t, connect(t, server, "2025-06-18", nil), "ask_legacy", map[string]any{}, nil)
			callTool(t, connect(t, server, "2025-06-18", hang), "ask_legacy", map[string]any{}, nil)
			// 2026-07-28: the retry that answers an input_required result.
			callTool(t, connect(t, server, "", elicitingClient("decline")), "confirm", map[string]any{}, nil)
			got := r.named("mcp_elicitation_completed")
			if len(got) != 5 || got[2].Properties["error_type"] != "invalid_request" || got[3].Properties["error_type"] != "timeout" {
				t.Fatalf("elicitations = %s", mustJSON(got))
			}
			for i, e := range got {
				fields, present := e.Properties["requested_fields"]
				if present != (tc.want != nil) || (present && !slices.Equal(fields.([]string), tc.want)) {
					t.Errorf("elicitation %d: requested_fields = %v, want %q", i, fields, tc.want)
				}
			}
			if strings.Contains(mustJSON(r.all()), "secret") {
				t.Error("question leaked")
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
		callTool(t, connect(t, server, version, offThenDecline), "confirm", map[string]any{}, nil)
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

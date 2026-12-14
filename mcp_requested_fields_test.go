package rudderstackai

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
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

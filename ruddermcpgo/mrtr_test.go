//go:build mcpgo_v1

// Multi round-trip requests (input_required) exist from mcp-go v1.0. go.mod requires the oldest
// supported version, v0.55.1; the CI job that tests the latest mcp-go runs with -tags mcpgo_v1.

package ruddermcpgo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
)

// A 2026-07-28 tool that needs confirmation returns input_required; the client's retry answers.
func TestInputRequired2026(t *testing.T) {
	s := server.NewMCPServer("confirm-mcp", "2.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcp.NewTool("confirm"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if answer := server.ElicitationResponse(req.Params.InputResponses, "ok"); answer != nil {
			return mcp.NewToolResultText("done: " + string(answer.Action)), nil
		}
		return server.NewInputRequestBuilder("state-1").Elicit("ok", mcp.ElicitationParams{
			Message: "Create the secret audience?", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		}).ToolResult(), nil
	})
	r := wrap(t, s, Options{})
	cs := connectHTTP(t, s, "", &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		return &sdk.ElicitResult{Action: "decline", Content: map[string]any{}}, nil
	}})
	if got := cs.InitializeResult().ProtocolVersion; got != "2026-07-28" {
		t.Fatalf("negotiated %s", got)
	}
	res := callTool(t, cs, "confirm", map[string]any{}, sdk.Meta{metaInteractionID: "7d0c4f2e-1b3a-4c5d-8e6f-0a1b2c3d4e26"})
	if text := res.Content[0].(*sdk.TextContent).Text; text != "done: decline" {
		t.Fatalf("result = %s", text)
	}
	calls := r.named("mcp_tool_called")
	if len(calls) != 1 {
		t.Fatalf("mcp_tool_called = %d, want 1 (the input_required leg sends none): %v", len(calls), r.names())
	}
	if _, ok := calls[0].Properties["retry_count"]; ok {
		t.Error("retry_count on the retry that answers the server")
	}
	p := r.props(t, "mcp_elicitation_completed")
	if p["elicitation_action"] != "decline" || p["tool_name"] != "confirm" || p["interaction_id"] != "7d0c4f2e-1b3a-4c5d-8e6f-0a1b2c3d4e26" || p["duration_ms"] == nil {
		t.Errorf("elicitation = %v", p)
	}
	if p["request_id"] == nil || p["request_id"] == calls[0].Properties["request_id"] {
		t.Errorf("request_id = %v, want the original request's", p["request_id"])
	}
}

// The retry carries the input_required elicitation's requested_fields only with content capture's default on.
func TestInputRequired2026RequestedFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
		want []string
	}{
		{"capture on", Options{CaptureContent: true}, []string{"ok"}},
		{"capture off", Options{}, nil},
		{"per-kind keys only", Options{ContentCapture: &rudderstackai.ContentCapture{CallReason: rudderstackai.Ptr(true)}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := server.NewMCPServer("confirm-fields-mcp-"+tc.name, "2.0.0", server.WithToolCapabilities(true))
			s.AddTool(mcp.NewTool("confirm"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if server.ElicitationResponse(req.Params.InputResponses, "ok") != nil {
					return mcp.NewToolResultText("done"), nil
				}
				return server.NewInputRequestBuilder("state-1").Elicit("ok", mcp.ElicitationParams{
					Message: "Create the secret audience?", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}},
				}).ToolResult(), nil
			})
			r := wrap(t, s, tc.opts)
			cs := connectHTTP(t, s, "", &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
				return &sdk.ElicitResult{Action: "decline", Content: map[string]any{}}, nil
			}})
			callTool(t, cs, "confirm", map[string]any{}, nil)
			fields, present := r.props(t, "mcp_elicitation_completed")["requested_fields"]
			if present != (tc.want != nil) || (present && !slices.Equal(fields.([]string), tc.want)) {
				t.Errorf("requested_fields = %v, want %q", fields, tc.want)
			}
			if strings.Contains(mustJSON(r.all()), "secret") {
				t.Error("question leaked")
			}
		})
	}
}

// A 2026-07-28 request with a name or email in Mcp-Session-Id sends no mcp_session_id.
func TestMCPSessionID2026RejectedHeader(t *testing.T) {
	s := workspaceServer(t.Name(), nil)
	r := wrap(t, s, Options{})
	ts := httptest.NewServer(server.NewStreamableHTTPServer(s, server.WithStateLess(true)))
	defer ts.Close()
	cs, err := sdk.NewClient(testClient, nil).Connect(context.Background(),
		&sdk.StreamableClientTransport{Endpoint: ts.URL, DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: headerTransport{sessionEmail}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	if got := cs.InitializeResult().ProtocolVersion; got != "2026-07-28" {
		t.Fatalf("negotiated %s", got)
	}
	callTool(t, cs, "list_destinations", map[string]any{"workspace_id": "w"}, nil)
	for _, e := range r.all() {
		if _, ok := e.Properties["mcp_session_id"]; ok {
			t.Errorf("%s sent mcp_session_id = %v", e.Event, e.Properties["mcp_session_id"])
		}
	}
	if len(r.named("mcp_tool_called")) != 1 {
		t.Errorf("events = %v", r.names())
	}
}

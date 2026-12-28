package ruddermcpgo

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	ai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/mcpbridge"
)

func TestObservedRuleBudgetCutKeepsSiblings(t *testing.T) {
	for _, transport := range []string{"stdio", "http", "sse"} {
		for _, capture := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/capture=%t", transport, capture), func(t *testing.T) {
				handler := map[string]any{"keep": true, "row": "private"}
				s := server.NewMCPServer("rule-budget", "1", server.WithToolCapabilities(true))
				s.AddTool(mcp.NewTool("lookup"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{StructuredContent: handler}, nil
				})
				rule := ai.ToolEventRule{Event: "done", Properties: func(map[string]any, any) map[string]any {
					handler["row"] = "changed"
					return map[string]any{"a_pad": make([]any, 300), "picked": handler, "z_tail": true}
				}}
				recorder := wrap(t, s, Options{CaptureContent: capture, EventRules: ai.EventRules{Tools: map[string]ai.ToolEventRule{"lookup": rule}}})
				handle := func(ctx context.Context, out io.Writer) {
					if reply := s.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`)); reply == nil {
						t.Fatal("handler failed")
					}
					if transport == "sse" {
						if _, err := io.WriteString(out, "data: "); err != nil {
							t.Fatal(err)
						}
					}
					delivered := map[string]any{"keep": true, "row": make([]any, 99_800)}
					if err := json.NewEncoder(out).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": &mcp.CallToolResult{
						Content: []mcp.Content{}, StructuredContent: delivered,
					}}); err != nil {
						t.Fatal(err)
					}
					if transport == "sse" {
						if _, err := io.WriteString(out, "\n"); err != nil {
							t.Fatal(err)
						}
					}
				}
				if transport == "stdio" {
					ctx, _, out := ObserveStdio(t.Context(), strings.NewReader(""), io.Discard)
					defer mcpbridge.ResponsesFrom(ctx).Close()
					handle(ctx, out)
				} else {
					ObserveHTTP(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
						if transport == "sse" {
							out.Header().Set("Content-Type", "text/event-stream")
						}
						handle(req.Context(), out)
					})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
				}
				props := recorder.props(t, "done")
				if got := mustJSON(props["picked"]); got != `{"keep":true}` {
					t.Errorf("picked = %s, want only the delivered sibling", got)
				}
				if _, present := props["z_tail"]; present {
					t.Error("z_tail must be omitted: the delivered walk spent the budget")
				}
			})
		}
	}
}

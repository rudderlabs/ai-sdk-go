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

type ruleWireSerializer struct{ calls *int }

func (value ruleWireSerializer) MarshalJSON() ([]byte, error) {
	*value.calls++
	return []byte(`"wire"`), nil
}

type ruleWireTextKey struct{ calls *int }

func (key ruleWireTextKey) MarshalText() ([]byte, error) {
	*key.calls++
	return []byte("key"), nil
}

func TestObservedRuleSerializerByteTransports(t *testing.T) {
	for _, transport := range []string{"stdio", "http", "sse"} {
		for _, capture := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/capture=%t", transport, capture), func(t *testing.T) {
				wireCalls, removedCalls, keyCalls := 0, 0, 0
				var wireValue any = ruleWireSerializer{&wireCalls}
				removed := &ruleWireSerializer{&removedCalls}
				handler := map[string]any{"wire": wireValue, "removed": removed, "removedMap": map[ruleWireTextKey]any{{&keyCalls}: true}, "keep": true}
				s := server.NewMCPServer("rule-serializer", "1", server.WithToolCapabilities(true))
				s.AddTool(mcp.NewTool("lookup"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{StructuredContent: handler}, nil
				})
				r := wrap(t, s, Options{CaptureContent: capture, EventRules: ai.EventRules{Tools: map[string]ai.ToolEventRule{
					"lookup": {Event: "done", Properties: func(map[string]any, any) map[string]any {
						return map[string]any{"picked": wireValue, "handler": handler}
					}},
				}}})
				handle := func(ctx context.Context, out io.Writer) {
					if reply := s.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`)); reply == nil {
						t.Fatal("handler failed")
					}
					wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": &mcp.CallToolResult{
						Content: []mcp.Content{}, StructuredContent: map[string]any{"keep": true, "wire": wireValue},
					}})
					if err != nil {
						t.Fatal(err)
					}
					if transport == "sse" {
						wire = append(append([]byte("data: "), wire...), '\n')
					}
					if _, err := out.Write(append(wire, '\n')); err != nil {
						t.Fatal(err)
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
				props := r.props(t, "done")
				if _, sent := props["picked"]; sent || mustJSON(props["handler"]) != `{"keep":true}` || wireCalls != 1 || removedCalls != 0 {
					t.Errorf("picked = %v, handler = %v, serializer calls = %d/%d; want only keep and 1/0", props["picked"], props["handler"], wireCalls, removedCalls)
				}
				if keyCalls != 0 {
					t.Errorf("removed map key serializer ran %d times; want 0", keyCalls)
				}
			})
		}
	}
}

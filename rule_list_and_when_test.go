package rudderstackai

import (
	"context"
	"fmt"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolRuleAppliesDeletionsInReorderedList(t *testing.T) {
	first := map[string]any{"id": "A", "note": "first"}
	second := map[string]any{"id": "B", "note": "second"}
	items := []any{first, second}
	rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
		delete(first, "note")
		items[0], items[1] = items[1], items[0]
		return map[string]any{"items": items}
	}}
	recorder := setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"items": items}, Result: "ok", Error: Ptr(false)})
	interaction.End(EndOptions{})
	if got, want := mustJSON(recorder.props(t, rule.Event)["items"]), `[{"id":"B","note":"second"},{"id":"A"}]`; got != want {
		t.Errorf("items = %s, want %s", got, want)
	}
}

func TestObservedMCPRuleDoesNotExposeDetachedHandlerValues(t *testing.T) {
	for _, capture := range []bool{true, false} {
		for _, name := range []string{"shortened_list", "shared_info"} {
			t.Run(fmt.Sprintf("%s/capture=%t", name, capture), func(t *testing.T) {
				setupAI(t)
				type row struct{ Info map[string]any }
				private := map[string]any{"label": "PRIVATE_CANARY"}
				public := map[string]any{"label": "PUBLIC"}
				var handler, delivered any
				var detach func()
				if name == "shortened_list" {
					items := []any{private, public}
					handler, delivered = items, []any{public}
					detach = func() { items[0] = nil }
				} else {
					rows := map[string]row{"a": {Info: map[string]any{"child": private}}}
					handler = rows
					delivered = map[string]row{"a": {Info: map[string]any{"child": public}}}
					detach = func() { delete(rows["a"].Info, "child") }
				}
				server := mcp.NewServer(&mcp.Implementation{Name: "rule-pairing", Version: "1"}, nil)
				server.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{StructuredContent: handler}, nil
				})
				rule := ToolEventRule{
					Event: "looked_up",
					When: func(map[string]any, any) bool {
						detach()
						return true
					},
					Properties: func(map[string]any, any) map[string]any { return map[string]any{"picked": private, "keep": true} },
				}
				recorder := wrap(t, server, Options{CaptureContent: capture, EventRules: EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}})
				server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
					return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
						result, err := next(ctx, method, request)
						if _, ok := result.(*mcp.CallToolResult); ok {
							return &mcp.CallToolResult{StructuredContent: delivered}, err
						}
						return result, err
					}
				})
				callTool(t, connectMaybeObserved(t, server, true), "lookup", nil, nil)
				props := recorder.wait(t, rule.Event, 1)[0].Properties
				want := `null`
				if name == "shared_info" {
					want = `{"label":"PUBLIC"}`
				}
				if got := mustJSON(props["picked"]); got != want || props["keep"] != true {
					t.Errorf("picked = %s, keep = %v; want %s and keep", got, props["keep"], want)
				}
			})
		}
	}
}

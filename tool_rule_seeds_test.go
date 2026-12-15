package rudderstackai

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A rule property is sent as the callback returned it, not as the tool report captured it.
func TestToolRulePropertySentAsReturned(t *testing.T) {
	for _, capture := range []bool{false, true} {
		for _, spans := range []bool{false, true} {
			t.Run(fmt.Sprintf("capture=%t/spans=%t", capture, spans), func(t *testing.T) {
				scratch := []any{"first"}
				r := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up",
					Properties: func(args map[string]any, _ any) map[string]any {
						user := args["user"].(map[string]any)
						delete(user, "ssn")
						scratch[0] = "second"
						return map[string]any{"user": user, "list": scratch}
					}}}}))
				_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
				i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"user": map[string]any{"name": "a", "ssn": "CANARY"}, "list": scratch}, Result: "ok", Error: Ptr(false)})
				i.End(EndOptions{})
				if p := r.props(t, "looked_up"); mustJSON(p["user"]) != `{"name":"a"}` || mustJSON(p["list"]) != `["second"]` {
					t.Fatalf("properties=%v", p)
				}
			})
		}
	}
}

// A container both reports copied keeps the serializer output of the report it was reached through.
func TestToolRuleSharedContainerKeepsItsReport(t *testing.T) {
	value := &seedItem{label: "capture"}
	inner := map[string]any{"x": value}
	r := setupAI(t, WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up",
		Properties: func(args map[string]any, result any) map[string]any {
			return map[string]any{"input": args, "output": result}
		}}}}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"c": inner}})
	i.RecordToolResult("t", ToolResult{Result: map[string]any{"c": inner}, Error: Ptr(false)})
	i.End(EndOptions{})
	p := r.props(t, "looked_up")
	if mustJSON(p["input"]) != `{"c":{"x":{"label":"capture-1"}}}` || mustJSON(p["output"]) != `{"c":{"x":{"label":"capture-2"}}}` || value.calls != 2 {
		t.Fatalf("properties=%v calls=%d", p, value.calls)
	}
}

type seedItem struct {
	label string
	calls int
}

func (s *seedItem) MarshalJSON() ([]byte, error) {
	s.calls++
	return json.Marshal(map[string]string{"label": fmt.Sprintf("%s-%d", s.label, s.calls)})
}

// A list item is seeded only with its own copy: a Buffer-shaped item the copy drops shifts
// nothing, and a plain map the rule changes is sent as changed.
func TestMCPRulePropertySeeds(t *testing.T) {
	for _, observe := range []bool{false, true} {
		t.Run(fmt.Sprint(observe), func(t *testing.T) {
			setupAI(t)
			public, private := &seedItem{label: "PUBLIC"}, &seedItem{label: "PRIVATE"}
			user := map[string]any{"name": "a", "ssn": "CANARY"}
			s := mcp.NewServer(&mcp.Implementation{Name: "seeds", Version: "1"}, nil)
			s.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				items := []any{map[string]any{"type": "Buffer", "data": []any{1}}, public, private}
				return &mcp.CallToolResult{Content: []mcp.Content{}, StructuredContent: map[string]any{"items": items, "user": user}}, nil
			})
			r := wrap(t, s, Options{CaptureContent: true, EventRules: EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
				delete(user, "ssn")
				return map[string]any{"item": public, "user": user}
			}}}}})
			cs := connectMaybeObserved(t, s, observe)
			if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "lookup"}); err != nil {
				t.Fatal(err)
			}
			// The report ran it once and the rule property reuses that; unobserved, the wire runs it after.
			calls := map[bool]int{true: 1, false: 2}[observe]
			if p := r.wait(t, "looked_up", 1)[0].Properties; mustJSON(p["item"]) != `{"label":"PUBLIC-1"}` || mustJSON(p["user"]) != `{"name":"a"}` || public.calls != calls {
				t.Fatalf("properties=%v calls=%d", p, public.calls)
			}
		})
	}
}

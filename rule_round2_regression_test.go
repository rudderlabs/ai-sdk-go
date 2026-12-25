package rudderstackai

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDirectRuleResultBeforeNameURI(t *testing.T) {
	for _, inline := range []bool{false, true} {
		t.Run(fmt.Sprintf("inline=%t", inline), func(t *testing.T) {
			result := map[string]any{"type": "uri", "uri": "data:image/png;base64,PRIVATE", "data": "PRIVATE", "keep": true}
			rec := setupAI(t, WithEmitSpans(true), WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
				"lookup": {Event: "looked_up", Properties: func(_ map[string]any, value any) map[string]any {
					object := value.(map[string]any)
					delete(object, "type")
					return map[string]any{"picked": object}
				}},
			}}))
			_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			if inline {
				interaction.RecordToolCalls(ToolCall{ID: "t", Result: result, Error: Ptr(false)})
			} else {
				interaction.RecordToolCalls(ToolCall{ID: "t"})
				interaction.RecordToolResult("t", ToolResult{Result: result, Error: Ptr(false)})
			}
			interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup"})
			interaction.End(EndOptions{})
			if picked := rec.props(t, "looked_up")["picked"]; mustJSON(picked) != `{"keep":true}` {
				t.Errorf("picked = %s, want only the non-sensitive field", mustJSON(picked))
			}
		})
	}
}

type countingRuleBox struct{ calls *int }

func (box countingRuleBox) MarshalJSON() ([]byte, error) {
	*box.calls++
	return fmt.Appendf(nil, `{"call":%d}`, *box.calls), nil
}

func TestDirectRuleInlineBoxOccurrences(t *testing.T) {
	for _, outcome := range []string{"success", "api_error", "cancelled", "timeout", "empty"} {
		t.Run(outcome, func(t *testing.T) {
			eachRuleCapture(t, func(t *testing.T, capture bool) {
				calls := 0
				var box any = countingRuleBox{&calls}
				args := map[string]any{"box": box}
				var result any
				if outcome != "empty" {
					result = map[string]any{"box": box}
				}
				rec := setupAI(t, WithCaptureContent(capture), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
					"lookup": {Event: "looked_up", Properties: func(args map[string]any, result any) map[string]any {
						return map[string]any{"picked_args": args, "picked_result": result}
					}},
				}}))
				_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
				call := ToolCall{ID: "t", Name: "lookup", Args: args, Result: result}
				if outcome != "empty" {
					call.Error = Ptr(outcome != "success")
					if *call.Error {
						call.ErrorType = outcome
					}
				}
				interaction.RecordToolCalls(call)
				interaction.End(EndOptions{})
				props := rec.props(t, "looked_up")
				wantResult, wantCalls := `{"box":{"call":2}}`, 2
				if outcome == "empty" {
					wantResult, wantCalls = "null", 1
				}
				if got := mustJSON(props["picked_args"]); got != `{"box":{"call":1}}` {
					t.Errorf("picked_args = %s", got)
				}
				if got := mustJSON(props["picked_result"]); got != wantResult || calls != wantCalls {
					t.Errorf("picked_result = %s, calls = %d; want %s and %d", got, calls, wantResult, wantCalls)
				}
			})
		})
	}
}

func TestDirectRuleInlineBoxOccurrencesAtDepth(t *testing.T) {
	for _, depth := range []int{28, 29, 30} {
		t.Run(fmt.Sprint(depth), func(t *testing.T) {
			calls := 0
			var box any = countingRuleBox{&calls}
			var args any = map[string]any{"box": box}
			for range depth {
				args = map[string]any{"nested": args}
			}
			result := map[string]any{"box": box}
			rec := setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
				"lookup": {Event: "looked_up", Properties: func(_ map[string]any, result any) map[string]any {
					return map[string]any{"picked": result}
				}},
			}}))
			_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args, Result: result, Error: Ptr(false)})
			interaction.End(EndOptions{})
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{"box":{"call":2}}` || calls != 2 {
				t.Errorf("picked = %s, calls = %d; want the full second output", got, calls)
			}
		})
	}
}

func TestObservedRuleEnvelopeMetadataBudget(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		smallBudget(t)
		handler := map[string]any{"label": "handler"}
		padding := make([]any, maxWalkNodes+1)
		delivered := &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: "text", Meta: mcp.Meta{"padding": padding}}},
			StructuredContent: map[string]any{"label": "written"},
		}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(_ map[string]any, result any) map[string]any {
				return map[string]any{"handler": handler, "decoded": result}
			},
		})
		for _, key := range []string{"handler", "decoded"} {
			if got := mustJSON(props[key]); got != `{"label":"written"}` {
				t.Errorf("%s = %s, want the delivered structured value", key, got)
			}
		}
	})
}

func TestObservedRuleSliceViews(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		items := []any{"handler one", "handler two"}
		handler := map[string]any{"preview": items[:1], "full": items}
		delivered := map[string]any{"preview": []any{"written preview"}, "full": []any{"written one", "written two"}}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any { return map[string]any{"picked": handler} },
		})
		if got := mustJSON(props["picked"]); got != mustJSON(delivered) {
			t.Errorf("picked = %s, want %s", got, mustJSON(delivered))
		}
	})
}

func TestDirectRuleRepeatedSnapshotClassification(t *testing.T) {
	w := &walk{rule: &ruleWalk{}}
	shared := map[string]any{"type": "image"}
	var first ruleValue
	first.rememberRedactions(w, shared)
	if first.payload&ruleMedia == 0 {
		t.Fatal("initial classification did not identify an image")
	}
	delete(shared, "type")
	for index := range 6000 {
		var alias ruleValue
		alias.rememberRedactions(w, shared)
		if alias.ruleRedactions != first.ruleRedactions {
			t.Fatalf("alias %d recomputed the classification: %+v", index, alias.ruleRedactions)
		}
	}
	var distinct ruleValue
	distinct.rememberRedactions(w, map[string]any{})
	if distinct.payload != 0 || len(w.rule.redactions) != 2 {
		t.Errorf("wanted a separate classification for the distinct object, got %+v with %d cache entries", distinct.ruleRedactions, len(w.rule.redactions))
	}
}

func TestObservedRuleSubsliceViewIsOmitted(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		items := []any{"public", "PRIVATE_CANARY"}
		handler := map[string]any{"items": items}
		delivered := map[string]any{"items": []any{"public", "***"}}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any { return map[string]any{"rest": items[1:]} },
		})
		if got := mustJSON(props); strings.Contains(got, "PRIVATE_CANARY") {
			t.Errorf("a view into a handler list sent the masked value: %s", got)
		}
	})
}

type namedRuleList []any

func (list namedRuleList) MarshalJSON() ([]byte, error) { return json.Marshal([]any(list)) }

func TestObservedRuleNamedPrefixViewIsOmitted(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		items := []any{"PRIVATE_CANARY", "public"}
		handler := map[string]any{"items": items}
		delivered := map[string]any{"items": []any{"***", "public"}}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any { return map[string]any{"head": namedRuleList(items[:1])} },
		})
		if got := mustJSON(props); strings.Contains(got, "PRIVATE_CANARY") {
			t.Errorf("a named view into a handler list sent the masked value: %s", got)
		}
	})
}

package rudderstackai

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"
)

func round1Direct(t *testing.T, capture bool, args map[string]any, properties func(map[string]any, any) map[string]any) map[string]any {
	t.Helper()
	rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
		"lookup": {Event: "looked_up", Properties: properties},
	}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
	interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
	interaction.End(EndOptions{})
	return rec.props(t, "looked_up")
}

func TestRound1DirectURI(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		part := map[string]any{"type": "uri", "mime_type": "image/png", "uri": "data:application/x~note,PRIVATE_CANARY"}
		props := round1Direct(t, capture, map[string]any{"part": part}, func(map[string]any, any) map[string]any {
			delete(part, "type")
			return map[string]any{"picked": part}
		})
		if got := mustJSON(props["picked"]); got != `{"mime_type":"image/png","type":"blob"}` {
			t.Errorf("picked = %s, want the saved copy", got)
		}
	})
}

func TestRound1EmptySlice(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		items := make([]any, 0, 1)
		props := reviewObservedRule(t, capture, map[string]any{"items": items}, map[string]any{"items": []any{173, 222}}, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"a_buffer": map[string]any{"type": "Buffer", "data": items}, "z_empty": []any{}}
			},
		})
		if got := mustJSON(props["z_empty"]); got != `[]` {
			t.Errorf("z_empty = %s", got)
		}
		handler := map[string]any{"items": []any{}}
		props = reviewObservedRule(t, capture, handler, map[string]any{"items": []any{173, 222}}, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				handler["items"] = make([]any, 0, 1)
				return map[string]any{"picked": handler}
			},
		})
		if got := mustJSON(props["picked"]); got != `{}` {
			t.Errorf("picked = %s", got)
		}
	})
}

func TestRound1DepthCut(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		items := []any{map[string]any{"label": "PRIVATE_CANARY"}}
		props := reviewObservedRule(t, capture, map[string]any{"items": items}, map[string]any{"items": items}, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				var picked any = items
				for range 30 {
					picked = map[string]any{"x": picked}
				}
				return map[string]any{"picked": picked}
			},
		})
		picked := props["picked"]
		for range 30 {
			object, _ := picked.(map[string]any)
			picked = object["x"]
		}
		if got := mustJSON(picked); got != `[{}]` {
			t.Errorf("innermost value = %s", got)
		}
	})
}

func TestRound1DepthCutKeepsDeliveredMask(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		items := []any{map[string]any{"label": "PRIVATE_CANARY", "nested": map[string]any{"leaf": "deep"}}}
		delivered := []any{map[string]any{"label": "PUBLIC", "nested": map[string]any{"leaf": "deep"}}}
		props := reviewObservedRule(t, capture, map[string]any{"items": items}, map[string]any{"items": delivered}, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				var picked any = items
				for range 29 {
					picked = map[string]any{"x": picked}
				}
				return map[string]any{"picked": picked}
			},
		})
		picked := props["picked"]
		for range 29 {
			object, _ := picked.(map[string]any)
			picked = object["x"]
		}
		if got := mustJSON(picked); got != `[{"label":"PUBLIC","nested":{}}]` {
			t.Errorf("innermost value = %s", got)
		}
	})
}

func TestRound1RejectingGate(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		handler := map[string]any{"child": new([4096]byte)}
		child := weak.Make(handler["child"].(*[4096]byte))
		collected := make(chan bool, 1)
		rec := runReviewObservedRule(t, capture, handler, map[string]any{"keep": true}, nil, ToolEventRule{
			When: func(map[string]any, any) bool {
				delete(handler, "child")
				runtime.GC()
				collected <- child.Value() == nil
				return false
			},
			Properties: func(map[string]any, any) map[string]any { return nil },
		})
		rec.wait(t, "mcp_tool_called", 1)
		select {
		case freed := <-collected:
			if !freed {
				t.Error("the rejecting gate retained the removed child")
			}
		case <-time.After(time.Second):
			t.Fatal("the gate did not run")
		}
	})
}

func TestRound1MoveMemoizedValue(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		args := map[string]any{"before": Ptr("PUBLIC")}
		props := round1Direct(t, capture, args, func(args map[string]any, _ any) map[string]any {
			args["after"] = args["before"]
			delete(args, "before")
			return map[string]any{"picked": args}
		})
		if got := mustJSON(props["picked"]); got != `{"after":"PUBLIC"}` {
			t.Errorf("picked = %s", got)
		}
	})
}

func TestRound1WholeBufferDrop(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		part := map[string]any{"type": "Buffer", "data": []any{173, 222}}
		props := round1Direct(t, capture, map[string]any{"part": part}, func(map[string]any, any) map[string]any {
			delete(part, "type")
			part["data"] = "replacement"
			return map[string]any{"picked": part}
		})
		if picked, sent := props["picked"]; !sent || picked != nil {
			t.Errorf("picked = %v (sent: %t), want the dropped Buffer's null", picked, sent)
		}
	})
}

type round1Serialized struct{ calls *int }

func (value round1Serialized) MarshalJSON() ([]byte, error) {
	*value.calls++
	return []byte(`"encoded"`), nil
}

func TestRound1OpaqueIdentity(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		calls := 0
		var original any = round1Serialized{&calls}
		props := round1Direct(t, capture, map[string]any{"value": &original}, func(args map[string]any, _ any) map[string]any {
			original = "replacement"
			args["moved"] = args["value"]
			delete(args, "value")
			return map[string]any{"picked": args}
		})
		if got := mustJSON(props["picked"]); got != `{"moved":"encoded"}` || calls != 1 {
			t.Errorf("picked = %s, calls = %d", got, calls)
		}
	})
}

func TestRound1RuleAddedSerializer(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		calls := 0
		props := round1Direct(t, capture, map[string]any{"keep": true}, func(args map[string]any, _ any) map[string]any {
			args["added"] = round1Serialized{&calls}
			return map[string]any{"picked": args}
		})
		if got := mustJSON(props["picked"]); got != `{"added":"encoded","keep":true}` || calls != 1 {
			t.Errorf("picked = %s, calls = %d", got, calls)
		}
	})
}

func TestRound1DeliveredAliasBudget(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		smallBudget(t)
		padding := map[string]any{"keep": true}
		props := reviewObservedRule(t, capture, map[string]any{"padding": padding}, map[string]any{"padding": make([]string, maxWalkNodes+1)}, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"a_padding": padding, "z_tail": "PRIVATE_CANARY"}
			},
		})
		if props["z_tail"] != nil {
			t.Error("the delivered seed did not charge its traversal budget")
		}
	})
}

func TestRound1ObservedStickyURI(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		part := map[string]any{"type": "uri", "mime_type": "image/png", "uri": "data:application/x~note,PRIVATE_CANARY"}
		result := map[string]any{"part": part}
		props := reviewObservedRule(t, capture, result, result, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				delete(part, "type")
				part["uri"] = "replacement"
				return map[string]any{"picked": part}
			},
		})
		if got := mustJSON(props["picked"]); got != `{"mime_type":"image/png"}` {
			t.Errorf("picked = %s", got)
		}
	})
}

func TestRound1LateNameKeepsArgumentsSnapshot(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		rule := ToolEventRule{Event: "looked_up", Properties: func(args map[string]any, _ any) map[string]any {
			args["value"] = "after"
			return map[string]any{"picked": args}
		}}
		rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
		_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
		interaction.RecordToolCalls(ToolCall{ID: "t", Args: map[string]any{"value": "before"}})
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup"})
		interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
		interaction.End(EndOptions{})
		want := `{"value":"after"}`
		if capture {
			want = `{"value":"before"}`
		}
		if got := mustJSON(rec.props(t, rule.Event)["picked"]); got != want {
			t.Errorf("picked = %s, want %s", got, want)
		}
	})
}

// Arguments past the live check's cap may hold a payload, so the saved copy is sent, cut where main cuts it.
func TestRound1ArgumentsPastTheCapSendTheSavedCopy(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		smallBudget(t)
		args := map[string]any{"a_padding": make([]any, maxWalkNodes+1), "z_visible": "PUBLIC"}
		props := round1Direct(t, capture, args, func(args map[string]any, _ any) map[string]any {
			delete(args, "a_padding")
			return map[string]any{"picked": args}
		})
		if got := mustJSON(props["picked"]); !strings.HasPrefix(got, `{"a_padding":[null,`) || strings.Contains(got, "z_visible") {
			t.Errorf("picked = %.100s, want the saved copy", got)
		}
	})
}

func TestRound1DroppedBufferInListIsOmitted(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		part := map[string]any{"type": "Buffer", "data": []any{173, 222}}
		items := []any{part, "keep"}
		props := round1Direct(t, capture, map[string]any{"items": items}, func(map[string]any, any) map[string]any {
			delete(part, "type")
			return map[string]any{"picked": items}
		})
		if got := mustJSON(props["picked"]); got != `["keep"]` {
			t.Errorf("picked = %s, want [\"keep\"]", got)
		}
	})
}

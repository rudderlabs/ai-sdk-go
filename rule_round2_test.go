package rudderstackai

import (
	"context"
	"encoding/json"
	"runtime"
	"testing"
	"weak"
)

func TestRound2DirectRawMessageOverwrite(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		args := map[string]any{"raw": json.RawMessage(`{"label":"PRIVATE"}`)}
		props := round1Direct(t, capture, args, func(args map[string]any, _ any) map[string]any {
			copy(args["raw"].(json.RawMessage), `{"label":"PUBLIC!"}`)
			return map[string]any{"picked": args["raw"]}
		})
		if got := mustJSON(props["picked"]); got != `{"label":"PUBLIC!"}` {
			t.Errorf("picked = %s", got)
		}
	})
}

func TestRound2DeliveredMapAtDepthCap(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		handler := map[string]any{"detail": "x"}
		delivered := map[string]any{"detail": map[string]any{"label": "PRIVATE_CANARY"}}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(_ map[string]any, result any) map[string]any {
				if got := mustJSON(result); got != `{"detail":{"label":"PRIVATE_CANARY"}}` {
					t.Errorf("callback result = %s, want decoded delivery", got)
				}
				var picked any = handler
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
		if got := mustJSON(picked); got != `{"detail":{}}` {
			t.Errorf("innermost value = %s", got)
		}
	})
}

func TestRound2RejectingGateDoesNotPinRawMessage(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		ran := false
		var child weak.Pointer[byte]
		setupAI(t, WithCaptureContent(capture), WithEmitSpans(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
			"lookup": {
				Event: "looked_up",
				When: func(args map[string]any, _ any) bool {
					ran = true
					delete(args, "raw")
					runtime.GC()
					if child.Value() != nil {
						t.Error("the rejecting gate retained the removed RawMessage bytes")
					}
					return false
				},
				Properties: func(map[string]any, any) map[string]any { t.Error("properties ran after rejection"); return nil },
			},
		}}))
		_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
		func() {
			raw := make(json.RawMessage, 4096)
			for index := range raw {
				raw[index] = ' '
			}
			copy(raw, `{"label":"PRIVATE"}`)
			child = weak.Make(&raw[0])
			interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"raw": raw}})
		}()
		interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
		interaction.End(EndOptions{})
		if !ran {
			t.Fatal("the gate did not run")
		}
	})
}

type round2Serialized struct {
	calls *int
	text  string
}

func (value round2Serialized) MarshalJSON() ([]byte, error) {
	*value.calls++
	return json.Marshal(value.text)
}

func TestRound2DirectBoxedSerializerRunsAgain(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		calls := 0
		args := map[string]any{"row": round2Serialized{&calls, "safe"}, "state": "before"}
		props := round1Direct(t, capture, args, func(args map[string]any, _ any) map[string]any {
			args["state"] = "after"
			return map[string]any{"picked": args}
		})
		if calls != 2 {
			t.Errorf("serializer calls = %d, want 2", calls)
		}
		if picked, _ := props["picked"].(map[string]any); picked["row"] != "safe" {
			t.Errorf("picked = %s", mustJSON(props["picked"]))
		}
	})
}

func TestRound2UnchangedObservedListWithEmptyList(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		handler := map[string]any{"items": []any{[]any{}}}
		delivered := map[string]any{"items": []any{[]any{}}}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"picked": handler["items"]}
			},
		})
		if got := mustJSON(props["picked"]); got != `[[]]` {
			t.Errorf("picked = %s", got)
		}
	})
}

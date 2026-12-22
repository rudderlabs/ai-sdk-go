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

func TestRound2DirectBoxedSerializerReusesSnapshot(t *testing.T) {
	for _, test := range []struct {
		name  string
		edit  func(map[string]any, *int)
		calls int
		want  string
	}{
		{"unchanged", func(args map[string]any, _ *int) { args["state"] = "after" }, 1, `{"row":"safe","state":"after"}`},
		{"moved", func(args map[string]any, _ *int) {
			args["moved"] = args["row"]
			delete(args, "row")
		}, 1, `{"moved":"safe","state":"before"}`},
		{"replaced", func(args map[string]any, calls *int) {
			args["row"] = round2Serialized{calls, "new"}
		}, 2, `{"row":"new","state":"before"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			eachRuleCapture(t, func(t *testing.T, capture bool) {
				calls := 0
				args := map[string]any{"row": round2Serialized{&calls, "safe"}, "state": "before"}
				props := round1Direct(t, capture, args, func(args map[string]any, _ any) map[string]any {
					test.edit(args, &calls)
					return map[string]any{"picked": args}
				})
				if calls != test.calls {
					t.Errorf("serializer calls = %d, want %d", calls, test.calls)
				}
				if got := mustJSON(props["picked"]); got != test.want {
					t.Errorf("picked = %s, want %s", got, test.want)
				}
			})
		})
	}
}

func TestRound2DirectBoxedSerializerMovedOutOfList(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		calls := 0
		args := map[string]any{"rows": []any{round2Serialized{&calls, "safe"}}}
		props := round1Direct(t, capture, args, func(args map[string]any, _ any) map[string]any {
			moved := args["rows"].([]any)[0]
			delete(args, "rows")
			return map[string]any{"moved": moved}
		})
		if calls != 1 || props["moved"] != "safe" {
			t.Errorf("serializer calls = %d, properties = %s; want 1 and moved=safe", calls, mustJSON(props))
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

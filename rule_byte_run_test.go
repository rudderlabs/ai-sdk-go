package rudderstackai

import (
	"encoding/json"
	"math/rand"
	"testing"
)

func TestDirectRuleKeepsOrdinaryListsBesideLargeImage(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, change := range []string{"unchanged", "app_append", "rule_attach"} {
				t.Run(change, func(t *testing.T) {
					data := make([]byte, 20_000)
					_, _ = rand.New(rand.NewSource(1)).Read(data)
					args := map[string]any{
						"bbox": []int{10, 20, 90, 120}, "list": []any{"PUBLIC"},
						"media": map[string]any{"type": "image", "data": data}, "empty": nil,
					}
					got := byteRunRule(t, capture, spans, args, func(args map[string]any, _ any) map[string]any {
						if change == "rule_attach" {
							args["added"] = []int{int(data[0]), int(data[1]), int(data[2])}
							args["empty"] = args["added"]
						}
						return map[string]any{"bbox": args["bbox"], "rgb": []int{255, 255, 255}, "picked": args}
					}, func() {
						if change != "app_append" {
							return
						}
						list := args["list"].([]any)
						for _, value := range data[:7] {
							list = append(list, int(value))
						}
						args["list"] = list
						delete(args, "media")
					})
					picked, _ := got["picked"].(map[string]any)
					if added, ok := picked["added"]; ok {
						t.Errorf("picked contains unsnapshotted list %v", added)
					}
					if value, present := picked["empty"]; !present || value != nil {
						t.Errorf("picked.empty = %v (present: %t), want the saved null", value, present)
					}
					for key, want := range map[string]string{"bbox": `[10,20,90,120]`, "rgb": `[255,255,255]`, "list": `["PUBLIC"]`} {
						value := got[key]
						if key == "list" {
							value = picked[key]
						}
						if actual := mustJSON(value); actual != want {
							t.Errorf("%s = %s, want %s", key, actual, want)
						}
					}
				})
			}
		})
	})
}

func TestDirectRuleKeepsBoundingBoxBesideImage(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			args := map[string]any{"media": map[string]any{"type": "image", "data": []byte{10, 20, 0, 20, 90, 0, 90, 120}}}
			got := byteRunRule(t, capture, spans, args, func(map[string]any, any) map[string]any {
				return map[string]any{"bbox": []int{10, 20, 90, 120}}
			}, nil)
			if got := mustJSON(got["bbox"]); got != `[10,20,90,120]` {
				t.Errorf("bbox = %s", got)
			}
		})
	})
}

func TestDirectRuleSendsSavedListAfterBytesAreAppended(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			data := []byte("PRIVATE")
			args := map[string]any{"list": []any{"PUBLIC"}, "media": map[string]any{"type": "image", "data": data}}
			got := byteRunRule(t, capture, spans, args, pickByteRunArgs, func() {
				list := args["list"].([]any)
				for _, value := range data {
					list = append(list, value)
				}
				args["list"] = list
				delete(args, "media")
			})
			if got := mustJSON(got["picked"]); got != `{"list":["PUBLIC"],"media":{"type":"image"}}` {
				t.Errorf("picked = %s", got)
			}
		})
	})
}

func TestDirectRuleKeepsLiveNumericSelectionOutsideSnapshot(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			data := []byte("PRIVATE")
			args := map[string]any{"list": []int{10, 20, 90, 120}, "media": map[string]any{"type": "image", "data": data}}
			got := byteRunRule(t, capture, spans, args, func(args map[string]any, _ any) map[string]any {
				selected := args["added"]
				args["list"] = args["list"].([]int)[1:]
				return map[string]any{"picked": args, "fresh": map[string]any{"selected": selected}, "selected": selected}
			}, func() {
				args["added"] = []int{int(data[1]), int(data[2]), int(data[3])}
			})
			for key, want := range map[string]string{
				"picked": `{"list":[10,20,90,120],"media":{"type":"image"}}`,
				"fresh":  `{"selected":[82,73,86]}`, "selected": `[82,73,86]`,
			} {
				if actual := mustJSON(got[key]); actual != want {
					t.Errorf("%s = %s, want %s", key, actual, want)
				}
			}
		})
	})
}

func TestDirectRuleSendsSavedListsAfterBytesAreCopied(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for name, media := range map[string]any{
				"native": map[string]any{"type": "image", "data": []byte("PRIVATE")},
				"raw_numbers": map[string]any{"type": "image", "data": []any{
					json.RawMessage(`80`), json.RawMessage(`82`), json.RawMessage(`73`), json.RawMessage(`86`),
					json.RawMessage(`65`), json.RawMessage(`84`), json.RawMessage(`69`),
				}},
				"array_item": []any{[7]byte{'P', 'R', 'I', 'V', 'A', 'T', 'E'}},
			} {
				t.Run(name, func(t *testing.T) {
					args := map[string]any{"media": media, "list": []any{"PUBLIC", "PUBLIC"}}
					got := byteRunRule(t, capture, spans, args, pickByteRunArgs, func() {
						delete(args, "media")
						args["list"] = []any{42, 82, 73, 86, 99, "PUBLIC", 1, 65, 84, 2, "PUBLIC"}
					})
					want := `{"list":["PUBLIC","PUBLIC"],"media":{"type":"image"}}`
					if name == "array_item" {
						want = `{"list":["PUBLIC","PUBLIC"],"media":[]}`
					}
					if got := mustJSON(got["picked"]); got != want {
						t.Errorf("picked = %s", got)
					}
				})
			}
		})
	})
}

func pickByteRunArgs(args map[string]any, _ any) map[string]any {
	return map[string]any{"picked": args}
}

func byteRunRule(t *testing.T, capture, spans bool, args map[string]any, properties func(map[string]any, any) map[string]any, mutate func()) map[string]any {
	t.Helper()
	rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
		"lookup": {Event: "looked_up", Properties: properties},
	}}))
	_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
	if mutate != nil {
		mutate()
	}
	interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
	interaction.End(EndOptions{})
	return rec.props(t, "looked_up")
}

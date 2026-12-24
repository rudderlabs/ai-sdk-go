package rudderstackai

import (
	"encoding/json"
	"testing"
)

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

func TestDirectRuleWithholdsBytesAppendedAfterPublicLabel(t *testing.T) {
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
			if got := mustJSON(got["picked"]); got != `{"list":["PUBLIC"]}` {
				t.Errorf("picked = %s", got)
			}
		})
	})
}

func TestDirectRuleWithholdsPaddedCopiedByteRuns(t *testing.T) {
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
					if got := mustJSON(got["picked"]); got != `{"list":["PUBLIC","PUBLIC"]}` {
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

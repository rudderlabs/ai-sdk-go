package rudderstackai

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestRuleSnapshotIntersection(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, scenario := range []struct {
				name string
				edit func([]any) []any
				want func([]any) []any
			}{
				{"remove-first", func(rows []any) []any { return rows[1:] }, nil},
				{"remove-middle", func(rows []any) []any { return []any{rows[0], rows[2]} }, nil},
				{"swap", func(rows []any) []any { rows[0], rows[1] = rows[1], rows[0]; return rows }, nil},
				{"reverse", func(rows []any) []any { slices.Reverse(rows); return rows }, nil},
				{"shallow-copy", func(rows []any) []any { return append([]any(nil), rows[1:]...) }, nil},
				{"equal-copy", func(rows []any) []any { return []any{maps.Clone(rows[1].(map[string]any))} }, nil},
				{"nested-list", func(rows []any) []any { return rows[1:] }, nil},
				{"typed-changes", func(rows []any) []any {
					box := rows[1].(map[string]any)["bbox"].([]int)
					box[0], box[2] = -10, -90
					return rows
				}, func(rows []any) []any {
					return []any{rows[0], map[string]any{"id": "b", "bbox": []int{20, 120}}, rows[2]}
				}},
				{"swap-mask", func(rows []any) []any {
					rows[1].(map[string]any)["id"] = "***"
					return []any{rows[1], rows[0]}
				}, func(rows []any) []any { return []any{map[string]any{"bbox": []int{10, 20, 90, 120}}, rows[1]} }},
			} {
				t.Run("A/"+scenario.name, func(t *testing.T) {
					rows := []any{map[string]any{"id": "a", "bbox": []int{10, 5, 90, 50}}, map[string]any{"id": "b", "bbox": []int{10, 20, 90, 120}}, map[string]any{"id": "c", "bbox": []int{1, 2, 3, 4}}}
					if scenario.name == "nested-list" {
						rows = []any{[]any{10, 5, 90, 50}, []int{10, 20, 90, 120}, []any{1, 2, 3, 4}}
					}
					args := snapshotTestArgs(map[string]any{"rows": rows})
					var want, second string
					got := byteRunRule(t, capture, spans, args, func(args map[string]any, _ any) map[string]any {
						selected := rows[1]
						args["rows"] = scenario.edit(rows)
						expected := args["rows"].([]any)
						if scenario.want != nil {
							expected = scenario.want(expected)
						}
						want = mustJSON(expected)
						// A row returned on its own is intersected too: edited values are omitted.
						switch scenario.name {
						case "typed-changes":
							second = mustJSON(map[string]any{"id": "b", "bbox": []int{20, 120}})
						case "swap-mask":
							second = mustJSON(map[string]any{"bbox": []int{10, 20, 90, 120}})
						default:
							second = mustJSON(selected)
						}
						return map[string]any{"picked": args, "second": selected}
					}, nil)
					picked, _ := got["picked"].(map[string]any)
					if actual := mustJSON(picked["rows"]); actual != want || mustJSON(got["second"]) != second {
						t.Errorf("rows = %s, second = %s; want %s, %s", actual, mustJSON(got["second"]), want, second)
					}
				})
			}
			for _, payload := range []bool{true, false} {
				axis := "B"
				if !payload {
					axis = "C"
				}
				for _, edit := range []struct {
					name, key string
					value     any
				}{{"mask", "email", "[REDACTED]"}, {"null", "email", nil}, {"zero", "email", 0}, {"partial", "email", "S***T"}, {"replace", "u", "[REDACTED]"}} {
					t.Run(axis+"/"+edit.name, func(t *testing.T) {
						user := map[string]any{"email": "SECRET", "k": 1}
						args := map[string]any{"u": user}
						if payload {
							snapshotTestArgs(args)
						}
						want := `{"k":1}`
						got := byteRunRule(t, capture, spans, args, func(args map[string]any, _ any) map[string]any {
							if edit.key == "u" {
								args["u"], want = edit.value, "null"
							} else {
								user["email"] = edit.value
							}
							if !payload {
								want = mustJSON(args["u"])
							}
							return map[string]any{"picked": args}
						}, nil)
						picked, _ := got["picked"].(map[string]any)
						value, present := picked["u"]
						if actual := mustJSON(value); actual != want || present != (!payload || edit.key != "u") || strings.Contains(mustJSON(picked), "SECRET") {
							t.Errorf("picked = %s; want u = %s", mustJSON(picked), want)
						}
					})
				}
			}
			for _, key := range []string{"a_user", "z_user"} {
				t.Run("D/"+key, func(t *testing.T) {
					calls := 0
					got := byteRunRule(t, capture, spans, snapshotTestArgs(map[string]any{"user": map[string]any{"field": "SECRET"}}), func(args map[string]any, _ any) map[string]any {
						args["user"] = snapshotTestSerializer{"PRIVATE", "MASKED", &calls}
						return map[string]any{"picked": args, key: args["user"]}
					}, nil)
					picked, _ := got["picked"].(map[string]any)
					if _, restored := picked["user"]; got[key] != "MASKED" || calls != 1 || restored || strings.Contains(mustJSON(got), "PRIVATE") {
						t.Errorf("output = %s, calls = %d; want MASKED once with no private fields", mustJSON(got), calls)
					}
				})
			}
			t.Run("E", func(t *testing.T) {
				got := byteRunRule(t, capture, spans, snapshotTestArgs(map[string]any{"blob": map[string]any{"data": "public-data"}}), func(args map[string]any, _ any) map[string]any {
					args["media"].(map[string]any)["data"] = []byte("OTHER")
					blob := args["blob"].(map[string]any)
					blob["mime_type"], blob["data"] = "image/png", "PRIVATE_CANARY"
					return map[string]any{"picked": args}
				}, nil)
				if picked := mustJSON(got["picked"]); picked != `{"blob":{},"media":{"type":"image"}}` {
					t.Errorf("output = %s", mustJSON(got))
				}
			})
			t.Run("F", func(t *testing.T) {
				data := []int{80, 82, 73, 86, 65, 84, 69}
				got := combinedSnapshotRule(t, capture, spans, map[string]any{"media": map[string]any{"type": "image", "data": data}}, ToolEventRule{Properties: func(args map[string]any, _ any) map[string]any {
					args["media"] = map[string]any{"data": slices.Clone(data)}
					return map[string]any{"picked": args}
				}}).props(t, "looked_up")
				if picked := mustJSON(got["picked"]); picked != `{"media":{}}` {
					t.Errorf("picked = %s; want no bytes", picked)
				}
			})
			t.Run("F/result", func(t *testing.T) {
				args := map[string]any{"label": "ordinary"}
				result := []map[string]any{{"type": "image", "data": []byte("PRIVATE"), "label": "SECRET"}, {"label": "keep"}}
				got := combinedSnapshotResultRule(t, capture, spans, args, result, ToolEventRule{Properties: func(args map[string]any, output any) map[string]any {
					args["label"] = "mask"
					result := output.([]map[string]any)
					result[0]["label"] = "PRIVATE"
					return map[string]any{"picked": result, "input": args}
				}}).props(t, "looked_up")
				if picked := mustJSON(got["picked"]); picked != `[{"type":"image"},{"label":"keep"}]` || mustJSON(got["input"]) != `{"label":"mask"}` {
					t.Errorf("output = %s; want only the result intersected", mustJSON(got))
				}
			})
			t.Run("G", func(t *testing.T) {
				calls := 0
				args := snapshotTestArgs(map[string]any{"fmt": snapshotTestSerializer{"PRIVATE", "text/plain", &calls}})
				got := byteRunRule(t, capture, spans, args, func(args map[string]any, _ any) map[string]any {
					args["fmt"] = snapshotTestSerializer{"PRIVATE", "image/png", &calls}
					return map[string]any{"fresh": map[string]any{"mime_type": args["fmt"], "data": "UFJJVkFURQ=="}}
				}, nil)
				if fresh := mustJSON(got["fresh"]); strings.Contains(fresh, `"data"`) || calls > 2 {
					t.Errorf("fresh = %s, calls = %d; want no data and at most one call per report", fresh, calls)
				}
			})
			t.Run("H", func(t *testing.T) {
				// 1,024 references to one data URI: the snapshot kept for the rejected rule must not grow with them.
				payload := "data:image/png;base64," + strings.Repeat("A", 1<<10)
				photos := make([]any, 1024)
				for index := range photos {
					photos[index] = payload
				}
				calls := 0
				rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {
					Event:      "looked_up",
					When:       func(map[string]any, any) bool { calls++; return false },
					Properties: func(map[string]any, any) map[string]any { t.Error("Properties ran after rejection"); return nil },
				}}}))
				_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
				interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"photos": photos}})
				kept := interaction.toolsByID["t"].argsContent.boxes.payloads
				if len(kept.text) != 1 || len(kept.containers)+len(kept.ranges) > 16 {
					t.Errorf("snapshot keeps %d texts, %d containers", len(kept.text), len(kept.containers)+len(kept.ranges))
				}
				interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
				interaction.End(EndOptions{})
				if calls != 1 || len(rec.named("looked_up")) != 0 {
					t.Errorf("When calls = %d; want one call and no event", calls)
				}
			})
		})
	})
}

func snapshotTestArgs(args map[string]any) map[string]any {
	args["media"] = map[string]any{"type": "image", "data": []byte("PRIVATE")}
	return args
}

type snapshotTestSerializer struct {
	Field string
	text  string
	calls *int
}

func (value snapshotTestSerializer) MarshalText() ([]byte, error) {
	*value.calls++
	return []byte(value.text), nil
}

func combinedSnapshotRule(t *testing.T, capture, spans bool, args map[string]any, rule ToolEventRule) *recorder {
	t.Helper()
	return combinedSnapshotResultRule(t, capture, spans, args, "done", rule)
}

func combinedSnapshotResultRule(t *testing.T, capture, spans bool, args map[string]any, result any, rule ToolEventRule) *recorder {
	t.Helper()
	rule.Event = "looked_up"
	rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
	_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args, Result: result, Error: Ptr(false)})
	interaction.End(EndOptions{})
	return rec
}

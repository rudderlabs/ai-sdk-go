package rudderstackai

import (
	"strings"
	"testing"
)

func TestRuleIntersectsCapturedContainersReturnedAlone(t *testing.T) {
	const secret = "PRIVATE_CANARY"
	values := map[string]any{"full": secret, "clone": nil, "fragment": secret[2:9], "mask": "***", "number": 7}
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, shape := range []string{"object", "list", "row", "fresh", "sliced"} {
				for _, placement := range []string{"elsewhere", "same", "after_large", "none"} {
					for _, route := range []string{"app", "rule", "result"} {
						for name, value := range values {
							t.Run(strings.Join([]string{shape, placement, route, name}, "/"), func(t *testing.T) {
								photo := map[string]any{"mime_type": "image/png", "data": secret}
								if name == "clone" {
									value = strings.Clone(secret)
								}
								target := map[string]any{"label": "public", "keep": "k", "gone": "x"}
								list := []any{"public", "k"}
								root := map[string]any{}
								switch placement {
								case "elsewhere":
									root["photo"] = photo
								case "after_large":
									root["a"] = map[string]any{"type": "image", "data": []byte(strings.Repeat("A", 1<<16))}
									root["photo"] = photo
								case "same":
									target["mime_type"], target["data"] = "image/png", secret
									list = append(list, []byte(secret))
								}
								switch shape {
								case "object", "fresh":
									root["sub"] = target
								case "list":
									root["sub"] = list
								case "row":
									root["sub"] = []any{target}
								case "sliced":
									root["sub"] = []any{map[string]any{"keep": "other"}, target}
								}
								edit := func() {
									if shape == "list" {
										list[0] = value
										return
									}
									target["label"] = value
									delete(target, "gone")
								}
								pick := func(live map[string]any) map[string]any {
									if route != "app" {
										edit()
									}
									sub := live["sub"]
									switch shape {
									case "fresh":
										sub = map[string]any{"in": sub}
									case "sliced":
										sub = sub.([]any)[1:]
									}
									return map[string]any{"picked": sub}
								}
								rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
									"lookup": {Event: "looked_up", Properties: func(args map[string]any, result any) map[string]any {
										if route == "result" {
											return pick(result.(map[string]any))
										}
										return pick(args)
									}},
								}}))
								_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
								call := ToolCall{ID: "t", Name: "lookup", Args: root}
								if route == "result" {
									call.Args = map[string]any{}
								}
								interaction.RecordToolCalls(call)
								if route == "app" {
									edit()
								}
								var result any = "done"
								if route == "result" {
									result = root
								}
								interaction.RecordToolResult("t", ToolResult{Result: result, Error: Ptr(false)})
								interaction.End(EndOptions{})

								want := map[string]any{"keep": "k"}
								items := []any{"k"}
								if placement == "none" {
									want["label"], items = value, []any{value, "k"}
								}
								if placement == "same" {
									want["mime_type"] = "image/png"
								}
								var expected any = want
								switch shape {
								case "list":
									expected = items
								case "row", "sliced":
									expected = []any{want}
								case "fresh":
									expected = map[string]any{"in": want}
								}
								if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != mustJSON(expected) {
									t.Errorf("picked = %s, want %s", got, mustJSON(expected))
								}
							})
						}
					}
				}
			}
		})
	})
}

func TestRuleIntersectsContainersSharedByArgsAndResult(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, payload := range []string{"args", "result"} {
				t.Run(payload, func(t *testing.T) {
					inner := map[string]any{"label": "public"}
					shared := map[string]any{"inner": inner}
					args := map[string]any{"shared": shared}
					result := map[string]any{"shared": shared}
					photo := map[string]any{"type": "image", "data": []byte("PRIVATE")}
					if payload == "args" {
						args["photo"] = photo
					} else {
						result["photo"] = photo
					}
					got := combinedSnapshotResultRule(t, capture, spans, args, result, ToolEventRule{Properties: func(map[string]any, any) map[string]any {
						inner["label"] = "PRIVATE"
						return map[string]any{"whole": shared, "inner": inner}
					}}).props(t, "looked_up")
					if mustJSON(got["whole"]) != `{"inner":{}}` || mustJSON(got["inner"]) != `{}` {
						t.Errorf("output = %s; want the edited label omitted", mustJSON(got))
					}
				})
			}
		})
	})
}

func TestRuleIntersectsContainersInsideSharedTypedValues(t *testing.T) {
	type wrapper struct{ Inner map[string]any }
	type named map[string]any
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, kind := range []string{"slice", "pointer", "map", "struct"} {
				for _, payload := range []string{"args", "result"} {
					t.Run(kind+"/"+payload, func(t *testing.T) {
						inner := map[string]any{"label": "public", "keep": "k"}
						shared := map[string]any{
							"slice": []map[string]any{inner}, "pointer": &wrapper{inner},
							"map": named{"in": inner}, "struct": wrapper{inner},
						}[kind]
						args := map[string]any{"shared": shared}
						result := map[string]any{"shared": shared}
						photo := map[string]any{"type": "image", "data": []byte("PRIVATE")}
						if payload == "args" {
							args["photo"] = photo
						} else {
							result["photo"] = photo
						}
						got := combinedSnapshotResultRule(t, capture, spans, args, result, ToolEventRule{Properties: func(map[string]any, any) map[string]any {
							inner["label"] = "PRIVATE"
							return map[string]any{"inner": inner}
						}}).props(t, "looked_up")
						if mustJSON(got["inner"]) != `{"keep":"k"}` {
							t.Errorf("inner = %s; want the edited label omitted", mustJSON(got["inner"]))
						}
					})
				}
			}
		})
	})
}

func TestRuleOmitsContainersCutFromTheSnapshot(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, cut := range []string{"depth", "past_budget"} {
				t.Run(cut, func(t *testing.T) {
					deepMap, deepList := map[string]any{"label": "public"}, []any{"public"}
					root := map[string]any{"a_photo": map[string]any{"type": "image", "data": []byte("PRIVATE")}}
					if cut == "depth" {
						var nested any = map[string]any{"m": deepMap, "l": deepList}
						for range maxWalkDepth {
							nested = map[string]any{"in": nested}
						}
						root["b_deep"] = nested
					} else {
						items := make([]any, maxWalkNodes)
						root["b_items"], root["c_map"], root["d_list"] = items, deepMap, deepList
					}
					got := combinedSnapshotRule(t, capture, spans, root, ToolEventRule{Properties: func(map[string]any, any) map[string]any {
						deepMap["label"], deepList[0] = "PRIVATE", "PRIVATE"
						return map[string]any{"m": deepMap, "l": deepList}
					}}).props(t, "looked_up")
					if strings.Contains(mustJSON([]any{got["m"], got["l"]}), "PRIVATE") {
						t.Errorf("output = %s; want the unverified values omitted", mustJSON(got))
					}
				})
			}
		})
	})
}

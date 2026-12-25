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

func TestRuleOmitsUnverifiableContainersInACutSnapshot(t *testing.T) {
	type wrapper struct{ Inner map[string]any }
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, holder := range []string{"struct", "pointer", "structs", "array", "shallow_hit", "payload_budget"} {
				t.Run(holder, func(t *testing.T) {
					inner := map[string]any{"label": "public"}
					var held any = map[string]any{"holder": map[string]any{
						"struct": wrapper{inner}, "pointer": &wrapper{inner},
						"structs": []wrapper{{inner}}, "array": [1]map[string]any{inner},
					}[holder]}
					for range maxWalkDepth {
						held = map[string]any{"in": held}
					}
					photo := map[string]any{"type": "image", "data": []byte("PRIVATE")}
					args := map[string]any{"photo": photo, "deep": held}
					pick := func() any { return inner }
					switch holder {
					case "shallow_hit":
						var deep any = inner
						for range maxWalkDepth - 2 {
							deep = map[string]any{"in": deep}
						}
						// "a" is walked first and cuts what "b" then reuses from the memo.
						child := map[string]any{"leaf": map[string]any{"label": "public"}}
						inner["child"] = child
						args = map[string]any{"photo": photo, "a": deep, "b": inner}
						inner = child["leaf"].(map[string]any)
						pick = func() any { return inner }
					case "payload_budget":
						items := make([]any, maxWalkNodes+1)
						for index := range items {
							items[index] = "public"
						}
						photo["data"] = items
						args = map[string]any{"photo": photo}
						inner = map[string]any{"label": "public"}
						pick = func() any { return items[:1:1] }
					}
					top := map[string]any{"keep": "k"}
					args["top"] = top
					got := combinedSnapshotRule(t, capture, spans, args, ToolEventRule{Properties: func(map[string]any, any) map[string]any {
						inner["label"] = "PRIVATE"
						return map[string]any{"picked": pick(), "scalar": "kept", "built": map[string]any{"in": top, "note": "x"}}
					}}).props(t, "looked_up")
					// A rule-built object keeps only what can still be verified inside it.
					built := `{"in":{"keep":"k"}}`
					if holder == "payload_budget" {
						built = `{"in":{}}`
					}
					if actual := mustJSON(got["built"]); actual != built {
						t.Errorf("built = %s, want %s", actual, built)
					}
					if picked := mustJSON(got["picked"]); strings.Contains(picked, "public") || strings.Contains(picked, "PRIVATE") || got["scalar"] != "kept" {
						t.Errorf("output = %.200s; want nothing unverified", mustJSON(got))
					}
				})
			}
		})
	})
}

func TestRuleReturnsEditedTypedValuesAsBefore(t *testing.T) {
	type wrapper struct{ Label string }
	type named map[string]any
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			pointer, typed := &wrapper{"public"}, named{"label": "public"}
			list := []map[string]any{{"label": "public"}}
			args := map[string]any{"photo": map[string]any{"type": "image", "data": []byte("PRIVATE")}, "s": wrapper{"public"}, "p": pointer, "m": typed, "l": list}
			got := combinedSnapshotRule(t, capture, spans, args, ToolEventRule{Properties: func(live map[string]any, _ any) map[string]any {
				live["s"] = wrapper{strings.Clone("PRIVATE")}
				pointer.Label, typed["label"], list[0]["label"] = "PRIVATE", "PRIVATE", "PRIVATE"
				return map[string]any{"s": live["s"], "p": pointer, "m": typed, "l": list}
			}}).props(t, "looked_up")
			want := `[{"Label":"PRIVATE"},{"Label":"public"},{"label":"public"},[{"label":"public"}]]`
			if actual := mustJSON([]any{got["s"], got["p"], got["m"], got["l"]}); actual != want {
				t.Errorf("output = %s, want %s", actual, want)
			}
		})
	})
}

func recordSnapshotRule(t *testing.T, capture, spans bool, order string, args map[string]any, between func(), result any, properties func(map[string]any, any) map[string]any) map[string]any {
	t.Helper()
	rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up", Properties: properties}}}))
	_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	if order == "combined" {
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args, Result: result, Error: Ptr(false)})
	} else {
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
		between()
		interaction.RecordToolResult("t", ToolResult{Result: result, Error: Ptr(false)})
	}
	interaction.End(EndOptions{})
	return rec.props(t, "looked_up")
}

// A field stripped from the result stays out although the argument snapshot, taken before the
// marker was added, still holds it.
func TestRuleKeepsResultRestrictionsBesideTheArgumentSnapshot(t *testing.T) {
	const secret = "PRIVATE_CANARY"
	markers := map[string]struct {
		key, payload string
		marker, held any
	}{
		"media":  {"mime_type", "data", "image/png", secret},
		"type":   {"type", "base64", "image", secret},
		"blob":   {"type", "content", "blob", secret},
		"buffer": {"type", "data", "Buffer", []any{80, 81}},
	}
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for name, marker := range markers {
				if name == "blob" && !spans {
					continue // legacy mode does not strip a blob's content
				}
				for _, photo := range []bool{false, true} {
					for _, picked := range []string{"result", "args"} {
						t.Run(strings.Join([]string{name, picked, mustJSON(photo)}, "/"), func(t *testing.T) {
							item := map[string]any{marker.payload: marker.held, "label": "public"}
							args := map[string]any{"item": item}
							if photo {
								args["photo"] = map[string]any{"type": "image", "data": []byte("OTHER")}
							}
							got := recordSnapshotRule(t, capture, spans, "separate", args, func() { item[marker.key] = marker.marker }, item, func(live map[string]any, result any) map[string]any {
								delete(item, marker.key)
								if picked == "args" {
									return map[string]any{"picked": live["item"], "whole": live}
								}
								return map[string]any{"picked": result}
							})
							if text := mustJSON([]any{got["picked"], got["whole"]}); strings.Contains(text, secret) || strings.Contains(text, "80") {
								t.Errorf("output = %s; want the payload omitted", text)
							}
							if name != "buffer" && mustJSON(got["picked"]) != `{"label":"public"}` {
								t.Errorf("picked = %s; want the label kept", mustJSON(got["picked"]))
							}
						})
					}
				}
			}
		})
	})
}

func TestRuleChecksOnlyContainersReachableFromThePayloadField(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, order := range []string{"combined", "separate"} {
				for _, payload := range []string{"args", "result"} {
					t.Run(order+"/"+payload, func(t *testing.T) {
						inner := map[string]any{"label": "public"}
						shared := map[string]any{"inner": inner}
						args := map[string]any{"label": "public", "own": map[string]any{"label": "public"}, "shared": shared}
						result := map[string]any{"label": "public", "own": map[string]any{"label": "public"}, "shared": shared}
						held, plain := args, result
						if payload == "result" {
							held, plain = result, args
						}
						held["photo"] = map[string]any{"type": "image", "data": []byte("PRIVATE")}
						got := recordSnapshotRule(t, capture, spans, order, args, func() {}, result, func(map[string]any, any) map[string]any {
							for _, edited := range []map[string]any{args, result, args["own"].(map[string]any), result["own"].(map[string]any), inner} {
								edited["label"] = "new"
							}
							return map[string]any{"plain": plain, "held": held, "inner": inner}
						})
						want := `[{"label":"new","own":{"label":"new"},"shared":{"inner":{}}},{"own":{},"photo":{"type":"image"},"shared":{"inner":{}}},{}]`
						if actual := mustJSON([]any{got["plain"], got["held"], got["inner"]}); actual != want {
							t.Errorf("output = %s, want %s", actual, want)
						}
					})
				}
			}
		})
	})
}

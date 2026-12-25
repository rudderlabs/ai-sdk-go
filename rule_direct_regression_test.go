package rudderstackai

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"weak"
)

func TestDirectRuleOmitsUnwrappedBufferData(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, route := range []string{"same_position", "sibling", "fresh", "shifted", "buffer_root"} {
				t.Run(route, func(t *testing.T) {
					bytes := []any{80, 82, 73, 86, 65, 84, 69}
					photo := map[string]any{"type": "Buffer", "data": bytes}
					args := map[string]any{"photo": photo, "label": "PUBLIC"}
					switch route {
					case "same_position":
						delete(args, "label")
					case "buffer_root":
						photo["label"] = "PUBLIC"
					}
					rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
						"lookup": {Event: "looked_up", Properties: func(args map[string]any, _ any) map[string]any {
							if route == "buffer_root" {
								return map[string]any{"picked": photo, "label": "PUBLIC"}
							}
							return map[string]any{"picked": args}
						}},
					}}))
					_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
					want := `{"label":"PUBLIC"}`
					switch route {
					case "same_position":
						args["photo"] = photo["data"]
						want = `{}`
					case "sibling":
						args["moved"] = photo["data"]
						delete(args, "photo")
					case "fresh":
						args["photo"] = map[string]any{"moved": photo["data"], "label": "PUBLIC"}
					case "shifted":
						args["photo"] = bytes[1:4]
					case "buffer_root":
						photo["moved"] = photo["data"]
						delete(photo, "data")
						delete(photo, "type")
					}
					interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
					interaction.End(EndOptions{})
					props := rec.props(t, "looked_up")
					if route == "buffer_root" {
						want := `null`
						if !spans { // legacy mode keeps a Buffer picked as the whole property
							want = `{"data":[80,82,73,86,65,84,69],"label":"PUBLIC","type":"Buffer"}`
						}
						if got := mustJSON(props["picked"]); got != want || props["label"] != "PUBLIC" {
							t.Fatalf("picked = %s, want %s and the public label", got, want)
						}
					} else if got := mustJSON(props["picked"]); got != want {
						t.Fatalf("picked = %s, want %s", got, want)
					}
				})
			}
		})
	})
}

// A rule that takes values out of a payload itself sends them.
func TestDirectRuleSendsValuesTakenOutOfAPayload(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			bytes := []any{80, 82, 73, 86, 65, 84, 69}
			calls := 0
			opaque := &encodedRulePayload{calls: &calls}
			raw := json.RawMessage(`[80,82,73,86,65,84,69]`)
			item := map[string]any{"text": "PRIVATE_CANARY", "bytes": bytes, "opaque": opaque, "raw": raw}
			photo := map[string]any{"mime_type": "image/png", "data": []any{item}, "label": "PUBLIC"}
			_, rec := directRuleRegression(t, capture, spans, map[string]any{"photo": photo}, ToolEventRule{
				Properties: func(args map[string]any, _ any) map[string]any {
					return map[string]any{"picked": map[string]any{
						"photo": args["photo"], "moved": item, "copy": maps.Clone(item), "text": item["text"], "bytes": bytes[:3], "opaque": opaque, "label": "PUBLIC",
					}}
				},
			})
			const taken = `{"bytes":[80,82,73,86,65,84,69],"opaque":[80,82,73,86,65,84,69],"raw":[80,82,73,86,65,84,69],"text":"PRIVATE_CANARY"}`
			const want = `{"bytes":[80,82,73],"copy":` + taken + `,"label":"PUBLIC","moved":` + taken + `,"opaque":[80,82,73,86,65,84,69],"photo":{"label":"PUBLIC","mime_type":"image/png"},"text":"PRIVATE_CANARY"}`
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != want {
				t.Fatalf("picked = %s, want %s", got, want)
			}
			if calls != 1 {
				t.Fatalf("payload serializer called %d times, want 1", calls)
			}
		})
	})
}

func TestDirectRuleOmitsCopiedBufferData(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, route := range []string{"same_position", "sibling", "append", "numeric_append", "subslice", "range_overlap", "serializer"} {
				t.Run(route, func(t *testing.T) {
					bytes := []any{80, 82, 73, 86, 65, 84, 69}
					photo := map[string]any{"type": "Buffer", "data": bytes}
					args := map[string]any{"photo": photo}
					rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
						"lookup": {Event: "looked_up", Properties: func(args map[string]any, _ any) map[string]any {
							return map[string]any{"picked": args, "label": "PUBLIC"}
						}},
					}}))
					_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					var overlap []any
					if route == "range_overlap" {
						overlap = append([]any{"PUBLIC"}, bytes...)
						photo["data"] = overlap[1:]
					}
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
					var calls int
					delete(args, "photo")
					switch route {
					case "same_position":
						args["photo"] = slices.Clone(bytes)
					case "sibling":
						args["moved"] = slices.Clone(bytes)
					case "append":
						args["moved"] = append(bytes[:len(bytes):len(bytes)], "PUBLIC")
					case "numeric_append":
						args["moved"] = append(append([]any{42}, bytes...), 99)
					case "subslice":
						args["moved"] = slices.Clone(bytes[1:4])
					case "range_overlap":
						overlap[1] = "PUBLIC"
						args["moved"] = overlap
					case "serializer":
						args["moved"] = &encodedRulePayload{calls: &calls}
					}
					interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
					interaction.End(EndOptions{})
					props := rec.props(t, "looked_up")
					if got := mustJSON(props["picked"]); got != `{}` || props["label"] != "PUBLIC" {
						t.Fatalf("want only the public label and an empty pick, got %s", mustJSON(props))
					}
					if calls != 0 {
						t.Fatalf("serializer added beside the saved copy called %d times, want 0", calls)
					}
				})
			}
		})
	})
}

func TestRejectedRuleReleasesItsPayloadReport(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithCaptureContent(false), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
			"lookup": {Event: "looked_up", When: func(map[string]any, any) bool { return false }, Properties: func(map[string]any, any) map[string]any {
				t.Fatal("rejecting rule evaluated its properties")
				return nil
			}},
		}}))
		_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
		args := map[string]any{"photo": map[string]any{"type": "image", "data": []byte(strings.Repeat("A", 1<<20))}}
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
		if !interaction.toolsByID["t"].savedCopies {
			t.Fatal("the report did not note its payload before the result")
		}
		interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
		if interaction.toolsByID["t"].argsContent.boxes != nil {
			t.Error("snapshot retained after the rule settled")
		}
		interaction.End(EndOptions{})
	})
}

type encodedRulePayload struct{ calls *int }

func (value *encodedRulePayload) MarshalJSON() ([]byte, error) {
	*value.calls++
	return []byte(`[80,82,73,86,65,84,69]`), nil
}

func TestDirectRuleKeepsPhotoRestrictionAfterPrefixRemoval(t *testing.T) {
	const payload = "UFJJVkFURV9DQU5BUlk="
	const photo = "data:image/png;base64," + payload
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, shape := range []string{"map", "list", "buffer_first"} {
				t.Run(shape, func(t *testing.T) {
					args := map[string]any{"photo": photo}
					want := `{"photo":"data:image/png"}`
					items := []any{photo}
					if shape == "buffer_first" {
						items = append([]any{map[string]any{"type": "Buffer", "data": []any{65}}}, items...)
					}
					if shape != "map" {
						args["photo"] = items
						want = `{"photo":["data:image/png"]}`
					}
					rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
						"lookup": {Event: "looked_up", Properties: func(args map[string]any, _ any) map[string]any {
							return map[string]any{"picked": args}
						}},
					}}))
					_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
					if shape == "map" {
						args["photo"] = payload
					} else {
						items[len(items)-1] = payload
					}
					interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
					interaction.End(EndOptions{})
					if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != want {
						t.Errorf("picked = %s, want %s", got, want)
					}
				})
			}
		})
	})
}

func TestDirectRuleSendsPayloadMovedIntoItsOwnObject(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			photo := map[string]any{"mime_type": "image/png", "data": "PRIVATE_CANARY", "label": "PUBLIC"}
			rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
				"lookup": {Event: "looked_up", Properties: func(_ map[string]any, result any) map[string]any {
					live := result.(map[string]any)
					live["moved"] = live["data"]
					delete(live, "mime_type")
					delete(live, "data")
					return map[string]any{"picked": map[string]any{"moved": live["moved"], "label": live["label"]}}
				}},
			}}))
			_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: photo})
			interaction.End(EndOptions{})
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{"label":"PUBLIC","moved":"PRIVATE_CANARY"}` {
				t.Errorf("picked = %s; want the object as the rule built it", got)
			}
		})
	})
}

func directRuleRegression(t *testing.T, capture, spans bool, args map[string]any, rule ToolEventRule) (any, *recorder) {
	t.Helper()
	rule.Event = "looked_up"
	rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
	_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
	initial := interaction.toolsByID["t"].argsContent.value
	interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
	interaction.End(EndOptions{})
	return initial, rec
}

func TestDirectRuleByValueStructKeepsMediaStrip(t *testing.T) {
	type Meta struct {
		MimeType string `json:"mime_type,omitempty"`
	}
	type photo struct {
		*Meta
		Data string `json:"data"`
	}
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			meta := &Meta{MimeType: "image/png"}
			initial, rec := directRuleRegression(t, capture, spans, map[string]any{
				"photo": photo{Meta: meta, Data: "PRIVATE_CANARY"}, "sibling": "PRIVATE",
			}, ToolEventRule{Properties: func(args map[string]any, _ any) map[string]any {
				meta.MimeType = ""
				args["sibling"] = "PUBLIC"
				return map[string]any{"picked": args}
			}})
			if got := mustJSON(initial); got != `{"photo":{"mime_type":"image/png"},"sibling":"PRIVATE"}` {
				t.Errorf("initial args = %s; want media marker without data", got)
			}
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{"photo":{"mime_type":"image/png"},"sibling":"PRIVATE"}` {
				t.Errorf("picked = %s; want the saved arguments", got)
			}
			if strings.Contains(mustJSON(rec.all()), "PRIVATE_CANARY") {
				t.Error("an emitted event contains PRIVATE_CANARY")
			}
		})
	})
}

func TestDirectRuleByValueNonMediaStructKeepsOverwrite(t *testing.T) {
	type row struct {
		Data    string           `json:"data"`
		Encoded round2Serialized `json:"encoded"`
	}
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			calls := 0
			initial, rec := directRuleRegression(t, capture, spans, map[string]any{
				"row":  row{Data: "PRIVATE", Encoded: round2Serialized{&calls, "PUBLIC"}},
				"edit": struct{ Data string }{"PRIVATE"},
			}, ToolEventRule{Properties: func(args map[string]any, _ any) map[string]any {
				args["edit"] = struct{ Data string }{"PUBLIC"}
				return map[string]any{"picked": args}
			}})
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{"edit":{"Data":"PUBLIC"},"row":{"data":"PRIVATE","encoded":"PUBLIC"}}` || calls != 1 {
				t.Errorf("initial = %s, picked = %s, serializer calls = %d; want overwrite and one call", mustJSON(initial), got, calls)
			}
		})
	})
}

type failsOnceValue struct {
	calls *int
	panic bool
}

func (value failsOnceValue) MarshalJSON() ([]byte, error) {
	*value.calls++
	if *value.calls == 1 {
		if value.panic {
			panic("first call")
		}
		return nil, errors.New("first call")
	}
	return []byte(`"PRIVATE_CANARY"`), nil
}

func TestDirectRuleByValueSerializerFailureStaysFailed(t *testing.T) {
	type Embedded struct{ Field failsOnceValue }
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, failure := range []string{"error", "panic"} {
				t.Run(failure, func(t *testing.T) {
					calls := 0
					initial, rec := directRuleRegression(t, capture, spans, map[string]any{
						"row": struct{ Field failsOnceValue }{failsOnceValue{&calls, failure == "panic"}},
					}, ToolEventRule{Properties: func(args map[string]any, _ any) map[string]any {
						return map[string]any{"picked": args}
					}})
					const want = `{"row":{"Field":null}}`
					if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != want || mustJSON(initial) != want || calls != 1 {
						t.Errorf("initial = %s, picked = %s, serializer calls = %d; want %s and one call", mustJSON(initial), got, calls, want)
					}
				})
			}
			t.Run("embedded", func(t *testing.T) {
				calls := 0
				initial, rec := directRuleRegression(t, capture, spans, map[string]any{
					"row": struct{ *Embedded }{&Embedded{Field: failsOnceValue{calls: &calls}}},
				}, ToolEventRule{Properties: func(args map[string]any, _ any) map[string]any {
					return map[string]any{"picked": args}
				}})
				if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{"row":{"Field":null}}` || mustJSON(initial) != `{"row":{"Field":null}}` || calls != 1 {
					t.Errorf("initial = %s, picked = %s, serializer calls = %d; want failed field null and one call", mustJSON(initial), got, calls)
				}
			})
		})
	})
}

func TestDirectRuleUnpairedBoxIsOmitted(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			oldCalls, freshCalls := 0, 0
			args := map[string]any{"row": round2Serialized{&oldCalls, "PRIVATE_CANARY"}}
			_, rec := directRuleRegression(t, capture, spans, args, ToolEventRule{Properties: func(args map[string]any, _ any) map[string]any {
				delete(args, "row")
				args["row"] = round2Serialized{&freshCalls, "PUBLIC"}
				return map[string]any{"picked": args}
			}})
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{}` || oldCalls != 1 || freshCalls != 0 {
				t.Errorf("picked = %s, old/fresh serializer calls = %d/%d; want the unpaired value omitted", got, oldCalls, freshCalls)
			}
		})
	})
}

func TestDirectRuleNestedSerializerRejectsChangedReceiver(t *testing.T) {
	type Embedded struct{ Field round2Serialized }
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			oldCalls, freshCalls := 0, 0
			row := &Embedded{round2Serialized{&oldCalls, "PRIVATE"}}
			args := map[string]any{"row": struct{ *Embedded }{row}, "sibling": "PRIVATE"}
			_, rec := directRuleRegression(t, capture, spans, args, ToolEventRule{Properties: func(args map[string]any, _ any) map[string]any {
				row.Field = round2Serialized{&freshCalls, "PRIVATE_CANARY"}
				args["sibling"] = "PUBLIC"
				return map[string]any{"picked": args}
			}})
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{"row":{},"sibling":"PUBLIC"}` || oldCalls != 1 || freshCalls != 0 {
				t.Errorf("picked = %s, calls = %d/%d; want only the verified sibling and no serializer retry", got, oldCalls, freshCalls)
			}
		})
	})
}

func TestDirectRuleNestedSerializerKeepsDetachedRouteParity(t *testing.T) {
	type Embedded struct{ Field round5Box }
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			calls := 0
			label := "PRIVATE"
			row := struct{ *Embedded }{&Embedded{round5Box{&label, &calls}}}
			initial, rec := directRuleRegression(t, capture, spans, map[string]any{"row": row}, ToolEventRule{
				When: func(map[string]any, any) bool {
					if calls != 1 {
						t.Errorf("serializer calls before When = %d; want one", calls)
					}
					return true
				},
				Properties: func(args map[string]any, _ any) map[string]any {
					label = "PUBLIC"
					return map[string]any{"picked": []any{args["row"], args["row"]}}
				},
			})
			if got := mustJSON(initial); got != `{"row":{"Field":"PRIVATE"}}` {
				t.Errorf("initial = %s; want the report-time value", got)
			}
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `[{"Field":"PUBLIC"},{"Field":"PUBLIC"}]` || calls != 2 {
				t.Errorf("picked = %s, calls = %d; want the current value and one call per report", got, calls)
			}
		})
	})
}

func TestBoxedSerializerLookupRejectsReusedAddress(t *testing.T) {
	calls := 0
	original := reflect.ValueOf(round2Serialized{&calls, "PRIVATE_CANARY"})
	fresh := reflect.ValueOf(round2Serialized{&calls, "PUBLIC"})
	staleKey := boxedSerializer{box: serializerBox(original)}
	freshKey := boxedSerializer{box: serializerBox(fresh)}
	staleKey.box.data = freshKey.box.data
	rule := &ruleWalk{argBoxes: &boxedField{outputs: map[boxedSerializer]boxedOutput{
		staleKey: {value: "PRIVATE_CANARY", kept: true},
	}}}
	if got, reused := rule.boxedOutput(freshKey, nil); reused {
		t.Errorf("fresh box received the stale output %v", got)
	}
	runtime.KeepAlive(original)
	runtime.KeepAlive(fresh)
}

type boxedChild struct {
	child *[4096]byte
	text  string
}

func (value boxedChild) MarshalJSON() ([]byte, error) {
	return []byte(value.text), nil
}

func TestDirectRuleRejectingWhenDoesNotPinBoxedSerializer(t *testing.T) {
	type Embedded struct{ Field boxedChild }
	for _, route := range []string{"boxed", "embedded"} {
		t.Run(route, func(t *testing.T) {
			checkRejectingWhenDoesNotPinBoxedSerializer(t, func(value boxedChild) any {
				if route == "embedded" {
					return struct{ *Embedded }{&Embedded{value}}
				}
				return value
			})
		})
	}
}

func checkRejectingWhenDoesNotPinBoxedSerializer(t *testing.T, wrapValue func(boxedChild) any) {
	t.Helper()
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			var child weak.Pointer[[4096]byte]
			args := make(map[string]any)
			func() {
				value := boxedChild{new([4096]byte), `"PRIVATE"`}
				child = weak.Make(value.child)
				args["row"] = wrapValue(value)
			}()
			ran := false
			_, rec := directRuleRegression(t, capture, spans, args, ToolEventRule{
				When: func(args map[string]any, _ any) bool {
					ran = true
					delete(args, "row")
					runtime.GC()
					if child.Value() != nil {
						t.Error("rejecting When retained a removed serializer child")
					}
					return false
				},
				Properties: func(map[string]any, any) map[string]any {
					t.Error("Properties ran after When rejected")
					return nil
				},
			})
			if !ran || len(rec.named("looked_up")) != 0 {
				t.Error("want When to run and suppress the event")
			}
		})
	})
}

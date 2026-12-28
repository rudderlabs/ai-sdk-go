package rudderstackai

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

const rulePayloadText = "UFJJVkFURV9DQU5BUlk="

// recordRuleCall reports one call to a tool with the rule, its result with it or on its own.
func recordRuleCall(t *testing.T, capture, spans, combined bool, args map[string]any, between func(), result any, properties func(map[string]any, any) map[string]any) map[string]any {
	t.Helper()
	rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up", Properties: properties}}}))
	_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	if combined {
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args, Result: result, Error: Ptr(false)})
	} else {
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
		between()
		interaction.RecordToolResult("t", ToolResult{Result: result, Error: Ptr(false)})
	}
	interaction.End(EndOptions{})
	return rec.props(t, "looked_up")
}

// The payload is recognizable only in the result; the arguments held it as plain base64.
func TestRuleSendsSavedCopiesOfAPayloadPrefixedBeforeTheResult(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, list := range []bool{false, true} {
				args := map[string]any{"photo": rulePayloadText, "label": "public"}
				photos := []any{rulePayloadText}
				if list {
					args["photo"] = photos
				}
				const prefix = "data:image/png;base64,"
				got := recordRuleCall(t, capture, spans, false, args, func() {
					if list {
						photos[0] = prefix + rulePayloadText
					} else {
						args["photo"] = prefix + rulePayloadText
					}
				}, args, func(_ map[string]any, result any) map[string]any {
					if list {
						photos[0] = strings.TrimPrefix(photos[0].(string), prefix)
					} else {
						args["photo"] = strings.TrimPrefix(args["photo"].(string), prefix)
					}
					return map[string]any{"picked": result}
				})
				want := `{"label":"public","photo":"data:image/png"}`
				if list {
					want = `{"label":"public","photo":["data:image/png"]}`
				}
				if actual := mustJSON(got["picked"]); actual != want {
					t.Errorf("list=%t: picked = %s, want %s", list, actual, want)
				}
			}
		})
	})
}

func TestRulePayloadCallSendsSavedCopies(t *testing.T) {
	type namedByte byte
	payloads := map[string]struct {
		value     any
		want      string
		spansOnly bool // spans off, a blob keeps its content
	}{
		"image":       {map[string]any{"type": "image", "data": rulePayloadText}, `{"type":"image"}`, false},
		"bytes":       {[]byte("PRIVATE"), ``, false},
		"array":       {[3]byte{1, 2, 3}, ``, false},
		"named_bytes": {[]namedByte{1, 2, 3}, ``, false},
		"in_list":     {[]any{[]byte("PRIVATE")}, `[]`, false},
		"data_uri":    {"data:image/png;base64," + rulePayloadText, `"data:image/png"`, false},
		"blob":        {map[string]any{"type": "blob", "content": rulePayloadText}, `{"type":"blob"}`, true},
		"buffer":      {map[string]any{"type": "Buffer", "data": []any{1, 2}}, ``, false},
		"typed":       {struct{ Photo []byte }{[]byte("PRIVATE")}, `{}`, false},
	}
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for name, payload := range payloads {
				for _, combined := range []bool{false, true} {
					for _, field := range []string{"args", "result"} {
						if payload.spansOnly && !spans {
							continue
						}
						t.Run(strings.Join([]string{name, field, mustJSON(combined)}, "/"), func(t *testing.T) {
							side := func() map[string]any {
								return map[string]any{"label": "public", "gone": "x", "row": map[string]any{"ssn": "1"}}
							}
							args, result := side(), side()
							held := args
							if field == "result" {
								held = result
							}
							held["photo"] = payload.value
							got := recordRuleCall(t, capture, spans, combined, args, func() {}, result, func(map[string]any, any) map[string]any {
								for _, live := range []map[string]any{args, result} {
									live["label"], live["photo"] = "***", nil
									delete(live, "gone")
									live["row"].(map[string]any)["ssn"] = "***"
								}
								return map[string]any{"args": args, "result": result, "row": args["row"], "built": map[string]any{"label": args["label"]}, "own": args["label"]}
							})
							plain, photo := `{"gone":"x","label":"public","row":{"ssn":"1"}}`, `{"gone":"x","label":"public","row":{"ssn":"1"}}`
							if payload.want != "" {
								photo = `{"gone":"x","label":"public","photo":` + payload.want + `,"row":{"ssn":"1"}}`
							}
							want := `[` + photo + `,` + plain
							if field == "result" {
								want = `[` + plain + `,` + photo
							}
							// An object the rule builds and a value returned on its own carry the rule's changes.
							want += `,{"ssn":"1"},{"label":"***"},"***"]`
							if actual := mustJSON([]any{got["args"], got["result"], got["row"], got["built"], got["own"]}); actual != want {
								t.Errorf("output = %s, want %s", actual, want)
							}
						})
					}
				}
			}
		})
	})
}

// A payload anywhere in a batch is captured before the batch's rules run, so it covers all its calls.
func TestRulePayloadCoversItsBatch(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, other := range []string{"payload", "no_payload", "no_rule"} {
				for _, otherFirst := range []bool{false, true} {
					for _, when := range []bool{false, true} {
						t.Run(strings.Join([]string{other, mustJSON(otherFirst), mustJSON(when)}, "/"), func(t *testing.T) {
							var photo any = "raw"
							if other == "payload" {
								photo = []byte("PRIVATE")
							}
							first := ToolCall{ID: "p", Name: "photo", Args: map[string]any{"photo": photo, "label": "public"}, Error: Ptr(false)}
							if other == "no_rule" {
								first.Name = "undeclared"
							}
							second := ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"label": "public", "gone": "x"}}
							calls := []ToolCall{second, first}
							if otherFirst {
								calls = []ToolCall{first, second}
							}
							edit := func(args map[string]any, result any) map[string]any {
								args["label"] = "***"
								delete(args, "gone")
								if result, ok := result.(map[string]any); ok {
									result["label"] = "***"
								}
								return map[string]any{"picked": args, "result": result}
							}
							rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
								"photo":  {Event: "photo_taken", When: func(map[string]any, any) bool { return when }, Properties: edit},
								"lookup": {Event: "looked_up", Properties: edit},
							}}))
							_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
							interaction.RecordToolCalls(calls...)
							interaction.RecordToolResult("t", ToolResult{Result: map[string]any{"label": "public"}, Error: Ptr(false)})
							interaction.End(EndOptions{})

							lookup, taken := `[{"gone":"x","label":"public"},{"label":"public"}]`, `{"label":"public"}`
							if other != "payload" {
								lookup, taken = `[{"label":"***"},{"label":"***"}]`, `{"label":"***","photo":"raw"}`
							}
							got := rec.props(t, "looked_up")
							if actual := mustJSON([]any{got["picked"], got["result"]}); actual != lookup {
								t.Errorf("lookup = %s, want %s", actual, lookup)
							}
							if events := rec.named("photo_taken"); other != "no_rule" && when {
								if actual := mustJSON(events[0].Properties["picked"]); actual != taken {
									t.Errorf("photo = %s, want %s", actual, taken)
								}
							} else if len(events) != 0 {
								t.Errorf("rejected rule sent %d events", len(events))
							}
						})
					}
				}
			}
		})
	})
}

// Without a payload the live values are sent.
func TestRuleWithoutPayloadSendsLiveValues(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for name, value := range map[string]any{"mask": "[REDACTED]", "null": nil, "zero": 0, "part": "S***T"} {
				for _, combined := range []bool{false, true} {
					t.Run(name+"/"+mustJSON(combined), func(t *testing.T) {
						user, rows := map[string]any{"email": "SECRET", "gone": "x"}, []any{"a", "b"}
						args := map[string]any{"user": user, "rows": rows}
						got := recordRuleCall(t, capture, spans, combined, args, func() {}, args, func(live map[string]any, result any) map[string]any {
							user["email"] = value
							delete(user, "gone")
							live["rows"] = rows[1:]
							return map[string]any{"args": live, "result": result, "user": user}
						})
						sent := `{"email":` + mustJSON(value) + `}`
						whole := `{"rows":["b"],"user":` + sent + `}`
						if actual, want := mustJSON([]any{got["args"], got["result"], got["user"]}), `[`+whole+`,`+whole+`,`+sent+`]`; actual != want {
							t.Errorf("output = %s, want %s", actual, want)
						}
					})
				}
			}
		})
	})
}

// A shortened list is a new list, so on its own it has no saved copy; inside its object it does.
func TestRulePayloadCallListEdits(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for name, test := range map[string]struct {
				edit func([]any) []any
				want string
			}{
				"shortened": {func(rows []any) []any { return rows[1:] }, `["b"]`},
				"replaced":  {func(rows []any) []any { rows[0] = "***"; return rows }, `["a","b"]`},
				"swapped":   {func(rows []any) []any { rows[0], rows[1] = rows[1], rows[0]; return rows }, `["a","b"]`},
				"rebuilt":   {func(rows []any) []any { return []any{"***", rows[1]} }, `["***","b"]`},
			} {
				t.Run(name, func(t *testing.T) {
					args := map[string]any{"photo": []byte("PRIVATE"), "rows": []any{"a", "b"}}
					got := recordRuleCall(t, capture, spans, false, args, func() {}, "done", func(live map[string]any, _ any) map[string]any {
						live["rows"] = test.edit(live["rows"].([]any))
						return map[string]any{"rows": live["rows"], "whole": live}
					})
					if mustJSON(got["rows"]) != test.want || mustJSON(got["whole"]) != `{"rows":["a","b"]}` {
						t.Errorf("output = %s, want rows %s and the saved arguments", mustJSON(got), test.want)
					}
				})
			}
		})
	})
}

func TestRuleOfALateNamedCall(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, payload := range []bool{false, true} {
				t.Run(mustJSON(payload), func(t *testing.T) {
					args, result := map[string]any{"label": "public"}, map[string]any{"label": "public"}
					if payload {
						args["photo"] = []byte("PRIVATE")
					}
					rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {
						Event: "looked_up", Properties: func(args map[string]any, result any) map[string]any {
							result.(map[string]any)["label"] = "***"
							return map[string]any{"picked": result}
						},
					}}}))
					_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					interaction.RecordToolCalls(ToolCall{ID: "t", Args: args})
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup"})
					interaction.RecordToolResult("t", ToolResult{Result: result, Error: Ptr(false)})
					interaction.End(EndOptions{})
					want := `{"label":"public"}`
					if capture && !payload { // else the arguments held a payload, or were never read
						want = `{"label":"***"}`
					}
					if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != want {
						t.Errorf("picked = %s, want %s", got, want)
					}
				})
			}
		})
	})
}

// What lies past the depth cap is unseen, so such a call sends the saved copies too.
func TestRuleSendsSavedCopiesOfAReportCutByDepth(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, levels := range []int{29, 30} { // the photo, then its fields, are past the cap
				photo := map[string]any{"mime_type": "image/png", "data": "PRIVATE"}
				holder := map[string]any{"photo": photo}
				args, user := holder, map[string]any{"email": "public"}
				for range levels {
					args = map[string]any{"next": args}
				}
				args["user"] = user
				got := recordRuleCall(t, capture, spans, false, args, func() {}, "done", func(map[string]any, any) map[string]any {
					delete(photo, "mime_type")
					user["email"] = "***"
					return map[string]any{"holder": holder, "user": user}
				})
				want := map[int]string{29: `{"photo":{}}`, 30: `{}`}[levels]
				if mustJSON(got["holder"]) != want || mustJSON(got["user"]) != `{"email":"public"}` {
					t.Errorf("levels %d: output = %s, want holder %s and the saved user", levels, mustJSON(got), want)
				}
			}
		})
	})
}

// The image is in the arguments at call start; the result comes in a later report, after a pause, or never.
func TestRuleSendsSavedCopiesWithALaterResult(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, resultKind := range []string{"none", "plain", "own_image", "shared_image"} {
				for _, life := range []string{"open", "resume", "restore"} {
					t.Run(resultKind+"/"+life, func(t *testing.T) {
						newPhoto := func() map[string]any {
							return map[string]any{"mime_type": "image/png", "data": rulePayloadText}
						}
						photo, own, user := newPhoto(), newPhoto(), map[string]any{"email": "public"}
						list := []any{photo}
						args := map[string]any{"photo": photo, "list": list, "user": user}
						result, wantResult := any(nil), `null`
						switch resultKind {
						case "plain":
							result, wantResult = map[string]any{"user": user}, `{"user":{"email":"public"}}`
						case "own_image":
							result, wantResult = map[string]any{"photo": own}, `{"photo":{"mime_type":"image/png"}}`
						case "shared_image":
							result, wantResult = map[string]any{"photo": photo}, `{"photo":{"mime_type":"image/png"}}`
						}
						rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {
							Event: "looked_up", Properties: func(live map[string]any, result any) map[string]any {
								delete(photo, "mime_type")
								delete(own, "mime_type")
								user["email"] = "***"
								return map[string]any{"args": live, "photo": photo, "list": list, "fresh": []any{photo}, "result": result}
							},
						}}}))
						_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
						interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
						if life != "open" {
							snapshot, ok := interaction.Pause(PauseOptions{})
							if !ok {
								t.Fatal("pause refused")
							}
							interaction = round3Resume(t, interaction, snapshot, life == "restore")
						}
						if resultKind != "none" {
							interaction.RecordToolResult("t", ToolResult{Result: result, Error: Ptr(false)})
						}
						interaction.End(EndOptions{})
						props := rec.props(t, "looked_up")
						const saved = `{"mime_type":"image/png"}`
						if got := mustJSON(props["result"]); got != wantResult {
							t.Errorf("result = %s, want %s", got, wantResult)
						}
						if life == "restore" { // a restored call has no arguments, so the rule's own objects are live
							if props["args"] != nil {
								t.Errorf("args = %s, want none", mustJSON(props["args"]))
							}
							return
						}
						got := mustJSON([]any{props["args"], props["photo"], props["list"], props["fresh"]})
						if want := `[{"list":[` + saved + `],"photo":` + saved + `,"user":{"email":"public"}},` + saved + `,[` + saved + `],[` + saved + `]]`; got != want {
							t.Errorf("args, photo, list, fresh = %s, want %s", got, want)
						}
					})
				}
			}
		})
	})
}

// Two calls share an object. The app adds an image to it and reports it as the first call's result,
// and the first call's rule exposes the text.
func TestRuleAfterAPayloadSendsSavedCopies(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, batch := range []bool{false, true} {
				for _, expose := range []string{"marker", "copy"} {
					for _, secondFirst := range []bool{false, true} {
						t.Run(strings.Join([]string{mustJSON(batch), expose, mustJSON(secondFirst)}, "/"), func(t *testing.T) {
							photo := map[string]any{"mime_type": "image/png", "data": rulePayloadText}
							shared := map[string]any{"note": "public"}
							rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
								"first": {Event: "first_up", Properties: func(map[string]any, any) map[string]any {
									if expose == "marker" {
										delete(photo, "mime_type")
									} else {
										shared["note"] = photo["data"]
									}
									return map[string]any{}
								}},
								"second": {Event: "second_up", Properties: func(live map[string]any, _ any) map[string]any {
									live["q"] = "***"
									return map[string]any{"shared": shared, "whole": live}
								}},
							}}))
							_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
							first := ToolCall{ID: "a", Name: "first", Args: map[string]any{"shared": shared}}
							second := ToolCall{ID: "b", Name: "second", Args: map[string]any{"shared": shared, "q": "public"}}
							if batch {
								interaction.RecordToolCalls(first, second)
							} else {
								interaction.RecordToolCalls(first)
								interaction.RecordToolCalls(second)
							}
							shared["photo"] = photo
							results := []func(){
								func() { interaction.RecordToolResult("a", ToolResult{Result: shared, Error: Ptr(false)}) },
								func() { interaction.RecordToolResult("b", ToolResult{Result: "done", Error: Ptr(false)}) },
							}
							const want = `[{"note":"public"},{"q":"public","shared":{"note":"public"}}]`
							if secondFirst {
								results[0], results[1] = results[1], results[0]
							}
							results[0]()
							results[1]()
							interaction.End(EndOptions{})
							props := rec.props(t, "second_up")
							if got := mustJSON([]any{props["shared"], props["whole"]}); got != want {
								t.Errorf("second call = %s, want %s", got, want)
							}
						})
					}
				}
			}
		})
	})
}

// How far the flag reaches: later calls of one interaction, resumed or restored, and no other.
func TestRulePayloadCoversOneInteraction(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, life := range []string{"open", "resume", "restore", "child", "no_rule"} {
				t.Run(life, func(t *testing.T) {
					rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
						"photo": {Event: "photo_taken"},
						"lookup": {Event: "looked_up", Properties: func(live map[string]any, _ any) map[string]any {
							live["label"] = "***"
							return map[string]any{"picked": live}
						}},
					}}))
					ctx, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					name := "photo"
					if life == "no_rule" {
						name = "undeclared"
					}
					interaction.RecordToolCalls(ToolCall{ID: "p", Name: name, Args: map[string]any{"photo": []byte("PRIVATE")}, Error: Ptr(false)})
					call := interaction
					switch life {
					case "resume", "restore":
						snapshot, ok := interaction.Pause(PauseOptions{})
						if !ok {
							t.Fatal("pause refused")
						}
						interaction = round3Resume(t, interaction, snapshot, life == "restore")
						call = interaction
					case "child":
						_, call = StartInteraction(ctx, InteractionOptions{Classify: Ptr(false)})
					}
					call.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"label": "public"}, Error: Ptr(false)})
					call.End(EndOptions{})
					interaction.End(EndOptions{})
					want := `{"label":"public"}`
					if life == "child" || life == "no_rule" && !capture { // without either, the payload is never read
						want = `{"label":"***"}`
					}
					if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != want {
						t.Errorf("picked = %s, want %s", got, want)
					}
				})
			}
		})
	})
}

// Reports that run at once must not lose the payload one of them held. Run with -race.
func TestRulePayloadSurvivesConcurrentReports(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		for _, source := range []string{"args", "result"} {
			t.Run(source, func(t *testing.T) {
				rec := setupAI(t, WithCaptureContent(capture), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
					"other": {Event: "other_up", Properties: func(live map[string]any, _ any) map[string]any { return live }},
					"lookup": {Event: "looked_up", Properties: func(live map[string]any, _ any) map[string]any {
						live["label"] = "***"
						return map[string]any{"picked": live}
					}},
				}}))
				for round := range 50 {
					_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					start := make(chan struct{})
					var reports sync.WaitGroup
					for n := range 8 {
						reports.Go(func() {
							id, args, result := fmt.Sprint(n), map[string]any{"n": n}, map[string]any{"ok": true}
							if n == round%8 && source == "args" {
								args["photo"] = []byte("PRIVATE")
							} else if n == round%8 {
								result["photo"] = []byte("PRIVATE")
							}
							<-start
							interaction.RecordToolCalls(ToolCall{ID: id, Name: "other", Args: args})
							interaction.RecordToolResult(id, ToolResult{Result: result, Error: Ptr(false)})
							if n == round%8 && !interaction.heldPayload.Load() {
								t.Error("the payload was not noted when its report returned")
							}
						})
					}
					close(start)
					reports.Wait()
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"label": "public"}, Error: Ptr(false)})
					interaction.End(EndOptions{})
				}
				events := rec.named("looked_up")
				if len(events) != 50 {
					t.Fatalf("looked_up events = %d, want 50", len(events))
				}
				for _, event := range events {
					if got := mustJSON(event.Properties["picked"]); got != `{"label":"public"}` {
						t.Fatalf("a call after the payload sent %s", got)
					}
				}
			})
		}
	})
}

// An object gains an image after it was reported, and the rule deletes only the marker.
func TestRuleSeesAPayloadAddedAfterTheReport(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, held := range []string{"args", "result", "second_call", "rejected_call", "when", "when_rejects", "struct"} {
				for _, marker := range []string{"type", "mime_type"} {
					t.Run(held+"/"+marker, func(t *testing.T) {
						photo := map[string]any{"type": "image", "data": rulePayloadText}
						if marker == "mime_type" {
							photo = map[string]any{"mime_type": "image/png", "data": rulePayloadText}
						}
						shared := map[string]any{"note": "public"}
						unmark := func(map[string]any, any) map[string]any {
							delete(photo, marker)
							return map[string]any{"picked": shared}
						}
						rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
							"lookup":   {Event: "looked_up", Properties: unmark},
							"unmarked": {Event: "looked_up", When: func(map[string]any, any) bool { delete(photo, marker); return true }, Properties: unmark},
							"dropped":  {Event: "dropped_up", When: func(map[string]any, any) bool { delete(photo, marker); return false }, Properties: unmark},
							"rejected": {Event: "rejected_up", When: func(map[string]any, any) bool { return false }, Properties: unmark},
						}}))
						_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
						call := ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"shared": shared}}
						result := ToolResult{Result: "done", Error: Ptr(false)}
						switch held {
						case "args":
							interaction.RecordToolCalls(call)
							shared["photo"] = photo
							interaction.RecordToolResult("t", result)
						case "result": // the rule waits for the name, so the result can change after its report
							interaction.RecordToolCalls(ToolCall{ID: "t"})
							interaction.RecordToolResult("t", ToolResult{Result: map[string]any{"shared": shared}, Error: Ptr(false)})
							shared["photo"] = photo
							interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup"})
						case "second_call":
							interaction.RecordToolCalls(call)
							shared["photo"] = photo
							interaction.RecordToolCalls(ToolCall{ID: "s", Name: "undeclared", Args: map[string]any{"shared": shared}})
							interaction.RecordToolResult("t", result)
						case "when":
							call.Name = "unmarked"
							interaction.RecordToolCalls(call)
							shared["photo"] = photo
							interaction.RecordToolResult("t", result)
						case "when_rejects":
							interaction.RecordToolCalls(ToolCall{ID: "d", Name: "dropped", Args: map[string]any{"shared": shared}})
							interaction.RecordToolCalls(call)
							shared["photo"] = photo
							interaction.RecordToolResult("d", result)
							interaction.RecordToolResult("t", result)
						case "struct":
							holder := &struct{ Shared map[string]any }{}
							call.Args = map[string]any{"shared": shared, "holder": holder}
							interaction.RecordToolCalls(call)
							holder.Shared = photo
							shared["photo"] = map[string]any{"data": rulePayloadText}
							interaction.RecordToolResult("t", result)
						case "rejected_call":
							interaction.RecordToolCalls(ToolCall{ID: "r", Name: "rejected", Args: map[string]any{"shared": shared}})
							interaction.RecordToolCalls(call)
							shared["photo"] = photo
							interaction.RecordToolResult("r", result)
							delete(photo, marker) // the app's own change, after the rejected call was checked
							interaction.RecordToolResult("t", result)
						}
						interaction.End(EndOptions{})
						want := `{"note":"public"}`
						if held == "result" && !capture { // never captured, so main copies it now
							want = `{"note":"public","photo":{"data":"` + rulePayloadText + `"}}`
						}
						if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != want {
							t.Errorf("picked = %s, want %s", got, want)
						}
					})
				}
			}
		})
	})
}

// The app may write its maps while a rule that doesn't read them fires; Go ends the process when a
// map is read during a write.
func TestRuleWithoutPropertiesLeavesLiveArgumentsAlone(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, name := range []string{"event", "when", "when_rejects", "rejected_properties"} {
				t.Run(name, func(t *testing.T) {
					args := map[string]any{"count": 0}
					for n := range 1000 {
						args[fmt.Sprint(n)] = n
					}
					stop, writing, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
					write := func() {
						go func() {
							defer close(done)
							for n := 0; ; n++ {
								args["count"] = n
								if n == 0 {
									close(writing)
								}
								select {
								case <-stop:
									return
								default:
								}
							}
						}()
						<-writing
					}
					rule := ToolEventRule{Event: "looked_up"}
					if name != "event" { // the app starts writing once its When has run
						rule.When = func(map[string]any, any) bool { write(); return name == "when" }
					}
					if name == "rejected_properties" {
						rule.Properties = func(live map[string]any, _ any) map[string]any { return live }
					}
					setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
					_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
					if name == "event" {
						write()
					}
					interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
					interaction.End(EndOptions{})
					close(stop)
					<-done
				})
			}
		})
	})
}

type liveMethods struct {
	calls *int
	Photo []byte
}

func (v liveMethods) MarshalJSON() ([]byte, error) { *v.calls++; return []byte(`"x"`), nil }
func (v liveMethods) MarshalText() ([]byte, error) { *v.calls++; return []byte("x"), nil }
func (v liveMethods) String() string               { *v.calls++; return "x" }

type liveID [4]byte

var liveIDCalls int

func (liveID) MarshalText() ([]byte, error) { liveIDCalls++; return []byte("id"), nil }

type liveZero struct{ calls *int }

func (v liveZero) IsZero() bool { *v.calls++; return true }

// The live check runs no app code, and what it can't read without it doesn't count as a payload.
func TestRuleLiveCheckRunsNoAppCode(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			calls := 0
			liveIDCalls = 0
			args := map[string]any{"label": "public"}
			got := recordRuleCall(t, capture, spans, false, args, func() {
				args["opaque"] = []any{
					liveMethods{&calls, []byte("PRIVATE")}, &liveMethods{&calls, nil}, liveID{1}, map[liveID]int{{1}: 1}, json.RawMessage(`{"a":1}`),
					struct {
						Zero liveZero `json:"zero,omitzero"`
					}{liveZero{&calls}},
				}
			}, "done", func(live map[string]any, _ any) map[string]any {
				if calls+liveIDCalls != 0 {
					t.Errorf("the live check ran %d app methods", calls+liveIDCalls)
				}
				delete(live, "opaque")
				live["label"] = "***"
				return map[string]any{"picked": live}
			})
			if actual := mustJSON(got["picked"]); actual != `{"label":"***"}` {
				t.Errorf("picked = %s, want the live values", actual)
			}
		})
	})
}

func TestNoteLivePayload(t *testing.T) {
	type kind string
	type key string
	type part struct {
		Type string `json:"type"`
		Data string `json:"data,omitempty"`
	}
	cycle := map[string]any{"label": "public"}
	cycle["self"] = cycle
	for name, test := range map[string]struct {
		value any
		want  bool
	}{
		"bytes":        {[]any{[]byte("x")}, true},
		"byte_array":   {map[string]any{"b": [2]byte{1, 2}}, true},
		"data_uri":     {[]string{"data:image/png;base64,eA=="}, true},
		"buffer":       {map[string]any{"type": "Buffer", "data": []any{1, 2}}, true},
		"image":        {map[string]any{"type": "image", "data": "x"}, true},
		"named_type":   {map[string]any{"type": kind("image"), "data": "x"}, true},
		"named_key":    {map[key]string{"mime_type": "image/png", "data": "x"}, true},
		"string_map":   {map[string]string{"mime_type": "image/png", "data": "x"}, true},
		"pointer":      {&map[string]any{"mime_type": "image/png", "data": "x"}, true},
		"past_the_cap": {make([]any, maxWalkNodes+1), true},
		"struct":       {&part{"image", "x"}, true},
		"struct_bytes": {struct{ Raw []byte }{[]byte("x")}, true},
		"struct_empty": {part{Type: "image"}, false},
		"marker_only":  {map[string]any{"type": "image", "label": "x"}, false},
		"data_only":    {map[string]any{"data": "x", "text": "data: none"}, false},
		"cycle":        {cycle, false},
		"nil":          {nil, false},
	} {
		eachSpans(t, func(t *testing.T, spans bool) {
			setupAI(t, WithEmitSpans(spans))
			_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			interaction.noteLivePayload(test.value)
			if got := interaction.heldPayload.Load(); got != test.want {
				t.Errorf("%s: holds a payload = %t, want %t", name, got, test.want)
			}
		})
	}
}

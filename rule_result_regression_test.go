package rudderstackai

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type ruleRecoveringSerializer struct{ calls *int }

func (value ruleRecoveringSerializer) MarshalJSON() ([]byte, error) {
	*value.calls++
	if *value.calls == 1 {
		return nil, errors.New("call report failed")
	}
	return []byte(`{"ok":true}`), nil
}

func TestDirectRuleSerializerRecoversOnResultReport(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, valueShape := range []string{"pointer", "boxed"} {
				t.Run(valueShape, func(t *testing.T) {
					calls := 0
					encoded := ruleRecoveringSerializer{&calls}
					var value any = &encoded
					if valueShape == "boxed" {
						value = encoded
					}
					rule := ToolEventRule{Event: "looked_up", Properties: func(args map[string]any, result any) map[string]any {
						return map[string]any{"picked": result, "nested": map[string]any{"from_args": args["value"], "from_result": result}}
					}}
					rec := setupAI(t, WithEmitSpans(spans), WithCaptureContent(capture), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
					_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"value": value}})
					if got := mustJSON(interaction.toolsByID["t"].argsContent.value); got != `{"value":null}` || calls != 1 {
						t.Fatalf("call report = %s after %d serializer calls; want one failure", got, calls)
					}
					interaction.RecordToolResult("t", ToolResult{Result: value, Error: Ptr(false)})
					interaction.End(EndOptions{})
					props := rec.props(t, "looked_up")
					if got := mustJSON(props["picked"]); got != `{"ok":true}` || calls != 2 || mustJSON(props["result_size_bytes"]) != "11" {
						t.Errorf("picked = %s, size = %v after %d calls; want success, 11 bytes and two calls", got, props["result_size_bytes"], calls)
					}
					if got := mustJSON(props["nested"]); got != `{"from_args":{"ok":true},"from_result":{"ok":true}}` {
						t.Errorf("nested = %s; want both references to use the result report", got)
					}
				})
			}
		})
	})
}

func eachDirectResultRule(t *testing.T, run func(*testing.T, func(map[string]any, ToolEventRule) (any, *recorder))) {
	t.Helper()
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, route := range []string{"ToolCall.Result", "RecordToolResult"} {
				t.Run(route, func(t *testing.T) {
					run(t, func(result map[string]any, rule ToolEventRule) (any, *recorder) {
						rule.Event = "looked_up"
						rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
						_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
						call := ToolCall{ID: "t", Name: "lookup"}
						if route == "ToolCall.Result" {
							call.Result = result
						}
						interaction.RecordToolCalls(call)
						if route == "RecordToolResult" {
							interaction.RecordToolResult("t", ToolResult{Result: result})
						}
						initial := interaction.toolsByID["t"].resultContent.value
						interaction.End(EndOptions{})
						return initial, rec
					})
				})
			}
		})
	})
}

func TestDirectRuleResultKeepsMediaStrip(t *testing.T) {
	type Meta struct {
		MimeType string `json:"mime_type,omitempty"`
	}
	type photo struct {
		*Meta
		Data string `json:"data"`
	}
	eachDirectResultRule(t, func(t *testing.T, report func(map[string]any, ToolEventRule) (any, *recorder)) {
		for _, copyResult := range []bool{false, true} {
			meta := &Meta{MimeType: "image/png"}
			result := map[string]any{"item": []any{photo{meta, "PRIVATE_CANARY"}}, "sibling": "PRIVATE"}
			want := `{"item":[{"mime_type":"image/png"}],"sibling":"PRIVATE"}`
			if copyResult {
				want = `{"item":[{"mime_type":"image/png"}],"sibling":"PUBLIC"}`
			}
			initial, rec := report(result, ToolEventRule{Properties: func(_ map[string]any, result any) map[string]any {
				object := result.(map[string]any)
				object["item"].([]any)[0].(photo).MimeType = ""
				if copyResult {
					object["sibling"] = "PUBLIC"
					result = maps.Clone(object)
				}
				return map[string]any{"picked": result}
			}})
			if got := mustJSON(initial); got != `{"item":[{"mime_type":"image/png"}],"sibling":"PRIVATE"}` {
				t.Errorf("initial result = %s; want media marker without data", got)
			}
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != want {
				t.Errorf("picked = %s; want %s", got, want)
			}
			if strings.Contains(mustJSON(rec.all()), "PRIVATE_CANARY") {
				t.Error("an emitted event contains PRIVATE_CANARY")
			}
		}
	})
}

func TestDirectRuleResultSerializerFailureStaysFailed(t *testing.T) {
	type Embedded struct{ Field failsOnceValue }
	type row struct{ *Embedded }
	eachDirectResultRule(t, func(t *testing.T, report func(map[string]any, ToolEventRule) (any, *recorder)) {
		for _, panics := range []bool{false, true} {
			calls := 0
			result := map[string]any{"item": []any{row{&Embedded{failsOnceValue{&calls, panics}}}}, "sibling": "PRIVATE"}
			initial, rec := report(result, ToolEventRule{Properties: func(_ map[string]any, result any) map[string]any {
				return map[string]any{"picked": result}
			}})
			if got := mustJSON(initial); got != `{"item":[{"Field":null}],"sibling":"PRIVATE"}` {
				t.Errorf("initial result = %s; want null for the failed serializer", got)
			}
			if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{"item":[{"Field":null}],"sibling":"PRIVATE"}` || calls != 1 {
				t.Errorf("picked = %s, serializer calls = %d; want the captured null and one call", got, calls)
			}
			if strings.Contains(mustJSON(rec.all()), "PRIVATE_CANARY") {
				t.Error("an emitted event contains PRIVATE_CANARY")
			}
		}
	})
}

func TestObservedRuleHandlerResultKeepsCaptureRestrictions(t *testing.T) {
	type Meta struct {
		MimeType string `json:"mime_type,omitempty"`
	}
	type photo struct {
		*Meta
		Data string `json:"data"`
	}
	type Embedded struct{ Field round2Serialized }
	type row struct{ *Embedded }
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, transport := range []string{"io", "stdio"} {
				t.Run(transport, func(t *testing.T) {
					setupAI(t, WithEmitSpans(spans))
					calls := 0
					image := photo{&Meta{"image/png"}, "PRIVATE_CANARY"}
					encoded := row{&Embedded{round2Serialized{&calls, "PUBLIC"}}}
					handler := map[string]any{"item": []any{image, encoded}, "sibling": "PRIVATE"}
					connect := connectObservedRuleStdio
					if transport == "io" {
						connect = func(t *testing.T, server *mcp.Server) *mcp.ClientSession {
							return connectMaybeObserved(t, server, true)
						}
					}
					rec := runReviewObservedRuleOn(t, capture, handler, nil, nil, ToolEventRule{Properties: func(_ map[string]any, result any) map[string]any {
						if got := result.(map[string]any)["sibling"]; got != "PRIVATE" {
							t.Errorf("callback sibling = %v; want PRIVATE", got)
						}
						image.MimeType = ""
						return map[string]any{"picked": map[string]any{"item": []any{image, encoded}, "sibling": "PUBLIC"}}
					}}, connect)
					if got := mustJSON(rec.wait(t, "looked_up", 1)[0].Properties["picked"]); got != `{"item":[{},{}],"sibling":"PUBLIC"}` || calls != 1 {
						t.Errorf("picked = %s, serializer calls = %d; want both unsafe fields omitted and one call", got, calls)
					}
					if strings.Contains(mustJSON(rec.all()), "PRIVATE_CANARY") {
						t.Error("an emitted event contains PRIVATE_CANARY")
					}
				})
			}
		})
	})
}

func TestObservedRuleKeepsBufferStructRestrictionAfterMarkerRemoval(t *testing.T) {
	type buffer struct {
		Type string `json:"type,omitempty"`
		Data []any  `json:"data"`
	}
	type ordinaryBuffer struct {
		Type string `json:"type"`
		Data string `json:"data"`
	}
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, transport := range []string{"io", "stdio"} {
				t.Run(transport, func(t *testing.T) {
					setupAI(t, WithEmitSpans(spans))
					item := buffer{"Buffer", []any{80, 82, 73, 86, 65, 84, 69}}
					ordinary := ordinaryBuffer{"Buffer", "PUBLIC"}
					handler := map[string]any{"item": item, "ordinary": ordinary, "sibling": "PUBLIC"}
					connect := connectObservedRuleStdio
					if transport == "io" {
						connect = func(t *testing.T, server *mcp.Server) *mcp.ClientSession {
							return connectMaybeObserved(t, server, true)
						}
					}
					rec := runReviewObservedRuleOn(t, capture, handler, nil, nil, ToolEventRule{Properties: func(map[string]any, any) map[string]any {
						item.Type = ""
						return map[string]any{"picked": map[string]any{"item": item, "ordinary": ordinary, "sibling": "PUBLIC"}}
					}}, connect)
					if got := mustJSON(rec.wait(t, "looked_up", 1)[0].Properties["picked"]); got != `{"ordinary":{"data":"PUBLIC","type":"Buffer"},"sibling":"PUBLIC"}` {
						t.Errorf("picked = %s; want the Buffer omitted and PUBLIC kept", got)
					}
				})
			}
		})
	})
}

func TestObservedRuleKeepsPublicFieldsInShallowListCopy(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			setupAI(t, WithEmitSpans(spans))
			photo := map[string]any{"mime_type": "image/png", "data": "PRIVATE_CANARY", "label": "PUBLIC"}
			list := []any{photo}
			props := reviewObservedRule(t, capture, map[string]any{"list": list}, nil, nil, ToolEventRule{
				Properties: func(map[string]any, any) map[string]any {
					delete(photo, "mime_type")
					return map[string]any{"picked": slices.Clone(list)}
				},
			})
			if got := mustJSON(props["picked"]); got != `[{"label":"PUBLIC"}]` {
				t.Errorf("picked = %s; want the PUBLIC label in the paired item", got)
			}
		})
	})
}

func TestObservedRuleKeepsUnchangedDeliveryFields(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, transport := range []string{"io", "stdio"} {
				t.Run(transport, func(t *testing.T) {
					setupAI(t, WithEmitSpans(spans))
					handler := map[string]any{
						"sibling": "PUBLIC",
						"item":    map[string]any{"Field": "PUBLIC", "empty": map[string]any{}},
					}
					connect := connectObservedRuleStdio
					if transport == "io" {
						connect = func(t *testing.T, server *mcp.Server) *mcp.ClientSession {
							return connectMaybeObserved(t, server, true)
						}
					}
					rec := runReviewObservedRuleOn(t, capture, handler, nil, nil, ToolEventRule{Properties: func(_ map[string]any, result any) map[string]any {
						object := result.(map[string]any)
						copied := object["sibling"]
						delete(object, "sibling")
						return map[string]any{"picked": object, "copied": copied}
					}}, connect)
					props := rec.wait(t, "looked_up", 1)[0].Properties
					if got := mustJSON(props["picked"]); got != `{"item":{"Field":"PUBLIC","empty":{}}}` {
						t.Errorf("picked = %s; want both unchanged delivery fields", got)
					}
					if _, present := props["copied"]; present {
						t.Error("copied a deleted field to an unverified path")
					}
				})
			}
		})
	})
}

package rudderstackai

import (
	"context"
	"encoding"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestDirectRuleSharedReportRedactions(t *testing.T) {
	for name, payload := range map[string]map[string]any{
		"image":  {"type": "image-data", "data": "PRIVATE", "content": "PRIVATE"},
		"uri":    {"type": "uri", "uri": "data:image/png;base64,PRIVATE"},
		"buffer": {"type": "Buffer", "data": []any{65}},
	} {
		for _, redactAt := range []string{"args", "result"} {
			t.Run(name+"/"+redactAt, func(t *testing.T) {
				eachRuleCapture(t, func(t *testing.T, capture bool) {
					shared := map[string]any{"keep": true}
					if redactAt == "args" {
						for key, value := range payload {
							shared[key] = value
						}
					}
					rec := setupAI(t, WithEmitSpans(true), WithCaptureContent(capture), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
						"lookup": {Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
							delete(shared, "type")
							return map[string]any{"picked": shared}
						}},
					}}))
					_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: shared})
					if redactAt == "args" {
						delete(shared, "type")
					} else {
						for key, value := range payload {
							shared[key] = value
						}
					}
					interaction.RecordToolResult("t", ToolResult{Result: shared, Error: Ptr(false)})
					interaction.End(EndOptions{})
					picked := rec.props(t, "looked_up")["picked"]
					object, _ := picked.(map[string]any)
					if name != "buffer" && object["keep"] != true {
						t.Errorf("picked lost its non-sensitive field: %s", mustJSON(picked))
					}
					for key := range payload {
						if _, present := object[key]; present {
							t.Errorf("picked retained %q: %s", key, mustJSON(picked))
						}
					}
				})
			})
		}
	}
}

type ruleDispatchBox struct{ jsonCalls, textCalls *int }

func (box ruleDispatchBox) MarshalJSON() ([]byte, error) {
	*box.jsonCalls++
	return []byte(`"json-output"`), nil
}

func (box ruleDispatchBox) MarshalText() ([]byte, error) {
	*box.textCalls++
	return []byte("redacted-text"), nil
}

func TestDirectRuleBoxDispatchAndInlineResult(t *testing.T) {
	for _, tc := range []struct {
		name, errorType, status string
	}{
		{name: "split", status: "success"},
		{name: "inline", status: "success"},
		{name: "late-inline", status: "success"},
		{name: "inline-error", errorType: "api_error", status: "error"},
		{name: "inline-cancelled", errorType: "cancelled", status: "error"},
		{name: "inline-timeout", errorType: "timeout", status: "error"},
		{name: "empty", status: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachRuleCapture(t, func(t *testing.T, capture bool) {
				jsonCalls, textCalls := 0, 0
				var boxed any = ruleDispatchBox{&jsonCalls, &textCalls}
				args := map[string]any{"box": boxed}
				resultLabel, resultCalls := "1", 0
				result := map[string]any{"box": round5Box{&resultLabel, &resultCalls}}
				if tc.name == "empty" {
					result = nil
				}
				text := struct{ Box encoding.TextMarshaler }{boxed.(encoding.TextMarshaler)}
				wantJSONCalls := 1
				if tc.name == "inline" {
					args["text"] = text
					if !staticText() {
						wantJSONCalls++
					}
				}
				rec := setupAI(t, WithCaptureContent(capture), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
					"lookup": {Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
						return map[string]any{"args_box": boxed, "text": text, "picked": result}
					}},
				}}))
				_, interaction := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
				switch tc.name {
				case "split":
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
					interaction.RecordToolResult("t", ToolResult{Result: result, Error: Ptr(false)})
				case "late-inline":
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: result, Error: Ptr(false)})
				case "empty":
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
				default:
					interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args, Result: result, Error: Ptr(tc.errorType != ""), ErrorType: tc.errorType})
				}
				interaction.End(EndOptions{})
				props := rec.props(t, "looked_up")
				wantResult, wantCalls := `{"box":"1"}`, 1
				if tc.name == "empty" {
					wantResult, wantCalls = "null", 0
				}
				if got := mustJSON(props["picked"]); got != wantResult || resultCalls != wantCalls {
					t.Errorf("picked = %s; result calls = %d, want %s and %d", got, resultCalls, wantResult, wantCalls)
				}
				if props["tool_status"] != tc.status {
					t.Errorf("tool_status = %v; want %s", props["tool_status"], tc.status)
				}
				if props["args_box"] != "json-output" || jsonCalls != wantJSONCalls {
					t.Errorf("args_box = %v, JSON calls = %d; want json-output and %d", props["args_box"], jsonCalls, wantJSONCalls)
				}
				want, calls := `{"Box":"json-output"}`, 0
				if staticText() {
					want, calls = `{"Box":"redacted-text"}`, 1
				}
				if got := mustJSON(props["text"]); got != want || textCalls != calls {
					t.Errorf("text = %s, text calls = %d; want %s and %d", got, textCalls, want, calls)
				}
			})
		})
	}
}

func TestRound5ObservedRawMessage(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		original := json.RawMessage(`{"label":"PRIVATE"}`)
		props := reviewObservedRule(t, capture, original, json.RawMessage(`{"label":"PUBLIC"}`), nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any { return map[string]any{"picked": original} },
		})
		if got := mustJSON(props["picked"]); got != `{"label":"PUBLIC"}` {
			t.Errorf("picked = %s, want delivered serializer output", got)
		}
	})
}

type round5Box struct {
	label *string
	calls *int
}

func (value round5Box) MarshalJSON() ([]byte, error) {
	*value.calls++
	return json.Marshal(*value.label)
}

func TestRound5DirectNewBoxSharedAcrossKeys(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		label, calls := "new", 0
		props := round1Direct(t, capture, map[string]any{"keep": true}, func(args map[string]any, _ any) map[string]any {
			var boxed any = round5Box{&label, &calls}
			args["first"], args["second"] = boxed, boxed
			return map[string]any{"picked": args}
		})
		if got := mustJSON(props["picked"]); got != `{"first":"new","keep":true,"second":"new"}` || calls != 1 {
			t.Errorf("picked = %s, calls = %d; want both aliases and one call", got, calls)
		}
	})
}

func TestRound5DirectBoxedResultMemoWins(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		label, calls := "PRIVATE", 0
		args := map[string]any{"label": round5Box{&label, &calls}}
		rec := setupAI(t, WithCaptureContent(capture), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
			"lookup": {Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"picked": args}
			}},
		}}))
		_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
		label = "PUBLIC"
		interaction.RecordToolResult("t", ToolResult{Result: args, Error: Ptr(false)})
		interaction.End(EndOptions{})
		if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{"label":"PUBLIC"}` || calls != 2 {
			t.Errorf("picked = %s, calls = %d; want result memo and 2 calls", got, calls)
		}
	})
}

func TestRound5DirectResultMemoWins(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		label := "PRIVATE"
		args := map[string]any{"label": &label}
		rec := setupAI(t, WithCaptureContent(capture), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
			"lookup": {Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"picked": args}
			}},
		}}))
		_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
		label = "PUBLIC"
		interaction.RecordToolResult("t", ToolResult{Result: args, Error: Ptr(false)})
		interaction.End(EndOptions{})
		if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != `{"label":"PUBLIC"}` {
			t.Errorf("picked = %s, want result memo", got)
		}
	})
}

func TestRound5ObservedChildBudget(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithCaptureContent(capture))
		smallBudget(t)
		child := &fixtureSerializer{Output: "PRIVATE"}
		handler := map[string]any{"child": child}
		delivered := map[string]any{"child": make([]any, 800)}
		seedWalk := newCaptureWalk(nil, false, false)
		seedWalk.seed(reflect.ValueOf(child), delivered["child"], 0)
		values := map[string]any{"a_pad": make([]any, 300), "picked": handler, "z_tail": "PRIVATE"}
		seed := captureSeed{memo: seedWalk.memo}
		base, _ := capturePropertiesWithOmissions(values, seed)
		if _, sent := base["z_tail"]; sent {
			t.Fatal("expected the baseline walk to spend the budget")
		}
		props, _ := captureRuleProperties(values, recordRuleHandler(handler, delivered), seed)
		if _, sent := props["z_tail"]; sent {
			t.Error("z_tail survived the delivered child's walk budget")
		}
	})
}

func TestRound5ObservedSharedChildren(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		child := map[string]any{"label": "PRIVATE"}
		handler := map[string]any{"owner": child, "reviewer": child, "ok": true}
		delivered := map[string]any{"owner": map[string]any{"label": "Alice"}, "reviewer": map[string]any{"label": "Bob"}, "ok": true}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"picked": handler, "wrapped": map[string]any{"owner": child, "ok": true}, "extra": true}
			},
		})
		if mustJSON(props["picked"]) != `{"ok":true}` || mustJSON(props["wrapped"]) != `{"ok":true}` || props["extra"] != true {
			t.Errorf("only shared children should be omitted: %v", props)
		}
	})
}

func TestRound5DirectStructFieldKeepsDeletion(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		props := round1Direct(t, capture, map[string]any{"keep": true, "label": "PRIVATE"}, func(args map[string]any, _ any) map[string]any {
			delete(args, "label")
			return map[string]any{"picked": struct{ Args map[string]any }{args}}
		})
		if got := mustJSON(props["picked"]); got != `{"Args":{"keep":true}}` {
			t.Errorf("picked = %s, want live map without deleted label", got)
		}
	})
}

func TestRound5MCPDoesNotRecordURILayout(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true), WithCaptureContent(capture))
		value := map[string]any{"type": "uri", "uri": "data:image/png;base64,PRIVATE"}
		report := captureResolved(value, func(any) {})
		if strings.Contains(mustJSON(report.value), "PRIVATE") {
			t.Fatal("data URI was not stripped")
		}
		for _, layout := range report.layouts {
			if layout.strippedURI {
				t.Fatal("MCP capture recorded unused rule URI layout")
			}
		}
	})
}

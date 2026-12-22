package rudderstackai

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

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

package rudderstackai

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"weak"
)

func TestExecutingRuleSliceSeed(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprint(spans), func(t *testing.T) {
			a := &fixtureSerializer{Output: "A"}
			b := &fixtureSerializer{Output: "B"}
			r := setupAI(t, WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "done", Properties: func(map[string]any, any) map[string]any { return map[string]any{"a": a, "b": b} }}}}))
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: []any{[]byte("private"), a, b}, Error: Ptr(false)})
			i.End(EndOptions{})
			p := r.props(t, "done")
			if p["a"] != "A" || p["b"] != "B" || a.Calls != 1 || b.Calls != 1 {
				t.Fatalf("props=%v counts=%d/%d", p, a.Calls, b.Calls)
			}
		})
	}
}
func TestExecutingToolRetention(t *testing.T) {
	for _, rule := range []bool{false, true} {
		t.Run(fmt.Sprint(rule), func(t *testing.T) {
			options := []ConfigOption{WithCaptureContent(true)}
			if rule {
				options = append(options, WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "done"}}}))
			}
			setupAI(t, options...)
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			ref := func() weak.Pointer[fixtureSerializer] {
				v := &fixtureSerializer{Fields: make([]byte, 1<<20), Output: "visible"}
				i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: v, Error: Ptr(false)})
				return weak.Make(v)
			}()
			fixtureGC()
			if ref.Value() != nil {
				t.Fatal("settled tool retains original result")
			}
			i.End(EndOptions{})
			runtime.KeepAlive(i)
		})
	}
}

// A tool reported again after its rule ran stores no seeds: nothing reads them, and their keys
// would hold the new report's objects until the interaction ends.
func TestReReportedFiredToolRetention(t *testing.T) {
	setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "done"}}}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: "first", Error: Ptr(false)})
	ref := func() weak.Pointer[fixtureSerializer] {
		v := &fixtureSerializer{Fields: make([]byte, 1<<20), Output: "visible"}
		i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: v, Error: Ptr(false)})
		return weak.Make(v)
	}()
	fixtureGC()
	if ref.Value() != nil {
		t.Fatal("fired tool retains a re-reported result")
	}
	i.End(EndOptions{})
	runtime.KeepAlive(i)
}

// A result reported after the tool's rule fired stores no seeds: they would hold its objects for nothing.
func TestLateResultAfterToolRuleRetention(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprint(spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "done"}}}))
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Error: Ptr(true), ErrorType: "timeout"}) // fires the rule
			ref := func() weak.Pointer[fixtureSerializer] {
				child := &fixtureSerializer{Fields: make([]byte, 1<<20), Output: "visible"}
				result := map[string]any{"child": child}
				i.RecordToolResult("t", ToolResult{Result: result, Error: Ptr(false)})
				clear(result) // the result root itself is retained apart from seeds
				return weak.Make(child)
			}()
			fixtureGC()
			if ref.Value() != nil {
				t.Error("fired tool retains a late result's child")
			}
			i.End(EndOptions{})
			runtime.KeepAlive(i)
		})
	}
}

// A pause that freezes a tool's rule outcome counts as the rule having run.
func TestLateResultAfterFrozenToolRuleRetention(t *testing.T) {
	setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "done"}}}))
	i := sdk6017Start()
	i.RecordCall(sdk6017Call("", 10))
	i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup"})
	if _, ok := i.Pause(PauseOptions{}); !ok {
		t.Fatal("first pause failed")
	}
	i.RecordToolResult("t", ToolResult{Result: "first", Error: Ptr(false)})
	if _, ok := i.Pause(PauseOptions{}); !ok {
		t.Fatal("second pause failed")
	}
	if tool := i.toolsByID["t"]; tool == nil || tool.ruleOutcome == nil || tool.fired {
		t.Fatal("rule outcome was not frozen")
	}
	ref := func() weak.Pointer[fixtureSerializer] {
		child := &fixtureSerializer{Fields: make([]byte, 1<<20), Output: "visible"}
		result := map[string]any{"child": child}
		i.RecordToolResult("t", ToolResult{Result: result, Error: Ptr(false)})
		clear(result) // the result root itself is retained apart from seeds
		return weak.Make(child)
	}()
	fixtureGC()
	if ref.Value() != nil {
		t.Error("frozen tool retains a late result's child")
	}
	i.End(EndOptions{})
	runtime.KeepAlive(i)
}

func TestExecutingFailureIsolationAndSchema(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprint(spans), func(t *testing.T) {
			r := setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithLLMCallEvents(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "done", Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"custom": &fixtureSerializer{Failure: "panic"}, "valid": "visible"}
			}}}}))
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			i.RecordCall(LLMCall{Provider: "openai", Model: "m", InputTokens: 2, OutputTokens: 1, InputMessages: []GenAIMessage{{Role: "user", Parts: []GenAIPart{{"type": "text", "content": &fixtureSerializer{Failure: "error"}}, {"type": "text", "content": "visible"}}}}, OutputToolCalls: []GenAIToolCall{{Name: "lookup", Arguments: &fixtureSerializer{Failure: "invalid_json"}}}})
			i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: &fixtureSerializer{Failure: "panic"}, Error: Ptr(false)})
			i.End(EndOptions{})
			calls := r.named("ai_llm_response_received")
			if len(calls) != 1 || calls[0].Properties["input_tokens"] != 2 {
				t.Fatalf("lost accounting %v", calls)
			}
			p := r.props(t, "done")
			if p["custom"] != nil || p["valid"] != "visible" {
				t.Fatalf("failure discarded sibling %v", p)
			}
			for _, event := range r.all() {
				if err := validateEvent(event.Event, event.Properties); err != nil {
					t.Fatalf("%s: %v", event.Event, err)
				}
			}
		})
	}
}

func TestExecutingRuleMapKeys(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprint(spans), func(t *testing.T) {
			r := setupAI(t, WithEmitSpans(spans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "done", Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"custom": map[reviewTextKey]any{12345: "visible"}}
			}}}}))
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: "ok", Error: Ptr(false)})
			i.End(EndOptions{})
			if got := mustJSON(r.props(t, "done")["custom"]); got != `{"public":"visible"}` {
				t.Fatalf("key privacy=%s", got)
			}
		})
	}
}

package rudderstackai

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTrimmingCustomPropertiesPreservesSDKFields(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sdkVersions bool
		padding     int
	}{
		{"sdk-small", true, 0},
		{"sdk-oversized", true, 40_000},
		{"custom-small", false, 0},
		{"custom-oversized", false, 40_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expected := map[string]any{
				"conversation_id": "c1", "interaction_id": "i1", "feature": "support", "surface": "web",
				"account_id": "acme", "on_behalf_of": "owner", "trigger_source": "api", "task_name": "lookup",
				"trigger_event_id": "e1", "parent_interaction_id": "parent", "trigger": "user", "agent_name": "planner",
				"tool_name": "search", "tool_call_id": "t1", "tool_status": "success", "tool_duration_ms": int64(12),
				"mcp_server": "crm", "result_size_bytes": 6,
			}
			r := setupAI(t, WithEventRules(EventRules{Tools: map[string]ToolEventRule{
				"search": {Event: "searched", Properties: func(map[string]any, any) map[string]any {
					custom := map[string]any{"agent_version": "custom-version", "variant": "custom-variant", "padding": strings.Repeat("x", tc.padding)}
					for k := range expected {
						custom[k] = "custom"
					}
					return custom
				}},
			}}))
			opts := InteractionOptions{
				UserID: "u1", ConversationID: "c1", InteractionID: "i1", Feature: "support", Surface: SurfaceWeb,
				AccountID: "acme", OnBehalfOf: "owner", TriggerSource: "api", TaskName: "lookup",
				TriggerEventID: "e1", ParentInteractionID: "parent",
			}
			if tc.sdkVersions {
				opts.AgentVersion, opts.Variant = "v1", "treatment"
			}
			run(t, opts, func(_ context.Context, i *Interaction) {
				i.RecordToolCalls(ToolCall{ID: "t1", Name: "search", AgentName: "planner", MCPServer: "crm"})
				i.RecordToolResult("t1", ToolResult{Error: Ptr(false), Duration: Ptr(12 * time.Millisecond), Result: "héllo"})
			})
			if tc.sdkVersions {
				expected["agent_version"], expected["variant"] = "v1", "treatment"
			}
			if tc.padding == 0 {
				expected["padding"] = ""
				if !tc.sdkVersions {
					expected["agent_version"], expected["variant"] = "custom-version", "custom-variant"
				}
			}
			if got := r.props(t, "searched"); !reflect.DeepEqual(got, expected) {
				t.Fatalf("properties: got %v, want %v", got, expected)
			}
		})
	}
}

func TestCreditsHookAndOverflow(t *testing.T) {
	r := setupAI(t, WithCredits(func(call CreditCall) (*float64, error) { return Ptr(2.0), nil }), WithLimits(Limits{MaxCallsPerInteraction: 1}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Model: "m", CallPurpose: "plan"})
	i.RecordCall(LLMCall{Model: "m", CallPurpose: "answer", Credits: Ptr(3.0)})
	i.RecordCall(LLMCall{Model: "m", CallPurpose: "answer", Credits: Ptr(4.0)})
	i.End(EndOptions{})
	if p := r.props(t, "ai_response_received"); p["total_credits"] != 9.0 {
		t.Fatalf("credits: %v", p)
	}
}

func TestCreditsUnknownNeverEmitPartialTotal(t *testing.T) {
	r := setupAI(t, WithCredits(func(call CreditCall) (*float64, error) {
		if call.Model == "unpriced" {
			return nil, nil
		}
		return Ptr(2.0), nil
	}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Model: "m"})
	i.RecordCall(LLMCall{Model: "unpriced"})
	i.End(EndOptions{})
	if _, has := r.props(t, "ai_response_received")["total_credits"]; has {
		t.Fatal("partial credits emitted")
	}
}

func TestCreditHookSkipsFailedCancelledAndUnknown(t *testing.T) {
	calls := 0
	r := setupAI(t, WithCredits(func(CreditCall) (*float64, error) { calls++; return Ptr(5.0), nil }))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Model: "m"})
	i.RecordCall(LLMCall{Model: "m", ErrorType: "rate_limit"})
	i.RecordCall(LLMCall{Model: "m", ErrorType: "cancelled", Credits: Ptr(9.0)})
	i.RecordCall(LLMCall{Model: "m", UsageUnknown: true})
	i.End(EndOptions{})
	if calls != 1 {
		t.Fatalf("hook called %d times", calls)
	}
	if _, has := r.props(t, "ai_response_received")["total_credits"]; has {
		t.Fatal("partial credits emitted")
	}
}

func TestInvalidCredits(t *testing.T) {
	for _, amount := range []float64{-1, math.Inf(1), math.NaN()} {
		if creditsOf(&amount) != nil {
			t.Fatal("invalid credits accepted")
		}
	}
}

func TestCallTimingPreservesZeroAndFalse(t *testing.T) {
	r := setupAI(t, WithLLMCallEvents(true))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	now := time.Now()
	i.RecordCall(LLMCall{Model: "m", StartedAt: now, EndedAt: now, FirstTokenAt: now, FallbackUsed: Ptr(false), BYOK: Ptr(false)})
	i.End(EndOptions{})
	p := r.props(t, "ai_llm_response_received")
	if p["latency_ms"] != int64(0) || p["time_to_first_token_ms"] != int64(0) || p["fallback_used"] != false || p["byok"] != false {
		t.Fatalf("timing and flags: %v", p)
	}
}

func TestRecordCallMarksAnswerFirstToken(t *testing.T) {
	ms := time.Millisecond
	// Each call: start, first token and end, from the interaction start.
	timed := func(start, first, end time.Duration, errorType string) func(*Interaction) LLMCall {
		return func(i *Interaction) LLMCall {
			return LLMCall{Model: "m", ErrorType: errorType, StartedAt: i.started.Add(start), FirstTokenAt: i.started.Add(first), EndedAt: i.started.Add(end)}
		}
	}
	for _, tc := range []struct {
		name  string
		calls []func(*Interaction) LLMCall
		want  any
	}{
		{"one call", []func(*Interaction) LLMCall{timed(10*ms, 30*ms, 50*ms, "")}, int64(30)},
		{"earliest wins", []func(*Interaction) LLMCall{timed(10*ms, 40*ms, 50*ms, ""), timed(10*ms, 20*ms, 60*ms, "")}, int64(20)},
		{"before the interaction", []func(*Interaction) LLMCall{timed(-time.Second, -500*ms, 10*ms, "")}, nil},
		{"failed call", []func(*Interaction) LLMCall{timed(10*ms, 30*ms, 50*ms, "rate_limit")}, nil},
		{"cancelled call", []func(*Interaction) LLMCall{timed(10*ms, 30*ms, 50*ms, "cancelled")}, nil},
		{"timeout call", []func(*Interaction) LLMCall{timed(10*ms, 30*ms, 50*ms, "timeout")}, nil},
		{"before the call", []func(*Interaction) LLMCall{timed(20*ms, 10*ms, 50*ms, "")}, nil},
		{"after the call", []func(*Interaction) LLMCall{timed(10*ms, 60*ms, 50*ms, "")}, nil},
		{"at call start", []func(*Interaction) LLMCall{timed(10*ms, 10*ms, 50*ms, "")}, int64(10)},
		{"at call end", []func(*Interaction) LLMCall{timed(10*ms, 50*ms, 50*ms, "")}, int64(50)},
		{"missing call start", []func(*Interaction) LLMCall{func(i *Interaction) LLMCall {
			return LLMCall{Model: "m", FirstTokenAt: i.started.Add(30 * ms), EndedAt: i.started.Add(50 * ms)}
		}}, nil},
		{"missing first token", []func(*Interaction) LLMCall{func(i *Interaction) LLMCall {
			return LLMCall{Model: "m", StartedAt: i.started.Add(10 * ms), EndedAt: i.started.Add(50 * ms)}
		}}, nil},
		{"default call end with empty output", []func(*Interaction) LLMCall{func(i *Interaction) LLMCall {
			return LLMCall{Model: "m", StartedAt: i.started, FirstTokenAt: i.started}
		}}, int64(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := setupAI(t)
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			for _, call := range tc.calls {
				i.RecordCall(call(i))
			}
			i.End(EndOptions{})
			if got := r.response(t)["time_to_first_token_ms"]; got != tc.want {
				t.Fatalf("time_to_first_token_ms=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestAnswerFirstTokenFollowsMergedCallOutcome(t *testing.T) {
	ms := time.Millisecond
	// A 10 ms call beginning start after the interaction; first is its first token (0: none).
	report := func(responseID, integration, errorType string, start, first time.Duration) func(*Interaction) LLMCall {
		return func(i *Interaction) LLMCall {
			call := LLMCall{
				Provider: "openai", Model: "m", ResponseID: responseID, Integration: integration, ErrorType: errorType,
				StartedAt: i.started.Add(start), EndedAt: i.started.Add(start + 10*ms),
			}
			if first > 0 {
				call.FirstTokenAt = i.started.Add(first)
			}
			return call
		}
	}
	for _, tc := range []struct {
		name          string
		calls         []func(*Interaction) LLMCall
		total, failed int
		want          any
	}{
		{"span fails a manual call before a retry", []func(*Interaction) LLMCall{
			report("r1", "", "", 0, 5*ms), report("r1", "tracing", "timeout", 0, 0), report("r2", "", "", 20*ms, 30*ms),
		}, 2, 1, int64(30)},
		{"successful span cannot clear a manual failure", []func(*Interaction) LLMCall{
			report("r1", "", "timeout", 0, 0), report("r1", "tracing", "", 0, 5*ms),
		}, 1, 1, nil},
		{"manual success supersedes its failed span", []func(*Interaction) LLMCall{
			report("r1", "tracing", "timeout", 0, 0), report("r1", "", "", 0, 5*ms),
		}, 1, 0, int64(5)},
		{"twins keep the earliest", []func(*Interaction) LLMCall{
			report("r1", "", "", 0, 8*ms), report("r1", "tracing", "", 0, 5*ms),
		}, 1, 0, int64(5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := setupAI(t)
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			for _, call := range tc.calls {
				i.RecordCall(call(i))
			}
			i.End(EndOptions{})
			p := r.response(t)
			if group := p["usage_breakdown"].([]map[string]any)[0]; p["llm_call_count"] != tc.total || group["error_count"] != tc.failed {
				t.Fatalf("merged calls: %v", p)
			}
			if got := p["time_to_first_token_ms"]; got != tc.want {
				t.Fatalf("time_to_first_token_ms=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestTwinFirstTokenBeforeStartKeepsTheOthers(t *testing.T) {
	ms := time.Millisecond
	for _, spanFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "manual first", true: "span first"}[spanFirst], func(t *testing.T) {
			r := setupAI(t)
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			manual := LLMCall{
				Provider: "openai", Model: "m", ResponseID: "r1",
				StartedAt: i.started.Add(-10 * ms), FirstTokenAt: i.started.Add(-5 * ms), EndedAt: i.started.Add(20 * ms),
			}
			span := manual
			span.Integration, span.FirstTokenAt = "tracing", i.started.Add(5*ms)
			reports := []LLMCall{manual, span}
			if spanFirst {
				reports = []LLMCall{span, manual}
			}
			for _, call := range reports {
				i.RecordCall(call)
			}
			i.End(EndOptions{})
			if got := r.response(t)["time_to_first_token_ms"]; got != int64(5) {
				t.Fatalf("time_to_first_token_ms=%v, want 5", got)
			}
		})
	}
}

func TestFoldedCallMarksAnswerFirstToken(t *testing.T) {
	r := setupAI(t, WithLimits(Limits{MaxCallsPerInteraction: 1}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Model: "m"})
	i.RecordCall(LLMCall{Model: "m", StartedAt: i.started, FirstTokenAt: i.started.Add(5 * time.Millisecond), EndedAt: i.started.Add(10 * time.Millisecond)})
	i.End(EndOptions{})
	if got := r.response(t)["time_to_first_token_ms"]; got != int64(5) {
		t.Fatalf("time_to_first_token_ms=%v, want 5", got)
	}
}

func TestRecordCallWhilePausedDoesNotMarkAnswerFirstToken(t *testing.T) {
	for _, integration := range []string{"", "tracing"} {
		t.Run("integration="+integration, func(t *testing.T) {
			r := setupAI(t, WithLLMCallEvents(true))
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			i.Pause(PauseOptions{})
			// A first token after the resume this record triggers.
			start := time.Now()
			i.RecordCall(LLMCall{Model: "m", Integration: integration, StartedAt: start, FirstTokenAt: start.Add(time.Second), EndedAt: start.Add(time.Second)})
			i.End(EndOptions{})
			if got := r.props(t, "ai_llm_response_received")["time_to_first_token_ms"]; got != int64(1000) {
				t.Fatalf("call time_to_first_token_ms=%v, want 1000", got)
			}
			answers := r.named("ai_response_received")
			if got, has := answers[len(answers)-1].Properties["time_to_first_token_ms"]; has {
				t.Fatalf("resumed answer time_to_first_token_ms=%v, want none", got)
			}
		})
	}
}

func TestCreditHookCanInspectAndUpdateInteraction(t *testing.T) {
	var i *Interaction
	blocked := false
	r := setupAI(t, WithCredits(func(CreditCall) (*float64, error) {
		done := make(chan struct{})
		go func() {
			_ = i.Ended()
			i.SetConfidence(ConfidenceHigh)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			blocked = true
		}
		return Ptr(2.0), nil
	}))
	_, i = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Model: "m"})
	if blocked {
		t.Fatal("credit hook could not call locking interaction methods")
	}
	i.End(EndOptions{})
	if p := r.props(t, "ai_response_received"); p["confidence"] != "high" || p["total_credits"] != 2.0 {
		t.Fatalf("hook changes: %v", p)
	}
}

func TestCallLatencyExcludesCreditHook(t *testing.T) {
	var hookStart time.Time
	r := setupAI(t, WithLLMCallEvents(true), WithCredits(func(CreditCall) (*float64, error) {
		hookStart = time.Now()
		time.Sleep(60 * time.Millisecond)
		return Ptr(2.0), nil
	}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	started := time.Now()
	i.RecordCall(LLMCall{Model: "m", StartedAt: started})
	i.End(EndOptions{})
	latency := r.props(t, "ai_llm_response_received")["latency_ms"].(int64)
	if latency > hookStart.Sub(started).Milliseconds()+1 {
		t.Fatalf("provider latency %d ms includes credit hook", latency)
	}
}

func TestCreditHookCanEndInteraction(t *testing.T) {
	var i *Interaction
	r := setupAI(t, WithCredits(func(CreditCall) (*float64, error) { i.End(EndOptions{}); return Ptr(2.0), nil }))
	_, i = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	if i.RecordCall(LLMCall{Model: "m"}) {
		t.Fatal("call recorded after hook ended interaction")
	}
	if p := r.props(t, "ai_response_received"); p["llm_call_count"] != 0 {
		t.Fatalf("calls: %v", p)
	}
}

func TestCreditHookReentrantResponseKeepsAgent(t *testing.T) {
	var i *Interaction
	r := setupAI(t, WithCredits(func(CreditCall) (*float64, error) {
		i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "same", Credits: Ptr(0.0)})
		return Ptr(2.0), nil
	}))
	_, i = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	if i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "same", AgentName: "planner"}) {
		t.Fatal("duplicate recorded")
	}
	i.End(EndOptions{})
	p := r.props(t, "ai_response_received")
	if p["usage_breakdown"].([]map[string]any)[0]["agent_name"] != "planner" {
		t.Fatalf("agent: %v", p)
	}
	if p["llm_call_count"] != 1 || p["total_credits"] != 0.0 {
		t.Fatalf("calls: %v", p)
	}
}

// The probe avoids hanging the suite when a marshaler would reenter a locked interaction.
type interactionResultProbe struct {
	interaction *Interaction
	unlocked    bool
}

func (p *interactionResultProbe) MarshalJSON() ([]byte, error) {
	if p.interaction.mu.TryLock() {
		p.interaction.mu.Unlock()
		p.unlocked = true
		p.interaction.Ended()
	}
	return []byte(`{"ok":true}`), nil
}
func TestToolResultMarshalerCanReenter(t *testing.T) {
	r := setupAI(t, WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "lookup_done"}}}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	probe := &interactionResultProbe{interaction: i}
	i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup"})
	i.RecordToolResult("t", ToolResult{Result: probe})
	i.End(EndOptions{})
	if !probe.unlocked {
		t.Fatal("tool result marshaled under interaction lock")
	}
	if got := r.props(t, "lookup_done")["result_size_bytes"]; got != 11 {
		t.Fatal(got)
	}
}

func TestDuplicateReportKeepsOnlyExplicitCredits(t *testing.T) {
	r := setupAI(t, WithCredits(func(CreditCall) (*float64, error) { return Ptr(0.0), nil }))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "r1", UsageUnknown: true})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "r1", AgentName: "planner"})
	i.End(EndOptions{})
	if p := r.props(t, "ai_response_received"); p["total_credits"] != nil {
		t.Fatalf("credits from a discarded duplicate: %v", p["total_credits"])
	}
}

func TestDuplicateCannotReportProviderCreditsForCancelledCall(t *testing.T) {
	r := setupAI(t)
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "r1", ErrorType: "cancelled"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "r1", Credits: Ptr(5.0)})
	i.End(EndOptions{})
	if p := r.props(t, "ai_response_received"); p["total_credits"] != nil {
		t.Fatalf("cancelled duplicate acquired credits: %v", p["total_credits"])
	}
}

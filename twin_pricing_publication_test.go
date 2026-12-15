package rudderstackai

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestTerminalWrapperWhileBothTwinHooksRun(t *testing.T) {
	first, releaseFirst := make(chan struct{}), make(chan struct{})
	merged, releaseMerged := make(chan struct{}), make(chan struct{})
	recorder := setupAI(t, WithLLMCallEvents(true), WithCredits(func(call CreditCall) (*float64, error) {
		switch call.InputTokens {
		case 10:
			close(first)
			<-releaseFirst
		case 100:
			close(merged)
			<-releaseMerged
		}
		return Ptr(float64(call.InputTokens)), nil
	}))
	_, turn := StartInteraction(t.Context(), InteractionOptions{UserID: "u"})
	span := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "m", ResponseID: "twin", Integration: "tracing", InputTokens: 10})
	wrapper := span
	wrapper.Integration, wrapper.InputTokens = IntegrationOpenAI, 100
	spanDone, wrapperDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(spanDone); turn.RecordCall(span) }()
	<-first
	go func() { defer close(wrapperDone); turn.RecordCall(wrapper) }()
	<-merged
	failure := wrapper
	failure.ErrorType = "cancelled"
	turn.RecordCall(failure)
	close(releaseFirst)
	close(releaseMerged)
	<-spanDone
	<-wrapperDone
	turn.End(EndOptions{})
	auditAssertSubset(t, recorder.props(t, "ai_llm_response_received"), map[string]any{"error_type": "cancelled", "credits": nil})
	auditAssertSubset(t, recorder.response(t), map[string]any{"llm_call_count": 1, "error_type": "cancelled", "total_credits": nil})
}

func TestPauseCaptureClosesBeforeTwinPricingSettles(t *testing.T) {
	capturing, releaseCapture := make(chan struct{}), make(chan struct{})
	pricing, releasePricing := make(chan struct{}), make(chan struct{})
	recorder := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithRedactHook(func(text string) (string, error) {
		if text == "paused answer" {
			close(capturing)
			<-releaseCapture
		}
		return text, nil
	}), WithPrices(map[string]ModelPrice{"m": rate(10_000, 0)}), WithCredits(func(call CreditCall) (*float64, error) {
		if call.InputTokens == 100 && *call.CostUSD == 0.5 {
			close(pricing)
			<-releasePricing
		}
		return Ptr(100 * *call.CostUSD), nil
	}))
	_, turn := StartInteraction(t.Context(), InteractionOptions{UserID: "u"})
	span := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "m", ResponseID: "twin", Integration: "tracing", InputTokens: 10, CostUSD: Ptr(0.5)})
	turn.RecordCall(span)
	paused, recorded := make(chan bool, 1), make(chan bool, 1)
	go func() { _, ok := turn.Pause(PauseOptions{ResponseText: "paused answer"}); paused <- ok }()
	<-capturing
	wrapper := span
	wrapper.Integration, wrapper.InputTokens, wrapper.CostUSD = IntegrationOpenAI, 100, nil
	go func() { recorded <- turn.RecordCall(wrapper) }()
	<-pricing
	close(releaseCapture)
	pauseOK := <-paused
	pausedResponse := lastResponse(t, recorder)
	close(releasePricing)
	if admitted := <-recorded; !admitted || !pauseOK {
		t.Fatalf("pause=%t admitted=%t", pauseOK, admitted)
	}
	turn.End(EndOptions{})
	auditAssertSubset(t, pausedResponse, map[string]any{"llm_call_count": 1, "total_input_tokens": 10, "total_cost_usd": 0.5, "total_credits": 50})
	auditAssertSubset(t, lastResponse(t, recorder), map[string]any{"llm_call_count": 1, "total_input_tokens": 100, "total_cost_usd": 1, "total_credits": 100})
	calls := recorder.named("ai_llm_response_received")
	if len(calls) != 2 {
		t.Fatalf("got %d call events, want one per segment", len(calls))
	}
	auditAssertSubset(t, calls[0].Properties, map[string]any{"input_tokens": 10, "cost_usd": 0.5, "credits": 50})
	auditAssertSubset(t, calls[1].Properties, map[string]any{"input_tokens": 100, "cost_usd": 1, "credits": 100})
}

func TestTerminalTwinDoesNotPublishDiscardedIndexOrAnswer(t *testing.T) {
	pricing, releasePricing := make(chan struct{}), make(chan struct{})
	answers := make(chan string, 1)
	recorder := setupAI(t, WithLLMCallEvents(true), WithCredits(func(call CreditCall) (*float64, error) {
		if call.CallCount == 3 {
			close(pricing)
			<-releasePricing
		}
		return Ptr(float64(call.InputTokens)), nil
	}), WithClassifier(&ClassifierOptions{Classify: func(_ context.Context, call ClassifyTurn) (ClassifyResult, error) {
		answers <- call.Answer
		return ClassifyResult{}, nil
	}}))
	_, turn := StartInteraction(t.Context(), InteractionOptions{UserID: "u"})
	span := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "m", ResponseID: "twin", Integration: "tracing", InputTokens: 10, OutputText: "original"})
	turn.RecordCall(span)
	wrapper := span
	wrapper.Integration, wrapper.CallCount, wrapper.OutputText = IntegrationOpenAI, 3, "discarded"
	done := make(chan struct{})
	go func() { defer close(done); turn.RecordCall(wrapper) }()
	<-pricing
	turn.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "other", Credits: Ptr(1.0)})
	failure := span
	failure.Integration, failure.ErrorType, failure.OutputText = IntegrationOpenAI, "cancelled", ""
	turn.RecordCall(failure)
	turn.End(EndOptions{Status: StatusSuccess})
	close(releasePricing)
	<-done
	calls := recorder.named("ai_llm_response_received")
	if len(calls) != 2 {
		t.Fatalf("got %d call events, want two", len(calls))
	}
	auditAssertSubset(t, calls[1].Properties, map[string]any{"response_id": "other", "call_index": 2})
	select {
	case answer := <-answers:
		if answer != "original" {
			t.Fatalf("classifier answer = %q, want original", answer)
		}
	case <-time.After(time.Second):
		t.Fatal("classifier did not run")
	}
}

func TestCreditHookReadsCallCapAtAdmission(t *testing.T) {
	call := LLMCall{Provider: "openai", Model: "m", ResponseID: "new", InputTokens: 10}
	recorder := setupAI(t, WithLLMCallEvents(true), WithLimits(Limits{MaxCallsPerInteraction: 1}), WithCredits(func(CreditCall) (*float64, error) {
		if err := Configure(WithLimits(Limits{MaxCallsPerInteraction: 2})); err != nil {
			t.Error(err)
		}
		return Ptr(10.0), nil
	}))
	_, turn := StartInteraction(t.Context(), InteractionOptions{UserID: "u"})
	turn.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "seed", Credits: Ptr(1.0)})
	if !turn.RecordCall(call) {
		t.Fatal("new report not admitted")
	}
	call.Credits = Ptr(0.0)
	if turn.RecordCall(call) {
		t.Error("report folded at the old cap and admitted twice")
	}
	turn.End(EndOptions{})
	auditAssertSubset(t, recorder.response(t), map[string]any{"llm_call_count": 2, "total_credits": 1})
}

func TestTwinAfterThreeSettledEnrichmentsStartsNewPricingEpisode(t *testing.T) {
	var attempts []int
	recorder := setupAI(t, WithLLMCallEvents(true), WithCredits(func(call CreditCall) (*float64, error) {
		attempts = append(attempts, call.InputTokens)
		return Ptr(float64(call.InputTokens)), nil
	}))
	_, turn := StartInteraction(t.Context(), InteractionOptions{UserID: "u"})
	span := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "m", ResponseID: "twin", Integration: "tracing", InputTokens: 10})
	turn.RecordCall(span)
	for _, byok := range []bool{true, false, true} {
		repeat := span
		repeat.BYOK = Ptr(byok)
		turn.RecordCall(repeat)
	}
	wrapper := span
	wrapper.Integration, wrapper.InputTokens = IntegrationOpenAI, 100
	turn.RecordCall(wrapper)
	turn.End(EndOptions{})
	if want := []int{10, 10, 10, 10, 100}; !slices.Equal(attempts, want) {
		t.Fatalf("hook inputs = %v, want %v", attempts, want)
	}
	auditAssertSubset(t, recorder.response(t), map[string]any{"llm_call_count": 1, "total_credits": 100})
	auditAssertSubset(t, recorder.props(t, "ai_llm_response_received"), map[string]any{"credits": 100})
}

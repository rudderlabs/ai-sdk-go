package rudderstackai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestFailedSpanSuccessfulWrapperPricesFinalUsage(t *testing.T) {
	for _, terminal := range []string{"api_error", "cancelled", "timeout"} {
		for _, responseID := range []string{"r", ""} {
			t.Run(fmt.Sprintf("%s/responseID=%s", terminal, responseID), func(t *testing.T) {
				var priced []CreditCall
				r := setupAI(t, WithLLMCallEvents(true), WithPrices(map[string]ModelPrice{
					"gpt-4o": {TokenPrice: TokenPrice{InputPerMtok: 1000000}},
				}), WithCredits(func(c CreditCall) (*float64, error) {
					priced = append(priced, c)
					return Ptr(float64(c.InputTokens)), nil
				}))
				_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
				span := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "gpt-4o", ResponseID: responseID, Integration: "tracing", InputTokens: 10, ErrorType: terminal})
				i.RecordCall(span)
				wrapper := span
				wrapper.Integration, wrapper.InputTokens, wrapper.ErrorType = "openai", 100, ""
				i.RecordCall(wrapper)
				i.End(EndOptions{})
				if len(priced) != 1 || priced[0].InputTokens != 100 || priced[0].CostUSD == nil || *priced[0].CostUSD != 100 {
					t.Errorf("successful wrapper pricing basis: %+v", priced)
				}
				auditAssertSubset(t, r.response(t), map[string]any{"response_status": "success", "llm_call_count": 1, "total_input_tokens": 100, "total_cost_usd": 100.0, "total_credits": 100.0})
				events := r.named("ai_llm_response_received")
				if len(events) != 1 {
					t.Fatalf("call events = %d, want 1", len(events))
				}
				auditAssertSubset(t, events[0].Properties, map[string]any{"input_tokens": 100, "cost_usd": 100.0, "credits": 100.0})
			})
		}
	}
}

func TestTwinLateReportedCostRepricesWrapperUsage(t *testing.T) {
	t.Run("derived", func(t *testing.T) { testTwinLateReportedCost(t, nil, nil, 100) })
	t.Run("explicit-during-merged-hook", func(t *testing.T) { testTwinLateReportedCost(t, nil, Ptr(7.0), 7) })
	t.Run("explicit-zero-with-both-costs", func(t *testing.T) { testTwinLateReportedCost(t, Ptr(0.5), Ptr(0.0), 0) })
}

func twinTierCredits(call CreditCall) (*float64, error) {
	credits := float64(call.InputTokens)
	if call.ServiceTier == "fast" {
		credits *= 2
	}
	return Ptr(credits), nil
}

func TestTwinCreditsUseTierOfRetainedUsage(t *testing.T) {
	for _, spanFirst := range []bool{false, true} {
		for _, reentrant := range []bool{false, true} {
			t.Run(fmt.Sprintf("spanFirst=%t/reentrant=%t", spanFirst, reentrant), func(t *testing.T) {
				first := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "gpt-4o", ResponseID: "tier-twin", Integration: "openai", InputTokens: 100, ServiceTier: "default"})
				second := first
				second.Integration, second.InputTokens, second.ServiceTier = "tracing", 10, "priority"
				if spanFirst {
					first, second = second, first
				}
				var turn *Interaction
				var priced []CreditCall
				r := setupAI(t, WithLLMCallEvents(true), WithCredits(func(call CreditCall) (*float64, error) {
					priced = append(priced, call)
					if reentrant && len(priced) == 1 {
						turn.RecordCall(second)
					}
					return twinTierCredits(call)
				}))
				_, turn = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
				turn.RecordCall(first)
				if !reentrant {
					turn.RecordCall(second)
				}
				turn.End(EndOptions{})

				if len(priced) != 2 || priced[1].InputTokens != 100 || priced[1].ServiceTier != "standard" {
					t.Errorf("pricing inputs = %+v, want two attempts ending with standard tier and 100 input tokens", priced)
				}
				auditAssertSubset(t, r.response(t), map[string]any{"llm_call_count": 1, "total_input_tokens": 100, "total_credits": 100.0})
				events := r.named("ai_llm_response_received")
				if len(events) != 1 {
					t.Fatalf("call events = %d, want 1", len(events))
				}
				auditAssertSubset(t, events[0].Properties, map[string]any{"service_tier": "standard", "input_tokens": 100, "credits": 100.0})
			})
		}
	}
}

func TestPausedTwinKeepsRetainedUsageTierWhenRepriced(t *testing.T) {
	for _, mode := range []string{"in-process", "json"} {
		t.Run(mode, func(t *testing.T) {
			var priced []CreditCall
			r := setupAI(t, WithLLMCallEvents(true), WithCredits(func(call CreditCall) (*float64, error) {
				priced = append(priced, call)
				return twinTierCredits(call)
			}))
			client := &sdk6111TwinPauseClient{recorder: r}
			_, turn := StartInteraction(t.Context(), InteractionOptions{UserID: "u", Analytics: client})
			span := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "gpt-4o", ResponseID: "paused-tier-twin", Integration: "tracing", InputTokens: 10, ServiceTier: "priority"})
			wrapper := span
			wrapper.Integration, wrapper.InputTokens, wrapper.ServiceTier = "openai", 100, "default"
			client.duringPause = func() {
				turn.RecordCall(span)
				turn.RecordCall(wrapper)
			}
			snapshot, ok := turn.Pause(PauseOptions{})
			client.duringPause = nil
			if !ok || len(snapshot.PendingCalls) != 1 {
				t.Fatalf("pause ok=%t, pending calls=%d; want one merged pending call", ok, len(snapshot.PendingCalls))
			}
			auditAssertSubset(t, snapshot.PendingCalls[0], map[string]any{"service_tier": "standard", "input_tokens": 100, "credits": 100.0})
			if mode == "json" {
				wire, err := json.Marshal(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				var stored PausedInteraction
				if err := json.Unmarshal(wire, &stored); err != nil {
					t.Fatal(err)
				}
				_, turn = StartInteraction(t.Context(), InteractionOptions{Resume: &stored})
			} else {
				turn.Resume()
			}
			wrapper.BYOK = Ptr(true)
			turn.RecordCall(wrapper)
			turn.End(EndOptions{})

			if len(priced) != 3 || priced[2].BYOK == nil || !*priced[2].BYOK || priced[2].InputTokens != 100 || priced[2].ServiceTier != "standard" {
				t.Errorf("pricing inputs = %+v, want three attempts ending with BYOK, standard tier and 100 input tokens", priced)
			}
			response := lastResponse(t, r)
			auditAssertSubset(t, response, map[string]any{"llm_call_count": 1, "total_input_tokens": 100, "total_credits": 100.0})
			breakdown, ok := response["usage_breakdown"].([]map[string]any)
			if !ok || len(breakdown) != 1 {
				t.Fatalf("usage breakdown = %#v, want one group", response["usage_breakdown"])
			}
			auditAssertSubset(t, breakdown[0], map[string]any{"service_tier": "standard", "credits": 100.0})
			events := r.named("ai_llm_response_received")
			if len(events) != 1 {
				t.Fatalf("call events = %d, want 1", len(events))
			}
			auditAssertSubset(t, events[0].Properties, map[string]any{"service_tier": "standard", "input_tokens": 100, "credits": 100.0})
		})
	}
}

func TestTwinSpanHookOverlapsWrapper(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			var turn *Interaction
			var priced []CreditCall
			span := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "gpt-4o", ResponseID: "reverse-overlap", Integration: "tracing", InputTokens: 10, CostUSD: Ptr(0.5)})
			wrapper := span
			wrapper.Integration, wrapper.InputTokens, wrapper.CostUSD = "openai", 100, nil
			wrapper.CallPurpose = "answer"
			if explicit {
				wrapper.Credits = Ptr(0.0)
			}
			r := setupAI(t, WithCredits(func(call CreditCall) (*float64, error) {
				priced = append(priced, call)
				if len(priced) == 1 {
					turn.RecordCall(wrapper)
				}
				return Ptr(float64(call.InputTokens)), nil
			}))
			_, turn = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			turn.RecordCall(span)
			turn.End(EndOptions{})

			wantCredits, wantAttempts := 100.0, 2
			if explicit {
				wantCredits, wantAttempts = 0, 1
			}
			response := r.response(t)
			auditAssertSubset(t, response, map[string]any{"llm_call_count": 1, "total_input_tokens": 100, "total_cost_usd": 0.5, "total_cost_source": costReported, "total_credits": wantCredits})
			rows := response["usage_breakdown"].([]map[string]any)
			if len(rows) != 1 {
				t.Fatalf("usage rows = %v, want one", rows)
			}
			auditAssertSubset(t, rows[0], map[string]any{"input_tokens": 100, "cost_usd": 0.5, "credits": wantCredits})
			if len(priced) != wantAttempts {
				t.Fatalf("pricing inputs = %+v, want %d attempts", priced, wantAttempts)
			}
			if !explicit {
				basis := priced[1]
				if basis.InputTokens != 100 || basis.CostSource != costReported || basis.CostUSD == nil || *basis.CostUSD != 0.5 || basis.CallPurpose != wrapper.CallPurpose {
					t.Fatalf("merged basis = %+v, want wrapper usage and purpose with span cost", basis)
				}
			}
		})
	}
}

func TestTwinLateReportedCostSharesPricingAttemptLimit(t *testing.T) {
	var turn *Interaction
	var priced []CreditCall
	var notices []ErrorInfo
	wrapper := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "gpt-4o", ResponseID: "late-cost-limit", Integration: "openai", InputTokens: 100})
	span := wrapper
	span.Integration, span.InputTokens, span.UsageUnknown, span.CostUSD = "tracing", 10, true, Ptr(0.5)
	r := setupAI(t, WithLLMCallEvents(true), WithOnError(func(_ error, info ErrorInfo) { notices = append(notices, info) }), WithCredits(func(call CreditCall) (*float64, error) {
		priced = append(priced, call)
		switch len(priced) {
		case 1:
			turn.RecordCall(span)
		case 2, 3:
			update := span
			update.BYOK = Ptr(call.BYOK == nil || !*call.BYOK)
			turn.RecordCall(update)
		}
		return Ptr(float64(call.InputTokens)), nil
	}))
	_, turn = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	turn.RecordCall(wrapper)
	turn.End(EndOptions{})

	if len(priced) != 3 || priced[1].CostSource != costReported || priced[2].BYOK == nil || !*priced[2].BYOK {
		t.Fatalf("pricing inputs = %+v, want three attempts reflecting cost and BYOK updates", priced)
	}
	if len(notices) != 1 || notices[0].Kind != KindCreditsUnstable || notices[0].Where != "credits" {
		t.Fatalf("notices = %+v, want one credits_unstable", notices)
	}
	response := r.response(t)
	auditAssertSubset(t, response, map[string]any{"llm_call_count": 1, "total_input_tokens": 100, "total_cost_usd": 0.5, "total_cost_source": costReported})
	calls := r.named("ai_llm_response_received")
	rows := response["usage_breakdown"].([]map[string]any)
	if len(calls) != 1 || len(rows) != 1 || response["total_credits"] != nil || calls[0].Properties["credits"] != nil || rows[0]["credits"] != nil {
		t.Fatalf("unstable pricing published credits: response=%v, calls=%v", response, calls)
	}
}

func testTwinLateReportedCost(t *testing.T, wrapperCost, explicit *float64, wantCredits float64) {
	t.Helper()
	var turn *Interaction
	var priced []CreditCall
	wrapper := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "gpt-4o", ResponseID: "late-cost", Integration: "openai", InputTokens: 100, CostUSD: wrapperCost})
	span := wrapper
	span.Integration, span.InputTokens, span.CostUSD = "tracing", 10, Ptr(0.5)
	span.CallPurpose = "retrieval"
	r := setupAI(t, WithLLMCallEvents(true), WithCredits(func(call CreditCall) (*float64, error) {
		priced = append(priced, call)
		if len(priced) == 1 {
			turn.RecordCall(span)
		}
		if len(priced) == 2 && explicit != nil {
			span.Credits = explicit
			turn.RecordCall(span)
		}
		return Ptr(float64(call.InputTokens)), nil
	}))
	_, turn = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	turn.RecordCall(wrapper)
	turn.End(EndOptions{})

	response := r.response(t)
	auditAssertSubset(t, response, map[string]any{"llm_call_count": 1, "total_input_tokens": 100, "total_cost_usd": 0.5, "total_cost_source": costReported, "total_credits": wantCredits})
	events := r.named("ai_llm_response_received")
	rows := response["usage_breakdown"].([]map[string]any)
	if len(events) != 1 || len(rows) != 1 {
		t.Fatalf("got %d call events and %d usage rows, want one of each", len(events), len(rows))
	}
	want := map[string]any{"input_tokens": 100, "cost_usd": 0.5, "cost_source": costReported, "credits": wantCredits}
	auditAssertSubset(t, events[0].Properties, want)
	auditAssertSubset(t, rows[0], want)
	if len(priced) != 2 || priced[1].InputTokens != 100 || priced[1].CostSource != costReported || priced[1].CostUSD == nil || *priced[1].CostUSD != 0.5 || priced[1].CallPurpose != span.CallPurpose {
		t.Fatalf("pricing inputs = %+v, want one merged attempt with wrapper usage and span purpose", priced)
	}
}

func TestTwinFailedMergedPricingMatchesSequential(t *testing.T) {
	for _, failure := range []string{"error", "panic", "invalid"} {
		t.Run(failure, func(t *testing.T) {
			var sequentialBasis CreditCall
			for _, overlap := range []bool{false, true} {
				t.Run(fmt.Sprintf("overlap=%t", overlap), func(t *testing.T) {
					var turn *Interaction
					var priced []CreditCall
					var notices []ErrorInfo
					wrapper := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "gpt-4o-2024-08-06", ResponseID: "failed-retry", Integration: "openai", InputTokens: 100, ServiceTier: "priority"})
					span := wrapper
					span.Integration, span.Model, span.InputTokens, span.CostUSD, span.CallPurpose = "tracing", "gpt-4o", 10, Ptr(0.5), "retrieval"
					r := setupAI(t, WithLLMCallEvents(true), WithOnError(func(_ error, info ErrorInfo) { notices = append(notices, info) }), WithCredits(func(call CreditCall) (*float64, error) {
						priced = append(priced, call)
						if overlap && len(priced) == 1 {
							turn.RecordCall(span)
						}
						if call.InputTokens == 100 && call.CallPurpose == span.CallPurpose && call.BYOK == nil {
							if overlap {
								turn.RecordCall(sdk6111TwinEnrich(span, "byok"))
							}
							switch failure {
							case "error":
								return nil, errors.New("credits failed")
							case "panic":
								panic("credits failed")
							default:
								return Ptr(-1.0), nil
							}
						}
						return Ptr(float64(call.InputTokens)), nil
					}))
					_, turn = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
					if !overlap {
						turn.RecordCall(span)
					}
					turn.RecordCall(wrapper)
					turn.End(EndOptions{})

					if len(priced) != 2 || len(notices) != 1 || notices[0].Kind != KindUserCallback || notices[0].Where != "credits" {
						t.Fatalf("pricing inputs=%+v notices=%+v; want two attempts and one credits error", priced, notices)
					}
					basis := priced[len(priced)-1]
					if !overlap {
						sequentialBasis = basis
					} else if !reflect.DeepEqual(basis, sequentialBasis) {
						t.Fatalf("merged basis=%+v; want sequential basis=%+v", basis, sequentialBasis)
					}
					response := r.response(t)
					auditAssertSubset(t, response, map[string]any{"llm_call_count": 1, "total_input_tokens": 100, "total_cost_usd": 0.5, "total_cost_source": costReported})
					calls := r.named("ai_llm_response_received")
					rows := response["usage_breakdown"].([]map[string]any)
					if len(calls) != 1 || len(rows) != 1 || response["total_credits"] != nil || calls[0].Properties["credits"] != nil || rows[0]["credits"] != nil {
						t.Fatalf("failed hook published credits: response=%v, calls=%v", response, calls)
					}
				})
			}
		})
	}
}

func TestTwinAmountsFollowKeptUsage(t *testing.T) {
	for _, models := range [][2]string{{"gpt-4o-2024-08-06", "gpt-4o"}, {"priced-span", "unpriced-wrapper"}} {
		for _, spanFirst := range []bool{true, false} {
			for _, priceWrapper := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/spanFirst=%t/priceWrapper=%t", models[0], spanFirst, priceWrapper), func(t *testing.T) {
					prices := map[string]ModelPrice{models[0]: {TokenPrice: TokenPrice{InputPerMtok: 1000000}}}
					if priceWrapper {
						prices[models[1]] = ModelPrice{TokenPrice: TokenPrice{InputPerMtok: 2000000}}
					}
					r := setupAI(t, WithLLMCallEvents(true), WithPrices(prices), WithCredits(func(c CreditCall) (*float64, error) {
						if c.CostUSD == nil {
							return nil, nil
						}
						return Ptr(*c.CostUSD * 2), nil
					}))
					_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
					span := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: models[0], Integration: "tracing", InputTokens: 10})
					if models[0] == "priced-span" {
						span.ResponseID = "same-call"
					}
					wrapper := span
					wrapper.Model, wrapper.Integration, wrapper.InputTokens = models[1], "openai", 100
					if spanFirst {
						i.RecordCall(span)
						i.RecordCall(wrapper)
					} else {
						i.RecordCall(wrapper)
						i.RecordCall(span)
					}
					i.End(EndOptions{})
					auditAssertSubset(t, r.response(t), map[string]any{"llm_call_count": 1, "total_input_tokens": 100})
					rows := r.response(t)["usage_breakdown"].([]map[string]any)
					if len(rows) != 1 {
						t.Fatalf("usage rows = %d, want 1", len(rows))
					}
					if events := r.named("ai_llm_response_received"); len(events) != 1 {
						t.Fatalf("call events = %d, want 1", len(events))
					}
					for _, p := range []map[string]any{r.response(t), rows[0], r.named("ai_llm_response_received")[0].Properties} {
						costKey, creditsKey := "cost_usd", "credits"
						if _, ok := p["response_status"]; ok {
							costKey, creditsKey = "total_cost_usd", "total_credits"
						}
						if priceWrapper {
							auditAssertSubset(t, p, map[string]any{costKey: 200.0, creditsKey: 400.0})
						} else if p[costKey] != nil || p[creditsKey] != nil {
							t.Errorf("discarded span amounts survived: %v", p)
						}
					}
				})
			}
		}
	}
}

func TestFailedWrapperUnsetSpanPreservesFailure(t *testing.T) {
	for _, terminal := range []string{"cancelled", "api_error", "timeout"} {
		t.Run(terminal, func(t *testing.T) {
			r := setupAI(t, WithLLMCallEvents(true), WithCredits(func(CreditCall) (*float64, error) {
				t.Error("failed wrapper must not invoke credits hook")
				return Ptr(1.0), nil
			}))
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			wrapper := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "gpt-4o", ResponseID: "unset", Integration: "openai", InputTokens: 10, ErrorType: terminal})
			i.RecordCall(wrapper)
			span := wrapper
			span.Integration, span.ErrorType = "tracing", ""
			i.RecordCall(span)
			i.End(EndOptions{})
			auditAssertSubset(t, r.response(t), map[string]any{"error_type": terminal, "llm_call_count": 1})
			if r.response(t)["total_credits"] != nil {
				t.Fatal("failed wrapper acquired credits")
			}
		})
	}
}

func TestFoldedFailureAmountsRequireSuccessfulReportsOnly(t *testing.T) {
	r := setupAI(t, WithLLMCallEvents(true), WithLimits(Limits{MaxCallsPerInteraction: 1}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "barrier", Integration: "tracing", Credits: Ptr(0.0), CostUSD: Ptr(0.0)}))
	i.RecordCall(LLMCall{Provider: "openai", Model: "gpt-4o", InputTokens: 1, ErrorType: "api_error"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "gpt-4o", InputTokens: 2, CostUSD: Ptr(2.0), Credits: Ptr(3.0)})
	i.End(EndOptions{})
	events := r.named("ai_llm_response_received")
	if len(events) != 2 {
		t.Fatalf("call events = %d, want barrier and folded event", len(events))
	}
	p := events[1].Properties
	auditAssertSubset(t, p, map[string]any{"model": "gpt-4o", "input_tokens": 3, "cost_usd": 2.0, "credits": 3.0})
	if p["error_type"] != nil {
		t.Fatal("successful folded report must clear the error")
	}
}

func TestBytesInRootContainerStayOutOfCallContent(t *testing.T) {
	type Root struct{ Root []byte }
	for _, spans := range []bool{true, false} {
		t.Run(fmt.Sprint(spans), func(t *testing.T) {
			r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithEmitSpans(spans))
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			i.RecordCall(LLMCall{Provider: "openai", Model: "gpt-4o", OutputToolCalls: []GenAIToolCall{{Name: "lookup", Arguments: Root{[]byte("CUSTOMER_BINARY_SECRET")}}}})
			i.End(EndOptions{})
			wire, err := json.Marshal(r.named("ai_llm_response_received")[0].Properties)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(wire), "CUSTOMER_BINARY_SECRET") || strings.Contains(string(wire), "Q1VTVE9NRVJfQklOQVJZX1NFQ1JFVA==") {
				t.Fatalf("native bytes leaked into call content: %s", wire)
			}
		})
	}
}

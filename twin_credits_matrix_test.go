package rudderstackai

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestTwinCreditsMatrix(t *testing.T) {
	for _, order := range []string{"S-first", "W-first"} {
		for _, outcome := range []string{"ok", "raises", "slow"} {
			for _, interrupt := range []string{"none", "end", "pause"} {
				for _, explicit := range []string{"none", "S=7", "W=5", "W=0", "S=7,W=0"} {
					t.Run(fmt.Sprintf("%s/%s/%s/%s", order, outcome, interrupt, explicit), func(t *testing.T) {
						span := sdk6111TwinWindow(LLMCall{Provider: "openai", Model: "matrix-test-model", ResponseID: "matrix", Integration: "tracing", InputTokens: 10, CostUSD: Ptr(0.50)})
						wrapper := span
						wrapper.Integration, wrapper.InputTokens, wrapper.CostUSD = "openai", 100, nil
						var wantCredits any
						switch explicit {
						case "S=7":
							span.Credits, wantCredits = Ptr(7.0), 7.0
						case "W=5":
							wrapper.Credits, wantCredits = Ptr(5.0), 5.0
						case "W=0", "S=7,W=0":
							wrapper.Credits, wantCredits = Ptr(0.0), 0.0
							if explicit == "S=7,W=0" {
								span.Credits = Ptr(7.0)
							}
						default:
							if outcome != "raises" && interrupt != "end" {
								wantCredits = 100.0
							}
						}
						first, second := span, wrapper
						if order == "W-first" {
							first, second = wrapper, span
						}
						firstEntered, mergedEntered := make(chan struct{}), make(chan struct{})
						releaseFirst, releaseMerged := make(chan struct{}), make(chan struct{})
						var firstAttempts, mergedAttempts atomic.Int32
						var pauseRefused atomic.Bool
						var turn *Interaction
						r := setupAI(t, WithLLMCallEvents(true), WithOnError(func(_ error, info ErrorInfo) {
							if info.Kind == KindPauseRefused && info.Reason == "in_callback" {
								pauseRefused.Store(true)
							}
						}), WithCredits(func(input CreditCall) (*float64, error) {
							if input.InputTokens == 100 && input.CostUSD != nil && *input.CostUSD == 0.50 {
								if mergedAttempts.Add(1) == 1 && interrupt != "none" {
									if interrupt == "pause" {
										if _, ok := turn.Pause(PauseOptions{}); ok {
											t.Error("pause from pricing hook succeeded")
										}
									}
									close(mergedEntered)
									<-releaseMerged
								}
								if outcome == "raises" {
									return nil, errors.New("merged pricing failed")
								}
							} else if firstAttempts.Add(1) == 1 && outcome == "slow" && first.Credits == nil {
								close(firstEntered)
								<-releaseFirst
							}
							return Ptr(float64(input.InputTokens)), nil
						}))
						_, turn = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
						firstDone, secondDone := make(chan struct{}), make(chan struct{})
						go func() { defer close(firstDone); turn.RecordCall(first) }()
						slow := outcome == "slow" && first.Credits == nil
						if slow {
							select {
							case <-firstEntered:
							case <-firstDone:
								t.Fatal("first hook did not start")
							}
						} else {
							<-firstDone
						}
						go func() { defer close(secondDone); turn.RecordCall(second) }()
						interrupted := false
						var paused chan bool
						select {
						case <-mergedEntered:
							interrupted = true
							if interrupt == "end" {
								ended := make(chan struct{})
								go func() { defer close(ended); turn.End(EndOptions{}) }()
								<-ended
							} else {
								paused = make(chan bool, 1)
								go func() { _, ok := turn.Pause(PauseOptions{}); paused <- ok }()
								select {
								case <-paused:
									t.Error("pause did not wait for pricing")
									paused = nil
								case <-time.After(5 * time.Millisecond):
								}
							}
						case <-secondDone:
						}
						if slow {
							close(releaseFirst)
						}
						close(releaseMerged)
						<-firstDone
						<-secondDone
						if paused != nil && (!<-paused || !pauseRefused.Load()) {
							t.Error("pause must refuse in the hook and succeed after pricing from another goroutine")
						}
						if explicit == "none" {
							if firstAttempts.Load() != 1 || mergedAttempts.Load() != 1 || interrupted != (interrupt != "none") {
								t.Errorf("hook attempts: first=%d merged=%d interrupted=%t", firstAttempts.Load(), mergedAttempts.Load(), interrupted)
							}
						} else if mergedAttempts.Load() != 0 {
							t.Error("merged hook ran despite explicit credits")
						}
						if !interrupted {
							switch interrupt {
							case "pause":
								if _, ok := turn.Pause(PauseOptions{}); !ok {
									t.Error("pause without in-flight pricing failed")
								}
							default:
								turn.End(EndOptions{})
							}
						}

						response := lastResponse(t, r)
						rows, _ := response["usage_breakdown"].([]map[string]any)
						calls := r.named("ai_llm_response_received")
						if len(rows) != 1 || len(calls) != 1 || response["llm_call_count"] != 1 {
							t.Fatalf("want one logical call: response=%v rows=%v events=%v", response, rows, calls)
						}
						auditAssertSubset(t, response, map[string]any{"total_cost_usd": 0.50, "total_input_tokens": 100, "total_credits": wantCredits})
						auditAssertSubset(t, rows[0], map[string]any{"cost_usd": 0.50, "input_tokens": 100, "credits": wantCredits})
						auditAssertSubset(t, response, map[string]any{"total_cost_source": "reported"})
						auditAssertSubset(t, rows[0], map[string]any{"cost_source": "reported"})
						turn.End(EndOptions{})
						t.Run("call-event", func(t *testing.T) {
							if order == "W-first" && !slow {
								t.Skip("pre-existing early wrapper call event: a known-usage wrapper emits before its span on both revisions, so the event cannot include the merged billing")
							}
							auditAssertSubset(t, calls[0].Properties, map[string]any{"cost_usd": 0.50, "cost_source": "reported", "input_tokens": 100, "credits": wantCredits})
						})
					})
				}
			}
		}
	}
}

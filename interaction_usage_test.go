package rudderstackai

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/rudderlabs/ai-sdk-go/internal/hook"
)

func TestInteractionUsage(t *testing.T) {
	var wantEvent map[string]any
	for _, read := range []bool{false, true} {
		r := setupAI(t, WithDefaultPrices(false), WithLimits(Limits{MaxCallsPerInteraction: 2}), WithLLMCallEvents(true))
		_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
		child := taggedRuleCall("child", "parent", true, "agent-answer", "")
		child.AgentName, child.CallPurpose, child.CostUSD = "agent", "answer", Ptr(0.25)
		child.ReasoningTokens, child.OutputTokens = Ptr(2), 3
		i.RecordCall(child)
		if read {
			first := i.Usage()
			if first.CallCount != 1 || first.TotalTokens != 10 || derefFloat(first.CostUSD) != 0.25 || len(first.Breakdown) != 1 {
				t.Fatalf("first usage = %+v", first)
			}
			*first.CostUSD = 9
			*first.ReasoningTokens = 9
			*first.Breakdown[0].CostUSD = 9
			*first.Breakdown[0].ReasoningTokens = 9
			first.Breakdown[0].AgentName = "changed"
		}
		i.RecordCall(taggedRuleCall("parent", "", true, "", ""))
		i.RecordCall(LLMCall{Provider: child.Provider, Model: child.Model, AgentName: "agent", CallPurpose: "tool", InputTokens: 20})
		if read {
			for range 2 {
				got := i.Usage()
				if got.CallCount != 2 || got.TotalTokens != 30 || derefInt(got.ReasoningTokens) != 2 || got.CostUSD != nil || got.CostSource != "" || len(got.Breakdown) != 2 {
					t.Fatalf("mid-turn usage = %+v", got)
				}
				answer, tool := got.Breakdown[0], got.Breakdown[1]
				if answer.AgentName != "agent" || answer.CallPurpose != "answer" || derefFloat(answer.CostUSD) != 0.25 || derefInt(answer.ReasoningTokens) != 2 || tool.AgentName != "agent" || tool.CallPurpose != "tool" || tool.CostUSD != nil {
					t.Fatalf("breakdown = %+v", got.Breakdown)
				}
			}
			if len(i.calls) != 2 || len(r.named("ai_llm_response_received")) != 0 {
				t.Fatal("reading filtered or emitted pending calls")
			}
		}
		i.End(EndOptions{})
		response := lastResponse(t, r)
		for _, key := range []string{"interaction_id", "conversation_id", "latency_ms"} {
			delete(response, key)
		}
		if !read {
			wantEvent = response
		} else if !reflect.DeepEqual(response, wantEvent) || i.Usage().CallCount != 2 || i.Usage().TotalTokens != 30 {
			t.Fatalf("final event = %+v, want %+v", response, wantEvent)
		}
	}
}

func TestInteractionUsageKeepsEntriesTheEventDropped(t *testing.T) {
	r := setupAI(t, WithDefaultPrices(false))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	const count = 40
	for index := range count {
		i.RecordCall(LLMCall{AgentName: fmt.Sprintf("%d-%s", index, strings.Repeat("a", 1000)), InputTokens: 1})
	}
	i.End(EndOptions{})
	if entries, _ := r.response(t)["usage_breakdown"].([]map[string]any); len(entries) >= count {
		t.Fatalf("expected a trimmed breakdown, got %d entries", len(entries))
	}
	if got := i.Usage(); got.InputTokens != count || len(got.Breakdown) != count {
		t.Fatalf("usage has %d tokens and %d entries, want %d of each", got.InputTokens, len(got.Breakdown), count)
	}
}

func TestInteractionUsageAfterPause(t *testing.T) {
	setupAI(t)
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{InputTokens: 10})
	if _, ok := i.Pause(PauseOptions{}); !ok {
		t.Fatal("pause failed")
	}
	if got := i.Usage(); !reflect.DeepEqual(got, InteractionUsage{}) {
		t.Fatalf("paused usage = %+v", got)
	}
	i.Resume()
	i.RecordCall(LLMCall{InputTokens: 5})
	i.End(EndOptions{})
	if got := i.Usage(); got.CallCount != 1 || got.InputTokens != 5 {
		t.Fatalf("resumed usage = %+v", got)
	}
}

func TestInteractionUsageDuringPricing(t *testing.T) {
	var i *Interaction
	entered, release, done := make(chan InteractionUsage, 1), make(chan struct{}), make(chan struct{})
	setupAI(t, WithCredits(func(CreditCall) (*float64, error) {
		entered <- i.Usage()
		<-release
		return Ptr(2.0), nil
	}))
	_, i = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{InputTokens: 7, Credits: Ptr(1.0)})
	go func() {
		defer close(done)
		i.RecordCall(LLMCall{InputTokens: 10})
	}()
	got := <-entered
	concurrent := i.Usage()
	close(release)
	<-done
	if got.InputTokens != 7 || !reflect.DeepEqual(concurrent, got) {
		t.Fatalf("in-flight usage = %+v (callback), %+v (concurrent)", got, concurrent)
	}
	hook.OnBeforeEnd(i, func() { got = i.Usage() })
	i.End(EndOptions{})
	if got.InputTokens != 17 || derefFloat(got.Credits) != 3 || !reflect.DeepEqual(got, i.Usage()) {
		t.Fatalf("completed usage = %+v", got)
	}
}

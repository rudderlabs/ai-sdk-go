package rudderstackai

import (
	"context"
	"testing"
)

func TestRestoredChildLiveContext(t *testing.T) {
	for _, parentKind := range []string{"interaction", "task"} {
		for _, childKind := range []string{"interaction", "task"} {
			t.Run(parentKind+"/"+childKind, func(t *testing.T) {
				r := setupAI(t, WithTaskStartedEvents(true))
				_, original := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Context: map[string]any{"saved": "fill"}, Trigger: TriggerSystem})
				snap, ok := original.Pause(PauseOptions{})
				if !ok {
					t.Fatal("pause refused")
				}
				r.reset()
				nested := map[string]any{"value": "before"}
				own := map[string]any{"nested": nested, "keep": "x"}
				own["self"] = own
				run := func(ctx context.Context, _ *Interaction) error {
					if childKind == "interaction" {
						_, child := StartInteraction(ctx, InteractionOptions{UserID: "u", InteractionID: "child", ConversationID: "c", Trigger: TriggerSystem})
						nested["value"] = "after"
						child.End(EndOptions{})
						return nil
					}
					return RunTask(ctx, "child", TaskOptions{InteractionID: "child", ConversationID: "c", Flush: Ptr(false)}, func(context.Context, *Interaction) error {
						nested["value"] = "after"
						return nil
					})
				}
				var err error
				if parentKind == "interaction" {
					err = RunInteraction(context.Background(), InteractionOptions{Resume: &snap, Context: own}, run)
				} else {
					err = RunTask(context.Background(), "parent", TaskOptions{Resume: &snap, Context: own, Flush: Ptr(false)}, run)
				}
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, e := range r.all() {
					if e.Event != "ai_response_received" || e.Properties["interaction_id"] != "child" {
						continue
					}
					found = true
					got := e.Context.Extra
					if got["nested"].(map[string]any)["value"] != "after" || got["saved"] != "fill" || got["keep"] != "x" {
						t.Fatalf("child context: %v", got)
					}
					if _, present := got["self"]; present {
						t.Fatal("inherited context lost the supplying root")
					}
				}
				if !found {
					t.Fatal("child response missing")
				}
			})
		}
	}
}

package rudderstackai

import (
	"context"
	"testing"
)

func TestJoinedContextKeepsSupplyingRoot(t *testing.T) {
	for _, restored := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "restored"}[restored], func(t *testing.T) {
			r := setupAI(t, WithServerFeedback(true), WithTaskStartedEvents(true))
			app := map[string]any{"keep": "x"}
			app["self"] = app
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Context: app, Cookies: sdk6945Cookie, Trigger: TriggerSystem})
			if restored {
				snap, ok := i.Pause(PauseOptions{})
				if !ok {
					t.Fatal("pause refused")
				}
				_, i = StartInteraction(context.Background(), InteractionOptions{Resume: &snap, Context: app})
			}
			r.reset()
			ctx := JoinInteraction(context.Background(), i.ID(), JoinOptions{})
			sendContextHelpers(ctx, nil, i.ID(), i.ConversationID())
			_, child := StartInteraction(ctx, InteractionOptions{UserID: "u", Trigger: TriggerSystem})
			child.End(EndOptions{})
			err := RunTask(ctx, "child", TaskOptions{Flush: Ptr(false)}, func(ctx context.Context, task *Interaction) error {
				sendContextHelpers(ctx, nil, task.ID(), task.ConversationID())
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			i.End(EndOptions{})
			if len(r.all()) != 12 {
				t.Fatalf("events missing: %v", r.names())
			}
			for _, e := range r.all() {
				got := e.Context.Extra
				if _, present := got["self"]; present {
					t.Fatalf("%s lost app root: %v", e.Event, got)
				}
				if got["keep"] != "x" {
					t.Fatalf("%s lost sibling: %v", e.Event, got)
				}
				if e.Properties["interaction_id"] == i.ID() && got["sessionId"] != i.sessionID {
					t.Fatalf("%s lost cookie session", e.Event)
				}
			}
		})
	}
}

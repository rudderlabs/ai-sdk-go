package rudderstackai

import (
	"context"
	"encoding/json"
	"testing"
)

func sendContextHelpers(ctx context.Context, app map[string]any, id, conversation string) {
	TrackAction(ctx, TrackActionOptions{UserID: "u", InteractionID: id, ConversationID: conversation, ActionType: ActionCopiedResponse, Context: app})
	TrackScore(ctx, TrackScoreOptions{UserID: "u", InteractionID: id, ConversationID: conversation, Score: Score{EvaluationName: "quality", Evaluator: EvaluatorCode, ScoreValue: Ptr(1.0)}, Context: app})
	TrackClassification(ctx, TrackClassificationOptions{UserID: "u", InteractionID: id, ConversationID: conversation, Intent: "other", Outcome: "resolved", Classifier: ClassifierCustom, Context: app})
	TrackLimitReached(ctx, TrackLimitReachedOptions{UserID: "u", InteractionID: id, ConversationID: conversation, LimitType: "quota", Context: app})
}

func TestCutSessionContextHidesCookie(t *testing.T) {
	for _, keepSibling := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "sibling"}[keepSibling], func(t *testing.T) {
			r := setupAI(t, WithServerFeedback(true), WithLLMCallEvents(true))
			app := map[string]any{}
			if keepSibling {
				app["keep"] = "x"
			}
			app["sessionId"] = app
			ctx := WithValues(context.Background(), ContextValues{UserID: "u", Cookies: sdk6945Cookie})
			sendContextHelpers(ctx, app, "i", "c")
			if len(r.all()) != 4 {
				t.Fatalf("standalone events: %v", r.names())
			}
			_, i := StartInteraction(ctx, InteractionOptions{Context: app})
			cyclicAppRecordCall(t, i)
			snap, ok := i.Pause(PauseOptions{})
			if !ok {
				t.Fatal("pause refused")
			}
			if !i.pauseSessionHidden || snap.SessionID != 0 {
				t.Fatalf("pause restored cookie session: hidden=%v session=%d", i.pauseSessionHidden, snap.SessionID)
			}
			if _, present := snap.Context["sessionId"]; present {
				t.Fatal("snapshot retained cut session")
			}
			i.Resume()
			i.End(EndOptions{})
			data, err := json.Marshal(snap)
			if err != nil {
				t.Fatal(err)
			}
			var saved PausedInteraction
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			for _, own := range []map[string]any{nil, app} {
				_, restored := StartInteraction(context.Background(), InteractionOptions{Resume: &saved, Context: own})
				restored.End(EndOptions{})
			}
			nested := map[string]any{"saved": "fill"}
			saved.Context = nested
			err = RunInteraction(context.Background(), InteractionOptions{Resume: &saved, Context: app}, func(ctx context.Context, parent *Interaction) error {
				sendContextHelpers(ctx, nil, parent.ID(), parent.ConversationID())
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range r.all() {
				if _, present := e.Context.Extra["sessionId"]; present {
					t.Fatalf("%s brought back session: %v", e.Event, e.Context.Extra)
				}
				if keepSibling && e.Context.Extra["keep"] != "x" {
					t.Fatalf("%s lost sibling", e.Event)
				}
			}
		})
	}
}

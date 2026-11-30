package rudderstackai

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func sendContextHelpers(ctx context.Context, app map[string]any, id, conversation string) {
	TrackAction(ctx, TrackActionOptions{UserID: "u", InteractionID: id, ConversationID: conversation, ActionType: ActionCopiedResponse, Context: app})
	TrackScore(ctx, TrackScoreOptions{UserID: "u", InteractionID: id, ConversationID: conversation, Score: Score{EvaluationName: "quality", Evaluator: EvaluatorCode, ScoreValue: Ptr(1.0)}, Context: app})
	TrackClassification(ctx, TrackClassificationOptions{UserID: "u", InteractionID: id, ConversationID: conversation, Intent: "other", Outcome: "resolved", Classifier: ClassifierCustom, Context: app})
	TrackLimitReached(ctx, TrackLimitReachedOptions{UserID: "u", InteractionID: id, ConversationID: conversation, LimitType: "quota", Context: app})
}

func TestReview162StoredCutSession(t *testing.T) {
	r := setupAI(t)
	_, original := StartInteraction(context.Background(), InteractionOptions{UserID: "u", NoPromptEvent: true, Cookies: sdk6945Cookie})
	saved, ok := original.Pause(PauseOptions{})
	if !ok {
		t.Fatal("initial pause failed")
	}
	app := map[string]any{"keep": "x"}
	app["sessionId"] = app
	saved.Context = app
	r.reset()
	_, restored := StartInteraction(context.Background(), InteractionOptions{Resume: &saved})
	again, ok := restored.Pause(PauseOptions{})
	if !ok {
		t.Fatal("restored pause failed")
	}
	if len(r.all()) != 1 {
		t.Fatalf("events = %v, want one paused response", r.names())
	}
	if _, present := r.all()[0].Context.Extra["sessionId"]; present || again.SessionID != 0 {
		t.Fatal("cut stored sessionId revived cookie session")
	}
	if !reflect.DeepEqual(again.Context, map[string]any{"keep": "x"}) {
		t.Fatalf("snapshot context = %v", again.Context)
	}
}

func TestStoredSessionContextRestore(t *testing.T) {
	for _, kind := range []string{"cycle", "session_only", "deep", "scalar", "null", "absent"} {
		for _, ownKind := range []string{"none", "sibling", "override"} {
			t.Run(kind+"/"+ownKind, func(t *testing.T) {
				r := setupAI(t, WithLLMCallEvents(true))
				_, original := StartInteraction(context.Background(), InteractionOptions{UserID: "u", NoPromptEvent: true, Cookies: sdk6945Cookie})
				stored, ok := original.Pause(PauseOptions{})
				if !ok || stored.SessionID == 0 {
					t.Fatal("initial pause did not save cookie session")
				}
				cookieSession := stored.SessionID
				app := map[string]any{"keep": "stored"}
				want := map[string]any{"keep": "stored"}
				cut := kind == "cycle" || kind == "session_only"
				switch kind {
				case "cycle":
					app["sessionId"] = app
				case "session_only":
					delete(app, "keep")
					delete(want, "keep")
					app["sessionId"] = app
				case "deep":
					app["sessionId"] = cyclicAppDeepValue()
					want["sessionId"] = cyclicAppExpectedDeep()
				case "scalar":
					app["sessionId"], want["sessionId"] = "stored-session", "stored-session"
				case "null":
					app["sessionId"], want["sessionId"] = nil, nil
				case "absent":
					want["sessionId"] = cookieSession
				}
				stored.Context = app
				var own map[string]any
				if ownKind != "none" {
					own = map[string]any{"keep": "own", "own": true}
					want["keep"], want["own"] = "own", true
					if ownKind == "override" {
						own["sessionId"], want["sessionId"] = "own-session", "own-session"
					}
				}
				r.reset()
				_, restored := StartInteraction(context.Background(), InteractionOptions{Resume: &stored, Context: own, Cookies: sdk6945Cookie})
				// The stored form is detached, while the restoring context remains live.
				app["keep"] = "changed-after-restore"
				if own != nil {
					own["own"], want["own"] = "live", "live"
				}
				for round := range 2 {
					cyclicAppRecordCall(t, restored)
					next, paused := restored.Pause(PauseOptions{})
					if !paused {
						t.Fatalf("round %d: pause refused", round)
					}
					if cut && next.SessionID != 0 {
						t.Fatalf("round %d: snapshot revived cookie session %d", round, next.SessionID)
					}
					wantSnapshot := make(map[string]any)
					for k, v := range want {
						if k != "sessionId" || kind != "absent" || ownKind == "override" {
							wantSnapshot[k] = v
						}
					}
					if len(wantSnapshot) == 0 {
						wantSnapshot = nil
					}
					if !reflect.DeepEqual(next.Context, wantSnapshot) {
						t.Fatalf("round %d: snapshot context = %v, want %v", round, next.Context, wantSnapshot)
					}
					data, err := json.Marshal(next)
					if err != nil {
						t.Fatal(err)
					}
					var saved PausedInteraction
					if err := json.Unmarshal(data, &saved); err != nil {
						t.Fatal(err)
					}
					_, restored = StartInteraction(context.Background(), InteractionOptions{Resume: &saved, Cookies: sdk6945Cookie})
				}
				restored.End(EndOptions{})
				if len(r.all()) != 5 {
					t.Fatalf("events = %v, want two model calls and three responses", r.names())
				}
				for _, event := range r.all() {
					if got := appContextWithoutWrapper(event.Context.Extra); !reflect.DeepEqual(got, want) {
						t.Fatalf("%s context = %v, want %v", event.Event, got, want)
					}
				}
			})
		}
	}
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

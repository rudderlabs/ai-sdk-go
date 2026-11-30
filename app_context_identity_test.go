package rudderstackai

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"testing"
	"time"

	analytics "github.com/rudderlabs/analytics-go/v4"
)

// A value receiver has no identity of its own. Before this PR the capture
// resolver still recognizes its shared containing map/slice and runs it once.
type sharedContextSerializer struct{ calls *int }

func (v sharedContextSerializer) MarshalJSON() ([]byte, error) {
	*v.calls++
	return []byte(fmt.Sprint(*v.calls)), nil
}

type appContextDiscard struct{}

func (appContextDiscard) Enqueue(analytics.Message) error { return nil }
func (appContextDiscard) Close() error                    { return nil }

func legalAppContext(kind string) map[string]any {
	app := map[string]any{}
	if kind == "wide" {
		for n := range 1000 {
			app[fmt.Sprint(n)] = n
		}
	} else {
		var shared any = map[string]any{"v": 1}
		for range 9 {
			shared = map[string]any{"l": shared, "r": shared}
		}
		app["shared"] = shared
	}
	return app
}

func TestLegalAppContextsSent(t *testing.T) {
	for _, kind := range []string{"wide", "shared"} {
		t.Run(kind, func(t *testing.T) {
			r := setupAI(t, WithServerFeedback(true))
			app := legalAppContext(kind)
			TrackAction(context.Background(), TrackActionOptions{UserID: "u", InteractionID: "i", ConversationID: "c", ActionType: ActionCopiedResponse, Context: app})
			if len(r.all()) != 1 {
				t.Fatal("event lost")
			}
			actual, _ := json.Marshal(appContextWithoutWrapper(r.all()[0].Context.Extra))
			want, _ := json.Marshal(app)
			if string(actual) != string(want) {
				t.Fatal("context changed or trimmed")
			}
			wire, _ := json.Marshal(r.all()[0])
			t.Logf("event_bytes=%d context_bytes=%d all keys retained", len(wire), len(actual))
		})
	}
}

func BenchmarkLegalAppContext(b *testing.B) {
	for _, kind := range []string{"wide", "shared"} {
		b.Run(kind, func(b *testing.B) {
			app := legalAppContext(kind)
			if err := Configure(WithAnalytics(appContextDiscard{}), WithServerFeedback(true), WithOnError(func(error, ErrorInfo) {})); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				TrackAction(context.Background(), TrackActionOptions{UserID: "u", InteractionID: "i", ConversationID: "c", ActionType: ActionCopiedResponse, Context: app})
			}
		})
	}
}

func TestAppContextOwnership(t *testing.T) {
	for _, kind := range []string{"empty", "scalar", "nested"} {
		for _, path := range []string{"action", "interaction", "restored"} {
			t.Run(kind+"/"+path, func(t *testing.T) {
				r := setupAI(t, WithServerFeedback(true))
				app := map[string]any{}
				if kind != "empty" {
					app["keep"] = "initial"
					app["sessionId"] = "app-session"
				}
				if kind == "nested" {
					app["nested"] = []any{map[string]any{"v": "initial"}}
				}
				before, _ := json.Marshal(app)
				var snap *PausedInteraction
				if path == "restored" {
					_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Trigger: TriggerSystem, Context: map[string]any{"saved": "fill"}})
					s, ok := i.Pause(PauseOptions{})
					if !ok {
						t.Fatal("pause refused")
					}
					snap = &s
					r.reset()
				}
				if path == "action" {
					TrackAction(context.Background(), TrackActionOptions{UserID: "u", InteractionID: "i", ConversationID: "c", ActionType: ActionCopiedResponse, Context: app, ActionDetails: app})
				} else {
					_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Trigger: TriggerSystem, Context: app, Resume: snap, Cookies: sdk6945Cookie})
					i.End(EndOptions{ExtraProperties: app})
				}
				after, _ := json.Marshal(app)
				if string(before) != string(after) {
					t.Fatalf("app mutated: %s -> %s", before, after)
				}
				event := r.all()[len(r.all())-1]
				wireBefore, _ := json.Marshal(event)
				app["keep"] = "later"
				app["new"] = true
				if kind == "nested" {
					app["nested"].([]any)[0].(map[string]any)["v"] = "later"
				}
				wireAfter, _ := json.Marshal(event)
				if string(wireBefore) != string(wireAfter) {
					t.Fatal("event aliases app map")
				}
				event.Context.Extra["sdk-mutated"] = true
				if _, set := app["sdk-mutated"]; set {
					t.Fatal("context aliases app map")
				}
				t.Log("source unchanged; queued event detached")
			})
		}
	}
}

func TestSharedSpanContextSerializer(t *testing.T) {
	for _, scope := range []string{"interaction", "standalone", "task", "wrapper", "joined", "restored"} {
		for _, container := range []string{"map", "slice", "map_slice"} {
			t.Run(scope+"/"+container, func(t *testing.T) {
				r := setupAI(t, WithEmitSpans(true))
				calls := 0
				serial := sharedContextSerializer{&calls}
				var shared any
				switch container {
				case "map":
					shared = map[string]any{"value": serial}
				case "slice":
					shared = []any{serial}
				case "map_slice":
					shared = []map[string]any{{"value": serial}}
				}
				app := map[string]any{"list": []any{shared, shared}}
				ctx := WithValues(context.Background(), ContextValues{UserID: "u", Context: app})
				var i *Interaction
				switch scope {
				case "interaction", "wrapper", "joined":
					ctx, i = StartInteraction(ctx, InteractionOptions{UserID: "u", Trigger: TriggerSystem})
					if scope == "joined" {
						ctx = JoinInteraction(context.Background(), i.ID(), JoinOptions{})
					}
				case "restored":
					_, original := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Trigger: TriggerSystem, Context: map[string]any{"saved": "fill"}})
					snapshot, ok := original.Pause(PauseOptions{})
					if !ok {
						t.Fatal("pause refused")
					}
					ctx, i = StartInteraction(context.Background(), InteractionOptions{Resume: &snapshot, Context: app})
				}
				var spanCalls int
				start := func(ctx context.Context) {
					var span *Span
					if scope == "wrapper" {
						_, span = beginWrapperSpan(ctx, i, time.Now())
					} else {
						_, span = StartSpan(ctx, SpanOptions{Name: "lookup", Operation: "execute_tool"})
					}
					span.End(nil)
					spanCalls = calls
				}
				if scope == "task" {
					if err := RunTask(ctx, "task", TaskOptions{Flush: Ptr(false)}, func(ctx context.Context, _ *Interaction) error {
						start(ctx)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				} else {
					start(ctx)
				}
				events := r.named("ai_otel_span")
				if len(events) != 1 {
					t.Fatalf("span events=%d", len(events))
				}
				b, err := json.Marshal(events[0].Context.Extra["list"])
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("serializers=%d span_context_list=%s", spanCalls, b)
				var want string
				switch container {
				case "map":
					want = `[{"value":1},{"value":1}]`
				case "slice":
					want = `[[1],[1]]`
				case "map_slice":
					want = `[[{"value":1}],[{"value":1}]]`
				}
				if string(b) != want {
					t.Errorf("shared span context = %s, want %s", b, want)
				}
				got := spanCalls
				if i != nil {
					i.End(EndOptions{})
				}
				if got != 1 {
					t.Errorf("shared context serializer ran %d times, want 1", got)
				}
			})
		}
	}
}

func appContextWithoutWrapper(m map[string]any) map[string]any {
	out := maps.Clone(m)
	delete(out, "wrapperLibrary")
	return out
}

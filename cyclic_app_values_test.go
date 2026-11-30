package rudderstackai

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/rudderlabs/ai-sdk-go/internal/spanmodel"

	analytics "github.com/rudderlabs/analytics-go/v4"
)

type cyclicAppValueCase struct {
	name  string
	key   string
	build func() any
	want  any
}

func cyclicAppSelfMap() any {
	m := map[string]any{}
	m["self"] = m
	return m
}

func cyclicAppDeepValue() any {
	var value any = "leaf"
	for range 100_000 {
		value = map[string]any{"next": value}
	}
	return value
}

func cyclicAppValueCases() []cyclicAppValueCase {
	return []cyclicAppValueCase{
		{name: "MapCycleEdgeDropped", key: "bad", build: cyclicAppSelfMap, want: map[string]any{}},
		{name: "Deep100000CutAt64", key: "bad", build: cyclicAppDeepValue, want: cyclicAppExpectedDeep()},
	}
}

type cyclicAppFlow func(t *testing.T, app map[string]any)

// cyclicAppCheckFlow compares the entire event sequence with the plain-value
// flow. Context entries are checked on every event; properties on their event.
func cyclicAppCheckFlow(t *testing.T, cases []cyclicAppValueCase, flow cyclicAppFlow, event string, values func(analytics.Track) map[string]any, required ...string) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := setupAI(t, WithLLMCallEvents(true), WithTaskStartedEvents(true), WithServerFeedback(true))
			cyclicAppNoPanic(t, func() { flow(t, map[string]any{tc.key: "plain", "keep": "x"}) })
			want := r.names()
			if len(want) == 0 {
				t.Fatal("plain-value baseline sent no events")
			}
			for _, name := range required {
				if !slices.Contains(want, name) {
					t.Fatalf("plain-value baseline missing %s: %v", name, want)
				}
			}
			for _, message := range r.all() {
				if event == "" || message.Event == event {
					plain := values(message)
					if plain[tc.key] != "plain" || plain["keep"] != "x" {
						t.Fatalf("%s: plain-value baseline did not send app keys", message.Event)
					}
				}
			}
			r.reset()
			app := map[string]any{tc.key: tc.build(), "keep": "x"}
			cyclicAppNoPanic(t, func() { flow(t, app) })
			if got := r.names(); !slices.Equal(got, want) {
				t.Errorf("missing or changed events: got %v, want %v", got, want)
			}
			for _, message := range r.all() {
				if event == "" || message.Event == event {
					cyclicAppCheckKept(t, message.Event, values(message), tc.key, tc.want)
				}
			}
		})
	}
}

func cyclicAppNoPanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("SDK call panicked: %v", p)
		}
	}()
	fn()
}

func cyclicAppExpectedDeep() any {
	var value any = map[string]any{}
	for range maxWalkDepth - 2 {
		value = map[string]any{"next": value}
	}
	return value
}

func cyclicAppCheckKept(t *testing.T, where string, values map[string]any, key string, want any) {
	t.Helper()
	if got, present := values[key]; !present || !reflect.DeepEqual(got, want) {
		t.Errorf("%s: key %q did not keep the expected bounded value", where, key)
	}
	if values["keep"] != "x" {
		t.Errorf("%s: missing or changed sibling key keep", where)
	}
}

func cyclicAppContext(message analytics.Track) map[string]any {
	if message.Context == nil {
		return nil
	}
	return message.Context.Extra
}

func cyclicAppProperties(message analytics.Track) map[string]any {
	return map[string]any(message.Properties)
}

func cyclicAppRecordCall(t *testing.T, i *Interaction) {
	t.Helper()
	if !i.RecordCall(LLMCall{Provider: "openai", Model: "gpt-4o", InputTokens: 10, OutputTokens: 5, Integration: IntegrationManual}) {
		t.Fatal("LLM call was rejected")
	}
}

func cyclicAppInteractionFlow(ctx context.Context, t *testing.T, app map[string]any) {
	t.Helper()
	_, i := StartInteraction(ctx, InteractionOptions{UserID: "u", Context: app})
	cyclicAppRecordCall(t, i)
	i.End(EndOptions{})
}

func TestCyclicAppValuesInteractionContext(t *testing.T) {
	cases := cyclicAppValueCases()
	cases = append(cases,
		cyclicAppValueCase{name: "MapThroughAnySlice", key: "bad", want: map[string]any{"list": []any{}}, build: func() any {
			m := map[string]any{}
			m["list"] = []any{m}
			return m
		}},
		cyclicAppValueCase{name: "AnySliceCycle", key: "bad", want: []any{}, build: func() any {
			list := make([]any, 1)
			list[0] = list
			return list
		}},
		cyclicAppValueCase{name: "MapSliceCycle", key: "bad", want: []map[string]any{{}}, build: func() any {
			m := map[string]any{}
			list := []map[string]any{m}
			m["list"] = list
			return list
		}},
		cyclicAppValueCase{name: "NestedMapCycle", key: "app", want: map[string]any{"inner": map[string]any{}, "ok": true}, build: func() any {
			return map[string]any{"inner": cyclicAppSelfMap(), "ok": true}
		}},
	)
	cyclicAppCheckFlow(t, cases, func(t *testing.T, app map[string]any) {
		cyclicAppInteractionFlow(context.Background(), t, app)
	}, "", cyclicAppContext, "ai_user_prompt_created", "ai_llm_response_received", "ai_response_received")
}

func TestCyclicAppValuesTaskContext(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(t *testing.T, app map[string]any) {
		err := RunTask(context.Background(), "job", TaskOptions{Context: app, Flush: Ptr(false)}, func(_ context.Context, i *Interaction) error {
			cyclicAppRecordCall(t, i)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}, "", cyclicAppContext, "ai_task_started", "ai_llm_response_received", "ai_response_received")
}

func TestCyclicAppValuesWithValuesContext(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(t *testing.T, app map[string]any) {
		ctx := WithValues(context.Background(), ContextValues{Context: app})
		cyclicAppInteractionFlow(ctx, t, nil)
	}, "", cyclicAppContext, "ai_user_prompt_created", "ai_llm_response_received", "ai_response_received")
}

func TestCyclicAppValuesScoreContext(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(_ *testing.T, app map[string]any) {
		TrackScore(context.Background(), TrackScoreOptions{
			Score:         Score{EvaluationName: "quality", ScoreLabel: "pass", Evaluator: EvaluatorCode},
			InteractionID: "i", ConversationID: "c", UserID: "u", Context: app,
		})
	}, "", cyclicAppContext, "ai_interaction_scored")
}

func TestCyclicAppValuesClassificationContext(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(_ *testing.T, app map[string]any) {
		TrackClassification(context.Background(), TrackClassificationOptions{
			InteractionID: "i", ConversationID: "c", UserID: "u", Intent: "other", Outcome: "unclear", Classifier: ClassifierCustom, Context: app,
		})
	}, "", cyclicAppContext, "ai_interaction_classified")
}

func TestCyclicAppValuesLimitContext(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(_ *testing.T, app map[string]any) {
		TrackLimitReached(context.Background(), TrackLimitReachedOptions{LimitType: "quota", UserID: "u", Context: app})
	}, "", cyclicAppContext, "ai_limit_reached")
}

func TestCyclicAppValuesActionContext(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(_ *testing.T, app map[string]any) {
		TrackAction(context.Background(), TrackActionOptions{
			ActionType: ActionFeedbackGiven, InteractionID: "i", ConversationID: "c", UserID: "u", Context: app,
		})
	}, "", cyclicAppContext, "ai_user_action")
}

func TestCyclicAppValuesActionDetails(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(_ *testing.T, app map[string]any) {
		TrackAction(context.Background(), TrackActionOptions{
			ActionType: ActionFeedbackGiven, InteractionID: "i", ConversationID: "c", UserID: "u", ActionDetails: app,
		})
	}, "ai_user_action", func(message analytics.Track) map[string]any {
		details, _ := message.Properties["action_details"].(map[string]any)
		return details
	}, "ai_user_action")
}

func TestCyclicAppValuesEndExtraProperties(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(t *testing.T, app map[string]any) {
		_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
		cyclicAppRecordCall(t, i)
		i.End(EndOptions{ExtraProperties: app})
	}, "ai_response_received", cyclicAppProperties, "ai_user_prompt_created", "ai_llm_response_received", "ai_response_received")
}

func TestCyclicAppValuesPauseExtraProperties(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(t *testing.T, app map[string]any) {
		_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
		cyclicAppRecordCall(t, i)
		snapshot, ok := i.Pause(PauseOptions{ExtraProperties: app})
		if !ok {
			t.Fatal("Pause did not return a snapshot")
		}
		if _, err := json.Marshal(snapshot); err != nil {
			t.Fatalf("Pause snapshot cannot be JSON encoded: %v", err)
		}
	}, "ai_response_received", cyclicAppProperties, "ai_user_prompt_created", "ai_llm_response_received", "ai_response_received")
}

func TestCyclicAppValuesPauseContext(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(t *testing.T, app map[string]any) {
		_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Context: app})
		// Pause is the first delivery here, so this repro reaches Pause rather
		// than crashing during RecordCall. Resume then exercises LLM delivery.
		snapshot, ok := i.Pause(PauseOptions{})
		if !ok {
			t.Fatal("Pause did not return a snapshot")
		}
		if app["bad"] == "plain" {
			if snapshot.Context["bad"] != "plain" || snapshot.Context["keep"] != "x" {
				t.Fatal("plain-value Pause snapshot did not preserve app keys")
			}
		} else {
			want := any(map[string]any{})
			if _, deep := app["bad"].(map[string]any)["next"]; deep {
				want = cyclicAppExpectedDeep()
			}
			cyclicAppCheckKept(t, "Pause snapshot context", snapshot.Context, "bad", want)
		}
		if _, err := json.Marshal(snapshot); err != nil {
			t.Fatalf("Pause snapshot cannot be JSON encoded: %v", err)
		}
		i.Resume()
		cyclicAppRecordCall(t, i)
		i.End(EndOptions{})
	}, "", cyclicAppContext, "ai_user_prompt_created", "ai_llm_response_received", "ai_response_received")
}

func TestCyclicAppValuesSharedMapIsNotCycle(t *testing.T) {
	r := setupAI(t, WithLLMCallEvents(true))
	shared := map[string]any{"value": "intact", "list": []any{"a", true}}
	cyclicAppNoPanic(t, func() {
		cyclicAppInteractionFlow(context.Background(), t, map[string]any{"first": shared, "second": shared, "keep": "x"})
	})
	if got := r.names(); !slices.Equal(got, []string{"ai_user_prompt_created", "ai_llm_response_received", "ai_response_received"}) {
		t.Fatalf("missing events: %v", got)
	}
	for _, message := range r.all() {
		values := cyclicAppContext(message)
		for _, key := range []string{"first", "second"} {
			if !reflect.DeepEqual(values[key], shared) {
				t.Errorf("%s: shared map under %s was changed or dropped", message.Event, key)
			}
		}
		if values["keep"] != "x" {
			t.Errorf("%s: missing or changed sibling key keep", message.Event)
		}
	}
}

func TestCyclicAppValuesRestoredContext(t *testing.T) {
	cyclicAppCheckFlow(t, cyclicAppValueCases(), func(t *testing.T, app map[string]any) {
		_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
		snapshot, ok := i.Pause(PauseOptions{})
		if !ok {
			t.Fatal("pause refused")
		}
		snapshot.Context = app
		_, restored := StartInteraction(context.Background(), InteractionOptions{Resume: &snapshot})
		cyclicAppRecordCall(t, restored)
		restored.End(EndOptions{})
	}, "ai_llm_response_received", cyclicAppContext, "ai_llm_response_received", "ai_response_received")
}

func TestCyclicAppValuesMergeSourceRoots(t *testing.T) {
	for _, direction := range []string{"own_to_fill", "fill_to_own"} {
		t.Run(direction, func(t *testing.T) {
			r := setupAI(t, WithLLMCallEvents(true))
			own := map[string]any{"own": "live"}
			fill := map[string]any{"fill": "saved"}
			var want any
			if direction == "own_to_fill" {
				own["cross"] = fill
				want = map[string]any{"fill": "saved"}
			} else {
				fill["cross"] = own
				want = map[string]any{"own": "live"}
			}
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			snapshot, ok := i.Pause(PauseOptions{})
			if !ok {
				t.Fatal("pause refused")
			}
			snapshot.Context = fill
			ctx := WithValues(context.Background(), ContextValues{Context: own})
			_, restored := StartInteraction(ctx, InteractionOptions{Resume: &snapshot})
			cyclicAppRecordCall(t, restored)
			restored.End(EndOptions{})
			for _, event := range r.named("ai_llm_response_received") {
				got := cyclicAppContext(event)
				if !reflect.DeepEqual(got["cross"], want) {
					t.Fatal("cross-root value was dropped")
				}
				if got["own"] != "live" || got["fill"] != "saved" {
					t.Fatal("merge lost source keys")
				}
			}
		})
	}
}

func TestCyclicAppValuesToolRuleProperties(t *testing.T) {
	for _, tc := range cyclicAppValueCases() {
		t.Run(tc.name, func(t *testing.T) {
			app := map[string]any{"bad": tc.build(), "keep": "x"}
			r := setupAI(t, WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "Lookup", Properties: func(map[string]any, any) map[string]any { return app }}}}))
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			i.RecordToolCalls(ToolCall{Name: "lookup", Error: Ptr(false)})
			i.End(EndOptions{})
			events := r.named("Lookup")
			if len(events) != 1 {
				t.Fatalf("declared events = %d", len(events))
			}
			want := tc.want
			if tc.name == "Deep100000CutAt64" {
				want = cyclicAppCaptureExpectedDeep()
			}
			cyclicAppCheckKept(t, "tool rule", cyclicAppProperties(events[0]), "bad", want)
		})
	}
}

func TestCyclicAppValuesSpanAttributes(t *testing.T) {
	for _, tc := range cyclicAppValueCases() {
		t.Run(tc.name, func(t *testing.T) {
			r := setupAI(t, WithEmitSpans(true), WithCaptureContent(true))
			_, span := StartSpan(context.Background(), SpanOptions{Name: "lookup", Operation: "execute_tool", Attributes: map[string]any{"input.bad": tc.build(), "input.keep": "x"}})
			span.End(nil)
			events := r.named(spanmodel.DefaultEventName)
			if len(events) != 1 {
				t.Fatalf("span events = %d", len(events))
			}
			want := tc.want
			if tc.name == "Deep100000CutAt64" {
				want = cyclicAppCaptureExpectedDeep()
			}
			if !reflect.DeepEqual(spanAttributes(events[0].Properties)["input.bad"], want) {
				t.Fatalf("capture walk changed the bounded attribute: got %s, want %s", mustJSON(spanAttributes(events[0].Properties)["input.bad"]), mustJSON(want))
			}
		})
	}
}

type appValueHappySerializer struct{ calls *int }

func (v appValueHappySerializer) MarshalJSON() ([]byte, error) {
	*v.calls++
	return []byte(`{"serialized":"intact"}`), nil
}

func TestCyclicAppValuesHappyPathByteIdentical(t *testing.T) {
	r := setupAI(t, WithServerFeedback(true))
	calls := 0
	shared := map[string]any{"nested": []any{true, 42, nil}}
	app := map[string]any{"first": shared, "second": shared, "bytes": []byte{0, 1, 255}, "date": time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), "serializer": appValueHappySerializer{&calls}, "strings": []string{"a", "b"}, "data": "data:image/png;base64,AAAA", "typed": map[string]int{"v": 1}, "nilMap": map[string]any(nil), "nilArray": []any(nil), "nilMapArray": []map[string]any(nil)}
	baseline := jsonSafeMap(app)
	if calls != 1 {
		t.Fatalf("baseline serializers = %d", calls)
	}
	send := func(ctx, properties map[string]any) {
		emitAI(cfg().analytics, "ai_user_action", "u", "", map[string]any{"interaction_id": "i", "conversation_id": "c", "action_type": string(ActionFeedbackGiven), "action_details": properties}, ctx, IntegrationManual, time.Unix(100, 0))
	}
	send(baseline, baseline)
	before, err := json.Marshal(r.all())
	if err != nil {
		t.Fatal(err)
	}
	r.reset()
	calls = 0
	send(app, jsonSafeMap(appValueMap(app)))
	after, err := json.Marshal(r.all())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("happy-path bytes changed: before %s; after %s", before, after)
	}
	if calls != 2 {
		t.Fatalf("context/properties serializers = %d, want 2", calls)
	}
}

func TestCyclicAppValuesTypedCycleKnownLimit(t *testing.T) {
	type namedMap map[string]any
	value := namedMap{}
	value["self"] = value
	r := setupAI(t)
	cyclicAppInteractionFlow(context.Background(), t, map[string]any{"typed": value, "keep": "x"})
	for _, event := range r.all() {
		if _, exists := cyclicAppContext(event)["typed"]; exists {
			t.Fatal("typed encoding failure should drop the whole key")
		}
		if cyclicAppContext(event)["keep"] != "x" {
			t.Fatal("sibling was dropped")
		}
	}
}

// The capture resolver also counts Go interface layers in its existing depth bound.
func cyclicAppCaptureExpectedDeep() any {
	var value any = map[string]any{}
	for range 30 {
		value = map[string]any{"next": value}
	}
	return value
}

func TestCyclicAppValuesMergedDropsStayDropped(t *testing.T) {
	r := setupAI(t, WithLLMCallEvents(true))
	own := map[string]any{"keep": "x", "bad": cyclicAppDeepValue()}
	own["self"] = own
	fill := map[string]any{"self": "fallback", "saved": "ok"}
	fill["fillSelf"] = fill
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	snapshot, ok := i.Pause(PauseOptions{})
	if !ok {
		t.Fatal("pause refused")
	}
	snapshot.Context = fill
	_, restored := StartInteraction(WithValues(context.Background(), ContextValues{Context: own}), InteractionOptions{Resume: &snapshot})
	cyclicAppRecordCall(t, restored)
	restored.End(EndOptions{})
	events := r.named("ai_llm_response_received")
	if len(events) != 1 {
		t.Fatal("model event lost")
	}
	got := cyclicAppContext(events[0])
	cyclicAppCheckKept(t, "merged context", got, "bad", cyclicAppExpectedDeep())
	if _, exists := got["self"]; exists {
		t.Fatal("a dropped own key fell back to fill")
	}
	if _, exists := got["fillSelf"]; exists {
		t.Fatal("fill self edge survived its source root")
	}
	if got["saved"] != "ok" {
		t.Fatal("fill sibling was lost")
	}
}

func TestCyclicAppValuesCookieRootAndLiveValues(t *testing.T) {
	for _, cookies := range []string{"", sdk6945Cookie} {
		t.Run(cookies, func(t *testing.T) {
			notices := 0
			r := setupAI(t, WithLLMCallEvents(true), WithOnError(func(error, ErrorInfo) { notices++ }))
			nested := map[string]any{"value": "before"}
			app := map[string]any{"nested": nested, "bad": cyclicAppDeepValue(), "keep": "x"}
			app["self"] = app
			_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Context: app, Cookies: cookies})
			nested["value"] = "after"
			cyclicAppRecordCall(t, i)
			snapshot, ok := i.Pause(PauseOptions{})
			if !ok {
				t.Fatal("pause refused")
			}
			for _, event := range r.all() {
				got := cyclicAppContext(event)
				if _, exists := got["self"]; exists {
					t.Fatal("source root self edge survived")
				}
				if got["nested"].(map[string]any)["value"] != "after" {
					t.Fatal("live nested context changed")
				}
				cyclicAppCheckKept(t, "cookie context", got, "bad", cyclicAppExpectedDeep())
			}
			if _, exists := snapshot.Context["self"]; exists {
				t.Fatal("snapshot kept root edge")
			}
			if notices != 0 {
				t.Fatalf("silent drops reported %d errors", notices)
			}
		})
	}
}

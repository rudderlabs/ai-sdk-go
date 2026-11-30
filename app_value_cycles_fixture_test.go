package rudderstackai

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
)

type (
	appValueAncestor struct {
		value  any
		parent *appValueAncestor
	}
	appValueBuildJob struct {
		raw    any
		parent *appValueAncestor
		set    func(any)
	}
)

func appValueFixtureBuild(t *testing.T, raw any) any {
	t.Helper()
	var result any
	named := map[string]any{}
	jobs := []appValueBuildJob{{raw: raw, set: func(v any) { result = v }}}
	for len(jobs) > 0 {
		job := jobs[len(jobs)-1]
		jobs = jobs[:len(jobs)-1]
		switch x := job.raw.(type) {
		case map[string]any:
			if up, ok := x["$up"].(float64); ok {
				ancestor := job.parent
				for n := 1; n < int(up); n++ {
					ancestor = ancestor.parent
				}
				if ancestor == nil {
					t.Fatal("invalid $up")
				}
				job.set(ancestor.value)
				continue
			}
			if name, ok := x["$same"].(string); ok {
				if value, exists := x["value"]; exists {
					jobs = append(jobs, appValueBuildJob{raw: value, parent: job.parent, set: func(v any) { named[name] = v; job.set(v) }})
				} else {
					v, exists := named[name]
					if !exists {
						t.Fatalf("unknown $same %s", name)
					}
					job.set(v)
				}
				continue
			}
			if value, exists := x["$nest"]; exists {
				jobs = append(jobs, appValueBuildJob{raw: value, parent: job.parent, set: func(v any) {
					for range int(x["depth"].(float64)) {
						if keys, ok := x["keys"].([]any); ok {
							m := map[string]any{}
							for _, k := range keys {
								m[k.(string)] = v
							}
							v = m
						} else {
							a := make([]any, int(x["width"].(float64)))
							for n := range a {
								a[n] = v
							}
							v = a
						}
					}
					job.set(v)
				}})
				continue
			}
			out := map[string]any{}
			job.set(out)
			parent := &appValueAncestor{out, job.parent}
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for n := len(keys) - 1; n >= 0; n-- {
				k := keys[n]
				jobs = append(jobs, appValueBuildJob{raw: x[k], parent: parent, set: func(v any) { out[k] = v }})
			}
		case []any:
			out := make([]any, len(x))
			job.set(out)
			parent := &appValueAncestor{out, job.parent}
			for n := len(x) - 1; n >= 0; n-- {
				jobs = append(jobs, appValueBuildJob{raw: x[n], parent: parent, set: func(v any) { out[n] = v }})
			}
		default:
			job.set(x)
		}
	}
	return result
}

func TestAppValueCyclesFixture(t *testing.T) {
	b, err := os.ReadFile("spec/fixtures/app-value-cycles-v0.1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		MaxDepth int      `json:"max_depth"`
		Targets  []string `json:"targets"`
		Cases    []struct {
			Name            string
			Input, Expected any
		} `json:"cases"`
	}
	if err := json.Unmarshal(b, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.MaxDepth != maxWalkDepth {
		t.Fatal("fixture depth disagrees with capture")
	}
	for _, target := range fixture.Targets {
		for _, tc := range fixture.Cases {
			t.Run(target+"/"+tc.Name, func(t *testing.T) {
				r := setupAI(t, WithLLMCallEvents(true))
				input := appValueFixtureBuild(t, tc.Input).(map[string]any)
				expected := appValueFixtureBuild(t, tc.Expected)
				options := InteractionOptions{UserID: "u"}
				if target == "context" {
					options.Context = input
				} else if target != "extra_properties" {
					t.Fatalf("unknown target %s", target)
				}
				_, i := StartInteraction(context.Background(), options)
				cyclicAppRecordCall(t, i)
				pause := PauseOptions{}
				if target == "extra_properties" {
					pause.ExtraProperties = input
				}
				snapshot, ok := i.Pause(pause)
				if !ok {
					t.Fatal("pause refused")
				}
				if target == "context" && !reflect.DeepEqual(pauseSegmentsJSON(t, snapshot.Context), expected) {
					t.Fatal("snapshot context differs")
				}
				stored := sdk6945Stored(t, snapshot, nil)
				_, restored := StartInteraction(context.Background(), InteractionOptions{Resume: &stored})
				end := EndOptions{}
				if target == "extra_properties" {
					end.ExtraProperties = input
				}
				restored.End(end)
				if got := r.names(); !slices.Equal(got, []string{"ai_user_prompt_created", "ai_llm_response_received", "ai_response_received", "ai_response_received"}) {
					t.Fatalf("events = %v", got)
				}
				for _, event := range r.all() {
					if target == "context" {
						if !reflect.DeepEqual(sdk6945Context(t, event), expected) {
							t.Fatalf("%s context differs", event.Event)
						}
					} else if event.Event == "ai_response_received" {
						got := map[string]any{}
						for k := range expected.(map[string]any) {
							v, exists := event.Properties[k]
							if !exists {
								t.Fatalf("missing key %s", k)
							}
							got[k] = v
						}
						for k := range input {
							if _, keep := expected.(map[string]any)[k]; !keep {
								if _, sent := event.Properties[k]; sent {
									t.Fatalf("dropped key %s was sent", k)
								}
							}
						}
						if !reflect.DeepEqual(pauseSegmentsJSON(t, got), expected) {
							t.Fatal("extra properties differ")
						}
					}
				}
			})
		}
	}
}

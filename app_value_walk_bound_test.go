package rudderstackai

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"
)

// appWalkBoundGraph is 30 levels that each reference the next twice: 2^30 places over a leaf.
func appWalkBoundGraph(cyclicLeaf bool) map[string]any {
	leaf := map[string]any{"x": 1}
	if cyclicLeaf {
		leaf["self"] = leaf
	}
	level := leaf
	for range 30 {
		level = map[string]any{"a": level, "b": level}
	}
	return level
}

// One walk of an app map stops at maxWalkNodes values, so a shared graph neither hangs the calls
// nor costs an event. The acyclic leaf leaves every level unchanged, so the walk reuses them.
func TestAppValueWalkBoundsSharedGraph(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cyclic bool
	}{{"CyclicLeaf", true}, {"AcyclicLeaf", false}} {
		t.Run(tc.name, func(t *testing.T) {
			r := setupAI(t, WithLLMCallEvents(true))
			flow := func(app map[string]any) {
				_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Context: app})
				cyclicAppRecordCall(t, i)
				i.End(EndOptions{ExtraProperties: app})
			}
			flow(map[string]any{"keep": "x", "graph": "plain"})
			want := r.names()
			r.reset()

			started := time.Now()
			flow(map[string]any{"keep": "x", "graph": appWalkBoundGraph(tc.cyclic)})
			if d := time.Since(started); d > 5*time.Second*raceSlowdown {
				t.Fatalf("took %v", d)
			}
			if got := r.names(); len(want) == 0 || !slices.Equal(got, want) {
				t.Fatalf("events: got %v, want %v", got, want)
			}
		})
	}
}

// The walk keeps exactly maxWalkNodes values, counting the list itself, reused subtrees at their
// full cost and cut cyclic edges, then leaves the rest out without changing the input.
func TestAppValueMapStopsAtTheBound(t *testing.T) {
	ints := make([]any, maxWalkNodes+10)
	for n := range ints {
		ints[n] = n
	}
	shared := map[string]any{}
	for n := range 10 {
		shared[string(rune('a'+n))] = n
	}
	sharedList := make([]any, maxWalkNodes)
	for n := range sharedList {
		sharedList[n] = shared
	}
	cyclic := map[string]any{}
	cuts := make([]any, maxWalkNodes+1)
	for n := range cuts {
		cuts[n] = cyclic
	}
	cyclic["k"] = append(cuts, "after")

	for _, tc := range []struct {
		name  string
		input map[string]any
		check func(t *testing.T, got []any)
	}{
		{"Flat", map[string]any{"k": ints}, func(t *testing.T, got []any) {
			if len(got) != maxWalkNodes-1 || got[len(got)-1] != maxWalkNodes-2 {
				t.Fatalf("kept %d values", len(got))
			}
		}},
		{"SharedSubtree", map[string]any{"k": sharedList}, func(t *testing.T, got []any) {
			full := (maxWalkNodes - 1) / 11
			if len(got) != full+1 {
				t.Fatalf("kept %d copies, want %d", len(got), full+1)
			}
			for _, c := range got[:full] {
				if reflect.ValueOf(c).Pointer() != reflect.ValueOf(shared).Pointer() {
					t.Fatal("a full copy was not the shared map")
				}
			}
			if last := got[full].(map[string]any); len(last) != (maxWalkNodes-1)%11-1 {
				t.Fatalf("partial copy kept %d entries", len(last))
			}
		}},
		{"CutCyclicEdges", cyclic, func(t *testing.T, got []any) {
			if got == nil || len(got) != 0 {
				t.Fatalf("got %v, want an empty list", got)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(tc.input["k"].([]any))
			out := appValueMap(tc.input)
			tc.check(t, out["k"].([]any))
			if len(tc.input["k"].([]any)) != before {
				t.Fatal("input changed")
			}
		})
	}
	if shared["j"] != 9 || len(shared) != 10 || ints[maxWalkNodes+9] != maxWalkNodes+9 {
		t.Fatal("input changed")
	}
}

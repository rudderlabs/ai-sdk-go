package rudderstackai

import (
	"context"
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

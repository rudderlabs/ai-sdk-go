package rudderstackai

import (
	"reflect"
	"testing"
)

func TestRound1MergeReusesUnaffectedBranches(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithCaptureContent(capture), WithEmitSpans(true))
		unchanged := map[string]any{"safe": []any{"value"}}
		changed := map[string]any{"name": "handler"}
		output := map[string]any{"name": "handler"}
		live := []any{unchanged, output}
		record := recordRuleHandler(changed, nil)
		originalID, _ := ruleIdentity(reflect.ValueOf(changed))
		outputID, _ := ruleIdentity(reflect.ValueOf(output))
		rule := &ruleWalk{handler: record, captured: map[visit]ruleValue{
			outputID: {node: record.nodes[ruleID(originalID)], live: changed},
		}}
		merged, keep, _ := rule.intersect(live, map[string]any{"name": "delivered"})
		if !keep || mustJSON(merged) != `[{"safe":["value"]},{"name":"delivered"}]` {
			t.Fatalf("unexpected merge: %v", merged)
		}
		if reflect.ValueOf(merged.([]any)[0]).Pointer() != reflect.ValueOf(unchanged).Pointer() {
			t.Fatal("merge rebuilt an unaffected branch")
		}
	})
}

package rudderstackai

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// ruleDeletionProperties reports one lookup call and returns its declared event's properties.
func ruleDeletionProperties(t *testing.T, spans bool, args map[string]any, properties func(args map[string]any, result any) map[string]any) map[string]any {
	t.Helper()
	rule := ToolEventRule{Event: "looked_up", Properties: properties}
	rec := setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args, Result: "ok", Error: Ptr(false)})
	i.End(EndOptions{})
	props := rec.props(t, "looked_up")
	if all := mustJSON(rec.all()); strings.Contains(all, "PRIVATE_CANARY") {
		t.Errorf("an emitted event holds PRIVATE_CANARY: %s", all)
	}
	return props
}

func eachSpans(t *testing.T, run func(t *testing.T, spans bool)) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) { run(t, spans) })
	}
}

type deletionDoc struct {
	fields map[string]any
	calls  int
}

func (d *deletionDoc) MarshalJSON() ([]byte, error) {
	d.calls++
	return json.Marshal(d.fields)
}

type deletionTextKey struct {
	name  string
	calls *int
}

func (k deletionTextKey) MarshalText() ([]byte, error) {
	*k.calls++
	return []byte(k.name), nil
}

// A9: a deletion inside serializer output or a map whose keys MarshalText names is not seen, and
// no app code runs again to look for one.
func TestToolRuleDeletionsBehindAppCodeAreNotSeen(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		keyCalls := 0
		gone := deletionTextKey{"gone", &keyCalls}
		doc := &deletionDoc{fields: map[string]any{"keep": "a", "gone": "b"}}
		keyed := map[deletionTextKey]any{{"keep", &keyCalls}: "a", gone: "b"}
		plain := map[string]any{"keep": "a", "gone": "b"}
		reported := 0
		props := ruleDeletionProperties(t, spans, map[string]any{"doc": doc, "keyed": keyed, "plain": plain}, func(args map[string]any, _ any) map[string]any {
			reported = keyCalls
			delete(doc.fields, "gone")
			delete(keyed, gone)
			delete(plain, "gone")
			return map[string]any{"sent": args}
		})
		if got, want := mustJSON(props["sent"]), `{"doc":{"gone":"b","keep":"a"},"keyed":{"gone":"b","keep":"a"},"plain":{"keep":"a"}}`; got != want {
			t.Errorf("sent = %s, want %s", got, want)
		}
		if doc.calls != 1 || keyCalls != reported {
			t.Errorf("MarshalJSON calls = %d, MarshalText calls = %d (report: %d); want no call after the report", doc.calls, keyCalls, reported)
		}
	})
}

// B3: a marker the rule adds where the report held bytes brings no payload with it.
func TestToolRuleByteMarkerReplacedByString(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		part := map[string]any{"mime_type": []byte("image/png"), "data": "ordinary"}
		props := ruleDeletionProperties(t, spans, map[string]any{"part": part}, func(map[string]any, any) map[string]any {
			part["mime_type"], part["data"] = "image/png", "PRIVATE_CANARY"
			return map[string]any{"part": part}
		})
		if got, want := mustJSON(props["part"]), `{"data":"ordinary"}`; got != want {
			t.Errorf("part = %s, want %s", got, want)
		}
	})
}

type deletionValueReceiver struct {
	payload any
	calls   *int
	output  string
}

func (v deletionValueReceiver) MarshalJSON() ([]byte, error) {
	*v.calls++
	if v.output != "" {
		return []byte(v.output), nil
	}
	return json.Marshal(fmt.Sprintf("value-%d", *v.calls))
}

// C1, C2: an unchanged container keeps the one output of each by-value serializer it holds,
// whatever the receiver holds.
func TestToolRuleKeepsByValueSerializerOutput(t *testing.T) {
	for name, payload := range map[string]any{"plain": nil, "nan": math.NaN(), "func": func() {}} {
		for _, shape := range []string{"map", "slice", "struct"} {
			t.Run(name+"/"+shape, func(t *testing.T) {
				eachSpans(t, func(t *testing.T, spans bool) {
					calls := 0
					item := deletionValueReceiver{payload: payload, calls: &calls}
					var container any
					var want string
					switch shape {
					case "map":
						container, want = map[string]any{"a": item}, `{"a":"value-1"}`
					case "slice":
						container, want = []any{item}, `["value-1"]`
					case "struct":
						container, want = &struct{ A deletionValueReceiver }{item}, `{"A":"value-1"}`
					}
					props := ruleDeletionProperties(t, spans, map[string]any{"value": container}, func(args map[string]any, _ any) map[string]any {
						return map[string]any{"sent": args}
					})
					if got := mustJSON(props["sent"]); got != `{"value":`+want+`}` || calls != 1 {
						t.Errorf("sent = %s, calls = %d; want %s from one call", got, calls, want)
					}
				})
			})
		}
	}
}

// C3: a by-value serializer whose output is filtered leaves its field out, not null.
func TestToolRuleKeepsFilteredSerializerOutputOut(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		calls := 0
		args := map[string]any{
			"buffer": deletionValueReceiver{calls: &calls, output: `{"type":"Buffer","data":[1]}`},
			"null":   deletionValueReceiver{calls: &calls, output: `null`},
		}
		props := ruleDeletionProperties(t, spans, args, func(args map[string]any, _ any) map[string]any {
			return map[string]any{"sent": args}
		})
		if got := mustJSON(props["sent"]); got != `{"null":null}` || calls != 2 {
			t.Errorf("sent = %s, calls = %d; want the buffer left out and one call each", got, calls)
		}
	})
}

// C4: raw JSON whose buffer the rule reuses keeps its report-time value.
func TestToolRuleKeepsReportedRawMessage(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		raw := json.RawMessage(`{"value":"before"}`)
		props := ruleDeletionProperties(t, spans, map[string]any{"nested": map[string]any{"raw": raw}}, func(args map[string]any, _ any) map[string]any {
			copy(raw, `{"value":"after!"}`)
			return map[string]any{"sent": args}
		})
		if got, want := mustJSON(props["sent"]), `{"nested":{"raw":{"value":"before"}}}`; got != want {
			t.Errorf("sent = %s, want %s", got, want)
		}
	})
}

type deletionZeroProbe struct{ calls *int }

func (p deletionZeroProbe) IsZero() bool {
	*p.calls++
	return false
}

// C5: returning a reported struct runs its IsZero no more often than returning nothing of it.
func TestToolRuleReturnedStructRunsNoIsZero(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		count := func(returned bool) int {
			calls := 0
			value := &struct {
				Probe  deletionZeroProbe `json:"probe,omitzero"`
				Nested map[string]any    `json:"nested"`
			}{deletionZeroProbe{&calls}, map[string]any{"keep": true, "gone": true}}
			props := ruleDeletionProperties(t, spans, map[string]any{"value": value}, func(args map[string]any, _ any) map[string]any {
				if !returned {
					return map[string]any{"sent": "constant"}
				}
				delete(value.Nested, "gone")
				return map[string]any{"sent": args}
			})
			if got, want := mustJSON(props["sent"]), `{"value":{"nested":{"keep":true},"probe":{}}}`; returned && got != want {
				t.Errorf("sent = %s, want %s", got, want)
			}
			return calls
		}
		if without, with := count(false), count(true); with != without || with == 0 {
			t.Errorf("IsZero calls = %d when the rule returns the struct, %d when it does not", with, without)
		}
	})
}

type deletionCountedJSON struct {
	value string
	calls int
}

func (v *deletionCountedJSON) MarshalJSON() ([]byte, error) {
	v.calls++
	return []byte(v.value), nil
}

// D2: with capture off, a call no rule matches runs no serializer, before or after it is named.
func TestCaptureOffUnmatchedToolRunsNoSerializer(t *testing.T) {
	setupAI(t, WithCaptureContent(false), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"other": {Event: "other_event"}}}))
	argument, result := &deletionCountedJSON{value: `"arg"`}, &deletionCountedJSON{value: `"result"`}
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	i.RecordToolCalls(ToolCall{ID: "tool", Args: map[string]any{"v": argument}})
	i.RecordToolResult("tool", ToolResult{Result: result, Error: Ptr(false)})
	if argument.calls != 0 || result.calls != 0 {
		t.Errorf("MarshalJSON calls before the name: args=%d result=%d, want none", argument.calls, result.calls)
	}
	i.RecordToolCalls(ToolCall{ID: "tool", Name: "lookup"})
	i.End(EndOptions{})
	if argument.calls != 0 || result.calls != 0 {
		t.Errorf("MarshalJSON calls: args=%d result=%d, want none", argument.calls, result.calls)
	}
}

// D8: a reported container holding native bytes is reused, so the bytes are not copied again.
func TestToolRulePropertyDoesNotCopyReportedBytes(t *testing.T) {
	setupAI(t)
	args := map[string]any{"blob": make([]byte, 32<<20), "k": "v", "gone": true}
	report := captureValueFields(map[string]any{"args": args})
	delete(args, "gone")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out, _ := capturePropertiesWithOmissions(map[string]any{"args": args}, captureSeed{memo: report.memo, layouts: report.layouts})
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 16<<20 || mustJSON(out["args"]) != `{"k":"v"}` {
		t.Errorf("allocated %d bytes, args = %s", allocated, mustJSON(out["args"]))
	}
}

// E1: a deletion at the root of a graph that shares one child per level costs linear work.
func TestToolRuleDeletionInSharedGraphIsLinear(t *testing.T) {
	const levels = 20
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithEmitSpans(spans))
		var child any = map[string]any{"leaf": true}
		for range levels {
			child = map[string]any{"a": child, "b": child}
		}
		root := child.(map[string]any)
		root["_gone"] = "x" // sorts first: the budgeted copy reaches it before the graph spends the budget
		report := captureValueFields(map[string]any{"args": root})
		delete(root, "_gone")
		got, _ := capturePropertiesWithOmissions(map[string]any{"sent": root}, captureSeed{memo: report.memo, layouts: report.layouts})
		if sent, _ := got["sent"].(map[string]any); sent == nil || sent["_gone"] != nil {
			t.Errorf("the deleted root key was sent: %.80s", mustJSON(got["sent"]))
		}
		key, _ := serializerIdentity(reflect.ValueOf(root))
		if _, kept := report.memo[key].(map[string]any)["_gone"]; !kept {
			t.Error("the report's own copy lost the key")
		}
		// One read per level and the leaf, not one per path.
		pass := &deletions{w: &walk{}, done: map[prunedPair]any{}}
		if _, changed := pass.prune(report.memo[key], reflect.ValueOf(root), 0); !changed || len(pass.done) != levels+1 {
			t.Errorf("changed = %t after %d reads, want %d", changed, len(pass.done), levels+1)
		}
	})
}

// A deletion is seen in a map of any key kind the SDK names without app code.
func TestToolRuleDeletionInMapsOfOtherKeyKinds(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		numbered := map[int]any{1: "a", 2: "b"}
		loose := map[any]any{"keep": "a", "gone": "b", 7: "c"}
		props := ruleDeletionProperties(t, spans, map[string]any{"numbered": numbered, "loose": loose}, func(args map[string]any, _ any) map[string]any {
			delete(numbered, 2)
			delete(loose, "gone")
			delete(loose, 7)
			return map[string]any{"sent": args}
		})
		want := `{"numbered":{"1":"a"}}` // without spans a map keyed by an interface is left out whole
		if spans {
			want = `{"loose":{"keep":"a"},"numbered":{"1":"a"}}`
		}
		if got := mustJSON(props["sent"]); got != want {
			t.Errorf("sent = %s, want %s", got, want)
		}
	})
}

// E6: a property that reuses a reported map still counts what the report left out of it after
// the rule deleted a key, so a later property stays out as on main.
func TestToolRuleDeletionKeepsLeftOutCount(t *testing.T) {
	smallBudget(t)
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithEmitSpans(spans))
		self := map[string]any{"_gone": "x"} // sorts first: the copy reaches it within the budget
		for n := range maxWalkNodes {
			self[fmt.Sprintf("a%06d", n)] = self
		}
		report := captureValueFields(map[string]any{"args": map[string]any{"a": self}, "result": nil})
		delete(self, "_gone")
		got, _ := capturePropertiesWithOmissions(map[string]any{"a": self, "z": "SENTINEL"}, captureSeed{memo: report.memo, layouts: report.layouts})
		if _, kept := got["z"]; kept {
			t.Error("z kept after the self-references the report left out")
		}
		if a, _ := got["a"].(map[string]any); a["_gone"] != nil {
			t.Errorf("a = %s, want the deleted key left out", mustJSON(a))
		}
	})
}

// A reported data: URI part gains its mime_type in the report's copy: an unchanged part keeps it.
func TestToolRuleKeepsMimeTypeOfInlinedURI(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		part := map[string]any{"type": "uri", "uri": "data:image/png;base64,PRIVATE_CANARY"}
		props := ruleDeletionProperties(t, spans, map[string]any{"part": part}, func(map[string]any, any) map[string]any {
			return map[string]any{"part": part}
		})
		want := `{"type":"uri","uri":"data:image/png"}`
		if spans {
			want = `{"mime_type":"image/png","type":"blob"}`
		}
		if got := mustJSON(props["part"]); got != want {
			t.Errorf("part = %s, want %s", got, want)
		}
	})
}

// The deletion pass costs what the copy holds, not what the rule grew the live map to.
func TestToolRuleDeletionScansOnlyTheCopy(t *testing.T) {
	smallBudget(t)
	setupAI(t)
	named, numbered := map[string]any{"keep": "a", "gone": "b"}, map[int]any{1: "a", 2: "b"}
	report := captureValueFields(map[string]any{"args": map[string]any{"named": named, "numbered": numbered}})
	delete(named, "gone")
	delete(numbered, 2)
	for n := range 200_000 {
		named[fmt.Sprintf("k%d", n)], numbered[n+10] = n, n
	}
	pass := &deletions{w: &walk{}, done: map[prunedPair]any{}}
	copyOf := func(live any) any {
		key, _ := serializerIdentity(reflect.ValueOf(live))
		return report.memo[key]
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	pruned, _ := pass.prune(copyOf(named), reflect.ValueOf(named), 0)
	// A map whose keys are not strings is scanned whole to name them: past the budget the pass fails.
	kept, changed := pass.prune(copyOf(numbered), reflect.ValueOf(numbered), 0)
	if !pass.failed {
		t.Error("the pass ran out of budget without failing, so the property would be sent")
	}
	runtime.ReadMemStats(&after)
	if got := mustJSON(pruned); got != `{"keep":"a"}` {
		t.Errorf("named = %s, want the deleted key left out", got)
	}
	if got := mustJSON(kept); changed || got != `{"1":"a","2":"b"}` {
		t.Errorf("numbered = %s (changed = %t), want its copy as captured", got, changed)
	}
	if mallocs := after.Mallocs - before.Mallocs; mallocs > 1000 {
		t.Errorf("%d allocations for two 2-key copies", mallocs)
	}
}

// Many keys added on the way out cost one lookup each.
func TestToolRuleDeletionKeepsManyAddedKeys(t *testing.T) {
	const keys = 60_000
	delivered := make(map[string]any, keys)
	for n := range keys {
		delivered[fmt.Sprintf("added%d", n)] = n
	}
	handler := map[string]any{}
	w := &walk{memo: map[visit]any{}, pairing: true}
	w.seed(reflect.ValueOf(handler), delivered, 0)
	pass := &deletions{w: &walk{}, added: w.added, done: map[prunedPair]any{}}
	start := time.Now()
	if _, changed := pass.prune(delivered, reflect.ValueOf(handler), 0); changed {
		t.Error("a key added on the way out was dropped")
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("%d added keys took %s", keys, took)
	}
}

// A deletion the budget kept the pass from checking is never sent: the property is left out.
func TestToolRuleDeletionPastTheBudgetLeavesThePropertyOut(t *testing.T) {
	smallBudget(t)
	setupAI(t)
	numbered := map[int]any{1: "a", 2: "PRIVATE_CANARY"}
	report := captureValueFields(map[string]any{"args": map[string]any{"numbered": numbered}})
	delete(numbered, 2)
	for n := range 2_000 {
		numbered[n+10] = n
	}
	props, omitted := capturePropertiesWithOmissions(map[string]any{"numbered": numbered}, captureSeed{memo: report.memo, layouts: report.layouts})
	if _, sent := props["numbered"]; sent && !omitted["numbered"] {
		t.Fatalf("property sent past the budget: %s", mustJSON(props["numbered"]))
	}
}

func TestToolRuleDeletionBudgetsSharedCopyEntries(t *testing.T) {
	smallBudget(t)
	wide := make(map[string]any, 1_000)
	for index := range 1_000 {
		wide[fmt.Sprint(index)] = true
	}
	copied, live := make([]any, 1_000), make([]any, 1_000)
	for index := range copied {
		copied[index], live[index] = wide, map[string]any{}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	pass := &deletions{w: &walk{}, done: map[prunedPair]any{}}
	pass.prune(copied, reflect.ValueOf(live), 0)
	runtime.ReadMemStats(&after)
	if allocs := after.TotalAlloc - before.TotalAlloc; !pass.failed || allocs > 1<<20 {
		t.Errorf("failed = %t, allocated %d bytes; want the pass to stop at the budget", pass.failed, allocs)
	}
}

func TestToolRuleDeletionBudgetOmitsOnlyFailedProperty(t *testing.T) {
	smallBudget(t)
	setupAI(t)
	numbered := map[int]any{1: "a", 2: "PRIVATE_CANARY"}
	report := captureValueFields(map[string]any{"args": numbered})
	delete(numbered, 2)
	for index := range 2_000 {
		numbered[index+10] = index
	}
	props, omitted := capturePropertiesWithOmissions(map[string]any{"numbered": numbered, "z": map[string]any{"keep": true}},
		captureSeed{memo: report.memo, layouts: report.layouts})
	if !omitted["numbered"] || omitted["z"] || mustJSON(props["z"]) != `{"keep":true}` {
		t.Errorf("omitted = %v, z = %v; want only numbered omitted", omitted, props["z"])
	}
}

func TestToolRulePassesDoNotRescanLiveMap(t *testing.T) {
	const entries = 2_000
	live, copied := make(map[int]any, entries), make(map[string]any, entries)
	for index := range entries {
		live[index+100], copied[fmt.Sprint(index+100)] = true, true
	}
	for name, run := range map[string]func(){
		"pairing": func() {
			walk := &walk{memo: map[visit]any{}, pairing: true}
			walk.seed(reflect.ValueOf(live), copied, 0)
		},
		"deletions": func() {
			pass := &deletions{w: &walk{}, done: map[prunedPair]any{}}
			pass.prune(copied, reflect.ValueOf(live), 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			baseline := testing.AllocsPerRun(3, run)
			delete(live, 100)
			withMissingKey := testing.AllocsPerRun(3, run)
			live[100] = true
			if extra := withMissingKey - baseline; extra > entries/2 {
				t.Errorf("%.0f extra allocations for one missing key, want one scan", extra)
			}
		})
	}
}

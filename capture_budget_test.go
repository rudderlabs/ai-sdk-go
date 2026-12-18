package rudderstackai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rudderlabs/ai-sdk-go/internal/mcpbridge"
)

// smallBudget lowers the budget for one test, so values past it stay cheap under the race
// detector; the shared fixture and the bounds tests keep the real one.
func smallBudget(t *testing.T) {
	nodes, whole := maxWalkNodes, maxWholeValues
	maxWalkNodes, maxWholeValues = 1000, 64*1000
	t.Cleanup(func() { maxWalkNodes, maxWholeValues = nodes, whole })
}

func nodeCount(v any) int {
	switch x := v.(type) {
	case map[string]any:
		n := 1
		for _, e := range x {
			n += nodeCount(e)
		}
		return n
	case []any:
		n := 1
		for _, e := range x {
			n += nodeCount(e)
		}
		return n
	}
	return 1
}

// bounded fails when f takes long or allocates a lot; the caps are loose, only a runaway trips them.
func bounded(t *testing.T, f func()) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	f()
	runtime.ReadMemStats(&after)
	if d := time.Since(started); d > 20*time.Second*raceSlowdown {
		t.Fatalf("took %v", d)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 1<<30 {
		t.Fatalf("allocated %d MiB", alloc>>20)
	}
}

func sharedMaps(depth int) any {
	var v any = map[string]any{"leaf": "v"}
	for range depth {
		v = map[string]any{"a": v, "b": v}
	}
	return v
}

func sharedArrays(depth int) any {
	var v any = []any{"v"}
	for range depth {
		v = []any{v, v}
	}
	return v
}

func filler(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = "v"
	}
	return out
}

var budgetFixture = func() (f struct {
	MaxNodes int `json:"max_nodes"`
	Cases    []struct {
		Name           string `json:"name"`
		Input          any    `json:"input"`
		Expected       any    `json:"expected"`
		ExpectedNodes  int    `json:"expected_nodes"`
		ExpectedSHA256 string `json:"expected_sha256"`
	} `json:"cases"`
	SizeCases []struct {
		Name            string `json:"name"`
		Input           any    `json:"input"`
		ResultSizeBytes int    `json:"result_size_bytes"`
	} `json:"result_size_cases"`
}) {
	b, err := os.ReadFile("spec/fixtures/capture-budget-v0.1.json")
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err != nil {
		panic(err)
	}
	return f
}()

// buildBudget makes the fixture's descriptors: $repeat and $nest refer to one built value from many places.
func buildBudget(v any) any {
	count := func(n any) int { return int(n.(float64)) }
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for n, e := range x {
			out[n] = buildBudget(e)
		}
		return out
	case map[string]any:
		if r, ok := x["$repeat"]; ok {
			one := buildBudget(r)
			out := make([]any, count(x["times"]))
			for n := range out {
				out[n] = one
			}
			return out
		}
		if r, ok := x["$nest"]; ok {
			cur := buildBudget(r)
			for range count(x["depth"]) {
				if keys, ok := x["keys"].([]any); ok {
					m := map[string]any{}
					for _, k := range keys {
						m[k.(string)] = cur
					}
					cur = m
				} else {
					list := make([]any, count(x["width"]))
					for n := range list {
						list[n] = cur
					}
					cur = list
				}
			}
			return cur
		}
		out := map[string]any{}
		for k, e := range x {
			out[k] = buildBudget(e)
		}
		return out
	}
	return v
}

func TestCaptureBudgetFixture(t *testing.T) {
	if budgetFixture.MaxNodes != maxWalkNodes {
		t.Fatalf("fixture max_nodes=%d, constant=%d", budgetFixture.MaxNodes, maxWalkNodes)
	}
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for _, c := range budgetFixture.Cases {
			t.Run(fmt.Sprintf("%s/spans=%t", c.Name, spans), func(t *testing.T) {
				var got any
				bounded(t, func() { got = captureContent(buildBudget(c.Input)) })
				if c.Expected != nil {
					if want := buildBudget(c.Expected); !reflect.DeepEqual(got, want) {
						t.Fatalf("captured %d values, want %d", nodeCount(got), nodeCount(want))
					}
					return
				}
				if n := nodeCount(got); n != c.ExpectedNodes {
					t.Fatalf("nodes=%d, want %d", n, c.ExpectedNodes)
				}
				b, err := json.Marshal(got) // encoding/json sorts object keys
				if err != nil {
					t.Fatal(err)
				}
				if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != c.ExpectedSHA256 {
					t.Fatalf("sha256=%x", sum)
				}
			})
		}
	}
}

// toolResultSize records result as a plain tool result and returns the emitted result_size_bytes.
func toolResultSize(t *testing.T, capture bool, result any) any {
	t.Helper()
	rule := EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up", When: func(map[string]any, any) bool { return true }}}}
	r := setupAI(t, WithCaptureContent(capture), WithEventRules(rule))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: result, Error: Ptr(false)})
	i.End(EndOptions{})
	return r.props(t, "looked_up")["result_size_bytes"]
}

func TestResultSizeFixture(t *testing.T) {
	for _, c := range budgetFixture.SizeCases {
		for _, capture := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/capture=%t", c.Name, capture), func(t *testing.T) {
				if got := toolResultSize(t, capture, buildBudget(c.Input)); got != c.ResultSizeBytes {
					t.Fatalf("result_size_bytes=%v, want %d", got, c.ResultSizeBytes)
				}
			})
		}
	}
}

// A 40-deep graph of shared references is 2^40 values as JSON: every path finishes within bounds.
func TestSharedGraphsFinishWithinBounds(t *testing.T) {
	for _, spans := range []bool{false, true} {
		for name, graph := range map[string]any{"maps": sharedMaps(40), "arrays": sharedArrays(40)} {
			t.Run(fmt.Sprintf("%s/spans=%t", name, spans), func(t *testing.T) {
				rule := EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up",
					Properties: func(args map[string]any, result any) map[string]any { return map[string]any{"result": result} }}}}
				r := setupAI(t, WithEmitSpans(spans), WithLLMCallEvents(true), WithCaptureContent(true), WithEventRules(rule))
				bounded(t, func() {
					// Within the budget, less the few values the depth cap leaves out, counted once.
					near := func(n int) bool { return n <= maxWalkNodes && n > maxWalkNodes-10 }
					if n := nodeCount(captureContent(graph)); !near(n) {
						t.Errorf("captureContent kept %d values", n)
					}
					if n := nodeCount(captureAttributes(map[string]any{"a": graph})["a"]); !near(n) {
						t.Errorf("span attribute kept %d values", n)
					}
					if n := nodeCount(captureContent(map[string]any{"a": graph})); !near(n) {
						t.Errorf("span context kept %d values", n)
					}
					// The app context itself reaches product events through jsonSafe, as before: not captured content.
					_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					i.RecordCall(LLMCall{Provider: "openai", Model: "m", OutputToolCalls: []GenAIToolCall{{Name: "lookup", Arguments: graph}}})
					i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"g": graph}, Result: graph, Error: Ptr(false)})
					i.End(EndOptions{})
				})
				p := r.props(t, "looked_up")
				// Exact sizes are compared with main's encoding in TestNonContentFieldsMatchMain.
				if n, _ := p["result_size_bytes"].(int); n <= 0 {
					t.Errorf("result_size_bytes=%v", p["result_size_bytes"])
				}
				if n := nodeCount(p["result"]); n > maxWalkNodes {
					t.Errorf("rule property kept %d values", n)
				}
			})
		}
	}
}

func TestEachFieldHasItsOwnBudget(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	part := maxWalkNodes * 7 / 10
	big := filler(part)
	got := captureFields(map[string]any{"a": big, "b": big})
	for _, k := range []string{"a", "b"} {
		if n := len(got[k].([]any)); n != part {
			t.Fatalf("%s kept %d", k, n)
		}
	}
	r := captureValueFields(map[string]any{"args": big, "result": big})
	for _, k := range []string{"args", "result"} {
		if n := len(r.value.(map[string]any)[k].([]any)); n != part {
			t.Fatalf("%s kept %d", k, n)
		}
	}
	if n := nodeCount(captureValue(map[string]any{"a": big, "b": big}).value); n != maxWalkNodes {
		t.Fatalf("one captured value kept %d", n)
	}
	attrs := captureAttributes(map[string]any{"a": big, "b": big})
	if len(attrs["a"].([]any))+len(attrs["b"].([]any)) != 2*part {
		t.Fatal("span attributes share a budget")
	}
	props, _ := capturePropertiesWithOmissions(map[string]any{"a": big, "b": big})
	if n := nodeCount(props); n != maxWalkNodes {
		t.Fatalf("custom properties kept %d values", n)
	}
}

type countingMarshaler struct{ calls *int }

func (c *countingMarshaler) MarshalJSON() ([]byte, error) {
	*c.calls++
	return []byte(`{"n":1}`), nil
}

// A value one captured value's budget cut is captured again by another, and its serializer is not run again.
func TestCutValueIsCapturedAgainByTheNextField(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	calls := 0
	shared := map[string]any{"a": &countingMarshaler{&calls}, "b": 7}
	first := append(filler(maxWalkNodes-3), shared)
	got := captureFields(map[string]any{"first": first, "second": shared})
	want := map[string]any{"a": map[string]any{"n": json.Number("1")}, "b": 7}
	if !reflect.DeepEqual(got["second"], want) {
		t.Fatalf("second=%v", got["second"])
	}
	if calls != 1 {
		t.Fatalf("serializer ran %d times", calls)
	}
	// The first field's budget ends inside the serializer's output.
	if kept := got["first"].([]any); len(kept) != maxWalkNodes-2 || !reflect.DeepEqual(kept[len(kept)-1], map[string]any{"a": map[string]any{}}) {
		t.Fatalf("first kept %d, last %v", len(kept), kept[len(kept)-1])
	}
}

// A rule property reusing a tool result the result's own budget cut is captured within its own budget.
func TestRulePropertyDoesNotReuseACutResult(t *testing.T) {
	smallBudget(t)
	var seen any
	rule := EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up",
		Properties: func(_ map[string]any, result any) map[string]any {
			seen = result.(map[string]any)["z"]
			return map[string]any{"z": seen}
		}}}}
	r := setupAI(t, WithEmitSpans(true), WithCaptureContent(true), WithEventRules(rule))
	z := map[string]any{"items": filler(10)}
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: map[string]any{"a": filler(maxWalkNodes), "z": z}, Error: Ptr(false)})
	i.End(EndOptions{})
	if got := r.props(t, "looked_up")["z"]; !reflect.DeepEqual(got, map[string]any{"items": filler(10)}) {
		t.Fatalf("z=%v", got)
	}
}

func TestEntriesWithDroppedKeysCount(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	m := map[any]any{"keep": 1}
	for n := range maxWalkNodes {
		m[[1]int{n}] = n // an unsupported key: dropped, yet counted
	}
	if got := captureContent(m).(map[string]any); len(got) != 0 {
		t.Fatalf("kept %v", got)
	}
}

func TestCustomPropertiesCountEntriesTheCaptureLeavesOut(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	props := map[string]any{"z": 1}
	for i := range maxWalkNodes - 1 {
		props[fmt.Sprintf("a%06d", i)] = func() {}
	}
	captured, _ := capturePropertiesWithOmissions(props)
	if _, kept := captured["z"]; kept {
		t.Fatal("a scalar survived after functions spent the whole budget")
	}
	exact := map[string]any{"v": filler(maxWalkNodes - 2)} // the map, its key and 99,998 strings
	if got, _ := capturePropertiesWithOmissions(exact); len(got["v"].([]any)) != maxWalkNodes-2 {
		t.Fatalf("kept %d", len(got["v"].([]any)))
	}
}

type orderedFields struct {
	Zed   []any `json:"zed"`
	Alpha string
}

// Struct fields count in declaration order, as encoding/json writes them; map keys in sorted order.
func TestStructFieldsCountInDeclarationOrder(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	got := captureContent(orderedFields{Zed: filler(maxWalkNodes), Alpha: "a"}).(map[string]any)
	if _, kept := got["Alpha"]; kept || len(got["zed"].([]any)) != maxWalkNodes-2 {
		t.Fatalf("kept Alpha=%v, zed=%d", got["Alpha"], len(got["zed"].([]any)))
	}
	got = captureContent(map[string]any{"zed": filler(maxWalkNodes), "Alpha": "a"}).(map[string]any)
	if got["Alpha"] != "a" {
		t.Fatalf("map: %v", got["Alpha"])
	}
	got = captureValue(&orderedFields{Zed: filler(maxWalkNodes), Alpha: "a"}).value.(map[string]any)
	if _, kept := got["Alpha"]; kept {
		t.Fatal("a resolved struct lost its field order")
	}
}

type mediaStruct struct {
	Base64  string `json:"base64"`
	Padding []any  `json:"padding"`
	Type    any    `json:"type"`
}

type markerAfterType struct {
	Base64   string `json:"base64"`
	Padding  []any  `json:"padding"`
	Type     string `json:"type"`
	MimeType string `json:"mime_type"`
}

type bufferShaped struct {
	Data []int  `json:"data"`
	Type string `json:"type"`
}

type marshaledType struct{}

func (marshaledType) MarshalJSON() ([]byte, error) { return []byte(`"image"`), nil }

// A media or Buffer value the budget cut loses its payload, as its marker may be left out.
func TestCutMediaLosesItsPayload(t *testing.T) {
	smallBudget(t)
	image := "image"
	pad := make([]int, maxWalkNodes)
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for name, v := range map[string]any{
			"map":                           map[string]any{"base64": "SECRET", "padding": filler(maxWalkNodes), "type": "image"},
			"map pointer":                   map[string]any{"base64": "SECRET", "padding": filler(maxWalkNodes), "type": &image},
			"map marshaled":                 map[string]any{"base64": "SECRET", "padding": filler(maxWalkNodes), "type": marshaledType{}},
			"struct":                        mediaStruct{"SECRET", filler(maxWalkNodes), "image"},
			"struct pointer":                &mediaStruct{"SECRET", filler(maxWalkNodes), &image},
			"buffer map":                    map[string]any{"data": filler(maxWalkNodes), "type": "Buffer"},
			"buffer struct":                 bufferShaped{pad, "Buffer"},
			"marker after a non-media type": markerAfterType{"SECRET", filler(maxWalkNodes), "note", "image/png"},
		} {
			for capture, got := range map[string]any{
				"content": captureContent(map[string]any{"c": v}).(map[string]any)["c"],
				"value":   captureValue(map[string]any{"c": v}).value.(map[string]any)["c"],
			} {
				m, _ := got.(map[string]any)
				if _, leaked := m["base64"]; leaked {
					t.Errorf("spans=%t %s %s kept base64", spans, name, capture)
				}
				if _, leaked := m["data"]; leaked {
					t.Errorf("spans=%t %s %s kept data", spans, name, capture)
				}
			}
		}
		// A blob part cut before its type loses its content, as inlineFree removes it.
		for name, v := range map[string]any{
			"blob map": map[string]any{"content": "SECRET", "padding": filler(maxWalkNodes), "type": "blob"},
			"blob struct": struct {
				Content string `json:"content"`
				Padding []any  `json:"padding"`
				Type    string `json:"type"`
			}{"SECRET", filler(maxWalkNodes), "image-data"},
		} {
			m, _ := captureContent(map[string]any{"c": v}).(map[string]any)["c"].(map[string]any)
			if _, kept := m["content"]; kept == spans {
				t.Errorf("spans=%t %s: content kept=%t", spans, name, kept)
			}
		}
		// Within the budget a non-media map keeps its data.
		got := captureContent(map[string]any{"data": "x", "padding": filler(maxWalkNodes), "type": "note"}).(map[string]any)
		if got["data"] != "x" {
			t.Errorf("spans=%t: a cut non-media map lost data", spans)
		}
	}
}

func TestSliceCaptureAllocatesWithinTheBudget(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	big := make([]int, 10_000_000)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	captureContent(big)
	runtime.ReadMemStats(&after)
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 64<<20 {
		t.Fatalf("allocated %d MiB", alloc>>20)
	}
}

// Finish reasons, which the span summary reads, are captured whole, as on main and in the Node.js SDK.
func TestFinishReasonsStayWhole(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	reasons := append([]any{"stop"}, filler(maxWalkNodes+5)...)
	reasons = append(reasons, []byte("x"), map[string]any{"k": "v"}, "length")
	got := captureAttributes(map[string]any{finishReasons: reasons, "other": reasons})
	kept := got[finishReasons].([]any)
	if len(kept) != len(reasons)-1 || kept[len(kept)-1] != "length" || len(got["other"].([]any)) != maxWalkNodes-1 {
		t.Fatalf("finish reasons %d, other %d", len(kept), len(got["other"].([]any)))
	}
}

func TestSizeArithmeticSaturates(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	if n := (&wholeSizes{}).size(sharedMaps(100), false); n != math.MaxInt {
		t.Fatalf("size=%d", n)
	}
}

// An MCP rule property reusing the app's structured content gets the whole value, not the result
// copy the result's own budget cut.
func TestMCPRulePropertyDoesNotReuseACutResult(t *testing.T) {
	smallBudget(t)
	z := map[string]any{"ok": true, "items": filler(10)}
	content := make([]mcp.Content, maxWalkNodes)
	for n := range content {
		content[n] = &mcp.TextContent{Text: "v"}
	}
	rule := EventRules{Tools: map[string]ToolEventRule{"t": {Event: "t_called",
		Properties: func(map[string]any, any) map[string]any { return map[string]any{"z": z} }}}}
	s := workspaceServer("rule-seed", nil)
	r := wrap(t, s, Options{EventRules: rule})
	w, _ := instances.get(s)
	rc := w.begin(mcpbridge.Request{Ctx: context.Background(), RegisteredTools: []mcpbridge.Tool{{Name: "t", Schema: map[string]any{"type": "object"}}}})
	rc.ToolCall("t", nil, false, nil, "")
	rc.ToolDone(mcpbridge.Outcome{Result: &mcp.CallToolResult{Content: content, StructuredContent: z}})
	if got := r.props(t, "t_called")["z"]; !reflect.DeepEqual(got, map[string]any{"ok": true, "items": filler(10)}) {
		t.Fatalf("z=%v", got)
	}
}

type budgetTextKey struct{ s string }

func (k budgetTextKey) MarshalText() ([]byte, error) { return []byte("k-" + k.s), nil }

type ptrMarshaler struct{ n int }

func (p *ptrMarshaler) MarshalJSON() ([]byte, error) {
	return []byte(fmt.Sprintf(`{"n":%d,"html":"<&>"}`, p.n)), nil
}

type valueMarshaler struct{ s string }

func (v valueMarshaler) MarshalJSON() ([]byte, error) { return json.Marshal(map[string]any{"v": v.s}) }

type zeroer struct{ N int }

func (z zeroer) IsZero() bool { return z.N == 1 }

type BudgetEmbedded struct {
	Promoted string `json:"promoted"`
	Hidden   int    `json:"hidden"`
}

type budgetTagged struct {
	BudgetEmbedded
	Hidden  string   `json:"hidden"` // hides the embedded one
	Count   int      `json:"count,string"`
	Ratio   *float64 `json:"ratio,string"`
	Flag    bool     `json:",string"`
	Empty   []any    `json:"empty,omitempty"`
	Zero    zeroer   `json:"zero,omitzero"`
	Skipped string   `json:"-"`
	F32     float32
	Shared  *BudgetEmbedded
	Again   *BudgetEmbedded
	Bytes   [4]byte
	Raw     json.RawMessage
	Number  json.Number
	When    time.Time
	Big     uint64
	Small   int8
}

// TestNonContentFieldsMatchMain compares every field that isn't captured content (sizes, rule
// seeds, the whole copy) with main's formulas: encoding each value and stripping each memo
// entry on its own. Content within the budget must match main's copy too. The cap on whole-value
// passes is also lowered to zero, so the linear sizes are compared with main's encoding.
func TestNonContentFieldsMatchMain(t *testing.T) {
	ratio := 0.5
	shared := &BudgetEmbedded{Promoted: "p", Hidden: 1}
	cycle := map[string]any{"a": 1}
	cycle["self"] = cycle
	var deep any = "bottom"
	for range 80 {
		deep = map[string]any{"d": deep}
	}
	pm := &ptrMarshaler{n: 7}
	rawRefs, rawLeaf := sharedRawSizeValue(8)
	leftOutMap, leftOutStruct := leftOutValue("map", 3, true), leftOutValue("struct", 3, true)
	corpus := map[string]struct {
		value any
	}{
		"stateful byte marshaler": {value: []statefulSizeByte{1}},
		"quoted HTML":             {value: quotedHTMLSize{Text: "<>&"}},
		"nested nil bytes":        {value: map[string]any{"nil": []byte(nil), "empty": []byte{}}},
		"shared raw messages":     {value: rawRefs},
		"empty named bytes":       {value: []any{[]markedByte{}}},
		"budgeted byte leaves":    {value: map[string]any{"bytes": []countedBudgetByte{1}}},
		"marshaled bytes per key": {value: map[string]any{"a": []countedBudgetByte{1}, "b": map[string]any{"c": []countedBudgetByte{2}}}},
		"byte list items":         {value: []any{[2]byte{1, 2}, &[2]byte{3, 4}, []byte(nil), []byte{}, []byte{5}, 1}},
		"byte items in a map":     {value: map[string]any{"l": []any{[2]byte{1, 2}, []byte(nil), "x"}, "a": [2]byte{1, 2}}},
		"shared maps":             {value: sharedMaps(12)},
		"shared arrays":           {value: sharedArrays(12)},
		"shared pointers":         {value: map[string]any{"a": shared, "b": []any{shared, shared}}},
		"budgetTagged struct": {value: &budgetTagged{BudgetEmbedded: BudgetEmbedded{"p", 2}, Hidden: "h", Count: 3, Ratio: &ratio, Flag: true, Zero: zeroer{1},
			F32: 0.1, Shared: shared, Again: shared, Number: "12.50", When: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC), Big: math.MaxUint64, Small: -3,
			Raw: json.RawMessage(`{"k":"v"}`)}},
		"marshalers":          {value: map[string]any{"p1": pm, "p2": pm, "v": valueMarshaler{"x"}, "keys": map[budgetTextKey]int{{"a"}: 1, {"b"}: 2}}},
		"time":                {value: []any{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}},
		"strings":             {value: map[string]any{"html": "<a href='x'>&</a>", "bad": "\xff\xfe", "uri": "data:image/png;base64,AAAA", "u": "é😀"}},
		"numbers":             {value: []any{float32(0.1), 1e21, 1e-7, math.Copysign(0, -1), int64(math.MinInt64), uint64(math.MaxUint64), json.Number("1.50")}},
		"media":               {value: map[string]any{"type": "image", "data": "AAAA", "mime_type": "image/png"}},
		"buffer":              {value: map[string]any{"type": "Buffer", "data": []any{1, 2, 3}}},
		"nils":                {value: map[string]any{"p": (*BudgetEmbedded)(nil), "m": map[string]any(nil), "s": []any(nil), "e": []any{}, "i": any(nil)}},
		"cycle":               {value: cycle},
		"deeper than cap":     {value: deep},
		"byte array":          {value: map[string]any{"b": [4]byte{1, 2, 3, 4}}},
		"byte slice":          {value: map[string]any{"b": []byte{1, 2, 3}}},
		"raw message":         {value: map[string]any{"r": json.RawMessage(`{"b": 1.0, "a": [1e2]}`)}},
		"nan":                 {value: map[string]any{"n": math.NaN()}},
		"func":                {value: map[string]any{"f": func() {}, "ok": 1}},
		"bool keys":           {value: map[bool]int{true: 1}},
		"interface keys":      {value: map[any]int{"a": 1, 2: 2}},
		"complex":             {value: []any{complex(1, 2)}},
		"nested rejects":      {value: map[string]any{"ok": []any{1, "a"}, "bad": map[string]any{"c": make(chan int)}}},
		"byte array pointer":  {value: map[string]any{"a": &[3]byte{7, 8, 9}}},
		"nil bool-key map":    {value: map[string]any{"m": map[bool]int(nil)}},
		"number past float64": {value: map[string]any{"n": json.Number("1e400"), "ok": true, "list": []any{json.Number("-1e999"), 1}}},
		"raw cut deep first":  {value: deepThenShallowRaw(30, false)},
		"shared left-outs":    {value: []any{leftOutMap, []any{leftOutMap}, leftOutStruct, []any{leftOutStruct}}},
	}
	defer func(saved int) { maxWholeValues = saved }(maxWholeValues)
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for name, c := range corpus {
			for _, limit := range []int{64 * maxWalkNodes, 0} {
				t.Run(fmt.Sprintf("%s/spans=%t/limit=%d", name, spans, limit), func(t *testing.T) {
					maxWholeValues = limit
					fresh := func() any { statefulByteCalls, budgetByteCalls = 0, 0; return c.value }
					calls := func() int { return statefulByteCalls + budgetByteCalls }
					reference := func(value any) captureReport {
						if name == "stateful byte marshaler" && limit == 0 {
							// The bounded fallback measures each distinct leaf once. Compare each
							// original encoding from the same initial state; within the allowance,
							// preserve main's sequential encodes and their call counts instead.
							return mainReportWithEncodingReset(value, func() { statefulByteCalls = 0 })
						}
						return mainReport(value)
					}
					want := reference(fresh())
					wantCalls := calls()
					got := captureValue(fresh())
					if limit > 0 && calls() != wantCalls {
						t.Errorf("calls=%d, main=%d", calls(), wantCalls)
					}
					holder := map[string]any{"args": c.value, "result": c.value}
					if name == "stateful byte marshaler" {
						holder["args"] = map[string]any{}
					}
					fresh()
					wantFields := reference(holder)
					wantCalls = calls()
					fresh()
					fields := captureValueFields(holder)
					if limit > 0 && calls() != wantCalls {
						t.Errorf("field calls=%d, main=%d", calls(), wantCalls)
					}
					// The SDK's own holder is no rule seed: a freed one could match a later map.
					holderKey, _ := serializerIdentity(reflect.ValueOf(holder))
					delete(wantFields.memo, holderKey)
					// Past the cap (limit 0) the linear sizes must still be main's exact encodings.
					if got.size != want.size {
						t.Errorf("size=%d, main %d", got.size, want.size)
					}
					if fields.size != wantFields.size || !same(fields.sizes, wantFields.sizes) {
						t.Errorf("field sizes=%d %v, main %d %v", fields.size, fields.sizes, wantFields.size, wantFields.sizes)
					}
					if !sameMemo(got.memo, want.memo) || !sameMemo(fields.memo, wantFields.memo) {
						t.Error("rule seeds differ from main's")
					}
					// The whole copy is built for an MCP result, which reads the resolved value.
					mcp := captureResolved(fresh(), func(any) {})
					if !same(mcp.whole, want.value) || !same(got.value, want.value) || !same(mcp.value, want.value) {
						t.Errorf("copy=%v whole=%v, main %v", got.value, mcp.whole, want.value)
					}
					fresh()
					resolved, rw := resolveCapture(holder, nil, false, false)
					if name == "shared raw messages" && (rw.memoHits < len(rawRefs)-1 || rw.visits > 2*len(rawLeaf)+8*len(rawRefs)) {
						t.Errorf("shared RawMessage rewalked: visits=%d hits=%d", rw.visits, rw.memoHits)
					}
					var mainResult map[string]any
					b, _ := compactJSON(resolved)
					_ = json.Unmarshal(b, &mainResult)
					if got := resolvedObject(resolved); !same(got, mainResult) {
						t.Errorf("MCP result view=%v, main %v", got, mainResult)
					}
					if !same(fields.value, wantFields.value) {
						t.Errorf("fields copy=%v, main %v", fields.value, wantFields.value)
					}
					if got := captureContent(fresh()); !same(got, want.value) {
						t.Errorf("content=%v, main %v", got, want.value)
					}
					if name == "budgeted byte leaves" && budgetByteCalls != 0 {
						t.Errorf("content-only leaf encodes=%d", budgetByteCalls)
					}
					props := map[string]any{"p": c.value, "s": "x"}
					captured, _ := capturePropertiesWithOmissions(props)
					if want := mainProperties(props); !same(captured, want) {
						t.Errorf("properties=%v, main %v", captured, want)
					}
					if got, want := captureAttributes(props), mainProperties(props); !same(got, want) {
						t.Errorf("attributes=%v, main %v", got, want)
					}
				})
			}
		}
	}
}

// same is reflect.DeepEqual, with NaN equal to itself.
func same(a, b any) bool {
	return reflect.DeepEqual(a, b) || fmt.Sprintf("%#v", a) == fmt.Sprintf("%#v", b)
}

// sameMemo compares rule seeds by the app objects they key. A serializer's decoded output is a
// new object in each run, on main too, so only the number of those keys must match.
func sameMemo(a, b map[visit]any) bool {
	for k, v := range a {
		if w, ok := b[k]; ok && !same(v, w) {
			return false
		}
	}
	return len(a) == len(b)
}

// mainReport is main's captureResolved, kept here as the differential's reference: the whole
// walk, sizes by encoding, and each memo entry stripped on its own.
func mainReport(v any) captureReport { return mainReportWithEncodingReset(v, nil) }

// mainReportWithEncodingReset isolates the original encoder's input state for a memoized leaf
// fallback oracle; a nil reset preserves main's sequential encodes.
func mainReportWithEncodingReset(v any, reset func()) captureReport {
	defer enterCapture()()
	resolved, w := resolveCapture(v, nil, false, false)
	encoded := func(v any) int {
		if reset != nil {
			reset()
		}
		if b, err := compactJSON(v); err == nil {
			return len(b)
		}
		return -1
	}
	resolvedSize := func(original, resolved any) int {
		if _, ok := original.(string); ok {
			return captureSize(resolved)
		}
		return encoded(resolved)
	}
	sizes := map[string]int{}
	var size int
	if !w.usedSerializer && !w.incomplete {
		if _, text := v.(string); text {
			size = captureSize(v)
		} else {
			size = encoded(v)
		}
		if m, ok := v.(map[string]any); ok {
			for k, value := range m {
				if _, text := value.(string); text {
					sizes[k] = captureSize(value)
				} else {
					sizes[k] = encoded(value)
				}
			}
		}
	} else {
		size = resolvedSize(v, resolved)
		if m, ok := resolved.(map[string]any); ok {
			original, _ := v.(map[string]any)
			for k, value := range m {
				sizes[k] = resolvedSize(original[k], value)
			}
		}
	}
	strip := func(v any) any {
		out, _ := (&walk{path: map[visit]bool{}, legacy: !cfg().emitSpans, preserve: true}).strip(v)
		return out
	}
	memo := make(map[visit]any, len(w.memo))
	for key, value := range w.memo {
		memo[key] = strip(value)
	}
	return captureReport{value: strip(resolved), size: size, sizes: sizes, memo: memo}
}

// mainProperties is main's captureProperties: plain values stripped as they are, the rest resolved
// in one pass and each stripped on its own.
func mainProperties(p map[string]any) map[string]any {
	out := map[string]any{}
	strip := func(m map[string]any) {
		for k, value := range m {
			if v, keep := (&walk{path: map[visit]bool{}, legacy: !cfg().emitSpans, preserve: true}).strip(value); keep {
				out[k] = v
			}
		}
	}
	typed, plain := map[string]any{}, map[string]any{}
	for k, value := range p {
		switch value.(type) {
		case nil, string, bool, int, int64, float64:
			plain[k] = value
		default:
			typed[k] = value
		}
	}
	strip(plain)
	defer enterCapture()()
	resolved, _ := resolveCapture(typed, nil, false, false)
	m, _ := resolved.(map[string]any)
	strip(m)
	return out
}

// A tool result's struct reused by a rule property is cut in field order too, as
// evaluateToolRule seeds it (the event itself would drop a property this large).
func TestSeededStructKeepsFieldOrder(t *testing.T) {
	smallBudget(t)
	result := &orderedFields{Zed: filler(maxWalkNodes + 5), Alpha: "a"}
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for name, report := range map[string]captureReport{"value": captureValue(result), "fields": captureValueFields(map[string]any{"result": result})} {
			got, _ := capturePropertiesWithOmissions(map[string]any{"r": result}, captureSeed{memo: report.memo, layouts: report.layouts})
			r, _ := got["r"].(map[string]any)
			if _, kept := r["Alpha"]; kept || r == nil {
				t.Errorf("spans=%t %s: kept Alpha", spans, name)
			}
		}
	}
}

// Input messages past the budget lose their newest messages: the oldest are kept.
func TestInputMessagesPastTheBudgetKeepTheOldest(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	messages := make([]GenAIMessage, maxWalkNodes*2/5)
	for n := range messages {
		messages[n] = GenAIMessage{Role: fmt.Sprint(n), Parts: []GenAIPart{{"type": "text", "content": "x"}}}
	}
	got := captureCallContent(messages, "", nil).inputMessages
	first, last := got[0].(map[string]any)["role"], got[len(got)-1].(map[string]any)["role"]
	if len(got) >= len(messages) || first != "0" || last != fmt.Sprint(len(got)-1) {
		t.Fatalf("kept %d messages, %v to %v", len(got), first, last)
	}
}

type chain struct {
	Name string `json:"name"`
	Next *chain `json:"next,omitempty"`
}

// Each field of call content or a tool call keeps the depth it had inside the copied holder.
func TestFieldsKeepMainsDepth(t *testing.T) {
	var deep *chain
	for n := range 80 {
		deep = &chain{Name: fmt.Sprint(n), Next: deep}
	}
	var deepMap any = "bottom"
	for range 80 {
		deepMap = map[string]any{"d": deepMap}
	}
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for name, v := range map[string]any{"structs": deep, "maps": deepMap, "messages": []GenAIMessage{{Role: "user", Parts: []GenAIPart{{"type": "x", "v": deepMap}}}}} {
			holder := map[string]any{"messages": v, "calls": []any{v}}
			if got, want := captureFields(holder), mainContent(holder); !same(got, want) {
				t.Errorf("spans=%t %s: fields differ from main's copy of the holder", spans, name)
			}
			if got, want := captureValueFields(holder).value, mainReport(holder).value; !same(got, want) {
				t.Errorf("spans=%t %s: report fields differ from main's", spans, name)
			}
		}
	}
}

// mainContent is main's captureContent: the whole walk, then one unbudgeted copy.
func mainContent(v any) any {
	defer enterCapture()()
	resolved, _ := resolveCapture(v, nil, false, false)
	out, _ := (&walk{path: map[visit]bool{}, legacy: !cfg().emitSpans, preserve: true}).strip(resolved)
	return out
}

// An MCP tool result with a rule finishes within bounds, with main's status and a size.
func TestMCPRulePathFinishesWithinBounds(t *testing.T) {
	for name, graph := range map[string]any{"maps": sharedMaps(40), "arrays": sharedArrays(40)} {
		var seen any
		rule := EventRules{Tools: map[string]ToolEventRule{"t": {Event: "t_called",
			When:       func(_ map[string]any, result any) bool { seen = result; return true },
			Properties: func(_ map[string]any, result any) map[string]any { return map[string]any{"r": result} }}}}
		s := workspaceServer("rule-bounds-"+name, nil)
		r := wrap(t, s, Options{EventRules: rule})
		w, _ := instances.get(s)
		rc := w.begin(mcpbridge.Request{Ctx: context.Background(), RegisteredTools: []mcpbridge.Tool{{Name: "t", Schema: map[string]any{"type": "object"}}}})
		rc.ToolCall("t", nil, false, nil, "")
		result := map[string]any{"isError": true, "structuredContent": map[string]any{"g": graph, "statusCode": 429},
			"content": []any{map[string]any{"type": "text", "text": "x"}}}
		bounded(t, func() { rc.ToolDone(mcpbridge.Outcome{Result: result}) })
		p := r.props(t, "mcp_tool_called")
		if p["is_error_result"] != true || p["error_type"] != "rate_limit" || !reflect.DeepEqual(p["result_content_types"], []string{"text", "structured"}) {
			t.Errorf("%s: %v", name, p)
		}
		if n, _ := p["result_size_bytes"].(int); n <= 0 {
			t.Errorf("%s: result_size_bytes=%v", name, p["result_size_bytes"])
		}
		if m, _ := seen.(map[string]any); m["statusCode"] != float64(429) { // rules see structuredContent, decoded
			t.Errorf("%s: the rule saw %T", name, seen)
		}
	}
}

// A byte slice counts as the array elements a [N]byte encodes as, so many references to one
// array cannot slip past the cap on whole-value passes.
func TestBytesCountTheirElementsForTheWholeValueCap(t *testing.T) {
	if n := (&wholeSizes{}).count(make([]byte, 4096)); n != 4096 {
		t.Fatalf("count=%d", n)
	}
}

// Past its allowance a report sizes only its root, and only a tool call's holder sizes its fields,
// each within its own allowance: many references to a large shared child cost one bounded pass.
func TestReportSizesStayBounded(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	shared := sharedMaps(12)
	result := map[string]any{}
	for n := range 1000 {
		result[fmt.Sprint(n)] = shared
	}
	bounded(t, func() {
		if r := captureValue(result); r.size <= 0 || len(r.sizes) != 0 {
			t.Fatalf("size=%d sizes=%d", r.size, len(r.sizes))
		}
	})
}

// Wherever the budget cuts input messages, each kept message still has its role and parts.
func TestCutMessagesKeepRoleAndParts(t *testing.T) {
	smallBudget(t)
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for extra := range 7 {
			messages := make([]GenAIMessage, maxWalkNodes*2/5)
			for n := range messages {
				messages[n] = GenAIMessage{Role: "user", Parts: []GenAIPart{{"type": "text", "content": "x"}}}
			}
			for k := range extra {
				messages[0].Parts[0][fmt.Sprint("k", k)] = "v"
			}
			for n, m := range captureCallContent(messages, "", nil).inputMessages {
				message := m.(map[string]any)
				if role, _ := message["role"].(string); role == "" {
					t.Fatalf("spans=%t extra=%d: message %d has no role: %v", spans, extra, n, message)
				}
				if _, ok := message["parts"].([]any); !ok {
					t.Fatalf("spans=%t extra=%d: message %d has no parts: %v", spans, extra, n, message)
				}
			}
		}
	}
}

type manyOnes struct{ n int }

func (m *manyOnes) MarshalJSON() ([]byte, error) {
	return []byte("[" + strings.TrimSuffix(strings.Repeat("1,", m.n), ",") + "]"), nil
}

// A serializer's output shared by many references is sized and decoded once past the cap.
func TestSharedSerializerOutputIsReadOnce(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	one := &manyOnes{n: 20000}
	refs := make([]any, 100000)
	for n := range refs {
		refs[n] = one
	}
	raw, _ := one.MarshalJSON()
	bounded(t, func() {
		if r := captureValue(refs); r.size != 2+len(refs)*len(raw)+len(refs)-1 {
			t.Errorf("size=%d", r.size)
		}
		resolved, _ := resolveCapture(map[string]any{"r": refs, "isError": true}, nil, false, false)
		if got := resolvedObject(resolved); got["isError"] != true || len(got["r"].([]any)) != len(refs) {
			t.Errorf("view isError=%v", got["isError"])
		}
	})
}

// On the tool path, whose resolution is whole, values main leaves out still count against the
// copy's budget where they were, as in the content-only captures.
func TestToolResultCountsValuesTheCaptureLeavesOut(t *testing.T) {
	smallBudget(t)
	funcs := map[string]any{"z": 1}
	for i := range maxWalkNodes - 1 {
		funcs[fmt.Sprintf("a%06d", i)] = func() {}
	}
	cycle := make([]any, maxWalkNodes)
	for i := range cycle {
		cycle[i] = cycle
	}
	cycle[len(cycle)-1] = "z"
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for name, result := range map[string]any{"map": funcs, "list": cycle, "struct": &orderedFields{Zed: []any{func() {}}, Alpha: "a"}} {
			got := captureValueFields(map[string]any{"args": map[string]any{}, "result": result}).value.(map[string]any)["result"]
			switch name {
			case "map":
				if _, kept := got.(map[string]any)["z"]; kept {
					t.Errorf("spans=%t map: z kept after 99,999 left-out values", spans)
				}
			case "list":
				if list, _ := got.([]any); len(list) != 0 {
					t.Errorf("spans=%t list: kept %d", spans, len(list))
				}
			case "struct":
				if m := got.(map[string]any); m["Alpha"] != "a" {
					t.Errorf("spans=%t struct: %v", spans, m)
				}
			}
		}
	}
}

type countingKind struct{ calls *int }

func (c *countingKind) MarshalJSON() ([]byte, error) {
	*c.calls++
	return []byte(`"k"`), nil
}

// A span attribute's serializers past its budget never run, and a cut attribute leaves its
// siblings alone, even ones its markers name.
func TestSpanAttributesStopAtTheirBudget(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	calls := 0
	big := make([]any, maxWalkNodes+100)
	for n := range big {
		big[n] = &countingKind{&calls}
	}
	got := captureAttributes(map[string]any{"big": big, "data": []any{"kept"}, "type": &countingKind{&calls}})
	if calls > maxWalkNodes {
		t.Fatalf("%d serializers ran", calls)
	}
	if !reflect.DeepEqual(got["data"], []any{"kept"}) {
		t.Fatalf("data=%v", got["data"])
	}
}

// A plain property is copied as it is, as before: a NaN still reaches the unencodable report.
func TestPlainPropertiesAreNotResolved(t *testing.T) {
	setupAI(t, WithEmitSpans(false))
	got, _ := capturePropertiesWithOmissions(map[string]any{"n": math.NaN(), "typed": []any{1}})
	if n, ok := got["n"].(float64); !ok || !math.IsNaN(n) {
		t.Fatalf("n=%v", got["n"])
	}
}

// The SDK's holder of a tool call's arguments and result is no rule seed: once freed, its address
// could otherwise match a later map and copy that report's content into it.
func TestToolCallHolderIsNoRuleSeed(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	holder := map[string]any{"args": map[string]any{"a": "ARGS"}, "result": "RESULT"}
	key, _ := serializerIdentity(reflect.ValueOf(holder))
	if _, seeded := captureValueFields(holder).memo[key]; seeded {
		t.Fatal("the holder is a rule seed")
	}
}

// Every copy counts what its resolution left out once: custom properties whose plain values
// follow left-out ones, a list whose every item was left out, and keys that cannot be named.
func TestCopiesCountLeftOutValues(t *testing.T) {
	smallBudget(t)
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		funcs := make([]any, maxWalkNodes)
		for n := range funcs {
			funcs[n] = func() {}
		}
		props, _ := capturePropertiesWithOmissions(map[string]any{"a": map[string]any{"f": funcs}, "b": "plain"})
		if _, kept := props["b"]; kept && !spans {
			// In legacy mode functions in a list are left out; with spans they are null placeholders.
			t.Errorf("spans=%t: a plain property kept after left-out values spent the budget", spans)
		}
		self := make([]any, maxWalkNodes)
		for n := range self {
			self[n] = self
		}
		result := map[string]any{"a": self, "z": 1}
		if _, kept := captureValue(result).value.(map[string]any)["z"]; kept {
			t.Errorf("spans=%t: z kept after a list of left-out items", spans)
		}
		keys := map[any]any{"z": 1}
		for n := range maxWalkNodes {
			keys[[1]int{n}] = n
		}
		if spans { // legacy mode drops a map with an unsupported key type whole
			if got, _ := captureValue(map[string]any{"m": keys}).value.(map[string]any)["m"].(map[string]any); got["z"] != nil {
				t.Errorf("spans=%t: z kept after unnamed keys spent the budget", spans)
			}
		}
	}
}

// A rule property reusing a tool value counts what the tool report's resolution and copy left
// out, as a fresh capture of the value does.
func TestSeededValuesCountWhatTheirReportLeftOut(t *testing.T) {
	smallBudget(t)
	self := make([]any, maxWalkNodes)
	for n := range self {
		self[n] = self
	}
	self[len(self)-1] = "kept"
	bytesList := make([]any, maxWalkNodes)
	for n := range bytesList {
		bytesList[n] = []byte("x")
	}
	bytesList[len(bytesList)-1] = "kept"
	bytesMap := map[string]any{"z": "kept"}
	for n := range maxWalkNodes {
		bytesMap[fmt.Sprintf("a%06d", n)] = []byte("x")
	}
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for name, v := range map[string]any{"cycles": self, "bytes": bytesList, "byte entries": bytesMap} {
			report := captureValueFields(map[string]any{"args": map[string]any{"a": v}, "result": nil})
			got, _ := capturePropertiesWithOmissions(map[string]any{"a": v, "z": "SENTINEL"}, captureSeed{memo: report.memo, layouts: report.layouts})
			if _, kept := got["z"]; kept {
				t.Errorf("spans=%t %s: z kept after the seeded value's left-out values", spans, name)
			}
		}
	}
}

// Objects the SDK creates itself (decoded serializer output, the holder of what it captures)
// never act as rule seeds: a freed one's address could otherwise match a later map.
func TestSDKObjectsAreNeverSeeds(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	calls := 0
	report := captureValue(map[string]any{"s": &countingMarshaler{&calls}})
	// The holder and the serializer's receiver; not the map its output decoded to.
	if len(report.memo) != 2 {
		t.Fatalf("%d seeds", len(report.memo))
	}
	props := map[string]any{"z": []any{"fresh"}}
	key, _ := serializerIdentity(reflect.ValueOf(props))
	stale := captureSeed{memo: map[visit]any{key: map[string]any{"stale": "CONTENT"}}}
	if got, _ := capturePropertiesWithOmissions(props, stale); !reflect.DeepEqual(got, map[string]any{"z": []any{"fresh"}}) {
		t.Fatalf("properties=%v", got)
	}
}

// A rule's fresh properties must never reuse captured content from app objects freed
// between recording a tool call and evaluating its rule.
func TestFreedSeedNeverMatchesALaterMap(t *testing.T) {
	for _, spans := range []bool{false, true} {
		for _, source := range []string{"args", "result"} {
			t.Run(fmt.Sprintf("spans=%t/%s", spans, source), func(t *testing.T) {
				value := map[string]any{}
				addresses := map[uintptr]bool{}
				for k := range 512 {
					m := map[string]any{"secret": "CAPTURED CONTENT"}
					value[fmt.Sprint(k)] = m
					// Numeric addresses observe reuse without keeping the objects alive.
					addresses[reflect.ValueOf(m).Pointer()] = true
				}
				var fresh []map[string]any
				rule := EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up",
					Properties: func(map[string]any, any) map[string]any {
						clear(value)
						runtime.GC()
						runtime.GC()
						fresh = make([]map[string]any, 0, 50_000)
						prop := map[string]any{"v": "fresh"}
						for range cap(fresh) {
							m := map[string]any{"v": "fresh"}
							fresh = append(fresh, m)
							if addresses[reflect.ValueOf(m).Pointer()] {
								prop = m
								break
							}
						}
						return map[string]any{"p": prop}
					}}}}
				r := setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithEventRules(rule))
				_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
				call := ToolCall{ID: "t", Name: "lookup"}
				result := ToolResult{Result: "ok", Error: Ptr(false)}
				if source == "args" {
					call.Args = value
				} else {
					result.Result = value
				}
				i.RecordToolCalls(call)
				i.RecordToolResult("t", result)
				i.End(EndOptions{})
				if got := r.props(t, "looked_up")["p"]; !reflect.DeepEqual(got, map[string]any{"v": "fresh"}) {
					t.Fatalf("p=%v", got)
				}
				runtime.KeepAlive(fresh)
			})
		}
	}
}

// Many references to an empty list that left all its items out are copied once.
func TestSharedEmptyListWithLeftOutItemsIsCopiedOnce(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	self := make([]any, maxWalkNodes)
	for n := range self {
		self[n] = self
	}
	refs := make([]any, maxWalkNodes)
	for n := range refs {
		refs[n] = self
	}
	bounded(t, func() { captureValue(refs) })
}

// Each captured value of a report counts a shared container's left-out values once on its own.
func TestEachFieldCountsLeftOutValuesItself(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	x := map[string]any{"z": "kept"}
	for n := range maxWalkNodes {
		x[fmt.Sprintf("a%06d", n)] = func() {}
	}
	got := captureValueFields(map[string]any{"args": x, "result": x}).value.(map[string]any)
	for _, k := range []string{"args", "result"} {
		if _, kept := got[k].(map[string]any)["z"]; kept {
			t.Errorf("%s kept z after 100,000 left-out values", k)
		}
	}
}

// Keys a copy adds (inlineFree's mime_type for a data URI) survive in a seeded rule property.
func TestSeededCopyKeepsKeysItAdded(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	part := map[string]any{"type": "uri", "uri": "data:image/png;base64,AAAA", "skip": func() {}}
	report := captureValueFields(map[string]any{"args": map[string]any{"p": part}, "result": nil})
	got, _ := capturePropertiesWithOmissions(map[string]any{"p": part}, captureSeed{memo: report.memo, layouts: report.layouts})
	want := map[string]any{"type": "blob", "mime_type": "image/png"}
	if !reflect.DeepEqual(got["p"], want) {
		t.Fatalf("p=%v", got["p"])
	}
}

// A rule property reusing a tool value counts what the tool report left out, end to end, for
// a recorded tool call and an MCP tool call.
func TestRulePropertiesCountWhatTheToolReportLeftOut(t *testing.T) {
	smallBudget(t)
	self := make([]any, maxWalkNodes)
	for n := range self {
		self[n] = self // each a cycle: left out
	}
	x := map[string]any{"a": self, "z": "kept"}
	rule := EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up",
		Properties: func(map[string]any, any) map[string]any { return map[string]any{"x": x} }}}}
	r := setupAI(t, WithEmitSpans(true), WithCaptureContent(true), WithEventRules(rule))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Result: x, Error: Ptr(false)})
	i.End(EndOptions{})
	if got, _ := r.props(t, "looked_up")["x"].(map[string]any); got["z"] != nil {
		t.Errorf("tool call: x=%v", got)
	}
	mrule := EventRules{Tools: map[string]ToolEventRule{"t": rule.Tools["lookup"]}}
	s := workspaceServer("rule-left-out", nil)
	mr := wrap(t, s, Options{EventRules: mrule})
	w, _ := instances.get(s)
	rc := w.begin(mcpbridge.Request{Ctx: context.Background(), RegisteredTools: []mcpbridge.Tool{{Name: "t", Schema: map[string]any{"type": "object"}}}})
	rc.ToolCall("t", nil, false, nil, "")
	rc.ToolDone(mcpbridge.Outcome{Result: map[string]any{"structuredContent": x}})
	if got, _ := mr.props(t, "looked_up")["x"].(map[string]any); got["z"] != nil {
		t.Errorf("MCP: x=%v", got)
	}
}

type encodedFunc func()

func (encodedFunc) MarshalJSON() ([]byte, error) { return []byte(`"encoded"`), nil }

// In Go, a function type with its own marshaler is encoded through it, as encoding/json does.
func TestFunctionTypeWithAMarshalerIsEncoded(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	got := captureContent(map[string]any{"f": encodedFunc(func() {}), "g": func() {}}).(map[string]any)
	if !reflect.DeepEqual(got, map[string]any{"f": "encoded"}) {
		t.Fatalf("captured %v", got)
	}
}

// A serializer's output counts toward the whole-value cap as the raw bytes encoding writes,
// which its copy may have cut by depth.
func TestSerializerOutputCountsItsRawBytes(t *testing.T) {
	if n := (&wholeSizes{}).count(serialized{value: "cut", raw: make([]byte, 5000)}); n < 5000 {
		t.Fatalf("count=%d", n)
	}
}

// One byte slice shared by many references is sized and decoded once past the cap.
func TestSharedBytesAreReadOnce(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	payload := make([]byte, 256<<10)
	refs := make([]any, 50000)
	for n := range refs {
		refs[n] = payload
	}
	one, _ := compactJSON(payload)
	bounded(t, func() {
		if r := captureValue(refs); r.size != 2+len(refs)*len(one)+len(refs)-1 {
			t.Errorf("size=%d", r.size)
		}
		resolved, _ := resolveCapture(map[string]any{"r": refs}, nil, false, false)
		if got := resolvedObject(resolved); len(got["r"].([]any)) != len(refs) {
			t.Error("view lost the list")
		}
	})
}

// Past the cap a report's sizes are main's on every run: each measured value has its own
// allowance, so map order never decides which one is encoded, and the linear sizes match main's
// encoding (here a byte array, which encodes as numbers).
func TestOverCapSizesAreMainsEveryTime(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	var big [1_700_000]byte
	for range 16 {
		r := captureValueFields(map[string]any{"args": big, "result": big})
		if r.sizes["args"] != 3_400_001 || r.sizes["result"] != 3_400_001 {
			t.Fatalf("sizes=%v, main's are 3400001", r.sizes)
		}
	}
	// Past the cap altogether, still main's size.
	defer func(saved int) { maxWholeValues = saved }(maxWholeValues)
	maxWholeValues = 0
	if r := captureValueFields(map[string]any{"args": big, "result": &big}); r.sizes["result"] != 3_400_001 {
		t.Fatalf("linear size=%d", r.sizes["result"])
	}
}

type markedByte uint8

func (markedByte) MarshalJSON() ([]byte, error) { return []byte(`"b"`), nil }

// The one value the linear sizer cannot match: bytes whose element type has its own marshaler,
// which main's encoding runs per element. It keeps main's encoding past the cap.
func TestBytesWithAnElementMarshalerKeepMainsEncoding(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	result := make([]markedByte, maxWholeValues+10)
	r := captureValueFields(map[string]any{"args": map[string]any{}, "result": result})
	if want := captureSize(result); r.sizes["result"] != want || want <= 0 {
		t.Fatalf("size=%d, main %d", r.sizes["result"], want)
	}
}

// RawMessage can be written by encoding/json even when main's resolve cannot decode it.
// Sizes retain that encoding while content, MCP decoding and rule seeds retain the omission.
func TestRawMessageUndecodableSizesMatchMain(t *testing.T) {
	smallBudget(t)
	for _, spans := range []bool{false, true} {
		for _, limit := range []int{64 * maxWalkNodes, 0} {
			maxWholeValues = limit
			for name, raw := range map[string]json.RawMessage{"nil": nil, "overflow": []byte("1e400")} {
				t.Run(fmt.Sprintf("%s/spans=%t/limit=%d", name, spans, limit), func(t *testing.T) {
					r := setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithEventRules(EventRules{
						Tools: map[string]ToolEventRule{"raw": {Event: "raw_result"}},
					}))
					for shape, result := range map[string]any{
						"leaf": raw,
						"map":  map[string]any{"raw": raw, "ok": 1},
						"list": []any{raw, 1, raw},
						"struct": struct {
							Raw json.RawMessage `json:"raw"`
							OK  int             `json:"ok"`
						}{raw, 1},
					} {
						holder := map[string]any{"args": map[string]any{}, "result": result}
						got, want := captureValueFields(holder), mainReport(holder)
						holderKey, _ := serializerIdentity(reflect.ValueOf(holder))
						delete(want.memo, holderKey)
						if got.size != captureSize(holder) || got.sizes["result"] != captureSize(result) {
							t.Errorf("%s: sizes=%d %v, main=%d result=%d", shape, got.size, got.sizes, captureSize(holder), captureSize(result))
						}
						if !same(got.value, want.value) || !sameMemo(got.memo, want.memo) {
							t.Errorf("%s: content or rule seeds differ from main", shape)
						}
						mcp := captureResolved(result, func(resolved any) {
							var want map[string]any
							b, _ := compactJSON(resolved)
							_ = json.Unmarshal(b, &want)
							if got := resolvedObject(resolved); !same(got, want) {
								t.Errorf("%s: MCP view=%v, main=%v", shape, got, want)
							}
						})
						if mcp.size != captureSize(result) || !same(mcp.whole, mainReport(result).value) {
							t.Errorf("%s: MCP size or whole copy differs from main", shape)
						}
					}
					_, in := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					in.RecordToolCalls(ToolCall{ID: "t", Name: "raw", Result: raw, Error: Ptr(false)})
					in.End(EndOptions{})
					if got := r.props(t, "raw_result")["result_size_bytes"]; got != captureSize(raw) {
						t.Errorf("tool event size=%v, main=%d", got, captureSize(raw))
					}
				})
			}
		}
	}
}

func TestRawMessageEscapesPastCapMatchMain(t *testing.T) {
	smallBudget(t)
	maxWholeValues = 0
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		raw := json.RawMessage("\"<>&\u2028\u2029\"")
		holder := map[string]any{"args": raw, "result": map[string]any{"raw": raw}}
		got := captureValueFields(holder)
		if got.size != captureSize(holder) || got.sizes["args"] != captureSize(raw) || got.sizes["result"] != captureSize(holder["result"]) {
			t.Fatalf("spans=%t: sizes=%d %v, main=%d args=%d result=%d", spans, got.size, got.sizes, captureSize(holder), captureSize(raw), captureSize(holder["result"]))
		}
	}
}

var budgetByteCalls int

type countedBudgetByte uint8

func (countedBudgetByte) MarshalJSON() ([]byte, error) {
	budgetByteCalls++
	return []byte(`"b"`), nil
}

// Sharing a byte value never multiplies its element marshaler calls in the linear size pass.
func TestMarshaledBytesInSharedGraphAreSizedOnce(t *testing.T) {
	smallBudget(t)
	maxWholeValues = 0
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		leaf := []countedBudgetByte{1}
		var graph any = leaf
		want := captureSize(leaf)
		for range 17 {
			graph = map[string]any{"a": graph, "b": graph}
			want = 2*want + len(`{"a":,"b":}`)
		}
		budgetByteCalls = 0
		var got captureReport
		bounded(t, func() { got = captureValueFields(map[string]any{"args": graph, "result": graph}) })
		if got.sizes["args"] != want || got.sizes["result"] != want {
			t.Errorf("sizes=%v, main=%d", got.sizes, want)
		}
		if budgetByteCalls != 1 {
			t.Errorf("element marshaler ran %d times for one distinct byte value", budgetByteCalls)
		}
		// The layout preserves main's omission of named byte elements and its list placeholders.
		holder := map[string]any{"args": leaf, "result": []any{leaf, "kept"}}
		r, wantReport := captureValueFields(holder), mainReport(holder)
		holderKey, _ := serializerIdentity(reflect.ValueOf(holder))
		delete(wantReport.memo, holderKey)
		if !same(r.value, wantReport.value) || !sameMemo(r.memo, wantReport.memo) || r.size != captureSize(holder) {
			t.Errorf("binary content, seeds or size differ from main: %v vs %v", r.value, wantReport.value)
		}
		list := r.value.(map[string]any)["result"].([]any)
		wantList := []any{"kept"}
		if spans {
			wantList = []any{nil, "kept"}
		}
		if !same(list, wantList) {
			t.Errorf("binary list content=%v, main=%v", list, wantList)
		}
	}
}

// A byte argument's original encoding never sends an unrelated result through a whole pass.
func TestMarshaledByteArgsDoNotForceSharedResultEncoding(t *testing.T) {
	smallBudget(t)
	maxWholeValues = 0
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		args := []countedBudgetByte{1}
		wantArgs := captureSize(args)
		// The result has only 18 distinct containers, regardless of its expanded encoding.
		// Computing main's size by recurrence avoids expanding it in the reference too.
		result := sharedMaps(17)
		wantResult := captureSize(map[string]any{"leaf": "v"})
		for range 17 {
			wantResult = 2*wantResult + len(`{"a":,"b":}`)
		}
		budgetByteCalls = 0
		bounded(t, func() {
			got := captureValueFields(map[string]any{"args": args, "result": result})
			if got.sizes["args"] != wantArgs || got.sizes["result"] != wantResult || budgetByteCalls != 1 {
				t.Errorf("sizes=%v, main args=%d result=%d; element calls=%d", got.sizes, wantArgs, wantResult, budgetByteCalls)
			}
		})
	}
}

var statefulByteCalls int

type statefulSizeByte uint8

func (statefulSizeByte) MarshalJSON() ([]byte, error) {
	statefulByteCalls++
	return compactJSON(strings.Repeat("x", statefulByteCalls))
}

func TestToolResultStatefulByteMarshalerMatchesMain(t *testing.T) {
	for _, spans := range []bool{false, true} {
		r := setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithEventRules(EventRules{
			Tools: map[string]ToolEventRule{"stateful": {Event: "stateful_result"}},
		}))
		statefulByteCalls = 0
		_, in := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
		in.RecordToolCalls(ToolCall{ID: "t", Name: "stateful", Result: []statefulSizeByte{1}, Error: Ptr(false)})
		in.End(EndOptions{})
		if got := r.props(t, "stateful_result")["result_size_bytes"]; got != 6 || statefulByteCalls != 2 {
			t.Errorf("spans=%t: size=%v calls=%d, main size=6 calls=2", spans, got, statefulByteCalls)
		}
	}
}

type quotedHTMLSize struct {
	Text string `json:"text,string"`
}

func TestQuotedHTMLLinearSizeMatchesMain(t *testing.T) {
	smallBudget(t)
	maxWholeValues = 0
	setupAI(t, WithEmitSpans(true))
	value := quotedHTMLSize{Text: "<>&\u2028\u2029\"\\\n\xff"}
	got := captureValue(value)
	if want := captureSize(value); got.size != want {
		t.Fatalf("size=%d, main=%d", got.size, want)
	}
	if !same(got.value, mainReport(value).value) {
		t.Fatal("quoted content changed")
	}
}

func TestNestedNilBytesLinearSizeMatchesMain(t *testing.T) {
	smallBudget(t)
	maxWholeValues = 0
	setupAI(t, WithEmitSpans(true))
	value := map[string]any{"bytes": []any{[]byte(nil), []byte{}, map[string]any{"nil": []byte(nil), "empty": []byte{}}}}
	got := captureValue(value)
	if want := captureSize(value); got.size != want {
		t.Fatalf("size=%d, main=%d", got.size, want)
	}
	resolved, _ := resolveCapture(value, nil, false, false)
	// Main resolves both nil and empty bytes to the empty base64 string.
	wantView := map[string]any{"bytes": []any{"", "", map[string]any{"nil": "", "empty": ""}}}
	if view := resolvedObject(resolved); !same(view, wantView) {
		t.Fatalf("MCP view=%v, main=%v", view, wantView)
	}
}

func sharedRawSizeValue(refs int) ([]any, json.RawMessage) {
	raw := json.RawMessage(`{"text":"` + strings.Repeat("x", 16<<10) + `"}`)
	values := make([]any, refs)
	for at := range values {
		values[at] = raw
	}
	return values, raw
}

func TestSharedRawMessageUnbudgetedResolveIsBounded(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	value, raw := sharedRawSizeValue(2048)
	bounded(t, func() {
		resolved, w := resolveCapture(value, nil, false, false)
		if w.memoHits < len(value)-1 || w.visits > 2*len(raw)+4*len(value) {
			t.Errorf("shared RawMessage rewalked: visits=%d memo hits=%d", w.visits, w.memoHits)
		}
		got := (&wholeSizes{layouts: w.layouts}).size(resolved, true)
		if want := 2 + len(value)*captureSize(raw) + len(value) - 1; got != want {
			t.Errorf("size=%d, main=%d", got, want)
		}
	})
}

func TestEmptyNamedBytesLinearSizeDoesNotSaturate(t *testing.T) {
	smallBudget(t)
	maxWholeValues = 0
	setupAI(t, WithEmitSpans(true))
	value := []any{[]markedByte{}}
	if got, want := captureValue(value).size, captureSize(value); got != want || want != 4 {
		t.Fatalf("size=%d, main=%d", got, want)
	}
}

func TestBudgetedContentResolveNeverEncodesDroppedLeaves(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	for name, value := range map[string]any{
		"leaf":   make([]countedBudgetByte, maxWalkNodes+1),
		"nested": map[string]any{"bytes": []countedBudgetByte{1}, "kept": "ok"},
	} {
		t.Run(name, func(t *testing.T) {
			budgetByteCalls = 0
			resolved, w := resolveCapture(value, nil, true, false)
			_, _ = w.contentWalk().strip(resolved)
			if budgetByteCalls != 0 || len(w.leafSizes) != 0 {
				t.Fatalf("content-only resolve encoded a dropped leaf: calls=%d sizes=%v", budgetByteCalls, w.leafSizes)
			}
		})
	}
}

// Bytes in a list are left out of every copy, as main left them out, whether the list is captured
// fresh or reused by a rule property from a report's copies, in both span modes and on both sides
// of the whole-value allowance.
func TestSeededByteItemsMatchMain(t *testing.T) {
	defer func(saved int) { maxWholeValues = saved }(maxWholeValues)
	cases := map[string]struct{ value, want any }{
		"array":         {[]any{[2]byte{1, 2}}, []any{}},
		"array pointer": {[]any{&[2]byte{3, 4}}, []any{}},
		"nil slice":     {[]any{[]byte(nil)}, []any{}},
		"empty slice":   {[]any{[]byte{}}, []any{}},
		"mixed":         {[]any{[]byte(nil), [2]byte{1, 2}, []byte{5}, 1, [0]byte{}}, []any{1}},
		"map values": {map[string]any{"a": [2]byte{1, 2}, "n": []byte(nil), "k": "v", "l": []any{[2]byte{1, 2}, []byte(nil), "x"}},
			map[string]any{"k": "v", "l": []any{"x"}}},
	}
	for _, spans := range []bool{false, true} {
		for _, limit := range []int{64 * maxWalkNodes, 0} {
			for name, c := range cases {
				t.Run(fmt.Sprintf("%s/spans=%t/limit=%d", name, spans, limit), func(t *testing.T) {
					maxWholeValues = limit
					r := setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{
						"t": {Event: "bytes_reused", Properties: func(_ map[string]any, result any) map[string]any { return map[string]any{"reused": result} }},
					}}))
					_, in := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					in.RecordToolCalls(ToolCall{ID: "t", Name: "t", Result: c.value, Error: Ptr(false)})
					in.End(EndOptions{})
					mcp := captureResolved(c.value, func(any) {})
					props, _ := capturePropertiesWithOmissions(map[string]any{"p": c.value})
					w := &walk{memo: mcp.memo, layouts: mcp.layouts}
					w.seed(reflect.ValueOf(c.value), mcp.whole, 0)
					seeded, _ := capturePropertiesWithOmissions(map[string]any{"p": c.value}, captureSeed{memo: mcp.memo, layouts: mcp.layouts})
					want := mustJSON(c.want)
					for site, got := range map[string]any{
						"rule property": r.props(t, "bytes_reused")["reused"],
						"tool result":   captureValueFields(map[string]any{"args": map[string]any{}, "result": c.value}).value.(map[string]any)["result"],
						"value":         captureValue(c.value).value,
						"content":       captureContent(c.value),
						"property":      props["p"],
						"MCP whole":     mcp.whole,
						"MCP seed":      seeded["p"],
					} {
						if got := mustJSON(got); got != want {
							t.Errorf("%s=%s, main %s", site, got, want)
						}
					}
				})
			}
		}
	}
}

// A tool result recorded on its own runs an app marshaler as often as main did within the
// allowance: main encoded the result, then each value of a map result again for its size.
func TestToolResultMarshalerCallsMatchMain(t *testing.T) {
	defer func(saved int) { maxWholeValues = saved }(maxWholeValues)
	cases := map[string]struct {
		result      any
		calls, size int
	}{
		"map":        {map[string]any{"a": []countedBudgetByte{1}}, 2, 11},
		"nested map": {map[string]any{"a": map[string]any{"b": []countedBudgetByte{1}}}, 2, 17},
		"two values": {map[string]any{"a": []countedBudgetByte{1}, "c": []countedBudgetByte{1, 2}}, 6, 25},
		"list":       {[]any{[]countedBudgetByte{1}}, 1, 7},
	}
	for _, spans := range []bool{false, true} {
		for _, limit := range []int{64 * maxWalkNodes, 0} {
			for name, c := range cases {
				t.Run(fmt.Sprintf("%s/spans=%t/limit=%d", name, spans, limit), func(t *testing.T) {
					maxWholeValues = limit
					r := setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithEventRules(EventRules{
						Tools: map[string]ToolEventRule{"t": {Event: "counted_result"}},
					}))
					_, in := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
					in.RecordToolCalls(ToolCall{ID: "t", Name: "t"})
					budgetByteCalls = 0
					in.RecordToolResult("t", ToolResult{Result: c.result, Error: Ptr(false)})
					in.End(EndOptions{})
					if got := r.props(t, "counted_result")["result_size_bytes"]; got != c.size {
						t.Errorf("size=%v, main %d", got, c.size)
					}
					// Past the allowance the bounded fallback encodes each distinct leaf once instead.
					if limit > 0 && budgetByteCalls != c.calls {
						t.Errorf("marshaler calls=%d, main %d", budgetByteCalls, c.calls)
					}
				})
			}
		}
	}
}

// deepThenShallowRaw is an MCP error result whose structuredContent RawMessage is first reached
// under "a", depth maps deep. With distinct that place holds its own copy of the bytes: main
// decoded a RawMessage at each place it was reached, at that place's depth, so both read the same.
func deepThenShallowRaw(depth int, distinct bool) map[string]any {
	raw := json.RawMessage(`{"statusCode":429}`)
	var deep any = raw
	if distinct {
		deep = append(json.RawMessage(nil), raw...)
	}
	for range depth {
		deep = map[string]any{"d": deep}
	}
	return map[string]any{"a": deep, "isError": true, "structuredContent": raw,
		"content": []any{map[string]any{"type": "text", "text": "x"}}}
}

// A RawMessage the depth cap cuts where it is first reached keeps its whole value where it is
// reached shallow: the MCP classification, size and rule input, and a tool call's sizes and copy,
// are main's, those of the same result with a separate copy at each place.
func TestRawMessageMemoKeepsShallowValue(t *testing.T) {
	mcpCall := func(t *testing.T, name string, result any) (props map[string]any, seen, property any) {
		t.Helper()
		rule := EventRules{Tools: map[string]ToolEventRule{"t": {Event: "t_called",
			When:       func(_ map[string]any, result any) bool { seen = result; return true },
			Properties: func(_ map[string]any, result any) map[string]any { return map[string]any{"r": result} }}}}
		s := workspaceServer(name, nil)
		r := wrap(t, s, Options{EventRules: rule})
		w, _ := instances.get(s)
		rc := w.begin(mcpbridge.Request{Ctx: context.Background(), RegisteredTools: []mcpbridge.Tool{{Name: "t", Schema: map[string]any{"type": "object"}}}})
		rc.ToolCall("t", nil, false, nil, "")
		rc.ToolDone(mcpbridge.Outcome{Result: result})
		return r.props(t, "mcp_tool_called"), seen, r.props(t, "t_called")["r"]
	}
	for _, spans := range []bool{false, true} {
		for _, depth := range []int{29, 30, 31} {
			t.Run(fmt.Sprintf("spans=%t/depth=%d", spans, depth), func(t *testing.T) {
				setupAI(t, WithEmitSpans(spans))
				name := fmt.Sprintf("raw-depth-%t-%d", spans, depth)
				got, seen, property := mcpCall(t, name, deepThenShallowRaw(depth, false))
				want, wantSeen, wantProperty := mcpCall(t, name+"-distinct", deepThenShallowRaw(depth, true))
				if got["error_type"] != "rate_limit" || got["is_error_result"] != true {
					t.Errorf("MCP error_type=%v is_error_result=%v, main rate_limit true", got["error_type"], got["is_error_result"])
				}
				for _, k := range []string{"error_type", "is_error_result", "result_size_bytes", "result_content_types"} {
					if !same(got[k], want[k]) {
						t.Errorf("MCP %s=%v, main %v", k, got[k], want[k])
					}
				}
				if m, _ := seen.(map[string]any); m["statusCode"] != float64(429) || !same(seen, wantSeen) || !same(property, wantProperty) {
					t.Errorf("rule saw %v and kept %v, main %v and %v", seen, property, wantSeen, wantProperty)
				}
				// A tool call's holder reaches the result two levels deeper.
				holder := func(distinct bool) map[string]any {
					return map[string]any{"args": map[string]any{}, "result": deepThenShallowRaw(depth, distinct)}
				}
				fields, wantFields := captureValueFields(holder(false)), captureValueFields(holder(true))
				if fields.size != wantFields.size || !same(fields.sizes, wantFields.sizes) || !same(fields.value, wantFields.value) {
					t.Errorf("tool call sizes=%d %v, main %d %v", fields.size, fields.sizes, wantFields.size, wantFields.sizes)
				}
				value, wantValue := captureValue(deepThenShallowRaw(depth, false)), captureValue(deepThenShallowRaw(depth, true))
				if value.size != wantValue.size || !same(value.value, wantValue.value) {
					t.Errorf("size=%d, main %d", value.size, wantValue.size)
				}
			})
		}
	}
}

// Past the allowance a shared list of nil RawMessages (empty once resolved in legacy mode) and a
// shared map of them (empty in both modes) hold every left-out value in their layout. Its work is
// done once, not at every reference, and the size is still main's.
func TestSharedEmptyResolvedLayoutIsSizedOnce(t *testing.T) {
	// A fresh empty literal owns no allocation (zero-capacity slices may share one address), so it
	// never takes another value's identity; an empty map or list that owns one keeps its own.
	for _, v := range []any{[]any{}, []any(nil), make([]any, 0), map[string]any(nil), []byte{}, byteArray{}} {
		if _, ok := treeIdentity(v); ok {
			t.Errorf("%#v has an identity", v)
		}
	}
	for _, v := range []any{make([]any, 0, 1), map[string]any{}} {
		if _, ok := treeIdentity(v); !ok {
			t.Errorf("%#v has no identity", v)
		}
	}
	smallBudget(t)
	const refs, items = 1000, 5000
	nilMap := make(map[string]json.RawMessage, items)
	for n := range items {
		nilMap[fmt.Sprint(n)] = nil
	}
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for name, shared := range map[string]any{"list": make([]json.RawMessage, items), "map": nilMap} {
			t.Run(fmt.Sprintf("%s/spans=%t", name, spans), func(t *testing.T) {
				value := make([]any, refs)
				for n := range value {
					value[n] = shared
				}
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				size := captureValue(value).size
				runtime.ReadMemStats(&after)
				// Main's encoding of the list, by recurrence so the reference never expands it.
				if want := 2 + refs*captureSize(shared) + refs - 1; size != want {
					t.Errorf("size=%d, main %d", size, want)
				}
				// Allocations stand in for the work: they follow the shared value's items, not its references.
				if n := after.Mallocs - before.Mallocs; n > 100*items {
					t.Errorf("%d allocations: the layout is read at every reference", n)
				}
			})
		}
	}
}

// leftOutValue is a map, or a struct pointer, of n nil RawMessages, which encoding/json writes as
// null and the capture leaves out in both modes; with kept it also holds one entry the capture keeps.
func leftOutValue(kind string, n int, kept bool) any {
	if kind == "map" {
		m := make(map[string]any, n+1)
		for i := range n {
			m[fmt.Sprintf("a%03d", i)] = json.RawMessage(nil)
		}
		if kept {
			m["z"] = "kept"
		}
		return m
	}
	fields := make([]reflect.StructField, n+1)
	for i := range n {
		fields[i] = reflect.StructField{Name: fmt.Sprintf("A%03d", i), Type: rawMessageType, Tag: reflect.StructTag(fmt.Sprintf(`json:"a%03d"`, i))}
	}
	fields[n] = reflect.StructField{Name: "Z", Type: reflect.TypeFor[string](), Tag: `json:"z,omitempty"`}
	v := reflect.New(reflect.StructOf(fields))
	if kept {
		v.Elem().Field(n).SetString("kept")
	}
	return v.Interface()
}

// references is refs references to one value build makes, or with distinct to a new one each.
func references(build func() any, refs int, distinct bool) []any {
	out := make([]any, refs)
	shared := build()
	for i := range out {
		out[i] = shared
		if distinct {
			out[i] = build()
		}
	}
	return out
}

// A shared map or struct that left many entries out is ordered once: its first reference counts
// them and the others copy only the entries it holds, so one kept entry costs its copy at each
// reference, not the entries left out. Content, sizes and cuts are those of the same value with
// a separate copy at each reference.
func TestSharedMapLayoutIsRebuiltOnce(t *testing.T) {
	const refs, leftOut = 250, 300
	allocated := func(value []any) uint64 {
		captureContent(value) // a new struct type's field cache is built once, outside the measure
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		captureContent(value)
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		for _, kind := range []string{"map", "struct"} {
			build := func(kept bool) func() any { return func() any { return leftOutValue(kind, leftOut, kept) } }
			t.Run(fmt.Sprintf("%s/spans=%t", kind, spans), func(t *testing.T) {
				none, one := allocated(references(build(false), refs, false)), allocated(references(build(true), refs, false))
				if one > none+refs*1024 {
					t.Errorf("%d bytes for %d references with one kept entry, %d with none: the layout is rebuilt at each", one, refs, none)
				}
				shared, distinct := references(build(true), refs, false), references(build(true), refs, true)
				if got, want := captureValue(shared), captureValue(distinct); got.size != want.size || !same(got.value, want.value) {
					t.Errorf("size=%d, separate copies %d", got.size, want.size)
				}
				fields := captureValueFields(map[string]any{"args": shared, "result": shared})
				want := captureValueFields(map[string]any{"args": distinct, "result": references(build(true), refs, true)})
				if fields.size != want.size || !same(fields.sizes, want.sizes) || !same(fields.value, want.value) {
					t.Errorf("field sizes=%d %v, separate copies %d %v", fields.size, fields.sizes, want.size, want.sizes)
				}
			})
			// Past the budget the cut falls where it falls when only the first reference leaves entries out.
			t.Run(fmt.Sprintf("%s/spans=%t/cut", kind, spans), func(t *testing.T) {
				smallBudget(t)
				shared := references(build(true), 2*maxWalkNodes, false)
				first := append([]any{shared[0]}, references(func() any { return map[string]any{"z": "kept"} }, len(shared)-1, false)...)
				got, want := captureValue(shared).value, captureValue(first).value
				if n := len(got.([]any)); n >= len(shared) || !same(got, want) {
					t.Errorf("%d references kept, %d with the entries left out once", n, len(want.([]any)))
				}
			})
		}
	}
}

// Past the allowance a byte array that pointers share is encoded once, not at each reference.
func TestSharedByteArrayIsEncodedOncePastCap(t *testing.T) {
	whole := maxWholeValues
	maxWholeValues = 1000
	t.Cleanup(func() { maxWholeValues = whole })
	array := &[4096]byte{1, 2, 3}
	refs := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = array
		}
		return out
	}
	// Counts encodes, not bytes: a miss in encoding/json's buffer pool adds tens of KB to a run.
	encodes := func(value []any) int64 {
		var n atomic.Int64
		observe := func(v any) {
			switch x := v.(type) {
			case [4096]byte, *[4096]byte:
				n.Add(1)
			case byteArray:
				if len(x) == len(array) {
					n.Add(1)
				}
			}
		}
		encodeObserver.Store(&observe)
		defer encodeObserver.Store(nil)
		captureValue(value)
		return n.Load()
	}
	for _, spans := range []bool{false, true} {
		setupAI(t, WithEmitSpans(spans))
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			two, many := refs(2), refs(32)
			for _, value := range [][]any{two, many} {
				if got, want := captureValue(value).size, captureSize(value); got != want {
					t.Errorf("%d references: size=%d, main %d", len(value), got, want)
				}
			}
			// Exactly once: none would mean the whole list was encoded, which the observer can't see into.
			few, lots := encodes(two), encodes(many)
			if few != 1 || lots != 1 {
				t.Errorf("array encoded %d times for 32 references, %d for 2: the array is encoded at each", lots, few)
			}
		})
	}
}

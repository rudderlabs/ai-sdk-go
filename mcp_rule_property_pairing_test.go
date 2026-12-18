package rudderstackai

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rudderlabs/ai-sdk-go/internal/mcpbridge"
)

// ruleSeedProperties is recordObservedRuleSeed that also fails when an event holds the marker.
func ruleSeedProperties(t *testing.T, structured any, delivered any, properties func(args map[string]any, result any) map[string]any) map[string]any {
	t.Helper()
	rule := ToolEventRule{Event: "looked_up", Properties: properties}
	props := recordObservedRuleSeed(t, &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}, StructuredContent: structured}, rule, delivered)
	if all := mustJSON(props); strings.Contains(all, "PRIVATE_CANARY") {
		t.Errorf("the declared event holds PRIVATE_CANARY: %s", all)
	}
	return props
}

type pairingTextKey struct{ name string }

func (k pairingTextKey) MarshalText() ([]byte, error) { return []byte(k.name), nil }

type pairingCounted struct {
	label string
	calls int
}

func (v *pairingCounted) MarshalJSON() ([]byte, error) {
	v.calls++
	return json.Marshal(map[string]string{"label": fmt.Sprintf("%s-%d", v.label, v.calls)})
}

// C8: a map whose keys MarshalText names is reused whole, so the serializers under it run once.
func TestObservedMCPRuleTextKeyedMapRunsOnce(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithEmitSpans(spans))
		value := &pairingCounted{label: "v"}
		keyed := map[pairingTextKey]any{{"k"}: value}
		props := ruleSeedProperties(t, map[string]any{"m": keyed}, nil, func(map[string]any, any) map[string]any {
			return map[string]any{"m": keyed}
		})
		if got := mustJSON(props["m"]); got != `{"k":{"label":"v-1"}}` || value.calls != 1 {
			t.Errorf("m = %s, calls = %d; want the delivered value from one call", got, value.calls)
		}
	})
}

type pairingZeroProbe struct{ calls *int }

func (p pairingZeroProbe) IsZero() bool {
	*p.calls++
	return false
}

// D6: a rule that sends no properties walks nothing of the handler's result: its IsZero runs as
// often as without a rule.
func TestObservedMCPRuleWithoutPropertiesWalksNothing(t *testing.T) {
	setupAI(t)
	count := func(rule *ToolEventRule, sends bool) int {
		calls := 0
		rows := make([]any, 1_000)
		for n := range rows {
			rows[n] = map[string]any{"n": n}
		}
		structured := &struct {
			Probe pairingZeroProbe `json:"probe,omitzero"`
			Rows  []any            `json:"rows"`
		}{pairingZeroProbe{&calls}, rows}
		server := mcp.NewServer(&mcp.Implementation{Name: "no-walk", Version: "1"}, nil)
		server.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}, StructuredContent: structured}, nil
		})
		opts := Options{CaptureContent: true}
		if rule != nil {
			opts.EventRules = EventRules{Tools: map[string]ToolEventRule{"lookup": *rule}}
		}
		recorder := wrap(t, server, opts)
		callTool(t, connectMaybeObserved(t, server, true), "lookup", nil, nil)
		recorder.wait(t, "mcp_tool_called", 1)
		if sends {
			recorder.wait(t, "looked_up", 1)
		}
		return calls
	}
	baseline := count(nil, false)
	for name, rule := range map[string]ToolEventRule{
		"event only":   {Event: "looked_up"},
		"when accepts": {Event: "looked_up", When: func(map[string]any, any) bool { return true }},
	} {
		if got := count(&rule, true); got != baseline || got == 0 {
			t.Errorf("%s: IsZero calls = %d, want the %d of a call without a rule", name, got, baseline)
		}
	}
}

// D7: native bytes and numbers in the handler's result are not walked one by one, so what
// follows them is still paired within the node budget.
func TestObservedMCPRuleSkipsScalarLists(t *testing.T) {
	setupAI(t)
	smallBudget(t)
	user := map[string]any{"name": "Ada"}
	structured := &struct {
		Bytes   []byte         `json:"bytes"`
		Numbers []float64      `json:"numbers"`
		User    map[string]any `json:"user"`
	}{make([]byte, maxWalkNodes+1), make([]float64, maxWalkNodes+1), user} // each list alone is over the node budget
	props := ruleSeedProperties(t, structured, nil, func(map[string]any, any) map[string]any {
		return map[string]any{"user": user}
	})
	if got := mustJSON(props["user"]); got != `{"name":"Ada"}` {
		t.Errorf("user = %s, want the delivered user", got)
	}
}

type pairingText string

func (v *pairingText) MarshalJSON() ([]byte, error) { return json.Marshal(string(*v)) }

type pairingEmpty struct{}

func (*pairingEmpty) MarshalJSON() ([]byte, error) { return []byte(`"PRIVATE_CANARY"`), nil }

type pairingList []string

func (pairingList) MarshalJSON() ([]byte, error) { return []byte(`"PRIVATE_CANARY"`), nil }

// E5: a serializer the middleware replaced sends the delivered value, also when its receiver has
// no size or its list no capacity.
func TestObservedMCPRuleKeepsDeliveredSerializerValue(t *testing.T) {
	text := pairingText("PRIVATE_CANARY")
	for name, value := range map[string]any{"pointer": &text, "zero size": &pairingEmpty{}, "zero capacity": pairingList{}} {
		t.Run(name, func(t *testing.T) {
			eachSpans(t, func(t *testing.T, spans bool) {
				setupAI(t, WithEmitSpans(spans))
				props := ruleSeedProperties(t, map[string]any{"v": value}, map[string]any{"v": "PUBLIC"}, func(map[string]any, any) map[string]any {
					return map[string]any{"v": value}
				})
				if props["v"] != "PUBLIC" {
					t.Errorf("v = %v, want PUBLIC", props["v"])
				}
			})
		})
	}
}

// M11: a handler map the result holds under two keys stays paired when middleware removes one of
// them, whichever key the walk meets first.
func TestObservedMCPRuleSharedHandlerMapStaysPaired(t *testing.T) {
	setupAI(t)
	for range 32 {
		shared := map[string]any{"child": map[string]any{"name": "public", "internal": "PRIVATE_CANARY"}}
		props := ruleSeedProperties(t, map[string]any{"left": shared, "right": shared},
			map[string]any{"right": map[string]any{"child": map[string]any{"name": "public"}}},
			func(map[string]any, any) map[string]any {
				return map[string]any{"shared": shared, "child": shared["child"]}
			})
		if got := mustJSON(props["shared"]); got != `{"child":{"name":"public"}}` {
			t.Fatalf("shared = %s, want the delivered copy on every run", got)
		}
		if got := mustJSON(props["child"]); got != `{"name":"public"}` {
			t.Fatalf("child = %s, want the delivered copy on every run", got)
		}
	}
}

// M12: an unchanged item whose Go and wire shapes differ keeps its delivered copy.
func TestObservedMCPRuleKeepsUnchangedWireShapes(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithEmitSpans(spans))
		nested := map[string]any{"keep": true}
		item := map[string]any{
			"struct": &struct {
				Empty  string         `json:"empty,omitempty"`
				Zero   int            `json:"zero,omitzero"`
				Quote  int            `json:"quote,string"`
				Nested map[string]any `json:"nested"`
			}{Quote: 42, Nested: nested},
			"float32": float32(0.1),
			"slice":   []string(nil),
			"map":     map[string]int(nil),
		}
		props := ruleSeedProperties(t, []any{item}, nil, func(map[string]any, any) map[string]any {
			return map[string]any{"item": item, "nested": nested}
		})
		if got, want := mustJSON(props["item"]), `{"float32":0.1,"map":null,"slice":null,"struct":{"nested":{"keep":true},"quote":"42"}}`; got != want {
			t.Errorf("item = %s, want %s", got, want)
		}
		if got := mustJSON(props["nested"]); got != `{"keep":true}` {
			t.Errorf("nested = %s, want the delivered copy", got)
		}
	})
}

// M16: the rule's own decoded arguments and result are SDK copies, so its edits to them are sent
// as made.
func TestObservedMCPRuleEditsToDecodedInputsAreSent(t *testing.T) {
	setupAI(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "decoded", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}, StructuredContent: map[string]any{"user": map[string]any{"name": "Ada", "ssn": "123"}}}, nil
	})
	rule := ToolEventRule{Event: "looked_up", Properties: func(args map[string]any, result any) map[string]any {
		args["query"] = "edited"
		user := result.(map[string]any)["user"].(map[string]any)
		delete(user, "ssn")
		user["name"] = "changed"
		return map[string]any{"sent_args": args, "sent_user": user}
	}}
	recorder := wrap(t, server, Options{CaptureContent: true, EventRules: EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}})
	callTool(t, connectMaybeObserved(t, server, true), "lookup", map[string]any{"query": "original"}, nil)
	props := recorder.wait(t, "looked_up", 1)[0].Properties
	if got := mustJSON(props["sent_args"]); got != `{"query":"edited"}` {
		t.Errorf("sent_args = %s, want the rule's edit", got)
	}
	if got := mustJSON(props["sent_user"]); got != `{"name":"changed"}` {
		t.Errorf("sent_user = %s, want the rule's edits", got)
	}
}

// M17: past the pairing node budget, a returned object the SDK cannot place is left out; one it
// paired, and a plain value, are still sent.
func TestObservedMCPRulePastThePairingBudget(t *testing.T) {
	smallBudget(t)
	setupAI(t)
	items := make([]any, 2*maxWalkNodes)
	for n := range items {
		items[n] = map[string]any{"n": n}
	}
	early, late := items[0], map[string]any{"secret": "PRIVATE_CANARY"}
	delivered := append(append([]any{}, items...), map[string]any{"public": "ok"})
	props := ruleSeedProperties(t, append(items, late), delivered, func(map[string]any, any) map[string]any {
		return map[string]any{"early": early, "late": late, "built": map[string]any{"new": true}, "count": 3}
	})
	if got := mustJSON(props["early"]); got != `{"n":0}` {
		t.Errorf("early = %s, want its delivered copy", got)
	}
	if props["count"] == nil {
		t.Error("the plain property was left out")
	}
	for _, name := range []string{"late", "built"} {
		if value, present := props[name]; present {
			t.Errorf("%s = %s, want it left out", name, mustJSON(value))
		}
	}
}

// M18: without an observed write there is no delivered copy: the handler's value is sent, minus
// the keys the rule deleted.
func TestUnobservedMCPRuleSendsHandlerValueMinusDeletions(t *testing.T) {
	setupAI(t)
	user := map[string]any{"name": "Ada", "ssn": "123", "plan": "free"}
	server := mcp.NewServer(&mcp.Implementation{Name: "unobserved", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}, StructuredContent: map[string]any{"user": user}}, nil
	})
	rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
		delete(user, "ssn")
		user["plan"] = "changed"
		return map[string]any{"person": user}
	}}
	recorder := wrap(t, server, Options{CaptureContent: true, EventRules: EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}})
	callTool(t, connectMaybeObserved(t, server, false), "lookup", nil, nil)
	if got, want := mustJSON(recorder.wait(t, "looked_up", 1)[0].Properties["person"]), `{"name":"Ada","plan":"free"}`; got != want {
		t.Errorf("person = %s, want %s", got, want)
	}
}

// A handler container under a key or item with nothing delivered behind it is left out, also when
// it is reached through a struct or a pointer.
func TestObservedMCPRuleWithholdsUndeliveredContainers(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithEmitSpans(spans))
		contact := map[string]any{"email": "PRIVATE_CANARY"}
		tags := []any{map[string]any{"tag": "PRIVATE_CANARY"}}
		note := "PRIVATE_CANARY"
		structured := &struct {
			ID      string         `json:"id"`
			Profile map[string]any `json:"profile"`
			Tags    []any          `json:"tags"`
			Note    *string        `json:"note"`
		}{"a", map[string]any{"contact": contact, "none": []any{}}, tags, &note}
		props := ruleSeedProperties(t, structured, map[string]any{"id": "a", "tags": []any{}}, func(map[string]any, any) map[string]any {
			return map[string]any{"contact": contact, "tag": tags[0], "note": &note, "wrapped": map[string]any{"contact": contact}, "id": structured.ID, "empty": []any{}}
		})
		// An undelivered empty list withholds nothing: every empty list has its address.
		if props["id"] != "a" || mustJSON(props["empty"]) != "[]" {
			t.Errorf("id = %v, empty = %s; want the plain value and the rule's own empty list sent", props["id"], mustJSON(props["empty"]))
		}
		for _, name := range []string{"contact", "tag", "note", "wrapped"} {
			if value, present := props[name]; present {
				t.Errorf("%s = %s, want it left out", name, mustJSON(value))
			}
		}
	})
}

// A When that detaches a handler object does not hide it from the pairing: the object the rule
// then returns is still sent as delivered.
func TestObservedMCPRulePairsBeforeWhen(t *testing.T) {
	setupAI(t)
	user := map[string]any{"name": "Ada", "ssn": "PRIVATE_CANARY"}
	handler := map[string]any{"user": user}
	rule := ToolEventRule{Event: "looked_up",
		When:       func(map[string]any, any) bool { delete(handler, "user"); return true },
		Properties: func(map[string]any, any) map[string]any { return map[string]any{"person": user} },
	}
	props := recordObservedRuleSeed(t, &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}, StructuredContent: handler},
		rule, map[string]any{"user": map[string]any{"name": "Ada", "ssn": "***"}})
	if got, want := mustJSON(props["person"]), `{"name":"Ada","ssn":"***"}`; got != want {
		t.Errorf("person = %s, want %s", got, want)
	}
}

type pairingWrapper struct {
	Child  map[string]any
	hidden []any
	calls  int
}

func (w *pairingWrapper) MarshalJSON() ([]byte, error) {
	w.calls++
	return []byte(`{"public":true}`), nil
}

type pairingValueWrapper struct{ Child map[string]any }

func (pairingValueWrapper) MarshalJSON() ([]byte, error) { return []byte(`{"public":true}`), nil }

func TestObservedMCPRuleRejectingWhenSkipsWithheldSubtrees(t *testing.T) {
	recorder := setupAI(t)
	measure := func(private, removed map[string]any) float64 {
		original := &mcp.CallToolResult{StructuredContent: map[string]any{
			"wrapped": &pairingWrapper{Child: private}, "removed": removed,
		}}
		out := mcpbridge.Outcome{Result: map[string]any{"structuredContent": map[string]any{
			"wrapped": map[string]any{"public": true},
		}}}
		rule := ToolEventRule{Event: "looked_up",
			When: func(map[string]any, any) bool { return false },
			Properties: func(map[string]any, any) map[string]any {
				t.Fatal("Properties ran after a rejecting When")
				return nil
			},
		}
		return testing.AllocsPerRun(3, func() {
			rc := &reqCtx{opts: &options{Options: Options{Analytics: recorder}, rules: map[string]ToolEventRule{"lookup": rule}},
				toolName: "lookup", rawToolName: "lookup", tool: &toolState{registered: true}}
			rc.toolDoneSeed(out, original, false)
		})
	}
	empty, wide := map[string]any{}, map[string]any{}
	for index := range 2_000 {
		wide[fmt.Sprint(index)] = map[string]any{"secret": "PRIVATE_CANARY"}
	}
	baseline := measure(empty, empty)
	for name, allocs := range map[string]float64{"serializer fields": measure(wide, empty), "removed key": measure(empty, wide)} {
		if extra := allocs - baseline; extra > 100 {
			t.Errorf("%s: %.0f extra allocations before a rejecting When", name, extra)
		}
	}
}

func TestObservedMCPRuleWithholdsNonJSONStructFields(t *testing.T) {
	setupAI(t)
	handler := &struct {
		Hidden  map[string]any `json:"-"`
		private map[string]any
		Public  map[string]any `json:"public"`
	}{map[string]any{"secret": "PRIVATE_CANARY"}, map[string]any{"secret": "PRIVATE_CANARY"}, map[string]any{"keep": true}}
	props := ruleSeedProperties(t, handler, nil, func(map[string]any, any) map[string]any {
		return map[string]any{"hidden": handler.Hidden, "private": handler.private, "public": handler.Public}
	})
	for _, name := range []string{"hidden", "private"} {
		if _, present := props[name]; present {
			t.Errorf("%s was sent", name)
		}
	}
	if got := mustJSON(props["public"]); got != `{"keep":true}` {
		t.Errorf("public = %s, want the delivered map", got)
	}
}

func TestObservedMCPPairingBudgetsAddedKeys(t *testing.T) {
	smallBudget(t)
	setupAI(t)
	handler := map[string]any{}
	delivered := make(map[string]any, 2_000)
	for index := range 2_000 {
		delivered[fmt.Sprint(index)] = true
	}
	props := ruleSeedProperties(t, map[string]any{"value": handler}, map[string]any{"value": delivered}, func(map[string]any, any) map[string]any {
		return map[string]any{"value": handler, "kept": true}
	})
	if _, present := props["value"]; present || props["kept"] != true {
		t.Fatalf("value present = %t, kept = %v; want only kept", present, props["kept"])
	}
}

// What a handler value with an app serializer holds was not delivered: only its output was. The
// value itself keeps its delivered output, as an unchanged content block does.
func TestObservedMCPRuleWithholdsValuesUnderSerializers(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithEmitSpans(spans))
		wrapped := &pairingWrapper{Child: map[string]any{"secret": "PRIVATE_CANARY"}, hidden: []any{map[string]any{"secret": "PRIVATE_CANARY"}}}
		byValue := pairingValueWrapper{Child: map[string]any{"secret": "PRIVATE_CANARY"}}
		text := &mcp.TextContent{Text: "done"}
		rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
			return map[string]any{"child": wrapped.Child, "hidden": wrapped.hidden[0], "by_value": byValue.Child, "wrapped": wrapped, "block": text}
		}}
		props := recordObservedRuleSeed(t, &mcp.CallToolResult{Content: []mcp.Content{text}, StructuredContent: map[string]any{"wrapped": wrapped, "by_value": byValue}}, rule, nil)
		for _, name := range []string{"child", "hidden", "by_value"} {
			if value, present := props[name]; present {
				t.Errorf("%s = %s, want it left out", name, mustJSON(value))
			}
		}
		if got := mustJSON(props["wrapped"]); got != `{"public":true}` || wrapped.calls != 1 {
			t.Errorf("wrapped = %s after %d calls, want its delivered output from the one write", got, wrapped.calls)
		}
		if got := mustJSON(props["block"]); got != `{"text":"done","type":"text"}` {
			t.Errorf("block = %s, want the delivered text block", got)
		}
	})
}

// A handler object or list delivered as a scalar, the other container type or null has no delivered
// counterpart: it is left out.
func TestObservedMCPRuleWithholdsContainerDeliveredAsAnotherShape(t *testing.T) {
	setupAI(t)
	for name, tc := range map[string]struct{ user, team any }{
		"scalar":          {"redacted", "redacted"},
		"other container": {[]any{"redacted"}, map[string]any{"redacted": true}},
		"null":            {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			user, team := map[string]any{"ssn": "PRIVATE_CANARY"}, []any{map[string]any{"ssn": "PRIVATE_CANARY"}}
			member := map[string]any{"ssn": "PRIVATE_CANARY"}
			owner := &struct{ SSN string }{"PRIVATE_CANARY"}
			props := ruleSeedProperties(t, map[string]any{"users": []any{member}, "user": user, "team": team, "owner": owner},
				map[string]any{"users": []any{"redacted"}, "user": tc.user, "team": tc.team, "owner": tc.user},
				func(map[string]any, any) map[string]any {
					return map[string]any{"member": member, "user": user, "team": team, "owner": owner, "kept": true}
				})
			if props["kept"] != true {
				t.Error("the plain property was left out")
			}
			for _, name := range []string{"member", "user", "team", "owner"} {
				if value, present := props[name]; present {
					t.Errorf("%s = %s, want it left out", name, mustJSON(value))
				}
			}
		})
	}
}

func TestObservedMCPRuleWithholdsFirstMismatchedAlias(t *testing.T) {
	setupAI(t)
	shared := map[string]any{"secret": "PRIVATE_CANARY"}
	props := ruleSeedProperties(t, []any{shared, shared}, []any{"redacted", map[string]any{"secret": "masked"}},
		func(map[string]any, any) map[string]any { return map[string]any{"shared": shared} })
	if value, present := props["shared"]; present {
		t.Errorf("shared = %s, want the first mismatched alias withheld", mustJSON(value))
	}
}

// The pairing stops at the node budget: a long handler list or map with nothing delivered behind
// it is not walked to its end.
func TestObservedMCPPairingStopsAtTheBudget(t *testing.T) {
	smallBudget(t)
	shared := map[string]any{"k": "v"}
	list, keyed := make([]any, 1_000_000), make(map[int]any, 200_000)
	for n := range list {
		list[n] = shared
	}
	for n := range 200_000 {
		keyed[n] = shared
	}
	wrapped := &pairingWrapper{hidden: list}
	for name, tc := range map[string]struct{ handler, delivered any }{
		"shorter list":     {list, []any{}},
		"emptied map":      {keyed, map[string]any{}},
		"under serializer": {wrapped, map[string]any{"public": true}},
	} {
		w := &walk{memo: map[visit]any{}, pairing: true}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		w.seed(reflect.ValueOf(tc.handler), tc.delivered, 0)
		runtime.ReadMemStats(&after)
		// Reading a map entry allocates, so the count shows a loop that ran on past the budget.
		if mallocs := after.Mallocs - before.Mallocs; !w.unplaced || w.nodes > maxWalkNodes || mallocs > 20*uint64(maxWalkNodes) {
			t.Errorf("%s: unplaced = %t after %d visits and %d allocations, want the walk stopped at %d", name, w.unplaced, w.nodes, mallocs, maxWalkNodes)
		}
	}
}

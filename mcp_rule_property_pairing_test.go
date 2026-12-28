package rudderstackai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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

type pairingRows struct {
	rows  any
	calls *int
}

func (value pairingRows) MarshalJSON() ([]byte, error) {
	*value.calls++
	return json.Marshal(map[string]any{"rows": value.rows})
}

func TestMCPRuleBoxedStructuredSerializerUsesReportOutput(t *testing.T) {
	type namedRows []map[string]any
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachSpans(t, func(t *testing.T, spans bool) {
			for _, transport := range []string{"memory", "io", "stdio"} {
				t.Run(transport, func(t *testing.T) {
					setupAI(t, WithEmitSpans(spans))
					calls, atWhen := 0, 0
					var value any = pairingRows{namedRows{{"public": "PUBLIC", "type": "image", "data": "PRIVATE_CANARY"}}, &calls}
					server := mcp.NewServer(&mcp.Implementation{Name: "rows", Version: "1"}, nil)
					server.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{StructuredContent: value}, nil
					})
					rule := ToolEventRule{Event: "looked_up", When: func(map[string]any, any) bool {
						atWhen = calls
						return true
					}, Properties: func(map[string]any, any) map[string]any {
						return map[string]any{"picked": map[string]any{"item": value}}
					}}
					rec := wrap(t, server, Options{CaptureContent: capture, EventRules: EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}})
					connect := connectObservedRuleStdio
					if transport != "stdio" {
						connect = func(t *testing.T, server *mcp.Server) *mcp.ClientSession {
							return connectMaybeObserved(t, server, transport == "io")
						}
					}
					callTool(t, connect(t, server), "lookup", nil, nil)
					props := rec.wait(t, "looked_up", 1)[0].Properties
					want := `{}`
					wantCalls := 1
					if transport == "memory" {
						want = `{"item":{"rows":[{"public":"PUBLIC","type":"image"}]}}`
						wantCalls = 2
					}
					if got := mustJSON(props["picked"]); got != want || atWhen != 1 || calls != wantCalls {
						t.Errorf("picked = %s, serializer calls before/after when = %d/%d; want %s and no repeat", got, atWhen, calls, want)
					}
				})
			}
		})
	})
}

// Omission must not run the serializers that already ran on the write.
func TestObservedMCPRuleTextKeyedMapRunsOnce(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithEmitSpans(spans))
		value := &pairingCounted{label: "v"}
		keyed := map[pairingTextKey]any{{"k"}: value}
		props := ruleSeedProperties(t, map[string]any{"m": keyed}, nil, func(map[string]any, any) map[string]any {
			return map[string]any{"m": keyed}
		})
		if got := mustJSON(props["m"]); got != `{"k":{"label":"v-1"}}` || value.calls != 1 {
			t.Errorf("m = %s, calls = %d; want delivered opaque output after one call", got, value.calls)
		}
	})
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
	props := ruleSeedProperties(t, structured, map[string]any{"user": user}, func(map[string]any, any) map[string]any {
		return map[string]any{"user": user}
	})
	if got := mustJSON(props["user"]); got != `{"name":"Ada"}` {
		t.Errorf("user = %s, want the delivered user", got)
	}
}

func TestObservedMCPRuleOmitsSharedHandlerMap(t *testing.T) {
	setupAI(t)
	for range 32 {
		shared := map[string]any{"child": map[string]any{"name": "public", "internal": "PRIVATE_CANARY"}}
		props := ruleSeedProperties(t, map[string]any{"left": shared, "right": shared},
			map[string]any{"right": map[string]any{"child": map[string]any{"name": "public"}}},
			func(map[string]any, any) map[string]any {
				return map[string]any{"shared": shared, "child": shared["child"]}
			})
		if props["shared"] != nil || props["child"] != nil {
			t.Fatalf("shared map or descendant was sent: %v", props)
		}
	}
}

func TestObservedMCPRuleEditsToDecodedResultAreIntersected(t *testing.T) {
	setupAI(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "decoded", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}, StructuredContent: map[string]any{"user": map[string]any{"name": "Ada", "ssn": "123"}}}, nil
	})
	rule := ToolEventRule{Event: "looked_up", When: func(args map[string]any, result any) bool {
		return args["query"] == "original" && result.(map[string]any)["user"] != nil
	}, Properties: func(args map[string]any, result any) map[string]any {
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
	if got := mustJSON(props["sent_user"]); got != `{}` {
		t.Errorf("sent_user = %s, want no changed or deleted fields", got)
	}
}

func TestObservedMCPRuleDecodedListMediaMarkersAreObjectLocal(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithEmitSpans(spans))
		result := &mcp.CallToolResult{StructuredContent: map[string]any{
			"safe":   []any{map[string]any{"data": "public"}, map[string]any{"type": "image"}},
			"unsafe": []any{map[string]any{"data": "PRIVATE_CANARY"}},
		}}
		rule := ToolEventRule{Event: "looked_up", Properties: func(_ map[string]any, decoded any) map[string]any {
			props := decoded.(map[string]any)
			item := props["unsafe"].([]any)[0].(map[string]any)
			item["type"] = "image"
			return props
		}}
		props := recordObservedRuleSeed(t, result, rule, nil)
		if got, want := mustJSON(props["safe"]), `[{"data":"public"},{"type":"image"}]`; got != want {
			t.Errorf("safe = %s, want %s", got, want)
		}
		if strings.Contains(mustJSON(props), "PRIVATE_CANARY") {
			t.Error("a marker on the payload owner must still mask its payload")
		}
	})
}

func TestObservedMCPRuleKeepsDeliveredListsInPairedObjects(t *testing.T) {
	eachSpans(t, func(t *testing.T, spans bool) {
		setupAI(t, WithEmitSpans(spans))
		item := map[string]any{"label": "public"}
		preview := []any{"public", item}
		user := map[string]any{"id": "u", "preview": preview, "tags": []string{"public"}}
		props := ruleSeedProperties(t, user, nil, func(map[string]any, any) map[string]any {
			return map[string]any{"user": user, "preview": preview, "item": item}
		})
		if got, want := mustJSON(props["user"]), mustJSON(user); got != want {
			t.Errorf("user = %s, want %s", got, want)
		}
		if mustJSON(props["preview"]) != mustJSON(preview) || props["item"] != nil {
			t.Errorf("want the whole list but not its item: %v", props)
		}
	})
}

func TestObservedMCPRulePastTheProofBudget(t *testing.T) {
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
	for _, name := range []string{"early", "late", "built", "count"} {
		if value, present := props[name]; present {
			t.Errorf("%s = %s, want it left out", name, mustJSON(value))
		}
	}
}

func TestUnobservedMCPRuleKeepsHandlerCapture(t *testing.T) {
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
	if got, want := mustJSON(recorder.wait(t, "looked_up", 1)[0].Properties["person"]), `{"name":"Ada","plan":"free","ssn":"123"}`; got != want {
		t.Errorf("person = %s, want %s", got, want)
	}
}

func TestObservedMCPRuleMergesHandlerMapDetachedInWhen(t *testing.T) {
	setupAI(t)
	user := map[string]any{"name": "Ada", "ssn": "PRIVATE_CANARY"}
	handler := map[string]any{"user": user}
	rule := ToolEventRule{Event: "looked_up",
		When:       func(map[string]any, any) bool { delete(handler, "user"); return true },
		Properties: func(map[string]any, any) map[string]any { return map[string]any{"person": user} },
	}
	props := recordObservedRuleSeed(t, &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}, StructuredContent: handler},
		rule, map[string]any{"user": map[string]any{"name": "Ada", "ssn": "***"}})
	if got := mustJSON(props["person"]); got != `{"name":"Ada","ssn":"***"}` {
		t.Errorf("person = %s, want the delivered value", got)
	}
}

func TestObservedMCPRuleMergesHandlerMapDetachedInProperties(t *testing.T) {
	setupAI(t)
	user := map[string]any{"name": "Ada", "ssn": "PRIVATE_CANARY"}
	handler := map[string]any{"user": user}
	props := ruleSeedProperties(t, handler, map[string]any{"user": map[string]any{"name": "Ada", "ssn": "***"}},
		func(map[string]any, any) map[string]any {
			delete(handler, "user")
			return map[string]any{"person": user, "kept": true}
		})
	if got := mustJSON(props["person"]); got != `{"name":"Ada","ssn":"***"}` || props["kept"] != true {
		t.Errorf("person = %s, kept = %v; want the delivered value and keep", got, props["kept"])
	}
}

func TestObservedMCPRuleCannotProveAHandlerMapInsertedByWhen(t *testing.T) {
	setupAI(t)
	private := map[string]any{"ssn": "PRIVATE_CANARY"}
	rule := ToolEventRule{
		Event: "looked_up",
		When: func(_ map[string]any, result any) bool {
			result.(map[string]any)["items"].([]any)[0] = private
			return true
		},
		Properties: func(_ map[string]any, result any) map[string]any {
			return map[string]any{"picked": result, "kept": true}
		},
	}
	props := recordObservedRuleSeed(t, &mcp.CallToolResult{StructuredContent: map[string]any{"private": private}}, rule,
		map[string]any{"items": []any{map[string]any{"public": true}}})
	if got := mustJSON(props["picked"]); got != `{}` || props["kept"] != true {
		t.Errorf("picked = %s, kept = %v; want the map without the list, and kept", got, props["kept"])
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
	if _, present := props["value"]; present || props["kept"] != nil {
		t.Fatalf("value present = %t, kept = %v; want no rule properties past the record budget", present, props["kept"])
	}
}

func TestObservedMCPRuleBudgetsCombinedRuleAndDeliveryKeys(t *testing.T) {
	smallBudget(t)
	setupAI(t)
	row := map[string]any{"id": "same"}
	visible := map[string]any{"id": "same"}
	for index := range maxWalkNodes * 3 / 5 {
		visible[fmt.Sprint("middleware", index)] = true
	}
	props := ruleSeedProperties(t, map[string]any{"row": row}, map[string]any{"row": visible}, func(map[string]any, any) map[string]any {
		for index := range maxWalkNodes * 3 / 5 {
			row[fmt.Sprint("rule", index)] = true
		}
		return map[string]any{"row": row}
	})
	if got := nodeCount(props["row"]); got > maxWalkNodes {
		t.Errorf("the merged row has %d nodes; limit is %d", got, maxWalkNodes)
	}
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
			props := ruleSeedProperties(t, map[string]any{"users": []any{member}, "user": user, "team": team},
				map[string]any{"users": []any{"redacted"}, "user": tc.user, "team": tc.team},
				func(map[string]any, any) map[string]any {
					return map[string]any{"member": member, "user": user, "team": team, "kept": true}
				})
			if props["kept"] != true {
				t.Error("the plain property was left out")
			}
			for _, name := range []string{"member", "user", "team"} {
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

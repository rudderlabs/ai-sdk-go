package rudderstackai

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestPairedToolRuleArgumentListSeeds(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			public := map[string]any{"label": "PUBLIC"}
			private := map[string]any{"label": "PRIVATE"}
			args := map[string]any{"items": []any{ruleSeedBuffer(), private, public, private}}
			report := captureResolved(args, func(any) {})
			w := &walk{memo: map[visit]any{}, layouts: report.layouts}
			w.seed(reflect.ValueOf(args), report.whole, 0)
			props, omitted := capturePropertiesWithOmissions(map[string]any{"selected": public}, captureSeed{memo: w.memo, layouts: report.layouts})
			if !omitted["selected"] {
				t.Errorf("selected property was not marked for omission: %v", props)
			}
		})
	}
}

func ruleSeedBuffer() map[string]any {
	return map[string]any{"type": "Buffer", "data": []any{1}}
}

func recordObservedRuleSeed(t *testing.T, result *mcp.CallToolResult, rule ToolEventRule, delivered any) map[string]any {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "rule-seed", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return result, nil
	})
	recorder := wrap(t, server, Options{CaptureContent: true, EventRules: EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}})
	if delivered != nil {
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
				response, err := next(ctx, method, request)
				if tool, ok := response.(*mcp.CallToolResult); ok {
					response = &mcp.CallToolResult{Content: tool.Content, StructuredContent: delivered}
				}
				return response, err
			}
		})
	}
	callTool(t, connectMaybeObserved(t, server, true), "lookup", nil, nil)
	return recorder.wait(t, rule.Event, 1)[0].Properties
}

func TestObservedMCPRuleListSeedClassification(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			kind, mime, nonbyte := "image", "image/png", "not a byte"
			list := func(value *string) []any { return []any{ruleSeedBuffer(), value, *value} }
			result := &mcp.CallToolResult{StructuredContent: [][]any{list(&kind), list(&mime), list(&nonbyte)}}
			file := map[string]any{"mime_type": &mime, "base64": "PRIVATE_FILE"}
			for _, tc := range []struct {
				name       string
				properties map[string]any
				want       map[string]string
			}{
				{"media", map[string]any{
					"picture": struct {
						Type *string `json:"type"`
						Data string  `json:"data"`
					}{&kind, "PRIVATE_IMAGE"},
					"file":       file,
					"file_alias": file,
					"sibling":    map[string]any{"type": "image", "data": "PRIVATE_SIBLING"},
				}, map[string]string{"sibling": `{"type":"image"}`}},
				{"buffer", map[string]any{
					"payload": []any{map[string]any{"type": "Buffer", "data": []any{&nonbyte, 1}, "label": "KEEP"}, "tail"},
				}, nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
						return tc.properties
					}}
					props := recordObservedRuleSeed(t, result, rule, nil)
					for name := range tc.properties {
						got := ""
						if value, present := props[name]; present {
							got = mustJSON(value)
						}
						if want := tc.want[name]; got != want {
							t.Errorf("%s = %q, want %q (empty means omitted)", name, got, want)
						}
					}
				})
			}
		})
	}
}

func TestOmittedRulePropertyStillConsumesBudget(t *testing.T) {
	smallBudget(t)
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			value := new(string)
			key, _ := serializerIdentity(reflect.ValueOf(value))
			props, omitted := capturePropertiesWithOmissions(map[string]any{"a": value, "z": "tail"}, captureSeed{
				memo: map[visit]any{key: omitRuleSeed{filler(maxWalkNodes - 2)}},
			})
			if _, kept := props["z"]; kept || !omitted["a"] {
				t.Errorf("tail present = %t, a marked = %t; want false, true", kept, omitted["a"])
			}
		})
	}
}

func TestAgentToolRuleListSeedSizeParity(t *testing.T) {
	for _, tc := range []struct {
		name, middlePadding, lastKey, lastPadding string
		eventPadding                              int
		wantLast                                  bool
	}{
		{name: "properties", middlePadding: strings.Repeat("x", 31_000), lastKey: "last"},
		{name: "escaped", middlePadding: strings.Repeat("<", 6_000), lastKey: "last"},
		{name: "message", middlePadding: strings.Repeat("<", 5_000), lastKey: "output_text", lastPadding: strings.Repeat("x", 1_500), eventPadding: 1_500},
		{name: "fits", lastKey: "last", wantLast: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := map[string]any{"label": "first"}
			middle := map[string]any{"padding": tc.middlePadding}
			last := map[string]any{"label": "last", "padding": tc.lastPadding}
			event := "looked_up" + strings.Repeat("x", tc.eventPadding)
			rule := ToolEventRule{Event: event, Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"first": first, tc.lastKey: last}
			}}
			recorder := setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
			_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			result := []any{ruleSeedBuffer(), first, middle, last}
			report := captureResolved(result, func(any) {})
			walker := &walk{memo: map[visit]any{}, layouts: report.layouts}
			walker.seed(reflect.ValueOf(result), report.whole, 0)
			report.memo = walker.memo
			tool := recordedTool{id: "t", name: "lookup", err: Ptr(false), result: result, hasResult: true, resultContent: report, settled: true, calls: 1}
			direct := tool
			interaction.toolEvent(rule, direct, &direct)
			interaction.End(EndOptions{})
			check := func(t *testing.T) {
				t.Helper()
				props := recorder.props(t, event)
				if _, kept := props["first"]; kept {
					t.Error("marked first property was sent")
				}
				if got, kept := props[tc.lastKey]; kept != tc.wantLast {
					t.Errorf("%s present = %t, want %t", tc.lastKey, kept, tc.wantLast)
				} else if kept && mustJSON(got) != mustJSON(last) {
					t.Errorf("last = %s, want %s", mustJSON(got), mustJSON(last))
				}
			}
			check(t)
			t.Run("restored", func(t *testing.T) {
				recorder.reset()
				_, paused := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
				sdk6945DuringDelivery(recorder, func() {
					paused.mu.Lock()
					paused.tools = append(paused.tools, &tool)
					paused.mu.Unlock()
				})
				snapshot, ok := paused.Pause(PauseOptions{})
				if !ok || len(snapshot.PendingTools) != 1 {
					t.Fatal("did not snapshot the pending tool")
				}
				stored := sdk6945Stored(t, snapshot, nil)
				_, restored := StartInteraction(context.Background(), InteractionOptions{Resume: &stored})
				restored.End(EndOptions{})
				check(t)
			})
		})
	}
}

func TestObservedMCPRuleListSeedSizeParity(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			for _, tc := range []struct {
				name, middlePadding, lastKey, lastPadding string
			}{
				{name: "properties", middlePadding: strings.Repeat("x", 31_000), lastKey: "last"},
				{name: "escaped", middlePadding: strings.Repeat("<", 6_000), lastKey: "last"},
				{name: "message", middlePadding: strings.Repeat("<", 5_000), lastKey: "output_text", lastPadding: strings.Repeat("x", 1_500)},
				// last sits past the end of the delivered copy, so no delivered item is known for it.
				{name: "fits", lastKey: "last"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					setupAI(t, WithEmitSpans(spans))
					first := map[string]any{"label": "first"}
					middle := map[string]any{"padding": tc.middlePadding}
					last := map[string]any{"label": "last", "internal": "handler-only", "padding": tc.lastPadding}
					deliveredLast := maps.Clone(last)
					delete(deliveredLast, "internal")
					result := &mcp.CallToolResult{StructuredContent: []any{ruleSeedBuffer(), first, middle, last}}
					delivered := []any{ruleSeedBuffer(), first, middle, deliveredLast}
					event := "looked_up"
					if tc.name == "message" {
						event += strings.Repeat("x", 1_500)
					}
					rule := ToolEventRule{Event: event, Properties: func(map[string]any, any) map[string]any {
						return map[string]any{"first": first, tc.lastKey: last}
					}}
					props := recordObservedRuleSeed(t, result, rule, delivered)
					if _, kept := props["first"]; kept {
						t.Error("marked first property was sent")
					}
					if got, kept := props[tc.lastKey]; kept {
						t.Errorf("%s = %s, want it left out", tc.lastKey, mustJSON(got))
					}
				})
			}
		})
	}
}

func TestObservedMCPRuleFirstListSeedWins(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			selected := map[string]any{"label": "HANDLER"}
			original := struct {
				Masked []any `json:"masked"`
				Other  []any `json:"other"`
			}{Masked: []any{selected}, Other: []any{selected}}
			delivered := map[string]any{
				"masked": []any{ruleSeedBuffer(), map[string]any{"label": "[MASKED]"}},
				"other":  []any{map[string]any{"label": "CANARY"}},
			}
			rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"selected": selected}
			}}
			props := recordObservedRuleSeed(t, &mcp.CallToolResult{StructuredContent: original}, rule, delivered)
			if value, present := props["selected"]; present {
				t.Errorf("selected = %s, want omitted", mustJSON(value))
			}
		})
	}
}

func TestObservedMCPRuleKeepsDeliveredEmptySeeds(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			empty := []string{}
			zero := &struct{ Field struct{} }{}
			original := map[string]any{"slice": empty, "object": zero}
			delivered := map[string]any{"slice": []string{}, "object": &struct{}{}}
			rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
				return original
			}}
			props := recordObservedRuleSeed(t, &mcp.CallToolResult{StructuredContent: original}, rule, delivered)
			if got := mustJSON(map[string]any{"slice": props["slice"], "object": props["object"]}); got != `{"object":{},"slice":[]}` {
				t.Errorf("selected props = %s, want the delivered empty values", got)
			}
		})
	}
}

func TestObservedMCPRuleListSeedPositions(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			buffer := ruleSeedBuffer()
			public, private := map[string]any{"label": "PUBLIC"}, map[string]any{"label": "PRIVATE"}
			one, two := map[string]any{"label": "one"}, map[string]any{"label": "two"}
			type aliases struct {
				First  any `json:"first"`
				Second any `json:"second"`
			}
			native := []byte("PRIVATE")
			selectedContainer := map[string]any{"field": public, "list": []any{public, "keep"}}
			for _, tc := range []struct {
				name                          string
				original, delivered, selected any
				want                          string
			}{
				{"neighbor", []any{buffer, private, public, private}, nil, selectedContainer, ""},
				{"nested", []any{buffer, map[string]any{"nested": public}, map[string]any{"nested": private}}, nil, public, ""},
				{"later_real_seed", aliases{[]any{buffer, public, private}, []any{public}}, nil, public, ""},
				{"earlier_real_seed", aliases{[]any{public}, []any{buffer, public, private}}, nil, public, `{"label":"PUBLIC"}`},
				{"earlier_real_seed_after_when", aliases{[]any{public}, []any{buffer, public, private}}, nil, public, `{"label":"PUBLIC"}`},
				{"native_bytes", []any{buffer, native}, nil, native, ""},
				// Past the end of the delivered copy: no delivered item is known for it.
				{"reordered", []any{buffer, one, two}, []any{buffer, two, one}, two, ""},
				// A delivered list of another length pairs nothing by position.
				{"shortened", []any{map[string]any{"label": "PUBLIC", "internal": private}, one}, []any{public}, nil, ""},
				{"wire_buffer", []any{public, private}, []any{buffer, private}, selectedContainer, ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					selected := tc.selected
					if tc.name == "shortened" {
						selected = tc.original.([]any)[0]
					}
					rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
						return map[string]any{"selected": selected}
					}}
					if tc.name == "earlier_real_seed_after_when" {
						rule.When = func(map[string]any, any) bool { return true }
					}
					result := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}, StructuredContent: tc.original}
					props := recordObservedRuleSeed(t, result, rule, tc.delivered)
					got := ""
					if value, present := props["selected"]; present {
						got = mustJSON(value)
					}
					if got != tc.want {
						t.Errorf("selected = %q, want %q (empty means omitted)", got, tc.want)
					}
				})
			}
		})
	}
}

func TestFunctionListSeedPositions(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			private, public := map[string]any{"label": "PRIVATE"}, map[string]any{"label": "PUBLIC"}
			report := captureResolved([]any{func() {}, private, public, private}, func(any) {})
			source := []any{func() {}, maps.Clone(private), maps.Clone(public), maps.Clone(private)}
			walker := &walk{memo: map[visit]any{}, layouts: report.layouts}
			walker.seed(reflect.ValueOf(source), report.whole, 0)
			wantSize := 4
			if !spans {
				wantSize = 3
			}
			if got := len(walker.memo); got != wantSize {
				t.Errorf("seed memo size = %d, want %d", got, wantSize)
			}
			props, omitted := capturePropertiesWithOmissions(map[string]any{"selected": source[2]}, captureSeed{memo: walker.memo, layouts: report.layouts})
			if omitted["selected"] == spans {
				t.Errorf("selected marked = %t, want %t", omitted["selected"], !spans)
			}
			if spans && mustJSON(props["selected"]) != `{"label":"PUBLIC"}` {
				t.Errorf("selected = %v, want PUBLIC", props["selected"])
			}
		})
	}
}

func TestObservedMCPRuleKeepsTextAndTimeSeeds(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			text := &mcp.TextContent{Text: "delivered"}
			timed := map[string]any{"time": time.Date(2026, 1, 2, 10, 0, 0, 0, time.FixedZone("east", 3600))}
			rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
				text.Text = "changed"
				timed["time"] = time.Time{}
				return map[string]any{"block": text, "timed": timed}
			}}
			props := recordObservedRuleSeed(t, &mcp.CallToolResult{Content: []mcp.Content{text}, StructuredContent: []any{timed}}, rule, nil)
			if got := mustJSON(props["block"]); got != `{"text":"delivered","type":"text"}` {
				t.Errorf("block = %s, want the delivered text block", got)
			}
			if got := mustJSON(props["timed"]); got != `{"time":"2026-01-02T10:00:00+01:00"}` {
				t.Errorf("timed = %s, want the delivered time", got)
			}
		})
	}
}

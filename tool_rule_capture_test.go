package rudderstackai

import (
	"context"
	"fmt"
	"maps"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolRuleKeepsStrippedBufferOut(t *testing.T) {
	buffer := map[string]any{"type": "Buffer", "data": []any{1, 2}}
	props := recordRuleProperties(t, true, map[string]any{"buffer": buffer}, func() map[string]any {
		delete(buffer, "type")
		return map[string]any{"buffer": buffer}
	})
	if value := props["buffer"]; value != nil {
		t.Errorf("stripped buffer was sent: %v", value)
	}
}

func TestToolRuleKeepsBudgetedArgumentKeysOut(t *testing.T) {
	args := map[string]any{"z": "SENTINEL"}
	for index := range 100_000 {
		args[fmt.Sprintf("a%06d", index)] = []byte{1}
	}
	props := recordRuleProperties(t, true, args, func() map[string]any {
		args["z"] = "PRIVATE"
		return map[string]any{"input": args}
	})
	if got := mustJSON(props["input"]); got != `{}` {
		t.Errorf("input = %s, want {}", got)
	}
}

func TestLateNamedToolRuleEditsTheExistingReportCopy(t *testing.T) {
	part := map[string]any{"type": "image", "data": "PRIVATE", "ssn": "PRIVATE"}
	added := &ruleCaptureJSON{value: `"PRIVATE"`}
	rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
		delete(part, "type")
		delete(part, "ssn")
		part["added"] = added
		return map[string]any{"part": part}
	}}
	recorder := setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "tool", Args: map[string]any{"part": part}})
	interaction.RecordToolCalls(ToolCall{ID: "tool", Name: "lookup", Error: Ptr(false)})
	interaction.End(EndOptions{})
	if got := mustJSON(recorder.props(t, "looked_up")["part"]); got != `{}` || added.calls != 0 {
		t.Errorf("part = %s, added MarshalJSON calls = %d", got, added.calls)
	}
}

func TestToolRuleDoesNotReadNativeBytesAgain(t *testing.T) {
	setupAI(t)
	args := map[string]any{"data": make([]byte, 32<<20), "keep": true}
	report := captureValue(args)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var snapshot ruleSnapshot
	snapshot.take(args, report)
	args["keep"] = false
	props := captureProperties(map[string]any{"args": args}, snapshot.apply(captureSeed{memo: report.memo, layouts: report.layouts})...)
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 || mustJSON(props["args"]) != `{"keep":false}` {
		t.Errorf("rule allocated %d bytes or sent the wrong copy: %s", used, mustJSON(props))
	}
}

type ruleCaptureJSON struct {
	value string
	calls int
}

func (value *ruleCaptureJSON) MarshalJSON() ([]byte, error) {
	value.calls++
	return []byte(value.value), nil
}

func recordRuleProperties(t *testing.T, spans bool, args map[string]any, properties func() map[string]any) map[string]any {
	t.Helper()
	recorder := setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {
		Event: "looked_up", Properties: func(map[string]any, any) map[string]any { return properties() },
	}}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args, Error: Ptr(false)})
	interaction.End(EndOptions{})
	return recorder.props(t, "looked_up")
}

func ruleCaptureServer(t *testing.T, result *mcp.CallToolResult, rule ToolEventRule, delivered any) (*mcp.Server, *recorder) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "rule-capture", Version: "1"}, nil)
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
	return server, recorder
}

type ruleCaptureZero struct{ calls *atomic.Int32 }

func (value ruleCaptureZero) IsZero() bool {
	value.calls.Add(1)
	return true
}

type ruleCaptureZeroSize struct{}

var ruleCaptureZeroSizeCalls atomic.Int32

func (ruleCaptureZeroSize) IsZero() bool {
	ruleCaptureZeroSizeCalls.Add(1)
	return true
}

func TestObservedMCPRuleListSeeds(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			buffer := map[string]any{"type": "Buffer", "data": []any{1}}
			private := map[string]any{"label": "PRIVATE_CANARY"}
			public := map[string]any{"label": "PUBLIC"}
			nestedPublic := map[string]any{"nested": public}
			nestedPrivate := map[string]any{"nested": private}
			type listAliases struct {
				First  []any `json:"first"`
				Second []any `json:"second"`
			}
			one, two := map[string]any{"label": "one"}, map[string]any{"label": "two"}
			secret := []byte("PRIVATE_CANARY")
			shared := map[string]any{"items": []any{one, "tail"}}
			var calls atomic.Int32
			zero := struct {
				Field ruleCaptureZero `json:"field,omitzero"`
			}{ruleCaptureZero{&calls}}
			text := &mcp.TextContent{Text: "delivered"}
			timed := map[string]any{"time": time.Date(2026, 1, 2, 10, 0, 0, 0, time.FixedZone("east", 3600))}
			empty := make([]string, 0)
			zeroSized := []struct{}{{}}
			zeroAlias := &struct {
				Field ruleCaptureZeroSize `json:"field,omitzero"`
			}{}
			for _, tc := range []struct {
				name                          string
				original, delivered, selected any
				want                          string
			}{
				{"neighbor", []any{buffer, private, public, private}, nil, public, "null"},
				{"neighbor_nested", []any{buffer, nestedPublic, nestedPrivate}, nil, public, "null"},
				{"later_real_seed", listAliases{[]any{buffer, public, private}, []any{public}}, nil, public, `{"label":"PUBLIC"}`},
				{"earlier_real_seed", listAliases{[]any{public}, []any{buffer, public, private}}, nil, public, `{"label":"PUBLIC"}`},
				{"native_bytes", []any{buffer, secret}, nil, secret, "null"},
				{"reordered", []any{buffer, one, two}, []any{buffer, two, one}, two, `{"label":"two"}`},
				{"shared_parent", struct {
					Shortened map[string]any `json:"shortened"`
					Kept      map[string]any `json:"kept"`
				}{shared, shared}, map[string]any{"shortened": map[string]any{"items": []any{public}}, "kept": map[string]any{"items": []any{public, "tail"}}}, one, `{"label":"PUBLIC"}`},
				{"empty_slice", []any{map[string]any{"other": []string{}}, "removed"}, []any{"PUBLIC"}, make([]string, 0), `[]`},
				{"zero_capacity", []any{empty}, []any{[]any{"PRIVATE_CANARY"}}, empty, `[]`},
				{"zero_sized_elements", []any{zeroSized}, []any{[]any{"PRIVATE_CANARY"}}, zeroSized, `[{}]`},
				{"is_zero", []any{buffer, zero}, nil, true, `true`},
				{"zero_size_reads", []any{zeroAlias, zeroAlias}, nil, true, `true`},
				{"shortened", []any{map[string]any{"label": "PUBLIC", "internal": private}, one}, []any{public}, nil, `{"label":"PUBLIC"}`},
				{"wire_buffer", []any{public, private}, []any{buffer, private}, public, "null"},
				{"delivered_text", []any{one}, nil, text, `{"text":"delivered","type":"text"}`},
				{"delivered_time", []any{timed}, nil, timed, `{"time":"2026-01-02T10:00:00+01:00"}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ruleCaptureZeroSizeCalls.Store(0)
					selected := tc.selected
					if tc.name == "shortened" {
						selected = tc.original.([]any)[0]
					}
					if tc.name == "neighbor" || tc.name == "wire_buffer" {
						selected = map[string]any{"field": selected, "list": []any{selected, "keep"}}
						tc.want = `{"list":["keep"]}`
					}
					rule := ToolEventRule{Event: "looked_up", When: func(map[string]any, any) bool {
						if tc.name == "is_zero" && calls.Load() != 1 {
							t.Errorf("IsZero calls before When = %d, want 1", calls.Load())
						}
						if tc.name == "zero_size_reads" && ruleCaptureZeroSizeCalls.Load() != 3 {
							t.Errorf("zero-size IsZero calls before When = %d, want 3", ruleCaptureZeroSizeCalls.Load())
						}
						return true
					}, Properties: func(map[string]any, any) map[string]any {
						switch tc.name {
						case "delivered_text":
							text.Text = "changed"
						case "delivered_time":
							timed["time"] = time.Time{}
						}
						return map[string]any{"selected": selected}
					}}
					result := &mcp.CallToolResult{Content: []mcp.Content{text}, StructuredContent: tc.original}
					server, recorder := ruleCaptureServer(t, result, rule, tc.delivered)
					callTool(t, connectMaybeObserved(t, server, true), "lookup", nil, nil)
					props := recorder.wait(t, "looked_up", 1)[0].Properties
					if got := mustJSON(props["selected"]); got != tc.want {
						t.Errorf("selected = %s, want %s", got, tc.want)
					}
					if _, present := props["selected"]; tc.want == "null" && present {
						t.Error("selected should be omitted, not null")
					}
				})
			}
		})
	}
}

func TestMCPRuleFunctionListSeed(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			setupAI(t, WithEmitSpans(spans))
			private := map[string]any{"label": "PRIVATE"}
			public := map[string]any{"label": "PUBLIC"}
			report := captureResolved([]any{func() {}, private, public, private}, func(any) {})
			source := []any{func() {}, maps.Clone(private), maps.Clone(public), maps.Clone(private)}
			walker := &walk{memo: map[visit]any{}, layouts: report.layouts}
			seedMCPResult(walker, source, report.whole)
			wantSize, want := 4, `{"selected":{"label":"PUBLIC"}}`
			if !spans {
				wantSize, want = 3, `{}`
			}
			if got := len(walker.memo); got != wantSize {
				t.Errorf("seed memo size = %d, want %d", got, wantSize)
			}
			props := captureProperties(map[string]any{"selected": source[2]}, captureSeed{memo: walker.memo, layouts: report.layouts})
			if got := mustJSON(props); got != want {
				t.Errorf("properties = %s, want %s", got, want)
			}
		})
	}
}

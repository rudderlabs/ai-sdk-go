package rudderstackai

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolRuleFreshCapture(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			raw := json.RawMessage(`{"name":"old"}`)
			list := []string{"old"}
			result := map[string]any{"ok": true, "ssn": "PRIVATE"}
			args := map[string]any{
				"user":  map[string]any{"name": "public", "ssn": "PRIVATE"},
				"image": map[string]any{"mime_type": "image/png", "data": "UFJJVkFURQ==", "label": "public"},
				"list":  list, "nested": map[string]any{"raw": raw},
				"attachment": map[string]any{"url": "data:image/png;base64,PRIVATE"},
				"existing":   map[string]any{"name": "public"},
			}
			recorder := setupAI(t, WithEmitSpans(spans), WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {
				Event: "looked_up", Properties: func(args map[string]any, output any) map[string]any {
					user := args["user"].(map[string]any)
					delete(user, "ssn")
					user["added"] = "PRIVATE"
					delete(output.(map[string]any), "ssn")
					delete(args["image"].(map[string]any), "mime_type")
					args["attachment"].(map[string]any)["url"] = "PRIVATE"
					args["existing"].(map[string]any)["added"] = "PRIVATE"
					copy(raw, `{"name":"new"}`)
					list = append(list[:0], "new")
					return map[string]any{"custom": args, "custom_result": output}
				},
			}}}))
			_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args, Result: result, Error: Ptr(false)})
			interaction.End(EndOptions{})
			props := recorder.props(t, "looked_up")
			custom := props["custom"].(map[string]any)
			for key, want := range map[string]string{
				"user": `{"name":"public"}`, "image": `{"label":"public"}`, "list": `["new"]`, "nested": `{"raw":{"name":"new"}}`,
				"attachment": `{"url":"data:image/png"}`, "existing": `{"name":"public"}`,
			} {
				if got := mustJSON(custom[key]); got != want {
					t.Errorf("%s = %s, want %s", key, got, want)
				}
			}
			if got := mustJSON(props["custom_result"]); got != `{"ok":true}` {
				t.Errorf("result = %s", got)
			}
		})
	}
}

func TestToolRuleKeepsStrippedBufferOut(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	buffer := map[string]any{"type": "Buffer", "data": []any{1, 2}}
	report := captureValue(buffer)
	delete(buffer, "type")
	props := captureProperties(map[string]any{"buffer": buffer}, captureSeed{memo: report.memo})
	if got := mustJSON(props["buffer"]); got != "null" {
		t.Errorf("stripped buffer was sent: %s", got)
	}
}

func TestMCPRuleFreshCapture(t *testing.T) {
	for _, spans := range []bool{false, true} {
		for _, observed := range []bool{false, true} {
			t.Run(fmt.Sprintf("spans=%t/observed=%t", spans, observed), func(t *testing.T) {
				setupAI(t, WithEmitSpans(spans))
				user := map[string]any{"name": "public", "ssn": "PRIVATE"}
				result := &mcp.CallToolResult{StructuredContent: map[string]any{"user": user, "count": 1}}
				rule := ToolEventRule{Event: "looked_up", Properties: func(_ map[string]any, value any) map[string]any {
					structured := value.(map[string]any)
					if count := structured["count"]; count != float64(1) {
						t.Errorf("callback count = %v (%T), want float64(1)", count, count)
					}
					decoded := structured["user"].(map[string]any)
					delete(decoded, "ssn")
					delete(user, "ssn")
					return map[string]any{"decoded": decoded, "handler": user}
				}}
				server, recorder := ruleCaptureServer(t, result, rule, nil)
				callTool(t, connectMaybeObserved(t, server, observed), "lookup", nil, nil)
				props := recorder.wait(t, "looked_up", 1)[0].Properties
				if got := mustJSON(props["decoded"]); got != `{"name":"public"}` {
					t.Errorf("decoded = %s", got)
				}
				want := `{"name":"public"}`
				if observed {
					want = `{"name":"public","ssn":"PRIVATE"}`
				}
				if got := mustJSON(props["handler"]); got != want {
					t.Errorf("handler = %s, want %s", got, want)
				}
			})
		}
	}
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
				{"neighbour", []any{buffer, private, public, private}, nil, public, "null"},
				{"neighbour_nested", []any{buffer, nestedPublic, nestedPrivate}, nil, public, "null"},
				{"later_real_seed", listAliases{[]any{buffer, public, private}, []any{public}}, nil, public, `{"label":"PUBLIC"}`},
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
					if tc.name == "neighbour" || tc.name == "wire_buffer" {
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
					}, Properties: func(map[string]any, any) map[string]any { return map[string]any{"selected": selected} }}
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

func TestObservedMCPRulePreWriteAllocations(t *testing.T) {
	setupAI(t)
	rows := make([]map[string]any, 25000)
	for index := range rows {
		rows[index] = map[string]any{"n": index}
	}
	for _, shortened := range []bool{false, true} {
		t.Run(fmt.Sprintf("shortened=%t", shortened), func(t *testing.T) {
			rule := ToolEventRule{Event: "looked_up"}
			var delivered any
			if shortened {
				delivered = rows[:1]
				rule.Properties = func(map[string]any, any) map[string]any { return map[string]any{"keep": true} }
			}
			server, recorder := ruleCaptureServer(t, &mcp.CallToolResult{StructuredContent: rows}, rule, delivered)
			allocations := make(chan uint64, 1)
			server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
					if method != "tools/call" {
						return next(ctx, method, request)
					}
					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					result, err := next(ctx, method, request)
					runtime.ReadMemStats(&after)
					allocations <- after.Mallocs - before.Mallocs
					return result, err
				}
			})
			callTool(t, connectMaybeObserved(t, server, true), "lookup", nil, nil)
			recorder.wait(t, "looked_up", 1)
			if count := <-allocations; count > 1000 {
				t.Errorf("allocations before write = %d, want at most 1000", count)
			} else {
				t.Logf("allocations before write = %d", count)
			}
		})
	}
}

func TestToolRuleCaptureDoesNotCopyNativeBytes(t *testing.T) {
	setupAI(t)
	args := map[string]any{"data": make([]byte, 32<<20), "keep": true}
	report := captureValue(args)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	props := captureProperties(map[string]any{"args": args}, captureSeed{memo: report.memo, layouts: report.layouts})
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 || mustJSON(props["args"]) != `{"keep":true}` {
		t.Errorf("rule capture allocated %d bytes or failed to strip the data", used)
	}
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

package rudderstackai

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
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
	buffer := map[string]any{"type": "Buffer", "data": []any{1, 2}}
	props := recordRuleProperties(t, true, map[string]any{"buffer": buffer}, func() map[string]any {
		delete(buffer, "type")
		return map[string]any{"buffer": buffer}
	})
	if value, present := props["buffer"]; present {
		t.Errorf("stripped buffer was sent: %v", value)
	}
}

func TestToolRuleURIStructKeepsBlob(t *testing.T) {
	part := &struct {
		Type string `json:"type"`
		URI  string `json:"uri"`
	}{Type: "uri", URI: "data:image/png;base64,AAAA"}
	args := map[string]any{"part": part}
	props := recordRuleProperties(t, true, args, func() map[string]any { return args })
	if got, want := mustJSON(props["part"]), `{"mime_type":"image/png","type":"blob"}`; got != want {
		t.Errorf("part = %s, want %s", got, want)
	}
}

func TestToolRuleStructStripsPayloadWhenMarkerIsSkipped(t *testing.T) {
	part := &struct {
		MIME  []byte `json:"mime_type"`
		Data  string `json:"data"`
		Label string `json:"label"`
	}{MIME: []byte("image/png"), Data: "PRIVATE", Label: "public"}
	args := map[string]any{"part": part}
	props := recordRuleProperties(t, true, args, func() map[string]any { return args })
	if got, want := mustJSON(props["part"]), `{"label":"public"}`; got != want {
		t.Errorf("part = %s, want %s", got, want)
	}
}

func TestToolRuleStructKeepsDataWhenMarkerIsOmitted(t *testing.T) {
	part := &struct {
		MimeType string `json:"mime_type,omitempty"`
		Data     string `json:"data"`
	}{Data: "ordinary"}
	args := map[string]any{"part": part}
	props := recordRuleProperties(t, true, args, func() map[string]any { return args })
	if got, want := mustJSON(props["part"]), `{"data":"ordinary"}`; got != want {
		t.Errorf("part = %s, want %s", got, want)
	}
}

func TestToolRuleStructStripsPayloadWhenMarkerIsAddedLater(t *testing.T) {
	part := &struct {
		MimeType string `json:"mime_type,omitempty"`
		Data     string `json:"data"`
	}{Data: "CANARY"}
	args := map[string]any{"part": part}
	props := recordRuleProperties(t, true, args, func() map[string]any {
		part.MimeType = "image/png"
		return args
	})
	if got := mustJSON(props["part"]); strings.Contains(got, "CANARY") {
		t.Errorf("part = %s, want the payload stripped", got)
	}
}

func TestToolRuleKeepsBudgetedArgumentKeysOut(t *testing.T) {
	args := map[string]any{"z": "SENTINEL"}
	for index := range 100_000 {
		args[fmt.Sprintf("a%06d", index)] = []byte{1}
	}
	props := recordRuleProperties(t, true, args, func() map[string]any {
		return map[string]any{"input": args}
	})
	if got := mustJSON(props["input"]); got != `{}` {
		t.Errorf("input = %s, want {}", got)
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

func TestToolRuleKeepsDataURIPlaceholders(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			const uri = "data:image/png;base64,PRIVATE"
			pointed := uri
			list := []any{[]byte("PRIVATE"), uri, "old"}
			encoded := &ruleCaptureJSON{value: `"` + uri + `"`}
			args := map[string]any{"pointer": &pointed, "list": list, "serializer": encoded}
			props := recordRuleProperties(t, spans, args, func() map[string]any {
				pointed, list[0], list[1], list[2], encoded.value = "PRIVATE", "PRIVATE", "PRIVATE", "new", `"PRIVATE"`
				return args
			})
			for key, want := range map[string]string{"pointer": `"data:image/png"`, "list": `["data:image/png","new"]`, "serializer": `"data:image/png"`} {
				if got := mustJSON(props[key]); got != want {
					t.Errorf("%s = %s, want %s", key, got, want)
				}
			}
		})
	}
}

func TestToolRuleKeepsNestedSerializerStrips(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			encoded := &ruleCaptureJSON{value: `{"list":[{"image":{"mime_type":"image/png","data":"PRIVATE","label":"old"}}]}`}
			args := map[string]any{"encoded": encoded}
			props := recordRuleProperties(t, spans, args, func() map[string]any {
				encoded.value = `{"list":[{"image":{"data":"PRIVATE","label":"new"}}]}`
				return args
			})
			if got, want := mustJSON(props["encoded"]), `{"list":[{"image":{"label":"new"}}]}`; got != want {
				t.Errorf("encoded = %s, want %s", got, want)
			}
		})
	}
}

func TestToolRuleKeepsRawListItemsOwnReport(t *testing.T) {
	const original = `{"mime_type":"image/png","data":"PRIVATE","label":"old"}`
	const fresh = `{"data":"PRIVATE","label":"new"}`
	raw := json.RawMessage(original)
	list := []any{raw, map[string]any{"data": "ordinary"}}
	args := map[string]any{"list": list}
	props := recordRuleProperties(t, true, args, func() map[string]any {
		copy(raw, fmt.Sprintf("%-*s", len(raw), fresh))
		list[0], list[1] = list[1], list[0]
		return args
	})
	if got, want := mustJSON(props["list"]), `[{"data":"ordinary"},{"label":"new"}]`; got != want {
		t.Errorf("list = %s, want %s", got, want)
	}
}

func TestToolRulePointerAliasKeepsMapFilter(t *testing.T) {
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			pointed := map[string]any{"data": "ordinary", "label": "old"}
			replaced := map[string]any{"old": true}
			image := map[string]any{"mime_type": "image/png", "data": "PRIVATE", "label": "old"}
			args := map[string]any{"alias": &pointed, "image": image, "replaced": &replaced}
			props := recordRuleProperties(t, spans, args, func() map[string]any {
				pointed = image
				replaced = map[string]any{"fresh": true}
				delete(image, "mime_type")
				image["label"] = "new"
				return args
			})
			for _, key := range []string{"alias", "image"} {
				if got, want := mustJSON(props[key]), `{"label":"new"}`; got != want {
					t.Errorf("%s = %s, want %s", key, got, want)
				}
			}
			if got, want := mustJSON(props["replaced"]), `{"fresh":true}`; got != want {
				t.Errorf("replaced = %s, want %s", got, want)
			}
		})
	}
}

func TestToolRuleDoesNotSerializeDroppedKey(t *testing.T) {
	smallBudget(t)
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) {
			encoded := &ruleCaptureJSON{value: `"PRIVATE"`}
			reported := map[string]any{"keep": true}
			args := map[string]any{"reported": reported}
			props := recordRuleProperties(t, spans, args, func() map[string]any {
				for index := range maxWalkNodes {
					reported[fmt.Sprintf("added%04d", index)] = encoded
				}
				return args
			})
			if got := mustJSON(props["reported"]); got != `{"keep":true}` || encoded.calls != 0 {
				t.Errorf("reported = %s; dropped serializer calls = %d, want 0", got, encoded.calls)
			}
		})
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
				{"neighbor", []any{buffer, private, public, private}, nil, public, "null"},
				{"neighbor_nested", []any{buffer, nestedPublic, nestedPrivate}, nil, public, "null"},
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

func TestToolRuleBudgetExcludedMediaMarker(t *testing.T) {
	part := map[string]any{"data": "public", "type": "text", "z": func() {}}
	recorder := setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {
		Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
			part["type"] = "image"
			part["data"] = "CANARY"
			return map[string]any{"picked": part}
		},
	}}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "tool", Name: "lookup", Args: map[string]any{"a": make([]any, 99_996), "part": part}, Error: Ptr(false)})
	interaction.End(EndOptions{})
	if got := mustJSON(recorder.props(t, "looked_up")["picked"]); got != `{}` {
		t.Errorf("picked = %s, want {}", got)
	}
}

func TestToolRuleOmitZeroMediaMarker(t *testing.T) {
	value := &struct {
		MIME string `json:"mime_type,omitzero"`
		Data string `json:"data"`
	}{Data: "ordinary"}
	recorder := setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {
		Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
			return map[string]any{"picked": value}
		},
	}}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "tool", Name: "lookup", Args: map[string]any{"value": value}, Error: Ptr(false)})
	interaction.End(EndOptions{})
	if got := mustJSON(recorder.props(t, "looked_up")["picked"]); got != `{"data":"ordinary"}` {
		t.Errorf("picked = %s, want ordinary data", got)
	}
}

type ruleCaptureMIME string

var ruleCaptureMIMEZero bool

func (ruleCaptureMIME) IsZero() bool { return ruleCaptureMIMEZero }

func TestToolRuleChangingOmitZeroMediaMarker(t *testing.T) {
	ruleCaptureMIMEZero = true
	value := &struct {
		MIME ruleCaptureMIME `json:"mime_type,omitzero"`
		Data string          `json:"data"`
	}{Data: "public"}
	recorder := setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {
		Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
			ruleCaptureMIMEZero = false
			value.Data = "CANARY"
			return map[string]any{"picked": value}
		},
	}}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "tool", Name: "lookup", Args: map[string]any{"value": value}, Error: Ptr(false)})
	interaction.End(EndOptions{})
	if got := mustJSON(recorder.props(t, "looked_up")["picked"]); got != `{}` {
		t.Errorf("picked = %s, want {}", got)
	}
}

func TestToolRuleLateNameKeepsGuide(t *testing.T) {
	for _, reportResult := range []bool{false, true} {
		t.Run(fmt.Sprintf("result=%t", reportResult), func(t *testing.T) {
			part := map[string]any{"type": "image", "data": "CANARY"}
			recorder := setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {
				Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
					delete(part, "type")
					return map[string]any{"picked": part}
				},
			}}}))
			_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			if reportResult {
				interaction.RecordToolCalls(ToolCall{ID: "tool"})
				interaction.RecordToolResult("tool", ToolResult{Result: map[string]any{"part": part}, Error: Ptr(false)})
			} else {
				interaction.RecordToolCalls(ToolCall{ID: "tool", Args: map[string]any{"part": part}})
			}
			interaction.RecordToolCalls(ToolCall{ID: "tool", Name: "lookup", Error: Ptr(false)})
			interaction.End(EndOptions{})
			if got := mustJSON(recorder.props(t, "looked_up")["picked"]); got != `{}` {
				t.Errorf("picked = %s, want {}", got)
			}
		})
	}
}

func TestToolRuleLateNameReleasesGuide(t *testing.T) {
	setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": {Event: "looked_up"}}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	for _, id := range []string{"named_later", "never_named"} {
		interaction.RecordToolCalls(ToolCall{ID: id, Args: map[string]any{"x": 1}})
		interaction.RecordToolResult(id, ToolResult{Result: map[string]any{"y": 2}, Error: Ptr(false)})
		tool := interaction.toolsByID[id]
		if tool.argsContent.memo == nil || tool.resultContent.memo == nil {
			t.Errorf("%s did not retain rule bookkeeping while unnamed", id)
		}
	}
	checkReleased := func(id string) {
		t.Helper()
		tool := interaction.toolsByID[id]
		for _, report := range []captureReport{tool.argsContent, tool.resultContent} {
			if report.memo != nil || report.guides != nil || report.layouts != nil {
				t.Errorf("%s retained rule bookkeeping", id)
			}
		}
	}
	interaction.RecordToolCalls(ToolCall{ID: "named_later", Name: "other"})
	checkReleased("named_later")
	interaction.End(EndOptions{})
	checkReleased("never_named")
}

func TestToolCaptureWithoutRuleKeepsNoGuide(t *testing.T) {
	setupAI(t, WithCaptureContent(true))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	defer interaction.End(EndOptions{})
	interaction.RecordToolCalls(ToolCall{ID: "named", Name: "lookup", Args: map[string]any{"x": 1}})
	// Unnamed calls don't go through fireToolEvents' cleanup for tools without matching rules.
	interaction.RecordToolCalls(ToolCall{ID: "tool", Args: map[string]any{"x": 1}})
	interaction.RecordToolResult("tool", ToolResult{Result: map[string]any{"y": 2}, Error: Ptr(false)})
	tool := interaction.toolsByID["tool"]
	for _, report := range []struct {
		name string
		captureReport
		want string
	}{{"named args", interaction.toolsByID["named"].argsContent, `{"x":1}`}, {"unnamed args", tool.argsContent, `{"x":1}`}, {"unnamed result", tool.resultContent, `{"y":2}`}} {
		if got := mustJSON(report.value); got != report.want {
			t.Errorf("%s capture = %s, want %s", report.name, got, report.want)
		}
		if report.memo != nil || report.guides != nil || report.layouts != nil {
			t.Errorf("%s capture retained rule bookkeeping without a rule", report.name)
		}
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

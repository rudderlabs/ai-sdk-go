package rudderstackai

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRound3ObservedStructuredContentCannotBorrowText(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		handler := map[string]any{"name": "PUBLIC"}
		delivered := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"name":"PRIVATE_CANARY"}`}}}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(_ map[string]any, result any) map[string]any {
				if got := mustJSON(result); got != `{"name":"PRIVATE_CANARY"}` {
					t.Errorf("callback result = %s", got)
				}
				return map[string]any{"picked": handler}
			},
		})
		if got, present := props["picked"]; present {
			t.Errorf("picked = %s, want omitted", mustJSON(got))
		}
	})
}

type round3Row struct{ Label *string }

func (row round3Row) MarshalJSON() ([]byte, error) {
	return json.Marshal(*row.Label)
}

func TestRound3DirectSerializerReusesIdentityMemo(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		for _, stable := range []bool{false, true} {
			label := "PRIVATE"
			row := round3Row{&label}
			var arg any = row
			want := "PUBLIC"
			if stable {
				arg = &row
				want = "PRIVATE"
			}
			props := round1Direct(t, capture, map[string]any{"row": arg}, func(args map[string]any, _ any) map[string]any {
				label = "PUBLIC"
				return map[string]any{"picked": args["row"]}
			})
			if got := props["picked"]; got != want {
				t.Errorf("stable=%t picked = %v, want %s", stable, got, want)
			}
		}
	})
}

func TestRound3ObservedNamedMarker(t *testing.T) {
	type Kind string
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		handler := map[string]any{"type": Kind("blob"), "content": "original", "name": "handler"}
		delivered := map[string]any{"name": "delivered"}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				delete(handler, "type")
				handler["content"] = "PRIVATE_CANARY"
				return map[string]any{"picked": handler}
			},
		})
		if got := mustJSON(props["picked"]); got != `{"name":"delivered"}` {
			t.Errorf("picked = %s", got)
		}
	})
}

func TestRound3ObservedEmptyMapEntry(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		handler := map[string]any{"items": []any{}}
		delivered := map[string]any{"items": []any{"CLIENT_VISIBLE"}}
		props := reviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any { return map[string]any{"picked": handler} },
		})
		if got := mustJSON(props["picked"]); got != `{}` {
			t.Errorf("picked = %s", got)
		}
	})
}

func TestRound3DirectReturnedStructWithoutIdentity(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		calls := 0
		row := struct{ Value round2Serialized }{round2Serialized{&calls, "safe"}}
		props := round1Direct(t, capture, map[string]any{"row": row}, func(args map[string]any, _ any) map[string]any {
			return map[string]any{"picked": args["row"]}
		})
		if got := mustJSON(props["picked"]); got != `{"Value":"safe"}` || calls != 2 {
			t.Errorf("picked = %s, serializer calls = %d; want safe value and 2 calls", got, calls)
		}
	})
}

func TestRound3ObservedBufferRecordBudget(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		data := make([]any, 50_000)
		for index := range data {
			data[index] = int(1)
		}
		handler := map[string]any{"type": "Buffer", "data": data}
		props := reviewObservedRule(t, capture, handler, map[string]any{"kind": "public"}, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any { return map[string]any{"picked": "ok"} },
		})
		if got := props["picked"]; got != "ok" {
			t.Errorf("picked = %v, want ok", got)
		}
	})
}

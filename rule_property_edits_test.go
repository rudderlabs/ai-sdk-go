package rudderstackai

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type namedRuleString string

type deliveredRuleMarshaler string

func (value *deliveredRuleMarshaler) MarshalJSON() ([]byte, error) {
	return []byte(strconv.Quote(string(*value))), nil
}

type zeroSizeRuleMarshaler struct{}

func (*zeroSizeRuleMarshaler) MarshalJSON() ([]byte, error) { return []byte(`"FRESH"`), nil }

func TestObservedRuleKeepsMarshalersDeliveredValue(t *testing.T) {
	marshaler := deliveredRuleMarshaler("PRIVATE_CANARY")
	for _, tc := range []struct {
		name  string
		value any
		want  string
	}{
		{"stable", &marshaler, "PUBLIC"},
		{"zero_size", &zeroSizeRuleMarshaler{}, "FRESH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &mcp.CallToolResult{StructuredContent: map[string]any{"v": tc.value}}
			rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"v": tc.value}
			}}
			server, recorder := ruleCaptureServer(t, result, rule, map[string]any{"v": "PUBLIC"})
			callTool(t, connectMaybeObserved(t, server, true), "lookup", nil, nil)
			if got := recorder.wait(t, "looked_up", 1)[0].Properties["v"]; got != tc.want {
				t.Errorf("v = %v, want %s", got, tc.want)
			}
		})
	}
}

func TestObservedRuleUsesDeliveredCopyForUnchangedFields(t *testing.T) {
	user := map[string]any{"masked": "PRIVATE", "ssn": "PRIVATE", "nullable": "PRIVATE"}
	result := &mcp.CallToolResult{StructuredContent: map[string]any{"user": user}}
	rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
		delete(user, "ssn")
		user["nullable"] = nil
		return map[string]any{"user": user}
	}}
	delivered := map[string]any{"user": map[string]any{"masked": "***", "ssn": "PRIVATE", "nullable": "PRIVATE"}}
	server, recorder := ruleCaptureServer(t, result, rule, delivered)
	callTool(t, connectMaybeObserved(t, server, true), "lookup", nil, nil)
	if got, want := mustJSON(recorder.wait(t, "looked_up", 1)[0].Properties["user"]), `{"masked":"***","nullable":null}`; got != want {
		t.Errorf("user = %s, want %s", got, want)
	}
}

func TestRuleEditDoesNotExposePayloadWithoutItsMediaMarker(t *testing.T) {
	for _, spans := range []bool{false, true} {
		for _, marker := range []any{[]byte("image/png"), "text/plain"} {
			part := map[string]any{"mime_type": marker, "data": "ordinary"}
			props := recordRuleProperties(t, spans, map[string]any{"part": part}, func() map[string]any {
				part["mime_type"] = "image/png"
				if _, isBytes := marker.([]byte); isBytes {
					part["data"] = "PRIVATE_CANARY"
				}
				return map[string]any{"part": part}
			})
			want := `{}`
			if _, isString := marker.(string); isString {
				want = `{"mime_type":"image/png"}`
			}
			if got := mustJSON(props["part"]); got != want {
				t.Errorf("spans=%t marker=%T: part = %s, want %s", spans, marker, got, want)
			}
		}
	}
}

func TestCaptureOffDoesNotSerializeUnnamedUnmatchedTool(t *testing.T) {
	setupAI(t, WithCaptureContent(false), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"other": {Event: "other_event"}}}))
	argument := &ruleCaptureJSON{value: `"arg"`}
	result := &ruleCaptureJSON{value: `"result"`}
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "tool", Args: map[string]any{"v": argument}})
	interaction.RecordToolResult("tool", ToolResult{Result: result, Error: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "tool", Name: "lookup"})
	interaction.End(EndOptions{})
	if argument.calls != 0 || result.calls != 0 {
		t.Errorf("MarshalJSON calls: args=%d result=%d, want zero", argument.calls, result.calls)
	}
}

func TestRulePlainEditsUseThePrePropertiesBaseline(t *testing.T) {
	args := map[string]any{"stale": "report", "when": "report", "named": "report", "boxed": "report", "ssn": "PRIVATE", "nullable": "PRIVATE", "nested": map[string]any{"ssn": "PRIVATE", "keep": true}}
	result := map[string]any{"ssn": "PRIVATE", "flag": false, "replaced": []any{"old"}, "number": 1}
	rule := ToolEventRule{Event: "looked_up", When: func(args map[string]any, _ any) bool {
		args["when"] = "changed in when"
		return true
	}, Properties: func(args map[string]any, result any) map[string]any {
		boxed := "PRIVATE"
		args["named"], args["boxed"] = namedRuleString("PRIVATE"), &boxed
		args["ssn"], args["nullable"] = "***", nil
		delete(args["nested"].(map[string]any), "ssn")
		delete(result.(map[string]any), "ssn")
		output := result.(map[string]any)
		output["flag"], output["replaced"], output["number"] = true, "new", uint16(2)
		return map[string]any{"input": args, "output": result}
	}}
	recorder := setupAI(t, WithCaptureContent(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "tool", Name: "lookup", Args: args})
	args["stale"] = "changed by tool"
	interaction.RecordToolResult("tool", ToolResult{Result: result, Error: Ptr(false)})
	interaction.End(EndOptions{})
	props := recorder.props(t, "looked_up")
	if got, want := mustJSON(props["input"]), `{"boxed":"report","named":"report","nested":{"keep":true},"nullable":null,"ssn":"***","stale":"report","when":"report"}`; got != want {
		t.Errorf("input = %s, want %s", got, want)
	}
	if got, want := mustJSON(props["output"]), `{"flag":true,"number":2,"replaced":"new"}`; got != want {
		t.Errorf("output = %s, want %s", got, want)
	}
}

func TestRuleEditsKeepListItemsAndSerializerOutput(t *testing.T) {
	const uri = "data:image/png;base64,PRIVATE_CANARY"
	item := map[string]any{"ssn": "PRIVATE", "keep": true}
	list := []any{[]byte("PRIVATE"), uri, item, "report"}
	encoded := &ruleCaptureJSON{value: `{"label":"report"}`}
	args := map[string]any{"encoded": encoded, "list": list, "url": uri, "ssn": "PRIVATE"}
	props := recordRuleProperties(t, true, args, func() map[string]any {
		delete(args, "ssn")
		delete(item, "ssn")
		list[1], args["url"] = "PRIVATE_CANARY", "PRIVATE_CANARY"
		list[3] = "PRIVATE_CANARY"
		encoded.value = `{"label":"PRIVATE_CANARY"}`
		return map[string]any{"input": args}
	})
	if got, want := mustJSON(props["input"]), `{"encoded":{"label":"report"},"list":["data:image/png",{"keep":true},"report"],"url":"data:image/png"}`; got != want {
		t.Errorf("input = %s, want %s", got, want)
	}
	if encoded.calls != 1 {
		t.Errorf("MarshalJSON calls = %d, want 1", encoded.calls)
	}
}

func TestRuleEditsKeepMapListPositionsEvenWhenItemsMove(t *testing.T) {
	first := map[string]any{"id": "first", "ssn": "PRIVATE"}
	second := map[string]any{"id": "second", "ssn": "PUBLIC"}
	list := []map[string]any{first, second}
	args := map[string]any{"list": list}
	props := recordRuleProperties(t, true, args, func() map[string]any {
		list[0], list[1] = list[1], list[0]
		delete(first, "ssn")
		return map[string]any{"list": list}
	})
	if got, want := mustJSON(props["list"]), `[{"id":"first"},{"id":"second","ssn":"PUBLIC"}]`; got != want {
		t.Errorf("list = %s, want %s", got, want)
	}
}

type ruleOmitProbe struct{ calls *int }

func (probe ruleOmitProbe) IsZero() bool {
	(*probe.calls)++
	return true
}

func TestRuleSnapshotReadsStructFieldsWithoutCallingIsZero(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	var calls int
	value := &struct {
		Omit   ruleOmitProbe `json:"omit,omitzero"`
		Number int           `json:"number,string"`
		Hidden string        `json:"hidden,omitempty"`
	}{Omit: ruleOmitProbe{calls: &calls}, Number: 1}
	args := map[string]any{"value": value}
	tool := recordedTool{args: args, argsContent: captureValueFields(map[string]any{"args": args, "result": nil})}
	reportCalls := calls
	rule := ToolEventRule{Properties: func(map[string]any, any) map[string]any {
		value.Number, value.Hidden = 2, "PRIVATE"
		return map[string]any{"value": value}
	}}
	props := evaluateToolRule(rule, tool, (&options{}).capture()).properties
	if got := mustJSON(props["value"]); got != `{"number":"2"}` || reportCalls == 0 || calls != reportCalls {
		t.Errorf("value=%s IsZero calls=%d (report=%d)", got, calls, reportCalls)
	}
}

func TestRejectedRuleDoesNotAllocateASnapshot(t *testing.T) {
	setupAI(t)
	args := make(map[string]any, 1000)
	for index := range 1000 {
		args[strconv.Itoa(index)] = index
	}
	tool := recordedTool{args: args, argsContent: captureValue(args)}
	resolved := (&options{}).capture()
	rule := ToolEventRule{When: func(map[string]any, any) bool { return false }}
	without := testing.AllocsPerRun(20, func() { evaluateToolRule(rule, tool, resolved) })
	rule.Properties = func(map[string]any, any) map[string]any {
		t.Fatal("Properties ran for a rejected rule")
		return nil
	}
	with := testing.AllocsPerRun(20, func() { evaluateToolRule(rule, tool, resolved) })
	if with != without {
		t.Errorf("rejected rule allocs: with Properties=%v, without=%v", with, without)
	}
}

func TestRuleEditAppliesJSONContentPolicy(t *testing.T) {
	args := map[string]any{
		"part":   map[string]any{"uri": "old", "text": "old"},
		"image":  map[string]any{"type": "text", "data": "ordinary"},
		"buffer": map[string]any{"type": "text", "data": []any{1, 2}},
	}
	props := recordRuleProperties(t, true, args, func() map[string]any {
		part := args["part"].(map[string]any)
		part["uri"] = "data:image/png;base64,PRIVATE_CANARY"
		part["text"] = strings.Repeat("x", 128)
		args["image"].(map[string]any)["type"] = "image"
		args["buffer"].(map[string]any)["type"] = "Buffer"
		return map[string]any{"input": args}
	})
	if got, want := mustJSON(props["input"]), `{"image":{"type":"image"},"part":{"text":"`+strings.Repeat("x", 128)+`","uri":"data:image/png"}}`; got != want {
		t.Errorf("input = %s, want %s", got, want)
	}
}

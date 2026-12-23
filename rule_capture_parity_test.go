package rudderstackai

import (
	"context"
	"fmt"
	"maps"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type overwriteMarshal struct{ change func() }

func (value overwriteMarshal) MarshalJSON() ([]byte, error) {
	value.change()
	return []byte(`"encoded"`), nil
}

type overwriteRecast map[string]any

func (value overwriteRecast) MarshalJSON() ([]byte, error) {
	value["hook"].(func())()
	return []byte(`"encoded"`), nil
}

type overwriteZero struct{ change func() }

func (value overwriteZero) IsZero() bool {
	value.change()
	return true
}

type overwriteTextKey struct{ change *func() }

func (key overwriteTextKey) MarshalText() ([]byte, error) {
	(*key.change)()
	return []byte("key"), nil
}

func TestRuleCaptureDifferential(t *testing.T) {
	for _, capture := range []bool{false, true} {
		t.Run(fmt.Sprintf("capture=%t", capture), func(t *testing.T) {
			t.Run("direct", func(t *testing.T) { testRuleCaptureDirect(t, capture) })
			for _, transport := range []string{"io", "stdio"} {
				for _, hook := range []string{"marshal", "map-key", "recast", "zero", "budget"} {
					t.Run(transport+"/"+hook, func(t *testing.T) { testRuleCaptureObserved(t, capture, hook, transport) })
				}
			}
		})
	}
}

func testRuleCaptureDirect(t *testing.T, capture bool) {
	const event = "looked_up"
	media := map[string]any{"type": "image", "data": "PRIVATE_CANARY"}
	bytes := map[string]any{"type": "Buffer", "data": []any{1, 2}}
	calls, extra := 0, 0
	args := map[string]any{"media": media, "buffer": bytes, "uri": "data:image/png;base64,PRIVATE_CANARY",
		"serializer": overwriteMarshal{func() { calls++ }}, "native": []byte("PRIVATE_CANARY")}
	rule := ToolEventRule{Event: event,
		When: func(map[string]any, any) bool { return true },
		Properties: func(args map[string]any, _ any) map[string]any {
			delete(media, "type")
			delete(bytes, "type")
			args["new"] = overwriteMarshal{func() { extra++ }}
			return map[string]any{"picked": args}
		},
	}
	recorder := setupAI(t, WithCaptureContent(capture), WithEmitSpans(true), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
	_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args})
	callsAtReport := calls
	argReport := interaction.toolsByID["t"].argsContent
	interaction.RecordToolResult("t", ToolResult{Result: "done", Error: Ptr(false)})
	interaction.End(EndOptions{})
	properties := recorder.props(t, event)
	picked := properties["picked"].(map[string]any)
	_, unpaired := picked["new"]
	if callsAtReport != 1 || extra != 0 || calls != 1 || unpaired || picked["serializer"] != "encoded" || picked["native"] != nil || picked["buffer"] != nil || strings.Contains(mustJSON(picked), "PRIVATE_CANARY") {
		t.Fatalf("serializer calls report=%d total=%d added=%d or unexpected captured values: %v", callsAtReport, calls, extra, picked)
	}
	delete(properties, "picked")
	t.Logf("PROBE direct capture=%t calls=%d/%d/%d snapshot=%s size=%d base=%s", capture, callsAtReport, calls, extra, mustJSON(argReport.value), argReport.size, ruleStableBase(properties))
}

func testRuleCaptureObserved(t *testing.T, capture bool, scenario, transport string) {
	setupAI(t, WithCaptureContent(capture))
	payload := map[string]any{"label": "PRIVATE_CANARY"}
	calls := 0
	mask := func() { calls++; payload["label"] = "PUBLIC" }
	var removed any
	switch scenario {
	case "marshal":
		removed = map[string]any{"hook": overwriteMarshal{mask}}
	case "map-key":
		removed = map[overwriteTextKey]any{{&mask}: true}
	case "recast":
		removed = map[string]any{"hook": mask}
	case "zero":
		removed = map[string]any{"hook": struct {
			Probe overwriteZero `json:"probe,omitzero"`
		}{overwriteZero{mask}}}
	case "budget":
		smallBudget(t)
		items := make([]any, maxWalkNodes+1)
		for index := range items {
			items[index] = math.NaN()
		}
		removed = items
	}
	handler := map[string]any{"removed": removed, "keep": true}
	delivered := map[string]any{"keep": true}
	server := mcp.NewServer(&mcp.Implementation{Name: "rule-probe", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: handler}, nil
	})
	rule := ToolEventRule{Event: "looked_up", Properties: func(map[string]any, any) map[string]any {
		properties := map[string]any{"a_handler": handler, "z_payload": payload}
		if scenario == "recast" {
			properties["b_recast"] = overwriteRecast(removed.(map[string]any))
		}
		if scenario == "map-key" {
			properties["b_removed"] = removed
		}
		return properties
	}}
	recorder := wrap(t, server, Options{ContentCapture: &ContentCapture{Default: Ptr(capture)}, EventRules: EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}})
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, request)
			if _, ok := result.(*mcp.CallToolResult); ok {
				return &mcp.CallToolResult{StructuredContent: delivered}, err
			}
			return result, err
		}
	})
	var client *mcp.ClientSession
	if transport == "stdio" {
		serverIn, clientOut := ruleCapturePipe(t)
		clientIn, serverOut := ruleCapturePipe(t)
		savedIn, savedOut := os.Stdin, os.Stdout
		os.Stdin, os.Stdout = serverIn, serverOut
		ctx, observed := ObserveMCPTransport(t.Context(), &mcp.StdioTransport{})
		os.Stdin, os.Stdout = savedIn, savedOut
		client = connectOverContext(ctx, t, server, observed, &mcp.IOTransport{Reader: clientIn, Writer: clientOut})
	} else {
		client = connectMaybeObserved(t, server, true)
	}
	callTool(t, client, "lookup", nil, nil)
	props := recorder.wait(t, rule.Event, 1)[0].Properties
	want := `{"label":"PRIVATE_CANARY"}`
	if scenario == "budget" {
		want = "null"
	}
	if got := mustJSON(props["z_payload"]); got != want || calls != 0 {
		t.Errorf("payload = %s, calls = %d; want %s and 0", got, calls, want)
	}
	if _, present := props["b_recast"]; present {
		t.Error("recast handler map was emitted")
	}
	if _, present := props["b_removed"]; present {
		t.Error("removed handler map was emitted")
	}
	if scenario != "budget" && mustJSON(props["a_handler"]) != `{"keep":true}` {
		t.Errorf("handler = %v, want only the delivered sibling", props["a_handler"])
	}
	base := recorder.wait(t, "mcp_tool_called", 1)[0].Properties
	t.Logf("PROBE %s capture=%t calls=%d payload=%s base=%s", scenario, capture, calls, mustJSON(props["z_payload"]), ruleStableBase(base))
}

func ruleCapturePipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	return reader, writer
}

func ruleStableBase(properties map[string]any) string {
	stable := maps.Clone(properties)
	for _, key := range []string{"conversation_id", "interaction_id", "tool_duration_ms", "duration_ms"} {
		delete(stable, key)
	}
	return mustJSON(stable)
}

package rudderstackai

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rudderlabs/ai-sdk-go/internal/rulefixture"
)

// TestToolRuleProperties runs the shared tool-rule properties fixture: direct tool reports, and
// observed MCP writes on the go-sdk adapter (ruddermcpgo runs them on mcp-go).
func TestToolRuleProperties(t *testing.T) {
	cases, err := rulefixture.Load("spec/fixtures/tool-rule-properties-v0.1.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		for _, capture := range c.Captures() {
			t.Run(fmt.Sprintf("%s/capture=%t", c.ID, capture), func(t *testing.T) {
				switch c.Setup.Scenario {
				case "direct_report":
					runRuleFixtureDirect(t, c, capture)
				case "mcp_observed":
					runRuleFixtureObserved(t, c, capture)
				default:
					t.Fatalf("unknown scenario %q", c.Setup.Scenario)
				}
			})
		}
	}
}

func runRuleFixtureDirect(t *testing.T, c rulefixture.Case, capture bool) {
	rule := ToolEventRule{Event: "looked_up", Properties: func(arguments map[string]any, result any) map[string]any {
		return c.Properties(map[string]any{"arguments": arguments, "result": result})
	}}
	rec := setupAI(t, WithCaptureContent(capture), WithEmitSpans(c.Config.EmitSpans), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
	arguments := rulefixture.Materialize(c.Setup.Arguments).(map[string]any)
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
	i.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: arguments})
	if c.Setup.Result != nil {
		i.RecordToolResult("t", ToolResult{Result: c.ResultOf(arguments), Error: Ptr(false)})
	}
	i.End(EndOptions{})
	for _, problem := range c.Check(rec.props(t, "looked_up"), rec.all()) {
		t.Error(problem)
	}
}

func runRuleFixtureObserved(t *testing.T, c rulefixture.Case, capture bool) {
	global := setupAI(t, WithCaptureContent(capture), WithEmitSpans(c.Config.EmitSpans))
	handler, delivered := rulefixture.Materialize(c.Setup.Handler), rulefixture.Materialize(c.Setup.Delivered)
	result := func(structured any) *mcp.CallToolResult {
		return &mcp.CallToolResult{StructuredContent: structured, Content: []mcp.Content{&mcp.TextContent{Text: rulefixture.JSON(structured)}}}
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "rule-properties", Version: "1"}, nil)
	s.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return result(handler), nil
	})
	rule := ToolEventRule{Event: "looked_up", Properties: func(arguments map[string]any, result any) map[string]any {
		return c.Properties(map[string]any{"arguments": arguments, "result": result, "handler": handler})
	}}
	rec := wrap(t, s, Options{CaptureContent: capture, EventRules: EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}})
	// Added after the wrapper, so it runs outside it and swaps the result the wrapper saw.
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if _, ok := res.(*mcp.CallToolResult); ok && err == nil && method == "tools/call" {
				return result(delivered), nil
			}
			return res, err
		}
	})
	callTool(t, serveFixtureMCP(t, s, &atomic.Int64{}), "lookup", map[string]any{}, nil)
	for _, problem := range c.Check(rec.wait(t, "looked_up", 1)[0].Properties, []any{rec.all(), global.all()}) {
		t.Error(problem)
	}
}

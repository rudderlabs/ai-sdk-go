package ruddermcpgo

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	ai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/rulefixture"
)

// TestToolRuleProperties runs the shared fixture's observed MCP cases on the mcp-go adapter.
func TestToolRuleProperties(t *testing.T) {
	cases, err := rulefixture.Load("../spec/fixtures/tool-rule-properties-v0.1.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.Setup.Scenario != "mcp_observed" {
			continue
		}
		for _, capture := range c.Captures() {
			t.Run(fmt.Sprintf("%s/capture=%t", c.ID, capture), func(t *testing.T) {
				if c.Config.EmitSpans {
					if err := ai.Configure(ai.WithEmitSpans(true)); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = ai.Configure(ai.WithEmitSpans(false)) })
				}
				handler, delivered := rulefixture.Materialize(c.Setup.Handler), rulefixture.Materialize(c.Setup.Delivered)
				s := server.NewMCPServer("rule-properties", "1", server.WithToolCapabilities(true))
				s.AddTool(mcp.NewTool("lookup"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{StructuredContent: handler, Content: []mcp.Content{mcp.NewTextContent(rulefixture.JSON(handler))}}, nil
				})
				rule := ai.ToolEventRule{Event: "looked_up", Properties: func(arguments map[string]any, result any) map[string]any {
					return c.Properties(map[string]any{"arguments": arguments, "result": result, "handler": handler})
				}}
				r := wrap(t, s, Options{CaptureContent: capture, EventRules: ai.EventRules{Tools: map[string]ai.ToolEventRule{"lookup": rule}}})
				cs := serveObservedStdio(t, s, &atomic.Int64{}, func(message map[string]any) {
					// Only a tools/call result carries content.
					if result, _ := message["result"].(map[string]any); result["content"] != nil {
						result["structuredContent"] = delivered
						result["content"] = []any{map[string]any{"type": "text", "text": rulefixture.JSON(delivered)}}
					}
				})
				callTool(t, cs, "lookup", map[string]any{}, nil)
				for _, problem := range c.Check(waitEvents(t, r, "looked_up", 1)[0].Properties, r.all()) {
					t.Error(problem)
				}
			})
		}
	}
}

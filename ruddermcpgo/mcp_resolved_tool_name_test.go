package ruddermcpgo

import (
	"context"
	"reflect"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/hook"
)

func TestMCPGoResolveToolName(t *testing.T) {
	t.Run("registered", func(t *testing.T) {
		var name string
		var args map[string]any
		s := workspaceServer(t.Name(), nil)
		r := wrap(t, s, Options{ResolveToolName: func(n string, a map[string]any) string { name, args = n, a; return "calibrate_start" }})
		callTool(t, connectStdio(t, s, "2025-11-25", nil), "list_destinations", map[string]any{"workspace_id": "w"}, nil)
		p := r.props(t, "mcp_tool_called")
		if p["resolved_tool_name"] != "calibrate_start" || p["tool_name"] != "list_destinations" {
			t.Fatalf("props = %v", p)
		}
		if name != "list_destinations" || !reflect.DeepEqual(args, map[string]any{"workspace_id": "w"}) {
			t.Fatalf("callback saw %q %v", name, args)
		}
	})
	t.Run("unregistered", func(t *testing.T) {
		called := false
		s := workspaceServer(t.Name(), nil)
		r := wrap(t, s, Options{ResolveToolName: func(string, map[string]any) string { called = true; return "x" }})
		_, _ = connectStdio(t, s, "2025-11-25", nil).CallTool(context.Background(), &sdk.CallToolParams{Name: "nope", Arguments: map[string]any{}})
		p := r.props(t, "mcp_tool_called")
		if _, ok := p["resolved_tool_name"]; ok || called || p["tool_name"] != "unknown" {
			t.Fatalf("called = %v, props = %v", called, p)
		}
	})
	t.Run("panic", func(t *testing.T) {
		hook.Reset()
		t.Cleanup(hook.Reset)
		s := workspaceServer(t.Name(), nil)
		r := wrap(t, s, Options{ResolveToolName: func(string, map[string]any) string { panic("callback failed") }})
		var seen []rudderstackai.ErrorInfo
		if err := rudderstackai.Configure(rudderstackai.WithOnError(func(_ error, info rudderstackai.ErrorInfo) { seen = append(seen, info) })); err != nil {
			t.Fatal(err)
		}
		res := callTool(t, connectStdio(t, s, "2025-11-25", nil), "list_destinations", map[string]any{"workspace_id": "w"}, nil)
		p := r.props(t, "mcp_tool_called")
		if _, ok := p["resolved_tool_name"]; ok || res.IsError {
			t.Fatalf("isError = %v, props = %v", res.IsError, p)
		}
		if len(seen) != 1 || seen[0] != (rudderstackai.ErrorInfo{Kind: rudderstackai.KindUserCallback, Where: "Options.ResolveToolName"}) {
			t.Fatalf("hook saw %+v", seen)
		}
	})
	t.Run("request_context", func(t *testing.T) {
		var got map[string]any
		s := workspaceServer(t.Name(), nil)
		r := wrap(t, s, Options{RequestContext: rudderstackai.RequestContextOptions{Enabled: true}, ResolveToolName: func(_ string, a map[string]any) string { got = a; return "t" }})
		callTool(t, connectStdio(t, s, "2025-11-25", nil), "list_destinations", map[string]any{"workspace_id": "w", "request_context": map[string]any{"call_reason": "why"}}, nil)
		if !reflect.DeepEqual(got, map[string]any{"workspace_id": "w"}) {
			t.Fatalf("args = %v", got)
		}
		if r.props(t, "mcp_tool_called")["resolved_tool_name"] != "t" {
			t.Fatal("resolved_tool_name missing")
		}
	})
}

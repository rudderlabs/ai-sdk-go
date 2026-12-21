package rudderstackai

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestResolvedToolNameSharedFixture(t *testing.T) {
	var fixture struct {
		Pattern string `json:"pattern"`
		Cases   []struct {
			Name     string `json:"name"`
			Returned any    `json:"returned"`
			Expected any    `json:"expected"`
		} `json:"cases"`
	}
	data, err := os.ReadFile("spec/fixtures/mcp-resolved-tool-name-v0.1.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Pattern != resolvedToolNamePattern.String() {
		t.Fatal("pattern differs from shared fixture")
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			// The callback can only return a string: null and non-string returns are "returned nothing".
			returned, _ := tc.Returned.(string)
			var want any
			if tc.Expected != nil {
				want = tc.Expected
			}
			var got any
			if v := resolvedToolName(returned); v != "" {
				got = v
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("resolvedToolName(%q) = %v, want %v", returned, got, want)
			}
		})
	}
}

func TestMCPResolveToolName(t *testing.T) {
	type seenCall struct {
		name string
		args map[string]any
	}
	t.Run("registered", func(t *testing.T) {
		var seen []seenCall
		s := workspaceServer(t.Name(), nil)
		r := wrap(t, s, Options{ResolveToolName: func(name string, args map[string]any) string {
			seen = append(seen, seenCall{name, args})
			return "calibrate_start"
		}})
		callTool(t, connect(t, s, "2025-11-25", nil), "list_destinations", map[string]any{"workspace_id": "w"}, nil)
		p := r.props(t, "mcp_tool_called")
		if p["resolved_tool_name"] != "calibrate_start" || p["tool_name"] != "list_destinations" {
			t.Fatalf("props = %v", p)
		}
		if len(seen) != 1 || seen[0].name != "list_destinations" || !reflect.DeepEqual(seen[0].args, map[string]any{"workspace_id": "w"}) {
			t.Fatalf("callback saw %+v", seen)
		}
	})
	t.Run("unregistered", func(t *testing.T) {
		called := false
		s := workspaceServer(t.Name(), nil)
		r := wrap(t, s, Options{ResolveToolName: func(string, map[string]any) string { called = true; return "x" }})
		_, _ = connect(t, s, "2025-11-25", nil).CallTool(t.Context(), &mcp.CallToolParams{Name: "nope", Arguments: map[string]any{}})
		p := r.props(t, "mcp_tool_called")
		if _, ok := p["resolved_tool_name"]; ok || called || p["tool_name"] != "unknown" {
			t.Fatalf("called = %v, props = %v", called, p)
		}
	})
	t.Run("panic", func(t *testing.T) {
		s := workspaceServer(t.Name(), nil)
		r := wrap(t, s, Options{ResolveToolName: func(string, map[string]any) string { panic("callback failed") }})
		seen := &seenErrors{}
		setupAI(t, WithOnError(seen.hook))
		res := callTool(t, connect(t, s, "2025-11-25", nil), "list_destinations", map[string]any{"workspace_id": "w"}, nil)
		p := r.props(t, "mcp_tool_called")
		if _, ok := p["resolved_tool_name"]; ok || res.IsError {
			t.Fatalf("isError = %v, props = %v", res.IsError, p)
		}
		if got := seen.all(); len(got) != 1 || got[0] != (ErrorInfo{Kind: KindUserCallback, Where: "Options.ResolveToolName"}) {
			t.Fatalf("hook saw %+v", got)
		}
	})
	t.Run("request_context", func(t *testing.T) {
		var got map[string]any
		s := workspaceServer(t.Name(), nil)
		r := wrap(t, s, Options{RequestContext: RequestContextOptions{Enabled: true}, ResolveToolName: func(_ string, args map[string]any) string { got = args; return "t" }})
		callTool(t, connect(t, s, "2025-11-25", nil), "list_destinations", map[string]any{"workspace_id": "w", "request_context": map[string]any{"call_reason": "why"}}, nil)
		if !reflect.DeepEqual(got, map[string]any{"workspace_id": "w"}) {
			t.Fatalf("args = %v", got)
		}
		if r.props(t, "mcp_tool_called")["resolved_tool_name"] != "t" {
			t.Fatal("resolved_tool_name missing")
		}
	})
}

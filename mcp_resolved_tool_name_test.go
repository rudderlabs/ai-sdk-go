package rudderstackai

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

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

func TestMCPResolverIsolatesTelemetryArguments(t *testing.T) {
	s := workspaceServer(t.Name(), nil)
	s.AddTool(&mcp.Tool{Name: "run", InputSchema: map[string]any{
		"type": "object", "properties": map[string]any{
			"type":  map[string]any{"type": "string"},
			"items": map[string]any{"type": "array"},
		},
	}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(req.Params.Arguments)}}}, nil
	})
	r := wrap(t, s, Options{
		ResolveToolName: func(_ string, args map[string]any) string {
			args["type"] = "normalized"
			items := args["items"].([]any)
			items[0].(map[string]any)["name"] = "normalized"
			items[1] = nil
			return "search"
		},
		EventRules: EventRules{Tools: map[string]ToolEventRule{"run": {
			Event: "run_completed",
			When:  func(args map[string]any, _ any) bool { return args["type"] != "normalized" },
			Properties: func(args map[string]any, _ any) map[string]any {
				items := args["items"].([]any)
				return map[string]any{"item_name": items[0].(map[string]any)["name"], "item_count": items[1]}
			},
		}}},
	})
	cs := connect(t, s, "2025-11-25", nil)
	cases := []struct {
		kind any
		item string
	}{{42, "first"}, {"valid", "first"}, {"valid", "second"}}
	for _, tc := range cases {
		args := map[string]any{"type": tc.kind, "items": []any{map[string]any{"name": tc.item}, 1}}
		res := callTool(t, cs, "run", args, nil)
		if !res.IsError || res.Content[0].(*mcp.TextContent).Text != mustJSON(args) {
			t.Fatalf("handler result changed: %+v", res)
		}
	}
	for index, event := range r.wait(t, "mcp_tool_called", len(cases)) {
		props := event.Properties
		wantError := "api_error"
		var wantInvalid any
		if index == 0 {
			wantError, wantInvalid = "invalid_request", []string{"type"}
		}
		if props["retry_count"] != 0 || props["error_type"] != wantError || !reflect.DeepEqual(props["invalid_arguments"], wantInvalid) {
			t.Errorf("call %d: retry_count=%v error_type=%v invalid_arguments=%v", index, props["retry_count"], props["error_type"], props["invalid_arguments"])
		}
	}
	events := r.wait(t, "run_completed", len(cases))
	if len(events) != len(cases) {
		t.Fatalf("declared events = %d, want %d", len(events), len(cases))
	}
	for index, event := range events {
		if event.Properties["item_name"] != cases[index].item || event.Properties["item_count"] != float64(1) {
			t.Errorf("call %d: rule properties = %v", index, event.Properties)
		}
	}
}

func TestMCPCallPositionPrecedesResolver(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstEntered := make(chan struct{})
	secondEntered := make(chan time.Time, 1)
	releaseFirst := make(chan struct{})
	var callCount atomic.Int32
	server := workspaceServer(t.Name(), nil)
	recorder := wrap(t, server, Options{ResolveToolName: func(string, map[string]any) string {
		if callCount.Add(1) == 1 {
			close(firstEntered)
			select {
			case <-releaseFirst:
			case <-ctx.Done():
			}
			return "first"
		}
		secondEntered <- time.Now()
		time.Sleep(100 * time.Millisecond)
		return "second"
	}})
	client := connect(t, server, "2025-11-25", nil)
	params := &mcp.CallToolParams{Name: "list_destinations", Arguments: map[string]any{"workspace_id": "w"}}
	firstDone := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := client.CallTool(ctx, params)
		firstDone <- err
	}()
	select {
	case <-firstEntered:
	case <-ctx.Done():
		t.Fatal("first call did not enter the resolver")
	}
	_, secondErr := client.CallTool(ctx, params)
	close(releaseFirst)
	if firstErr := <-firstDone; firstErr != nil || secondErr != nil {
		t.Fatalf("first call error = %v, second call error = %v", firstErr, secondErr)
	}
	events := recorder.wait(t, "mcp_tool_called", 2)
	if len(events) != 2 {
		t.Fatalf("got %d tool events, want 2", len(events))
	}
	first, second := events[1].Properties, events[0].Properties
	if first["resolved_tool_name"] != "first" || first["call_index"] != 0 || first["retry_count"] != 0 || first["ms_since_previous_call"] != nil {
		t.Errorf("first call: %v", first)
	}
	if second["resolved_tool_name"] != "second" || second["call_index"] != 1 || second["retry_count"] != 1 {
		t.Errorf("second call: %v", second)
	}
	timing, ok := second["ms_since_previous_call"].(int64)
	select {
	case entered := <-secondEntered:
		upperBound := entered.Sub(start).Milliseconds()
		if !ok || timing < 0 || timing > upperBound {
			t.Errorf("second call gap = %v ms, want 0–%d ms (before resolver)", second["ms_since_previous_call"], upperBound)
		}
	default:
		t.Error("second call did not enter the resolver")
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

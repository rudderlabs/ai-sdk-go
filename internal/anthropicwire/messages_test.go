package anthropicwire

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	analytics "github.com/rudderlabs/analytics-go/v4"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/testkit"
)

func TestMessagesResponse(t *testing.T) {
	const body = `{"model":"claude-haiku-4-5","max_tokens":100,"system":"be brief","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"previous","is_error":true,"content":"not found"}]}]}`
	for _, tc := range []struct {
		name, path, body, reply, want string
		status                        int
	}{
		{"usage and tools", "/messages/", body, `{"id":"msg_1","model":"claude-haiku-4-5-20251001","stop_reason":"tool_use","content":[
			{"type":"text","text":"checking"},
			{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"x"}},
			{"type":"mcp_tool_use","id":"mcptoolu_1","name":"search","server_name":"docs","input":{}},
			{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"id":1}}],
			"usage":{"input_tokens":5,"output_tokens":7,"cache_read_input_tokens":4,"cache_creation_input_tokens":3,"cache_creation":{"ephemeral_1h_input_tokens":2},"speed":"fast","output_tokens_details":{"thinking_tokens":4},"server_tool_use":{"web_search_requests":2}}}`,
			`{"model":"claude-haiku-4-5","input_tokens":12,"output_tokens":7,"cached_input_tokens":4,"cache_write_tokens":3,"cache_write_1h_tokens":2,"reasoning_tokens":4,"service_tier":"fast","finish_reason":"tool_use","server_tool_call_count":2,"output_text":"checking","output_tool_calls":[{"id":"srvtoolu_1","name":"web_search","arguments":{"query":"x"}},{"id":"mcptoolu_1","name":"search","arguments":{}},{"id":"toolu_1","name":"lookup","arguments":{"id":1}}]}`, http.StatusOK},
		{"requested model fallback", "/messages", body, `{"id":"msg_2","content":[{"type":"text","text":"Hi"}],"stop_reason":"end_turn"}`, `{"model":"claude-haiku-4-5","finish_reason":"end_turn","input_tokens":0,"output_tokens":0}`, http.StatusOK},
		{"count tokens untracked", "/messages/count_tokens", body, `{"input_tokens":5}`, "", http.StatusOK},
		{"rate limited", "/messages", body, `{"type":"error","error":{"type":"rate_limit_error","message":"Try again later"}}`, `{"error_type":"rate_limit"}`, http.StatusTooManyRequests},
		{"malformed bodies", "/messages", `{"messages":`, `{"content":`, "", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkMessage(t, tc.path, tc.body, tc.reply, "application/json", tc.status, tc.want)
		})
	}
}

func TestMessagesStream(t *testing.T) {
	const body = `{"model":"claude-haiku-4-5","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`
	const start = `event: message_start
data: {"type":"message_start","message":{"id":"msg_s","model":"claude-haiku-4-5-20251001","usage":{"input_tokens":20,"output_tokens":1,"cache_read_input_tokens":5}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"id\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7,"cache_creation_input_tokens":3,"output_tokens_details":{"thinking_tokens":4},"speed":"fast","server_tool_use":{"web_search_requests":1}}}

`
	for _, tc := range []struct{ name, tail, want string }{
		{"complete", "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			`{"model":"claude-haiku-4-5","response_id":"msg_s","finish_reason":"tool_use","input_tokens":28,"cached_input_tokens":5,"cache_write_tokens":3,"output_tokens":7,"reasoning_tokens":4,"service_tier":"fast","server_tool_call_count":1,"output_text":"Hi","output_tool_calls":[{"id":"toolu_1","name":"lookup","arguments":{"id":1}}]}`},
		{"error retains usage", "data: {\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
			`{"error_type":"api_error","input_tokens":28,"output_tokens":7,"reasoning_tokens":4}`},
		{"missing stop", "", `{"error_type":"api_error","input_tokens":28,"output_tokens":7}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkMessage(t, "/messages", body, start+tc.tail, "text/event-stream", http.StatusOK, tc.want)
		})
	}
}

type messageRecorder struct {
	mu     sync.Mutex
	tracks []analytics.Track
}

func (r *messageRecorder) Enqueue(msg analytics.Message) error {
	return testkit.AppendTrack(&r.mu, &r.tracks, msg)
}

func (*messageRecorder) Close() error { return nil }
func (*messageRecorder) Flush() error { return nil }

func checkMessage(t *testing.T, path, body, reply, contentType string, status int, want string) {
	t.Helper()
	rec := &messageRecorder{}
	if err := rudderstackai.Configure(rudderstackai.WithAnalytics(rec), rudderstackai.WithLLMCallEvents(true), rudderstackai.WithCaptureContent(true)); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.anthropic.test/v1"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	handle := Middleware("anthropic", rec, rudderstackai.CallDetails{})
	resp, err := handle(request, func(sent *http.Request) (*http.Response, error) {
		defer func() { _ = sent.Body.Close() }()
		if got, err := io.ReadAll(sent.Body); err != nil || string(got) != body {
			t.Errorf("sent %q, err = %v, want %q", got, err, body)
		}
		return &http.Response{Request: sent, StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got, err := io.ReadAll(resp.Body); err != nil || string(got) != reply || resp.StatusCode != status {
		t.Errorf("response status = %d, body = %q, err = %v; want %d and %q", resp.StatusCode, got, err, status, reply)
	}
	rudderstackai.Flush(t.Context())
	calls := testkit.NamedTracks(testkit.SnapshotTracks(&rec.mu, &rec.tracks), "ai_llm_response_received")
	if want == "" {
		if len(calls) != 0 {
			t.Fatalf("want no calls, got %v", calls)
		}
		return
	}
	if len(calls) != 1 {
		t.Fatalf("want one call, got %v", calls)
	}
	for key, value := range mapOf(t, want) {
		if got := calls[0].Properties[key]; testkit.JSONString(got) != testkit.JSONString(value) {
			t.Errorf("%s = %v, want %v (call: %v)", key, got, value, calls[0].Properties)
		}
	}
}

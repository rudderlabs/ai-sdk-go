package openaiwire

import (
	"net/http"
	"testing"
)

func TestResponses(t *testing.T) {
	const body = `{"model":"gpt-4.1-mini","input":[{"type":"function_call_output","call_id":"previous","output":"ok"}]}`
	for _, tc := range []struct{ name, request, response, want string }{
		{"completed with tools", body, `{"id":"r1","model":"gpt-4.1-mini","status":"completed","service_tier":"flex","output":[
			{"type":"web_search_call","id":"ws1"},
			{"type":"mcp_call","id":"m1","name":"search","server_label":"docs","arguments":"{\"q\":1}"},
			{"type":"custom_tool_call","call_id":"ct1","name":"grep","input":"raw"},
			{"type":"message","content":[{"type":"output_text","text":"answer"}]}],
			"usage":{"input_tokens":10,"output_tokens":4,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":1},"cost":0.2}}`,
			`{"finish_reason":"stop","cost_usd":0.2,"input_tokens":10,"output_tokens":4,"cached_input_tokens":2,"reasoning_tokens":1,"service_tier":"flex","server_tool_call_count":1,"output_text":"answer","output_tool_calls":[{"id":"ws1","name":"web_search"},{"id":"m1","name":"search","arguments":{"q":1}},{"id":"ct1","name":"grep","arguments":"raw"}]}`},
		{"tool call only", body, `{"id":"r1","status":"completed","output":[{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}]}`, `{"finish_reason":"tool_calls"}`},
		{"failed", body, `{"id":"r1","status":"failed","error":{"code":"rate_limit_exceeded"},"usage":{"input_tokens":3,"output_tokens":0}}`, `{"finish_reason":"failed","error_type":"rate_limit","input_tokens":3}`},
		{"incomplete", body, `{"id":"r1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":3,"output_tokens":5}}`, `{"finish_reason":"length","output_tokens":5}`},
		{"refusal", body, `{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"no"}]}]}`, `{"finish_reason":"refusal"}`},
		{"cancelled", body, `{"id":"r1","status":"cancelled","usage":{"input_tokens":1,"output_tokens":1,"cost":1}}`, `{"finish_reason":"cancelled","error_type":"cancelled","cost_usd":null}`},
		{"in progress", body, `{"id":"r1","status":"in_progress","output":[]}`, ""},
		{"background", `{"model":"gpt-4.1-mini","background":true,"input":"hi"}`, `{"id":"r1","status":"queued","output":[]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkWireReply(t, "/responses", tc.request, tc.response, http.Header{"Content-Type": {"application/json"}}, tc.want)
		})
	}
}

func TestResponsesStream(t *testing.T) {
	const body = `{"model":"gpt-4.1-mini","stream":true,"background":true,"input":"hi"}`
	const start = `event: response.created
data: {"type":"response.created","response":{"id":"r1","model":"gpt-4.1-mini","status":"in_progress"}}

event: response.output_item.added
data: {"type":"response.output_item.added","item":{"type":"function_call","id":"fc1","call_id":"c1","name":"lookup","arguments":"{}"}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"Hi"}

`
	for _, tc := range []struct{ name, tail, want string }{
		{"completed", `event: response.completed
data: {"type":"response.completed","response":{"id":"r1","model":"gpt-4.1-mini-2025","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Hi"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}

`, `{"model":"gpt-4.1-mini-2025","finish_reason":"stop","input_tokens":5,"output_tokens":2,"output_text":"Hi"}`},
		{"no terminal", "", `{"error_type":"api_error","output_text":"Hi","output_tool_calls":[{"id":"c1","name":"lookup","arguments":{}}]}`},
		{"error event", "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"insufficient_quota\"}}\n\n", `{"error_type":"rate_limit"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkWireReply(t, "/responses", body, start+tc.tail, http.Header{"Content-Type": {"text/event-stream"}}, tc.want)
		})
	}
}

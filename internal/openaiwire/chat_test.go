package openaiwire

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/kit"
)

func TestChatResponse(t *testing.T) {
	const requestBody = `{"model":"gpt-4.1-mini","messages":[{"role":"tool","tool_call_id":"previous","content":"{\"a\":1}"}]}`
	for _, tc := range []struct{ name, path, request, response, want string }{
		{"tools and gateway usage", "/chat/completions/", requestBody, `{
			"id":"c1","model":"alias","service_tier":"priority",
			"choices":[{"message":{"content":"checking","tool_calls":[{"id":"t1","type":"function","function":{"name":"lookup","arguments":"{\"a\":1}"}}]},"finish_reason":"tool_calls"},
			{"message":{"tool_calls":[{"id":"t2","type":"custom","custom":{"name":"grep","input":"raw"}}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":2}}}`,
			`{"model":"openai/gpt-4.1-mini","cost_usd":0.5,"input_tokens":10,"output_tokens":5,"cached_input_tokens":4,"reasoning_tokens":2,"finish_reason":"tool_calls","service_tier":"fast","output_text":"checking","output_tool_calls":[{"id":"t1","name":"lookup","arguments":{"a":1}},{"id":"t2","name":"grep","arguments":"raw"}]}`},
		{"refusal", "/chat/completions", requestBody, `{"id":"c2","choices":[{"message":{"refusal":"no"},"finish_reason":"stop"}],"usage":{"cost":0.25}}`,
			`{"finish_reason":"refusal","cost_usd":0.25}`},
		{"unknown usage", "/chat/completions", requestBody, `{"id":"c3","choices":[]}`, `{"input_tokens":0,"output_tokens":0}`},
		{"malformed bodies", "/chat/completions", `{"messages":`, `{"choices":`, ""},
		{"other endpoint", "/models", requestBody, `{"data":[]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{"X-Litellm-Response-Cost": {"0.5"}, "X-Litellm-Model-Name": {" openai/gpt-4.1-mini "}}
			checkWireReply(t, tc.path, tc.request, tc.response, headers, tc.want)
		})
	}
}

const chatStreamRequest = `{"model":"gpt-4.1-mini","messages":[{"role":"user","content":"hi"}],"stream":true}`

const chatStreamStart = `data: {"id":"c1","model":"gpt-4.1-mini","choices":[{"index":0,"delta":{"content":"Hi"}}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"t1","function":{"name":"lookup","arguments":"{\"a\":"}}]}}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}

`

const chatStreamUsage = `data: {"id":"c1","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"cost":0.1}}

`

func TestChatStream(t *testing.T) {
	const done = "data: [DONE]\n\n"
	const complete = chatStreamStart + chatStreamUsage + done
	const wantCall = `{"input_tokens":7,"output_tokens":3,"cost_usd":0.1,"finish_reason":"tool_calls","output_text":"Hi","output_tool_calls":[{"id":"t1","name":"lookup","arguments":{"a":1}}]}`
	enabled, disabled := true, false
	for _, tc := range []struct {
		name, opts, stream, want string
		mode                     *bool
		sentUsage, visibleUsage  bool
	}{
		{"injected", "", complete, wantCall, nil, true, false},
		{"caller requested", `,"stream_options":{"include_usage":true}`, complete, wantCall, nil, true, true},
		{"always request", `,"stream_options":{"include_usage":false}`, complete, wantCall, &enabled, true, false},
		{"disabled", "", chatStreamStart + done, `{"finish_reason":"tool_calls","input_tokens":0,"output_tokens":0}`, &disabled, false, false},
		{"error after usage", "", "data: {\n\n" + chatStreamStart + chatStreamUsage + "data: {\"error\":{\"code\":\"insufficient_quota\"}}\n\n",
			`{"error_type":"rate_limit","input_tokens":7,"output_tokens":3,"cost_usd":null}`, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newWireRecorder(t)
			handle := Middleware("openai", rec, rudderstackai.CallDetails{}, tc.mode)
			body := strings.TrimSuffix(chatStreamRequest, "}") + tc.opts + "}"
			resp, err := handle(wireRequest(t, "/chat/completions", body), func(request *http.Request) (*http.Response, error) {
				sent := req(t, readWireBody(t, request.Body))
				if got := kit.Map(sent["stream_options"])["include_usage"] == true; got != tc.sentUsage {
					t.Errorf("sent include_usage = %t, want %t", got, tc.sentUsage)
				}
				return wireReply(request, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, tc.stream), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := readWireBody(t, resp.Body); strings.Contains(got, `"usage"`) != tc.visibleUsage || !strings.Contains(got, `"content":"Hi"`) {
				t.Errorf("unexpected client stream: %q", got)
			}
			rec.checkCall(t, tc.want)
		})
	}
}

func TestChatStreamUsageRejectedOnce(t *testing.T) {
	rec := newWireRecorder(t)
	handle := Middleware("openai", rec, rudderstackai.CallDetails{}, nil)
	var sent []bool
	for range 2 {
		resp, err := handle(wireRequest(t, "/chat/completions", chatStreamRequest), func(request *http.Request) (*http.Response, error) {
			body := readWireBody(t, request.Body)
			injected := strings.Contains(body, `"include_usage":true`)
			sent = append(sent, injected)
			if injected {
				return wireReply(request, http.StatusBadRequest, nil, `{"error":{"message":"unsupported stream_options"}}`), nil
			}
			if body != chatStreamRequest {
				t.Errorf("retry body = %q, want original request", body)
			}
			return wireReply(request, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, "data: [DONE]\n\n"), nil
		})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("response = %v, err = %v", resp, err)
		}
		readWireBody(t, resp.Body)
	}
	if !slices.Equal(sent, []bool{true, false, false}) {
		t.Errorf("sent include_usage = %v, want [true false false]", sent)
	}
	rudderstackai.Flush(t.Context())
}

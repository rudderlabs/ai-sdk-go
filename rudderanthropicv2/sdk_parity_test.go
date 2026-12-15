package rudderanthropicv2_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/testkit"
	"github.com/rudderlabs/ai-sdk-go/rudderanthropicv2"
)

func TestTrackingPreservesCredentialCheck(t *testing.T) {
	for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_PROFILE", "ANTHROPIC_IDENTITY_TOKEN", "ANTHROPIC_IDENTITY_TOKEN_FILE"} {
		t.Setenv(name, "")
	}
	t.Setenv("ANTHROPIC_CONFIG_DIR", t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.Header.Get("X-Api-Key") != "custom-key" {
			t.Error("request dispatched without custom credentials")
		}
		http.Error(w, `{"type":"error","error":{"type":"authentication_error","message":"missing key"}}`, http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	opts := []option.RequestOption{option.WithBaseURL(server.URL), option.WithMaxRetries(0)}
	plain := anthropic.NewClient(opts...)
	tracked := anthropic.NewClient(append(opts, rudderanthropicv2.WithTracking())...)
	params := body(t, request(nil))
	_, plainErr := plain.Messages.New(context.Background(), anthropic.MessageNewParams{}, params)
	_, trackedErr := tracked.Messages.New(context.Background(), anthropic.MessageNewParams{}, params)
	if fmt.Sprintf("%T", plainErr) != "*auth.NoCredentialsError" || fmt.Sprintf("%T", trackedErr) != fmt.Sprintf("%T", plainErr) || trackedErr.Error() != plainErr.Error() {
		t.Fatalf("want the SDK's NoCredentialsError; plain=%T %v, tracked=%T %v", plainErr, plainErr, trackedErr, trackedErr)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("requests = %d, want 0", got)
	}
	customAuth := option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		req.Header.Set("X-Api-Key", "custom-key")
		return next(req)
	})
	for _, options := range [][]option.RequestOption{{customAuth, rudderanthropicv2.WithTracking()}, {rudderanthropicv2.WithTracking(), customAuth}} {
		client := anthropic.NewClient(append(opts, options...)...)
		_, _ = client.Messages.New(context.Background(), anthropic.MessageNewParams{}, params)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("custom auth requests = %d, want 2", got)
	}
}

func TestDroppedBodyRetries(t *testing.T) {
	for _, status := range []int{200, 400} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			llm, rec := setup(t, rudderstackai.WithLLMCallEvents(true))
			const message = `{"id":%q,"type":"message","role":"assistant","model":"claude-haiku-4-5","content":[],"usage":{"input_tokens":1,"output_tokens":1}}`
			payload := fmt.Sprintf(message, "dropped")
			if status == 400 {
				payload = `{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`
			}
			dropped := testkit.Reply{Status: status, JSON: []byte(payload), Headers: map[string]string{"Content-Length": strconv.Itoa(len(payload) + 1), "Retry-After-Ms": "1"}}
			good := testkit.Reply{JSON: []byte(fmt.Sprintf(message, "retried"))}
			llm.Script("anthropic.messages", dropped, good)
			opts := []option.RequestOption{option.WithBaseURL(llm.URL), option.WithAPIKey("sk-ant-test"), option.WithMaxRetries(1)}
			plain := anthropic.NewClient(opts...)
			tracked := anthropic.NewClient(append(opts, rudderanthropicv2.WithTracking())...)
			params := body(t, request(nil))
			plainMsg, plainErr := plain.Messages.New(context.Background(), anthropic.MessageNewParams{}, params)
			wantAttempts := len(llm.Requests("anthropic.messages"))
			wantStatus := "success"
			if status == 400 && plainErr != nil {
				wantStatus = "error"
				if apiErr, ok := plainErr.(*anthropic.Error); !ok || apiErr.StatusCode != 400 || wantAttempts != 1 {
					t.Fatalf("plain client: attempts=%d, error=%T %v", wantAttempts, plainErr, plainErr)
				}
			} else if plainErr != nil || plainMsg.ID != "retried" || wantAttempts != 2 {
				t.Fatalf("plain client: attempts=%d, message=%v, error=%v", wantAttempts, plainMsg, plainErr)
			}
			llm.Reset()
			llm.Script("anthropic.messages", dropped, good)
			msg, err := tracked.Messages.New(context.Background(), anthropic.MessageNewParams{}, params)
			if fmt.Sprintf("%T %v", err, err) != fmt.Sprintf("%T %v", plainErr, plainErr) || (err == nil && msg.ID != "retried") {
				t.Fatalf("tracked client: message=%v, error=%v", msg, err)
			}
			if got := len(llm.Requests("anthropic.messages")); got != wantAttempts {
				t.Fatalf("tracked requests = %d, plain requests = %d", got, wantAttempts)
			}
			events := rec.events(t)
			if len(events["ai_llm_response_received"]) != 1 || len(events["ai_response_received"]) != 1 {
				t.Fatalf("want one completed call: %v", events)
			}
			eq(t, events["ai_response_received"][0], "response_status", wantStatus)
		})
	}
}

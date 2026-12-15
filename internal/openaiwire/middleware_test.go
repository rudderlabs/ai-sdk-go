package openaiwire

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

type wireRecorder struct {
	mu     sync.Mutex
	tracks []analytics.Track
}

func (r *wireRecorder) Enqueue(msg analytics.Message) error {
	return testkit.AppendTrack(&r.mu, &r.tracks, msg)
}

func (*wireRecorder) Close() error { return nil }
func (*wireRecorder) Flush() error { return nil }

func newWireRecorder(t *testing.T) *wireRecorder {
	t.Helper()
	rec := &wireRecorder{}
	if err := rudderstackai.Configure(rudderstackai.WithAnalytics(rec), rudderstackai.WithLLMCallEvents(true), rudderstackai.WithCaptureContent(true)); err != nil {
		t.Fatal(err)
	}
	return rec
}

func (r *wireRecorder) checkCall(t *testing.T, want string) {
	t.Helper()
	rudderstackai.Flush(t.Context())
	calls := testkit.NamedTracks(testkit.SnapshotTracks(&r.mu, &r.tracks), "ai_llm_response_received")
	if want == "" {
		if len(calls) != 0 {
			t.Fatalf("want no calls, got %v", calls)
		}
		return
	}
	if len(calls) != 1 {
		t.Fatalf("want one call, got %v", calls)
	}
	got := calls[0].Properties
	for key, value := range req(t, want) {
		if asJSON(t, got[key]) != asJSON(t, value) {
			t.Errorf("%s = %v, want %v (call: %v)", key, got[key], value, got)
		}
	}
}

func wireRequest(t *testing.T, path, body string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.openai.test/v1"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func wireReply(request *http.Request, status int, headers http.Header, body string) *http.Response {
	return &http.Response{Request: request, StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}
}

func checkWireReply(t *testing.T, path, body, reply string, headers http.Header, want string) {
	t.Helper()
	rec := newWireRecorder(t)
	handle := Middleware("openai", rec, rudderstackai.CallDetails{}, nil)
	resp, err := handle(wireRequest(t, path, body), func(request *http.Request) (*http.Response, error) {
		if got := readWireBody(t, request.Body); got != body {
			t.Errorf("sent %q, want %q", got, body)
		}
		return wireReply(request, http.StatusOK, headers, reply), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := readWireBody(t, resp.Body); got != reply {
		t.Errorf("body = %q, want %q", got, reply)
	}
	rec.checkCall(t, want)
}

func readWireBody(t *testing.T, body io.ReadCloser) string {
	t.Helper()
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestClassifyStreamError(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"malformed", `{"error":`, "api_error"},
		{"null", `null`, "api_error"},
		{"rate limit", `{"error":{"code":"rate_limit_exceeded"}}`, "rate_limit"},
		{"nested quota error", `{"error":{"error":{"code":"insufficient_quota"}}}`, "rate_limit"},
		{"server error", `{"error":{"code":"server_error"}}`, "api_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyStreamError([]byte(tc.body)); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

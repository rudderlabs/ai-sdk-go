package ruddergenai_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/genai"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/testkit"
	"github.com/rudderlabs/ai-sdk-go/ruddergenai"
)

func TestGoogleSDKRetriesOneInvocationSpan(t *testing.T) {
	for _, inside := range []bool{false, true} {
		t.Run(fmt.Sprint(inside), func(t *testing.T) {
			rec := setup(t, rudderstackai.WithEmitSpans(true), rudderstackai.WithLLMCallEvents(true))
			llm.Script("google.generate", testkit.Reply{Status: 503, JSON: []byte(`{"error":{"code":503,"message":"busy"}}`)}, jsonReply(map[string]any{"responseId": "retry-answer", "modelVersion": model, "candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "ok"}}}, "finishReason": "STOP"}}, "usageMetadata": map[string]any{"promptTokenCount": 2, "candidatesTokenCount": 1}}))
			client := newClient(t, genai.BackendGeminiAPI, ruddergenai.HTTPClient(nil))
			ctx := context.Background()
			var i *rudderstackai.Interaction
			if inside {
				ctx, i = rudderstackai.StartInteraction(ctx, rudderstackai.InteractionOptions{UserID: "u", Classify: rudderstackai.Ptr(false)})
			}
			_, err := client.Models.GenerateContent(ctx, model, genai.Text("hello"), &genai.GenerateContentConfig{HTTPOptions: &genai.HTTPOptions{RetryOptions: &genai.HTTPRetryOptions{Attempts: rudderstackai.Ptr(int32(2)), InitialDelay: rudderstackai.Ptr(0.001), Jitter: rudderstackai.Ptr(0.0)}}})
			if err != nil {
				t.Fatal(err)
			}
			if i != nil {
				i.End(rudderstackai.EndOptions{})
			}
			if got := len(llm.Requests("google.generate")); got != 2 {
				t.Fatalf("attempts=%d", got)
			}
			spans, calls := 0, 0
			for _, m := range rec.events(t) {
				if m.Event == "ai_otel_span" {
					spans++
				}
				if m.Event == "ai_llm_response_received" {
					calls++
				}
			}
			if spans != 1 || calls != 1 {
				t.Fatalf("spans=%d calls=%d", spans, calls)
			}
		})
	}
}

func TestGoogleSpansOffRetriesMatchMain(t *testing.T) {
	for _, inside := range []bool{false, true} {
		t.Run(fmt.Sprint(inside), func(t *testing.T) {
			rec := setup(t, rudderstackai.WithEmitSpans(false), rudderstackai.WithLLMCallEvents(true))
			llm.Script("google.generate", testkit.Reply{Status: 503, JSON: []byte(`{"error":{"code":503,"message":"busy"}}`)}, jsonReply(reply([]any{m{"text": "ok"}}, m{"promptTokenCount": 2, "candidatesTokenCount": 1}, "STOP")))
			client := newClient(t, genai.BackendGeminiAPI, ruddergenai.HTTPClient(nil))
			ctx := context.Background()
			var owner *rudderstackai.Interaction
			if inside {
				ctx, owner = rudderstackai.StartInteraction(ctx, rudderstackai.InteractionOptions{UserID: "alice"})
			}
			_, err := client.Models.GenerateContent(ctx, model, genai.Text("hello"), &genai.GenerateContentConfig{HTTPOptions: &genai.HTTPOptions{RetryOptions: &genai.HTTPRetryOptions{Attempts: rudderstackai.Ptr(int32(2)), InitialDelay: rudderstackai.Ptr(0.001)}}})
			if err != nil {
				t.Fatal(err)
			}
			if owner != nil {
				owner.End(rudderstackai.EndOptions{})
			}
			calls := 0
			for _, event := range rec.events(t) {
				if event.Event == "ai_llm_response_received" {
					calls++
				}
				if event.Event == "ai_otel_span" {
					t.Fatal("disabled span")
				}
			}
			if calls != 2 {
				t.Fatalf("calls=%d, origin/main records 2", calls)
			}
		})
	}
}

// closeSignal sits above the tracking transport and closes closed once genai closes a response
// body: kit returns that body only after it holds the failed attempt.
type closeSignal struct {
	base   http.RoundTripper
	once   sync.Once
	closed chan struct{}
}

func (c *closeSignal) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(req)
	if err == nil {
		resp.Body = &signalBody{ReadCloser: resp.Body, c: c}
	}
	return resp, err
}

type signalBody struct {
	io.ReadCloser
	c *closeSignal
}

func (b *signalBody) Close() error {
	err := b.ReadCloser.Close()
	b.c.once.Do(func() { close(b.c.closed) })
	return err
}

// Flush while genai waits to retry a held 503 leaves the attempt for the retry: one span and one
// successful call. Flush itself finishes the still-pending span as cancelled, as on main.
func TestGoogleFlushDuringBackoffKeepsOneSpan(t *testing.T) {
	rec := setup(t, rudderstackai.WithEmitSpans(true), rudderstackai.WithLLMCallEvents(true))
	llm.Script("google.generate", testkit.Reply{Status: 503, JSON: []byte(`{"error":{"code":503,"message":"busy"}}`)}, jsonReply(reply([]any{m{"text": "ok"}}, m{"promptTokenCount": 2, "candidatesTokenCount": 1}, "STOP")))
	sig := &closeSignal{base: ruddergenai.HTTPClient(nil).Transport, closed: make(chan struct{})}
	client := newClient(t, genai.BackendGeminiAPI, &http.Client{Transport: sig})
	done := make(chan error, 1)
	go func() {
		_, err := client.Models.GenerateContent(context.Background(), model, genai.Text("hello"), &genai.GenerateContentConfig{HTTPOptions: &genai.HTTPOptions{RetryOptions: &genai.HTTPRetryOptions{Attempts: rudderstackai.Ptr(int32(2)), InitialDelay: rudderstackai.Ptr(0.6), Jitter: rudderstackai.Ptr(0.0)}}})
		done <- err
	}()
	select {
	case <-sig.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("genai never closed the failed response")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rudderstackai.Flush(ctx)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	spans, calls := 0, 0
	for _, e := range rec.events(t) {
		switch e.Event {
		case "ai_otel_span":
			spans++
		case "ai_llm_response_received":
			calls++
			if e.Properties["error_type"] != nil {
				t.Fatalf("retried call recorded as failed: %v", e.Properties["error_type"])
			}
		}
	}
	if spans != 1 || calls != 1 {
		t.Fatalf("spans=%d calls=%d", spans, calls)
	}
}

type countingRefusal struct{ n atomic.Int32 }

func (r *countingRefusal) RoundTrip(*http.Request) (*http.Response, error) {
	r.n.Add(1)
	return nil, syscall.ECONNREFUSED
}

// Attempts held while a flush runs get the one-second grace too. One call's held attempt keeps
// Flush waiting while another call's retry fails again; that fresh attempt must not hold Flush for
// ten seconds.
func TestGoogleRetryFailingDuringFlushGetsShortGrace(t *testing.T) {
	rec := setup(t, rudderstackai.WithEmitSpans(true), rudderstackai.WithLLMCallEvents(true))
	rt := &countingRefusal{}
	client := newClient(t, genai.BackendGeminiAPI, ruddergenai.HTTPClient(&http.Client{Transport: rt}))
	var wg sync.WaitGroup
	for _, attempts := range []int32{1, 3} {
		wg.Go(func() {
			_, _ = client.Models.GenerateContent(context.Background(), model, genai.Text("hello"), &genai.GenerateContentConfig{HTTPOptions: &genai.HTTPOptions{RetryOptions: &genai.HTTPRetryOptions{Attempts: &attempts, InitialDelay: rudderstackai.Ptr(0.2), Jitter: rudderstackai.Ptr(0.0)}}})
		})
	}
	for rt.n.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // inside the 200 ms backoff: both first attempts are held
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !rudderstackai.Flush(ctx) {
		t.Fatal("Flush waited out the grace of an attempt held during it")
	}
	wg.Wait()
	spans := 0
	for _, e := range rec.events(t) {
		if e.Event == "ai_otel_span" {
			spans++
		}
	}
	if spans != 2 || rt.n.Load() != 4 {
		t.Fatalf("spans=%d attempts=%d", spans, rt.n.Load())
	}
}

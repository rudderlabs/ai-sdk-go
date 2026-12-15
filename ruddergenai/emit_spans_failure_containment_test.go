package ruddergenai_test

import (
	"context"
	"fmt"
	"net/http"
	"syscall"
	"testing"
	"time"

	"google.golang.org/genai"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/ruddergenai"
)

type refusingSpanTransport struct{ attempts int }

func (r *refusingSpanTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.attempts++
	return nil, syscall.ECONNREFUSED
}

func TestGoogleConnectionRefusalFinishesSpanAndFlush(t *testing.T) {
	for _, attempts := range []int32{0, 1, 2} {
		for _, inside := range []bool{false, true} {
			t.Run(fmt.Sprintf("attempts=%d/inside=%v", attempts, inside), func(t *testing.T) {
				rec := setup(t, rudderstackai.WithEmitSpans(true), rudderstackai.WithLLMCallEvents(true))
				rt := &refusingSpanTransport{}
				client := newClient(t, genai.BackendGeminiAPI, ruddergenai.HTTPClient(&http.Client{Transport: rt}))
				ctx := context.Background()
				var owner *rudderstackai.Interaction
				if inside {
					ctx, owner = rudderstackai.StartInteraction(ctx, rudderstackai.InteractionOptions{UserID: "u"})
					defer owner.End(rudderstackai.EndOptions{})
				}
				var config *genai.GenerateContentConfig
				if attempts > 0 {
					config = &genai.GenerateContentConfig{HTTPOptions: &genai.HTTPOptions{RetryOptions: &genai.HTTPRetryOptions{Attempts: &attempts, InitialDelay: rudderstackai.Ptr(0.001), Jitter: rudderstackai.Ptr(0.0)}}}
				}
				_, err := client.Models.GenerateContent(ctx, model, genai.Text("hello"), config)
				if err == nil {
					t.Fatal("provider error lost")
				}
				flush, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				if !rudderstackai.Flush(flush) {
					t.Fatal("Flush timed out after settled Google invocation")
				}
				// Explicit interactions are not tracked by Flush; allow the bounded retry grace.
				deadline := time.Now().Add(2 * time.Second)
				for {
					rec.mu.Lock()
					spans := 0
					for _, m := range rec.msgs {
						if m.Event == "ai_otel_span" {
							spans++
						}
					}
					rec.mu.Unlock()
					if spans > 0 || time.Now().After(deadline) {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				spans := 0
				for _, m := range rec.events(t) {
					if m.Event == "ai_otel_span" {
						spans++
						if m.Properties["status_code"] != "error" {
							t.Fatal("refusal succeeded")
						}
					}
				}
				if spans != 1 {
					t.Fatalf("spans=%d", spans)
				}
				want := int(attempts)
				if want == 0 {
					want = 1
				}
				if rt.attempts != want {
					t.Fatalf("attempts=%d want %d", rt.attempts, want)
				}
			})
		}
	}
}

// A retry more than a second after its refused attempt still extends the attempt's span, as
// genai's default retry gaps (up to 9 s) need. Flush waits for the last attempt no longer than the
// one-second grace other clients get.
func TestGoogleRetryAfterOneSecondKeepsOneSpan(t *testing.T) {
	rec := setup(t, rudderstackai.WithEmitSpans(true), rudderstackai.WithLLMCallEvents(true))
	rt := &refusingSpanTransport{}
	client := newClient(t, genai.BackendGeminiAPI, ruddergenai.HTTPClient(&http.Client{Transport: rt}))
	retry := &genai.HTTPRetryOptions{Attempts: rudderstackai.Ptr(int32(2)), InitialDelay: rudderstackai.Ptr(1.05), Jitter: rudderstackai.Ptr(0.0)}
	if _, err := client.Models.GenerateContent(context.Background(), model, genai.Text("hello"), &genai.GenerateContentConfig{HTTPOptions: &genai.HTTPOptions{RetryOptions: retry}}); err == nil {
		t.Fatal("provider error lost")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !rudderstackai.Flush(ctx) {
		t.Fatal("Flush waited out the retry grace")
	}
	spans := 0
	for _, m := range rec.events(t) {
		if m.Event == "ai_otel_span" {
			spans++
		}
	}
	if spans != 1 || rt.attempts != 2 {
		t.Fatalf("spans=%d attempts=%d", spans, rt.attempts)
	}
}

// Shutdown while a refused call outside an interaction is held records the call before it ends the
// implicit interaction, which keeps Shutdown's status and end reason. With retries off, the longer
// Google GenAI grace has not run out after 1.5 s; with one left, Shutdown lands in the 5 s retry
// delay, long enough that the retry does not start before the events are read.
func TestGoogleShutdownRecordsHeldRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts int32
		wait     time.Duration
	}{{"retries off", 1, 1500 * time.Millisecond}, {"in retry delay", 2, 100 * time.Millisecond}} {
		t.Run(tc.name, func(t *testing.T) {
			rec := setup(t, rudderstackai.WithEmitSpans(true), rudderstackai.WithLLMCallEvents(true))
			rt := &countingRefusal{}
			client := newClient(t, genai.BackendGeminiAPI, ruddergenai.HTTPClient(&http.Client{Transport: rt}))
			callCtx, stop := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = client.Models.GenerateContent(callCtx, model, genai.Text("hello"), &genai.GenerateContentConfig{HTTPOptions: &genai.HTTPOptions{RetryOptions: &genai.HTTPRetryOptions{Attempts: &tc.attempts, InitialDelay: rudderstackai.Ptr(5.0), Jitter: rudderstackai.Ptr(0.0)}}})
			}()
			for rt.n.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(tc.wait)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if !rudderstackai.Shutdown(ctx) {
				t.Fatal("Shutdown timed out")
			}
			response := rec.response(t)
			calls := 0
			for _, e := range rec.events(t) {
				if e.Event == "ai_llm_response_received" {
					calls++
					if e.Properties["error_type"] != "connection_error" {
						t.Fatalf("error_type=%v", e.Properties["error_type"])
					}
				}
			}
			stop()
			<-done
			if calls != 1 {
				t.Fatalf("calls=%d", calls)
			}
			want(t, response, "llm_call_count", 1)
			want(t, response, "response_status", "incomplete")
			want(t, response, "end_reason", "shutdown")
		})
	}
}

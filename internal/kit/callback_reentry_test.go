package kit

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	analytics "github.com/rudderlabs/analytics-go/v4"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/hook"
)

type reentryHandler struct {
	event  func()
	finish func()
}

func (h *reentryHandler) OnEvent(string, []byte) {
	if h.event != nil {
		h.event()
	}
}
func (h *reentryHandler) Finish(End, string) {
	if h.finish != nil {
		h.finish()
	}
}
func (h *reentryHandler) Complete() bool { return false }
func TestSDK6111StreamCallbacksReenter(t *testing.T) {
	for _, kind := range []string{"event", "finish"} {
		for _, threaded := range []bool{false, true} {
			t.Run(kind+map[bool]string{false: "/same", true: "/goroutine"}[threaded], func(t *testing.T) {
				h := &reentryHandler{}
				body := io.NopCloser(strings.NewReader("data: value\n\n"))
				b := &sseBody{src: body, reader: bufio.NewReader(body), h: h, ctx: context.Background()}
				progress := make(chan bool, 1)
				fn := func() {
					if threaded {
						done := make(chan struct{})
						go func() { defer close(done); _ = b.Close() }()
						select {
						case <-done:
							progress <- true
						case <-time.After(time.Second):
							progress <- false
						}
					} else {
						_ = b.Close()
						progress <- true
					}
				}
				if kind == "event" {
					h.event = fn
				} else {
					h.finish = fn
				}
				done := make(chan struct{})
				go func() { defer close(done); _, _ = io.ReadAll(b) }()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatal("stream callback deadlocked")
				}
				select {
				case ok := <-progress:
					if !ok {
						t.Fatal("callback blocked")
					}
				case <-time.After(time.Second):
					t.Fatal("callback not invoked")
				}
			})
		}
	}
}

type retryCallbackClient struct {
	*recorder
	callback func()
}

func (c *retryCallbackClient) Enqueue(m analytics.Message) error {
	err := c.recorder.Enqueue(m)
	if c.callback != nil {
		c.callback()
	}
	return err
}

func TestSDK6111RetryBodyCallbackReenter(t *testing.T) {
	for _, threaded := range []bool{false, true} {
		t.Run(map[bool]string{false: "same", true: "goroutine"}[threaded], func(t *testing.T) {
			r := newRecorder(t)
			client := &retryCallbackClient{recorder: r}
			if err := rudderstackai.Configure(rudderstackai.WithAnalytics(client), rudderstackai.WithLLMCallEvents(true), rudderstackai.WithEmitSpans(false)); err != nil {
				t.Fatal(err)
			}
			_, i := rudderstackai.StartInteraction(context.Background(), rudderstackai.InteractionOptions{UserID: "u", Analytics: client})
			req, err := http.NewRequest(http.MethodPost, "http://provider.example", nil)
			if err != nil {
				t.Fatal(err)
			}
			a := &attempt{spec: &Spec{}, call: &Call{Interaction: i, HTTPRequest: req, Provider: "openai", Model: "gpt-4o", StartedAt: time.Now()}, errorType: "api_error"}
			retried.mu.Lock()
			retried.m[a.key] = a
			retried.mu.Unlock()
			b := &probeBody{ReadCloser: io.NopCloser(strings.NewReader("body")), a: a}
			progress := make(chan bool, 1)
			var fired atomic.Bool
			client.callback = func() {
				if !fired.CompareAndSwap(false, true) {
					return
				}
				if threaded {
					done := make(chan struct{})
					go func() { defer close(done); _ = b.Close() }()
					select {
					case <-done:
						progress <- true
					case <-time.After(time.Second):
						progress <- false
					}
				} else {
					_ = b.Close()
					progress <- true
				}
			}
			done := make(chan struct{})
			go func() { defer close(done); _, _ = io.ReadAll(b) }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("retry callback deadlocked")
			}
			select {
			case ok := <-progress:
				if !ok {
					t.Fatal("retry callback blocked")
				}
			case <-time.After(time.Second):
				t.Fatal("callback not invoked")
			}
			i.End(rudderstackai.EndOptions{})
		})
	}
}

func TestFlushWaitsForReservedStreamCompletion(t *testing.T) {
	r := newRecorder(t)
	if err := rudderstackai.Configure(rudderstackai.WithAnalytics(r), rudderstackai.WithEmitSpans(true)); err != nil {
		t.Fatal(err)
	}
	ctx, i := rudderstackai.StartInteraction(context.Background(), rudderstackai.InteractionOptions{UserID: "u"})
	ctx, span := hook.Tracing.BeginWrapper(ctx, i, time.Now())
	call := &Call{Interaction: i, Span: span, Provider: "openai", Model: "gpt-4o", StartedAt: time.Now()}
	observer := NewObserver(call)
	observer.InputTokens = rudderstackai.Ptr(10)
	h := &reentryHandler{finish: func() { observer.Finish(Completed, "") }}
	body := &sseBody{ctx: ctx, h: h, span: span}
	body.mu.Lock()
	body.end(io.EOF)
	body.mu.Unlock()
	flushCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	early := rudderstackai.Flush(flushCtx)
	cancel()
	body.drainCallbacks()
	i.End(rudderstackai.EndOptions{})
	if early {
		t.Error("flush returned true before stream reporting")
	}
	flushCtx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !rudderstackai.Flush(flushCtx) {
		t.Error("completion did not settle")
	}
	spans := r.named("ai_otel_span")
	if len(spans) != 1 {
		t.Fatalf("spans: %v", spans)
	}
	p := spans[0].Properties
	if p["status_code"] != "ok" {
		t.Fatalf("span: %v", p)
	}
	genAI := p["gen_ai"].(map[string]any)
	if genAI["input_tokens"] != 10 {
		t.Fatalf("usage: %v", genAI)
	}
}

// Close from another goroutine returns after the reader's callbacks report the stream, so the
// app's next step (a tracing twin, End) sees the call.
func TestCloseWaitsForReaderReport(t *testing.T) {
	h := &reentryHandler{}
	body := io.NopCloser(strings.NewReader("data: value\n\n"))
	b := &sseBody{src: body, reader: bufio.NewReader(body), h: h, ctx: context.Background()}
	inEvent, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h.event = func() { close(inEvent); <-release }
	h.finish = func() { close(finished) }
	go func() { _, _ = io.ReadAll(b) }()
	<-inEvent
	time.AfterFunc(20*time.Millisecond, func() { close(release) })
	_ = b.Close()
	select {
	case <-finished:
	default:
		t.Fatal("Close returned before the reader reported the stream")
	}
}

// Reading a stream looks up no goroutine: Close checks its own stack once.
func TestReadsLookUpNoGoroutine(t *testing.T) {
	lookup := hook.Caller
	var lookups atomic.Int32
	hook.Caller = func() uint64 { lookups.Add(1); return lookup() }
	defer func() { hook.Caller = lookup }()
	body := io.NopCloser(strings.NewReader(strings.Repeat("data: value\n\n", 50)))
	b := &sseBody{src: body, reader: bufio.NewReader(body), h: &reentryHandler{}, ctx: context.Background()}
	_, _ = io.ReadAll(b)
	_ = b.Close()
	if n := lookups.Load(); n != 0 {
		t.Fatalf("lookups=%d", n)
	}
}

// After the stream moves from one reading goroutine to another, Close from elsewhere still waits
// for the new reader's report, and Close inside the new reader's callback does not wait for itself.
func TestCloseAfterReaderHandoff(t *testing.T) {
	for _, inside := range []bool{false, true} {
		t.Run(map[bool]string{false: "elsewhere", true: "inside"}[inside], func(t *testing.T) {
			h := &reentryHandler{}
			body := io.NopCloser(strings.NewReader("data: one\n\ndata: two\n\n"))
			b := &sseBody{src: body, reader: bufio.NewReader(body), h: h, ctx: context.Background()}
			var events atomic.Int32
			inEvent, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var took time.Duration
			h.event = func() {
				if events.Add(1) != 2 {
					return
				}
				if inside {
					start := time.Now()
					_ = b.Close()
					took = time.Since(start)
					return
				}
				close(inEvent)
				<-release
			}
			h.finish = func() { close(finished) }
			buf := make([]byte, 1)
			for events.Load() < 1 {
				if _, err := b.Read(buf); err != nil {
					t.Fatal(err)
				}
			}
			read := make(chan struct{})
			go func() { defer close(read); _, _ = io.ReadAll(b) }()
			if inside {
				<-read
				if took >= readerReportWait {
					t.Fatalf("Close inside the callback waited %v", took)
				}
				return
			}
			<-inEvent
			time.AfterFunc(20*time.Millisecond, func() { close(release) })
			_ = b.Close()
			select {
			case <-finished:
			default:
				t.Fatal("Close returned before the new reader reported the stream")
			}
			<-read
		})
	}
}

// Close far below a stream callback still finds the callback loop and does not wait for itself.
func TestCloseDeepInCallbackDoesNotWait(t *testing.T) {
	h := &reentryHandler{}
	body := io.NopCloser(strings.NewReader("data: value\n\n"))
	b := &sseBody{src: body, reader: bufio.NewReader(body), h: h, ctx: context.Background()}
	var took time.Duration
	var deep func(int)
	deep = func(n int) {
		if n == 0 {
			start := time.Now()
			_ = b.Close()
			took = time.Since(start)
			return
		}
		deep(n - 1)
	}
	h.event = func() { deep(1000) }
	_, _ = io.ReadAll(b)
	if took >= readerReportWait {
		t.Fatalf("Close waited %v", took)
	}
}

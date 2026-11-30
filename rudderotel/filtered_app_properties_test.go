package rudderotel

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestExporterFilteredAppPropertiesSkipWalk(t *testing.T) {
	if os.Getenv("AI137_FILTERED_EXPORTER") == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestExporterFilteredAppPropertiesSkipWalk$")
		cmd.Env = append(os.Environ(), "AI137_FILTERED_EXPORTER=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("filtered graph traversal did not finish: %v (%v)\n%s", err, ctx.Err(), out)
		}
		return
	}
	var graph any = map[string]any{"leaf": true}
	for range 32 {
		graph = map[string]any{"left": graph, "right": graph}
	}
	extra := map[string]any{"span_id": graph, "keep": "x"}
	extra["self"] = extra
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() {
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	_, span := provider.Tracer("test").Start(context.Background(), "lookup")
	span.End()
	event, err := SpanToTrack(recorder.Ended()[0], Options{ExtraProperties: extra})
	if err != nil || event == nil {
		t.Fatalf("span event lost: %v", err)
	}
	if event.Properties["keep"] != "x" || event.Properties["span_id"] != span.SpanContext().SpanID().String() {
		t.Fatal("exporter lost SDK field or sibling")
	}
	if _, present := event.Properties["self"]; present {
		t.Fatal("exporter lost the supplying root")
	}
}

package rudderotel

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestAppValueCyclesExporterExtraProperties(t *testing.T) {
	for _, source := range []string{"ExtraProperties", "ExtraPropertiesFrom"} {
		for _, kind := range []string{"CycleEdgeDropped", "Deep100000CutAt64"} {
			t.Run(source+"/"+kind, func(t *testing.T) {
				var value any
				var expected any = map[string]any{}
				if kind == "CycleEdgeDropped" {
					m := map[string]any{}
					m["self"] = m
					value = m
				} else {
					value = "leaf"
					for range 100_000 {
						value = map[string]any{"next": value}
					}
					for range 62 {
						expected = map[string]any{"next": expected}
					}
				}
				extra := map[string]any{"bad": value, "keep": "x"}
				recorder := tracetest.NewSpanRecorder()
				provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
				t.Cleanup(func() {
					if err := provider.Shutdown(context.Background()); err != nil {
						t.Error(err)
					}
				})
				_, span := provider.Tracer("test").Start(context.Background(), "lookup")
				span.End()
				options := Options{ExtraProperties: extra}
				if source == "ExtraPropertiesFrom" {
					options.ExtraProperties = nil
					options.ExtraPropertiesFrom = func(sdktrace.ReadOnlySpan) map[string]any { return extra }
				}
				event, err := SpanToTrack(recorder.Ended()[0], options)
				if err != nil || event == nil {
					t.Fatalf("span event lost: %v", err)
				}
				if !reflect.DeepEqual(event.Properties["bad"], expected) || event.Properties["keep"] != "x" {
					t.Fatal("exporter properties differ")
				}
				if _, err := json.Marshal(event); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestAppValueCyclesExporterTypedCycleKnownLimit(t *testing.T) {
	type namedMap map[string]any
	value := namedMap{}
	value["self"] = value
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() {
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	_, span := provider.Tracer("test").Start(context.Background(), "lookup")
	span.End()
	event, err := SpanToTrack(recorder.Ended()[0], Options{ExtraProperties: map[string]any{"typed": value}})
	if err == nil || event != nil {
		t.Fatal("typed cycle should keep the existing encoding/json mapping failure")
	}
}

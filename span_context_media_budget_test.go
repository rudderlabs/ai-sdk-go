package rudderstackai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rudderlabs/ai-sdk-go/internal/hook"
)

func TestSpanContextMediaSurvivesAppWalkBudget(t *testing.T) {
	nodes, whole := maxWalkNodes, maxWholeValues
	maxWalkNodes, maxWholeValues = 1000, 64*1000
	t.Cleanup(func() { maxWalkNodes, maxWholeValues = nodes, whole })
	type mediaMarker struct{ key, value string }
	var markers []mediaMarker
	for _, kind := range []string{"image", "audio", "video", "document", "file", "media", "blob", "image-data", "file-data", "input_audio", "input_image", "input_file", "Buffer"} {
		markers = append(markers, mediaMarker{"type", kind})
	}
	markers = append(markers, mediaMarker{"type", "uri"}, mediaMarker{"type", "raw-uri"})
	for _, key := range []string{"mime_type", "mimeType", "media_type", "mediaType", "source_type"} {
		markers = append(markers, mediaMarker{key, "application/octet-stream"})
	}
	for _, capture := range []bool{false, true} {
		for _, path := range []string{"context", "root", "interaction", "wrapper", "replacement", "fallback"} {
			t.Run(fmt.Sprintf("capture=%t/%s", capture, path), func(t *testing.T) {
				r := setupAI(t, WithEmitSpans(true), WithCaptureContent(capture))
				old := hook.Tracing.AdoptOTelCall
				t.Cleanup(func() { hook.Tracing.AdoptOTelCall = old })
				hook.Tracing.AdoptOTelCall = nil
				if path == "replacement" || path == "fallback" {
					hook.Tracing.AdoptOTelCall = func(_ context.Context, _ any, _ uint64, admit func(hook.OTelCall) bool) (hook.OTelCall, bool) {
						o := hook.OTelCall{TraceID: "11111111111111111111111111111111", SpanID: "2222222222222222", Adopted: true}
						ok := admit(o)
						return o, ok && path == "replacement"
					}
				}
				for _, marker := range markers {
					t.Run(marker.key+"="+marker.value, func(t *testing.T) {
						const secret = "PRIVATE_MEDIA_BUDGET_SENTINEL"
						secretBytes := make([]any, len(secret))
						for n := range secret {
							secretBytes[n] = int(secret[n])
						}
						secretJSON, _ := json.Marshal(secretBytes)
						media := map[string]any{marker.key: marker.value}
						switch marker.value {
						case "uri":
							media["uri"] = "data:image/png;base64," + secret
							media["content"] = secret
						case "raw-uri":
							media["type"] = json.RawMessage(`"uri"`)
							media["uri"] = "data:application/x-custom~variant;base64," + secret
							media["content"] = secret
						default:
							for _, key := range []string{"data", "bytes", "base64", "b64_json"} {
								media[key] = secret
							}
						}
						if marker.value == "Buffer" { // a Buffer's payload is its byte data, which capture drops
							media = map[string]any{"type": "Buffer", "data": secretBytes}
						}
						if marker.value == "blob" || marker.value == "image-data" || marker.value == "file-data" {
							media["content"] = secret
						}
						for n := range 20 {
							media[fmt.Sprintf("scalar%02d", n)] = n
						}
						padding := make([]any, maxWalkNodes+10)
						for n := range padding {
							padding[n] = media
						}
						media["padding"] = padding
						keys := len(media)
						app := map[string]any{"media": media}
						if path == "root" {
							app = media
						}
						ctx := WithValues(context.Background(), ContextValues{UserID: "u", Context: app})
						var owner *Interaction
						if path != "context" && path != "root" {
							ctx, owner = StartInteraction(ctx, InteractionOptions{Classify: Ptr(false)})
							defer owner.End(EndOptions{})
						}
						outcomes := []error{nil, errors.New("failed"), context.Canceled, context.DeadlineExceeded}
						// Map iteration can put the payload before padding and its marker after it.
						for n := range 20 {
							r.reset()
							var s *Span
							if path == "context" || path == "root" || path == "interaction" {
								_, s = StartSpan(ctx, SpanOptions{Name: "media", Operation: "execute_tool"})
							} else {
								_, s = beginWrapperSpan(ctx, owner, time.Now())
							}
							if path == "replacement" && !s.replaced {
								t.Fatal("OTel span was not replaced")
							}
							s.End(outcomes[n%len(outcomes)])
							events := r.named("ai_otel_span")
							if len(events) != 1 {
								t.Fatalf("got %d spans", len(events))
							}
							b, err := json.Marshal(events[0])
							if err != nil {
								t.Fatal(err)
							}
							if strings.Contains(string(b), secret) || strings.Contains(string(b), string(secretJSON[1:len(secretJSON)-1])) {
								t.Fatalf("span leaked media with %s=%s on iteration %d", marker.key, marker.value, n)
							}
						}
						if len(media) != keys || media["content"] != nil && media["content"] != secret || len(media["padding"].([]any)) != len(padding) {
							t.Fatal("caller media was mutated")
						}
					})
				}
			})
		}
	}
}

// A cut that leaves a data: URI part's type and uri in place still sends it as a blob.
func TestSpanContextDataURIKeepsBlobMetadataAfterACut(t *testing.T) {
	for _, root := range []bool{false, true} {
		for _, cut := range []string{"cycle", "depth"} {
			for _, capture := range []bool{false, true} {
				t.Run(fmt.Sprintf("root=%t/%s/capture=%t", root, cut, capture), func(t *testing.T) {
					r := setupAI(t, WithEmitSpans(true), WithCaptureContent(capture))
					media := map[string]any{"type": "uri", "uri": "data:image/png;base64,PRIVATE", "content": "PRIVATE"}
					if cut == "cycle" {
						media["cut"] = media
					} else {
						var deep any = "leaf"
						for range 70 {
							deep = map[string]any{"next": deep}
						}
						media["cut"] = deep
					}
					app := map[string]any{"part": media}
					if root {
						app = media
					}
					ctx := WithValues(context.Background(), ContextValues{UserID: "u", Context: app})
					_, s := StartSpan(ctx, SpanOptions{Name: "uri", Operation: "execute_tool"})
					s.End(nil)
					events := r.named("ai_otel_span")
					if len(events) != 1 {
						t.Fatalf("got %d spans", len(events))
					}
					got := cyclicAppContext(events[0])
					if !root {
						got, _ = got["part"].(map[string]any)
					}
					_, uri := got["uri"]
					_, content := got["content"]
					if got["type"] != "blob" || got["mime_type"] != "image/png" || uri || content {
						t.Fatalf("got %v", got)
					}
					if len(media) != 4 || media["type"] != "uri" {
						t.Fatal("caller media was mutated")
					}
				})
			}
		}
	}
}

// A cut elsewhere in a part leaves a kept type to capture, as before the walk had a bound.
func TestSpanContextKeptTypeIsClassifiedAfterACut(t *testing.T) {
	for _, capture := range []bool{false, true} {
		t.Run(fmt.Sprintf("capture=%t", capture), func(t *testing.T) {
			r := setupAI(t, WithEmitSpans(true), WithCaptureContent(capture))
			text := map[string]any{"type": json.RawMessage(`"text"`), "content": "hello"}
			text["loop"] = text
			image := map[string]any{"type": json.RawMessage(`"image"`), "data": "PRIVATE"}
			image["loop"] = image
			ctx := WithValues(context.Background(), ContextValues{UserID: "u", Context: map[string]any{"text": text, "image": image}})
			_, s := StartSpan(ctx, SpanOptions{Name: "text", Operation: "execute_tool"})
			s.End(nil)
			events := r.named("ai_otel_span")
			if len(events) != 1 {
				t.Fatalf("got %d spans", len(events))
			}
			got := cyclicAppContext(events[0])
			if part, _ := got["text"].(map[string]any); part["content"] != "hello" {
				t.Fatalf("text part = %v", got["text"])
			}
			if b, _ := json.Marshal(events[0]); strings.Contains(string(b), "PRIVATE") {
				t.Fatal("span leaked image data")
			}
		})
	}
}

// A snapshot taken after the bound cut a media marker omits its payload, so a resumed span
// that sees the payload without its marker cannot send it.
func TestResumedSpanContextOmitsPayloadWhoseMarkerWasCut(t *testing.T) {
	nodes, whole := maxWalkNodes, maxWholeValues
	maxWalkNodes, maxWholeValues = 1000, 64*1000
	t.Cleanup(func() { maxWalkNodes, maxWholeValues = nodes, whole })
	const secret = "PRIVATE_MEDIA_SNAPSHOT_SENTINEL"
	r := setupAI(t, WithEmitSpans(true))
	// Map iteration can put the payload before padding and its marker after it.
	for n := range 40 {
		media := map[string]any{"type": "image", "data": secret}
		padding := make([]any, maxWalkNodes+10)
		for k := range padding {
			padding[k] = media
		}
		media["padding"] = padding
		_, original := StartInteraction(context.Background(), InteractionOptions{UserID: "u", NoPromptEvent: true, Context: map[string]any{"media": media}})
		paused, ok := original.Pause(PauseOptions{})
		if !ok {
			t.Fatal("pause failed")
		}
		data, err := json.Marshal(paused)
		if err != nil {
			t.Fatal(err)
		}
		var saved PausedInteraction
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		r.reset()
		ctx, restored := StartInteraction(context.Background(), InteractionOptions{Resume: &saved})
		_, s := StartSpan(ctx, SpanOptions{Name: "media", Operation: "execute_tool"})
		s.End(nil)
		restored.End(EndOptions{})
		events := r.named("ai_otel_span")
		if len(events) != 1 {
			t.Fatalf("got %d spans", len(events))
		}
		b, err := json.Marshal(events[0])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), secret) {
			t.Fatalf("resumed span leaked media on iteration %d", n)
		}
	}
}

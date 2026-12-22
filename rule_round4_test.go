package rudderstackai

import (
	"encoding/json"
	"strings"
	"testing"
)

type round4Marker string

func (marker *round4Marker) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(*marker))
}

func TestRound4ObservedIntersection(t *testing.T) {
	for _, name := range []string{"serializer", "append", "buffer", "budget", "opaque-marker"} {
		t.Run(name, func(t *testing.T) {
			eachRuleCapture(t, func(t *testing.T, capture bool) {
				setupAI(t, WithEmitSpans(true))
				const private = "PRIVATE_CANARY"
				handler := map[string]any{"keep": true}
				delivered := map[string]any{"keep": true}
				marker, secret := round4Marker("blob"), private
				row := &round3Row{Label: &secret}
				items := make([]any, 1, 2)
				items[0] = private
				want := `{"keep":true}`
				switch name {
				case "serializer":
					handler["row"], delivered["row"] = row, "PUBLIC"
				case "append":
					handler["items"], delivered["items"] = items, []any{"PUBLIC"}
				case "buffer":
					handler["type"], handler["data"] = "Buffer", []int{65, 66}
				case "budget":
					smallBudget(t)
					handler["row"] = private
					delivered["row"] = make([]any, 800)
				case "opaque-marker":
					handler["type"], delivered["type"] = &marker, "blob"
					want = `{"keep":true,"type":"blob"}`
				}
				recorder := runReviewObservedRule(t, capture, handler, delivered, nil, ToolEventRule{
					When: func(map[string]any, any) bool {
						if name == "opaque-marker" {
							marker = private
						}
						return true
					},
					Properties: func(map[string]any, any) map[string]any {
						switch name {
						case "serializer":
							return map[string]any{"picked": row, "wrapped": struct{ Row *round3Row }{row}}
						case "append":
							handler["items"] = append(items, "extra")
							return map[string]any{"picked": handler, "appended_alias": handler["items"]}
						case "buffer":
							delete(handler, "type")
							handler["data"] = private
						case "budget":
							return map[string]any{"a_pad": make([]any, 300), "picked": handler, "z_tail": private}
						}
						return map[string]any{"picked": handler}
					},
				})
				props := recorder.wait(t, "looked_up", 1)[0].Properties
				if all := mustJSON(recorder.all()); strings.Contains(all, private) {
					t.Errorf("telemetry contains private data: %s", all)
				}
				if _, present := props["appended_alias"]; present {
					t.Error("appended_alias must be omitted")
				}
				if name == "serializer" {
					if props["picked"] != "PUBLIC" || mustJSON(props["wrapped"]) != `{"Row":"PUBLIC"}` {
						t.Errorf("want delivered serializer output, got %v", props)
					}
				} else if name == "budget" {
					for _, key := range []string{"picked", "z_tail"} {
						if _, present := props[key]; present {
							t.Errorf("%s must be omitted", key)
						}
					}
					if padding, _ := props["a_pad"].([]any); len(padding) != 300 {
						t.Errorf("a_pad had %d items, want 300", len(padding))
					}
				} else if got := mustJSON(props["picked"]); got != want {
					t.Errorf("picked = %s, want %s", got, want)
				}
			})
		})
	}
}

func TestRound4CaptureReportMemoHasIdentity(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithCaptureContent(capture))
		value := map[string]any{"bytes": []byte{65}, "map": map[string]any{"name": "public"}}
		report := captureResolved(value, func(any) {})
		if len(report.memo) == 0 {
			t.Fatal("expected stable identities in report memo")
		}
		for key := range report.memo {
			if key.ptr == nil {
				t.Errorf("memo has a key without an identity: %v", key)
			}
		}
	})
}

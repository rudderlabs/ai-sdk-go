package rudderstackai

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
					if _, picked := props["picked"]; picked || mustJSON(props["wrapped"]) != `{}` {
						t.Errorf("wire-only serializer should be omitted, got %v", props)
					}
				} else if name == "budget" {
					if _, present := props["z_tail"]; present {
						t.Error("z_tail must be omitted")
					}
					main, _ := capturePropertiesWithOmissions(map[string]any{"a_pad": make([]any, 300), "picked": delivered})
					if !reflect.DeepEqual(props["picked"], main["picked"]) {
						t.Error("picked differs from ordinary capture at the same position")
					}
					if padding, _ := props["a_pad"].([]any); len(padding) != 300 {
						t.Errorf("a_pad had %d items, want 300", len(padding))
					}
				} else if got := mustJSON(props["picked"]); got != `{"keep":true}` {
					t.Errorf("picked = %s, want only the delivered sibling", got)
				}
			})
		})
	}
}

func connectObservedRuleStdio(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	pipe := func() (*os.File, *os.File) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
		return reader, writer
	}
	serverIn, clientOut := pipe()
	clientIn, serverOut := pipe()
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = serverIn, serverOut
	ctx, transport := ObserveMCPTransport(t.Context(), &mcp.StdioTransport{})
	os.Stdin, os.Stdout = stdin, stdout
	return connectOverContext(ctx, t, server, transport, &mcp.IOTransport{Reader: clientIn, Writer: clientOut})
}

func TestObservedRuleBudgetCutRejectsIncompleteRecordedList(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithEmitSpans(true))
		smallBudget(t)
		items := []any{true, true}
		handler := map[string]any{"keep": true, "payload": false, "rows": items}
		delivered := map[string]any{"keep": true, "payload": make([]any, 600), "rows": items}
		raw := map[string]any{"a_pad": make([]any, 393), "picked": delivered}
		ordinary, _ := capturePropertiesWithOmissions(raw)
		if got := mustJSON(ordinary["picked"].(map[string]any)["rows"]); got != `[true]` {
			t.Fatalf("test did not cut a list item: rows = %s", got)
		}
		recorder := runReviewObservedRuleOn(t, capture, handler, delivered, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"a_pad": raw["a_pad"], "picked": handler}
			},
		}, connectObservedRuleStdio)
		props := recorder.wait(t, "looked_up", 1)[0].Properties
		want := ordinary["picked"].(map[string]any)
		delete(want, "rows")
		if !reflect.DeepEqual(props["picked"], want) {
			t.Error("picked must keep the budgeted map without the incomplete recorded list")
		}
	})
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

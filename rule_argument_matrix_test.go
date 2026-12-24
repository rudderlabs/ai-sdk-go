package rudderstackai

import (
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type ruleArgumentShape[T any] struct {
	name   string
	wrap   func(T) any
	json   string
	seeded bool
}

type ruleArgumentEmbedded[T any] struct{ Item T }

func ruleArgumentShapes[T any]() []ruleArgumentShape[T] {
	return []ruleArgumentShape[T]{
		{"direct", func(value T) any { return value }, "@", false},
		{"struct", func(value T) any { return struct{ Photo T }{value} }, `{"Photo":@}`, false},
		{"embedded", func(value T) any { return struct{ ruleArgumentEmbedded[T] }{ruleArgumentEmbedded[T]{value}} }, `{"Item":@}`, false},
		{"pointer", func(value T) any { return &struct{ Item T }{value} }, `{"Item":@}`, true},
		{"interface", func(value T) any { return struct{ Item any }{value} }, `{"Item":@}`, false},
		{"slice", func(value T) any { return []T{value} }, "[@]", true},
		{"any_slice", func(value T) any { return []any{value} }, "[@]", false},
		{"array", func(value T) any { return [1]T{value} }, "[@]", false},
		{"map", func(value T) any { return map[string]any{"inner": map[string]T{"item": value}} }, `{"inner":{"item":@}}`, true},
		{"list_struct_list", func(value T) any { return []struct{ Items []any }{{[]any{value}}} }, `[{"Items":[@]}]`, true},
	}
}

func checkRuleArgumentMatrix[T any](t *testing.T, makeValue func() (T, func(), func() int), before, after string, payload ...bool) {
	t.Helper()
	for _, shape := range ruleArgumentShapes[T]() {
		t.Run(shape.name, func(t *testing.T) {
			eachRuleCapture(t, func(t *testing.T, capture bool) {
				eachSpans(t, func(t *testing.T, spans bool) {
					for _, route := range []string{"args", "direct_return", "fresh_container", "reboxed_value"} {
						t.Run(route, func(t *testing.T) {
							value, mutate, serializerCalls := makeValue()
							args := map[string]any{"item": shape.wrap(value), "sibling": "PRIVATE"}
							initial, rec := directRuleRegression(t, capture, spans, args, ToolEventRule{Properties: func(args map[string]any, _ any) map[string]any {
								mutate()
								args["sibling"] = "PUBLIC"
								var picked any = args
								switch route {
								case "direct_return":
									picked = args["item"]
								case "fresh_container":
									picked = []any{map[string]any{"item": args["item"], "sibling": args["sibling"]}}
								case "reboxed_value":
									picked = shape.wrap(value)
								}
								return map[string]any{"picked": picked}
							}})
							wantInitial := `{"item":` + strings.ReplaceAll(shape.json, "@", before) + `,"sibling":"PRIVATE"}`
							if got := mustJSON(initial); got != wantInitial {
								t.Errorf("initial = %s; want %s", got, wantInitial)
							}
							want := strings.ReplaceAll(shape.json, "@", after)
							if shape.seeded && route != "reboxed_value" || serializerCalls != nil && (route == "args" || shape.name == "any_slice" && route != "reboxed_value") {
								want = strings.ReplaceAll(shape.json, "@", before)
							}
							switch route {
							case "args":
								if len(payload) != 0 && payload[0] {
									want = `{"item":` + want + `}`
								} else {
									want = `{"item":` + want + `,"sibling":"PUBLIC"}`
								}
							case "fresh_container":
								want = `[{"item":` + want + `,"sibling":"PUBLIC"}]`
							}
							if got := mustJSON(rec.props(t, "looked_up")["picked"]); got != want {
								t.Errorf("picked = %s; want %s", got, want)
							}
							if strings.Contains(mustJSON(rec.all()), "PRIVATE_CANARY") {
								t.Error("an emitted event contains PRIVATE_CANARY")
							}
							if serializerCalls != nil && serializerCalls() != 1 {
								t.Errorf("serializer ran %d times; want one call", serializerCalls())
							}
						})
					}
				})
			})
		})
	}
}

func TestDirectRuleNestedSerializerMatrix(t *testing.T) {
	type Embedded struct{ Field round2Serialized }
	checkRuleArgumentMatrix(t, func() (struct{ *Embedded }, func(), func() int) {
		calls := 0
		return struct{ *Embedded }{&Embedded{round2Serialized{&calls, "PUBLIC"}}}, func() {}, nil
	}, `{"Field":"PUBLIC"}`, `{"Field":"PUBLIC"}`)
}

func TestDirectRuleNestedTimeKeepsSnapshot(t *testing.T) {
	type Embedded struct{ Field time.Time }
	stamp := time.Date(2026, time.December, 23, 1, 2, 3, 0, time.FixedZone("", 19800))
	checkRuleArgumentMatrix(t, func() (struct{ *Embedded }, func(), func() int) {
		return struct{ *Embedded }{&Embedded{stamp}}, func() {}, nil
	}, `{"Field":"2026-12-23T01:02:03+05:30"}`, `{"Field":"2026-12-23T01:02:03+05:30"}`)
}

func TestDirectRuleArgumentMediaMatrix(t *testing.T) {
	type Meta struct {
		MimeType string `json:"mime_type,omitempty"`
	}
	type photo struct {
		*Meta
		Data string `json:"data"`
	}
	checkRuleArgumentMatrix(t, func() (photo, func(), func() int) {
		meta := &Meta{MimeType: "image/png"}
		return photo{Meta: meta, Data: "PRIVATE_CANARY"}, func() { meta.MimeType = "" }, nil
	}, `{"mime_type":"image/png"}`, `{}`, true)
}

func TestDirectRuleArgumentSerializerMatrix(t *testing.T) {
	type Embedded struct{ Field failsOnceValue }
	type row struct{ *Embedded }
	for _, failure := range []string{"error", "panic"} {
		t.Run(failure, func(t *testing.T) {
			checkRuleArgumentMatrix(t, func() (row, func(), func() int) {
				calls := 0
				return row{&Embedded{Field: failsOnceValue{&calls, failure == "panic"}}}, func() {}, func() int { return calls }
			}, `{"Field":null}`, `{}`)
		})
	}
}

func TestObservedRuleArgumentFixDeliveryMatrix(t *testing.T) {
	text := func(value string) mcp.Content { return &mcp.TextContent{Text: value} }
	for _, shape := range []struct {
		name     string
		result   *mcp.CallToolResult
		wantView string
	}{
		{"single_text", &mcp.CallToolResult{Content: []mcp.Content{text("PUBLIC")}}, `"PUBLIC"`},
		{"several_text", &mcp.CallToolResult{Content: []mcp.Content{text("PRIVATE"), text("PUBLIC")}}, `[{"text":"PRIVATE","type":"text"},{"text":"PUBLIC","type":"text"}]`},
		{"structured_object", &mcp.CallToolResult{StructuredContent: map[string]any{"label": "PUBLIC"}}, `{"label":"PUBLIC"}`},
		{"structured_list", &mcp.CallToolResult{StructuredContent: []any{"PUBLIC"}}, `["PUBLIC"]`},
		{"mixed", &mcp.CallToolResult{Content: []mcp.Content{text("PUBLIC"), &mcp.ImageContent{MIMEType: "image/png", Data: []byte("PRIVATE")}}}, `[{"text":"PUBLIC","type":"text"},{"data":"UFJJVkFURQ==","mimeType":"image/png","type":"image"}]`},
	} {
		t.Run(shape.name, func(t *testing.T) {
			eachRuleCapture(t, func(t *testing.T, capture bool) {
				eachSpans(t, func(t *testing.T, spans bool) {
					for _, transport := range []struct {
						name    string
						connect func(*testing.T, *mcp.Server) *mcp.ClientSession
					}{
						{"in_memory", func(t *testing.T, server *mcp.Server) *mcp.ClientSession {
							return connectMaybeObserved(t, server, true)
						}},
						{"stdio", connectObservedRuleStdio},
					} {
						t.Run(transport.name, func(t *testing.T) {
							setupAI(t, WithEmitSpans(spans))
							handler := map[string]any{"label": "PRIVATE_CANARY"}
							rec := runReviewObservedRuleOn(t, capture, handler, shape.result, nil, ToolEventRule{Properties: func(_ map[string]any, result any) map[string]any {
								if got := mustJSON(result); got != shape.wantView {
									t.Errorf("callback result = %s; want %s", got, shape.wantView)
								}
								return map[string]any{"picked": map[string]any{"label": "PUBLIC", "hidden": handler["label"]}}
							}}, transport.connect)
							if got := mustJSON(rec.wait(t, "looked_up", 1)[0].Properties["picked"]); got != `{"label":"PUBLIC"}` {
								t.Errorf("picked = %s; want only the public sibling", got)
							}
							if strings.Contains(mustJSON(rec.all()), "PRIVATE_CANARY") {
								t.Error("an emitted event contains PRIVATE_CANARY")
							}
						})
					}
				})
			})
		})
	}
}

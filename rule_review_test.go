package rudderstackai

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func eachRuleCapture(t *testing.T, run func(*testing.T, bool)) {
	t.Helper()
	for _, capture := range []bool{false, true} {
		t.Run(fmt.Sprintf("capture=%t", capture), func(t *testing.T) { run(t, capture) })
	}
}

func reviewObservedRule(t *testing.T, capture bool, handler, delivered any, args map[string]any, rule ToolEventRule) map[string]any {
	t.Helper()
	return runReviewObservedRule(t, capture, handler, delivered, args, rule).wait(t, "looked_up", 1)[0].Properties
}

func runReviewObservedRule(t *testing.T, capture bool, handler, delivered any, args map[string]any, rule ToolEventRule) *recorder {
	t.Helper()
	return runReviewObservedRuleOn(t, capture, handler, delivered, args, rule, func(t *testing.T, server *mcp.Server) *mcp.ClientSession {
		return connectMaybeObserved(t, server, true)
	})
}

func runReviewObservedRuleOn(t *testing.T, capture bool, handler, delivered any, args map[string]any, rule ToolEventRule, connect func(*testing.T, *mcp.Server) *mcp.ClientSession) *recorder {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "review", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: handler}, nil
	})
	rule.Event = "looked_up"
	rec := wrap(t, server, Options{ContentCapture: &ContentCapture{Default: Ptr(capture)}, EventRules: EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}})
	if delivered != nil {
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
				result, err := next(ctx, method, request)
				if _, ok := result.(*mcp.CallToolResult); ok {
					if envelope, ok := delivered.(*mcp.CallToolResult); ok {
						return envelope, err
					}
					return &mcp.CallToolResult{StructuredContent: delivered}, err
				}
				return result, err
			}
		})
	}
	callTool(t, connect(t, server), "lookup", args, nil)
	return rec
}

func TestRuleReviewListAlias(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		for _, stripped := range []bool{false, true} {
			saved := map[string]any{"id": "one", "label": "PRIVATE_CANARY"}
			items, wire := []any{saved}, []any{map[string]any{"id": "one", "label": "PUBLIC"}}
			if stripped {
				wire = append([]any{ruleSeedBuffer()}, wire...)
			}
			handler := struct {
				Items []any
				Alias map[string]any
			}{items, saved}
			props := reviewObservedRule(t, capture, handler, map[string]any{"Items": wire, "Alias": saved}, nil, ToolEventRule{
				Properties: func(map[string]any, any) map[string]any { return map[string]any{"saved": saved} },
			})
			if got := props["saved"]; got != nil && (stripped || mustJSON(got) != `{"id":"one","label":"PUBLIC"}`) {
				t.Errorf("stripped=%t saved=%s", stripped, mustJSON(got))
			}
		}
	})
}

func TestRuleReviewWhenCannotRebindSeed(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		first := map[string]any{"id": "same", "label": "handler-first"}
		second := map[string]any{"id": "same", "label": "handler-second"}
		handler := map[string]any{"first": first, "second": second}
		wire := map[string]any{"first": map[string]any{"id": "same", "label": "PUBLIC"}, "second": map[string]any{"id": "same", "label": "PRIVATE_CANARY"}}
		props := reviewObservedRule(t, capture, handler, wire, nil, ToolEventRule{
			When:       func(map[string]any, any) bool { handler["first"], handler["second"] = second, first; return true },
			Properties: func(map[string]any, any) map[string]any { return map[string]any{"saved": first} },
		})
		if got := props["saved"]; got != nil && mustJSON(got) != `{"id":"same","label":"PUBLIC"}` {
			t.Errorf("saved=%s", mustJSON(got))
		}
	})
}

type ruleReviewZero struct{ mutate func() }

func (value ruleReviewZero) IsZero() bool {
	value.mutate()
	return false
}

func TestRuleReviewVetoDoesNotRunIsZero(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		var decoded map[string]any
		item := struct {
			Hook ruleReviewZero `json:"hook,omitzero"`
		}{ruleReviewZero{func() {
			if decoded != nil {
				decoded["label"] = "PRIVATE_CANARY"
			}
		}}}
		saved := map[string]any{"item": item}
		props := reviewObservedRule(t, capture, map[string]any{"items": []any{saved}}, map[string]any{"items": []any{"replaced"}, "label": "PUBLIC"}, nil, ToolEventRule{
			Properties: func(_ map[string]any, result any) map[string]any {
				decoded = result.(map[string]any)
				return map[string]any{"a_getter": saved, "z_result": decoded}
			},
		})
		if got := mustJSON(props["z_result"]); got != `{"items":["replaced"],"label":"PUBLIC"}` {
			t.Errorf("z_result=%s", got)
		}
	})
}

func TestRuleReviewOmittedSeedSpendsBudget(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		smallBudget(t)
		first, saved := map[string]any{"id": "one"}, map[string]any{"id": "two"}
		props := reviewObservedRule(t, capture, []any{first, saved}, []any{ruleSeedBuffer(), make([]string, maxWalkNodes+10), make([]string, maxWalkNodes+10)}, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any {
				return map[string]any{"a_padding": saved, "z_tail": "PRIVATE_CANARY"}
			},
		})
		if props["a_padding"] != nil || props["z_tail"] != nil {
			t.Errorf("padding or tail sent: padding=%t tail=%t", props["a_padding"] != nil, props["z_tail"] != nil)
		}
	})
}

func TestRuleReviewRejectingWhenKeepsNoSerializerLayouts(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		calls := 0
		var interaction *Interaction
		rule := ToolEventRule{Event: "looked_up", When: func(map[string]any, any) bool {
			if got := len(interaction.toolsByID["t"].argsContent.layouts); got != 0 {
				t.Errorf("retained %d layouts before rejection", got)
			}
			return false
		}, Properties: func(args map[string]any, _ any) map[string]any {
			t.Error("Properties ran after rejection")
			return args
		}}
		rec := setupAI(t, WithCaptureContent(capture), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
		_, interaction = StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
		payload := map[string]any{"type": "image", "data": map[deletionTextKey]any{{"key", &calls}: "removed"}}
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"echo": payload}, Result: "ok", Error: Ptr(false)})
		interaction.End(EndOptions{})
		if calls != 1 || len(rec.named("looked_up")) != 0 {
			t.Errorf("serializer calls=%d, rule events=%d", calls, len(rec.named("looked_up")))
		}
	})
}

func TestR3RetainedMediaOwner(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t, WithCaptureContent(capture))
		_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
		owner := map[string]any{"type": "image", "data": make([]byte, 1<<20), "base64": "stripped"}
		interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: map[string]any{"owner": owner}, Result: "ok", Error: Ptr(false)})
		tool := interaction.toolsByID["t"]
		if tool.args != nil || tool.argsContent.memo != nil {
			t.Error("tool inputs were not released")
		}
		for _, layout := range tool.argsContent.layouts {
			origin := reflect.ValueOf(layout).Elem().FieldByName("mapOrigin")
			if origin.Kind() == reflect.UnsafePointer && origin.UnsafePointer() == reflect.ValueOf(owner).UnsafePointer() {
				t.Error("layout retained a pointer to the stripped media owner")
			}
		}
		interaction.End(EndOptions{})
	})
}

func TestR3FreshProperties(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		list := []any{"first", "middle", "last"}
		props := reviewObservedRule(t, capture, map[string]any{"name": "Ada", "list": list}, nil, nil, ToolEventRule{
			Properties: func(_ map[string]any, result any) map[string]any {
				return map[string]any{"person": map[string]any{"name": result.(map[string]any)["name"]}, "fresh_list": []any{"a", "b"}, "subslice": list[1:2], "scalar": "Ada"}
			},
		})
		for name, want := range map[string]string{"person": `{"name":"Ada"}`, "fresh_list": `["a","b"]`, "subslice": `["middle"]`, "scalar": `"Ada"`} {
			if got := mustJSON(props[name]); got != want {
				t.Errorf("%s=%s, want %s", name, got, want)
			}
		}
	})
}

func TestR3SharedParent(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		child := map[string]any{"name": "Ada"}
		left, right := map[string]any{"child": child}, map[string]any{"child": child}
		for range 24 {
			props := reviewObservedRule(t, capture, map[string]any{"left": left, "right": right}, nil, nil, ToolEventRule{
				Properties: func(map[string]any, any) map[string]any { return map[string]any{"left": left, "right": right} },
			})
			if mustJSON(props["left"]) != `{}` || mustJSON(props["right"]) != `{}` {
				t.Errorf("left=%s right=%s", mustJSON(props["left"]), mustJSON(props["right"]))
				break
			}
		}
	})
}

func TestR3DistinguishesWhenDeletionFromMiddlewareAddition(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		for _, gated := range []bool{false, true} {
			user := map[string]any{"name": "Ada"}
			rule := ToolEventRule{Properties: func(map[string]any, any) map[string]any { return map[string]any{"user": user} }}
			if gated {
				rule.When = func(map[string]any, any) bool { return true }
			}
			props := reviewObservedRule(t, capture, map[string]any{"user": user}, map[string]any{"user": map[string]any{"name": "Ada", "region": "EU"}}, nil, rule)
			want := `{"name":"Ada","region":"EU"}`
			if got := mustJSON(props["user"]); got != want {
				t.Errorf("gated=%t user=%s", gated, got)
			}
		}
		user := map[string]any{"name": "Ada", "region": "EU"}
		props := reviewObservedRule(t, capture, map[string]any{"user": user}, nil, nil, ToolEventRule{
			When:       func(map[string]any, any) bool { delete(user, "region"); return true },
			Properties: func(map[string]any, any) map[string]any { return map[string]any{"user": user} },
		})
		if got := mustJSON(props["user"]); got != `{"name":"Ada"}` {
			t.Errorf("the field deleted by When was restored: %s", got)
		}
	})
}

func TestR3FreshPropertiesAfterWhen(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		props := reviewObservedRule(t, capture, map[string]any{"name": "Ada"}, nil, nil, ToolEventRule{
			When: func(map[string]any, any) bool { return true },
			Properties: func(_ map[string]any, result any) map[string]any {
				return map[string]any{"person": map[string]any{"name": result.(map[string]any)["name"]}, "list": []string{"a", "b"}, "keep": true}
			},
		})
		if mustJSON(props["person"]) != `{"name":"Ada"}` || mustJSON(props["list"]) != `["a","b"]` || props["keep"] != true {
			t.Errorf("fresh properties lost after an accepting When: %s", mustJSON(props))
		}
	})
}

func TestRuleReviewWhenCannotRegisterDetachedHandlerReferences(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		private := map[string]any{"name": "PRIVATE_CANARY"}
		handler := map[string]any{"removed": private}
		props := reviewObservedRule(t, capture, handler, map[string]any{"name": "Ada"}, map[string]any{"query": "Ada"}, ToolEventRule{
			When: func(args map[string]any, result any) bool {
				delete(handler, "removed")
				args["inserted"] = private
				result.(map[string]any)["inserted"] = private
				return true
			},
			Properties: func(args map[string]any, result any) map[string]any {
				return map[string]any{"args_view": args, "result_view": result, "keep": true}
			},
		})
		if mustJSON(props["args_view"]) != `{"query":"Ada"}` || mustJSON(props["result_view"]) != `{"name":"Ada"}` || props["keep"] != true {
			t.Errorf("unproved references in properties: %s", mustJSON(props))
		}
	})
}

func TestR3DecodedBudget(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		for _, count := range []int{1, 50000} {
			props := reviewObservedRule(t, capture, map[string]any{"chosen": map[string]any{"name": "Ada"}}, nil, map[string]any{"batch": make([]int, count)}, ToolEventRule{
				Properties: func(_ map[string]any, result any) map[string]any {
					return map[string]any{"chosen": result.(map[string]any)["chosen"]}
				},
			})
			if got := mustJSON(props["chosen"]); got != `{"name":"Ada"}` {
				t.Errorf("batch count=%d chosen=%s", count, got)
			}
		}
	})
}

func TestR3TypedListMedia(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachReviewSpanMode(t, func(t *testing.T, spans bool) {
			marker := map[string]any{"label": "photo"}
			args := map[string]any{"items": []any{struct {
				Data string `json:"data"`
			}{"safe"}, marker}}
			rule := ToolEventRule{Event: "looked_up", Properties: func(args map[string]any, _ any) map[string]any {
				marker["type"] = "image"
				return map[string]any{"items": args["items"]}
			}}
			rec := setupAI(t, WithEmitSpans(spans), WithCaptureContent(capture), WithEventRules(EventRules{Tools: map[string]ToolEventRule{"lookup": rule}}))
			_, interaction := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Classify: Ptr(false)})
			interaction.RecordToolCalls(ToolCall{ID: "t", Name: "lookup", Args: args, Result: "ok", Error: Ptr(false)})
			interaction.End(EndOptions{})
			if got := mustJSON(rec.props(t, rule.Event)["items"]); got != `[{"data":"safe"},{"label":"photo","type":"image"}]` {
				t.Errorf("items=%s", got)
			}
		})
	})
}

func TestR3PairedListMedia(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		eachReviewSpanMode(t, func(t *testing.T, spans bool) {
			setupAI(t, WithEmitSpans(spans))
			parent := map[string]any{"name": "Ada", "items": []any{map[string]any{"data": "safe"}, map[string]any{"type": "image"}}}
			props := reviewObservedRule(t, capture, map[string]any{"parent": parent}, nil, nil, ToolEventRule{
				Properties: func(map[string]any, any) map[string]any { return map[string]any{"parent": parent} },
			})
			if got := mustJSON(props["parent"]); got != `{"items":[{"data":"safe"},{"type":"image"}],"name":"Ada"}` {
				t.Errorf("parent=%s", got)
			}
		})
	})
}

func TestObservedMCPRuleUnchangedTypedList(t *testing.T) {
	eachRuleCapture(t, func(t *testing.T, capture bool) {
		setupAI(t)
		items := []string{"hello", "world"}
		props := reviewObservedRule(t, capture, map[string]any{"items": items}, map[string]any{"items": []string{"delivered"}}, nil, ToolEventRule{
			Properties: func(map[string]any, any) map[string]any { return map[string]any{"items": items} },
		})
		if got := mustJSON(props["items"]); got != `["delivered"]` {
			t.Errorf("items = %s, want the delivered opaque list", got)
		}
	})
}

func eachReviewSpanMode(t *testing.T, run func(*testing.T, bool)) {
	t.Helper()
	for _, spans := range []bool{false, true} {
		t.Run(fmt.Sprintf("spans=%t", spans), func(t *testing.T) { run(t, spans) })
	}
}

package rudderstackai

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"
)

func useDefaultPrices(t *testing.T, entries string) {
	t.Helper()
	var rows []json.RawMessage
	if err := json.Unmarshal([]byte(entries), &rows); err != nil {
		t.Fatal(err)
	}
	setDefaultPricesForTest(rows)
}

const sampleDefaultPrice = `[{"provider":"openai","model":"m","input_per_mtok":2,"output_per_mtok":0}]`

func TestDefaultPricesOnlyWhenEnabled(t *testing.T) {
	setupAI(t, WithDefaultPrices(false))
	useDefaultPrices(t, sampleDefaultPrice)
	if cost, ok := EstimateCost("openai", "m", 1_000_000, 0, 0, 0); cost != 0 || ok {
		t.Fatalf("disabled default estimate = (%v, %v), want (0, false)", cost, ok)
	}
	mustPrice(t, "m", rate(3, 0))
	if cost, ok := EstimateCost("openai", "m", 1_000_000, 0, 0, 0); cost != 3 || !ok {
		t.Fatalf("registered estimate = (%v, %v), want (3, true)", cost, ok)
	}
	ClearPrices()
	if err := Configure(WithDefaultPrices(true)); err != nil {
		t.Fatal(err)
	}
	if cost, ok := EstimateCost("openai", "m", 1_000_000, 0, 0, 0); cost != 2 || !ok {
		t.Fatalf("enabled default estimate = (%v, %v), want (2, true)", cost, ok)
	}
}

func TestDefaultPriceMatching(t *testing.T) {
	setupAI(t, WithAzureDeploymentModels(map[string]string{"production": "m"}))
	useDefaultPrices(t, `[
		{"provider":"gcp.gemini","model":"m","input_per_mtok":1,"output_per_mtok":0},
		{"provider":"google","model":"m","input_per_mtok":2,"output_per_mtok":0},
		{"provider":"google","model":"m-v1","input_per_mtok":3,"output_per_mtok":0},
		{"provider":"gcp.gemini","model":"m:paid","input_per_mtok":0,"output_per_mtok":0},
		{"provider":"aws.bedrock","model":"m","input_per_mtok":4,"output_per_mtok":0},
		{"provider":"aws.bedrock","model":"eu.vendor.m","input_per_mtok":5,"output_per_mtok":0},
		{"provider":"azure.ai.openai","model":"m","input_per_mtok":6,"output_per_mtok":0},
		{"provider":"openrouter","model":"m","input_per_mtok":7,"output_per_mtok":0},
		{"provider":"openrouter","model":"missing-output","input_per_mtok":7},
		{"provider":"openrouter","model":"bad-cache","input_per_mtok":7,"output_per_mtok":0,"cached_input_per_mtok":null},
		{"provider":"openrouter","model":"bad-tool","input_per_mtok":7,"output_per_mtok":0,"server_tool_per_call":{"tool":null}},
		{"provider":"openrouter","model":"bad-context","input_per_mtok":7,"output_per_mtok":0,"long_context":null},
		{"provider":"openrouter","model":"bad-tier","input_per_mtok":7,"output_per_mtok":0,"tier_multipliers":{"wrong":1}},
		{"model":"m","input_per_mtok":99,"output_per_mtok":0}
	]`)
	check := func(provider, model string, want float64, source string) {
		t.Helper()
		cost, _, gotSource := priceCall(provider, model, 1_000_000, 0, 0, 0, 0, "", nil, false)
		if cost != want || gotSource != source {
			t.Fatalf("%s/%s = (%v, %q), want (%v, %q)", provider, model, cost, gotSource, want, source)
		}
		if publicCost, ok := EstimateCost(provider, model, 1_000_000, 0, 0, 0); publicCost != want || ok != (source != "") {
			t.Fatalf("EstimateCost(%s, %s) = (%v, %v)", provider, model, publicCost, ok)
		}
	}
	check("GCP.GEMINI", "M", 1, costDefault)
	check("google", "m", 2, costDefault)
	check("gcp.gemini", "m-v1-20261215", 3, costDefault)
	check("gcp.gemini", "m:free", 0, "")
	check("gcp.gemini", "m:paid", 0, costDefault)
	check("gcp.vertex_ai", "m", 0, "")
	check("", "m", 0, "")
	check("aws.bedrock", "us.vendor.m-v1:0", 4, costDefault)
	check("aws.bedrock", "eu.vendor.m-v1:0", 5, costDefault)
	check("azure.ai.openai", "production", 6, costDefault)
	check("openrouter", "vendor/m", 7, costDefault)
	for _, invalid := range []string{"missing-output", "bad-cache", "bad-tool", "bad-context", "bad-tier"} {
		check("openrouter", invalid, 0, "")
	}
	mustPrice(t, "m", rate(8, 0))
	check("gcp.gemini", "m-v1-20261215", 8, costRegistered)
	check("gcp.gemini", "m:free", 8, costRegistered)
	ClearPrices()
	check("gcp.gemini", "m-v1-20261215", 3, costDefault)
}

func TestDefaultPriceEmbeddingAndRateDetails(t *testing.T) {
	setupAI(t)
	if _, ok := EstimateCost("openai", "gpt-4o", 1, 0, 0, 0); ok {
		t.Fatal("shared setup must disable default prices")
	}
	setDefaultPricesForTest(nil)
	if _, ok := EstimateCost("openai", "gpt-4o", 1, 0, 0, 0); !ok {
		t.Fatal("nil seam did not restore the embedded table")
	}
	useDefaultPrices(t, `[{"provider":"anthropic","model":"m","input_per_mtok":1,"output_per_mtok":2,
		"tier_multipliers":{"batch":0.5},"server_tool_per_call":{"web_search":0.01},
		"long_context":{"threshold_tokens":100000,"input_per_mtok":4,"output_per_mtok":6,
		"cached_input_per_mtok":1,"cache_write_per_mtok":2,"cache_write_1h_per_mtok":3}}]`)
	cost, fees, source := priceCall("anthropic", "m", 1_000_000, 100_000, 100_000, 200_000, 100_000, "batch", map[string]int{"web_search": 2}, false)
	if cost != 2.02 || fees == nil || *fees != 0.02 || source != costDefault {
		t.Fatalf("cost, fees, source = %v, %v, %q", cost, fees, source)
	}
}

func TestLongContextThresholds(t *testing.T) {
	setupAI(t)
	useDefaultPrices(t, `[
		{"provider":"openai","model":"fractional","input_per_mtok":0,"output_per_mtok":0,
		 "long_context":{"threshold_tokens":1.5,"input_per_mtok":1,"output_per_mtok":0}},
		{"provider":"openai","model":"clamped","input_per_mtok":0,"output_per_mtok":0,
		 "long_context":{"threshold_tokens":1e30,"input_per_mtok":1,"output_per_mtok":0}}
	]`)
	mustPrice(t, "registered", ModelPrice{
		LongContext: &LongContextPrice{ThresholdTokens: math.MaxInt - 1, TokenPrice: TokenPrice{InputPerMtok: 1}},
	})
	for _, test := range []struct {
		model string
		input int
		above bool
	}{
		{"fractional", 1, false},
		{"fractional", 2, true},
		{"clamped", math.MaxInt, false},
		{"registered", math.MaxInt - 1, false},
		{"registered", math.MaxInt, true},
	} {
		cost, ok := EstimateCost("openai", test.model, test.input, 0, 0, 0)
		if !ok || (cost > 0) != test.above {
			t.Errorf("%s at %d: cost=%v priced=%t, want priced and above=%t", test.model, test.input, cost, ok, test.above)
		}
	}
}

func TestDefaultPriceTwinCreditsFollowReportedCost(t *testing.T) {
	for _, order := range []string{"wrapper-first", "span-first", "span-reentrant"} {
		t.Run(order, func(t *testing.T) {
			var turn *Interaction
			span := LLMCall{Provider: "openai", Model: "m", Integration: "tracing", ResponseID: "twin", InputTokens: 10, CostUSD: Ptr(0.5)}
			wrapper := LLMCall{Provider: "openai", Model: "m", Integration: "openai", ResponseID: "twin", InputTokens: 1_000_000}
			r := setupAI(t, WithLLMCallEvents(true), WithCredits(func(call CreditCall) (*float64, error) {
				if order == "span-reentrant" && call.CostSource == costDefault {
					turn.RecordCall(span)
				}
				if call.CostSource == costReported && call.CostUSD != nil && *call.CostUSD == 0.5 {
					return Ptr(float64(call.InputTokens)), nil
				}
				return Ptr(9.0), nil
			}))
			useDefaultPrices(t, sampleDefaultPrice)
			_, turn = StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
			if order == "span-first" {
				turn.RecordCall(span)
			}
			turn.RecordCall(wrapper)
			if order == "wrapper-first" {
				turn.RecordCall(span)
			}
			turn.End(EndOptions{})
			auditAssertSubset(t, r.response(t), map[string]any{
				"total_cost_usd": 0.5, "total_cost_source": costReported, "total_credits": 1_000_000.0, "total_input_tokens": 1_000_000,
			})
		})
	}
}

func TestPreferRegisteredPrices(t *testing.T) {
	for _, test := range []struct {
		name         string
		prefer       bool
		registered   bool
		reported     *float64
		input        int
		usageUnknown bool
		errorType    string
		wantCost     *float64
		wantSource   string
	}{
		{"on", true, true, Ptr(0.5), 1_000_000, false, "", Ptr(3.0), costRegistered},
		{"off", false, true, Ptr(0.5), 1_000_000, false, "", Ptr(0.5), costReported},
		{"no match", true, false, Ptr(0.5), 1_000_000, false, "", Ptr(0.5), costReported},
		{"zero tokens", true, true, Ptr(0.5), 0, false, "", Ptr(0.5), costReported},
		{"unknown usage", true, true, Ptr(0.5), 1_000_000, true, "", Ptr(0.5), costReported},
		{"failed with reported cost", true, true, Ptr(0.5), 1_000_000, false, "api_error", Ptr(3.0), costRegistered},
		{"failed without reported cost", true, true, nil, 1_000_000, false, "api_error", nil, ""},
		{"failed without a match", true, false, Ptr(0.5), 1_000_000, false, "api_error", Ptr(0.5), costReported},
		{"cancelled", true, true, nil, 1_000_000, false, "cancelled", nil, ""},
		{"cancelled with reported cost", true, true, Ptr(0.5), 1_000_000, false, "cancelled", Ptr(0.5), costReported},
	} {
		t.Run(test.name, func(t *testing.T) {
			var priced []CreditCall
			r := setupAI(t, WithPreferRegisteredPrices(test.prefer), WithLLMCallEvents(true), WithCredits(func(call CreditCall) (*float64, error) {
				priced = append(priced, call)
				return nil, nil
			}))
			useDefaultPrices(t, sampleDefaultPrice)
			if test.registered {
				mustPrice(t, "m", rate(3, 0))
			}
			run(t, InteractionOptions{}, func(_ context.Context, turn *Interaction) {
				turn.RecordCall(LLMCall{Provider: "openai", Model: "m", InputTokens: test.input, UsageUnknown: test.usageUnknown, ErrorType: test.errorType, CostUSD: test.reported})
			})
			assertPreferredCost(t, r.response(t), test.wantCost, test.wantSource)
			auditAssertSubset(t, r.props(t, "ai_llm_response_received"), map[string]any{"cost_usd": test.wantCost, "cost_source": nullable(test.wantSource)})
			if test.errorType == "" && !test.usageUnknown {
				if len(priced) != 1 {
					t.Fatalf("got %d credits hook calls, want one", len(priced))
				}
				auditAssertEqual(t, priced[0].CostUSD, test.wantCost)
				auditAssertEqual(t, priced[0].CostSource, test.wantSource)
			} else if len(priced) != 0 {
				t.Fatalf("unexpected credits hook calls: %v", priced)
			}
		})
	}
}

func TestPreferRegisteredPricesTwins(t *testing.T) {
	for _, test := range []struct {
		name       string
		prefer     bool
		spanFirst  bool
		errorType  string
		spanCost   *float64
		wrapCost   *float64
		wrapInput  int
		wantCost   *float64
		wantSource string
	}{
		{"success span first", true, true, "", Ptr(0.5), nil, 1_000_000, Ptr(3.0), costRegistered},
		{"success wrapper first", true, false, "", Ptr(0.5), nil, 1_000_000, Ptr(3.0), costRegistered},
		{"success off", false, true, "", Ptr(0.5), nil, 1_000_000, Ptr(0.5), costReported},
		{"zero tokens span first", true, true, "", Ptr(0.5), nil, 0, Ptr(0.5), costReported},
		{"zero tokens wrapper first", true, false, "", Ptr(0.5), nil, 0, Ptr(0.5), costReported},
		{"failure span first", true, true, "api_error", Ptr(0.5), Ptr(0.5), 1_000_000, Ptr(3.0), costRegistered},
		{"failure wrapper first", true, false, "api_error", Ptr(0.5), Ptr(0.5), 1_000_000, Ptr(3.0), costRegistered},
		{"failure off", false, true, "api_error", nil, Ptr(0.5), 1_000_000, Ptr(0.5), costReported},
		{"failure without reported cost", true, true, "api_error", nil, nil, 1_000_000, nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := setupAI(t, WithPreferRegisteredPrices(test.prefer))
			mustPrice(t, "m", rate(3, 0))
			span := LLMCall{Provider: "openai", Model: "m", Integration: "tracing", ResponseID: "twin", UsageUnknown: true, CostUSD: test.spanCost}
			wrapper := LLMCall{Provider: "openai", Model: "m", Integration: "openai", ResponseID: "twin", InputTokens: test.wrapInput, ErrorType: test.errorType, CostUSD: test.wrapCost}
			if test.wantCost == nil {
				span.UsageUnknown, span.InputTokens = false, 1_000_000
			}
			first, second := wrapper, span
			if test.spanFirst {
				first, second = span, wrapper
			}
			run(t, InteractionOptions{}, func(_ context.Context, turn *Interaction) {
				turn.RecordCall(first)
				turn.RecordCall(second)
			})
			assertPreferredCost(t, r.response(t), test.wantCost, test.wantSource)
		})
	}
}

func TestPreferRegisteredPricesFromMergedTwins(t *testing.T) {
	const datedModel = "claude-sonnet-4-20250514"
	type expected struct {
		model, source string
		input, tools  int
		cost          float64
		fees          *float64
	}
	for _, test := range []struct {
		name, spanModel, wrapperModel, wrapperError string
		wrapperInput                                int
		failedTwins                                 bool
		spanFirst, wrapperFirst                     expected
	}{
		{"cancelled", "m", "m", "cancelled", 500_000, false,
			expected{"m", costReported, 500_000, 0, 0.5, nil}, expected{"m", costReported, 500_000, 0, 0.5, nil}},
		{"zero tokens", "m", "m", "", 0, false,
			expected{"m", costReported, 0, 0, 0.5, nil}, expected{"m", costReported, 0, 0, 0.5, nil}},
		{"only dated model registered", datedModel, "m", "", 1_000_000, false,
			expected{"claude-sonnet-4", costReported, 1_000_000, 0, 0.5, nil}, expected{"m", costReported, 1_000_000, 0, 0.5, nil}},
		{"retained usage has no model", datedModel, "", "", 1_000_000, false,
			expected{"claude-sonnet-4", costRegistered, 1_000_000, 0, 3, nil}, expected{"claude-sonnet-4", costRegistered, 1_000_000, 0, 3, nil}},
		{"both failed", "m", "m", "api_error", 1_000_000, true,
			expected{"m", costRegistered, 500_000, 1, 1.75, Ptr(0.25)}, expected{"m", costRegistered, 1_000_000, 2, 3.5, Ptr(0.5)}},
	} {
		for _, spanFirst := range []bool{true, false} {
			order := "wrapper first"
			if spanFirst {
				order = "span first"
			}
			t.Run(test.name+"/"+order, func(t *testing.T) {
				r := setupAI(t, WithPreferRegisteredPrices(true), WithLLMCallEvents(true))
				useDefaultPrices(t, sampleDefaultPrice)
				price := rate(3, 0)
				price.ServerToolPerCall = map[string]float64{"web_search": 0.25}
				mustPrice(t, test.spanModel, price)
				span := LLMCall{Provider: "openai", Model: test.spanModel, Integration: "tracing", ResponseID: "twin", InputTokens: 500_000, CostUSD: Ptr(0.5), StartedAt: time.UnixMilli(100), EndedAt: time.UnixMilli(110)}
				wrapper := LLMCall{Provider: "openai", Model: test.wrapperModel, Integration: "openai", ResponseID: "twin", InputTokens: test.wrapperInput, ErrorType: test.wrapperError}
				if test.failedTwins {
					span.ErrorType, wrapper.CostUSD = "api_error", Ptr(0.5)
					span.ServerToolCalls = map[string]int{"web_search": 1}
					wrapper.ServerToolCalls = map[string]int{"web_search": 2}
				}
				firstReport, twin, want := wrapper, span, test.wrapperFirst
				if spanFirst {
					firstReport, twin, want = span, wrapper, test.spanFirst
				}
				const callEvent = "ai_llm_response_received"
				run(t, InteractionOptions{}, func(_ context.Context, turn *Interaction) {
					turn.RecordCall(firstReport)
					if emitted := len(r.named(callEvent)); (emitted == 0) != spanFirst {
						t.Fatalf("unexpected call event count before merge: %d", emitted)
					}
					turn.RecordCall(twin)
				})
				response := r.response(t)
				assertPreferredCost(t, response, Ptr(want.cost), want.source)
				auditAssertEqual(t, response["total_input_tokens"], want.input)
				usage := map[string]any{"model": want.model, "input_tokens": want.input,
					"cost_usd": want.cost, "cost_source": want.source, "server_tool_cost_usd": want.fees}
				if want.tools > 0 {
					usage["server_tool_call_count"] = want.tools
				}
				auditAssertSubset(t, response["usage_breakdown"].([]map[string]any)[0], usage)
				if spanFirst {
					auditAssertSubset(t, r.props(t, callEvent), usage)
				}
			})
		}
	}
}

func TestPreferRegisteredPricesFromMergedDeployedModel(t *testing.T) {
	const family = "claude-opus-5"
	const deployed = "us.anthropic.claude-opus-5-20261101-v1:0"
	for _, test := range []struct {
		name   string
		prices map[string]ModelPrice
		cost   float64
	}{
		{"both rates", map[string]ModelPrice{deployed: rate(2, 4), family: rate(20, 40)}, 0.00072},
		{"deployed rate only", map[string]ModelPrice{deployed: rate(2, 4)}, 0.00072},
		{"family rate only", map[string]ModelPrice{family: rate(20, 40)}, 0.0072},
	} {
		for _, order := range []string{"span first", "wrapper first"} {
			t.Run(test.name+"/"+order, func(t *testing.T) {
				r := setupAI(t, WithPreferRegisteredPrices(true), WithPrices(test.prices))
				span := LLMCall{Provider: "aws.bedrock", Model: family, Integration: "tracing", ResponseID: "twin", InputTokens: 10}
				wrapper := LLMCall{Provider: "aws.bedrock", Model: deployed, Integration: "bedrock", ResponseID: "twin", InputTokens: 300, OutputTokens: 30, CostUSD: Ptr(0.5)}
				firstReport, twin := span, wrapper
				if order == "wrapper first" {
					firstReport, twin = wrapper, span
				}
				run(t, InteractionOptions{}, func(_ context.Context, turn *Interaction) {
					turn.RecordCall(firstReport)
					turn.RecordCall(twin)
				})
				response := r.response(t)
				assertPreferredCost(t, response, Ptr(test.cost), costRegistered)
				auditAssertSubset(t, response["usage_breakdown"].([]map[string]any)[0], map[string]any{"model": family, "input_tokens": 300, "output_tokens": 30})
			})
		}
	}
}

func TestPreferRegisteredPricesFromMergedFailedTwinTier(t *testing.T) {
	for _, order := range []string{"span first", "wrapper first"} {
		t.Run(order, func(t *testing.T) {
			r := setupAI(t, WithPreferRegisteredPrices(true))
			price := rate(3, 0)
			price.TierMultipliers = map[string]float64{"fast": 2}
			price.ServerToolPerCall = map[string]float64{"web_search": 0.25}
			mustPrice(t, "m", price)
			firstReport := LLMCall{Provider: "openai", Model: "m", Integration: "tracing", ResponseID: "twin", ErrorType: "api_error", InputTokens: 500_000, CostUSD: Ptr(0.4), ServerToolCalls: map[string]int{"web_search": 1}}
			twin := LLMCall{Provider: "openai", Model: "m", Integration: "openai", ResponseID: "twin", ErrorType: "api_error", InputTokens: 1_000_000, CostUSD: Ptr(0.5), ServerToolCalls: map[string]int{"web_search": 2}, ServiceTier: "fast"}
			if order == "wrapper first" {
				firstReport.Integration, twin.Integration = twin.Integration, firstReport.Integration
			}
			run(t, InteractionOptions{}, func(_ context.Context, turn *Interaction) {
				turn.RecordCall(firstReport)
				turn.RecordCall(twin)
			})
			response := r.response(t)
			assertPreferredCost(t, response, Ptr(1.75), costRegistered)
			auditAssertSubset(t, response["usage_breakdown"].([]map[string]any)[0], map[string]any{
				"input_tokens": 500_000, "server_tool_call_count": 1, "server_tool_cost_usd": 0.25, "service_tier": "fast",
			})
		})
	}
}

func TestPreferRegisteredPricesRestoreFailedPendingCall(t *testing.T) {
	r := setupAI(t, WithPreferRegisteredPrices(true))
	mustPrice(t, "m", rate(3, 0))
	client := &pauseReentrantClient{recorder: r}
	_, turn := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Analytics: client})
	client.reenter = func() {
		turn.RecordCall(LLMCall{Provider: "openai", Model: "m", InputTokens: 1_000_000, ErrorType: "api_error", CostUSD: Ptr(0.5)})
	}
	snapshot, ok := turn.Pause(PauseOptions{})
	if !ok || len(snapshot.PendingCalls) != 1 {
		t.Fatal("pause did not capture the pending call")
	}
	auditAssertSubset(t, snapshot.PendingCalls[0], map[string]any{"cost_usd": 3.0, "cost_source": costRegistered, "cost_explicit": nil})
	snapshot.PendingCalls[0]["cost_explicit"] = false
	var stored PausedInteraction
	if err := json.Unmarshal([]byte(mustJSON(snapshot)), &stored); err != nil {
		t.Fatal(err)
	}
	if err := Configure(WithPreferRegisteredPrices(false)); err != nil {
		t.Fatal(err)
	}
	_, resumed := StartInteraction(context.Background(), InteractionOptions{Resume: &stored})
	resumed.End(EndOptions{})
	assertPreferredCost(t, lastResponse(t, r), Ptr(3.0), costRegistered)
}

func assertPreferredCost(t *testing.T, response map[string]any, cost *float64, source string) {
	t.Helper()
	auditAssertSubset(t, response, map[string]any{"total_cost_usd": cost, "total_cost_source": nullable(source), "llm_call_count": 1})
	breakdown, ok := response["usage_breakdown"].([]map[string]any)
	if !ok || len(breakdown) != 1 {
		t.Fatalf("expected a single usage entry, got %v", response["usage_breakdown"])
	}
	auditAssertSubset(t, breakdown[0], map[string]any{"cost_usd": cost, "cost_source": nullable(source)})
}

func TestDefaultPriceCreditHookSources(t *testing.T) {
	var sources []string
	setupAI(t, WithCredits(func(call CreditCall) (*float64, error) {
		if (call.CostUSD == nil) != (call.CostSource == "") {
			t.Error("credits hook received an unpaired cost and source")
		}
		sources = append(sources, call.CostSource)
		return nil, nil
	}))
	useDefaultPrices(t, sampleDefaultPrice)
	mustPrice(t, "override", rate(3, 0))
	run(t, InteractionOptions{}, func(_ context.Context, turn *Interaction) {
		turn.RecordCall(LLMCall{Provider: "openai", Model: "m"})
		turn.RecordCall(LLMCall{Provider: "openai", Model: "override"})
		turn.RecordCall(LLMCall{Provider: "openai", Model: "m", CostUSD: Ptr(0.0)})
		turn.RecordCall(LLMCall{Provider: "openai", Model: "unknown"})
	})
	auditAssertEqual(t, sources, []string{costDefault, costRegistered, costReported, ""})
}

func TestDefaultPriceFoldedPauseSource(t *testing.T) {
	for _, source := range []string{costDefault, "missing", "invalid"} {
		t.Run(source, func(t *testing.T) {
			r := setupAI(t, WithLimits(Limits{MaxCallsPerInteraction: 1}))
			useDefaultPrices(t, sampleDefaultPrice)
			client := &pauseReentrantClient{recorder: r}
			_, turn := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Analytics: client})
			client.reenter = func() {
				turn.RecordCall(LLMCall{Provider: "openai", Model: "first", CostUSD: Ptr(0.0)})
				turn.RecordCall(LLMCall{Provider: "openai", Model: "m", CostUSD: Ptr(0.5)})
				turn.RecordCall(LLMCall{Provider: "openai", Model: "m", InputTokens: 1_000_000})
			}
			snapshot, ok := turn.Pause(PauseOptions{})
			if !ok {
				t.Fatal("pause failed")
			}
			var found bool
			for _, pending := range snapshot.PendingCalls {
				if pending["model"] == "m" && pending["call_count"] == 2 {
					found = true
					auditAssertSubset(t, pending, map[string]any{"call_count": 2, "cost_explicit": true, "cost_source": costDefault})
					if source == "missing" {
						delete(pending, "cost_source")
					} else {
						pending["cost_source"] = source
					}
				}
			}
			if !found {
				t.Fatal("missing folded pending call")
			}
			var stored PausedInteraction
			if err := json.Unmarshal([]byte(mustJSON(snapshot)), &stored); err != nil {
				t.Fatal(err)
			}
			useDefaultPrices(t, `[]`)
			_, resumed := StartInteraction(context.Background(), InteractionOptions{Resume: &stored})
			resumed.End(EndOptions{})
			wantSource := costDefault
			if source != costDefault {
				wantSource = costReported
			}
			auditAssertSubset(t, lastResponse(t, r), map[string]any{"total_cost_usd": 2.5, "total_cost_source": wantSource})
		})
	}
}

func TestDefaultPriceClassifier(t *testing.T) {
	model := &fakeModel{reply: ClassifierReply{Text: `{"intent":"billing","outcome":"resolved"}`, Model: "m", Provider: "openai", UsageKnown: true, InputTokens: 1_000_000}}
	r := setupAI(t, WithClassifier(&ClassifierOptions{Client: model, Intents: []string{"billing"}}))
	useDefaultPrices(t, sampleDefaultPrice)
	answer(t, InteractionOptions{PromptText: "why this bill?"}, "because")
	auditAssertSubset(t, r.wait(t, "ai_interaction_classified", 1)[0].Properties, map[string]any{"classifier_cost_usd": 2.0, "classifier_cost_source": costDefault})
}

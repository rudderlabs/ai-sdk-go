package rudderstackai

import (
	"context"
	"encoding/json"
	"math"
	"testing"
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
		cost, _, gotSource := priceCall(provider, model, 1_000_000, 0, 0, 0, 0, "", nil)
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
	cost, fees, source := priceCall("anthropic", "m", 1_000_000, 100_000, 100_000, 200_000, 100_000, "batch", map[string]int{"web_search": 2})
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
			wantCredits := 1_000_000.0
			if order == "span-reentrant" {
				wantCredits = 10
			}
			auditAssertSubset(t, r.response(t), map[string]any{
				"total_cost_usd": 0.5, "total_cost_source": costReported, "total_credits": wantCredits, "total_input_tokens": 1_000_000,
			})
		})
	}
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

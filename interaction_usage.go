package rudderstackai

import (
	"slices"
	"time"
)

// InteractionUsage is a snapshot of model usage and cost for one interaction segment.
// Optional numbers are nil and optional strings are empty when unknown or not reported.
type InteractionUsage struct {
	CallCount         int                     `json:"llm_call_count"`
	InputTokens       int                     `json:"total_input_tokens"`
	OutputTokens      int                     `json:"total_output_tokens"`
	ReasoningTokens   *int                    `json:"total_reasoning_tokens,omitempty"`
	TotalTokens       int                     `json:"total_tokens"`
	CachedInputTokens int                     `json:"total_cached_input_tokens"`
	CacheWriteTokens  int                     `json:"total_cache_write_tokens"`
	CostUSD           *float64                `json:"total_cost_usd,omitempty"`
	CostSource        string                  `json:"total_cost_source,omitempty"`
	Credits           *float64                `json:"total_credits,omitempty"`
	Breakdown         []InteractionUsageEntry `json:"usage_breakdown,omitempty"`
}

// InteractionUsageEntry is one usage group, keyed by agent, purpose, provider, model,
// requested model and service tier. Optional fields follow InteractionUsage's conventions.
type InteractionUsageEntry struct {
	AgentName           string   `json:"agent_name,omitempty"`
	CallPurpose         string   `json:"call_purpose,omitempty"`
	Provider            string   `json:"provider"`
	Model               string   `json:"model"`
	RequestedModel      string   `json:"requested_model,omitempty"`
	ServiceTier         string   `json:"service_tier,omitempty"`
	CallCount           int      `json:"call_count"`
	ErrorCount          int      `json:"error_count"`
	InputTokens         int      `json:"input_tokens"`
	OutputTokens        int      `json:"output_tokens"`
	ReasoningTokens     *int     `json:"reasoning_tokens,omitempty"`
	TotalTokens         int      `json:"total_tokens"`
	CachedInputTokens   int      `json:"cached_input_tokens"`
	CacheWriteTokens    int      `json:"cache_write_tokens"`
	CacheWrite1hTokens  *int     `json:"cache_write_1h_tokens,omitempty"`
	ServerToolCallCount *int     `json:"server_tool_call_count,omitempty"`
	ServerToolCostUSD   *float64 `json:"server_tool_cost_usd,omitempty"`
	CostUSD             *float64 `json:"cost_usd,omitempty"`
	CostSource          string   `json:"cost_source,omitempty"`
	Credits             *float64 `json:"credits,omitempty"`
}

// Usage returns the usage and cost of the model calls finished so far: what ai_response_received
// would report now. It covers the current segment, so a pause starts it again from zero. It sends
// and changes nothing, and never waits for pricing.
func (i *Interaction) Usage() InteractionUsage {
	if i == nil {
		return InteractionUsage{}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	calls := append(slices.Clone(i.calls), i.overflow...)
	if !i.ended {
		for index, call := range calls[:len(i.calls)] {
			if call.pricingOriginal != nil {
				calls[index] = call.pricingOriginal
			}
		}
		if slices.ContainsFunc(calls, isSkippableSpanCall) {
			for index, call := range calls {
				if call.spanSource != nil {
					clone, source := *call, *call.spanSource
					source.Ancestors = slices.Clone(source.Ancestors)
					clone.spanSource = &source
					calls[index] = &clone
				}
			}
			completeSpanAncestry(calls, i.spanParents)
			skipped := skippedSpanCalls(calls, float64(time.Now().UnixMilli()))
			calls = slices.DeleteFunc(calls, func(call *recordedCall) bool { return skipped[call] })
		}
	}
	return aggregateUsage(calls)
}

func aggregateUsage(calls []*recordedCall) InteractionUsage {
	var usage InteractionUsage
	for _, call := range calls {
		usage.CallCount += call.callCount
		usage.InputTokens += call.inputTokens
		usage.OutputTokens += call.outputTokens
		usage.CachedInputTokens += call.cachedInputTokens
		usage.CacheWriteTokens += call.cacheWriteTokens
		if call.reasoningTokens != nil {
			usage.ReasoningTokens = Ptr(derefInt(usage.ReasoningTokens) + *call.reasoningTokens)
		}
	}
	usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	if cost, source := pricedTotal(calls); source != "" {
		usage.CostUSD, usage.CostSource = Ptr(cost), source
	}
	if credits, ok := creditedTotal(calls); ok {
		usage.Credits = Ptr(credits)
	}
	usage.Breakdown = usageBreakdown(calls)
	return usage
}

func (usage InteractionUsage) addProperties(props map[string]any, includeTokens bool) {
	props["llm_call_count"] = usage.CallCount
	if includeTokens {
		props["total_input_tokens"] = usage.InputTokens
		props["total_output_tokens"] = usage.OutputTokens
		props["total_tokens"] = usage.TotalTokens
		props["total_cached_input_tokens"] = usage.CachedInputTokens
		props["total_cache_write_tokens"] = usage.CacheWriteTokens
		putUsageNumber(props, "total_reasoning_tokens", usage.ReasoningTokens)
	}
	putUsageNumber(props, "total_cost_usd", usage.CostUSD)
	put(props, "total_cost_source", usage.CostSource)
	putUsageNumber(props, "total_credits", usage.Credits)
	if len(usage.Breakdown) != 0 {
		entries := make([]map[string]any, 0, len(usage.Breakdown))
		for _, entry := range usage.Breakdown {
			entries = append(entries, entry.properties())
		}
		props["usage_breakdown"] = entries
	}
}

func (entry InteractionUsageEntry) properties() map[string]any {
	props := map[string]any{
		"provider": nullable(entry.Provider), "model": nullable(entry.Model),
		"call_count": entry.CallCount, "error_count": entry.ErrorCount,
		"input_tokens": entry.InputTokens, "output_tokens": entry.OutputTokens, "total_tokens": entry.TotalTokens,
		"cached_input_tokens": entry.CachedInputTokens, "cache_write_tokens": entry.CacheWriteTokens,
	}
	put(props, "agent_name", entry.AgentName)
	put(props, "call_purpose", entry.CallPurpose)
	put(props, "requested_model", entry.RequestedModel)
	put(props, "service_tier", entry.ServiceTier)
	putUsageNumber(props, "reasoning_tokens", entry.ReasoningTokens)
	putUsageNumber(props, "cache_write_1h_tokens", entry.CacheWrite1hTokens)
	putUsageNumber(props, "server_tool_call_count", entry.ServerToolCallCount)
	putUsageNumber(props, "server_tool_cost_usd", entry.ServerToolCostUSD)
	putUsageNumber(props, "cost_usd", entry.CostUSD)
	put(props, "cost_source", entry.CostSource)
	putUsageNumber(props, "credits", entry.Credits)
	return props
}

func putUsageNumber[T int | float64](props map[string]any, key string, value *T) {
	if value != nil {
		props[key] = *value
	}
}

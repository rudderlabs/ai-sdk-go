package rudderstackai

import (
	_ "embed"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strings"
	"sync"
)

//go:embed spec/model-prices-v1.json
var shippedPricesJSON []byte

var shippedPrices = sync.OnceValue(func() priceTable {
	var table struct {
		Prices []json.RawMessage `json:"prices"`
	}
	if json.Unmarshal(shippedPricesJSON, &table) != nil {
		return nil
	}
	return parseDefaultPrices(table.Prices)
})

type priceTable map[string]map[string]price

// Guarded by global.mu.
var defaultPrices = shippedPrices

func noDefaultPrices() priceTable { return nil }

func setDefaultPricesForTest(entries []json.RawMessage) {
	global.mu.Lock()
	switch {
	case entries == nil:
		defaultPrices = shippedPrices
	case len(entries) == 0:
		defaultPrices = noDefaultPrices
	default:
		defaultPrices = sync.OnceValue(func() priceTable { return parseDefaultPrices(entries) })
	}
	global.mu.Unlock()
}

var defaultVariantTag = regexp.MustCompile(`:[a-z]`)

type defaultRate struct{ value *float64 }

func (r *defaultRate) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &r.value); err != nil {
		return err
	}
	if r.value == nil {
		return errors.New("null model price rate")
	}
	return nil
}

type defaultRates struct {
	Input        defaultRate `json:"input_per_mtok"`
	Output       defaultRate `json:"output_per_mtok"`
	CachedInput  defaultRate `json:"cached_input_per_mtok"`
	CacheWrite   defaultRate `json:"cache_write_per_mtok"`
	CacheWrite1h defaultRate `json:"cache_write_1h_per_mtok"`
}

func (r defaultRates) tokenPrice() (TokenPrice, bool) {
	if r.Input.value == nil || r.Output.value == nil {
		return TokenPrice{}, false
	}
	return TokenPrice{
		InputPerMtok: *r.Input.value, OutputPerMtok: *r.Output.value,
		CachedInputPerMtok: r.CachedInput.value, CacheWritePerMtok: r.CacheWrite.value, CacheWrite1hPerMtok: r.CacheWrite1h.value,
	}, true
}

func parseDefaultPrices(entries []json.RawMessage) priceTable {
	table := make(priceTable)
	for _, raw := range entries {
		var row struct {
			defaultRates
			Provider        string                 `json:"provider"`
			Model           string                 `json:"model"`
			TierMultipliers map[string]defaultRate `json:"tier_multipliers"`
			ServerTools     map[string]defaultRate `json:"server_tool_per_call"`
			LongContext     json.RawMessage        `json:"long_context"`
		}
		if json.Unmarshal(raw, &row) != nil || row.Provider == "" || strings.Contains(row.Provider, "|") {
			continue
		}
		tokens, ok := row.tokenPrice()
		if !ok {
			continue
		}
		model := ModelPrice{Provider: row.Provider, TokenPrice: tokens, TierMultipliers: rateMap(row.TierMultipliers), ServerToolPerCall: rateMap(row.ServerTools)}
		if row.LongContext != nil {
			var context struct {
				defaultRates
				Threshold defaultRate `json:"threshold_tokens"`
			}
			if json.Unmarshal(row.LongContext, &context) != nil || context.Threshold.value == nil || !validRate(*context.Threshold.value) {
				continue
			}
			tokens, ok := context.tokenPrice()
			if !ok {
				continue
			}
			threshold := math.MaxInt
			if value := *context.Threshold.value; value < float64(math.MaxInt) {
				threshold = int(value)
			}
			model.LongContext = &LongContextPrice{TokenPrice: tokens, ThresholdTokens: threshold}
		}
		key, entry, err := priceEntry(row.Model, model)
		if err != nil {
			continue
		}
		label := service(strings.ToLower(row.Provider))
		if table[label] == nil {
			table[label] = make(map[string]price)
		}
		table[label][key] = entry
	}
	return table
}

func rateMap(values map[string]defaultRate) map[string]float64 {
	if values == nil {
		return nil
	}
	result := make(map[string]float64, len(values))
	for key, rate := range values {
		result[key] = *rate.value
	}
	return result
}

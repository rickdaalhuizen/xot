package budget

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

// Source: the LiteLLM model_prices_and_context_window.json, filtered with jq to the models xot offers.
// Rates are micro-USD per million tokens. A tiered model carries its highest tier.
//
//go:embed prices.json
var pricesJSON []byte

type Price struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

var prices = func() map[string]Price {
	var table map[string]Price
	if err := json.Unmarshal(pricesJSON, &table); err != nil {
		panic(fmt.Errorf("budget: prices.json: %w", err))
	}
	return table
}()

type Tokens struct {
	Input      int64
	CacheRead  int64
	CacheWrite int64
	Output     int64
}

// Lookup returns the listed price of a model.
func Lookup(model string) (Price, bool) {
	p, ok := prices[model]
	return p, ok
}

// Cost returns micro-USD rounded up. A price that lists no cache rate charges the input rate for cache tokens.
func Cost(r Price, t Tokens) int64 {
	cacheRead, cacheWrite := r.CacheRead, r.CacheWrite
	if cacheRead == 0 {
		cacheRead = r.Input
	}
	if cacheWrite == 0 {
		cacheWrite = r.Input
	}
	total := t.Input*r.Input + t.CacheRead*cacheRead + t.CacheWrite*cacheWrite + t.Output*r.Output
	return (total + 999_999) / 1_000_000
}

// Worst returns the most one call can cost: every input byte billed as a cache write, which is never cheaper than plain input, and maxOutput tokens out.
func Worst(p Price, inputBytes, maxOutput int64) int64 {
	return Cost(p, Tokens{CacheWrite: inputBytes, Output: maxOutput})
}

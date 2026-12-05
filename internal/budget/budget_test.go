package budget

import "testing"

// Expected values are the USD per million tokens in the LiteLLM price file, times 1,000,000.
func TestCostFollowsThePriceFile(t *testing.T) {
	cases := []struct {
		name   string
		model  string
		tokens Tokens
		want   int64
	}{
		{"opus 1M input at $4", "claude-opus-5-5", Tokens{Input: 1_000_000}, 4_000_000},
		{"opus 1M output at $20", "claude-opus-5-5", Tokens{Output: 1_000_000}, 20_000_000},
		{"opus 1M cache read at $0.20", "claude-opus-5-5", Tokens{CacheRead: 1_000_000}, 200_000},
		{"opus 1M cache write at $5", "claude-opus-5-5", Tokens{CacheWrite: 1_000_000}, 5_000_000},
		{"fable 1M input at $8", "claude-fable-5-2", Tokens{Input: 1_000_000}, 8_000_000},
		{"fable 1M output at $40", "claude-fable-5-2", Tokens{Output: 1_000_000}, 40_000_000},
		{"haiku one cache read token rounds up", "claude-haiku-5-5", Tokens{CacheRead: 1}, 1},
		{"qwen-plus 1M output at $1.20", "qwen-plus", Tokens{Output: 1_000_000}, 1_200_000},
		{"qwen-plus lists no cache rate, input rate applies", "qwen-plus", Tokens{CacheRead: 1_000_000}, 400_000},
		{"no tokens cost nothing", "claude-opus-5-5", Tokens{}, 0},
	}
	for _, c := range cases {
		price, ok := Lookup(c.model)
		if !ok {
			t.Errorf("%s: no price listed for %s", c.name, c.model)
			continue
		}
		if got := Cost(price, c.tokens); got != c.want {
			t.Errorf("%s: cost = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestWorstNeverUndercutsAnyCallThatFits(t *testing.T) {
	for model, price := range prices {
		for _, bytes := range []int64{0, 1, 1000, 250_000} {
			worst := Worst(price, bytes, 4096)
			for _, tokens := range []Tokens{{Input: bytes, Output: 4096}, {CacheRead: bytes, Output: 4096}, {CacheWrite: bytes, Output: 4096}} {
				cost := Cost(price, tokens)
				if cost > worst {
					t.Errorf("%s, %d input bytes: cost %d exceeds the reserve %d", model, bytes, cost, worst)
				}
			}
		}
	}
}

func TestLookupOfAnUnlistedModelFindsNothing(t *testing.T) {
	if _, ok := Lookup("no-such-model"); ok {
		t.Error("Lookup found a price for a model the price file does not list")
	}
}

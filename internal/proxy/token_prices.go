package proxy

import (
	"regexp"
	"strings"
)

// tokenPrice is a model's Anthropic API list price, in US dollars per
// million tokens. Tokenomics (PATCHES §119) uses it only to say what an
// account's tokens would have cost at the API; nothing is billed or routed
// on it.
type tokenPrice struct {
	input, cacheWrite5m, cacheWrite1h, cacheRead, output float64
}

// tokenPrices are the Anthropic API list prices.
//
// 2026-12-21: the 5.6 rows, from platform.claude.com/docs/en/about-claude/pricing.
// 2026-11-29: from the Claude API skill's model table, cached 2026-11-03. A
// 5-minute cache write costs 1.25x input and a 1-hour write 2x input. Not
// applied: Haiku 5.5's price above 100K prompt tokens ($0.50 / $2.50), since
// tokenomics sums hours, not prompts. Bedrock and Azure have their own cost
// routes (bedrock_cost.go, azure_codex_cost.go), and Codex models are not
// priced.
var tokenPrices = map[string]tokenPrice{
	"claude-fable-5-2":  {8, 10, 16, 0.20, 40},
	"claude-fable-5-1":  {10, 12.5, 20, 0.25, 50},
	"claude-fable-5":    {10, 12.5, 20, 1.00, 50},
	"claude-opus-5-6":   {4, 5, 8, 0.20, 20},
	"claude-opus-5-5":   {4, 5, 8, 0.20, 20},
	"claude-opus-5":     {5, 6.25, 10, 0.50, 25},
	"claude-opus-4-8":   {5, 6.25, 10, 0.50, 25},
	"claude-opus-4-7":   {5, 6.25, 10, 0.50, 25},
	"claude-opus-4-6":   {5, 6.25, 10, 0.50, 25},
	"claude-sonnet-5-6": {2, 2.5, 4, 0.10, 10},
	"claude-sonnet-5-5": {2, 2.5, 4, 0.10, 10},
	"claude-sonnet-5":   {2, 2.5, 4, 0.20, 10},
	"claude-sonnet-4-6": {3, 3.75, 6, 0.30, 15},
	"claude-haiku-5-5":  {0.10, 0.125, 0.20, 0.01, 0.50},
	"claude-haiku-4-5":  {1, 1.25, 2, 0.10, 5},
}

// tokenPriceDateSuffix is a snapshot date at the end of a model id, as in
// claude-haiku-4-5-20251001.
var tokenPriceDateSuffix = regexp.MustCompile(`-\d{8}$`)

// tokenPriceFor prices a recorder model label. The id matches a table key
// exactly once lowercased and stripped of a bracketed suffix ([1m]) and a
// trailing date, so claude-fable-5-2 never takes claude-fable-5's price and
// a model the table does not name is unpriced rather than priced as an
// older one. A label ending :fast costs twice its base model.
func tokenPriceFor(label string) (tokenPrice, bool) {
	id := strings.ToLower(strings.TrimSpace(label))
	id, fast := strings.CutSuffix(id, tokenUsageFastSuffix)
	if i := strings.IndexByte(id, '['); i >= 0 {
		id = id[:i]
	}
	price, ok := tokenPrices[tokenPriceDateSuffix.ReplaceAllString(id, "")]
	if ok && fast {
		price = tokenPrice{2 * price.input, 2 * price.cacheWrite5m, 2 * price.cacheWrite1h, 2 * price.cacheRead, 2 * price.output}
	}
	return price, ok
}

// cost is what tokens cost at p, by kind. An unsplit cache write costs the
// 1-hour rate: routed main-thread Claude Code writes 1-hour entries (§21).
func (p tokenPrice) cost(tokens TokenomicsTokens) TokenomicsUSD {
	const perToken = 1e-6
	usd := TokenomicsUSD{
		UncachedInput: float64(tokens.UncachedInput) * p.input * perToken,
		CacheRead:     float64(tokens.CacheRead) * p.cacheRead * perToken,
		CacheWrite: (float64(tokens.CacheWrite5m)*p.cacheWrite5m +
			float64(tokens.CacheWrite1h+tokens.CacheWriteUnsplit)*p.cacheWrite1h) * perToken,
		Output: float64(tokens.Output) * p.output * perToken,
	}
	usd.Total = usd.UncachedInput + usd.CacheRead + usd.CacheWrite + usd.Output
	return usd
}

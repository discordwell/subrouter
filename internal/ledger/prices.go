package ledger

import (
	"math"
	"regexp"
	"strings"
)

// Price is a model's API list price, in US dollars per million tokens. It says what tokens would have cost at the
// provider's API; nothing is billed or routed on it.
type Price struct {
	New, Read, ShortWrite, LongWrite, Output float64
}

// prices are the providers' list prices, each from the day on which it began to hold. Of a model with several rows the
// latest one that is not after the day of the tokens counts, and the first one before that. An empty day is a price from
// before the first record of any daemon.
//
// Read on 2026-12-27 from platform.claude.com/docs/en/about-claude/pricing and developers.openai.com/api/docs/pricing,
// the days from the release notes and the changelog there. A short cache write is Claude's of 5 minutes and OpenAI's of 30, a
// long one Claude's of an hour. OpenAI's of 12 hours is not told apart, so both columns of its models have the short price.
//
// Not applied, since the records are sums and no single prompts: the higher price of Claude Haiku 5.5 above 100,000
// tokens of prompt, and of OpenAI's models above 272,000. Bedrock and Azure count their own cost (bedrock_cost.go,
// azure_codex_cost.go).
var prices = []struct {
	model, from string
	Price
}{
	{"claude-fable-5-2", "2026-11-09", Price{8, 0.20, 10, 16, 40}},
	{"claude-fable-5-1", "2026-09-01", Price{10, 0.25, 12.5, 20, 50}},
	{"claude-fable-5", "", Price{10, 1.00, 12.5, 20, 50}},
	{"claude-opus-5-6", "2026-12-21", Price{4, 0.20, 5, 8, 20}},
	{"claude-opus-5-5", "2026-09-22", Price{4, 0.20, 5, 8, 20}},
	{"claude-opus-5", "", Price{5, 0.50, 6.25, 10, 25}},
	{"claude-opus-4-8", "", Price{5, 0.50, 6.25, 10, 25}},
	{"claude-opus-4-7", "", Price{5, 0.50, 6.25, 10, 25}},
	{"claude-opus-4-6", "", Price{5, 0.50, 6.25, 10, 25}},
	{"claude-sonnet-5-6", "2026-12-21", Price{2, 0.10, 2.5, 4, 10}},
	{"claude-sonnet-5-5", "2026-09-28", Price{2, 0.20, 2.5, 4, 10}},
	{"claude-sonnet-5-5", "2026-10-07", Price{2, 0.10, 2.5, 4, 10}},
	{"claude-sonnet-5", "", Price{2, 0.20, 2.5, 4, 10}},
	{"claude-sonnet-4-6", "", Price{3, 0.30, 3.75, 6, 15}},
	{"claude-haiku-5-5", "2026-10-07", Price{0.10, 0.01, 0.125, 0.20, 0.50}},
	{"claude-haiku-4-5", "", Price{1, 0.10, 1.25, 2, 5}},

	{"gpt-6.3-astra", "2026-12-11", Price{8, 0.40, 10, 10, 40}},
	{"gpt-6.2-astra", "2026-11-17", Price{8, 0.40, 10, 10, 40}},
	{"gpt-6.2-sol", "2026-11-17", Price{2, 0.10, 2.5, 2.5, 10}},
	{"gpt-6.1-terra", "2026-10-26", Price{1, 0.05, 1.25, 1.25, 5}},
	{"gpt-6.1-sol", "2026-09-29", Price{2, 0.10, 2.5, 2.5, 10}},
	{"gpt-6-astra", "2026-09-03", Price{10, 1.00, 12.5, 12.5, 50}},
	{"gpt-6-sol", "2026-09-22", Price{2, 0.20, 2.5, 2.5, 10}},
	{"gpt-6-luna", "2026-09-22", Price{0.10, 0.01, 0.125, 0.125, 0.50}},
	{"gpt-5.6-sol", "", Price{5, 0.50, 6.25, 6.25, 30}},
	{"gpt-5.6-terra", "", Price{2, 0.20, 2.5, 2.5, 12}},
	{"gpt-5.6-luna", "", Price{0.20, 0.02, 0.25, 0.25, 1.20}},
	{"gpt-5.5", "", Price{5, 0.50, 5, 5, 30}},
}

// FastSuffix ends the model label of a turn in Claude's fast mode, which costs twice as much.
const FastSuffix = ":fast"

// snapshotDate is the date at the end of a model's id, as in claude-haiku-4-5-20251001 and gpt-5.5-2026-04-23.
var snapshotDate = regexp.MustCompile(`-\d{4}-?\d{2}-?\d{2}$`)

// PriceOf is the price of a model, as the recorder labels it, on a day (2006-01-02), and the day from which it holds. The
// whole id has to match once a bracketed suffix ([1m]) and a date are off it, so that a model that the table does not name
// has no price, and not that of an older one.
func PriceOf(model, day string) (price Price, from string, ok bool) {
	id, fast := strings.CutSuffix(strings.ToLower(strings.TrimSpace(model)), FastSuffix)
	id, _, _ = strings.Cut(id, "[")
	id = snapshotDate.ReplaceAllString(id, "")
	for _, row := range prices {
		if row.model == id && (!ok || row.from <= day) {
			price, from, ok = row.Price, row.from, true
		}
	}
	if fast {
		price = Price{2 * price.New, 2 * price.Read, 2 * price.ShortWrite, 2 * price.LongWrite, 2 * price.Output}
	}
	return price, from, ok
}

// USD is dollars by kind of token.
type USD struct {
	New    float64 `json:"uncached_input"`
	Read   float64 `json:"cache_read"`
	Write  float64 `json:"cache_write"`
	Output float64 `json:"output"`
	Total  float64 `json:"total"`
}

func (u *USD) Add(other USD) {
	u.New += other.New
	u.Read += other.Read
	u.Write += other.Write
	u.Output += other.Output
	u.Total += other.Total
}

// Cents rounds each figure to the cent.
func (u USD) Cents() *USD {
	round := func(v float64) float64 { return math.Round(v*100) / 100 }
	return &USD{round(u.New), round(u.Read), round(u.Write), round(u.Output), round(u.Total)}
}

// Cost is what tokens cost at p. A cache write of which the provider did not say how long it lasts costs the long price: the
// main threads of Claude Code that come through here write for an hour (PATCHES §21).
func (p Price) Cost(t Tokens) USD {
	usd := USD{
		New:    float64(t.New) * p.New / 1e6,
		Read:   float64(t.Read) * p.Read / 1e6,
		Write:  (float64(t.Write5m)*p.ShortWrite + float64(t.Write1h+t.WriteUnsplit)*p.LongWrite) / 1e6,
		Output: float64(t.Output) * p.Output / 1e6,
	}
	usd.Total = usd.New + usd.Read + usd.Write + usd.Output
	return usd
}

// Again is what it cost to send tokens anew that a cache had held, the short ones for a short time, over what reading them
// there would have cost. A provider that names no cache writes took them as new input.
func (p Price) Again(t Tokens, tokens, short int64) float64 {
	long := p.LongWrite
	if t.Write5m+t.Write1h+t.WriteUnsplit == 0 {
		long = p.New
	}
	return (float64(short)*(p.ShortWrite-p.Read) + float64(tokens-short)*(long-p.Read)) / 1e6
}

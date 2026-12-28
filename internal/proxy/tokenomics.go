package proxy

import (
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// Tokenomics (PATCHES §119): on each of this daemon's own usage-status rows,
// what the account spent by token kind over the last 24 hours and 7 days,
// what that would have cost at Anthropic's API list prices, and how far its
// meters rose meanwhile. The owner, 2026-11-29: "I want to track the
// tokenomics by account and see if it makes sense because I'm on the
// subscription plan." Nothing ranks or routes on it.

// tokenomicsRefresh is the most often the block is recomputed: peers poll
// usage-status, and each recomputation reads the recorder's log.
const tokenomicsRefresh = time.Minute

// tokenomicsWindows are the windows, keyed by name.
var tokenomicsWindows = []struct {
	name   string
	length time.Duration
}{{"24h", 24 * time.Hour}, {"7d", 7 * 24 * time.Hour}}

// AccountTokenomics is one account's tokenomics, keyed by window: 24h, 7d.
type AccountTokenomics map[string]TokenomicsWindow

// TokenomicsWindow is one account over one window.
type TokenomicsWindow struct {
	// From is the window's start truncated to the hour, the first hour row
	// counted; To is when the block was computed.
	From                 time.Time `json:"from"`
	To                   time.Time `json:"to"`
	Requests             int64     `json:"requests"`
	RequestsWithoutUsage int64     `json:"requests_without_usage"`
	// Tokens sums every client and model of the account.
	Tokens TokenomicsTokens `json:"tokens"`
	// Rebuilds is the turns that rebuilt the prompt cache, by cause.
	Rebuilds map[string]TokenomicsRebuild `json:"rebuilds"`
	// APIUSD is the priced models' tokens at API list prices; absent when
	// no model in the window is priced.
	APIUSD *TokenomicsUSD `json:"api_usd,omitempty"`
	// UnpricedModels names the models whose tokens are in Tokens and not in
	// APIUSD.
	UnpricedModels []string `json:"unpriced_models"`
	// ByModel is one entry per model label, most requests first.
	ByModel []TokenomicsModel `json:"by_model"`
	// Meters is each meter's rise over [From, To], keyed as the usage
	// history names it (week, fable, week:<feature>); absent with the
	// history off.
	Meters map[string]TokenomicsMeter `json:"meters,omitempty"`
}

// TokenomicsTokens is tokens by kind. UncachedInput is input that neither
// read nor wrote the cache; CacheWriteUnsplit the writes reported with no
// 5-minute and 1-hour breakdown; ReasoningOutput a part of Output.
type TokenomicsTokens struct {
	UncachedInput     int64 `json:"uncached_input"`
	CacheRead         int64 `json:"cache_read"`
	CacheWrite5m      int64 `json:"cache_write_5m"`
	CacheWrite1h      int64 `json:"cache_write_1h"`
	CacheWriteUnsplit int64 `json:"cache_write_unsplit"`
	Output            int64 `json:"output"`
	ReasoningOutput   int64 `json:"reasoning_output"`
}

func (t *TokenomicsTokens) add(other TokenomicsTokens) {
	t.UncachedInput += other.UncachedInput
	t.CacheRead += other.CacheRead
	t.CacheWrite5m += other.CacheWrite5m
	t.CacheWrite1h += other.CacheWrite1h
	t.CacheWriteUnsplit += other.CacheWriteUnsplit
	t.Output += other.Output
	t.ReasoningOutput += other.ReasoningOutput
}

func (t TokenomicsTokens) zero() bool { return t == TokenomicsTokens{} }

// tokenomicsTokensOf splits one model's summed counts by kind.
func tokenomicsTokensOf(counts tokenUsageCounts) TokenomicsTokens {
	write := counts.CacheWriteInputTokens
	return TokenomicsTokens{
		UncachedInput:     max(counts.InputTokens-counts.CachedInputTokens-write, 0),
		CacheRead:         counts.CachedInputTokens,
		CacheWrite5m:      counts.CacheWrite5mInputTokens,
		CacheWrite1h:      counts.CacheWrite1hInputTokens,
		CacheWriteUnsplit: max(write-counts.CacheWrite5mInputTokens-counts.CacheWrite1hInputTokens, 0),
		Output:            counts.OutputTokens,
		ReasoningOutput:   counts.ReasoningOutputTokens,
	}
}

// TokenomicsRebuild is the rebuilds of one cause.
type TokenomicsRebuild struct {
	Requests    int64 `json:"requests"`
	WriteTokens int64 `json:"write_tokens"`
}

// TokenomicsUSD is US dollars by token kind; CacheWrite covers 5-minute,
// 1-hour and unsplit writes.
type TokenomicsUSD struct {
	UncachedInput float64 `json:"uncached_input"`
	CacheRead     float64 `json:"cache_read"`
	CacheWrite    float64 `json:"cache_write"`
	Output        float64 `json:"output"`
	Total         float64 `json:"total"`
}

func (u *TokenomicsUSD) add(other TokenomicsUSD) {
	u.UncachedInput += other.UncachedInput
	u.CacheRead += other.CacheRead
	u.CacheWrite += other.CacheWrite
	u.Output += other.Output
	u.Total += other.Total
}

// cents rounds each figure to the cent.
func (u TokenomicsUSD) cents() *TokenomicsUSD {
	round := func(v float64) float64 { return math.Round(v*100) / 100 }
	return &TokenomicsUSD{round(u.UncachedInput), round(u.CacheRead), round(u.CacheWrite), round(u.Output), round(u.Total)}
}

// TokenomicsModel is one model label over the window. Its rebuilds let a
// reader price them at the model's own write price.
type TokenomicsModel struct {
	Model    string                       `json:"model"`
	Requests int64                        `json:"requests"`
	Tokens   TokenomicsTokens             `json:"tokens"`
	Rebuilds map[string]TokenomicsRebuild `json:"rebuilds"`
	APIUSD   *TokenomicsUSD               `json:"api_usd,omitempty"`
}

// tokenomicsRebuildsOf is one model's rebuilds by cause.
func tokenomicsRebuildsOf(counts tokenUsageCounts) map[string]TokenomicsRebuild {
	out := make(map[string]TokenomicsRebuild, len(counts.CacheRebuilds))
	for cause, requests := range counts.CacheRebuilds {
		out[cause] = TokenomicsRebuild{Requests: requests, WriteTokens: counts.CacheRebuildWriteTokens[cause]}
	}
	return out
}

func addTokenomicsRebuilds(dst, src map[string]TokenomicsRebuild) {
	for cause, rebuild := range src {
		total := dst[cause]
		total.Requests += rebuild.Requests
		total.WriteTokens += rebuild.WriteTokens
		dst[cause] = total
	}
}

// TokenomicsMeter is one meter over the window: Rise is the sum of its
// increases as a fraction of the meter (0.31 is 31 points), Covered the share
// of the window its series covers, both read as burn reads a window.
type TokenomicsMeter struct {
	Rise    float64 `json:"rise"`
	Covered float64 `json:"covered"`
}

type tokenomicsAccount struct{ provider, id string }

// tokenomicsCache is the last blocks computed.
type tokenomicsCache struct {
	mu        sync.Mutex
	at        time.Time
	byAccount map[tokenomicsAccount]AccountTokenomics
}

// withTokenomics adds each row's tokenomics to usage-status, for this
// daemon's own accounts. None with the recorder off. Only a reader that asks for
// ?detail=1 gets them: they are two thirds of the page, and each box reads the
// others' every ten seconds and ranks on the rest.
func (s Server) withTokenomics(statuses []AccountUsageStatus) []AccountUsageStatus {
	if s.TokenUsage == nil {
		return statuses
	}
	keys := make([]tokenomicsAccount, len(statuses))
	for i, status := range statuses {
		keys[i] = tokenomicsAccount{string(accountProviderOrCodex(accounts.Account{Provider: status.Provider})), status.ID}
	}
	blocks := s.TokenUsage.accountTokenomics(keys, s.AccountRef.history())
	if blocks == nil {
		return statuses
	}
	out := append([]AccountUsageStatus(nil), statuses...)
	for i := range out {
		out[i].Tokenomics = blocks[keys[i]]
	}
	return out
}

// accountTokenomics is each account's block, from the cache while it is
// under tokenomicsRefresh old and holds every account asked for. nil when
// the recorder's log cannot be read.
func (t *TokenUsageRecorder) accountTokenomics(keys []tokenomicsAccount, history *UsageHistory) map[tokenomicsAccount]AccountTokenomics {
	now := t.clock().UTC().Truncate(time.Second)
	cache := &t.tokenomics
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.byAccount != nil && now.Sub(cache.at) < tokenomicsRefresh && cache.holds(keys) {
		return cache.byAccount
	}
	oldest := now.Add(-tokenomicsWindows[len(tokenomicsWindows)-1].length)
	rows, err := t.Rows(oldest)
	if err != nil {
		slog.Warn("token usage could not be read for tokenomics", "error", err)
		return nil
	}
	cache.at, cache.byAccount = now, tokenomicsOf(rows, keys, history, now)
	return cache.byAccount
}

func (c *tokenomicsCache) holds(keys []tokenomicsAccount) bool {
	for _, key := range keys {
		if _, ok := c.byAccount[key]; !ok {
			return false
		}
	}
	return true
}

// tokenomicsOf builds each account's block at now from the recorder's rows
// and the usage history.
func tokenomicsOf(rows []TokenUsageRow, keys []tokenomicsAccount, history *UsageHistory, now time.Time) map[tokenomicsAccount]AccountTokenomics {
	froms := make([]time.Time, len(tokenomicsWindows))
	for i, window := range tokenomicsWindows {
		froms[i] = now.Add(-window.length).Truncate(time.Hour)
	}
	// Per account, per window, the counts of each model label.
	sums := make(map[tokenomicsAccount][]map[string]tokenUsageCounts, len(keys))
	for _, key := range keys {
		sums[key] = make([]map[string]tokenUsageCounts, len(tokenomicsWindows))
		for i := range tokenomicsWindows {
			sums[key][i] = map[string]tokenUsageCounts{}
		}
	}
	for _, row := range rows {
		windows, own := sums[tokenomicsAccount{row.Provider, row.AccountID}]
		rowKey, counts, ok := tokenUsageKeyForRow(row)
		if !own || !ok {
			continue
		}
		for i, from := range froms {
			if rowKey.Hour >= from.Unix() {
				total := windows[i][row.Model]
				total.add(counts)
				windows[i][row.Model] = total
			}
		}
	}
	out := make(map[tokenomicsAccount]AccountTokenomics, len(sums))
	for key, windows := range sums {
		series := history.accountSeries(key.provider, key.id, froms[len(froms)-1])
		block := AccountTokenomics{}
		for i, window := range tokenomicsWindows {
			block[window.name] = tokenomicsWindowOf(windows[i], series, froms[i], now)
		}
		out[key] = block
	}
	return out
}

// tokenomicsWindowOf is one window from its models' counts and the account's
// meter series, none with the history off.
func tokenomicsWindowOf(models map[string]tokenUsageCounts, series []usageAccountSeries, from, to time.Time) TokenomicsWindow {
	window := TokenomicsWindow{
		From: from, To: to,
		Rebuilds:       map[string]TokenomicsRebuild{},
		UnpricedModels: []string{},
		ByModel:        make([]TokenomicsModel, 0, len(models)),
	}
	var usd TokenomicsUSD
	priced := false
	for model, counts := range models {
		window.Requests += counts.Requests
		window.RequestsWithoutUsage += counts.RequestsWithoutUsage
		entry := TokenomicsModel{Model: model, Requests: counts.Requests, Tokens: tokenomicsTokensOf(counts),
			Rebuilds: tokenomicsRebuildsOf(counts)}
		window.Tokens.add(entry.Tokens)
		addTokenomicsRebuilds(window.Rebuilds, entry.Rebuilds)
		if price, ok := tokenPriceFor(model); ok {
			cost := price.cost(entry.Tokens)
			usd.add(cost)
			entry.APIUSD, priced = cost.cents(), true
		} else if !entry.Tokens.zero() {
			window.UnpricedModels = append(window.UnpricedModels, model)
		}
		window.ByModel = append(window.ByModel, entry)
	}
	if priced {
		window.APIUSD = usd.cents()
	}
	sort.Strings(window.UnpricedModels)
	sort.Slice(window.ByModel, func(i, j int) bool {
		a, b := window.ByModel[i], window.ByModel[j]
		if a.Requests != b.Requests {
			return a.Requests > b.Requests
		}
		return a.Model < b.Model
	})
	length := float64(to.Sub(from).Microseconds())
	for _, meter := range series {
		if window.Meters == nil {
			window.Meters = map[string]TokenomicsMeter{}
		}
		span := meterSpanOver(usageSegments(meter.points), meter.latest, from.UnixMicro(), to.UnixMicro())
		window.Meters[meter.meter] = TokenomicsMeter{Rise: roundBurn(math.Max(0, span.rise)), Covered: roundBurn(span.covered / length)}
	}
	return window
}

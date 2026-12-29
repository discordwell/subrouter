package proxy

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/ledger"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/tokencount"
)

// What an account did in a day and in a week, on the usage page for whoever asks (the owner, 2026-11-29: "I want to track the
// tokenomics by account"). The story what-each-account-has-used has the plain turns. Here are a turn of which nobody knows the
// usage, one of a week ago, a cache built anew, a model that the price list does not have, and a week that rolled in between.
func TestTheUsagePageSaysWhatEachAccountDid(t *testing.T) {
	d := newAutoResetClaude(t, map[string]*autoResetProfile{"works": {week: 20}, "rests": {week: 20}})
	now := time.Now().UTC().Truncate(time.Hour).Add(time.Hour + 34*time.Minute + 42*time.Second) // after every reading of the daemon's own
	recorder, clock := newTestTokenUsageRecorder("")
	turn := func(ago time.Duration, model, chat string, usage tokencount.Usage) {
		clock.now = now.Add(-ago)
		usage.AnthropicShaped = true
		recorder.recordTurn("claude", "works", model, "c", usage, usage.OutputTokens > 0, tokenUsageTurn{sessionKey: tokenUsageSessionKey(accounts.ProviderClaude, "claude", chat), sessionModel: "fable", requestedModel: model})
	}
	const fable, opus, unknown = "claude-fable-5-2", "claude-opus-5-5", "claude-fable-99"
	turn(2*time.Hour, fable, "goes on", tokencount.Usage{InputTokens: 2_601_000, CachedInputTokens: 2_000_000, CacheWriteInputTokens: 600_000, CacheWrite5mInputTokens: 100_000, CacheWrite1hInputTokens: 400_000, OutputTokens: 50_000})
	turn(2*time.Hour, fable, "begins", tokencount.Usage{InputTokens: 1_000_010, CacheWriteInputTokens: 1_000_000, CacheWrite1hInputTokens: 1_000_000, OutputTokens: 1000})
	turn(time.Hour, fable, "", tokencount.Usage{})
	turn(3*time.Hour, opus, "", tokencount.Usage{InputTokens: 100, OutputTokens: 10_000, Fast: true})
	turn(time.Hour, unknown, "", tokencount.Usage{OutputTokens: 7, ReasoningOutputTokens: 3})
	turn(30*time.Hour, opus, "", tokencount.Usage{InputTokens: 1_000_000, OutputTokens: 1})
	turn(8*24*time.Hour, opus, "", tokencount.Usage{InputTokens: 1_000_000, OutputTokens: 1})
	clock.now = now
	recorder.recordTurn("claude", "has left", opus, "c", tokencount.Usage{InputTokens: 1, AnthropicShaped: true}, true, tokenUsageTurn{})

	// Its week rises by a week's worth in a week, and rolled twelve hours ago. The limit for Fable stands still, and nobody read it for six hours.
	works, h := accounts.Account{ID: "works", Provider: accounts.ProviderClaude}, burnHistory(t, now)
	rolled := now.Add(-12*time.Hour - 5*time.Minute)
	seedSeries(h, works, now, 30*time.Hour, 0, func(ago time.Duration, _ time.Time) []accounts.UsageWindow {
		if ago > 12*time.Hour {
			return claudeWeek(100*line(0.80, 1, 30*time.Hour)(ago), rolled)
		}
		return claudeWeek(100*line(0, 1, 12*time.Hour)(ago), rolled.Add(7*burnDay))
	})
	for _, read := range [][2]time.Duration{{30 * time.Hour, 12 * time.Hour}, {6 * time.Hour, 0}} {
		seedSeries(h, works, now, read[0], read[1], func(time.Duration, time.Time) []accounts.UsageWindow {
			return []accounts.UsageWindow{{Name: fableWindow, UsedPercent: 50, LimitWindowSeconds: 7 * 24 * 3600, ResetAt: rolled.Add(8 * burnDay)}}
		})
	}
	page := func(query string) map[string]AccountTokenomics {
		t.Helper()
		w := httptest.NewRecorder()
		d.server.Handler().ServeHTTP(w, loopbackRequest(http.MethodGet, "/_subrouter/usage-status"+query, ""))
		var rows []AccountUsageStatus
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || len(rows) != 2 {
			t.Fatalf("%v: %s", err, w.Body)
		}
		return map[string]AccountTokenomics{rows[0].ID: rows[0].Tokenomics, rows[1].ID: rows[1].Tokenomics}
	}
	if uncounted := page("?detail=1"); uncounted["works"] != nil {
		t.Errorf("a daemon that counts no turns has %v", uncounted)
	}
	d.server.TokenUsage = recorder
	d.server.AccountRef.SetUsageHistory(h)
	if unasked := page(""); unasked["works"] != nil {
		t.Errorf("the page has %v for somebody who did not ask", unasked)
	}
	whole := page("?detail=1")
	day, week, rests := whole["works"]["24h"], whole["works"]["7d"], whole["rests"]["24h"]
	if said, want := fmt.Sprint(day.Requests, day.RequestsWithoutUsage, day.Tokens, day.Rebuilds, day.UnpricedModels), "5 1 {1110 2000000 100000 1400000 100000 61007 3} map[first:{1 1000000}] [claude-fable-99]"; said != want {
		t.Errorf("in a day: %s, want %s", said, want)
	}
	price := func(model string) models.Price {
		p, _, _ := models.PriceOn(model, now.Format(time.DateOnly))
		return p
	}
	// A write of which nobody says how long it lasts costs the long price, and a fast turn is a model of its own.
	costs := ledger.Tokens{New: 1010, Read: 2_000_000, Write5m: 100_000, Write1h: 1_500_000, Output: 51_000}.Cost(price(fable))
	costs.Add(ledger.Tokens{New: 100, Output: 10_000}.Cost(price(opus + ":fast")))
	if day.APIUSD == nil || *day.APIUSD != *costs.Cents() {
		t.Errorf("a day costs %+v, want %+v", day.APIUSD, costs.Cents())
	}
	by := ""
	for _, m := range day.ByModel {
		by += fmt.Sprint(m.Model, " ", m.Requests, " ", m.APIUSD != nil, "; ")
	}
	if want := fable + " 3 true; " + unknown + " 1 false; " + opus + ":fast 1 true; "; by != want {
		t.Errorf("by model: %s, want %s", by, want)
	}
	if week.Requests != 6 || rests.Requests != 0 || rests.Meters != nil || rests.APIUSD != nil || rests.ByModel == nil || !day.From.Equal(now.Add(-24*time.Hour).Truncate(time.Hour)) {
		t.Errorf("in a week %d turns, and of an account that rests %+v", week.Requests, rests)
	}
	hours := day.To.Sub(day.From).Hours()
	for name, is := range map[string][3]float64{ // what it is, and what it should be: the ten minutes over the roll add nothing
		"the week rose by":           {day.Meters["week"].Rise, (hours - 1.0/6) / 168},
		"of the week is known":       {day.Meters["week"].Covered, 1},
		"Fable rose by":              {day.Meters["fable"].Rise, 0},
		"of Fable is known":          {day.Meters["fable"].Covered, (hours - 6) / hours},
		"of the seven days is known": {week.Meters["week"].Covered, 30 / week.To.Sub(week.From).Hours()},
	} {
		if math.Abs(is[0]-is[1]) > 0.001 {
			t.Errorf("%s: %.3f, want %.3f", name, is[0], is[1])
		}
	}
	turn(0, unknown, "", tokencount.Usage{OutputTokens: 7})
	if clock.now = now.Add(2 * tokenomicsRefresh); page("?detail=1")["works"]["24h"].Requests != 6 {
		t.Error("a turn is not on the page minutes later")
	}
}

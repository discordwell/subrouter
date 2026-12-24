package proxy

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// PATCHES §119: the tokenomics block on each own usage-status row, and the
// prices it reads.

func TestTokenPriceForMatchesTheTable(t *testing.T) {
	tests := []struct {
		label  string
		want   tokenPrice
		priced bool
	}{
		{label: "claude-fable-5-2", want: tokenPrice{8, 10, 16, 0.20, 40}, priced: true},
		// The longer key: Fable 5.2 never takes Fable 5's cache-read price.
		{label: "claude-fable-5", want: tokenPrice{10, 12.5, 20, 1.00, 50}, priced: true},
		{label: "Claude-Haiku-4-5-20251001", want: tokenPrice{1, 1.25, 2, 0.10, 5}, priced: true},
		{label: "claude-opus-5-6[1m]", want: tokenPrice{4, 5, 8, 0.20, 20}, priced: true},
		{label: "claude-opus-5-5[1m]", want: tokenPrice{4, 5, 8, 0.20, 20}, priced: true},
		{label: "claude-opus-5-5:fast", want: tokenPrice{8, 10, 16, 0.40, 40}, priced: true},
		{label: "claude-fable-5-2-20261101:fast", want: tokenPrice{16, 20, 32, 0.40, 80}, priced: true},
		{label: "gpt-6.2-sol"},
		// A version the table does not name is unpriced, not an older one's.
		{label: "claude-fable-5-3"},
		{label: "unknown"},
	}
	for _, test := range tests {
		got, priced := tokenPriceFor(test.label)
		if priced != test.priced || got != test.want {
			t.Errorf("tokenPriceFor(%q) = %+v, %v; want %+v, %v", test.label, got, priced, test.want, test.priced)
		}
	}
}

// specWindow is one window of the tokenomics block, with the field names
// PATCHES §119 promises the peer link and `srq tokens`.
type specWindow struct {
	From                 string                      `json:"from"`
	To                   string                      `json:"to"`
	Requests             int64                       `json:"requests"`
	RequestsWithoutUsage int64                       `json:"requests_without_usage"`
	Tokens               map[string]int64            `json:"tokens"`
	Rebuilds             map[string]map[string]int64 `json:"rebuilds"`
	APIUSD               map[string]float64          `json:"api_usd"`
	UnpricedModels       []string                    `json:"unpriced_models"`
	ByModel              []struct {
		Model    string                      `json:"model"`
		Requests int64                       `json:"requests"`
		Tokens   map[string]int64            `json:"tokens"`
		Rebuilds map[string]map[string]int64 `json:"rebuilds"`
		APIUSD   map[string]float64          `json:"api_usd"`
	} `json:"by_model"`
	Meters map[string]map[string]float64 `json:"meters"`
}

// specTokenomics decodes usage-status rows as a reader of the JSON sees
// them: by account id, the tokenomics block, or nil when the row has none.
func specTokenomics(t *testing.T, body []byte) map[string]map[string]specWindow {
	t.Helper()
	var rows []struct {
		ID         string                `json:"id"`
		Tokenomics map[string]specWindow `json:"tokenomics"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("usage-status did not decode: %v\n%s", err, body)
	}
	out := map[string]map[string]specWindow{}
	for _, row := range rows {
		out[row.ID] = row.Tokenomics
	}
	return out
}

func specTokens(uncached, read, write5m, write1h, unsplit, output, reasoning int64) map[string]int64 {
	return map[string]int64{"uncached_input": uncached, "cache_read": read, "cache_write_5m": write5m, "cache_write_1h": write1h,
		"cache_write_unsplit": unsplit, "output": output, "reasoning_output": reasoning}
}

func specUSD(uncached, read, write, output, total float64) map[string]float64 {
	return map[string]float64{"uncached_input": uncached, "cache_read": read, "cache_write": write, "output": output, "total": total}
}

// A Claude account's block from seeded recorder rows and usage history:
// tokens by kind across models and hours, list prices by kind (unsplit
// writes at the 1-hour rate, fast mode at twice), rebuilds on the window and
// on each model, an unpriced model named, and each meter's rise.
func TestTokenomicsSumsAnAccountsTokensAtListPrices(t *testing.T) {
	now := time.Date(2026, 11, 30, 5, 34, 42, 0, time.UTC)
	recorder, clock := newTestTokenUsageRecorder("")
	record := func(ago time.Duration, account, model, session string, usage tokenUsage, ok bool) {
		clock.now = now.Add(-ago)
		key := ""
		if session != "" {
			key = tokenUsageSessionKey(accounts.ProviderClaude, "claude", session)
		}
		recorder.recordTurn("claude", account, model, "c", usage, ok,
			tokenUsageTurn{sessionKey: key, sessionModel: "fable", requestedModel: model})
	}
	// Input is normalized: uncached + read + write.
	record(2*time.Hour, "acct-a", "claude-fable-5-2", "s1", tokenUsage{InputTokens: 1000 + 2_000_000 + 600_000, CachedInputTokens: 2_000_000,
		CacheWriteInputTokens: 600_000, CacheWrite5mInputTokens: 100_000, CacheWrite1hInputTokens: 400_000, OutputTokens: 50_000, AnthropicShaped: true}, true)
	record(2*time.Hour, "acct-a", "claude-fable-5-2", "s2", tokenUsage{InputTokens: 10 + 1_000_000, CacheWriteInputTokens: 1_000_000,
		CacheWrite1hInputTokens: 1_000_000, OutputTokens: 1000, AnthropicShaped: true}, true)
	record(time.Hour, "acct-a", "claude-fable-5-2", "", tokenUsage{}, false)
	record(3*time.Hour, "acct-a", "claude-opus-5-5", "", tokenUsage{InputTokens: 100, OutputTokens: 10_000, AnthropicShaped: true, Fast: true}, true)
	record(time.Hour, "acct-a", "claude-fable-6", "", tokenUsage{OutputTokens: 7, AnthropicShaped: true}, true)
	record(30*time.Hour, "acct-a", "claude-opus-5-5", "", tokenUsage{InputTokens: 1_000_000, AnthropicShaped: true}, true)
	record(8*24*time.Hour, "acct-a", "claude-haiku-4-5", "", tokenUsage{InputTokens: 1_000_000, AnthropicShaped: true}, true)
	record(time.Hour, "acct-b", "claude-opus-5-5", "", tokenUsage{InputTokens: 5_000_000, AnthropicShaped: true}, true)
	clock.now = now

	h := burnHistory(t, now)
	roll := now.Add(3 * burnDay)
	acctA := accounts.Account{ID: "acct-a", Provider: accounts.ProviderClaude}
	seedSeries(h, acctA, now, 30*time.Hour, 0, func(ago time.Duration, _ time.Time) []accounts.UsageWindow {
		return claudeWeek(100*line(0.10, 1, 30*time.Hour)(ago), roll)
	})
	// The Fable meter stands still, and its readings stop from 12 hours ago
	// to 6 hours ago.
	fableAt := func(time.Duration, time.Time) []accounts.UsageWindow {
		return []accounts.UsageWindow{{Name: agentclaude.FableWindowName, UsedPercent: 50, LimitWindowSeconds: 7 * 24 * 3600, ResetAt: roll}}
	}
	seedSeries(h, acctA, now, 30*time.Hour, 12*time.Hour, fableAt)
	seedSeries(h, acctA, now, 6*time.Hour, 0, fableAt)
	ref := &AccountRef{}
	ref.SetUsageHistory(h)
	server := Server{TokenUsage: recorder, AccountRef: ref}
	rows := server.withTokenomics([]AccountUsageStatus{
		{AccountStatus: AccountStatus{ID: "acct-a", Provider: accounts.ProviderClaude}},
		{AccountStatus: AccountStatus{ID: "acct-b", Provider: accounts.ProviderClaude}},
	})
	body, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	block := specTokenomics(t, body)["acct-a"]

	day := block["24h"]
	if day.From != "2026-11-29T05:00:00Z" || day.To != "2026-11-30T05:34:42Z" {
		t.Errorf("24h spans %s to %s, want 2026-11-29T05:00:00Z to 2026-11-30T05:34:42Z", day.From, day.To)
	}
	if day.Requests != 5 || day.RequestsWithoutUsage != 1 {
		t.Errorf("24h requests = %d (%d without usage), want 5 (1)", day.Requests, day.RequestsWithoutUsage)
	}
	if want := specTokens(1110, 2_000_000, 100_000, 1_400_000, 100_000, 61_007, 0); !reflect.DeepEqual(day.Tokens, want) {
		t.Errorf("24h tokens = %v\nwant %v", day.Tokens, want)
	}
	// Fable 5.2: 1,010 uncached at $8, 2M read at $0.20, 100K 5-minute
	// writes at $10 and 1.5M 1-hour and unsplit writes at $16, 51K output
	// at $40. Opus 5.5 fast: 100 uncached at $8 and 10K output at $40.
	if want := specUSD(0.01, 0.40, 25.00, 2.44, 27.85); !reflect.DeepEqual(day.APIUSD, want) {
		t.Errorf("24h api_usd = %v\nwant %v", day.APIUSD, want)
	}
	if want := map[string]map[string]int64{"first": {"requests": 1, "write_tokens": 1_000_000}}; !reflect.DeepEqual(day.Rebuilds, want) {
		t.Errorf("24h rebuilds = %v, want %v", day.Rebuilds, want)
	}
	if !reflect.DeepEqual(day.UnpricedModels, []string{"claude-fable-6"}) {
		t.Errorf("24h unpriced_models = %v, want [claude-fable-6]", day.UnpricedModels)
	}
	var order []string
	for _, model := range day.ByModel {
		order = append(order, model.Model)
	}
	if want := []string{"claude-fable-5-2", "claude-fable-6", "claude-opus-5-5:fast"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("24h by_model = %v, want %v (most requests first)", order, want)
	}
	fable, unpriced, fast := day.ByModel[0], day.ByModel[1], day.ByModel[2]
	if fable.Requests != 3 || !reflect.DeepEqual(fable.APIUSD, specUSD(0.01, 0.40, 25.00, 2.04, 27.45)) ||
		!reflect.DeepEqual(fable.Rebuilds, map[string]map[string]int64{"first": {"requests": 1, "write_tokens": 1_000_000}}) {
		t.Errorf("Fable 5.2 entry = %+v", fable)
	}
	if unpriced.APIUSD != nil || !reflect.DeepEqual(unpriced.Tokens, specTokens(0, 0, 0, 0, 0, 7, 0)) {
		t.Errorf("unpriced entry = %+v, want its tokens and no api_usd", unpriced)
	}
	if !reflect.DeepEqual(fast.APIUSD, specUSD(0, 0, 0, 0.40, 0.40)) || fast.Rebuilds == nil || len(fast.Rebuilds) != 0 {
		t.Errorf("fast entry = %+v, want twice Opus 5.5's prices and an empty rebuilds", fast)
	}
	// The week rose 1 budget per week over the whole 24h34m42s. The Fable
	// meter stood still, and its 6 hours without readings are not covered.
	dayLength := (24*time.Hour + 34*time.Minute + 42*time.Second).Hours()
	if week, want := day.Meters["week"], dayLength/168; math.Abs(week["rise"]-want) > 0.001 || week["covered"] != 1 {
		t.Errorf("24h week = %v, want rise %.3f over all of it", week, want)
	}
	if fableMeter, want := day.Meters["fable"], (dayLength-6)/dayLength; fableMeter["rise"] != 0 || math.Abs(fableMeter["covered"]-want) > 0.001 {
		t.Errorf("24h fable = %v, want no rise and %.3f covered", fableMeter, want)
	}

	week := block["7d"]
	if week.From != "2026-11-23T05:00:00Z" || week.Requests != 6 {
		t.Errorf("7d from %s with %d requests, want 2026-11-23T05:00:00Z and 6 (the 8-day-old turn left out)", week.From, week.Requests)
	}
	if want := specUSD(4.01, 0.40, 25.00, 2.44, 31.85); !reflect.DeepEqual(week.APIUSD, want) {
		t.Errorf("7d api_usd = %v\nwant %v", week.APIUSD, want)
	}
	if covered, want := week.Meters["week"]["covered"], 30/(168+(34*time.Minute+42*time.Second).Hours()); math.Abs(covered-want) > 0.001 {
		t.Errorf("7d week covered %.3f, want %.3f: the series is 30 hours long", covered, want)
	}

	other := specTokenomics(t, body)["acct-b"]["24h"]
	if other.Requests != 1 || other.Tokens["uncached_input"] != 5_000_000 || other.Meters != nil {
		t.Errorf("acct-b 24h = %+v, want its own turn and no meters", other)
	}

	// With the usage history off the block, recomputed a minute on, has no
	// meters.
	clock.now = now.Add(time.Minute)
	historyOff, err := json.Marshal(Server{TokenUsage: recorder, AccountRef: &AccountRef{}}.withTokenomics(rows[:1]))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(historyOff), `"meters"`) || specTokenomics(t, historyOff)["acct-a"]["24h"].Requests != 5 {
		t.Errorf("with the history off: %s", historyOff)
	}
}

// Through the usage-status handler of a Codex daemon: every own row carries
// the block for a reader that asks for it; a Codex model is unpriced, so there is no api_usd; the week's
// rise across a roll counts only its increases; an account with no turns
// reads zero; the block is recomputed at most once a minute; and with the
// recorder off no row carries one.
func TestUsageStatusCarriesEachOwnAccountsTokenomics(t *testing.T) {
	readings := map[string][2]float64{"acct-a@example.com": {20, 300000}, "acct-b@example.com": {20, 300000}}
	d := newUnstartedCodexDaemon(t, readings)
	// An hour or so ahead, so the window's length is fixed and no reading
	// the handler takes lands inside it.
	now := time.Now().UTC().Truncate(time.Hour).Add(time.Hour + 34*time.Minute + 42*time.Second)
	h := burnHistory(t, now)
	d.server.AccountRef.SetUsageHistory(h)
	// The week rolls 12 hours ago: used falls from 0.88 to nothing and the
	// new week rises at the same pace, 1 budget per week.
	rolledAt := 12 * time.Hour
	oldRoll := now.Add(-rolledAt - 5*time.Minute)
	seedSeries(h, accounts.Account{ID: "acct-a@example.com", Provider: accounts.ProviderCodex}, now, 30*time.Hour, 0,
		codexRising(func(ago time.Duration) float64 {
			if ago > rolledAt {
				return line(0.80, 1, 30*time.Hour)(ago)
			}
			return line(0, 1, rolledAt)(ago)
		}, func(ago time.Duration) time.Time {
			if ago > rolledAt {
				return oldRoll
			}
			return oldRoll.Add(7 * burnDay)
		}))

	recorder, clock := newTestTokenUsageRecorder("")
	codexTurn := tokenUsage{InputTokens: 1000, CachedInputTokens: 600, OutputTokens: 50, ReasoningOutputTokens: 20}
	record := func(at time.Time) {
		clock.now = at
		recorder.recordTurn("codex", "acct-a@example.com", "gpt-6.2-sol", "c", codexTurn, true, tokenUsageTurn{})
	}
	record(now.Add(-time.Hour))
	record(now.Add(-time.Hour))
	record(now.Add(-3 * burnDay))
	clock.now = now
	d.server.TokenUsage = recorder

	plain := httptest.NewRecorder()
	d.server.handleUsageStatus(plain, loopbackRequest(http.MethodGet, "/_subrouter/usage-status", ""))
	if strings.Contains(plain.Body.String(), `"tokenomics"`) {
		t.Errorf("usage-status carries tokenomics that nobody asked for: %s", plain.Body.String())
	}
	read := func() map[string]map[string]specWindow {
		t.Helper()
		rec := httptest.NewRecorder()
		d.server.handleUsageStatus(rec, loopbackRequest(http.MethodGet, "/_subrouter/usage-status?detail=1", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("usage-status = %d: %s", rec.Code, rec.Body.String())
		}
		return specTokenomics(t, rec.Body.Bytes())
	}
	blocks := read()
	day := blocks["acct-a@example.com"]["24h"]
	if day.Requests != 2 || !reflect.DeepEqual(day.Tokens, specTokens(800, 1200, 0, 0, 0, 100, 40)) {
		t.Errorf("acct-a 24h = %d requests, tokens %v", day.Requests, day.Tokens)
	}
	if day.APIUSD != nil || !reflect.DeepEqual(day.UnpricedModels, []string{"gpt-6.2-sol"}) {
		t.Errorf("acct-a 24h api_usd %v, unpriced %v; want none priced and gpt-6.2-sol named", day.APIUSD, day.UnpricedModels)
	}
	if len(day.ByModel) != 1 || day.ByModel[0].APIUSD != nil || len(day.Rebuilds) != 0 {
		t.Errorf("acct-a 24h by_model %+v rebuilds %v; want one unpriced model and no rebuilds", day.ByModel, day.Rebuilds)
	}
	// 180 ten-minute stretches over 30 hours; the one across the roll adds
	// nothing, and every one counts as covered.
	length := 24*time.Hour + 34*time.Minute + 42*time.Second
	if week, want := day.Meters["week"], (length-10*time.Minute).Hours()/168; math.Abs(week["rise"]-want) > 0.001 || week["covered"] != 1 {
		t.Errorf("acct-a 24h week = %v, want rise %.3f and all of it covered", week, want)
	}
	seven := blocks["acct-a@example.com"]["7d"]
	if seven.Requests != 3 {
		t.Errorf("acct-a 7d requests = %d, want 3", seven.Requests)
	}
	sevenLength := 7*burnDay + 34*time.Minute + 42*time.Second
	if week, rise, covered := seven.Meters["week"], (30*time.Hour-10*time.Minute).Hours()/168, 30/sevenLength.Hours(); math.Abs(week["rise"]-rise) > 0.001 || math.Abs(week["covered"]-covered) > 0.001 {
		t.Errorf("acct-a 7d week = %v, want rise %.3f and %.3f covered", week, rise, covered)
	}
	idle := blocks["acct-b@example.com"]["24h"]
	if idle.Requests != 0 || !reflect.DeepEqual(idle.Tokens, specTokens(0, 0, 0, 0, 0, 0, 0)) || idle.Rebuilds == nil ||
		idle.UnpricedModels == nil || idle.ByModel == nil || idle.Meters != nil {
		t.Errorf("acct-b 24h = %+v, want zeros, empty lists and no meters", idle)
	}

	// Within the minute a new turn is not shown yet; after it, it is.
	record(now)
	clock.now = now.Add(30 * time.Second)
	if again := read()["acct-a@example.com"]["24h"]; again.Requests != 2 || again.To != day.To {
		t.Errorf("30 s later: %d requests to %s, want the block computed before (2 to %s)", again.Requests, again.To, day.To)
	}
	clock.now = now.Add(61 * time.Second)
	if later := read()["acct-a@example.com"]["24h"]; later.Requests != 3 {
		t.Errorf("61 s later: %d requests, want 3", later.Requests)
	}

	off := newUnstartedCodexDaemon(t, readings)
	rec := httptest.NewRecorder()
	off.server.handleUsageStatus(rec, loopbackRequest(http.MethodGet, "/_subrouter/usage-status?detail=1", ""))
	if strings.Contains(rec.Body.String(), `"tokenomics"`) {
		t.Fatalf("with the recorder off usage-status carries tokenomics: %s", rec.Body.String())
	}
}

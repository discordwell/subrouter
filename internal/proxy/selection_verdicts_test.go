package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// When no account can take a turn, the log names each and why, and until when (PATCHES §131). An address and a token do not get there.
func TestAccountSelectionFailedNamesEachAccountAndItsVerdict(t *testing.T) {
	now := time.Now()
	week, fiveHours, marked := now.Add(72*time.Hour).Truncate(time.Second), now.Add(3*time.Hour).Truncate(time.Second), now.Add(40*time.Minute).Truncate(time.Second)
	const address = "owner@example.com"
	var pool []accounts.Account
	var scores []selectacct.Score
	for id, windows := range map[string][]accounts.UsageWindow{
		"weekly": {fiveHour(10, fiveHours), sevenDay(100, week)},
		"short":  {fiveHour(100, fiveHours), sevenDay(30, week)},
		"marked": {fiveHour(10, fiveHours), sevenDay(30, week)},
		address:  {fiveHour(10, fiveHours), sevenDay(100, week)},
		"kept":   {fiveHour(10, fiveHours), sevenDay(95, week)},
	} {
		pool = append(pool, accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id})
		scores = append(scores, scoreFromUsageWindows(accounts.ProviderClaude, id, windows))
	}
	ref, logs := selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)), &syncBuffer{}
	ref.MarkExhaustedUntil(accounts.ProviderClaude, "marked", "", marked)
	handler := Server{
		Sessions: newSessionStore(t), Accounts: pool, SchedulerRef: ref, MaxBodyBytes: 1 << 20, Logger: slogJSON(logs), AccountReserves: keeping(map[string]float64{"kept": 0.10}),
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Error("a turn went to an account that is spent")
			return nil, http.ErrAbortHandler
		}),
	}.Handler()
	r, w := requestFromHere(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`)), httptest.NewRecorder()
	r.Header = http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"chat"}}
	if handler.ServeHTTP(w, r); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("answered %d %s", w.Code, w.Body)
	}
	_, line, _ := strings.Cut(logs.String(), `"msg":"account selection failed"`)
	line, _, _ = strings.Cut(line, "\n")
	until := func(when time.Time) string { return " until " + when.UTC().Format(time.RFC3339) }
	for _, want := range []string{"weekly: spent: its week" + until(week), "short: spent: its 5h window" + until(fiveHours), "marked: marked unusable" + until(marked),
		accountLabel(address) + ": spent: its week" + until(week), "kept: inside its owner's holdout"} {
		if !strings.Contains(line, want) {
			t.Errorf("the line lacks %q: %s", want, line)
		}
	}
	if strings.Contains(line, "example.com") || strings.Contains(line, "tok-") {
		t.Errorf("an address or a token is in it: %s", line)
	}
}

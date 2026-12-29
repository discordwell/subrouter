package proxy

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// PATCHES §131. "account selection failed" names every account it considered
// and why each could not take the turn: its id, or a stand-in for an id that
// is an email address, and the verdict. No address reaches the line.
func TestAccountSelectionFailedNamesEachAccountAndItsVerdict(t *testing.T) {
	now := time.Now()
	week := now.Add(72 * time.Hour).Truncate(time.Second)
	fiveHours := now.Add(3 * time.Hour).Truncate(time.Second)
	marked := now.Add(40 * time.Minute).Truncate(time.Second)
	email := "owner@example.com"
	pool := []struct {
		id      string
		windows []accounts.UsageWindow
	}{
		{"weekly", []accounts.UsageWindow{fiveHour(10, now.Add(time.Hour)), sevenDay(100, week)}},
		{"short", []accounts.UsageWindow{fiveHour(100, fiveHours), sevenDay(30, week)}},
		{"marked", []accounts.UsageWindow{fiveHour(10, now.Add(time.Hour)), sevenDay(30, week)}},
		{email, []accounts.UsageWindow{fiveHour(10, now.Add(time.Hour)), sevenDay(100, week)}},
		{"kept", []accounts.UsageWindow{fiveHour(10, now.Add(time.Hour)), sevenDay(95, week)}},
	}
	var list []accounts.Account
	var scores []selectacct.Score
	for _, entry := range pool {
		list = append(list, accounts.Account{ID: entry.id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + entry.id})
		scores = append(scores, scoreFromUsageWindows(accounts.ProviderClaude, entry.id, entry.windows))
	}
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
	ref.MarkExhaustedUntil(accounts.ProviderClaude, "marked", "", marked)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a spent pool reached upstream")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(upstream.Close)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	handler := Server{
		Sessions:       store,
		ClaudeUpstream: mustParseURL(t, upstream.URL),
		Accounts:       list,
		SchedulerRef:   ref,
		MaxBodyBytes:   1 << 20,
		Logger:         slog.New(slog.NewTextHandler(&logs, nil)),

		AccountReserves: keeping(map[string]float64{"kept": 0.10}),
	}.Handler()
	req := requestFromHere(http.MethodPost, "http://subrouter.local/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", "session-verdicts")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want the spent pool's 503; body=%s", response.Code, response.Body.String())
	}
	var line string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, `msg="account selection failed"`) {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no account selection failed line; logs:\n%s", logs.String())
	}
	for _, want := range []string{
		"weekly: spent: its week until " + week.UTC().Format(time.RFC3339),
		"short: spent: its 5h window until " + fiveHours.UTC().Format(time.RFC3339),
		"marked: marked unusable until " + marked.UTC().Format(time.RFC3339),
		accountLabel(email) + ": spent: its week until ",
		"kept: inside its owner's holdout",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the line lacks %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "example.com") || strings.Contains(line, "tok-") {
		t.Errorf("an address or a token reached the line:\n%s", line)
	}
}

package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A chat used up its account's five hours, the window rolled, and nobody has
// read the account since. The account still counted as spent, so the chat's next
// turn moved it to another one, where its cache had to be built again.
func TestAWarmChatStaysOnceItsFiveHourWindowHasRolled(t *testing.T) {
	served := make(chan string, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/messages" { // and not somebody whom another test has left behind
			served <- bearerToken(r.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer provider.Close()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("claude", "s1", "a", ""); err != nil {
		t.Fatal(err)
	}
	rolls := time.Now().Add(1500 * time.Millisecond)
	account := func(id string) accounts.Account {
		return accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id}
	}
	read := func(id string, five float64, resets time.Time) selectacct.Score {
		score := scoreFromUsageWindows(accounts.ProviderClaude, id, []accounts.UsageWindow{fiveHour(five, resets), sevenDay(40, time.Now().Add(72*time.Hour))})
		score.Provider, score.Fresh = accounts.ProviderClaude, true
		return score
	}
	daemon := httptest.NewServer(Server{
		ClaudeUpstream: mustURL(t, provider.URL),
		Accounts:       []accounts.Account{account("a"), account("b")},
		Sessions:       store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			read("a", 100, rolls), read("b", 10, time.Now().Add(4*time.Hour)),
		})),
		MaxBodyBytes: 1 << 20,
	}.Handler())
	defer daemon.Close()

	time.Sleep(time.Until(rolls) + 100*time.Millisecond)
	request, err := http.NewRequest(http.MethodPost, daemon.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5-6","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Claude-Code-Session-Id", "s1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if got := <-served; got != "tok-a" {
		t.Fatalf("the chat went to %s, and its cache is on tok-a", got)
	}
}

// Codex says beside its windows that the limit is reached, and not until when.
// That flag held an account as spent after the window that had filled it rolled:
// its chat moved away, and new ones went to accounts with next to nothing left.
func TestACodexAccountIsBackOnceTheWindowThatFilledItHasRolled(t *testing.T) {
	const fiveHours, week, month = 18000, 604800, 2592000
	const rolls = "ROLLS" // two to three seconds after its case starts
	later := time.Now().Add(72 * time.Hour)
	unix := func(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }
	window := func(used string, length int, resets string) string {
		return fmt.Sprintf(`{"used_percent":%s,"limit_window_seconds":%d,"reset_at":%s}`, used, length, resets)
	}
	reached := func(primary, secondary string) string {
		return fmt.Sprintf(`{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":%s,"secondary_window":%s}}`, primary, secondary)
	}
	for name, tc := range map[string]struct{ usage, after string }{
		"its five hours":                 {reached(window("100", fiveHours, rolls), window("47", week, unix(later))), "tok-a"},
		"its only window, of 30 days":    {reached(window("100", month, rolls), "null"), "tok-a"},
		"its week too":                   {reached(window("100", fiveHours, rolls), window("100", week, unix(later))), "tok-b"},
		"no window that is full":         {reached(window("60", fiveHours, rolls), window("47", week, unix(later))), "tok-b"},
		"perhaps a week nobody can read": {reached(window("100", fiveHours, rolls), window("null", week, unix(later))), "tok-b"},
		"not the window that had ended":  {reached(window("100", fiveHours, unix(time.Now().Add(-time.Minute))), window("47", week, unix(later))), "tok-b"},
		"a spending cap":                 {`{"rate_limit":null,"spend_control":{"reached":true,"individual_limit":{"used_percent":100,"reset_at":ROLLS}}}`, "tok-b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rolled := time.Unix(time.Now().Unix()+3, 0)
			client := &http.Client{Transport: spendControlRoundTripper(strings.ReplaceAll(tc.usage, rolls, unix(rolled)))}
			read, err := accounts.FetchCodexUsageDetails(context.Background(), client, accounts.Account{AuthMode: accounts.AuthModeOAuth, Token: "t"})
			if err != nil {
				t.Fatal(err)
			}
			score := func(id string, windows []accounts.UsageWindow) selectacct.Score {
				score := scoreFromUsageWindows(accounts.ProviderCodex, id, windows)
				score.Fresh = true
				return score
			}
			ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
			ref.Set(selectacct.NewScheduler([]selectacct.Score{score("a", read.Windows), score("b", []accounts.UsageWindow{fiveHour(97, later), sevenDay(47, later)})}))
			var served string
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				served = bearerToken(r.Header.Get("Authorization"))
				_, _ = io.WriteString(w, `{}`)
			}))
			defer provider.Close()
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Put("codex", "warm", "a", ""); err != nil {
				t.Fatal(err)
			}
			account := func(id string) accounts.Account {
				return accounts.Account{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id}
			}
			daemon := Server{Upstream: mustURL(t, provider.URL), Accounts: []accounts.Account{account("a"), account("b")},
				Sessions: store, SchedulerRef: ref, MaxBodyBytes: 1 << 20}.Handler()
			turn := func(chat, want string) {
				t.Helper()
				request := requestFromHere(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.6-codex","input":[]}`))
				request.Header.Set("session_id", chat)
				served = ""
				daemon.ServeHTTP(httptest.NewRecorder(), request)
				if served != want {
					t.Errorf("the turn of chat %q went to %q, want %q", chat, served, want)
				}
			}
			turn("new before the roll", "tok-b")
			time.Sleep(time.Until(rolled) + 100*time.Millisecond)
			turn("warm", tc.after)
			turn("new after the roll", tc.after)
		})
	}
}

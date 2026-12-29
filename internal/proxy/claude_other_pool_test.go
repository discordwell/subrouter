package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

// Anthropic serves Haiku on a week that is spent for the large models. Until 2026-12-28 the budget read such a week as
// nothing left for Haiku too, so Haiku went by the names of the accounts, a paid key came first, and a daemon called a box
// that would have served it full.
func TestHaikuOnSpentWeeksGoesWhereItsFiveHoursHaveRoom(t *testing.T) {
	now := time.Now()
	spent := func(five, week float64) string { return e2eUsage(now, five, 3*time.Hour, week, 60*time.Hour) }
	box := newE2EBox(t, map[string]string{"theirs": spent(5, 100)})
	for want, own := range map[string]map[string]string{
		"b":      {"a-full": spent(97, 100), "b": spent(5, 100)},
		"theirs": {"a-full": spent(97, 100)},
		"c":      {"a": spent(5, 100), "c": spent(5, 60)}, // the one with a week
	} {
		laptop := newE2ELaptop(t, own, named("box", box.newPool()))
		laptop.server.Accounts = append(laptop.server.Accounts, accounts.Account{ID: "a-key", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "tok-a-key"})
		e2ePrime(t, laptop.server.firstPeer())
		got, err := e2eDoBody(t.Context(), newProxyTestServer(t, laptop.server.Handler()).URL, "for "+want, `{"model":"claude-haiku-5","messages":[{"role":"user","content":"hi"}]}`, nil)
		if err != nil || got.ServedBy != want {
			t.Errorf("it was served by %+v %v, want %s", got, err, want)
		}
	}
}

// So a large model that is refused for the week says nothing of Haiku, and a Haiku that is refused holds the account back
// from all (PATCHES §130). Whoever is held back is told so, and Anthropic is not asked.
func TestARefusalForTheWeekSaysNothingOfHaiku(t *testing.T) {
	server, _, _ := opusPoolServer(t, 1, 1)
	server.Accounts = server.Accounts[:1]
	server.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{scoreFromUsageWindows(accounts.ProviderClaude, "one@example.com", []accounts.UsageWindow{sevenDay(60, time.Now().Add(72*time.Hour))})}))
	refuses, asked := false, 0
	server.Transport = bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
		if asked++; !refuses {
			return paidAnswer(200, "application/json", []byte(`{"type":"message"}`)), nil
		}
		refusal := opusRejected429()
		refusal.Header.Set("Anthropic-Ratelimit-Unified-7d-Status", "rejected")
		refusal.Header.Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10))
		return refusal, nil
	})
	const haiku = "claude-haiku-5"
	for n, turn := range []struct {
		model         string
		refuses       bool
		status, asked int
	}{{models.Opus, true, 429, 1}, {models.Sonnet, false, 503, 0}, {haiku, false, 200, 1}, {models.Opus, false, 503, 0}, {haiku, true, 429, 1}, {haiku, false, 503, 0}} {
		refuses, asked = turn.refuses, 0
		client := httptest.NewRecorder()
		server.Handler().ServeHTTP(client, opusHandlerRequest(t, "s", `{"model":"`+turn.model+`","messages":[]}`))
		if client.Code != turn.status || asked != turn.asked {
			t.Errorf("turn %d, of %s: %d, and Anthropic was asked %d times, want %d and %d: %s", n, turn.model, client.Code, asked, turn.status, turn.asked, client.Body)
		}
	}
}

// What an answer says of its account counts for the next chat, and not only once somebody reads the usage page: a chat that
// begins goes past the account whose five hours the last answer used up. Haiku's answer is none for the large models. It
// calls a spent week 99% used (measured), and an Opus turn that believed it would run into a refusal.
func TestWhatAnAnswerSaysCountsForTheNextChat(t *testing.T) {
	const haiku = "claude-haiku-5"
	for _, row := range []struct {
		first     string
		week      float64 // what is used of it on each account
		says      limits
		next      string
		status    int
		wantAsked string
	}{
		{models.Opus, 20, "5h 20, 7d 20", models.Opus, 200, "one one"}, // whose week is lost first
		{models.Opus, 20, "5h 100, 7d 20", models.Opus, 200, "one two"},
		{haiku, 100, "5h 10, 7d 99", models.Opus, 503, "one"},
	} {
		server, _, _ := opusPoolServer(t, 1, 1)
		var scores []selectacct.Score
		for i := range server.Accounts {
			server.Accounts[i].CredentialVersion = "v1"
			scores = append(scores, scoreFromUsageWindows(accounts.ProviderClaude, server.Accounts[i].ID, []accounts.UsageWindow{fiveHour(10, time.Now().Add(time.Hour)), sevenDay(row.week, time.Now().Add([]time.Duration{20, 160}[i]*time.Hour))}))
		}
		server.AccountRef = &AccountRef{accounts: server.Accounts, store: accounts.CodexStore{Dir: t.TempDir()}}
		server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil }
		server.SchedulerRef.Set(selectacct.NewScheduler(scores))
		var asked []string
		server.Transport = bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			asked = append(asked, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-"))
			answer := paidAnswer(200, "application/json", []byte(`{"type":"message"}`))
			for name, value := range row.says.headers() {
				answer.Header[name] = []string{strings.Replace(value[0], "rejected", "allowed_warning", 1)}
			}
			return answer, nil
		})
		var client *httptest.ResponseRecorder
		for chat, model := range []string{row.first, row.next} {
			client = httptest.NewRecorder()
			server.Handler().ServeHTTP(client, opusHandlerRequest(t, strconv.Itoa(chat), `{"model":"`+model+`","messages":[]}`))
		}
		if got := strings.Join(asked, " "); client.Code != row.status || got != row.wantAsked {
			t.Errorf("%s and then %s, after an answer that says %s: %d from %q, want %d from %q: %s", row.first, row.next, row.says, client.Code, got, row.status, row.wantAsked, client.Body)
		}
	}
}

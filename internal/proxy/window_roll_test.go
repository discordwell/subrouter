package proxy

import (
	"io"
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

// A chat used up its account's five hours, the window rolled, and nobody has
// read the account since. The account still counted as spent, so the chat's next
// turn moved it to another one, where its cache had to be built again.
func TestAWarmChatStaysOnceItsFiveHourWindowHasRolled(t *testing.T) {
	served := make(chan string, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		served <- bearerToken(r.Header.Get("Authorization"))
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

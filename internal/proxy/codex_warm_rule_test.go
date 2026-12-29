package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// hotCodexFixture is a chat s1 on a Codex account "hot", and another account
// "cool" that has room.
func hotCodexFixture(t *testing.T, hot selectacct.Score) (Server, *ActiveSessions, *session.Store) {
	t.Helper()
	store := newSessionStore(t)
	if _, err := store.Put("codex", "s1", "hot", ""); err != nil {
		t.Fatal(err)
	}
	active := NewActiveSessions()
	hot.AccountID, hot.Provider, hot.Fresh = "hot", accounts.ProviderCodex, true
	scores := []selectacct.Score{hot, {
		AccountID: "cool", Provider: accounts.ProviderCodex, Fresh: true,
		Headroom: 0.9, ShortHeadroom: 0.9, WeeklyHeadroom: 0.9, WeeklyRemaining: 0.9,
		WeeklyResetAt: time.Now().Add(100 * time.Hour),
	}}
	server := Server{
		Accounts: []accounts.Account{
			{ID: "hot", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "hot-token"},
			{ID: "cool", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "cool-token"},
		},
		Sessions:       store,
		ActiveSessions: active,
		Scheduler:      selectacct.NewScheduler(scores),
		MaxBodyBytes:   1024,
	}
	readAs(t, &server, scores)
	return server, active, store
}

// burnRefusedCodexScore is 76% of the week left with the 5h window burning
// too fast: usableForNewSession refuses it on the RATE while nothing is spent.
func burnRefusedCodexScore() selectacct.Score {
	return selectacct.Score{
		Headroom: 0.76, ShortHeadroom: 0.20,
		ShortWindowSeconds: 5 * 60 * 60, ShortResetAfterSeconds: 4 * 60 * 60,
		WeeklyHeadroom: 0.76, WeeklyRemaining: 0.76, WeeklyResetAt: time.Now().Add(80 * time.Hour),
	}
}

func codexResponsesRequest() *http.Request {
	return httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`))
}

func markCodexIdle(active *ActiveSessions, sessionID string, idle time.Duration) {
	active.lastSeen[session.ScopedSessionKey("codex", sessionID)] = time.Now().Add(-idle)
}

func assertCodexSessionMovesToCool(t *testing.T, server Server, store *session.Store, why string) {
	t.Helper()
	account, _, _, err := server.accountForSessionProvider(accounts.ProviderCodex, "codex", "s1", codexResponsesRequest())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := store.Get("codex", "s1"); account.ID != "cool" || got.AccountID != "cool" {
		t.Fatalf("%s: account = %q, pin = %q, want cool", why, account.ID, got.AccountID)
	}
}

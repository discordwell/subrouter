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

// Owner rule P9 for Codex: a session idle past warmSessionIdleTTL has no cache
// left to protect, so its next turn is a FULL re-rank across every pool --
// the one ranking, exactly as for Claude. Codex's old cold rule kept such a
// session on ANY account that
// still passed the new-session floor, so a cold Codex conversation never met
// a better local account, nor a peer account, unless its own had gone below
// the floor. A delegated Codex session whose peer hold lapsed lands on the
// same row (its next turn is decided by the local sticky path), so these
// cover it too.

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

func codexResponsesRequest() *http.Request {
	return httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`))
}

func markCodexIdle(active *ActiveSessions, sessionID string, idle time.Duration) {
	active.lastSeen[session.ScopedSessionKey("codex", sessionID)] = time.Now().Add(-idle)
}

// healthyButOutrankedCodexScore passes every eligibility gate -- a cold
// session under the old row stayed on it -- but ranks below the fixture's
// "cool" (less of the week left, and further from its roll) and below
// healthyPeer (which rolls in 30h with the whole week left).
func healthyButOutrankedCodexScore() selectacct.Score {
	return selectacct.Score{
		Headroom: 0.5, ShortHeadroom: 0.9,
		WeeklyHeadroom: 0.5, WeeklyRemaining: 0.5, WeeklyResetAt: time.Now().Add(150 * time.Hour),
	}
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

func TestColdCodexSessionOnAHealthyAccountReRanksOntoABetterLocalOne(t *testing.T) {
	server, active, store := hotCodexFixture(t, healthyButOutrankedCodexScore())
	markCodexIdle(active, "s1", warmSessionIdleTTL+time.Minute)
	assertCodexSessionMovesToCool(t, server, store, "cold, own account healthy but outranked")
}

func TestColdCodexSessionOnTheBestLocalAccountIsRankedAgainstThePeers(t *testing.T) {
	// Only "hot" locally (cool dropped), so the local ranking alone keeps the
	// session; the peer's healthier account must still win the cold turn.
	server, active, _ := hotCodexFixture(t, healthyButOutrankedCodexScore())
	server.AccountRef.accounts = server.AccountRef.accounts[:1]
	markCodexIdle(active, "s1", 2*time.Hour)
	account, offered := offeredToHealthyPeer(t, server, accounts.ProviderCodex, "codex", "s1", codexResponsesRequest())
	if !offered {
		t.Fatalf("a cold Codex session stayed on %q without being ranked against the peer's better account", account.ID)
	}
}

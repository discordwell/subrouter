package proxy

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A keyless Codex request (no recognised session header, no id in the body)
// gets a per-client `fallback:<hash>` key, and Codex collapses every one of
// them into the single codex:fallback pin -- it is what keeps the identity
// calls (wham, plugins) on one account. That bucket is not a conversation: one
// client's keyless turn says nothing about another client's cache. So it is
// never warm; it keeps the pre-merge cold Codex rule (a turn in flight keeps the
// account, otherwise the account must still take a new session, and a
// below-floor account is always offered to the peer comparator).
//
// Claude does not collapse its fallback keys: each is one client's session and
// the warm rule applies to it exactly as before.

func TestClaudeFallbackKeyIsItsOwnSessionAndStaysWarm(t *testing.T) {
	server, store, _, _ := coldClaudeSideFixture(t, nil)
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	const warmKey, coldKey = "fallback:cccccccccccccccccccccccc", "fallback:dddddddddddddddddddddddd"
	for _, key := range []string{warmKey, coldKey} {
		if _, err := store.Put("claude", key, "hot", ""); err != nil {
			t.Fatal(err)
		}
	}
	markIdle(server.ActiveSessions, warmKey, 5*time.Minute)

	// The warm client keeps its burn-refused account and is not offered to
	// the peer: the warm rule, unchanged.
	account, _, offered := offeredToHealthyPeer(t, server, accounts.ProviderClaude, "claude", warmKey, claudeMessagesRequest())
	if account.ID != "hot" {
		t.Fatalf("warm Claude fallback key: account = %q, want hot", account.ID)
	}
	if offered {
		t.Fatal("warm Claude fallback key was offered to the peer")
	}

	// A different Claude client's fallback key is its own session: the first
	// client's turn does not warm it, so, idle past the bound, it re-ranks.
	account, _, _, _, err := server.accountForSessionProvider(accounts.ProviderClaude, "claude", coldKey, claudeMessagesRequest())
	if err != nil {
		t.Fatal(err)
	}
	if account.ID != "cool" {
		t.Fatalf("cold Claude fallback key: account = %q, want cool (Claude fallback keys are per client)", account.ID)
	}
}

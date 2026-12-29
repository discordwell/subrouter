package proxy

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// The other half of P8. ErrCredentialUnchecked keeps an account through a
// read nobody answered; it must never keep one whose login is gone, or whose
// file the system refuses on every read. Every classifier decides partly by
// text ("has no access token", "401"), so each could be taught to wave a real
// absence through as unchecked, and no test of an unanswered read would notice.

// deadCredentials are the answers of account a's own store that are a verdict.
// Logins that the provider refuses are stories: no-login-is-left and
// a-login-is-barred-and-can-be-renewed.
var deadCredentials = map[string]func(t *testing.T, ref *AccountRef){
	// On a Mac the store asks the keychain next, which has no item either.
	"no credentials file": func(t *testing.T, ref *AccountRef) {
		agentclaude.KeychainWithNoItemsForTest(t)
		if err := os.Remove(filepath.Join(ref.claudeStore.ClaudeConfigDir("a"), ".credentials.json")); err != nil {
			t.Fatal(err)
		}
	},
	"no access token in it": func(t *testing.T, ref *AccountRef) {
		body := fmt.Sprintf(`{"claudeAiOauth":{"refreshToken":"ref-a","expiresAt":%d,"subscriptionType":"max"}}`, time.Now().Add(time.Hour).UnixMilli())
		if err := os.WriteFile(filepath.Join(ref.claudeStore.ClaudeConfigDir("a"), ".credentials.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	},
	// §28: a file of root on the box. Such a store was once taken for one that
	// is only slow, and every turn on it answered 502.
	"a file that cannot be read": func(t *testing.T, ref *AccountRef) { makeCredentialRefused(t, ref, "a") },
}

// A dead credential is a forced switch, through both doors a warm session's
// account is judged at: the sweep of stale scores, and the turn's own refresh
// of the pinned account. The session moves once, to b, and stays there; new
// sessions go to b; a is out.
//
// The proxy knows such a login by the words "has no access token" of
// internal/agents/claude. Only here does a chat stay behind with a 503 when
// either side changes them (2026-12-29).
func TestAGenuinelyDeadCredentialStillMovesItsSessionsOnce(t *testing.T) {
	for name, arrange := range deadCredentials {
		for _, stale := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, scores stale: %v", name, stale), func(t *testing.T) {
				rig := newPlacementRig(t, []string{"a", "b"}, claudeScore("a", 0.9, 0.9), claudeScore("b", 0.3, 0.9))
				arrange(t, rig.ref)
				rig.pin(t, "s1", "a")
				rig.active.Begin("claude", "s1")() // its last turn ended just now: warm
				if stale {
					rig.server.SchedulerRef.SetUpdatedAt(time.Now().Add(-2 * rig.server.UsageScoreTTL))
					rig.server.startBackgroundScoreRefresh = runScoreRefreshInline
				}
				for _, id := range []string{"s1", "s1", "new"} {
					rig.wantServed(t, rig.turn(t, id), id, "b")
				}
				if slices.Contains(*rig.served, "tok-a") {
					t.Fatalf("upstream saw %v, want every turn on b", *rig.served)
				}
				if scheduler := rig.server.scheduler(); !scheduler.Evicted(accounts.ProviderClaude, "a") && !scheduler.Exhausted(accounts.ProviderClaude, "a") {
					t.Fatal("a dead credential left the account routable")
				}
			})
		}
	}
}

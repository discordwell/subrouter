package proxy

import (
	"maps"
	"path/filepath"
	"testing"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// One email at two providers is two accounts: a Claude chat must not count on the Codex account
// of the same name. Pi's chats are Codex's.
func TestSchedulerSessionCountsScopesProvidersAndKeepsPiInCodex(t *testing.T) {
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	active := NewActiveSessions()
	for _, item := range []struct {
		agent, account string
		runs           bool
	}{
		{"codex", "same@example.com", true},
		{"pi", "same@example.com", false},
		{"claude", "same@example.com", true},
		{"qwen-anthropic", "team", false},
	} {
		if _, err := store.Put(item.agent, item.agent+"-1", item.account, ""); err != nil {
			t.Fatal(err)
		}
		if item.runs {
			defer active.Begin(item.agent, item.agent+"-1")()
		}
	}
	codex, claude := selectacct.ScoreKey(account.ProviderCodex, "same@example.com"), selectacct.ScoreKey(account.ProviderClaude, "same@example.com")
	if got, want := SchedulerSessionCounts(store), (map[string]int{codex: 2, claude: 1, selectacct.ScoreKey(account.ProviderQwenToken, "team"): 1}); !maps.Equal(got, want) {
		t.Errorf("all sessions: %v, want %v", got, want)
	}
	if got, want := SchedulerActiveSessionCounts(store, active), (map[string]int{codex: 1, claude: 1}); !maps.Equal(got, want) {
		t.Errorf("running sessions: %v, want %v", got, want)
	}
}

package proxy

import (
	"path/filepath"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

// Nothing else says of a Kimi or a Grok login whether it is in use.
func TestUsageStatusAddsAssignedSessionCounts(t *testing.T) {
	for _, test := range []struct {
		agent  string
		status AccountStatus
		active [2]bool // without a session, and with one
	}{
		{"qwen-token", AccountStatus{ID: "qwen-token:large-plan", Provider: accounts.ProviderQwenToken}, [2]bool{true, true}},
		{"kimi", AccountStatus{ID: "kimi:work", Provider: accounts.ProviderKimi}, [2]bool{false, true}},
		{"grok", AccountStatus{ID: "grok-subscription", Provider: accounts.ProviderGrok, AuthMode: accounts.AuthModeOAuth}, [2]bool{false, true}},
	} {
		store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
		if err != nil {
			t.Fatal(err)
		}
		for sessions, active := range test.active {
			if sessions == 1 {
				if _, err := store.Put(test.agent, "session", test.status.ID, ""); err != nil {
					t.Fatal(err)
				}
			}
			row := Server{Sessions: store}.withSessionCounts([]AccountUsageStatus{{AccountStatus: test.status, Active: true}})[0]
			if !row.SessionsKnown || row.AssignedSessions != sessions || row.Active != active {
				t.Errorf("%s with %d sessions: %d counted, active %v, want %v", test.agent, sessions, row.AssignedSessions, row.Active, active)
			}
		}
	}
}

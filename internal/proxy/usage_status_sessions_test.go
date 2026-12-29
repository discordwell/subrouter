package proxy

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// Upstream's page says of each account since when it has chats, when one last ran and how many run now, and whether its whole week is
// spent, by which window. Scripts of theirs read it.
func TestTheUsagePageSaysWhenAnAccountHadItsChats(t *testing.T) {
	server, _, _, _ := e2eMeasuredServer(t, map[string]string{"work": usageRolling(20, 50*time.Hour), "spent": usageRolling(100, 50*time.Hour)})
	now := time.Now().UTC().Truncate(time.Second)
	path, chats := filepath.Join(t.TempDir(), "sessions.json"), ""
	for i, ago := range []time.Duration{time.Minute, 2 * time.Hour, 72 * time.Hour} {
		at := now.Add(-ago)
		chats += fmt.Sprintf(`,"claude:%d":{"agent_type":"claude","session_id":"%d","account_id":"work","created_at":%q,"updated_at":%q}`, i, i, at.Add(-time.Hour).Format(time.RFC3339), at.Format(time.RFC3339))
	}
	if err := os.WriteFile(path, []byte("{"+chats[1:]+"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	if server.Sessions, err = session.NewStore(path); err != nil {
		t.Fatal(err)
	}
	defer server.ActiveSessions.Begin("claude", "0")()
	e2eMeasure(t, server)
	rows := usageRows(t, server)
	said := func(account string) string {
		row := rows[account]
		return fmt.Sprintf("%s run, %s of today, from %s to %s, spent %s by %s", row["active_sessions"], row["recent_sessions"], row["first_session_at"], row["last_session_at"], row["weekly_cooked"], row["weekly_cooked_window"])
	}
	if got, want := said("work"), fmt.Sprintf(`1 run, 2 of today, from %q to %q, spent  by `, now.Add(-73*time.Hour).Format(time.RFC3339), now.Add(-time.Minute).Format(time.RFC3339)); got != want {
		t.Errorf("work: %s, want %s", got, want)
	}
	if got, want := said("spent"), ` run,  of today, from  to , spent true by "7d"`; got != want {
		t.Errorf("spent: %s, want %s", got, want)
	}
}

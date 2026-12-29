package proxy

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/session"
)

func markIdle(active *ActiveSessions, sessionID string, idle time.Duration) {
	active.lastSeen[session.ScopedSessionKey("claude", sessionID)] = time.Now().Add(-idle)
}

// A chat that nobody has used for an hour has no cache left (owner rule P9), so its next turn goes where a new chat would: to b,
// whose week is lost first, though a has more left. One with a turn under way keeps its account.
func TestAColdChatGoesWhereANewOneWouldAndABusyOneStays(t *testing.T) {
	for name, c := range map[string]struct {
		on, want string
		busy     bool
	}{
		"cold, and another loses its week first":     {on: "a", want: "b"},
		"cold, on the account that loses it first":   {on: "b", want: "b"},
		"busy, though another loses its week sooner": {on: "a", want: "a", busy: true},
	} {
		t.Run(name, func(t *testing.T) {
			server, store, _, _ := e2eMeasuredServer(t, twoWeeks(time.Now()))
			server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
			e2eMeasure(t, server)
			if _, err := store.Put("claude", "chat", c.on, ""); err != nil {
				t.Fatal(err)
			}
			if c.busy {
				defer server.ActiveSessions.Begin("claude", "chat")()
			}
			if got := e2eTurn(t, server.Handler(), "chat", nil); got.ServedBy != c.want {
				t.Errorf("a chat on %s went on on %q, want %s", c.on, got.ServedBy, c.want)
			}
			if at, _ := store.Get("claude", "chat"); at.AccountID != c.want {
				t.Errorf("the chat is on %s now, want %s", at.AccountID, c.want)
			}
		})
	}
}

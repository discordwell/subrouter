package proxy

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// endgameScores builds a two-account pool where `draining` is inside its weekly
// roll window with budget left and `steady` is days away from rolling.
func endgameScores(drainingID, steadyID string) []selectacct.Score {
	return []selectacct.Score{
		{
			AccountID: drainingID, Provider: accounts.ProviderClaude,
			Headroom: 1, ShortHeadroom: 1,
			WeeklyHeadroom: 0.5, WeeklyResetAt: time.Now().Add(3 * time.Hour),
		},
		{
			AccountID: steadyID, Provider: accounts.ProviderClaude,
			Headroom: 1, ShortHeadroom: 1,
			WeeklyHeadroom: 0.5, WeeklyResetAt: time.Now().Add(120 * time.Hour),
		},
	}
}

func migrationFixture(t *testing.T, scores []selectacct.Score) (Server, *ActiveSessions, []accounts.Account) {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	active := NewActiveSessions()
	available := []accounts.Account{
		{ID: "draining", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
		{ID: "steady", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
	}
	_ = scores
	return Server{Sessions: store, ActiveSessions: active}, active, available
}

func markIdle(active *ActiveSessions, sessionID string, idle time.Duration) {
	active.lastSeen[session.ScopedSessionKey("claude", sessionID)] = time.Now().Add(-idle)
}

func TestIdleClaudeSessionMigratesToDrainingAccount(t *testing.T) {
	scores := endgameScores("draining", "steady")
	server, active, available := migrationFixture(t, scores)
	scheduler := selectacct.NewScheduler(scores)
	steady := available[1]

	markIdle(active, "s1", warmSessionIdleTTL+time.Minute)
	if server.reuseStickyAssignment("claude", "s1", steady, scheduler, available) {
		t.Fatal("an idle session on a steady account should release its binding when an account is draining")
	}
}

// The case the old direction rule got backwards. The comparator demotes an
// account at its endgame concurrency cap BELOW every routable account, so the
// better destination for a session stranded on one is a steady account by
// construction -- and "the destination must itself be draining" is exactly the
// rule that refused that move. The taper could shed load onto new sessions and
// never off the sessions already there.
func TestIdleSessionLeavesADrainingAccountThatIsAtItsCap(t *testing.T) {
	scores := []selectacct.Score{
		{AccountID: "capped", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1,
			WeeklyHeadroom: 0.05, WeeklyResetAt: time.Now().Add(3 * time.Hour), LiveSessions: 4},
		{AccountID: "steady", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1,
			WeeklyHeadroom: 0.9, WeeklyResetAt: time.Now().Add(120 * time.Hour)},
	}
	available := []accounts.Account{
		{ID: "capped", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
		{ID: "steady", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
	}
	server, active, _ := migrationFixture(t, scores)
	scheduler := selectacct.NewScheduler(scores)

	markIdle(active, "s1", 48*time.Hour)
	if server.reuseStickyAssignment("claude", "s1", available[0], scheduler, available) {
		t.Fatal("an idle session must be able to leave a drain account that is already at its concurrency cap")
	}
}

func TestSessionAlreadyOnDrainingAccountIsNotMoved(t *testing.T) {
	scores := endgameScores("draining", "steady")
	server, active, available := migrationFixture(t, scores)
	scheduler := selectacct.NewScheduler(scores)
	draining := available[0]

	markIdle(active, "s1", 48*time.Hour)
	if !server.reuseStickyAssignment("claude", "s1", draining, scheduler, available) {
		t.Fatal("a session already on the draining account has nowhere better to go")
	}
}

func TestInFlightClaudeSessionIsNeverMigrated(t *testing.T) {
	scores := endgameScores("draining", "steady")
	server, active, available := migrationFixture(t, scores)
	scheduler := selectacct.NewScheduler(scores)
	steady := available[1]

	markIdle(active, "s1", 48*time.Hour)
	end := active.Begin("claude", "s1")
	defer end()
	if !server.reuseStickyAssignment("claude", "s1", steady, scheduler, available) {
		t.Fatal("a session with work in flight must never be re-pointed mid-turn")
	}
}

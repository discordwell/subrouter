package proxy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// measureBurn has ref see sessions on account "a" spend burn an hour each for the
// hour and a half up to now.
func measureBurn(ref *selectacct.SchedulerRef, sessions int, burn float64, now time.Time) {
	for ago := 90 * time.Minute; ago >= 0; ago -= 15 * time.Minute {
		ref.ObserveLiveSessions(map[string]int{selectacct.ScoreKey(accounts.ProviderClaude, "a"): sessions}, now.Add(-ago))
		publishReading(ref, selectacct.Score{AccountID: "a", Provider: accounts.ProviderClaude, Fresh: true, MeasuredAt: now.Add(-ago),
			WeeklyRemaining: 0.5 + burn*float64(sessions)*ago.Hours(), WeeklyResetAt: now.Add(9 * time.Hour)})
	}
}

// Seen live on 2026-12-22 at 06:02Z: after a restart an account with 46% of its
// week left and 9 hours to go took 4 sessions, and four others with 21 to 42%
// took one each, since the burn was measured anew from a default.
func TestARestartKeepsTheMeasuredBurn(t *testing.T) {
	const burn = 0.005
	now := time.Now()
	server := Server{SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		SessionBurnFile: filepath.Join(t.TempDir(), "session-burn.json")}
	measureBurn(server.SchedulerRef, 20, burn, now)
	most := func(s Server, left float64, rolls time.Duration, at time.Time) int {
		row := readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", 100*(1-left), oneWeek, rolls))
		return budgetAccount(s.withSessionFigures([]AccountUsageStatus{row}, at)[0], "", budgetNow).Most("", budgetNow)
	}
	for _, c := range []struct {
		left  float64
		rolls time.Duration
		want  int
	}{{0.46, 9 * time.Hour, 16}, {0.79, 5 * time.Hour, 32}, {0.36, 50 * time.Hour, 16}, {0.09, 5 * time.Hour, 4}} {
		if got := most(server, c.left, c.rolls, now); got != c.want {
			t.Errorf("calibration: with %.0f%% left and %s to go it takes %d sessions, want %d", 100*c.left, c.rolls, got, c.want)
		}
		for _, down := range []time.Duration{0, 20 * time.Minute, 10 * time.Hour} {
			if err := server.keepSessionBurn([]AccountUsageStatus{readRow(accounts.ProviderClaude, "max 20x")}, now.Add(-down)); err != nil {
				t.Fatal(err)
			}
			restarted := Server{SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), SessionBurnFile: server.SessionBurnFile}
			restarted.RestoreSessionBurn(now)
			if got := most(restarted, c.left, c.rolls, now); got != c.want {
				t.Errorf("with %.0f%% left and %s to go it takes %d sessions %s after a restart, and took %d before", 100*c.left, c.rolls, got, down, c.want)
			}
		}
	}
	if saved, err := os.Stat(server.SessionBurnFile); err != nil || saved.Mode().Perm() != 0o600 {
		t.Errorf("the saved burn: %v, %v", saved, err)
	}
}

// The laptop's account on 2026-12-23: 87% left, 13.5 hours to go, and more work than
// its 17 places took. The daemon goes by how old its subagents are as they run, a
// chat may go on to the end, and a peer counts the same.
func TestAnAccountTakesMoreOfWhatEndsByItself(t *testing.T) {
	now := time.Now()
	records, long, subagents := map[string]session.Assignment{}, []string{}, []string{}
	for i := range 20 {
		for id, age := range map[string]time.Duration{fmt.Sprintf("long%d", i): 30 * time.Hour, fmt.Sprintf("chat:agent-%d", i): time.Duration(i) * 6 * time.Minute} {
			records[session.ScopedSessionKey("claude", id)] = session.Assignment{AgentType: "claude", SessionID: id, AccountID: "a", CreatedAt: now.Add(-age), UpdatedAt: now}
		}
		long, subagents = append(long, fmt.Sprintf("long%d", i)), append(subagents, fmt.Sprintf("chat:agent-%d", i))
	}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "sessions.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s := Server{SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), ActiveSessions: NewActiveSessions(), Sessions: store, AccountRef: &AccountRef{}}
	s.SchedulerRef.NotePoolBurn(0.0075, now)
	rolls := 13*time.Hour + 30*time.Minute
	row := AccountUsageStatus{PlanType: "max 20x", UsageFetchedAt: now, Windows: []accounts.UsageWindow{{Name: "7d", UsedPercent: 13,
		LimitWindowSeconds: 7 * 24 * 3600, ResetAfterSeconds: int64(rolls / time.Second), ResetAt: now.Add(rolls)}}}
	row.ID, row.Provider, row.AuthMode = "a", accounts.ProviderClaude, accounts.AuthModeOAuth
	takes := func(what string, least, most int) {
		t.Helper()
		published := s.withSessionFigures([]AccountUsageStatus{row}, now)[0]
		own, peer := budgetAccount(published, "", now).Most("", now), budgetAccount(throughAPeer(t, published), "", now).Most("", now)
		if own < least || own > most || peer != own {
			t.Errorf("%s: it takes %d, and %d for a peer, want %d to %d", what, own, peer, least, most)
		}
	}
	takes("nothing runs", 16, 16)
	run := func(ids []string) {
		for _, id := range ids {
			t.Cleanup(s.ActiveSessions.Begin("claude", id))
		}
	}
	run(subagents)
	takes("subagents that nobody has measured, for 2.5 hours", 47, 47)
	for range 240 { // two hours of them, an hour old on average
		s.samplePace(now, newPaceSamplerState())
	}
	takes("subagents that go on for an hour or a little more", 58, 64)
	run(long)
	takes("as many chats", 17, 19)
}

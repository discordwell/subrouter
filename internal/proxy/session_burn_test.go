package proxy

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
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

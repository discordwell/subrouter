package proxy

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §146.3: daemons that place new sessions on budget, end to end.

func rankOnBudget(t *testing.T) {
	t.Helper()
	SetBudgetRouting(true)
	t.Cleanup(func() { SetBudgetRouting(false) })
}

// twoWeeks are accounts the rules and the model order differently: a has more
// to spend for each hour it has left, and b loses its week first.
func twoWeeks(now time.Time) map[string]string {
	return map[string]string{
		"a": e2eUsage(now, 5, 3*time.Hour, 5, 60*time.Hour),
		"b": e2eUsage(now, 5, 3*time.Hour, 70, 40*time.Hour),
	}
}

func TestANewSessionGoesWhereBudgetIsLostFirstAndAWarmOneStays(t *testing.T) {
	server, _, _, logs := e2eMeasuredServer(t, twoWeeks(time.Now()))
	e2eMeasure(t, server)
	if got := e2eTurn(t, server.Handler(), "warm", nil); got.ServedBy != "a" {
		t.Fatalf("calibration: the rules served the first session on %s, want a", got.ServedBy)
	}
	rankOnBudget(t)
	if got := e2eTurn(t, server.Handler(), "warm", nil); got.ServedBy != "a" {
		t.Errorf("the warm session moved to %s", got.ServedBy)
	}
	if got := e2eTurn(t, server.Handler(), "new", nil); got.ServedBy != "b" {
		t.Errorf("a new session went to %s, and b loses its week first", got.ServedBy)
	}
	lines := e2eLogLines(logs, budgetPlacementMessage)
	if line := lines[len(lines)-1]; line["routed_by"] != "budget" || line["by_budget"] != "b" || line["by_rules"] != "a" {
		t.Errorf("the last placement is logged as %v", line)
	}
}

// Twenty sessions at one instant. "burn" has 30% of its week for 12 hours, which
// two sessions use. The others have 95% of a five-hour window, which lasts seven
// sessions, and s1 loses its week first.
// Each placement counts at once, on the daemon's own accounts and on a box's, and
// the box refuses none.
func TestABurstTakesWhatEachAccountCanPayFor(t *testing.T) {
	rankOnBudget(t)
	want := map[string]int{"burn": 2, "s1": 7, "s2": 7, "s3": 4}
	t.Run("own accounts", func(t *testing.T) {
		server, _, upstream, _ := e2eMeasuredServer(t, burstUsage(time.Now()))
		server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
		e2eMeasure(t, server)
		release := holdUpstream(t, upstream)
		turns := startBurst(newProxyTestServer(t, server.Handler()).URL, "burst-", burstSize)
		live := awaitLive(t, server, burstSize, release)
		release()
		turns.served(t)
		if !maps.Equal(live, want) {
			t.Errorf("live %v, want %v", live, want)
		}
	})
	t.Run("a box's", func(t *testing.T) {
		box := newE2EBox(t, burstUsage(time.Now()))
		laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
		e2ePrime(t, laptop.server.RemotePool)
		release := holdUpstream(t, box.upstream)
		turns := startBurst(newProxyTestServer(t, laptop.server.Handler()).URL, "burst-", burstSize)
		live := awaitLive(t, box.server, burstSize, release)
		release()
		turns.served(t)
		for _, turn := range box.seen() {
			if turn.Refused != "" {
				t.Errorf("the box refused %s: %s", turn.Target, turn.Refused)
			}
		}
		if !maps.Equal(live, want) {
			t.Errorf("live %v, want %v", live, want)
		}
	})
}

// Seen live on 2026-12-21: for some minutes after a restart, or on a slow
// network, no usage body had come from the peer, and every new session went to
// the laptop's own account.
func TestWithThePeerUnreadTheLaptopsAccountTakesOnlyWhatItCanPayFor(t *testing.T) {
	const sessions = 12
	for _, c := range []struct {
		name     string
		onBudget bool
		ours     int
	}{
		{"by the rules", false, sessions},
		{"on budget", true, 1}, // 30% of a week, for 60 hours
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.onBudget {
				rankOnBudget(t)
			}
			now := time.Now()
			box := newE2EBox(t, map[string]string{"theirs": e2eUsage(now, 5, 3*time.Hour, 10, 90*time.Hour)})
			e2eMeasure(t, box.server)
			box.usageDelay = time.Minute
			laptop := newE2ELaptop(t, map[string]string{"ours": e2eUsage(now, 5, 3*time.Hour, 70, 60*time.Hour)}, box.newPool().WithName("box"))
			release := holdUpstream(t, laptop.upstream)
			releaseBox := holdUpstream(t, box.upstream)
			turns := startBurst(newProxyTestServer(t, laptop.server.Handler()).URL, "s", sessions)
			deadline := time.Now().Add(20 * time.Second)
			for liveOn(laptop.server, "ours")+liveOn(box.server, "theirs") < sessions && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			ours, theirs := liveOn(laptop.server, "ours"), liveOn(box.server, "theirs")
			release()
			releaseBox()
			turns.served(t)
			if ours != c.ours || theirs != sessions-c.ours {
				t.Errorf("%d sessions on the laptop's account and %d on the box's, want %d and %d", ours, theirs, c.ours, sessions-c.ours)
			}
		})
	}
}

// The first new session after a restart, before any usage has been read again
// and with no measured pace, goes where it would have gone before it.
func TestTheFirstSessionAfterARestartIsPlacedAsBeforeIt(t *testing.T) {
	rankOnBudget(t)
	server, _, _, _ := e2eMeasuredServer(t, twoWeeks(time.Now()))
	e2eMeasure(t, server)
	if got := e2eTurn(t, server.Handler(), "before", nil); got.ServedBy != "b" {
		t.Fatalf("calibration: before the restart a session went to %s, want b", got.ServedBy)
	}
	ref, err := OpenAccountRef(server.AccountRef.store, server.AccountRef.claudeStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	server.AccountRef, server.ActiveSessions = ref, NewActiveSessions()
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	server.ScoreAccounts = func(context.Context, []accounts.Account) ([]selectacct.Score, int) { return nil, 0 }
	server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil }
	if seeded := server.SeedScoresFromRestoredUsage(time.Now()); seeded != 2 {
		t.Fatalf("calibration: %d accounts seeded from disk, want 2", seeded)
	}
	if got := e2eTurn(t, server.Handler(), "after", nil); got.ServedBy != "b" {
		t.Errorf("after the restart a session went to %s, want b", got.ServedBy)
	}
}

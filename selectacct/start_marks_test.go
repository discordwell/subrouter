package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

const weekSeconds = int64(7 * 24 * 60 * 60)

// codexReading is a local Codex account as a usage reading at now leaves it:
// used% of its week spent, its week rolling reset seconds from now.
func codexReading(now time.Time, id string, used float64, reset int64) Score {
	score := ScoreFromLimitWindowsAt(id, 0, codexWindows(used, reset), now)
	score.Provider = account.ProviderCodex
	score.Fresh = true
	return score
}

func codexAccount(id string) account.Account {
	return account.Account{ID: id, Provider: account.ProviderCodex, AuthMode: account.AuthModeOAuth}
}

func TestAnUnstartedWeekIsReadFromTheWindow(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		windows []LimitWindow
		want    bool
	}{
		{"the whole week is left", codexWindows(0, weekSeconds), true},
		{"a few seconds of upstream clock skew past the length", codexWindows(0, weekSeconds+3), true},
		{"one second of the week has gone", codexWindows(0, weekSeconds-1), false},
		{"mid-week", codexWindows(40, 300000), false},
		// Read from the window, not from the provider's name.
		{"a Claude week read the same way", claudePoolWindows(0, 0, 10, weekSeconds, 3600), true},
		{"a full short window is not a week", []LimitWindow{
			{Name: "primary", LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 5 * 3600}}, false},
		{"no window at all", nil, false},
		{"an unread week reports no reset", []LimitWindow{
			{Name: "primary", LimitWindowSeconds: weekSeconds}}, false},
		{"a reading from before its own reset", []LimitWindow{
			{Name: "primary", LimitWindowSeconds: weekSeconds, ResetAfterSeconds: weekSeconds, ResetAt: now.Add(-time.Minute)}}, false},
		{"a usage-based seat's spend window", spendCapWindows(0, 30*24*3600), false},
		{"a started week binds over an untouched one", append(codexWindows(0, weekSeconds),
			LimitWindow{Name: "secondary", UsedPercent: 5, LimitWindowSeconds: weekSeconds, ResetAfterSeconds: 400000}), false},
		{"a started week binds over an untouched one of equal budget", append(codexWindows(0, weekSeconds),
			LimitWindow{Name: "secondary", LimitWindowSeconds: weekSeconds, ResetAfterSeconds: 400000}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ScoreFromLimitWindowsAt("seat", 0, tc.windows, now).WeeklyUnstarted; got != tc.want {
				t.Fatalf("WeeklyUnstarted = %v, want %v", got, tc.want)
			}
		})
	}

	// The Spark pool is a week of its own (priming `primary` does not start
	// it, as the pool board's fuse says), so each pool's score reads its own
	// window, and a pool whose window is unread is not unstarted even while it
	// ranks on the account's week.
	const spark = "gpt53codexspark"
	started := ScoreFromLimitWindowsAt("seat", 0, codexWindows(30, 400000), now)
	if started.WeeklyUnstarted || !started.ModelScores[spark].WeeklyUnstarted {
		t.Fatalf("account week started, Spark week untouched: account %v, Spark %v; want false, true",
			started.WeeklyUnstarted, started.ModelScores[spark].WeeklyUnstarted)
	}
	scoped := NewScheduler([]Score{started}).ForModel("gpt-5.3-codex-spark")
	if !scoped.score(account.ProviderCodex, "seat").WeeklyUnstarted {
		t.Fatal("a Spark turn's ranking lost its pool's untouched week")
	}
	unreadPool := []LimitWindow{codexWindows(0, weekSeconds)[0],
		{Name: "GPT-5.3-Codex-Spark/primary", Feature: "GPT-5.3-Codex-Spark", LimitWindowSeconds: weekSeconds}}
	scoped = NewScheduler([]Score{ScoreFromLimitWindowsAt("seat", 0, unreadPool, now)}).ForModel("gpt-5.3-codex-spark")
	if pool := scoped.score(account.ProviderCodex, "seat"); pool.WeeklyResetAt.IsZero() || pool.WeeklyUnstarted {
		t.Fatalf("a Spark pool with an unread window: week inherited %v, unstarted %v; want true, false",
			!pool.WeeklyResetAt.IsZero(), pool.WeeklyUnstarted)
	}
}

// PATCHES §90: the daemon starts an unstarted week once, and not at all where a new
// session has just been sent there.
func TestAStartIsSentOnceUntilAReadingCanShowIt(t *testing.T) {
	now := time.Now()
	ref := NewSchedulerRef(NewScheduler([]Score{codexReading(now, "fresh", 0, weekSeconds), codexReading(now, "running", 0, weekSeconds-150)}))
	for _, c := range []struct {
		id     string
		marked bool
	}{{"running", false}, {"fresh", true}} {
		if got := ref.NoteNewSession(ref.Get(), codexAccount(c.id)); got != c.marked {
			t.Errorf("a new session on %s: marked %v, want %v", c.id, got, c.marked)
		}
		if _, claimed := ref.ClaimStartMark(account.ProviderCodex, c.id, now); claimed == c.marked {
			t.Errorf("after a new session on %s the daemon may send its own start: %v", c.id, claimed)
		}
	}
	later := now.Add(StartSentMarkDuration + time.Minute)
	if _, claimed := ref.ClaimStartMark(account.ProviderCodex, "fresh", later); !claimed {
		t.Error("the mark still stands after its time")
	}
	if _, again := ref.ClaimStartMark(account.ProviderCodex, "fresh", later.Add(time.Minute)); again {
		t.Error("the daemon may send a second start a minute after the first")
	}
}

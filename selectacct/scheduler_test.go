package selectacct

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/account"
)

// A plan is paid for already and an API key costs money by the token, so a key serves only when no plan can.
func TestAPlanGoesBeforeAKey(t *testing.T) {
	plan, key := oauth(account.ProviderCodex, "plan"), account.Account{ID: "apikey:flush", Provider: account.ProviderCodex, AuthMode: account.AuthModeAPIKey}
	if got := pickID(t, NewScheduler(nil), key, plan); got != plan.ID {
		t.Errorf("with nothing read yet: %s, want the plan", got)
	}
	// The five percent under which an account gets no new chat are of five hours, and Codex has a week alone.
	for used, want := range map[float64]string{0: plan.ID, 97: plan.ID, 100: key.ID} {
		score := ScoreFromLimitWindowsAt(plan.ID, 9, codexWindows(used, 300000), time.Now())
		score.Provider = account.ProviderCodex
		if got := pickID(t, onBudget(score), key, plan); got != want {
			t.Errorf("with %.0f%% of the plan's week used: %s, want %s", used, got, want)
		}
	}
}

// One address is often an account of Codex and one of Claude. What is true of the one says nothing of the other: a healthy
// account read as empty when they were one.
func TestTwoProvidersMayShareAnID(t *testing.T) {
	const shared = "alice@example.com"
	s := NewScheduler([]Score{{AccountID: shared, Provider: account.ProviderCodex, Headroom: 1, ShortHeadroom: 1}, {AccountID: shared, Provider: account.ProviderClaude}}).
		WithSessionCounts(map[string]int{ScoreKey(account.ProviderCodex, shared): 2, ScoreKey(account.ProviderClaude, shared): 9})
	for provider, chats := range map[account.Provider]int{account.ProviderCodex: 2, account.ProviderClaude: 9} {
		score, _ := s.KnownScore(provider, shared)
		if s.Exhausted(provider, shared) != (provider == account.ProviderClaude) || score.Sessions != chats {
			t.Errorf("%s: spent %v with %d chats, want %d", provider, s.Exhausted(provider, shared), score.Sessions, chats)
		}
	}
}

// Which limit a model spends. One that has a limit of its own goes by that alone, by its whole name: "gpt-5.3-codex" is the
// beginning of Spark's. Where another account shows such a limit and this one does not, Claude's still serves the model (PATCHES
// §24) and Codex's does not. When nobody shows it, the provider has renamed it, and the account's own limit counts. Where a model's
// limit says nothing of its roll, the account's week still rolls: whoever forgot that took the week off every account.
func TestWhichLimitAModelSpends(t *testing.T) {
	const spark = "GPT-5.3-Codex-Spark"
	page := func(provider account.Provider, id, model string, own, models float64) Score {
		windows := []LimitWindow{{Name: "primary", UsedPercent: own, LimitWindowSeconds: weekSeconds, ResetAfterSeconds: 300000}}
		if models >= 0 {
			windows = append(windows, LimitWindow{Name: "model", Feature: model, UsedPercent: models, LimitWindowSeconds: weekSeconds}) // which often says no hour
		}
		score := ScoreFromLimitWindowsAt(id, 0, windows, time.Now())
		score.Provider = provider
		return score
	}
	const none = -1
	codex, claude := account.ProviderCodex, account.ProviderClaude
	for _, c := range []struct {
		name        string
		provider    account.Provider
		model, asks string
		own, models float64
		beside      float64 // the model's limit on another account
		serves      bool
	}{
		{"Spark has room and the account has none", codex, spark, "gpt-5.3-codex-spark", 100, 2, none, true},
		{"the other way round", codex, spark, "gpt-5.3-codex-spark", 0, 100, none, false},
		{"a model whose name is the beginning of Spark's", codex, spark, "gpt-5.3-codex", 20, 100, none, true},
		{"nobody shows a limit for Spark", codex, spark, "gpt-5.3-codex-spark", 30, none, none, true},
		{"only another account of Codex does", codex, spark, "gpt-5.3-codex-spark", 30, none, 50, false},
		{"only another account of Claude does", claude, "claude-fable", "claude-fable", 30, none, 50, true},
	} {
		s := onBudget(page(c.provider, "a", c.model, c.own, c.models), page(c.provider, "b", c.model, 10, c.beside)).ForModel(c.asks)
		if got := !s.Exhausted(c.provider, "a"); got != c.serves {
			t.Errorf("%s: it serves the model: %v, want %v", c.name, got, c.serves)
		}
		score, _ := s.KnownScore(c.provider, "a")
		if _, known := score.SecondsToWeeklyReset(time.Now()); !known {
			t.Errorf("%s: nobody knows when its week rolls", c.name)
		}
	}
}

// What counts as an account's week, and whether that has begun. Codex begins one with the first request after a roll, and the
// daemon sends that itself (PATCHES §90), so a week that reads as unbegun and is not costs a turn.
func TestWhichWindowIsTheWeek(t *testing.T) {
	now := time.Now()
	const day = weekSeconds / 7
	w := func(used float64, length, left int64) LimitWindow {
		return LimitWindow{Name: "primary", UsedPercent: used, LimitWindowSeconds: length, ResetAfterSeconds: left}
	}
	rolled, spend := w(0, weekSeconds, weekSeconds), w(97, 30*day, 30*day)
	rolled.ResetAt, spend.SpendCap = now.Add(-time.Minute), true
	for _, c := range []struct {
		name    string
		windows []LimitWindow
		rolls   int64 // 0 for no week
		unbegun bool
		spent   bool
	}{
		{"a whole week is left", codexWindows(0, weekSeconds), weekSeconds, true, false},
		{"by a clock that is a little behind", codexWindows(0, weekSeconds+3), weekSeconds + 3, true, false},
		{"a second of it has gone", codexWindows(0, weekSeconds-1), weekSeconds - 1, false, false},
		{"one that runs, beside one that nobody has begun", append(codexWindows(0, weekSeconds), w(0, weekSeconds, 400000)), 400000, false, false},
		{"the one of which less is left", append(codexWindows(0, 300000), w(5, weekSeconds, 400000)), 400000, false, false},
		{"a page from before the roll", []LimitWindow{rolled}, 0, false, false},
		{"five hours", []LimitWindow{w(0, fiveHours, fiveHours)}, 0, false, false},
		// Kimi has a day beside its week. A spent one bars the account, and is not the week.
		{"a day", []LimitWindow{w(40, day, 3600)}, 0, false, false},
		{"a spent day beside a week", []LimitWindow{w(100, day, 3600), w(50, weekSeconds, 3*day)}, 3 * day, false, true},
		// A seat that pays by use has a cap: what is left of it is money not spent, and nothing that a roll takes (PATCHES §42).
		{"a seat's cap", []LimitWindow{spend}, 0, false, false},
	} {
		score := ScoreFromLimitWindowsAt("seat", 0, c.windows, now)
		var rolls int64
		if !score.WeeklyResetAt.IsZero() {
			rolls = int64(score.WeeklyResetAt.Sub(now) / time.Second)
		}
		if takes := score.UsableForNewSession(); rolls != c.rolls || score.WeeklyUnstarted != c.unbegun || takes == c.spent {
			t.Errorf("%s: a week that rolls in %d s, unbegun %v, takes a chat %v; want %d, %v and %v", c.name, rolls, score.WeeklyUnstarted, takes, c.rolls, c.unbegun, !c.spent)
		}
	}
}

// The daemon begins an unbegun week once, and not at all where a new chat has just been sent there (PATCHES §90).
func TestAWeekIsBegunOnce(t *testing.T) {
	now := time.Now()
	ref := NewSchedulerRef(NewScheduler(nil))
	for id, left := range map[string]int64{"unbegun": weekSeconds, "running": weekSeconds - 150} {
		score := ScoreFromLimitWindowsAt(id, 0, codexWindows(0, left), now)
		score.Provider = account.ProviderCodex
		ref.Set(ref.RefreshSeed().WithScore(score))
	}
	begins := func(id string, at time.Time) bool {
		_, claimed := ref.ClaimStartMark(account.ProviderCodex, id, at)
		return claimed
	}
	ref.NoteNewSession(ref.Get(), oauth(account.ProviderCodex, "unbegun"))
	ref.NoteNewSession(ref.Get(), oauth(account.ProviderCodex, "running"))
	if begins("unbegun", now) || !begins("running", now) {
		t.Error("a new chat begins an unbegun week, and nothing else does")
	}
	if later := now.Add(StartSentMarkDuration + time.Minute); !begins("unbegun", later) || begins("unbegun", later.Add(time.Minute)) {
		t.Error("the daemon begins a week when no chat has, and a minute later not again")
	}
}

// Five hours that have rolled are empty, also when nobody has read the account since: a quiet daemon refused every new chat until
// its next look, with a reason that had passed (2026-12-22).
func TestFiveHoursThatHaveRolledAreEmpty(t *testing.T) {
	const roll = 45 * time.Second
	for _, c := range []struct {
		five, week float64
		refused    bool // a 429 has marked the account too
	}{{100, 40, false}, {100, 40, true}, {97, 40, false}, {100, 100, false}} {
		synctest.Test(t, func(t *testing.T) {
			now := time.Now()
			windows := []LimitWindow{
				{Name: "five", UsedPercent: c.five, LimitWindowSeconds: fiveHours, ResetAfterSeconds: int64(roll / time.Second), ResetAt: now.Add(roll)},
				{Name: "week", UsedPercent: c.week, LimitWindowSeconds: weekSeconds, ResetAfterSeconds: 300000, ResetAt: now.Add(300000 * time.Second)},
			}
			for _, w := range windows { // both count for Fable too
				w.Feature = "claude-fable"
				windows = append(windows, w)
			}
			score := ScoreFromLimitWindowsAt("a", 0, windows, now)
			score.Provider, score.Fresh = account.ProviderClaude, true
			ref := NewSchedulerRef(NewScheduler(nil))
			if c.refused {
				ref.MarkExhaustedUntil(account.ProviderClaude, "a", "", now.Add(roll))
			}
			ref.Set(NewScheduler([]Score{score}))
			for _, rolled := range []bool{false, true} {
				for _, model := range []string{"claude-opus", "claude-fable"} {
					if got := ref.Get().ForModel(model).UsableForNewSession(account.ProviderClaude, "a"); got != (rolled && c.week < 100) {
						t.Errorf("%+v, rolled %v: it takes a new chat of %s: %v", c, rolled, model, got)
					}
				}
				time.Sleep(roll + time.Second)
			}
		})
	}
}

// A reset that was claimed gives everything back, so no mark of any model stays, or nobody uses what it gave. No other account's
// goes.
func TestAClaimLiftsEveryMark(t *testing.T) {
	ref := &SchedulerRef{}
	ref.MarkExhausted(account.ProviderCodex, "claimed", "")
	ref.MarkExhausted(account.ProviderCodex, "claimed", "gpt53codexspark")
	ref.MarkExhausted(account.ProviderCodex, "other", "")
	ref.ClearExhausted(account.ProviderCodex, "claimed")
	for _, pool := range []string{"", "gpt53codexspark"} {
		if _, marked := ref.ExhaustedUntilFor(account.ProviderCodex, "claimed", pool); marked {
			t.Errorf("the mark for %q stays", pool)
		}
	}
	if _, marked := ref.ExhaustedUntilFor(account.ProviderCodex, "other", ""); !marked {
		t.Error("the mark of another account went")
	}
}

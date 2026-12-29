package selectacct

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/account"
)

const fable = "claude-fable"

// seen is what a usage page says of a Claude account: how much of it is left, for Fable too, and when that rolls.
func seen(id string, left float64, rolls time.Duration, at time.Time) Score {
	score := Score{AccountID: id, Provider: account.ProviderClaude, Headroom: left, ShortHeadroom: left, ShortResetAfterSeconds: int64(rolls / time.Second), Fresh: true, MeasuredAt: at}
	model := score
	score.ModelScores = map[string]Score{ModelKey(fable): model}
	return score
}

// publishRefresh is the daemon's scheduled refresh from its beginning to its end. One that did not work publishes nothing.
func publishRefresh(t *testing.T, ref *SchedulerRef, scheduler Scheduler, worked bool) {
	t.Helper()
	ref.SetUpdatedAt(time.Time{})
	if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 0) || !ref.FinishRefreshForAccountGeneration(scheduler, worked, 0) {
		t.Fatal("the refresh was not published")
	}
}

// publishing is each way on which a reading gets to the choice of an account.
var publishing = map[string]func(t *testing.T, ref *SchedulerRef, scores ...Score) bool{
	"the refresh": func(t *testing.T, ref *SchedulerRef, scores ...Score) bool {
		publishRefresh(t, ref, NewScheduler(scores), true)
		return true
	},
	"a page that somebody reads": func(_ *testing.T, ref *SchedulerRef, scores ...Score) bool {
		return ref.PublishWithoutRefreshForAccountGenerationAtScoreRevision(NewScheduler(scores), 0, ref.ScoreRevision())
	},
	"the sweep of one provider": func(_ *testing.T, ref *SchedulerRef, scores ...Score) bool {
		_, published := ref.MergeScoresForAccountGenerationAtScoreRevision(scores, 0, ref.ScoreRevision())
		return published
	},
	"a reload of the accounts": func(_ *testing.T, ref *SchedulerRef, scores ...Score) bool {
		return ref.SetForAccountGenerationAtScoreRevision(NewScheduler(scores), 0, ref.ScoreRevision())
	},
}

// An account that has refused a turn gets none until a page says otherwise that was read after the refusal. Pages are published
// long after they are read: one from before a refusal wiped it, and the next turn met it again (PATCHES §29).
func TestWhatAPageSaysAfterARefusal(t *testing.T) {
	const refused = 5 * time.Hour
	carried := func(left float64) Score {
		score := seen("a", left, 0, time.Time{})
		score.Fresh, score.ModelScores = false, nil
		return score
	}
	for how, publish := range publishing {
		for _, model := range []string{"", fable} { // what was refused: everything, or the model alone
			for _, c := range []struct {
				name string
				page func(now time.Time) Score // of a refusal a minute ago
				want time.Duration             // how long it is held back, 0 for no longer
				of   time.Duration             // the same where the model alone was refused, if that is another
			}{
				{"it has room", func(now time.Time) Score { return seen("a", 0.9, 0, now) }, 0, 0},
				{"it had room before that", func(now time.Time) Score { return seen("a", 0.9, 0, now.Add(-2*time.Minute)) }, refused, 0},
				{"it is spent for longer", func(now time.Time) Score { return seen("a", 0, 9*time.Hour, now) }, 9 * time.Hour, 0},
				{"it is spent for less", func(now time.Time) Score { return seen("a", 0, time.Hour, now) }, refused, 0},
				{"it has room, and nothing of the model", func(now time.Time) Score {
					score := seen("a", 0.9, 0, now)
					score.ModelScores = nil
					return score
				}, 0, refused},
				{"it has room, and none for the model", func(now time.Time) Score {
					score := seen("a", 0.9, 0, now)
					score.ModelScores = seen("a", 0, 9*time.Hour, now).ModelScores
					return score
				}, DefaultExhaustedTTL, 9 * time.Hour},
				{"nobody could read it, and it had room before", func(time.Time) Score { return carried(0.5) }, refused, 0},
				{"nobody could read it, and it was spent before", func(time.Time) Score { return carried(0) }, refused, 0},
				{"it is not on it", func(now time.Time) Score { return seen("b", 0.9, 0, now) }, refused, 0},
			} {
				if c.of != 0 && model != "" {
					c.want = c.of
				}
				synctest.Test(t, func(t *testing.T) {
					ref := NewSchedulerRef(NewScheduler([]Score{seen("a", 0.5, 0, time.Now())}))
					time.Sleep(time.Hour)
					ref.MarkExhaustedUntil(account.ProviderClaude, "a", model, time.Now().Add(time.Minute+refused))
					time.Sleep(time.Minute)
					if now := time.Now(); !publish(t, ref, c.page(now), seen("other", 0.7, 0, now)) {
						t.Fatalf("%s: not published", how)
					}
					until, held := ref.BlockedUntilFor(account.ProviderClaude, "a", fable, time.Now())
					if held != (c.want > 0) || held && until.Sub(time.Now()) != c.want {
						t.Errorf("%q was refused, and %s says that %s: held back %v for %s, want %s", model, how, c.name, held, until.Sub(time.Now()), c.want)
					}
					if ref.Get().ForModel(fable).Exhausted(account.ProviderClaude, "a") != held {
						t.Errorf("%q was refused, and %s says that %s: a turn and a lease go by two answers", model, how, c.name)
					}
					if left := ref.Get().ScoreFor(account.ProviderClaude, "other").Headroom; left != 0.7 {
						t.Errorf("%q was refused, and %s says that %s: %v of the other account is left, want 0.7", model, how, c.name, left)
					}
				})
			}
		}
	}
}

// What holds an account back, and for which model. A page with room and a saved reset lift a limit and nothing else: they say nothing of
// a model that the plan does not have, or of an organization that lets nobody in. A refusal names a time only where a limit rolls then. A key has
// no limits by model, and is held back by the same.
func TestWhatHoldsAnAccountBack(t *testing.T) {
	const claude, other = account.ProviderClaude, "claude-opus"
	for name, c := range map[string]struct {
		mark         func(ref *SchedulerRef, id string, until time.Time)
		fable, other bool // held back for it
		named, lifts bool
	}{
		"nothing":              {func(*SchedulerRef, string, time.Time) {}, false, false, true, true},
		"its limit":            {func(ref *SchedulerRef, id string, until time.Time) { ref.MarkExhaustedUntil(claude, id, "", until) }, true, true, true, true},
		"the limit of a model": {func(ref *SchedulerRef, id string, until time.Time) { ref.MarkExhaustedUntil(claude, id, fable, until) }, true, false, true, true},
		"a model that it has not": {func(ref *SchedulerRef, id string, _ time.Time) {
			ref.MarkModelIncompatible(claude, id, fable)
		}, true, false, false, false},
		"its organization": {func(ref *SchedulerRef, id string, until time.Time) {
			ref.MarkAccountUnavailableUntil(claude, id, until)
		}, true, true, false, false},
	} {
		held := func(t *testing.T, when string, lift func(ref *SchedulerRef)) {
			ref := NewSchedulerRef(NewScheduler([]Score{seen("plan", 0.9, 0, time.Now())}))
			until := time.Now().Add(time.Hour)
			c.mark(ref, "plan", until)
			c.mark(ref, "key", until)
			ask := func(when string, forFable, forOther bool) {
				t.Helper()
				for model, want := range map[string]bool{fable: forFable, other: forOther} {
					given := 0
					_, plan := ref.RunIfAccountNotBlocked(claude, "plan", model, time.Now(), func() { given++ })
					_, key := ref.RunIfAccountNotExplicitlyBlocked(claude, "key", model, time.Now(), func() { given++ })
					if plan == want || key == want || given != map[bool]int{false: 2, true: 0}[want] {
						t.Errorf("%s, %s: %s is served by the plan %v and by the key %v, want %v", name, when, model, plan, key, !want)
					}
				}
			}
			ask("at first", c.fable, c.other)
			if rolls, named := ref.LimitRollsAt(claude, "plan", fable, time.Now()); named != c.named || named && c.fable != rolls.Equal(until) {
				t.Errorf("%s: a refusal names %v (%v), want a time: %v", name, rolls, named, c.named && c.fable)
			}
			time.Sleep(time.Minute)
			lift(ref)
			ask(when, c.fable && !c.lifts, c.other && !c.lifts)
			time.Sleep(time.Hour)
			ask("an hour later", false, false)
		}
		synctest.Test(t, func(t *testing.T) {
			held(t, "and a page shows room", func(ref *SchedulerRef) {
				publishRefresh(t, ref, NewScheduler([]Score{seen("plan", 0.9, 0, time.Now()), seen("key", 0.9, 0, time.Now())}), true)
			})
			held(t, "and a saved reset was used", func(ref *SchedulerRef) {
				ref.ClearExhausted(claude, "plan")
				ref.ClearExhausted(claude, "key")
			})
		})
	}
	// Spark has a limit of its own on a plan of Codex, and a key none at all.
	score := ScoreFromLimitWindowsAt("plan", 0, codexWindows(10, 300000), time.Now())
	score.Provider = account.ProviderCodex
	ref := NewSchedulerRef(NewScheduler([]Score{score, {AccountID: "key", Provider: account.ProviderCodex, Headroom: 1, ShortHeadroom: 1}}))
	if _, serves := ref.RunIfAccountNotExplicitlyBlocked(account.ProviderCodex, "key", "gpt-5.3-codex-spark", time.Now(), func() {}); !serves {
		t.Error("a key does not serve Spark, since a plan has a limit for it")
	}
}

// A limit has rolled, and the last page still reads spent, since nobody could read a newer one: one turn tries the account, or its
// quota lies there unused for hours. The next waits for what that one hears.
func TestOneTurnTriesAnAccountWhoseTimeIsOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const claude = account.ProviderClaude
		ref := NewSchedulerRef(NewScheduler([]Score{seen("a", 0, 0, time.Now())}))
		ref.MarkExhaustedUntil(claude, "a", "", time.Now().Add(time.Hour))
		time.Sleep(time.Hour)
		_ = ref.Get()
		if _, published := ref.MergeScoresForAccountGeneration([]Score{{AccountID: "c", Provider: account.ProviderCodex, Headroom: 1, ShortHeadroom: 1}}, 0); !published { // which says nothing of it
			t.Fatal("Codex's page is not published")
		}
		for turn := range 2 {
			if _, serves := ref.RunIfAccountNotBlocked(claude, "a", "", time.Now(), func() {}); serves != (turn == 0) {
				t.Errorf("turn %d after the roll goes there: %v", turn, serves)
			}
		}
	})
}

// Readings are under way beside each other: the refresh, a page that somebody looks at, the sweep of a command, a claim. What was
// read later stays, whichever ends first, and there is one refresh at a time. Whoever reads the page often does not put it off
// (2026-09-28), and one that lost begins again at once.
func TestTheLaterReadingStays(t *testing.T) {
	left := func(headroom float64) Scheduler {
		return NewScheduler([]Score{{AccountID: "a", Provider: account.ProviderClaude, Headroom: headroom, ShortHeadroom: headroom}, {AccountID: "c", Provider: account.ProviderCodex, Headroom: headroom, ShortHeadroom: headroom}})
	}
	codex := []Score{{AccountID: "c", Provider: account.ProviderCodex, Headroom: 0.9, ShortHeadroom: 0.9}}
	due := func() *SchedulerRef {
		ref := NewSchedulerRef(left(0.5))
		ref.SetUpdatedAt(time.Now().Add(-time.Hour))
		return ref
	}
	begins := func(ref *SchedulerRef, generation uint64) bool {
		return ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, generation)
	}
	for _, c := range []struct {
		name        string
		beside      func(ref *SchedulerRef, revision uint64) (published bool) // while the refresh reads
		came        uint64                                                    // the generation of accounts that is there in the end
		published   bool                                                      // whether the refresh is, when it ends
		claude, cdx float64                                                   // what is left then
		due         bool                                                      // whether another refresh is
	}{
		{"nothing", func(*SchedulerRef, uint64) bool { return true }, 0, true, 0.7, 0.7, false},
		{"somebody reads the page", func(ref *SchedulerRef, revision uint64) bool {
			return ref.PublishWithoutRefreshForAccountGenerationAtScoreRevision(left(0.6), 0, revision)
		}, 0, true, 0.7, 0.7, false},
		{"a command reads Codex", func(ref *SchedulerRef, revision uint64) bool {
			_, published := ref.MergeScoresForAccountGenerationAtScoreRevision(codex, 0, revision)
			return published
		}, 0, false, 0.5, 0.9, true},
		{"the accounts are read anew", func(ref *SchedulerRef, revision uint64) bool {
			return ref.SetForAccountGenerationAtScoreRevision(left(0.8), 0, revision)
		}, 0, false, 0.8, 0.8, false},
		{"an account comes", func(ref *SchedulerRef, _ uint64) bool { ref.AdvanceAccountGeneration(1); return true }, 1, false, 0.5, 0.5, true},
	} {
		ref := due()
		ref.PublishWithoutRefreshForAccountGenerationAtScoreRevision(left(0.5), 0, ref.ScoreRevision()) // somebody has just read the page
		revision := ref.ScoreRevision()
		if !begins(ref, 0) || begins(ref, 0) {
			t.Fatalf("%s: there is not one refresh", c.name)
		}
		if !c.beside(ref, revision) {
			t.Errorf("%s: not published", c.name)
		}
		if c.came == 0 && begins(ref, 0) {
			t.Errorf("%s: a second refresh begins before the first has ended", c.name)
		}
		if ref.FinishRefreshForAccountGeneration(left(0.7), true, 0) != c.published {
			t.Errorf("%s: the refresh was published: %v", c.name, !c.published)
		}
		s := ref.Get()
		if claude, cdx := s.ScoreFor(account.ProviderClaude, "a").Headroom, s.ScoreFor(account.ProviderCodex, "c").Headroom; claude != c.claude || cdx != c.cdx {
			t.Errorf("%s: %v of Claude and %v of Codex are left, want %v and %v", c.name, claude, cdx, c.claude, c.cdx)
		}
		if again := begins(ref, c.came); again != c.due {
			t.Errorf("%s: another refresh begins at once: %v", c.name, again)
		}
		// Whoever began to read before all that comes last, and is too late where somebody has published since.
		if c.name != "nothing" && c.came == 0 {
			if _, published := ref.MergeScoresForAccountGenerationAtScoreRevision([]Score{{AccountID: "c", Provider: account.ProviderCodex}}, 0, revision); published {
				t.Errorf("%s: an older reading of a command is published", c.name)
			}
			if ref.SetForAccountGenerationAtScoreRevision(left(0.1), 0, revision) {
				t.Errorf("%s: an older reading of all is published", c.name)
			}
		}
	}
	// An account comes, and the refresh from before ends only when the next one has begun.
	ref := due()
	if !begins(ref, 0) {
		t.Fatal("no refresh begins")
	}
	ref.AdvanceAccountGeneration(1)
	if !begins(ref, 1) || ref.FinishRefreshForAccountGeneration(left(0.1), true, 0) || !ref.FinishRefreshForAccountGeneration(left(0.8), true, 1) {
		t.Error("the refresh for the accounts of now is not the one that is published")
	}
}

// A page is read while a command reads one account, and published after it. Of each account the later reading counts. A page from
// before an account came counts for none.
func TestOfTwoPagesTheLaterReadingOfEachAccountCounts(t *testing.T) {
	now := time.Now()
	at := func(minute int) time.Time { return now.Add(time.Duration(minute) * time.Minute) }
	ref := NewSchedulerRef(NewScheduler([]Score{seen("a", 0.5, 0, at(0)), seen("b", 0.5, 0, at(0))}))
	revision := ref.ScoreRevision()
	if _, published := ref.MergeScoresForAccountGeneration([]Score{seen("b", 0.9, 0, at(2))}, 0); !published {
		t.Fatal("the command's reading is not published")
	}
	page := func(minute int) Scheduler {
		return NewScheduler([]Score{seen("a", 0.3, 0, at(minute)), seen("b", 0.1, 0, at(minute))})
	}
	for _, c := range []struct {
		minute     int
		generation uint64
		published  bool
	}{{1, 1, false}, {-1, 0, false}, {1, 0, true}} {
		if got := ref.PublishWithoutRefreshForAccountGenerationAtScoreRevision(page(c.minute), c.generation, revision); got != c.published {
			t.Errorf("a page of minute %d for the accounts of %d is published: %v", c.minute, c.generation, got)
		}
		a, b := ref.Get().ScoreFor(account.ProviderClaude, "a").Headroom, ref.Get().ScoreFor(account.ProviderClaude, "b").Headroom
		if want := map[bool]float64{false: 0.5, true: 0.3}[c.published]; a != want || b != 0.9 {
			t.Errorf("after it %v of a and %v of b are left, want %v and 0.9", a, b, want)
		}
	}
}

// A reading that says no hour is as old as its beginning, and an account that has refused a turn since stays refused.
func TestAReadingWithoutAnHourIsAsOldAsItsBeginning(t *testing.T) {
	page := []Score{seen("a", 0.9, 0, time.Time{})}
	for how, begin := range map[string]func(ref *SchedulerRef) (publish func() bool){
		"a command": func(ref *SchedulerRef) func() bool {
			revision := ref.ScoreRevision()
			return func() bool {
				_, published := ref.MergeScoresForAccountGenerationAtScoreRevision(page, 0, revision)
				return published
			}
		},
		"the refresh": func(ref *SchedulerRef) func() bool {
			ref.SetUpdatedAt(time.Time{})
			begun := ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 0)
			return func() bool { return begun && ref.FinishRefreshForAccountGeneration(NewScheduler(page), true, 0) }
		},
	} {
		for _, since := range []bool{true, false} {
			ref := NewSchedulerRef(NewScheduler([]Score{seen("a", 0.5, 0, time.Now())}))
			if !since {
				ref.MarkExhausted(account.ProviderClaude, "a", "")
			}
			publish := begin(ref)
			if since {
				ref.MarkExhausted(account.ProviderClaude, "a", "")
			}
			published := publish()
			if held := ref.Get().Exhausted(account.ProviderClaude, "a"); !published || held != since {
				t.Errorf("%s, refused since it began %v: published %v, and held back %v", how, since, published, held)
			}
		}
	}
}

// The accounts are read anew when one comes or goes. What is known of the others is old then and not gone, so no turn waits for a
// page (PATCHES §44). What was held against the one that went goes with it, or it comes back refused.
func TestAnAccountThatComesOrGoes(t *testing.T) {
	ref := NewSchedulerRef(NewScheduler([]Score{seen("stays", 0.9, 0, time.Now()), seen("goes", 0.9, 0, time.Now())}))
	for _, id := range []string{"stays", "goes"} {
		ref.MarkExhausted(account.ProviderClaude, id, "")
	}
	ref.AdvanceAccountGenerationWithAccounts(1, []account.Account{oauth(account.ProviderClaude, "stays")})
	if !ref.Stale(time.Minute) || !ref.Scored() {
		t.Errorf("after a reload the readings are due again: %v, and serve until then: %v", ref.Stale(time.Minute), ref.Scored())
	}
	for id, want := range map[string]bool{"stays": true, "goes": false} {
		if ref.Get().Exhausted(account.ProviderClaude, id) != want {
			t.Errorf("the refusal of the one that %s stands: %v", id, !want)
		}
	}
	// An owner keeps a share by the name that he sees: an account's id says nothing to him. The next page does not forget it.
	shown := oauth(account.ProviderClaude, "stays")
	shown.Email, shown.Label = "me@example.com", "Work [max]"
	ref.AdvanceAccountGenerationWithAccounts(2, []account.Account{shown})
	ref.Set(NewScheduler([]Score{claudeSeat("stays", limit{}, limit{50, 100 * time.Hour}, limit{50, 100 * time.Hour}, time.Now())}))
	for _, name := range []string{"stays", "Me@example.com", "work [max]", "Work"} {
		if verdict := ref.Get().WithReserves(map[string]float64{name: 0.9}).NewSessionVerdict(account.ProviderClaude, "stays", time.Now()); verdict.Reason != VerdictHoldout {
			t.Errorf("a share that is kept of %q: %+v, want it held", name, verdict)
		}
	}
	if ref.SetUpdatedAt(time.Time{}); ref.Scored() || (&SchedulerRef{}).Scored() {
		t.Error("turns go by readings that somebody has thrown away, or that nobody ever made")
	}
	// And from then on no turn waits, though the next page could not be read.
	first := &SchedulerRef{}
	if first.Set(NewScheduler(nil)); !first.Scored() {
		t.Error("each turn waits for a page, though there is one")
	}
	if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 2) || !ref.FinishRefreshForAccountGeneration(Scheduler{}, false, 2) || !ref.Scored() {
		t.Error("each turn waits for a page that cannot be read")
	}
}

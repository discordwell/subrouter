package selectacct

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/account"
)

// "Selected model is at capacity" is about one model in one tier, and moves a warm chat only the second time in a row
// (the owner, 2026-09-28). A turn that is served ends the row for the model, in each tier. A socket, whose tier comes later, sees
// all of them.
func TestWhatAFailureForCapacitySays(t *testing.T) {
	synctest.Test(t, whatAFailureForCapacitySays)
}

func whatAFailureForCapacitySays(t *testing.T) {
	const codex = account.ProviderCodex
	ref := NewSchedulerRef(NewScheduler(nil))
	fails := func(provider account.Provider, model, tier string) int {
		return ref.MarkCapacityReasonUntil(provider, "a", model, tier, "", time.Now().Add(time.Minute))
	}
	check := func(when string, want map[[2]string]int) {
		t.Helper()
		for at, n := range want {
			if got := ref.CapacityMarks(codex, at[0], at[1])[ScoreKey(codex, "a")]; got != n {
				t.Errorf("%s: %d failures of %s, want %d", when, got, at, n)
			}
		}
	}
	fails(codex, "gpt-6", "priority")
	time.Sleep(2 * time.Minute)
	check("once it has passed", map[[2]string]int{{"gpt-6", "priority"}: 0})
	fails(account.ProviderClaude, "gpt-6", "") // one address may be an account of both
	for i, model := range []string{"gpt-6", "GPT-6"} {
		n := fails(codex, model, "priority")
		moves := NewScheduler(nil).WithCapacityMarks(ref.CapacityMarks(codex, "gpt-6", "priority")).CapacityEvicting(codex, "a")
		if n != i+1 || moves != (i == 1) {
			t.Errorf("failure %d is counted as %d, and moves the chats: %v", i+1, n, moves)
		}
	}
	fails(codex, "gpt-6-mini", "")
	check("after two", map[[2]string]int{{"gpt-6", "priority"}: 2, {"gpt-6", ""}: 0, {"gpt-6", CapacityAnyTier}: 2, {"gpt-6-mini", "auto"}: 1})
	ref.ClearCapacity(codex, "a", "gpt-6")
	check("after a turn that was served", map[[2]string]int{{"gpt-6", CapacityAnyTier}: 0, {"gpt-6-mini", ""}: 1})
}

// An account that has just failed a turn for that gets the next one after all others that can take it: before the week that rolls
// first, which would have it, and before a place that a machine has there. One that is spent comes after it still.
func TestAFullAccountComesAfterTheOthers(t *testing.T) {
	now := time.Now()
	for _, full := range []bool{false, true} {
		for name, c := range map[string]struct {
			s    Scheduler
			with string // the account that gets the turn once the first is full
		}{
			"its week rolls first": {onBudget(ScoreFromLimitWindowsAt("first", 0, codexWindows(50, 12*3600), now), ScoreFromLimitWindowsAt("other", 0, codexWindows(40, 6*24*3600), now)), "other"},
			"a machine has a place on it": {onBudget(ScoreFromLimitWindowsAt("first", 0, codexWindows(40, 6*24*3600), now), ScoreFromLimitWindowsAt("other", 0, codexWindows(50, 12*3600), now)).
				WithMachine("me", fakeMachines{bindings: map[string][]string{"first": {"me"}}}), "other"},
			"the other one is spent": {onBudget(ScoreFromLimitWindowsAt("first", 0, codexWindows(50, 12*3600), now), ScoreFromLimitWindowsAt("other", 0, codexWindows(100, 3600), now)), "first"},
		} {
			want := "first"
			if full {
				c.s, want = c.s.WithCapacityMarks(map[string]int{ScoreKey("", "first"): 1}), c.with
			}
			if got := pickID(t, c.s, accts("other", "first")...); got != want {
				t.Errorf("%s, full %v: %s gets the turn, want %s", name, full, got, want)
			}
		}
	}
}

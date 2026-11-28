package proxy

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §112 on facts: fewer accounts are chosen for their Fable meter, and
// only ones whose week can outlast it.

// fableIncident is the pool of 2026-11-28, in invented names: fabled holds a
// Fable reset good for months, with week and fable left and 31 hours to its
// roll, among 24 other accounts burning their Fable meters at 3.9. The pool's
// Fable need is yes, and at its whole demand fabled reaches its Fable limit
// within two hours, where a claim adds about 0.7 of a week.
func fableIncident(week, fable float64, change func(*choiceAccount)) []choiceAccount {
	holder := choiceAccount{id: "fabled", kind: accounts.ResetKindClaudeFable, week: week, fable: fable, toRoll: 31 * time.Hour,
		expires: 100 * burnDay, fableBurn: 3.9}
	if change != nil {
		change(&holder)
	}
	out := []choiceAccount{holder}
	for i := range 24 {
		out = append(out, choiceAccount{id: fmt.Sprintf("other%02d", i), week: 0.5, fable: 0.5, toRoll: 100 * time.Hour, fableBurn: 3.9})
	}
	return out
}

// 1, the incident. A Fable holder with 7% of its week and 49% of its Fable
// meter left is not chosen: its week would run out first, and every session
// sent there would be moved when it did. The same account with 49% of its
// week left is chosen, so the week is what decides.
func TestAFableHolderWhoseWeekWouldRunOutFirstIsNotChosen(t *testing.T) {
	wantChosen(t, "calibration: as much week left as Fable", choose(choiceNow, resetCodexHold{}, fableIncident(0.49, 0.49, nil)...),
		selectacct.ResetChoiceFable, "fabled")

	got := choose(choiceNow, resetCodexHold{}, fableIncident(0.07, 0.49, nil)...)
	wantChosen(t, "7% of its week and 49% of its Fable meter", got, selectacct.ResetChoiceFable)
	wantWords(t, "7% of its week and 49% of its Fable meter", got.why["fabled"],
		"its week would run out before its Fable meter", "7.0% of its week", "49.0% of its Fable meter")
}

// 2 to 5. A Fable holder is chosen only when its week is read and has at
// least as much left as its Fable meter: one to one, with nothing to tune.
func TestAFableHolderIsChosenOnlyWithAsMuchOfItsWeekLeftAsOfItsFableMeter(t *testing.T) {
	for _, c := range []struct {
		what        string
		week, fable float64
		unread      bool
		chosen      bool
		words       []string
	}{
		{what: "its week 100% used", week: 0, fable: 0.52, words: []string{"its week would run out before its Fable meter", "0.0% of its week"}},
		{what: "half its week and 60% of its Fable meter", week: 0.5, fable: 0.6, words: []string{"50.0% of its week", "60.0% of its Fable meter"}},
		{what: "10% of its week and 5% of its Fable meter", week: 0.1, fable: 0.05, chosen: true},
		{what: "nothing used on either meter", week: 1, fable: 1, chosen: true},
		{what: "its week not read", fable: 0.49, unread: true, words: []string{"its week is not read"}},
	} {
		got := choose(choiceNow, resetCodexHold{}, fableIncident(c.week, c.fable, func(a *choiceAccount) { a.weekUnread = c.unread })...)
		if !c.chosen {
			wantChosen(t, c.what, got, selectacct.ResetChoiceFable)
			wantWords(t, c.what, got.why["fabled"], c.words...)
			continue
		}
		wantChosen(t, c.what, got, selectacct.ResetChoiceFable, "fabled")
	}
}

// A chosen Fable holder whose week falls behind its Fable meter is dropped at
// once: that is no pause in the pool's need, so it keeps no place (§96).
func TestAFableChoiceWhoseWeekFallsBehindKeepsNoPlace(t *testing.T) {
	p := &gapPasses{}
	wantChosen(t, "before", p.pass(choiceNow, nil, fableIncident(0.5, 0.49, nil)...), selectacct.ResetChoiceFable, "fabled")
	got := p.pass(choiceNow.Add(minutes(5)), nil, fableIncident(0.4, 0.45, nil)...)
	wantChosen(t, "its week behind", got, selectacct.ResetChoiceFable)
	wantWords(t, "its week behind", got.why["fabled"], "its week would run out before its Fable meter")
	if strings.Contains(got.why["fabled"], "keeps its place") || len(p.gaps) != 0 {
		t.Fatalf("its week behind, fabled keeps a place: %s (gaps %v)", got.why["fabled"], p.gaps)
	}
}

// 6. Inside its expiry window the holder of the incident is chosen as every
// holder is: the reset is lost at its date.
func TestInsideTheExpiryWindowAFableHolderIsChosenWhateverItsWeek(t *testing.T) {
	got := choose(choiceNow, resetCodexHold{}, fableIncident(0.07, 0.49, func(a *choiceAccount) { a.expires = 20 * time.Hour })...)
	wantChosen(t, "inside its window", got, selectacct.ResetChoiceFable, "fabled")
	wantWords(t, "inside its window", got.chosen["fabled"].Why, "is inside its expiry window")
}

func setFableChoicesForTest(t *testing.T, n int) {
	t.Helper()
	prev := FableChoices()
	SetFableChoices(n)
	t.Cleanup(func() { SetFableChoices(prev) })
}

// fableHolders are three accounts whose next reset is a Fable reset, each
// with 60% of its week and 30% of its Fable meter left, rolling in 150, 100
// and 60 hours, among three others, all burning their Fable meters at rate:
// at 1.1 each reaches its Fable limit in 7.6 hours, where a claim adds 0.93,
// 0.60 and 0.34 of a week.
func fableHolders(rate float64, change func(*choiceAccount)) []choiceAccount {
	var out []choiceAccount
	for _, hours := range []int{150, 100, 60} {
		a := choiceAccount{id: fmt.Sprintf("f%d", hours), kind: accounts.ResetKindClaudeFable, week: 0.6, fable: 0.3,
			toRoll: time.Duration(hours) * time.Hour, expires: 100 * burnDay, fableBurn: rate}
		if change != nil {
			change(&a)
		}
		out = append(out, a)
	}
	for i := range 3 {
		out = append(out, choiceAccount{id: fmt.Sprintf("other%d", i), week: 0.5, fable: 0.5, toRoll: 100 * time.Hour, fableBurn: rate})
	}
	return out
}

// passesF150 puts f100's roll 200 hours away, so a claim at its wall adds
// more than f150's.
func passesF150(a *choiceAccount) {
	if a.id == "f100" {
		a.toRoll = 200 * time.Hour
	}
}

// 7. Of three Fable holders that qualify, the default chooses one, the one
// whose claim adds the most, and the other two say the cap left them out. At
// 2 two are chosen, in order; at 0 none; at 64 all three, as before §112.
func TestAtMostOneAccountIsChosenForItsFableMeterByDefault(t *testing.T) {
	got := choose(choiceNow, resetCodexHold{}, fableHolders(1.1, nil)...)
	wantChosen(t, "the default", got, selectacct.ResetChoiceFable, "f150")
	wantWords(t, "the default", got.chosen["f150"].Why, "a claim there adds 0.93 of a week")
	for _, id := range []string{"f100", "f60"} {
		wantWords(t, "the default", got.why[id], "this daemon chooses at most 1 of its accounts for the Fable meter", "(SUBROUTER_FABLE_CHOICES=1)")
	}

	setFableChoicesForTest(t, 2)
	got = choose(choiceNow, resetCodexHold{}, fableHolders(1.1, nil)...)
	wantChosen(t, "at 2", got, selectacct.ResetChoiceFable, "f150", "f100")
	wantWords(t, "at 2", got.why["f60"], "at most 2 of its accounts", "(SUBROUTER_FABLE_CHOICES=2)")

	setFableChoicesForTest(t, 0)
	got = choose(choiceNow, resetCodexHold{}, fableHolders(1.1, nil)...)
	wantChosen(t, "at 0", got, selectacct.ResetChoiceFable)
	for _, id := range []string{"f150", "f100", "f60"} {
		wantWords(t, "at 0", got.why[id], "this daemon chooses no account for the Fable meter outside the expiry window (SUBROUTER_FABLE_CHOICES=0)")
	}

	setFableChoicesForTest(t, 64)
	wantChosen(t, "at 64", choose(choiceNow, resetCodexHold{}, fableHolders(1.1, nil)...), selectacct.ResetChoiceFable, "f150", "f100", "f60")
}

// 8. The account chosen for its Fable meter keeps its choice on a later pass
// when another's claim comes to add more, as a Codex account does; once it
// stops qualifying, the next pass chooses the one that adds the most.
func TestTheAccountChosenForItsFableMeterKeepsItUntilItStopsQualifying(t *testing.T) {
	p := &gapPasses{}
	wantChosen(t, "first", p.pass(choiceNow, nil, fableHolders(1.1, nil)...), selectacct.ResetChoiceFable, "f150")
	wantChosen(t, "calibration: chosen afresh, f100 adds the most",
		(&gapPasses{}).pass(choiceNow.Add(minutes(5)), nil, fableHolders(1.1, passesF150)...), selectacct.ResetChoiceFable, "f100")

	for _, later := range []time.Duration{minutes(5), 6 * time.Hour} {
		kept := p.pass(choiceNow.Add(later), nil, fableHolders(1.1, passesF150)...)
		wantChosen(t, "f100 passes it "+later.String()+" on", kept, selectacct.ResetChoiceFable, "f150")
		wantWords(t, "the one passed", kept.why["f100"], "an account already chosen, or one whose claim adds more, comes first")
	}

	stopped := p.pass(choiceNow.Add(7*time.Hour), nil, fableHolders(1.1, func(a *choiceAccount) {
		passesF150(a)
		if a.id == "f150" {
			a.week = 0.2
		}
	})...)
	wantChosen(t, "f150 stops qualifying", stopped, selectacct.ResetChoiceFable, "f100")
	wantWords(t, "f150 stops qualifying", stopped.why["f150"], "its week would run out before its Fable meter")
}

// The place a Fable choice keeps through a gap in the pool's need (§96) is
// the one place the cap allows: back 20 minutes into the gap it is chosen
// again, and f100, whose claim now adds more, is not chosen beside it.
func TestAFableChoiceBackFromAGapInNeedTakesTheOnePlace(t *testing.T) {
	p := &gapPasses{}
	wantChosen(t, "before the gap", p.pass(choiceNow, nil, fableHolders(1.1, nil)...), selectacct.ResetChoiceFable, "f150")
	gap := p.pass(choiceNow.Add(minutes(5)), nil, fableHolders(0.5, nil)...)
	wantChosen(t, "during the gap", gap, selectacct.ResetChoiceFable)
	wantWords(t, "during the gap", gap.why["f150"], "the pool does not need its saved resets on the Claude Fable", "it keeps its place until")

	back := p.pass(choiceNow.Add(minutes(25)), nil, fableHolders(1.1, passesF150)...)
	wantChosen(t, "back 20 minutes into the gap", back, selectacct.ResetChoiceFable, "f150")
	wantWords(t, "back in its place", back.chosen["f150"].Why, "it keeps the place it had before the pool's need paused")
	wantWords(t, "the one worth more", back.why["f100"], "(SUBROUTER_FABLE_CHOICES=1)")
}

// 9. With no account chosen for Fable, a week holder and a Codex account are
// chosen as they are with the default: the cap counts Fable choices only.
func TestWeekAndCodexChoicesAreTheSameWithNoFableChoices(t *testing.T) {
	week := append([]choiceAccount{{id: "held", kind: accounts.ResetKindClaudeWeek, week: 0.3, fable: 0.8, toRoll: 100 * time.Hour,
		expires: 17 * burnDay, weekBurn: 1.2}}, spares(1.2, 3)...)
	pool := append(append(week, codexHolders(nil)...), fableHolders(1.1, nil)...)
	before := choose(choiceNow, resetCodexHold{}, pool...)
	wantChosen(t, "calibration: the default", before, selectacct.ResetChoiceFable, "f150")

	setFableChoicesForTest(t, 0)
	got := choose(choiceNow, resetCodexHold{}, pool...)
	wantChosen(t, "at 0", got, selectacct.ResetChoiceFable)
	wantChosen(t, "at 0", got, selectacct.ResetChoiceWeek, "held")
	wantChosen(t, "at 0", got, selectacct.ResetChoiceCodexWeek, "c150")
	for _, id := range []string{"held", "c150"} {
		if got.chosen[id] != before.chosen[id] {
			t.Fatalf("%s at 0 is %+v, with the default %+v", id, got.chosen[id], before.chosen[id])
		}
	}
	if got.hold != before.hold {
		t.Fatalf("the Codex hold at 0 is %+v, with the default %+v", got.hold, before.hold)
	}
}

// A Fable holder inside its expiry window is chosen whatever the cap and does
// not count against it: with f60's reset ending in 20 hours, f60 is chosen
// first and f150 takes the one place; at 0, f60 alone is chosen.
func TestAFableHolderInsideItsExpiryWindowIsChosenWhateverTheCap(t *testing.T) {
	soon := func(a *choiceAccount) {
		if a.id == "f60" {
			a.expires = 20 * time.Hour
		}
	}
	got := choose(choiceNow, resetCodexHold{}, fableHolders(1.1, soon)...)
	wantChosen(t, "the default", got, selectacct.ResetChoiceFable, "f60", "f150")
	wantWords(t, "the default", got.chosen["f60"].Why, "is inside its expiry window")
	wantWords(t, "the default", got.why["f100"], "(SUBROUTER_FABLE_CHOICES=1)")

	setFableChoicesForTest(t, 0)
	wantChosen(t, "at 0", choose(choiceNow, resetCodexHold{}, fableHolders(1.1, soon)...), selectacct.ResetChoiceFable, "f60")
}

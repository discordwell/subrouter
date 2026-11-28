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

package selectacct

import (
	"reflect"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// PATCHES §118: an account holds back (1 - Fable used) x half its week for
// Fable, and an Opus or Sonnet turn goes to an account at or under that line
// only when every account that can take it is.

func setFableWeekHoldForTest(t *testing.T, on bool) {
	t.Helper()
	prev := FableWeekHoldOn()
	SetFableWeekHold(on)
	t.Cleanup(func() { SetFableWeekHold(prev) })
}

const holdRoll = int64(100 * 3600)

// holdPair is the rule's smallest case. held has 48% of its week left and its
// Fable meter untouched, so it holds back 50% and is under its line. free has
// 20% left and 70% of its Fable meter used, so it holds back 15% and has room.
// Ranked on pace alone, with §65's preference, held leads (0.48 against 0.20
// x 1.7 = 0.34).
func holdPair(now time.Time) (held, free Score, accts []account.Account) {
	held = fableScore(now, "held", fableMeterWindows(52, 0, holdRoll, holdRoll))
	free = fableScore(now, "free", fableMeterWindows(80, 70, holdRoll, holdRoll))
	return held, free, []account.Account{claudeOAuth("held"), claudeOAuth("free")}
}

func claudeOAuth(id string) account.Account {
	return account.Account{ID: id, Provider: account.ProviderClaude, AuthMode: account.AuthModeOAuth}
}

func TestAnOpusOrSonnetTurnGoesToAnAccountAboveItsFableLine(t *testing.T) {
	setFableWeekHoldForTest(t, true)
	now := time.Now()
	held, free, accts := holdPair(now)
	for _, model := range []string{"claude-opus", "claude-sonnet"} {
		scheduler := NewScheduler([]Score{held, free}).ForModel(model)
		got := explainedFirst(t, scheduler, accts...)
		if got.Account.ID != "free" || got.Reason != reasonFableHeld || !got.Usable {
			t.Fatalf("%s: first %s (%q, usable %v); want free, %q", model, got.Account.ID, got.Reason, got.Usable, reasonFableHeld)
		}
		if !scheduler.FableHeld(account.ProviderClaude, "held") || scheduler.FableHeld(account.ProviderClaude, "free") {
			t.Fatalf("%s: FableHeld held=%v free=%v; want true, false", model,
				scheduler.FableHeld(account.ProviderClaude, "held"), scheduler.FableHeld(account.ProviderClaude, "free"))
		}
		if kept, ok := scheduler.FableHoldKeptOff(accts); !ok || kept.ID != "held" {
			t.Fatalf("%s: FableHoldKeptOff = %s, %v; want held", model, kept.ID, ok)
		}
	}
	setFableWeekHoldForTest(t, false)
	if got := explainedFirst(t, NewScheduler([]Score{held, free}).ForModel("claude-opus"), accts...); got.Account.ID != "held" {
		t.Fatalf("with the switch off an Opus turn goes to %s; want held, as before §118", got.Account.ID)
	}
}

// Rule 7: a Fable turn, a Haiku turn and every unscoped view rank exactly as
// with the switch off.
func TestTheFableLineLeavesFableHaikuAndUnscopedRankingsAlone(t *testing.T) {
	now := time.Now()
	held, free, accts := holdPair(now)
	for _, model := range []string{"claude-fable", "claude-haiku", ""} {
		explain := func(on bool) []Explanation {
			setFableWeekHoldForTest(t, on)
			explained, err := NewScheduler([]Score{held, free}).ForModel(model).Explain(accts)
			if err != nil {
				t.Fatal(err)
			}
			for i := range explained {
				explained[i].Score.fableHoldBinds = false
			}
			return explained
		}
		with, without := explain(true), explain(false)
		if !reflect.DeepEqual(with, without) {
			t.Fatalf("%q: the ranking changed with the switch on:\n%+v\nwant\n%+v", model, with, without)
		}
		setFableWeekHoldForTest(t, true)
		if NewScheduler([]Score{held, free}).ForModel(model).FableHeld(account.ProviderClaude, "held") {
			t.Fatalf("%q: held is held for Fable on a turn the line does not bind", model)
		}
	}
}

// Rule 2: the line never refuses. Alone among the accounts that can take the
// turn, a held account takes it, and it still outranks an account that
// cannot take a new session.
func TestAHeldAccountTakesTheTurnWhenNoOtherCan(t *testing.T) {
	setFableWeekHoldForTest(t, true)
	now := time.Now()
	held, _, _ := holdPair(now)
	spent := fableScore(now, "spent", fableMeterWindows(100, 70, holdRoll, holdRoll))
	floored := fableScore(now, "floored", fableMeterWindows(80, 70, holdRoll, holdRoll))
	floored.ShortHeadroom = 0.02
	accts := []account.Account{claudeOAuth("spent"), claudeOAuth("floored"), claudeOAuth("held")}
	scheduler := NewScheduler([]Score{held, spent, floored}).ForModel("claude-opus")
	picked, err := scheduler.Pick(accts)
	if err != nil || picked.ID != "held" {
		t.Fatalf("Pick = %s, %v; want held", picked.ID, err)
	}
	if verdict := scheduler.NewSessionVerdict(account.ProviderClaude, "held", now); !verdict.Eligible || !verdict.FableHeld || verdict.Reason != VerdictEligible {
		t.Fatalf("held's verdict %+v; want eligible, fable_held", verdict)
	}
	if _, ok := scheduler.FableHoldKeptOff(accts); ok {
		t.Fatal("FableHoldKeptOff reports a turn the held account took")
	}
}

// Rule 4: missing is unknown, never empty. No Fable window, the unused
// placeholder (no reset time), an elapsed reading and a spent meter hold
// nothing; a read untouched meter holds half the week.
func TestOnlyAReadUnspentFableMeterHoldsWeek(t *testing.T) {
	setFableWeekHoldForTest(t, true)
	now := time.Now()
	elapsed := fableMeterWindows(60, 20, holdRoll, holdRoll)
	for i := range elapsed {
		if elapsed[i].Name == "oauth-apps-weekly" {
			elapsed[i].ResetAt = now.Add(-time.Minute)
		}
	}
	cases := []struct {
		name    string
		windows []LimitWindow
		hold    float64
	}{
		{"no Fable window", fableMeterWindows(60, 0, holdRoll, holdRoll)[:2], 0},
		{"the unused placeholder", fableMeterWindows(60, 0, holdRoll, 0), 0},
		{"an elapsed reading", elapsed, 0},
		{"a spent meter", fableMeterWindows(60, 100, holdRoll, holdRoll), 0},
		{"a read untouched meter", fableMeterWindows(60, 0, holdRoll, holdRoll), 0.5},
		{"a meter 60% used", fableMeterWindows(60, 60, holdRoll, holdRoll), 0.2},
	}
	for _, tc := range cases {
		score := fableScore(now, "a", tc.windows)
		if diff := score.FableWeekHold - tc.hold; diff > 1e-9 || diff < -1e-9 {
			t.Fatalf("%s: FableWeekHold %v; want %v", tc.name, score.FableWeekHold, tc.hold)
		}
		held := NewScheduler([]Score{score}).ForModel("claude-opus").FableHeld(account.ProviderClaude, "a")
		if want := tc.hold >= 0.4; held != want {
			t.Fatalf("%s: with 40%% of the week left FableHeld = %v; want %v", tc.name, held, want)
		}
	}
}

// The line sits above the owner's reserve, which stops Fable turns too: an
// account with 55% of its week left and an untouched meter is held behind a
// 10% reserve (line 60%) and not without one (line 50%).
func TestTheFableLineSitsAboveTheOwnersReserve(t *testing.T) {
	setFableWeekHoldForTest(t, true)
	now := time.Now()
	score := fableScore(now, "owner", fableMeterWindows(45, 0, holdRoll, holdRoll))
	scheduler := NewScheduler([]Score{score}).ForModel("claude-opus")
	if scheduler.FableHeld(account.ProviderClaude, "owner") {
		t.Fatal("held without a reserve at 55% left; the line is at 50%")
	}
	if !scheduler.WithReserves(map[string]float64{"owner": 0.10}).FableHeld(account.ProviderClaude, "owner") {
		t.Fatal("not held behind a 10% reserve at 55% left; the line is at 60%")
	}
}

// Rule 6: the line lifts where the router spends the week on purpose -- the
// 24h roll window, a week-reset holder's early burndown, an account chosen to
// run its week to its limit -- and an account held outside the roll window
// takes Opus inside it, so no week is left at the roll for the line's sake.
// An early burndown on the account's pace does not lift it.
func TestTheFableLineLiftsWhereTheRouterSpendsTheWeek(t *testing.T) {
	setFableWeekHoldForTest(t, true)
	setResetHoldPriorityForTest(t, true)
	setEarlyDrainForTest(t, true)
	now := time.Now()
	opus := func(score Score, decorate func(Scheduler) Scheduler) bool {
		scheduler := NewScheduler([]Score{score}).ForModel("claude-opus")
		if decorate != nil {
			scheduler = decorate(scheduler)
		}
		return scheduler.FableHeld(account.ProviderClaude, score.AccountID)
	}
	// 30% of the week left, Fable 20% used: the line is at 40%.
	steady := fableScore(now, "a", fableMeterWindows(70, 20, holdRoll, holdRoll))
	if !opus(steady, nil) {
		t.Fatal("calibration: the steady account is not held")
	}
	rolling := fableScore(now, "a", fableMeterWindows(70, 20, 20*3600, 20*3600))
	if opus(rolling, nil) {
		t.Fatal("held 20 hours before its roll; the roll window lifts the line")
	}
	reset := fableScore(now, "a", fableMeterWindows(80, 20, holdRoll, holdRoll))
	reset.ResetHeldUntil = now.Add(48 * time.Hour)
	if opus(reset, nil) {
		t.Fatal("held in a week-reset holder's early burndown")
	}
	chosen := func(s Scheduler) Scheduler {
		return s.WithResetChoices(chooseFor(ResetChoiceWeek, 1, account.ProviderClaude, "a"))
	}
	if opus(steady, chosen) {
		t.Fatal("held while chosen to run its week to its limit")
	}
	fableChosen := func(s Scheduler) Scheduler {
		return s.WithResetChoices(chooseFor(ResetChoiceFable, 1, account.ProviderClaude, "a"))
	}
	if !opus(steady, fableChosen) {
		t.Fatal("not held while chosen for its Fable meter, which the line protects")
	}
	idle := fableScore(now, "a", fableMeterWindows(70, 20, 50*3600, 50*3600))
	idlePace := func(s Scheduler) Scheduler {
		return s.withPaces(map[string]Pace{ScoreKey(account.ProviderClaude, "a"): {Measured: true}})
	}
	if burndown := NewScheduler([]Score{idle}).ForModel("claude-opus").withPaces(map[string]Pace{
		ScoreKey(account.ProviderClaude, "a"): {Measured: true}}).score(account.ProviderClaude, "a"); !burndown.inPaceBurndown(now) {
		t.Fatal("calibration: the idle account 50 hours before its roll is not in its pace burndown")
	}
	if !opus(idle, idlePace) {
		t.Fatal("not held in an early burndown on its pace; only the roll window lifts the line there")
	}

	// In the roll window the formerly held account drains for Opus too.
	other := fableScore(now, "b", fableMeterWindows(40, 100, holdRoll, holdRoll))
	rolling.AccountID = "a"
	scheduler := NewScheduler([]Score{rolling, other}).ForModel("claude-opus")
	if got := explainedFirst(t, scheduler, claudeOAuth("a"), claudeOAuth("b")); got.Account.ID != "a" {
		t.Fatalf("an Opus turn goes to %s (%q); want the account in its roll window", got.Account.ID, got.Reason)
	}
}

// Rule 5 on the ranking side: a peer's account carries its owner's FableHeld,
// and an Opus turn ranks it below an eligible peer account that is not held;
// a Fable turn does not.
func TestAPeersHeldAccountRanksBelowOnAnOpusTurn(t *testing.T) {
	setFableWeekHoldForTest(t, true)
	now := time.Now()
	peer := func(id string, weekly float64, held bool) Score {
		return Score{AccountID: id, Provider: account.ProviderClaude, Remote: true, Headroom: weekly, ShortHeadroom: 1,
			WeeklyHeadroom: weekly, WeeklyResetAt: now.Add(100 * time.Hour), Fresh: true,
			PeerVerdict: &NewSessionVerdict{Eligible: true, Reason: VerdictEligible, FableHeld: held}}
	}
	scores := []Score{peer("p-held", 0.6, true), peer("p-free", 0.3, false)}
	accts := []account.Account{claudeOAuth("p-held"), claudeOAuth("p-free")}
	if got := explainedFirst(t, NewScheduler(scores).ForModel("claude-opus"), accts...); got.Account.ID != "p-free" || got.Reason != reasonFableHeld {
		t.Fatalf("Opus: first %s (%q); want p-free, %q", got.Account.ID, got.Reason, reasonFableHeld)
	}
	if got := explainedFirst(t, NewScheduler(scores).ForModel("claude-fable"), accts...); got.Account.ID != "p-held" {
		t.Fatalf("Fable: first %s (%q); want p-held, the line does not bind", got.Account.ID, got.Reason)
	}
	setFableWeekHoldForTest(t, false)
	if got := explainedFirst(t, NewScheduler(scores).ForModel("claude-opus"), accts...); got.Account.ID != "p-held" {
		t.Fatalf("switch off: first %s; want p-held, ranked as before", got.Account.ID)
	}
}

// The owner publishes FableHeld only with its switch on.
func TestTheVerdictSaysFableHeldOnlyWithTheSwitchOn(t *testing.T) {
	now := time.Now()
	held, _, _ := holdPair(now)
	for _, on := range []bool{true, false} {
		setFableWeekHoldForTest(t, on)
		verdict := NewScheduler([]Score{held}).NewSessionVerdict(account.ProviderClaude, "held", now)
		if verdict.FableHeld != on || !verdict.Eligible {
			t.Fatalf("switch %v: verdict %+v; want fable_held %v and eligible", on, verdict, on)
		}
	}
}

// The line is read against the week as measured, not the week after the
// live debits of requests routed since: ten requests debit a fifth of the
// week, and a debited line would hold a busy account between readings and
// free it at the next one.
func TestTheFableLineReadsTheMeasuredWeekNotTheDebitedOne(t *testing.T) {
	setFableWeekHoldForTest(t, true)
	now := time.Now()
	// 60% of the week left over a line at 50%.
	measured := fableScore(now, "a", fableMeterWindows(40, 0, holdRoll, holdRoll))
	busy := ApplyLiveDebit(measured, 10)
	if busy.WeeklyHeadroom > measured.FableWeekHold || busy.WeeklyRemaining <= measured.FableWeekHold {
		t.Fatalf("calibration: debited week %v and measured week %v around a line at %v; want the debit under the line and the measurement over it",
			busy.WeeklyHeadroom, busy.WeeklyRemaining, measured.FableWeekHold)
	}
	if NewScheduler([]Score{busy}).ForModel("claude-opus").FableHeld(account.ProviderClaude, "a") {
		t.Fatal("an account with 60% of its week measured left over a line at 50% is held after ten routed requests; want it not held")
	}
}

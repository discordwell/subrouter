package selectacct

import "time"

// What kept Opus and Fable apart until 2026-12-22 (PATCHES §65, §103, §104,
// §118). Nothing asks this file since: the budget model places every chat, and it
// looks at the week alone for an Opus turn. The owner is asked whether Fable will
// be used a lot again. Until he answers, his rulings and the rules made of them
// stand here and in internal/proxy/fable_week_hold.go, and nowhere else.
//
// 2026-10-15 owner, on holding back week for Fable by a fixed share (§57, off
// since then, and gone): "Fable allocation isn't important anymore! Eventually
// anthropic will release a new fable and the fable weekly limit will matter again
// but for now it's all about the opus".
//
// 2026-11-12 and 2026-11-24 owner: route Opus and other non-Fable sessions onto
// accounts that are out of Fable but still have week left, so Fable headroom
// elsewhere is kept for Fable sessions.
//
// 2026-11-29 owner, asked "Hold back week for Fable? Opus would stay off the
// share of an account's week that its unspent Fable needs, whenever another
// account can take the turn": "1) yes".
//
// How it would stand inside the budget model, as budget that an Opus turn does
// not see:
//
//   - budget.Account knows the Fable meter, its size and what is left of it, so
//     nothing new has to be read or published, and a box's row says it too.
//   - Room(model) takes off, for a model that the Fable meter does not count, what
//     that meter still has: week.Left - Kept - fable.Left. Most and Loss go by the
//     same number, so an account at its Fable share is spent for Opus and open for
//     Fable. That is §118.
//   - "Whenever another account can take the turn": what is taken off must not refuse
//     a turn. So it is a Standing of its own, after Crowded and before Billed.
//   - An account without Fable takes nothing off. Its Room is larger and its budget
//     is lost no later, which is most of §65, §103 and §104. The rest is a tie: of
//     two that lose budget in the same hour, the one with less Fable left first.
//   - Nothing is taken off in the last day before the refill, nor with a reset
//     behind the week that is used next (ResetNext): both give the Fable back.
//   - A chat that runs stays where it is (the owner, 2026-12-23), so the leaving in
//     internal/proxy/fable_week_hold.go would not come back.

const (
	// claudeFableSliceOfWeekly is the share of the week a full Fable meter costs.
	// Measured: a Fable claim took a week from 100% to 42% used and the meter from
	// 116% to 0 (§64), and on 2026-11-30 the week rose 0.48 to 0.57 of what the
	// Fable meter rose on accounts that served almost only Fable.
	claudeFableSliceOfWeekly = 0.5
	// FableSpentPreferenceRatio is how much sooner an Opus turn took an account
	// whose Fable is spent (§65).
	FableSpentPreferenceRatio = 2.0
)

// FableSpentFactor is 1 for an account whose Fable is untouched or not known, and
// rises to FableSpentPreferenceRatio as it is spent.
func (s Score) FableSpentFactor() float64 {
	return 1 + (FableSpentPreferenceRatio-1)*s.FableSpent
}

// FableHeld reports whether the account has no more of its measured week than its
// owner keeps and its unspent Fable needs. A week that nobody measured holds
// nothing, nor does one in its last day, or one with a reset behind it that is
// used next. A peer's account is its holder's answer.
func (s Score) FableHeld(now time.Time) bool {
	if verdict, ok := s.peerVerdict(); ok {
		return verdict.FableHeld
	}
	rolls := s.WeeklyResetAt.Sub(now)
	if s.FableWeekHold <= 0 || s.WeeklyRemaining <= 0 || rolls > 0 && rolls <= claudeFinalDay || s.Budget != nil && s.Budget.ResetNext {
		return false
	}
	return s.WeeklyRemaining <= s.Reserve+s.FableWeekHold
}

// claudeFableWeekHold is Score.FableWeekHold: (1 - used) x claudeFableSliceOfWeekly,
// read off the window that claudeFableMeterSpent reads. Only a meter that was read
// holds anything. The placeholder that the proxy adds when nothing gave a Fable
// figure has no reset time, and a real reading always has one.
func claudeFableWeekHold(windows []LimitWindow, now time.Time) float64 {
	read, used := false, 0.0
	for _, window := range windows {
		if limitWindowModelKey(window) != claudeFablePoolKey || !isWeeklyWindow(window) || !liveWindow(window, now) ||
			copiesAccountWindow(window, windows) || (window.ResetAfterSeconds <= 0 && window.ResetAt.IsZero()) {
			continue
		}
		read = true
		used = max(used, clampPercent(window.UsedPercent)/100)
	}
	if !read {
		return 0
	}
	return (1 - used) * claudeFableSliceOfWeekly
}

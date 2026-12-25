package budget

import (
	"cmp"
	"slices"
	"time"
)

// Due is budget of an account that is lost at a moment, as far as nobody has spent
// it by then. Weeks are of the provider's standard account.
type Due struct {
	ID    string    `json:"id"`
	At    time.Time `json:"at"`
	Weeks float64   `json:"weeks"`
}

// Dues is the account's budget by deadline, as far as its saved resets reach. A
// reset gives back only what was spent, so what is there when it expires is lost as
// at a roll: what is left now by the first of these moments, and a whole week by
// each one after it, up to the roll that ends the last reset's week. A reset that
// starts a new window can be claimed at its very end, and spent for a window more.
func (a *Account) Dues() (dues []Due) {
	w := a.week()
	if a.Billed || w.Refills.IsZero() {
		return nil // no plan, or no clock yet
	}
	var deadlines []time.Time
	for _, r := range a.Resets {
		switch {
		case r.Model != "":
		case r.Restarts:
			dues = append(dues, Due{a.ID, r.Expires.Add(w.Window), w.Size})
		default:
			deadlines = append(deadlines, r.Expires)
		}
	}
	last := w.Refills
	for _, expires := range deadlines {
		for ; last.Before(expires); last = last.Add(w.Window) {
			deadlines = append(deadlines, last)
		}
	}
	deadlines = append(deadlines, last)
	slices.SortFunc(deadlines, time.Time.Compare)
	left := max(0, w.Left-a.Kept)
	for _, at := range deadlines {
		dues = append(dues, Due{a.ID, at, left})
		left = w.Size
	}
	return dues
}

// Pace is how fast the accounts that the same agents reach have to be spent for
// nothing to be lost, and what is lost as it is.
type Pace struct {
	// Needs is weeks an hour, Until the deadline that asks for so many.
	Needs  float64
	Until  time.Time
	Losses []Due
}

// PaceOf is the pace of accounts that lose dues, at a spending in weeks an hour
// that goes where budget is lost first, as the router sends it.
func PaceOf(spends float64, dues []Due, now time.Time) (p Pace) {
	dues = slices.Clone(dues)
	slices.SortStableFunc(dues, func(a, b Due) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.ID, b.ID)) })
	due, spent := 0.0, 0.0
	for _, d := range dues {
		hours := d.At.Sub(now).Hours()
		if hours <= 0 {
			continue
		}
		due += d.Weeks
		if needs := due / hours; needs > p.Needs {
			p.Needs, p.Until = needs, d.At
		}
		here := min(d.Weeks, max(0, spends*hours-spent))
		spent += here
		if d.Weeks -= here; percent(d.Weeks) > 0 {
			p.Losses = append(p.Losses, d)
		}
	}
	return p
}

// ModelDues is Dues for the model that a meter of the account counts: of what is left
// for it, and of the resets that give it back.
func (a *Account) ModelDues(m Meter, now time.Time) []Due {
	if m.Refills.IsZero() {
		m.Refills = now.Add(m.Window) // its clock starts with the next chat
	}
	m.Left = min(m.Left, max(0, a.week().Left-a.Kept))
	alone := Account{ID: a.ID, Meters: []Meter{m}}
	for _, r := range a.Resets {
		if r.Model == "" || r.Model == m.Model {
			r.Model = ""
			alone.Resets = append(alone.Resets, r)
		}
	}
	return alone.Dues()
}

// Scarcity is how far a model with meters of its own runs short, 0 to 1. Dues are
// what is left for it on all accounts that a chat can reach, and spends is how many
// weeks an hour its chats spent there in the last hours. It is nothing as long as
// most of what is left would be lost at that pace, so that other work has the whole
// week while the model is hardly used, and 1 once none would be. In between it
// rises evenly, so there is no edge at which the choice would flicker.
func Scarcity(spends float64, dues []Due, now time.Time) float64 {
	left, lost := 0.0, 0.0
	for _, due := range dues {
		if due.At.After(now) {
			left += due.Weeks
		}
	}
	if left <= 0 {
		return 0
	}
	for _, loss := range PaceOf(spends, dues, now).Losses {
		lost += loss.Weeks
	}
	return max(0, 1-2*lost/left)
}

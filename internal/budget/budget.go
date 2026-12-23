// Package budget decides which subscription a session spends and when a saved
// usage-limit reset is claimed.
//
// It goes by what the providers' last answers say, and by what a running session
// was measured to spend. It has no forecast, for neither demand nor the
// provider's next move is known.
// Budget that is lost first is spent first, and the week behind a saved reset
// is budget like any other. So a reset is claimed when its account is empty and
// that week is next in line, or when the reset is about to expire.
//
// A provider's differences are fields here, never branches: which model a meter
// counts, how long its window is, what a reset gives back and whether it starts
// a new window.
package budget

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"time"
)

// Account is one subscription as last read.
type Account struct {
	ID string
	// Meters are its limits, the week first. A session spends every meter that
	// counts its model.
	Meters []Meter
	// Resets are its saved resets, in the order the provider spends them.
	Resets []Reset
	// Sessions is how many run on it now.
	Sessions int
	// Kept is budget of the week its owner holds back now.
	Kept float64
	// Burn is what a running session spends on it an hour (Burned.PerSession),
	// zero when nobody has measured any.
	Burn float64
	// Cap is the most sessions the provider was found to serve on it, zero when
	// it has refused none lately.
	Cap int
	// Billed is an account that is paid for by use. Its one meter is what may
	// still be spent.
	Billed bool
}

// Meter is one limit. Budgets are in weeks of the provider's standard account.
type Meter struct {
	// Model is the only model it counts, "" when it counts every one.
	Model      string
	Size, Left float64
	Window     time.Duration
	// Refills is when it fills up for free, zero for a window that opens at its
	// first use.
	Refills time.Time
}

// Reset is a saved usage-limit reset. It is lost when it expires.
type Reset struct {
	Expires time.Time
	// Model is the only model whose spending it gives back, "" for all of it.
	Model string
	// Restarts is whether a claim starts a new window, in place of the free
	// refill that was due.
	Restarts bool
}

const (
	// DefaultBurn is what a running session is taken to spend an hour where
	// nobody measures it, as on Codex (PATCHES §72).
	DefaultBurn = 0.015
	// ClaudeBurn is what a Claude session is taken to spend an hour at a first
	// start. The accounts of two daemons had 0.006 to 0.012 in each of the six
	// hours to 2026-12-22T06Z, 0.0075 on average.
	ClaudeBurn = 0.0075
	// evidence is how many hours of running sessions a measured burn needs to
	// count as much as what is assumed without it. The meters move in whole
	// percents, and over ten hours one percent is 0.001 of a week an hour.
	evidence = 10
	// sessionHours is how long a running session is still expected to run. Of
	// those running at any moment on 2026-12-22, 82% ended within it.
	sessionHours = 2
	// A standard account takes usualSessions however far off its deadline is,
	// and up to MostSessions as it burns down. Both go by plan size, and this is
	// the one place to change them. The owner, 2026-12-21: "How about instead of 4 it could be 10
	// or 16 and then let's just do 16 and 64 because why not?"
	usualSessions = 16
	MostSessions  = 64
	// nearlySpent is the share under which a meter counts as spent. A claim at
	// the limit needs it (the owner, 2026-11-23).
	nearlySpent = 0.01
	// fastestWeek is how long a full week takes to spend: the fastest day on
	// record took one. A claim with less time than that gives less than a week,
	// which is the owner's rule of 2026-11-24 against claims in the last 24
	// hours before a refill.
	fastestWeek = 24 * time.Hour
	// ClaimLead is how long before its expiry a reset is claimed whatever is
	// left: time for six tries, ten minutes apart (PATCHES §142).
	ClaimLead = time.Hour
)

func (a *Account) week() Meter { return a.Meters[0] }

func (m Meter) counts(model string) bool { return m.Model == "" || m.Model == model }

// Burned is budget that sessions spent, and the hours they ran for, all of them
// added up.
type Burned struct {
	Spent float64 `json:"spent"`
	Hours float64 `json:"hours"`
}

// Enough reports whether what was measured counts for more than what is assumed
// without it.
func (b Burned) Enough() bool { return b.Hours >= evidence }

// PerSession is what one running session spends an hour, by what was measured
// and, as far as that is little, by what is assumed without it: what the pool's
// sessions spend for one account's, and what they spent last for the pool's.
func (b Burned) PerSession(assumed float64) float64 {
	return (b.Spent + evidence*assumed) / (b.Hours + evidence)
}

// use is what a running session is still expected to spend of the meter before
// it refills.
func (a *Account) use(m Meter, now time.Time) float64 {
	hours := float64(sessionHours)
	if !m.Refills.IsZero() {
		hours = min(hours, m.Refills.Sub(now).Hours())
	}
	return hours * a.burn()
}

func (a *Account) burn() float64 { return cmp.Or(a.Burn, DefaultBurn) }

// Room is what a session of model can still spend on the account now.
func (a *Account) Room(model string) float64 {
	room := a.week().Left - a.Kept
	for _, m := range a.Meters {
		if m.counts(model) {
			room = min(room, m.Left)
		}
	}
	return max(0, room)
}

// Most is how many sessions of model the account takes now, the running ones
// included. It is the usual number, until the account burns down. Then it is a
// target, one at least: as many as spend what is left just by the time it is
// lost. Sessions above the target stay where they are.
//
// An account burns down when the usual number would not finish it in time, and
// when that many would finish it before most of them end. In every state each
// meter has to last its sessions to their end, or to its refill, and the
// provider has to serve them.
func (a *Account) Most(model string, now time.Time) int {
	if a.Room(model) == 0 {
		return 0
	}
	w, target := a.week(), 0.0
	left := w.Left - a.Kept
	if lost := a.Loss(model, now).At; lost.After(now) {
		target = left / (a.burn() * lost.Sub(now).Hours())
	}
	most := usualSessions * w.Size
	if target > most || left < most*a.burn()*sessionHours {
		most = min(max(target, 1), MostSessions*w.Size)
	}
	for _, m := range a.Meters {
		if use := a.use(m, now); m.counts(model) && use > 0 {
			most = min(most, m.Left/use)
		}
	}
	if a.Cap > 0 {
		most = min(most, float64(a.Cap))
	}
	return int(math.Ceil(most))
}

// Loss is what becomes of an account's budget if nobody spends it.
type Loss struct {
	// Share of the week is gone At that time. At is zero for a week that has
	// not started, so such an account comes first: one session starts its clock
	// (the owner, 2026-11-22: it needs "some traffic as soon as possible").
	Share float64
	At    time.Time
	// Expiry is whether a saved reset expires then: it gives back only what
	// was spent, so what is left is what it cannot give. Otherwise the week
	// refills, and what is left is wiped.
	Expiry bool
	// StartBy is the last moment to start and still spend all of it, earlier
	// than At on an account that short windows slow down.
	StartBy time.Time
}

// Loss is the account's next loss for a session of model.
func (a *Account) Loss(model string, now time.Time) Loss {
	w := a.week()
	l := Loss{Share: w.Left / w.Size, At: w.Refills}
	if l.At.IsZero() && a.Sessions > 0 {
		// The session on it starts the week, whatever the last reading says.
		l.At = now.Add(w.Window)
	}
	for _, r := range a.Resets {
		if (r.Model == "" || r.Model == model) && r.Expires.Before(l.At) {
			l.At, l.Expiry = r.Expires, true
		}
	}
	l.StartBy = l.At
	if !l.At.IsZero() {
		l.StartBy = l.At.Add(-time.Duration(l.Share * float64(a.throttled(model))))
	}
	return l
}

// throttled is how long short windows make a full week take, however fast a
// session of model spends: a week of five full five-hour windows takes 25
// hours. It is zero without one.
func (a *Account) throttled(model string) time.Duration {
	w, slowest := a.week(), 0.0
	for _, m := range a.Meters {
		if m.counts(model) && m.Window < w.Window {
			slowest = max(slowest, w.Size/m.Size*float64(m.Window))
		}
	}
	return time.Duration(slowest)
}

// Gain is the share of its meter that a claim of the account's next reset adds
// now. One that starts a new window skips the wait to the free refill and wipes
// what is left, so it can cost budget.
func (a *Account) Gain(now time.Time) float64 {
	r, w := a.Resets[0], a.week()
	if r.Restarts {
		return float64(w.Refills.Sub(now))/float64(w.Window) - w.Left/w.Size
	}
	m := a.given(r)
	return min(m.Size-m.Left, w.Size-w.Left) / m.Size
}

// given is the meter a reset gives back.
func (a *Account) given(r Reset) Meter {
	for _, m := range a.Meters {
		if m.Model == r.Model && m.Window == a.week().Window {
			return m
		}
	}
	return a.week()
}

// claimable reports whether what the next reset gives back is spent, and a
// claim after the free refill would not give more.
func (a *Account) claimable(now time.Time) bool {
	if len(a.Resets) == 0 {
		return false
	}
	m := a.given(a.Resets[0])
	return m.Left < nearlySpent*m.Size && a.Gain(now) > 0 && a.usable(now) >= a.gainAfterRefill()
}

// usable is the part of Gain there is time to spend.
func (a *Account) usable(now time.Time) float64 {
	if a.Resets[0].Restarts {
		return a.Gain(now)
	}
	return min(a.Gain(now), a.spending(a.week().Refills.Sub(now)))
}

// gainAfterRefill is what the next reset would add if the free refill were
// spent first and the reset claimed then, before it expires.
func (a *Account) gainAfterRefill() float64 {
	r, w := a.Resets[0], a.week()
	spent := a.spending(r.Expires.Sub(w.Refills))
	if r.Restarts {
		return spent * (1 - float64(a.spendTime())/float64(w.Window))
	}
	return spent
}

// spending is the share of a full week that can be spent in d.
func (a *Account) spending(d time.Duration) float64 {
	return max(0, min(1, float64(d)/float64(a.spendTime())))
}

// spendTime is how long a full week takes on this account. The owner,
// 2026-12-22, of a five-hour window: it "limits how fast you can spend it
// down", which "changes the 12 hour rule to a 25 hour one".
func (a *Account) spendTime() time.Duration { return max(fastestWeek, a.throttled("")) }

// claimed is the account once its next reset is claimed.
func (a *Account) claimed(now time.Time) *Account {
	r, out := a.Resets[0], *a
	out.Resets, out.Meters = a.Resets[1:], slices.Clone(a.Meters)
	for i := range out.Meters {
		m := &out.Meters[i]
		if r.Model != "" && r.Model != m.Model {
			continue
		}
		m.Left = m.Size
		switch {
		case m.Window < a.week().Window:
			m.Refills = time.Time{}
		case r.Restarts:
			m.Refills = now.Add(m.Window)
		}
	}
	return &out
}

// A Standing is how an account can take one more session.
type Standing int

const (
	// Open has budget its running sessions are not expected to use.
	Open Standing = iota
	// Unread has no current reading. It may have a full week or nothing, so it
	// comes after every account known to have room.
	Unread
	// Crowded has budget, but its running sessions are expected to use it.
	Crowded
	// Billed costs money from its first turn, so it comes after every plan.
	Billed
	// Spent has nothing for the model.
	Spent
)

func (s Standing) String() string {
	return [...]string{"open", "unread", "crowded", "billed", "spent"}[s]
}

// An Offer is an account as a place for one more session of a model. It is a
// function of that account and the moment alone, so offers sort in one order,
// and a peer's account is offered here as its holder would offer it.
type Offer struct {
	ID       string
	Standing Standing
	// Claim is whether the offer is the week behind the account's next reset,
	// which has to be claimed for the session.
	Claim bool
	Loss  Loss
	// Room is what the session could spend, Sessions who shares it.
	Room     float64
	Sessions int
	// double is whether the agent prefers the account (SeenHere).
	double bool
}

// SeenHere is the offer to an agent on the machine that chooses. An account of
// that machine's own counts double there. The owner, 2026-12-22: "The 2x
// priority is only for local system accounts ... all box accounts are
// considered the same." So does one whose saved reset expires first, wherever
// it is. The owner, 2026-10-15: "whether they're remote or on-laptop they're 2x
// the on-laptop".
func (o Offer) SeenHere(own bool) Offer {
	o.double = own || o.Loss.Expiry
	return o
}

// Offer is what the account holds for a session of model now, the week behind
// its next reset included.
func (a *Account) Offer(model string, now time.Time) Offer {
	o := a.Unclaimed(model, now)
	if o.Standing == Open || !a.claimable(now) || a.Resets[0].Model != "" && a.Resets[0].Model != model {
		return o
	}
	fresh := a.claimed(now)
	o.Standing, o.Claim, o.Room, o.Loss = Open, true, fresh.Room(model), fresh.Loss(model, now)
	if expires := a.Resets[0].Expires; expires.After(o.Loss.At) {
		// The week refills by itself first, and the reset can still be used
		// after that.
		o.Loss.At, o.Loss.StartBy, o.Loss.Expiry = expires, expires, true
	}
	return o
}

// Unclaimed is what the account holds for a session of model now with no
// claim, for a caller that cannot make one.
func (a *Account) Unclaimed(model string, now time.Time) Offer {
	o := Offer{ID: a.ID, Standing: Spent, Loss: a.Loss(model, now), Room: a.Room(model), Sessions: a.Sessions}
	switch {
	case a.Billed && o.Room > 0:
		o.Standing = Billed
	case a.Sessions < a.Most(model, now):
		o.Standing = Open
	case o.Room > 0:
		o.Standing = Crowded
	}
	return o
}

// Compare orders two offers, the better place first, and is 0 for two that are
// as good.
func Compare(x, y Offer, now time.Time) int {
	switch {
	case x.Standing != y.Standing:
		return cmp.Compare(x.Standing, y.Standing)
	case x.Standing == Unread, x.Standing == Billed:
		return cmp.Compare(x.Sessions, y.Sessions)
	case x.Standing == Crowded:
		each := func(o Offer) float64 {
			if o.double {
				o.Room *= 2
			}
			return o.Room / float64(o.Sessions+1)
		}
		return -cmp.Compare(each(x), each(y))
	}
	hour := func(o Offer) time.Duration { return o.Loss.StartBy.Round(time.Hour).Sub(now) }
	// To count double is to lose the budget in half the time. What is lost
	// within a day, which is what a week takes to spend, goes first wherever it
	// is (the owner, 2026-09-28).
	counted := func(o Offer) time.Duration {
		in := hour(o)
		if o.double && in > fastestWeek {
			in = max(in/2, fastestWeek)
		}
		return in
	}
	// Of two that lose budget in the same hour, the one that counts double goes
	// first. Then what is there goes before what has to be claimed, and the one
	// with less left goes first, so that it reaches its limit and the other
	// keeps its room.
	return cmp.Or(cmp.Compare(counted(x), counted(y)), last(y.double)-last(x.double),
		cmp.Compare(hour(x), hour(y)), last(x.Claim)-last(y.Claim), cmp.Compare(x.Room, y.Room))
}

func last(yes bool) int {
	if yes {
		return 1
	}
	return 0
}

// Place picks the account for a session of model, and reports false when none
// can take it.
func Place(pool []*Account, model string, now time.Time) (Offer, bool) {
	best := Offer{Standing: Spent}
	for _, a := range pool {
		o := a.Offer(model, now)
		if by := Compare(o, best, now); by < 0 || by == 0 && o.ID < best.ID {
			best = o
		}
	}
	return best, best.Standing != Spent
}

// Claim reports whether to claim the next reset of an account of the pool now,
// and why. Models are those there is work for.
//
//   - Reset through: at its limit, with its fresh week next in line, its
//     sessions stay with their caches (the owner, 2026-12-21: under 1% "so that
//     the account continues").
//   - Burn out: when something else is lost sooner they go there, and the claim
//     follows once they have left (the owner, same day: "burning that account
//     out, swapping away, and then resetting").
//   - Before the reset expires, whatever is left (the owner, same day: "we 100%
//     want to be claiming it right before expiration").
//
// When the week refills before the reset expires, the last two wait for that:
// what a claim adds is then what is spent afterwards.
func Claim(pool []*Account, a *Account, models []string, now time.Time) (why string, due bool) {
	if len(a.Resets) == 0 {
		return "", false
	}
	r := a.Resets[0]
	left, lapses := r.Expires.Sub(now), r.Expires.Before(a.week().Refills)
	switch {
	case lapses && left <= ClaimLead && a.Gain(now) >= nearlySpent:
		return fmt.Sprintf("its saved reset expires in %s and adds %s", hours(left), weeks(a.Gain(now))), true
	case !a.claimable(now):
		return "", false
	case lapses && a.Sessions == 0:
		return "it is empty, no session is on it, and its saved reset adds " + weeks(a.Gain(now)), true
	}
	for _, model := range models {
		if best, _ := Place(pool, model, now); best.Claim && best.ID == a.ID {
			return fmt.Sprintf("it is empty, nothing else is lost sooner, and its saved reset adds %s", weeks(a.Gain(now))), true
		}
	}
	return "", false
}

// Why says why a session goes to the account, or why it does not.
func (o Offer) Why(now time.Time) string {
	switch {
	case o.Standing == Spent:
		return "it has nothing left"
	case o.Standing == Unread:
		return "no current reading says what it has"
	case o.Standing == Billed:
		return "it is billed by use, and no plan can take the session"
	case o.Standing == Crowded:
		return fmt.Sprintf("its %d sessions are expected to use the %s it has", o.Sessions, weeks(o.Room))
	case o.Claim:
		return fmt.Sprintf("its saved reset adds %s, and nothing else is lost sooner", weeks(o.Loss.Share))
	}
	return o.Loss.Words(now)
}

// Words says the loss as a person would.
func (l Loss) Words(now time.Time) string {
	switch {
	case l.At.IsZero():
		return "its week has not started, and this session starts the clock"
	case l.Expiry:
		return fmt.Sprintf("loses %s in %s, when its saved reset expires", weeks(l.Share), hours(l.At.Sub(now)))
	}
	return fmt.Sprintf("loses %s in %s, when its week rolls", weeks(l.Share), hours(l.At.Sub(now)))
}

// Status is the account in one line for a person who asks what becomes of it.
func (a *Account) Status(now time.Time) string {
	w := a.week()
	rolls := hours(w.Refills.Sub(now))
	switch {
	case a.Billed:
		return "billed by use, so it comes after every plan"
	case w.Refills.IsZero():
		return "a full week that starts with its first session"
	case w.Left >= nearlySpent*w.Size:
		return a.Loss("", now).Words(now)
	case len(a.Resets) == 0:
		return "empty, rolls in " + rolls
	case a.claimable(now) && a.Resets[0].Expires.Before(w.Refills):
		return "empty, and its saved reset is claimed next"
	case a.claimable(now):
		return fmt.Sprintf("empty, rolls in %s, and its saved reset is claimed before that if a session needs it", rolls)
	case a.Resets[0].Expires.Before(w.Refills):
		return "empty, rolls in " + rolls + ", and its saved reset gives nothing back"
	}
	return fmt.Sprintf("empty, rolls in %s, and its saved reset is kept for the week after", rolls)
}

func weeks(share float64) string {
	if percent(share) == 100 {
		return "a full week"
	}
	return fmt.Sprintf("%d%% of a week", percent(share))
}

func hours(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh", int(d.Hours()))
}

func percent(share float64) int { return int(math.Round(100 * share)) }

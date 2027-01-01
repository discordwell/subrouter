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

	"github.com/discordwell/subrouter/internal/config"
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
	// Hours is how long one that runs on it is still expected to go on, zero when
	// nobody has measured it.
	Hours float64
	// Takes is how long a full week of it is taken to last though no short window of its
	// own says so, zero for none (Loss.StartBy). Once there is less time than that it
	// counts no more, since such a week can still be spent at once, unless the week
	// behind a saved reset is to be spent as well.
	Takes time.Duration
	// Cap is the most sessions that can be served on it at once now, by what the
	// provider refused lately and by how many turns its daemon lets run on it, zero
	// for no such limit.
	Cap int
	// Billed is an account that is paid for by use. Its one meter is what may
	// still be spent.
	Billed bool
	// ResetNext is whether its next reset is used as soon as what that gives
	// back is spent (Choose).
	ResetNext bool
	// First is an account that somebody put first: it takes all it can (Most).
	First bool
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
	// Scarce is how far the pool's chats are expected to use up what is left of
	// this meter of one model, 0 to 1 (Scarcity).
	Scarce float64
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
	// nobody measures it, as on Codex: the middle of what the boxes read of Claude's
	// on 2026-11-19 (PATCHES §72).
	DefaultBurn = 0.015
	// ClaudeBurn is what a Claude session is taken to spend an hour at a first
	// start. The accounts of two daemons had 0.006 to 0.012 in each of the six
	// hours to 2026-12-22T06Z, 0.0075 on average.
	ClaudeBurn = 0.0075
	// evidence is how many hours of running sessions a measured burn needs to
	// count as much as what is assumed without it. The meters move in whole
	// percents, and over ten hours one percent is 0.001 of a week an hour.
	evidence = 10
	// sessionHours is how long a running session is still expected to run. Of the
	// subagents running at any moment on 2026-12-23, 59% ended within it.
	sessionHours = 2
	// leastGain is the share of its meter that a claim right before a reset's end adds
	// at least: one step of the meters.
	leastGain = 0.01
	// emptyUnder is the share of a meter under which it counts as spent (the owner, 2026-11-23: under 1%).
	emptyUnder = 0.01
)

// lastDay is what comes first wherever it is (the owner, 2026-09-28), and how
// near its refill a week gets no reset but one that goes before it by Choose
// (the owner, 2026-11-24: "it shouldn't be firing automatically for anything
// with under 24 hours left").
func lastDay() time.Duration { return config.InForce().LastDay.Duration }

func (a *Account) week() Meter { return a.Meters[0] }

// Empty reports whether the week counts as spent. A saved reset may be used before that (claim_under).
func (a *Account) Empty() bool { return a.week().empty() }

func (m Meter) empty() bool { return m.Left < emptyUnder*m.Size }

// low is what a meter is at that a saved reset may be used for.
func (m Meter) low() string {
	if m.empty() {
		return "empty"
	}
	return "down to " + weeks(m.Left/m.Size)
}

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

// use is what a running session of model is still expected to spend of the meter
// before it refills.
//
// Of a short window that is all until then, as long as enough of them are left to use
// up the week: so chats go elsewhere before the window is empty and not when it is.
// Once the week needs each of them, or somebody has put the account first, a window
// may run out. The owner, 2027-01-01:
// "if it looks like we're going to hit the 5h limit and we have a lot of the week
// left, we want to be slamming into" the account without one, and "we should decide
// how much to care about the 5h limit and how much to care about the 7d based on: how
// many 5h are left (if we have enough to hit the 7d before 5h then it doesn't matter
// at all) & how much of the week is left".
func (a *Account) use(model string, m Meter, now time.Time) float64 {
	hours := float64(sessionHours)
	if m.Window < a.week().Window && !a.First && a.Loss(model, now).StartBy.After(now) {
		hours = m.Window.Hours()
	}
	if !m.Refills.IsZero() {
		hours = min(hours, m.Refills.Sub(now).Hours())
	}
	return hours * a.burn()
}

func (a *Account) burn() float64 { return cmp.Or(a.Burn, DefaultBurn) }

// Room is what a session of model can still spend on the account now.
func (a *Account) Room(model string) float64 { return a.room(model, 0) }

// spared is budget of the week that a session of model leaves alone, as long as
// another account can take it (Rationed): what is left of another model's meter,
// which is lost with the week that it needs, as far as that model runs short. The
// owner, 2026-11-29, asked whether Opus would "stay off the share of an account's
// week that its unspent Fable needs, whenever another account can take the turn":
// "1) yes". And on 2026-12-25: "Ideally subrouter will Just Work because it's
// looking at Fable quotas and once that starts being a rate-limiting factor all the
// fable preservation code kicks in!"
//
// It is nothing on the week's last day, on which the whole week is spent, nor with a
// reset behind the week, which gives the other meter back too once the week is spent.
func (a *Account) spared(model string, now time.Time) (weeks float64) {
	if a.week().Refills.Sub(now) <= lastDay() || len(a.Resets) > 0 && a.Resets[0].Model == "" {
		return 0
	}
	for _, m := range a.Meters {
		if !m.counts(model) && !m.Refills.IsZero() {
			weeks += m.Scarce * m.Left
		}
	}
	return weeks
}

// spentElsewhere is how much sooner a session of model takes the account because
// another model that runs short has used up its meter there: once for one that is
// untouched, and twice for a spent one. The owner, 2026-11-12 and 2026-11-24: Opus
// and other work that is not Fable goes first to accounts that are out of Fable and
// still have week left, so that Fable elsewhere is kept for Fable.
func (a *Account) spentElsewhere(model string) float64 {
	times := 1.0
	for _, m := range a.Meters {
		if !m.counts(model) && m.Size > 0 {
			times += m.Scarce * (1 - m.Left/m.Size)
		}
	}
	return times
}

func (a *Account) room(model string, spared float64) float64 {
	room := a.week().Left - a.Kept - spared
	for _, m := range a.Meters {
		if m.counts(model) {
			room = min(room, m.Left)
		}
	}
	return max(0, room)
}

// Most is how many sessions of model the account takes now, the running ones
// included. It is the usual number (chats_per_account), until the account burns down. Then it is a
// target, one at least: as many as spend what is left just by the time it is
// lost. Sessions above the target stay where they are.
//
// An account burns down when the usual number would not finish it in time, and
// when that many would finish it before most of them end, since a session that is
// forced to another account writes its cache again (the owner, 2026-12-23: "the
// taper is absolutely correct"). On its last day it takes more, as long as those
// that run on it would end by themselves inside what is left (the owner, the same
// day: "Can I put on more load so I need less later?"). One put First takes the
// most until its sessions have an hour left. A meter with a reset behind it has
// no end to prepare for (ResetNext; the owner, the same day: "You go at full
// blast and then right before you hit zero ... you trigger the reset"). With the
// expiry before the refill that is so for the last two days: sooner, the sessions
// would stay on the fresh week, and leave what the other holders lose at the same
// expiry. In every state each other meter has to last its sessions to their end,
// or to its refill, and the provider to serve them.
func (a *Account) Most(model string, now time.Time) int { return a.most(model, 0, now) }

func (a *Account) most(model string, spared float64, now time.Time) int {
	if a.room(model, spared) == 0 {
		return 0
	}
	w, target := a.week(), 0.0
	// Both go by the size of the plan.
	usual, utmost := float64(config.InForce().ChatsPerAccount)*w.Size, float64(config.InForce().MostChats())*w.Size
	left, lost := w.Left-a.Kept-spared, a.Loss(model, now)
	if lost.At.After(now) {
		target = left / (a.burn() * lost.At.Sub(now).Hours())
		if lost.Share > 1 { // the week behind its reset as well
			target += w.Size / (a.burn() * lost.At.Sub(now).Hours())
		}
	}
	most, hours := usual, usual*sessionHours
	if a.First {
		most, hours = utmost, float64(a.Sessions)
	}
	endless := Meter{}
	if a.ResetNext && a.Kept == 0 && (a.Resets[0].Model == "" || a.Resets[0].Model == model) && (a.Resets[0].Expires.After(w.Refills) || a.Resets[0].Expires.Sub(now) < 2*lastDay()) {
		endless = a.given(a.Resets[0])
	}
	ends := w != endless && left < hours*a.burn()
	if target > most || ends {
		most = min(max(target, 1), utmost)
	}
	if until := lost.At.Sub(now); a.Hours > 0 && until > 0 && until <= lastDay() {
		most = max(most, min(left/(a.burn()*a.Hours), utmost))
	}
	for _, m := range a.Meters {
		if m == endless || a.First && m == w && !ends || !m.counts(model) {
			continue
		}
		if use := a.use(model, m, now); use > 0 {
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
	// Share of the week is gone At that time, more than one when a reset is to be
	// used before then. Chats leave an account at what its owner keeps back, and its
	// week is never spent to a reset, so there one counts for nothing. At is zero for
	// a week that has not started, so such an account comes first: one session starts
	// its clock (the owner, 2026-11-22: it needs "some traffic as soon as possible").
	Share float64   `json:"share"`
	At    time.Time `json:"at,omitzero"`
	// Expiry is whether a saved reset expires then: it gives back only what
	// was spent, so what is left is what it cannot give. Otherwise the week
	// refills, and what is left is wiped.
	Expiry bool `json:"expiry,omitempty"`
	// StartBy is the last moment to start and still spend all of it, earlier
	// than At on an account that short windows slow down.
	StartBy time.Time `json:"start_by,omitzero"`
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
	if a.ResetNext && a.Kept == 0 && !l.Expiry && !a.Resets[0].Restarts && (a.Resets[0].Model == "" || a.Resets[0].Model == model) {
		l.Share++
	}
	l.StartBy = l.At
	if !l.At.IsZero() {
		l.StartBy = l.At.Add(-time.Duration(l.Share * float64(a.throttled(model))))
		if early := l.At.Add(-time.Duration(l.Share * float64(a.Takes))); early.Before(l.StartBy) && (early.After(now) || l.Expiry || l.Share > 1) {
			l.StartBy = early
		}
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

// claimable reports whether what the next reset gives back is spent, and the free
// refill is no reason to wait: the reset goes before it (Choose), or a day is left,
// which is enough to spend a week.
func (a *Account) claimable(now time.Time) bool {
	if len(a.Resets) == 0 {
		return false
	}
	r, w, m := a.Resets[0], a.week(), a.given(a.Resets[0])
	enough := max(lastDay(), a.throttled(""))
	if r.Restarts {
		enough = w.Window - enough
	}
	return m.Left < config.InForce().ClaimUnder*m.Size && a.Gain(now) > 0 &&
		(a.ResetNext || r.Expires.Before(w.Refills) || w.Refills.Sub(now) >= enough)
}

// Choose settles for each account of a pool whether its next reset is used as
// soon as its week is spent (ResetNext), for as many agents as run now.
//
// A reset that expires before the week refills is. One that outlasts the next week
// too is not. One between can go on either side of the refill (the owner, 2026-12-23: "do I spend it
// before the roll or after?"). It goes where less is lost if the work stops at an
// hour that nobody knows ("I'm going to lose as little as possible"), by what the
// agents spend there that they would not without the reset:
//
//   - Before: once what is left is spent, and without leaving what others lose by a
//     day after the refill. The account nearest its end is asked first, so few
//     agents empty one after the other, and the rest keep their resets.
//   - After: once the free week is spent. That comes late, so it counts by the
//     share of the week still to come then, and by half at least.
//
// Over 4,050 made-up cases, with the work stopping or falling to a third at each
// hour, that loses 0.002 of a week more than the better side, and the side with more
// hours 0.03 more.
func Choose(pool []*Account, agents float64, now time.Time) {
	byDate := slices.SortedFunc(slices.Values(pool), func(x, y *Account) int { return x.week().Refills.Compare(y.week().Refills) })
	for _, a := range pool {
		a.ResetNext = len(a.Resets) > 0 && a.Resets[0].Expires.Before(a.week().Refills)
	}
	for _, a := range slices.SortedFunc(slices.Values(pool), func(x, y *Account) int {
		return cmp.Or(cmp.Compare(x.week().Left/x.week().Size, y.week().Left/y.week().Size), cmp.Compare(x.ID, y.ID))
	}) {
		w := a.week()
		if len(a.Resets) == 0 || a.ResetNext || a.Resets[0].Model != "" || !a.Resets[0].Expires.Before(w.Refills.Add(w.Window)) || agents <= 0 {
			continue
		}
		r := a.Resets[0]
		each, window, until := a.hours(agents), w.Window.Hours(), w.Refills.Add(lastDay())
		without := spent(byDate, agents, now, until)
		a.ResetNext = true
		before := (spent(byDate, agents, now, until) - without) / w.Size
		after := min(1, r.Expires.Sub(w.Refills).Hours()/each)
		late := 1 - (1+after/2)*each/window
		if r.Restarts {
			// Its new week starts at the claim, so what it gives is the wait it skips.
			before = max(0, w.Refills.Sub(now).Hours()-w.Left/w.Size*each) / max(window, each)
			late = 1 - each/window
		}
		a.ResetNext = before > after*max(0.5, late)
	}
}

// spent is how much the agents spend of what the accounts lose until then, each
// before its week refills, the first to refill first.
func spent(byDate []*Account, agents float64, now, until time.Time) (weeks float64) {
	busy := sessionHours / 2.0 // the agents come as what they run elsewhere ends
	for _, a := range byDate {
		w, each := a.week(), a.hours(agents)
		if w.Refills.After(until) {
			break
		}
		share := w.Left / w.Size
		if a.ResetNext && !a.Resets[0].Restarts {
			share++
		}
		share = min(share, max(0, w.Refills.Sub(now).Hours()-busy)/each)
		busy, weeks = busy+share*each, weeks+share*w.Size
	}
	return weeks
}

// hours is how long the agents take for a full week of the account, all of them
// on it, up to the usual number, and as fast as short windows let them. The owner,
// 2026-12-22, of a five-hour window: it "limits how fast you can spend it down",
// which "changes the 12 hour rule to a 25 hour one".
func (a *Account) hours(agents float64) float64 {
	most := float64(config.InForce().ChatsPerAccount) * a.week().Size
	if a.Cap > 0 {
		most = min(most, float64(a.Cap))
	}
	return max(a.week().Size/(min(agents, most)*a.burn()), a.throttled("").Hours())
}

// claimed is the account once its next reset is claimed.
func (a *Account) claimed(now time.Time) *Account {
	r, out := a.Resets[0], *a
	out.Resets, out.Meters, out.ResetNext = a.Resets[1:], slices.Clone(a.Meters), false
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

// A Standing is how an account can take one more session. Their order is the order in which chats go to accounts, of whichever
// machine: the weeks of the plans, what came free beside them, and what costs money.
type Standing int

const (
	// Open has budget its running sessions are not expected to use.
	Open Standing = iota
	// Unread has no current reading. It may have a full week or nothing, so it
	// comes after every account known to have room.
	Unread
	// Rationed has budget that the sessions of another model need, which runs short.
	Rationed
	// Crowded has budget, but its running sessions are expected to use it.
	Crowded
	// Credits is past a limit of its plan, and goes on with credits that came with the account. The owner, 2026-12-29:
	// "codex credits came free and eventually expire".
	Credits
	// Billed is a seat whose every turn costs money.
	Billed
	// Paid is a key that costs money by use, and is no account's plan, or the extra usage of a Claude account that is past its plan. It
	// takes a turn only where somebody has said so (config.Rules.Pays, PaysExtraUsage).
	Paid
	// Spent has nothing for the model.
	Spent
)

var standings = [...]string{"open", "unread", "rationed", "crowded", "credits", "billed", "paid", "spent"}

func (s Standing) String() string { return standings[s] }

// MarshalText has a daemon tell another one a standing by its name, so that a new one
// can come between the others.
func (s Standing) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// UnmarshalText takes a standing that this build does not know as Spent.
func (s *Standing) UnmarshalText(name []byte) error {
	if *s = Spent; slices.Contains(standings[:], string(name)) {
		*s = Standing(slices.Index(standings[:], string(name)))
	}
	return nil
}

// An Offer is an account as a place for one more session of a model. It is a
// function of that account and the moment alone, so offers sort in one order,
// whichever daemon makes them. One daemon tells another its own in this form.
type Offer struct {
	ID       string   `json:"id"`
	Standing Standing `json:"standing"`
	// Claim is whether the offer is the week behind the account's next reset,
	// which has to be claimed for the session.
	Claim bool `json:"claim,omitempty"`
	Loss  Loss `json:"loss"`
	// Room is what the session could spend, Sessions who shares it, and Most how many
	// can before the account stands lower.
	Room     float64 `json:"room"`
	Sessions int     `json:"sessions"`
	Most     int     `json:"most,omitempty"`
	// Times is how often the account counts, once when it is zero, and First whether
	// somebody put it first (Account.First).
	Times float64 `json:"times,omitempty"`
	First bool    `json:"first,omitempty"`
	// Last is whether its owner has it go last (accounts.<name>.last), and nobody has put it first for a time.
	Last bool `json:"last,omitempty"`
	// Wished is whether the launch of this one chat names the account, which takes
	// chats now. Whoever chooses for the chat says so, and tells no other daemon.
	Wished bool `json:"-"`
}

// SeenHere is the offer to an agent on the machine that chooses. An account whose
// saved reset expires first counts double there, wherever it is. The owner,
// 2026-10-15: "whether they're remote or on-laptop they're 2x the on-laptop".
// That machine's own accounts did too until 2026-12-28. Played over three weeks of
// the owner's demand it changed nothing, and the owner said: "yes, agreed with the
// double rule".
func (o Offer) SeenHere() Offer {
	if o.Loss.Expiry {
		o.Times = 2 * cmp.Or(o.Times, 1)
	}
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
	if expires := a.Resets[0].Expires; !a.ResetNext && expires.After(o.Loss.At) {
		// The week refills by itself first, and the reset can still be used
		// after that.
		o.Loss.At, o.Loss.StartBy, o.Loss.Expiry = expires, expires, true
	}
	return o
}

// Unclaimed is what the account holds for a session of model now with no
// claim, for a caller that cannot make one.
func (a *Account) Unclaimed(model string, now time.Time) Offer {
	o := Offer{ID: a.ID, Standing: Spent, Loss: a.Loss(model, now), Room: a.Room(model), Sessions: a.Sessions, Times: a.spentElsewhere(model)}
	spared := a.spared(model, now)
	free, most := a.most(model, spared, now), a.Most(model, now)
	switch {
	case a.Billed && o.Room > 0:
		o.Standing = Billed
	case a.Sessions < free:
		o.Standing, o.First, o.Room, o.Most = Open, a.First, a.room(model, spared), free
	case spared > 0 && a.Sessions < most:
		o.Standing, o.Most = Rationed, most
	case o.Room > 0:
		o.Standing = Crowded
	}
	return o
}

// With is the offer once so many more sessions run on the account, which whoever chose
// it for them knows before its holder does.
func (o Offer) With(more int) Offer {
	if o.Sessions += more; more > 0 && o.Standing <= Rationed && o.Standing != Unread && o.Sessions >= o.Most {
		o.Standing = Crowded
	}
	return o
}

// Lasts is whether there is enough for a chat that comes from elsewhere: what one is expected to spend, as nobody measures it.
func (o Offer) Lasts() bool { return o.Room >= sessionHours*DefaultBurn }

// Compare orders two offers, the better place first, and is 0 for two that are
// as good. What is lost first goes first however far off that is, so an idle account
// with a full week takes work two days before its roll too. The owner, 2026-11-27, asked
// whether an account that would waste budget should join when that shows, "not at 24
// hours": "Yeah that's a good fix. Go ahead and do it."
func Compare(x, y Offer, now time.Time) int {
	each := func(o Offer) float64 { return o.Room * cmp.Or(o.Times, 1) / float64(o.Sessions+1) }
	switch {
	case x.Wished != y.Wished:
		return last(y.Wished) - last(x.Wished)
	case x.Last != y.Last && max(x.Standing, y.Standing) < Crowded:
		// Its free week goes before one whose chats already use all that it has.
		return last(x.Last) - last(y.Last)
	case x.Standing != y.Standing:
		return cmp.Compare(x.Standing, y.Standing)
	case x.Standing == Unread, x.Standing == Credits, x.Standing == Billed, x.Standing == Paid:
		return cmp.Compare(x.Sessions, y.Sessions)
	case x.Standing == Crowded:
		return -cmp.Compare(each(x), each(y))
	}
	hour := func(o Offer) time.Duration { return o.Loss.StartBy.Round(time.Hour).Sub(now) }
	// counted is when an offer's turn comes, and with that what is left for each of its
	// chats and one more, if it shares its turn with others.
	counted := func(o Offer) (in time.Duration, share float64) {
		switch in = hour(o); {
		case in > 0 && in <= lastDay() && !o.Claim && !o.Loss.Expiry && o.Loss.Share <= 1:
			// Weeks that end in the same half of the last day are one group, the first
			// place in that half. The owner, 2026-12-28, of several that end together:
			// "if we do have a lull and we do have a spike, there's more stuff that can
			// eat the spike", and "every time I manage to burn an account into the ground,
			// it's not great". The halves count from now, so weeks that end minutes apart
			// are in two groups for minutes. An account with a reset to use is in none:
			// its chats stay on it when it is spent, and only then does its reset give
			// anything back.
			return (in - 1).Truncate(lastDay() / 2), each(o)
		case in > lastDay() && o.Times > 1:
			// To count twice is to lose the budget in half the time. What is lost
			// within a day, which is what a week takes to spend, goes first wherever it
			// is (the owner, 2026-09-28).
			in = max(time.Duration(float64(in)/o.Times), lastDay())
		}
		return in, 0
	}
	xIn, xShare := counted(x)
	yIn, yShare := counted(y)
	// What somebody put first goes before all that (the owner, 2026-12-23: "I want
	// a particular account to be prioritized"). Of two that lose budget in the same
	// hour, the one that counts more goes first. Then what is there goes before
	// what has to be claimed, and the one with less left goes first, so that it
	// reaches its limit and the other keeps its room.
	return cmp.Or(last(y.First)-last(x.First), cmp.Compare(xIn, yIn), cmp.Compare(yShare, xShare), cmp.Compare(cmp.Or(y.Times, 1), cmp.Or(x.Times, 1)),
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
	case lapses && left <= config.InForce().ClaimBeforeExpiry.Duration && a.Gain(now) >= leastGain:
		return fmt.Sprintf("its saved reset expires in %s and adds %s", hours(left), weeks(a.Gain(now))), true
	case !a.claimable(now):
		return "", false
	case lapses && a.Sessions == 0:
		return fmt.Sprintf("it is %s, no session is on it, and its saved reset adds %s", a.given(r).low(), weeks(a.Gain(now))), true
	}
	for _, model := range models {
		if best, _ := Place(pool, model, now); best.Claim && best.ID == a.ID {
			return fmt.Sprintf("it is %s, nothing else is lost sooner, and its saved reset adds %s", a.given(r).low(), weeks(a.Gain(now))), true
		}
	}
	return "", false
}

// Why says why a session goes to the account, or why it does not.
func (o Offer) Why(now time.Time) string {
	switch {
	case o.Wished:
		return "the launch of this chat names it"
	case o.Standing == Spent:
		return "it has nothing left"
	case o.Last && o.Standing < Crowded:
		return "it goes last, and no other account that answers has room"
	case o.Standing == Unread:
		return "no current reading says what it has"
	case o.Standing == Credits:
		return "it goes on with its credits, and no plan can take the session"
	case o.Standing == Billed, o.Standing == Paid:
		return "it is billed by use, and no plan or credit can take the session"
	case o.Standing == Crowded:
		return fmt.Sprintf("its %d sessions are expected to use the %s it has", o.Sessions, weeks(o.Room))
	case o.Standing == Rationed:
		return "no other plan can take the session, though chats of a model that runs short need what this one has left"
	case o.Claim:
		return fmt.Sprintf("its saved reset adds %s, and nothing else is lost sooner", weeks(o.Loss.Share))
	case o.First:
		return "somebody put it first"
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

// Full says why the account takes no more chats of model though it has budget:
// which of the limits in Most it has met.
func (a *Account) Full(model string, now time.Time) string {
	if a.Cap > 0 && a.Sessions >= a.Cap {
		return fmt.Sprintf("no more than %d chats can be served on it at once now", a.Cap)
	}
	chats := "its chat is"
	if a.Sessions != 1 {
		chats = fmt.Sprintf("its %d chats are", a.Sessions)
	}
	for _, m := range a.Meters[1:] {
		if m.counts(model) && m.Window < a.week().Window && m.Left <= float64(a.Sessions)*a.use(model, m, now) {
			return fmt.Sprintf("%s expected to use what its %d-hour window has left", chats, int(m.Window.Hours()))
		}
	}
	left, lost := a.week().Left-a.Kept, a.Loss(model, now).At
	if until := lost.Sub(now).Hours(); float64(a.Sessions)*a.burn()*min(cmp.Or(a.Hours, until), until) < left {
		return fmt.Sprintf("it has %d chats, as many as an account takes", a.Sessions)
	}
	return fmt.Sprintf("%s expected to use the %s it has left", chats, weeks(left))
}

// Status is the account in one line for a person who asks what becomes of it, on a daemon that
// claims resets by itself or on one that leaves that to a person.
func (a *Account) Status(claims bool, now time.Time) string {
	w, under := a.week(), emptyUnder
	if claims && len(a.Resets) > 0 {
		under = config.InForce().ClaimUnder
	}
	rolls := hours(w.Refills.Sub(now))
	switch {
	case a.Billed:
		return "billed by use, so it comes after every plan"
	case w.Refills.IsZero():
		return "a full week that starts with its first session"
	case w.Left >= under*w.Size:
		return a.Loss("", now).Words(now)
	case len(a.Resets) == 0:
		return "empty, rolls in " + rolls
	case !claims:
		return "empty, rolls in " + rolls + ", and holds a saved reset, which this daemon does not claim by itself (claim_resets)"
	case a.claimable(now) && a.Resets[0].Expires.Before(w.Refills):
		return w.low() + ", and its saved reset is claimed next"
	case a.claimable(now):
		return fmt.Sprintf("%s, rolls in %s, and its saved reset is claimed before that if a session needs it", w.low(), rolls)
	case a.Resets[0].Expires.Before(w.Refills):
		return w.low() + ", rolls in " + rolls + ", and its saved reset gives nothing back"
	}
	return fmt.Sprintf("%s, rolls in %s, and its saved reset is kept for the week after", w.low(), rolls)
}

func weeks(share float64) string {
	switch n := percent(share); {
	case n > 100:
		return weeks(share-1) + " and its saved reset"
	case n == 100:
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

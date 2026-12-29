// Package poolsim plays a pool of subscriptions forward on a fake clock, so
// that routing policies can be compared before one of them routes anything.
//
// The provider's side is fixed here: meters that fill and roll, saved resets
// that expire, and the surprises a Scenario plants. A Policy makes the two
// decisions the router makes. Play runs one against the other and reports what
// became of the demand; Best is what no policy could beat.
//
// Budgets are in weeks of one standard account: a Claude Max 20x week, a Codex
// Plus week. The two are never added together.
package poolsim

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

const claude, codex = accounts.ProviderClaude, accounts.ProviderCodex

// The models sessions run, named as the router names their quota pools.
const (
	Fable = agentclaude.FableFeature
	Opus  = agentclaude.OpusFeature
	Codex = "codex"
)

// ProviderOf is whose accounts can serve a model.
func ProviderOf(model string) accounts.Provider {
	if model == Codex {
		return codex
	}
	return claude
}

// A Policy makes the router's two decisions. It sees what a router sees:
// readings, not the provider's own books, and never how long a session will run.
type Policy interface {
	// Place names the account that takes a session of model, or "" when none
	// should. It is asked for a new session and for one whose account ran out; a
	// warm session is never moved otherwise.
	Place(p *Pool, model string) string
	// Claim reports whether to spend the account's next saved reset now. It is
	// asked at every sweep for each account that holds one, and again when a
	// session meets the account's limit, before that session has to move.
	Claim(p *Pool, a *Reading) bool
}

// An Observer is a Policy that keeps a history: it is shown the pool at every
// sweep, before any decision, and the two days before the start.
type Observer interface{ Observe(p *Pool) }

// A Forgetter is a Policy whose history is lost when the daemons restart.
type Forgetter interface{ Forget() }

// Policies are the policies the table compares, by name: the router as it runs,
// the model alone, and the model in the router with one daemon and its own claims.
var Policies = map[string]func() Policy{
	"today":  func() Policy { return NewToday() },
	"budget": func() Policy { return NewBudget() },
	"router": func() Policy { return NewRouter() },
}

// Pool is what a policy sees.
type Pool struct {
	Now      time.Time
	Accounts []*Reading
	// From is where the session comes from that is to be placed (Session.From), and
	// Came the work that came from each source by the hour, the last one not yet full.
	From string
	Came map[string][]float64
}

// Reading is an account as last read: shares used in whole percents, as the
// providers give them.
type Reading struct {
	Account
	At time.Time
	// Live is how many sessions run on the account now.
	Live int
	// Hours is how long one of them is still expected to go on, zero with none.
	Hours float64
	// Down marks an account whose daemon does not answer.
	Down bool
}

// Room is what a session of model can still spend on the account at now, by the
// reading: nothing once the week is down to the owner's reserve.
func (r *Reading) Room(model string, now time.Time) float64 {
	if r.keptBack(now) {
		return 0
	}
	return r.room(model)
}

func (r *Reading) keptBack(now time.Time) bool {
	return r.keepsBack(now) && r.Week().Left() <= r.Reserve*r.Week().Size
}

// keepsBack is whether the owner's reserve holds at now.
func (r *Reading) keepsBack(now time.Time) bool {
	return r.Reserve > 0 && r.Week().Rolls.Sub(now) > 24*time.Hour
}

// Session is one stretch of work: it burns Rate weeks an hour from Start until
// Length has passed, on one account while that account can pay. Width is how
// many conversations it is, each with a prompt cache of its own.
type Session struct {
	Model string
	// From is where its agent runs: home, or elsewhere. Work from elsewhere comes in
	// at a box and never reaches an account of home's own. Empty is home.
	From   string
	Width  int
	Start  time.Time
	Length time.Duration
	Rate   float64
}

// Account is one subscription.
type Account struct {
	ID       string
	Provider accounts.Provider
	// Daemon is the machine that holds its login.
	Daemon string
	// Reserve is the share of the week its owner keeps back until the last day
	// before the roll: sessions leave once a reading shows it reached.
	Reserve float64
	// Meters are its limits, the week first. A session spends every meter that
	// counts its model.
	Meters []Meter
	// Resets are its saved resets, in the order the provider spends them.
	Resets []Reset
}

const (
	week     = 7 * 24 * time.Hour
	fiveHour = 5 * time.Hour
)

// Names of the meters accounts start with.
const (
	WeekMeter     = "week"
	FableMeter    = "fable"
	FiveHourMeter = "five_hour"
)

// Meter is one limit: Size of budget every Window.
type Meter struct {
	Name string
	// Model is the only model that spends the meter; "" is every model.
	Model      string
	Size, Used float64
	Window     time.Duration
	// Rolls is when it refills by itself. A five-hour window opens at its first
	// use, and Rolls is zero until then.
	Rolls time.Time
	// refills counts the times it was filled again, for Best.
	refills int
}

// Left is the budget left in the meter.
func (m Meter) Left() float64 {
	if left := m.Size - m.Used; left > dust {
		return left
	}
	return 0
}

// dust is a budget too small to be anything but rounding.
const dust = 1e-9

// Meter is the account's meter of that name, nil when it has none.
func (a *Account) Meter(name string) *Meter {
	for i := range a.Meters {
		if a.Meters[i].Name == name {
			return &a.Meters[i]
		}
	}
	return nil
}

// Week is the meter every session spends.
func (a *Account) Week() *Meter { return &a.Meters[0] }

// room is what the provider still lets a session of model spend.
func (a *Account) room(model string) float64 {
	room := a.Week().Left()
	for _, m := range a.Meters[1:] {
		if m.Model == "" || m.Model == model {
			room = min(room, m.Left())
		}
	}
	return room
}

// Reset is a saved usage-limit reset.
type Reset struct {
	Kind    accounts.ResetKind
	Expires time.Time
	id      int
	since   time.Time
	// restarts is whether the provider starts a new week at the claim. A policy
	// goes by the router's table of kinds, or by the roll it reads afterwards.
	restarts bool
}

// hold adds a saved reset in the order the provider spends them: by kind, a kind
// it does not know last, then the soonest to lapse.
func (a *Account) hold(r Reset) {
	order := func(r Reset) int {
		if spec, ok := accounts.ResetKindNamed(a.Provider, r.Kind); ok {
			return spec.UseOrder
		}
		return math.MaxInt
	}
	a.Resets = append(a.Resets, r)
	slices.SortStableFunc(a.Resets, func(x, y Reset) int {
		return cmp.Or(cmp.Compare(order(x), order(y)), x.Expires.Compare(y.Expires))
	})
}

// spend takes amount off every meter that counts model.
func (a *Account) spend(model string, amount float64, now time.Time) {
	for i := range a.Meters {
		m := &a.Meters[i]
		if m.Model != "" && m.Model != model {
			continue
		}
		if m.Rolls.IsZero() {
			m.Rolls = now.Add(m.Window)
		}
		m.Used += amount
	}
}

func (m *Meter) refill() {
	m.Used = 0
	m.refills++
}

// claim spends the account's next reset and returns the budget it gave back.
// A Fable reset clears the Fable meter and takes what Fable had spent off the
// week; any other clears every meter.
func (a *Account) claim(now time.Time) float64 {
	reset := a.Resets[0]
	a.Resets = a.Resets[1:]
	w := a.Week()
	if fable := a.Meter(FableMeter); reset.Kind == accounts.ResetKindClaudeFable && fable != nil {
		back := min(fable.Used, w.Used)
		w.Used -= back
		fable.refill()
		return back
	}
	back := w.Used
	for i := range a.Meters {
		m := &a.Meters[i]
		m.refill()
		switch {
		case m.Window < week:
			m.Rolls = time.Time{}
		case reset.restarts:
			m.Rolls = now.Add(m.Window)
		}
	}
	return back
}

// worth is what a claim of the account's next reset would add now. One that
// starts a new week takes the place of the next free roll, so it adds only the
// wait to that roll, less the budget it wipes.
func (a *Account) worth(reset Reset, now time.Time) float64 {
	w := a.Week()
	switch {
	case reset.Kind == accounts.ResetKindClaudeFable && a.Meter(FableMeter) != nil:
		return min(a.Meter(FableMeter).Used, w.Used)
	case reset.restarts:
		return max(0, w.Size*w.Rolls.Sub(now).Hours()/week.Hours()-w.Left())
	}
	return w.Used
}

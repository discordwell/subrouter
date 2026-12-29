package poolsim

import (
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// step is the clock's tick. Everything planned inside one happens at its start.
const step = 5 * time.Minute

// world is the provider's side of a run. It moves the same way whatever a
// policy does, but for what sessions spend and policies claim.
type world struct {
	start    time.Time
	now      time.Time
	accounts []*Account
	events   []Event
	// down is when each unreachable daemon answers again.
	down map[string]time.Time
	// stale is until when usage cannot be read.
	stale time.Time
	// refusing is until when no claim goes through.
	refusing time.Time
	books    map[accounts.Provider]*Tally
	// forgotten is set when the daemons have restarted since the last sweep.
	forgotten bool
	// issued counts the resets handed out, to tell them apart.
	issued int
	// dry is since when each empty account has been empty.
	dry map[*Account]time.Time
	// watch is the hours that Tally.LostThen is about.
	watch Spell
}

func (w *world) noteDry() {
	for _, a := range w.accounts {
		_, empty := w.dry[a]
		switch now := a.Week().Left() < 0.01*a.Week().Size; {
		case !now:
			delete(w.dry, a)
		case !empty:
			w.dry[a] = w.now
		}
	}
}

func newWorld(sc Scenario) *world {
	w := &world{watch: sc.Watch, start: sc.Start, now: sc.Start, down: map[string]time.Time{}, dry: map[*Account]time.Time{}, books: map[accounts.Provider]*Tally{}}
	w.events = slices.Clone(sc.Events)
	slices.SortStableFunc(w.events, func(a, b Event) int { return int(a.At - b.At) })
	for _, a := range sc.Accounts {
		own := a
		own.Meters, own.Resets = slices.Clone(a.Meters), slices.Clone(a.Resets)
		for i := range own.Resets {
			w.issued++
			own.Resets[i].id = w.issued
		}
		w.accounts = append(w.accounts, &own)
		if w.books[a.Provider] == nil {
			w.books[a.Provider] = &Tally{}
		}
		w.books[a.Provider].AtStart += a.Meters[0].Left()
	}
	return w
}

// advance brings the provider's side up to a tick: surprises, then rolls, then
// expiries.
func (w *world) advance(tick int) {
	now := w.start.Add(time.Duration(tick) * step)
	w.now = now
	for len(w.events) > 0 && !w.start.Add(w.events[0].At).After(now) {
		w.events[0].Do(w)
		w.events = w.events[1:]
	}
	for _, a := range w.accounts {
		for i := range a.Meters {
			for m := &a.Meters[i]; !m.Rolls.IsZero() && !m.Rolls.After(now); {
				w.refill(a, m)
				if m.Window < week {
					m.Rolls = time.Time{}
				} else {
					// A Codex week starts at its first use, and the daemon
					// sends that use itself: the next one follows at once.
					m.Rolls = m.Rolls.Add(m.Window)
				}
			}
		}
		a.Resets = slices.DeleteFunc(a.Resets, func(r Reset) bool {
			if r.Expires.After(now) {
				return false
			}
			book := w.books[a.Provider]
			book.Expired++
			book.ExpiredWorth += a.worth(r, now)
			return true
		})
	}
}

// refill fills a meter for free, and books what was left in a week as lost.
func (w *world) refill(a *Account, m *Meter) {
	if m == a.Week() {
		book := w.books[a.Provider]
		book.Lost += m.Left()
		if a.Daemon == home {
			book.LostHome += m.Left()
		}
		if h := int(w.now.Sub(w.start) / time.Hour); h >= w.watch.From && h < w.watch.To {
			book.LostThen += m.Left()
		}
		book.Rolled += m.Used
		book.Rolls++
		if since, empty := w.dry[a]; empty {
			book.Dry += w.now.Sub(since).Hours()
			delete(w.dry, a)
		}
	}
	m.refill()
}

func (w *world) isDown(a *Account) bool { return w.down[a.Daemon].After(w.now) }

// An Event is a surprise: something the provider or the network does At after
// the start, which no policy is told of beforehand.
type Event struct {
	At time.Duration
	Do func(*world)
}

// daily is an event at the same hour of each day of a week.
func daily(at time.Duration, do func(*world)) []Event {
	var out []Event
	for day := range 7 {
		out = append(out, Event{at + time.Duration(day)*24*time.Hour, do})
	}
	return out
}

// grant hands every account of a provider a saved reset that lasts for.
func grant(provider accounts.Provider, kind accounts.ResetKind, lasts time.Duration, restarts bool) func(*world) {
	return func(w *world) {
		for _, a := range w.accounts {
			if a.Provider == provider {
				w.issued++
				a.hold(Reset{Kind: kind, Expires: w.now.Add(lasts), id: w.issued, restarts: restarts})
			}
		}
	}
}

// restartAll refills every meter of a provider before its time and starts new
// windows, as OpenAI did five times in eighteen days.
func restartAll(provider accounts.Provider) func(*world) {
	return func(w *world) {
		for _, a := range w.accounts {
			if a.Provider != provider {
				continue
			}
			for i := range a.Meters {
				m := &a.Meters[i]
				w.refill(a, m)
				m.Rolls = time.Time{}
				if m.Window >= week {
					m.Rolls = w.now.Add(m.Window)
				}
			}
		}
	}
}

// moveRolls shifts every weekly roll of a provider.
func moveRolls(provider accounts.Provider, by time.Duration) func(*world) {
	return func(w *world) {
		for _, a := range w.accounts {
			for i := range a.Meters {
				if m := &a.Meters[i]; a.Provider == provider && m.Window >= week {
					m.Rolls = m.Rolls.Add(by)
				}
			}
		}
	}
}

// addMeter puts a new, untouched limit on every account of a provider.
func addMeter(provider accounts.Provider, meter Meter) func(*world) {
	return func(w *world) {
		for _, a := range w.accounts {
			if a.Provider != provider {
				continue
			}
			m := meter
			if m.Window >= week {
				m.Rolls = a.Week().Rolls
			}
			a.Meters = append(a.Meters, m)
		}
	}
}

// restartAtClaim makes the resets a provider's accounts hold start a new week
// when they are claimed.
func restartAtClaim(provider accounts.Provider) func(*world) {
	return func(w *world) {
		for _, a := range w.accounts {
			for i := range a.Resets {
				a.Resets[i].restarts = a.Resets[i].restarts || a.Provider == provider
			}
		}
	}
}

func staleReadings(lasts time.Duration) func(*world) {
	return func(w *world) { w.stale = w.now.Add(lasts) }
}

func daemonDown(daemon string, lasts time.Duration) func(*world) {
	return func(w *world) { w.down[daemon] = w.now.Add(lasts) }
}

// refuseClaims makes every claim fail for a while.
func refuseClaims(lasts time.Duration) func(*world) {
	return func(w *world) { w.refusing = w.now.Add(lasts) }
}

// withdraw ends every saved reset of a provider sooner than it said.
func withdraw(provider accounts.Provider, in time.Duration) func(*world) {
	return func(w *world) {
		for _, a := range w.accounts {
			for i := range a.Resets {
				if ends := w.now.Add(in); a.Provider == provider && a.Resets[i].Expires.After(ends) {
					a.Resets[i].Expires = ends
				}
			}
		}
	}
}

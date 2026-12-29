package poolsim

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
)

// rebuild is what a warm session costs when it moves: its prompt cache is
// written again on the new account. From the router's own counts of 803 such
// moves: 330,000 to 350,000 tokens each, at list price, against what a week of
// the model's use costs at list price. The Codex figure takes an average
// request, 84,000 tokens; its moves are not counted anywhere.
var rebuild = map[string]float64{Fable: 0.006, Opus: 0.001, Codex: 0.003}

// downGrace is how long a warm session waits for a daemon that does not answer
// before it moves (the owner's rule, PATCHES §67).
const downGrace = 15 * time.Minute

// Tally is one provider's share of a run, in weeks of its standard account.
type Tally struct {
	// Asked is the demand; it was Served or Refused.
	Asked, Served, Refused float64
	// FableAsked and Fable are the part of Asked and of Served that is Fable's. What
	// Fable did not get, the router serves as Opus.
	FableAsked, Fable float64
	// Moves counts warm sessions that changed account, and Rebuilt is what
	// their caches cost.
	Moves   int
	Rebuilt float64
	// Claims counts resets claimed, and GivenBack the budget they returned.
	Claims    int
	GivenBack float64
	// Expired counts resets that lapsed, and ExpiredWorth what claiming each at
	// its last moment would have added.
	Expired      int
	ExpiredWorth float64
	// Lost is budget still unspent when a week refilled for free; Rolled is
	// what those refills returned.
	Lost, Rolled float64
	// LostHome is the part of Lost on home's own accounts, EndHome the part of AtEnd,
	// and RefusedHome the part of Refused that home's agents asked for.
	LostHome, EndHome, RefusedHome float64
	// LostThen is the part of Lost in the hours that the scenario watches.
	LostThen float64
	// Rolls counts those refills, and Dry the hours before each in which the
	// account was already empty, under 1% of its week.
	Rolls int
	Dry   float64
	// AtStart and AtEnd are the budget the accounts held. AfterExpiry is the
	// share of a full pool they held just after the last saved reset lapsed,
	// NaN when none was due within the run.
	AtStart, AtEnd, AfterExpiry float64
	// Earned is the part of the next free refills the accounts had waited for
	// by the end. A claim that starts a new week brings the next refill nearer,
	// which AtEnd does not show.
	Earned float64
}

// check balances the books: demand was served or refused, and every week that
// came in was served, spent on rebuilding caches, or is still there.
func (t Tally) check() error {
	const slack = 1e-6
	if off := t.Asked - t.Served - t.Refused; math.Abs(off) > slack {
		return fmt.Errorf("%.6f weeks of demand were neither served nor refused", off)
	}
	if off := t.AtStart + t.Rolled + t.GivenBack - t.Served - t.Rebuilt - t.AtEnd; math.Abs(off) > slack {
		return fmt.Errorf("%.6f weeks of budget are unaccounted for", off)
	}
	return nil
}

// nowhere is the place of a job no account has.
const nowhere = -1

// job is a session in progress. Accounts are named by their place in the pool.
type job struct {
	Session
	on int
	// cached is the account that holds its prompt cache.
	cached int
	// owes is cache to rebuild before its next work.
	owes float64
	// stuck is since when its account's daemon has not answered.
	stuck time.Time
}

type asked struct{ from, model string }

// run is one policy playing one scenario.
type run struct {
	*world
	policy Policy
	pool   *Pool
	jobs   []*job
	// lapse is the tick of each provider's last expiry.
	lapse map[accounts.Provider]int
	// full names the models the policy has refused since the last sweep or
	// claim, by where the session came from: asking again would get the same answer.
	full map[asked]bool
	// ages is how old the sessions were that ran (selectacct's NoteAges).
	ages budget.Burned
}

// Play runs a policy through a scenario. An error means the run's books do not
// balance or the policy named an account that does not exist; a poor result is
// not an error.
func Play(sc Scenario, policy Policy) (map[accounts.Provider]*Tally, error) {
	r := newRun(sc, policy)
	for tick := range sc.ticks() {
		if err := r.tick(tick); err != nil {
			return nil, err
		}
	}
	return r.close()
}

func newRun(sc Scenario, policy Policy) *run {
	r := &run{world: newWorld(sc), policy: policy, pool: &Pool{Came: map[string][]float64{}}}
	for at, hours := range sc.came {
		r.pool.Came[at] = slices.Clone(hours)
	}
	_, r.lapse = sc.idle()
	for _, a := range r.accounts {
		r.pool.Accounts = append(r.pool.Accounts, &Reading{Account: Account{ID: a.ID, Provider: a.Provider, Daemon: a.Daemon, Reserve: a.Reserve}})
	}
	for _, s := range sc.sessions() {
		r.jobs = append(r.jobs, &job{Session: s, on: nowhere, cached: nowhere})
	}
	for _, book := range r.books {
		book.AfterExpiry = math.NaN()
	}
	if o, ok := policy.(Observer); ok {
		for _, p := range sc.before() {
			o.Observe(p)
		}
	}
	return r
}

func (r *run) close() (map[accounts.Provider]*Tally, error) {
	for _, a := range r.accounts {
		w := a.Week()
		r.books[a.Provider].AtEnd += w.Left()
		if a.Daemon == home {
			r.books[a.Provider].EndHome += w.Left()
		}
		r.books[a.Provider].Earned += w.Size * (1 - w.Rolls.Sub(r.now).Hours()/w.Window.Hours())
	}
	for provider, book := range r.books {
		if err := book.check(); err != nil {
			return nil, fmt.Errorf("%s: %w", provider, err)
		}
	}
	return r.books, nil
}

func (r *run) tick(tick int) error {
	r.advance(tick)
	if tick%int(time.Hour/step) == 0 {
		for _, from := range []string{home, elsewhere} {
			for provider := range r.books {
				at := workOf(from, provider)
				r.pool.Came[at] = append(r.pool.Came[at], 0)
			}
		}
	}
	for provider, book := range r.books {
		if tick == r.lapse[provider] {
			book.AfterExpiry = r.held(provider)
		}
	}
	r.sweep()
	r.goOn()
	for i := range r.accounts {
		if reading := r.pool.Accounts[i]; !reading.Down && r.wantsClaim(i) {
			r.claim(i)
		}
	}
	running := r.jobs[:0]
	for i, j := range r.jobs {
		if j.Start.After(r.now) {
			running = append(running, r.jobs[i:]...)
			break
		}
		if !j.Start.Add(j.Length).After(r.now) {
			r.leave(j)
			continue
		}
		running = append(running, j)
		if err := r.work(j); err != nil {
			return err
		}
	}
	r.jobs = running
	r.noteDry()
	return nil
}

// goOn puts on each reading how long its sessions are expected to go on. They are all
// subagents.
func (r *run) goOn() {
	for _, j := range r.jobs {
		if j.on != nowhere && r.accounts[j.on].Provider == claude {
			keep := 1 - step.Hours()/200
			r.ages.Spent = r.ages.Spent*keep + r.now.Sub(j.Start).Hours()*step.Hours()
			r.ages.Hours = r.ages.Hours*keep + step.Hours()
		}
	}
	for _, reading := range r.pool.Accounts {
		if reading.Hours = 0; reading.Live > 0 {
			reading.Hours = r.ages.PerSession(2.5)
		}
	}
}

// held is the share of a full pool a provider's accounts hold.
func (r *run) held(provider accounts.Provider) float64 {
	left, size := 0.0, 0.0
	for _, a := range r.accounts {
		if a.Provider == provider {
			left += a.Week().Left()
			size += a.Week().Size
		}
	}
	return left / size
}

// sweep reads every account again, unless usage cannot be read, and shows the
// policy the pool.
func (r *run) sweep() {
	if f, ok := r.policy.(Forgetter); ok && r.forgotten {
		f.Forget()
	}
	r.forgotten = false
	r.pool.Now, r.full = r.now, map[asked]bool{}
	for i, a := range r.accounts {
		r.pool.Accounts[i].Down = r.isDown(a)
		if !r.stale.After(r.now) {
			r.read(i)
		}
	}
	if o, ok := r.policy.(Observer); ok {
		o.Observe(r.pool)
	}
}

func (r *run) read(i int) {
	a, reading := r.accounts[i], r.pool.Accounts[i]
	reading.At = r.now
	reading.Meters = append(reading.Meters[:0], a.Meters...)
	reading.Resets = append(reading.Resets[:0], a.Resets...)
	for k := range reading.Meters {
		m := &reading.Meters[k]
		if m.Left() == 0 {
			m.Used = m.Size
		} else {
			m.Used = math.Floor(100*m.Used/m.Size+dust) / 100 * m.Size
		}
	}
}

// wantsClaim asks the policy about account i's next reset, if there is one and
// a reading has shown it.
func (r *run) wantsClaim(i int) bool {
	reading := r.pool.Accounts[i]
	return len(r.accounts[i].Resets) > 0 && len(reading.Resets) > 0 && r.policy.Claim(r.pool, reading)
}

// claim spends account i's next reset. The provider's answer is a reading. It
// reports false when the provider does not answer.
func (r *run) claim(i int) bool {
	if r.refusing.After(r.now) {
		return false
	}
	a := r.accounts[i]
	book := r.books[a.Provider]
	book.Claims++
	book.GivenBack += a.claim(r.now)
	r.read(i)
	r.full = map[asked]bool{}
	return true
}

// work runs j for one step. A limit it meets is a reading; the policy may
// claim there, and otherwise the session leaves.
func (r *run) work(j *job) error {
	book := r.books[ProviderOf(j.Model)]
	want := j.Rate * step.Hours()
	book.Asked += want
	hours := r.pool.Came[workOf(j.From, ProviderOf(j.Model))]
	hours[len(hours)-1] += want
	if j.Model == Fable {
		book.FableAsked += want
	}
	tried := map[int]bool{}
	for want > dust {
		if j.on == nowhere {
			if ok, err := r.place(j, tried); err != nil {
				return err
			} else if !ok {
				break
			}
		}
		a := r.accounts[j.on]
		if r.isDown(a) {
			if j.stuck.IsZero() {
				j.stuck = r.now
			}
			if r.now.Sub(j.stuck) < downGrace {
				break
			}
			r.leave(j)
			continue
		}
		j.stuck = time.Time{}
		if room := a.room(j.Model); room > 0 && !r.pool.Accounts[j.on].keptBack(r.now) {
			if j.cached != j.on && j.cached != nowhere {
				book.Moves++
				j.owes = rebuild[j.Model] * float64(j.Width)
			}
			j.cached = j.on
			spent := min(j.owes+want, room)
			a.spend(j.Model, spent, r.now)
			rebuilt := min(spent, j.owes)
			j.owes -= rebuilt
			want -= spent - rebuilt
			book.Rebuilt += rebuilt
			book.Served += spent - rebuilt
			if j.Model == Fable {
				book.Fable += spent - rebuilt
			}
			if want <= dust {
				break
			}
		}
		r.read(j.on)
		if r.wantsClaim(j.on) && r.claim(j.on) {
			continue
		}
		r.leave(j)
	}
	book.Refused += max(0, want)
	if j.From != elsewhere {
		book.RefusedHome += max(0, want)
	}
	return nil
}

func (r *run) leave(j *job) {
	if j.on != nowhere {
		r.pool.Accounts[j.on].Live--
		j.on, j.stuck = nowhere, time.Time{}
	}
}

// place asks the policy for an account. It takes no for an answer, and a
// second try at an account the session already met the limit of in this step.
func (r *run) place(j *job, tried map[int]bool) (bool, error) {
	if r.full[asked{j.From, j.Model}] {
		return false, nil
	}
	r.pool.From = j.From
	id := r.policy.Place(r.pool, j.Model)
	if id == "" {
		r.full[asked{j.From, j.Model}] = true
		return false, nil
	}
	for i, a := range r.accounts {
		if a.ID != id || a.Provider != ProviderOf(j.Model) {
			continue
		}
		if tried[i] {
			return false, nil
		}
		tried[i] = true
		j.on = i
		r.pool.Accounts[i].Live++
		return true, nil
	}
	return false, fmt.Errorf("the policy placed a %s session on %q, which is no account of the pool", j.Model, id)
}

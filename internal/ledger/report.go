package ledger

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/models"
)

// Report is what `sr stats` shows: the ledgers of all daemons laid together.
type Report struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Begins is that nothing is known from before From.
	Begins bool    `json:"begins,omitempty"`
	Pools  []*Pool `json:"pools"`
	// Unpriced are the models whose tokens are counted and whose dollars are not.
	Unpriced []string `json:"unpriced,omitempty"`
	// Missing says what the figures lack, a sentence each.
	Missing []string `json:"missing,omitempty"`
}

// Pool is the accounts of one provider.
type Pool struct {
	Provider string `json:"provider"`
	Figures
	Resets   []Reset    `json:"surprise_resets,omitempty"`
	Worth    []Worth    `json:"worth,omitempty"`
	Accounts []*Account `json:"accounts"`
}

type Account struct {
	Name string `json:"name"`
	Plan string `json:"plan,omitempty"`
	Figures
	Budgets []Budget `json:"budgets,omitempty"`
	seen    int64
}

// Figures are of one account or of many. Budgets are counted when they have ended and were seen whole.
type Figures struct {
	Given float64 `json:"given"`
	Used  float64 `json:"used"`
	// Lost is by what ended the budget, UsedOf by what gave it: a week that rolled, a surprise reset, an own one.
	Lost   map[End]float64 `json:"lost"`
	UsedOf map[End]float64 `json:"used_of"`
	// Cut is how many surprise resets reached an account.
	Cut int `json:"cut"`
	// Idle is the time in which no week had begun, and Weeks all the time that the budgets and the idle time took: what the
	// plans alone would have given.
	Idle  float64 `json:"idle"`
	Weeks float64 `json:"weeks"`
	Open  Running `json:"open"`
	// Last is the last seven days, and Average a week on average.
	Last    Spend `json:"last_7_days"`
	Average Spend `json:"average_week"`
}

// Running is the weeks that run now.
type Running struct {
	Weeks   int       `json:"weeks"`
	Used    float64   `json:"used"`
	Unbegun int       `json:"unbegun"`
	Roll    time.Time `json:"next_roll,omitzero"`
}

// Spend is tokens and what they would have cost at the provider's API.
type Spend struct {
	New    float64 `json:"new_input"`
	Read   float64 `json:"cache_read"`
	Write  float64 `json:"cache_write"`
	Output float64 `json:"output"`
	USD    USD     `json:"usd"`
	// Switched and Expired are the part of the dollars that went into sending anew what a cache had held.
	Switched float64 `json:"switching_usd"`
	Expired  float64 `json:"expired_usd"`
}

func (s Spend) Tokens() float64 { return s.New + s.Read + s.Write + s.Output }

func (s *Spend) add(o Spend, times float64) {
	s.New += o.New * times
	s.Read += o.Read * times
	s.Write += o.Write * times
	s.Output += o.Output * times
	s.USD.Add(USD{o.USD.New * times, o.USD.Read * times, o.USD.Write * times, o.USD.Output * times, o.USD.Total * times})
	s.Switched += o.Switched * times
	s.Expired += o.Expired * times
}

func (f *Figures) add(o Figures) {
	f.Given, f.Used, f.Cut, f.Idle, f.Weeks = f.Given+o.Given, f.Used+o.Used, f.Cut+o.Cut, f.Idle+o.Idle, f.Weeks+o.Weeks
	for end, lost := range o.Lost {
		f.Lost[end] += lost
	}
	for end, used := range o.UsedOf {
		f.UsedOf[end] += used
	}
	f.Open.Weeks, f.Open.Used, f.Open.Unbegun = f.Open.Weeks+o.Open.Weeks, f.Open.Used+o.Open.Used, f.Open.Unbegun+o.Open.Unbegun
	if f.Open.Roll.IsZero() || !o.Open.Roll.IsZero() && o.Open.Roll.Before(f.Open.Roll) {
		f.Open.Roll = o.Open.Roll
	}
	f.Last.add(o.Last, 1)
	f.Average.add(o.Average, 1)
}

func newFigures() Figures { return Figures{Lost: map[End]float64{}, UsedOf: map[End]float64{}} }

// Reset is one surprise reset, with all the accounts that it reached. Used is how much of them was used by then: at 100% it
// came at the perfect time.
type Reset struct {
	At       time.Time `json:"at"`
	Accounts int       `json:"accounts"`
	Used     float64   `json:"used"`
}

// resetReach is the time within which one reset reaches all accounts.
const resetReach = 6 * 3600

// Worth is what a whole week of a plan does, at API prices, by the budgets that one model used.
type Worth struct {
	Plan    string  `json:"plan"`
	Model   string  `json:"model"`
	Median  float64 `json:"median_usd"`
	Least   float64 `json:"least_usd"`
	Most    float64 `json:"most_usd"`
	Budgets int     `json:"budgets"`
	// LeftOut is the budgets that came to under a third of the median: work outside subrouter used them, which nobody
	// counted here (the coordinator, 2026-12-27).
	LeftOut int `json:"left_out,omitempty"`
}

const (
	// A budget says what a week is worth when this much of it was used, and this much of that by one model.
	worthUsed, worthOneModel = 0.4, 0.9
	worthOutside             = 1.0 / 3
)

// ReportOf lays the pages of a daemon and of its boxes together. With only, just the accounts whose name it takes count.
func ReportOf(page Page, only func(name string) bool) Report {
	pages := append([]Page{page}, page.Boxes...)
	names := map[Of]Name{}
	report := Report{To: time.Unix(page.To, 0), From: time.Unix(page.From, 0)}
	began, counted := int64(0), int64(0)
	for _, p := range pages {
		for _, name := range p.Names {
			name.Label = cmp.Or(name.Label, name.Account)
			names[name.Of] = name
		}
		if p.Began > 0 && (began == 0 || p.Began < began) {
			began = p.Began
		}
		for _, line := range p.Lines {
			if line.Day != nil && (counted == 0 || line.since() < counted) {
				counted = line.since()
			}
		}
	}
	if began > page.From {
		report.From, report.Begins = time.Unix(began, 0), true
	}
	for _, p := range pages {
		where := cmp.Or(p.Box, "this machine")
		switch {
		case p.Unread != "":
			report.Missing = append(report.Missing, where+" gave no ledger, and its accounts are not in these figures: "+p.Unread)
		case p.Began == 0:
			report.Missing = append(report.Missing, where+" has nothing in its ledger yet")
		case p.Began > max(began, page.From)+week:
			report.Missing = append(report.Missing, "The ledger of "+where+" begins on "+time.Unix(p.Began, 0).Format("Jan 2"))
		}
	}
	accounts, unpriced := map[Of]*Account{}, map[string]bool{}
	accountOf := func(of Of) *Account {
		name, held := names[of]
		if held {
			of.Account = name.Label
		}
		if only != nil && !only(of.Account) {
			return nil
		}
		if accounts[of] == nil {
			accounts[of] = &Account{Name: of.Account, Figures: newFigures()}
		}
		accounts[of].Plan = cmp.Or(name.Plan, accounts[of].Plan)
		return accounts[of]
	}
	for _, p := range pages {
		for _, line := range p.Lines {
			account := accountOf(line.Of())
			if account == nil {
				continue
			}
			if account.seen == 0 || line.since() < account.seen {
				account.seen = line.since()
			}
			if line.Budget != nil {
				account.Budgets = append(account.Budgets, *line.Budget)
				continue
			}
			spent, priced := spendOf(line.Model, line.Date, line.Tokens)
			if !priced {
				unpriced[line.Model] = true
			}
			account.Average.add(spent, 1)
			if line.since() >= page.To-week {
				account.Last.add(spent, 1)
			}
		}
	}
	pools := map[string]*Pool{}
	for of, account := range accounts {
		pool := pools[of.Provider]
		if pool == nil {
			pool = &Pool{Provider: of.Provider, Figures: newFigures()}
			pools[of.Provider] = pool
		}
		if days := page.To - max(page.From, counted, account.seen-account.seen%day); days > 0 {
			all := account.Average
			account.Average = Spend{}
			account.Average.add(all, float64(week)/float64(days))
		}
		account.Budgets = together(account.Budgets)
		account.count()
		pool.add(account.Figures)
		pool.Accounts = append(pool.Accounts, account)
	}
	for _, pool := range pools {
		slices.SortFunc(pool.Accounts, func(a, b *Account) int {
			return cmp.Or(cmp.Compare(b.Average.USD.Total, a.Average.USD.Total), cmp.Compare(a.Name, b.Name))
		})
		pool.Resets, pool.Worth = resetsOf(pool.Accounts), worthOf(pool.Accounts)
		report.Pools = append(report.Pools, pool)
	}
	// The owner, 2026-12-27: "I also generally care more about Codex than Claude".
	slices.SortFunc(report.Pools, func(a, b *Pool) int { return strings.Compare(b.Provider, a.Provider) })
	report.Unpriced = slices.Sorted(maps.Keys(unpriced))
	return report
}

func spendOf(model, date string, t Tokens) (Spend, bool) {
	price, _, ok := models.PriceOn(model, date)
	return Spend{New: float64(t.New), Read: float64(t.Read), Write: float64(t.Write5m + t.Write1h + t.WriteUnsplit), Output: float64(t.Output),
		USD: t.Cost(price), Switched: t.Again(price, t.Switched, t.SwitchedShort), Expired: t.Again(price, t.Expired, t.ExpiredShort)}, ok || t == Tokens{}
}

// Whole says that a budget was seen from its beginning to its end.
func (b Budget) Whole() bool { return b.Given > 0 && !b.First && b.End != Unseen && b.End != Open }

// together is the budgets that several daemons saw of one account as one row. A budget that two of them saw counts once. One
// whose account went from one to the other in the middle of the week is put together from its halves.
func together(all []Budget) []Budget {
	slices.SortStableFunc(all, func(a, b Budget) int { return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(b.To, a.To)) })
	var out []Budget
	for _, b := range all {
		if n := len(out); n > 0 {
			last := &out[n-1]
			both, shorter := min(last.To, b.To)-max(last.From, b.From), min(last.To-last.From, b.To-b.From)
			if both >= 0 && 2*both >= shorter || last.End == Unseen && b.First && max(last.Roll-b.Roll, b.Roll-last.Roll) <= Flap {
				*last = last.with(b)
				continue
			}
		}
		out = append(out, b)
	}
	return out
}

func (b Budget) with(other Budget) Budget {
	if other.Whole() && !b.Whole() {
		b, other = other, b
	}
	if !b.Whole() && other.Given > 0 {
		b.Given, b.Used = max(b.Given, other.Given), max(b.Used, other.Used)
		if other.To > b.To {
			b.To, b.End, b.Roll = other.To, other.End, other.Roll
		}
	}
	did := maps.Clone(b.Did)
	for model, tokens := range other.Did {
		if did == nil {
			did = map[string]Tokens{}
		}
		tokens.Add(did[model])
		did[model] = tokens
	}
	b.Did = did
	return b
}

// count adds up the account's budgets.
func (a *Account) count() {
	gave := Rolled // what gave the budget: the end of the one before it
	for _, b := range a.Budgets {
		took := float64(b.To-b.From) / float64(week)
		switch {
		case b.Given == 0:
			a.Idle += took
			a.Weeks += took
			if b.End == Open {
				a.Open.Unbegun++
			}
			continue
		case b.End == Open:
			a.Open = Running{Weeks: 1, Used: b.Used - (b.Given - 1)}
			if b.Roll > 0 {
				a.Open.Roll = time.Unix(b.Roll, 0)
			}
		case b.Whole():
			a.Given += b.Given
			a.Used += b.Used
			a.Weeks += took
			a.Lost[b.End] += b.Lost()
			// The part of the week that a Fable reset gave back is of an own reset.
			a.UsedOf[Own] += b.Given - 1
			a.UsedOf[gave] += b.Used - (b.Given - 1)
			if b.End == Surprise {
				a.Cut++
			}
		}
		if gave = b.End; gave != Surprise && gave != Own {
			gave = Rolled
		}
	}
}

func resetsOf(accounts []*Account) []Reset {
	type cut struct {
		Budget
		of *Account
	}
	var cuts []cut
	for _, account := range accounts {
		for _, b := range account.Budgets {
			if b.Whole() && b.End == Surprise {
				cuts = append(cuts, cut{b, account})
			}
		}
	}
	slices.SortFunc(cuts, func(a, b cut) int { return cmp.Compare(a.To, b.To) })
	var out []Reset
	reached := map[*Account]bool{} // by the last one; what reaches an account again is another
	for _, cut := range cuts {
		if n := len(out); n == 0 || reached[cut.of] || cut.To-out[n-1].At.Unix() > resetReach {
			out = append(out, Reset{At: time.Unix(cut.To, 0)})
			clear(reached)
		}
		reached[cut.of] = true
		reset := &out[len(out)-1]
		reset.Accounts++
		reset.Used += (1 - cut.Lost() - reset.Used) / float64(reset.Accounts)
	}
	return out
}

// Value is what was done with the budget at API prices, the model that did most of it, and that model's share.
func (b Budget) Value() (usd float64, model string, share float64) {
	most := 0.0
	for name, tokens := range b.Did {
		spent, _ := spendOf(name, time.Unix(b.From, 0).UTC().Format(time.DateOnly), tokens)
		usd += spent.USD.Total
		if spent.USD.Total > most {
			model, most = name, spent.USD.Total
		}
	}
	if usd > 0 {
		share = most / usd
	}
	return usd, model, share
}

func worthOf(accounts []*Account) []Worth {
	values := map[[2]string][]float64{}
	for _, account := range accounts {
		for _, b := range account.Budgets {
			if usd, model, share := b.Value(); b.Whole() && b.Used >= worthUsed && usd > 0 && share >= worthOneModel {
				key := [2]string{cmp.Or(b.Plan, account.Plan), model}
				values[key] = append(values[key], usd/b.Used)
			}
		}
	}
	var out []Worth
	for key, each := range values {
		slices.Sort(each)
		first, _ := slices.BinarySearch(each, median(each)*worthOutside)
		kept := each[first:]
		out = append(out, Worth{Plan: key[0], Model: key[1], Median: median(kept), Least: kept[0], Most: kept[len(kept)-1], Budgets: len(kept), LeftOut: first})
	}
	slices.SortFunc(out, func(a, b Worth) int {
		return cmp.Or(strings.Compare(a.Plan, b.Plan), cmp.Compare(b.Budgets, a.Budgets), strings.Compare(a.Model, b.Model))
	})
	return out
}

func median(sorted []float64) float64 {
	n := len(sorted)
	return (sorted[(n-1)/2] + sorted[n/2]) / 2
}

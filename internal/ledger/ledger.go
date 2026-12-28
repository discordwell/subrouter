// Package ledger is the memory of what each account gave and what was done with it. The records that it is made from are
// dropped after some weeks (usage-history.jsonl, token-usage.jsonl). The daemon that holds an account writes one line for
// each of its budgets that has ended, and one for each day and model, and they are kept for ever. `sr stats` reads them.
//
// A budget is one full weekly meter. An account is given one when its week rolls, one when it uses a saved reset, and one
// when the provider resets it by surprise. The ledger holds tokens and no dollars, so a price that is put right puts the past
// right too.
package ledger

import (
	"math"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// File is the ledger's name in the folder of the daemon's records.
const File = "account-ledger.jsonl"

// Line is a budget or a day of one account.
type Line struct {
	Provider string `json:"p"`
	Account  string `json:"a"`
	*Budget
	*Day
}

// End is what ended a budget.
type End string

const (
	// Rolled is a week that ran out.
	Rolled End = "rolled"
	// Surprise is a reset by the provider that nobody here asked for.
	Surprise End = "surprise"
	// Own is a saved reset that this daemon used.
	Own End = "own"
	// Idle is no budget: it is time in which the account's week had not begun, in pieces of seven days at most.
	Idle End = "idle"
	// Unseen is a budget whose account left this daemon before it ended.
	Unseen End = "unseen"
	// Open is a budget that still runs. The file has none.
	Open End = "open"
)

// Budget is one weekly meter of an account, from the first reading of it to the first of the next. Times are in Unix seconds.
type Budget struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
	// Given is 1, and more by the part that a reset of Claude's Fable limit gave back within the week. Used is of the same
	// measure, so what is lost is the difference.
	Given float64 `json:"given,omitempty"`
	Used  float64 `json:"used,omitempty"`
	End   End     `json:"end"`
	// First is a budget that had begun before the first reading.
	First bool `json:"first,omitempty"`
	// Roll is when the week was to end.
	Roll int64  `json:"roll,omitempty"`
	Plan string `json:"plan,omitempty"`
	// Did is what was done with it through this daemon, by model. It is absent when the tokens of its first hours were no
	// longer known.
	Did map[string]Tokens `json:"did,omitempty"`
}

// Lost is what was left of the budget when it ended.
func (b Budget) Lost() float64 { return b.Given - b.Used }

// Day is what one model did on an account on one day, in UTC.
type Day struct {
	Date  string `json:"d"`
	Model string `json:"m"`
	Turns int64  `json:"n,omitempty"`
	Tokens
}

// Tokens is tokens by kind.
type Tokens struct {
	// New is input that was neither read from a cache nor written to one.
	New          int64 `json:"i,omitempty"`
	Read         int64 `json:"r,omitempty"`
	Write5m      int64 `json:"w5,omitempty"`
	Write1h      int64 `json:"w1,omitempty"`
	WriteUnsplit int64 `json:"w,omitempty"`
	Output       int64 `json:"o,omitempty"`
	// Switched and Expired are the part of the input that a cache had held and that was sent anew: because subrouter moved
	// the chat to another account or served another model, and because the chat was idle until the cache ran out. The short
	// ones are the part of each that was written for a short time.
	Switched      int64 `json:"sw,omitempty"`
	SwitchedShort int64 `json:"sw5,omitempty"`
	Expired       int64 `json:"ex,omitempty"`
	ExpiredShort  int64 `json:"ex5,omitempty"`
}

func (t *Tokens) Add(other Tokens) {
	t.New += other.New
	t.Read += other.Read
	t.Write5m += other.Write5m
	t.Write1h += other.Write1h
	t.WriteUnsplit += other.WriteUnsplit
	t.Output += other.Output
	t.Switched += other.Switched
	t.SwitchedShort += other.SwitchedShort
	t.Expired += other.Expired
	t.ExpiredShort += other.ExpiredShort
}

// Part is the share of n.
func Part(n int64, share float64) int64 { return int64(math.Round(float64(n) * share)) }

// Part is the share of t that falls to a budget which has only a part of the hour.
func (t Tokens) Part(share float64) Tokens {
	of := func(n int64) int64 { return Part(n, share) }
	return Tokens{of(t.New), of(t.Read), of(t.Write5m), of(t.Write1h), of(t.WriteUnsplit), of(t.Output),
		of(t.Switched), of(t.SwitchedShort), of(t.Expired), of(t.ExpiredShort)}
}

// Of is one account at one provider.
type Of struct{ Provider, Account string }

func (l Line) Of() Of { return Of{l.Provider, l.Account} }

// Book is a ledger as it is read. Two workers, or one that died while it wrote, may have written the same thing twice, so
// a day counts once, and of an account's budgets one only when it follows the last.
type Book struct {
	Lines []Line
	// Until is the end of each account's last budget.
	Until map[Of]int64
	days  map[dayKey]bool
}

type dayKey struct {
	Of
	date, model string
}

// Flap is how long after a reset a provider's page may still give the old week in turns with the new one.
const Flap = 90 * 60

// Read reads the ledger at path. With no file it is empty.
func Read(path string) (*Book, error) {
	book := &Book{Until: map[Of]int64{}, days: map[dayKey]bool{}}
	return book, fsutil.ReadLines(path, func(line Line) { book.Take(line) })
}

// Take adds a line, and says whether the ledger lacked it.
func (b *Book) Take(line Line) bool {
	switch {
	case line.Provider == "" || line.Account == "":
		return false
	case line.Day != nil:
		key := dayKey{line.Of(), line.Date, line.Model}
		if b.days[key] {
			return false
		}
		b.days[key] = true
	case line.Budget != nil:
		if until, known := b.Until[line.Of()]; known && (line.To <= until || line.From < until-Flap) {
			return false
		}
		b.Until[line.Of()] = line.To
	default:
		return false
	}
	b.Lines = append(b.Lines, line)
	return true
}

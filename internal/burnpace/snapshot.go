// Package burnpace turns what each usage source said into the 7-day burn-pace
// read-out: Snapshot (what was read), Derive to a Model (what it means), then
// text.
//
// The package reads no clock, environment, file or socket. Every rule of the
// read-out lives here: which window is the week, which sources count, what is
// too old to count, how duplicates merge, and every word the page prints.
package burnpace

import "time"

// Snapshot is what one read-out was told, source by source, before any
// judgement. The zero Snapshot is "nothing was read".
type Snapshot struct {
	// Local is this machine's own accounts, from its daemon.
	Local Reading
	// Boxes are the boxes that the daemon keeps a link to, in its order.
	Boxes []Box
	// BoxesUnread is why the daemon did not say how its boxes stand, short and
	// safe to print; "" when it did.
	BoxesUnread string
}

// Reading is what the daemon said of this machine's own accounts, or why it
// said nothing. The zero Reading is unread, so an unread source can never be
// drawn as an empty pool; an empty pool is built on purpose with Answered().
type Reading struct {
	state  readState
	rows   []Row
	reason string
}

type readState uint8

const (
	readUnread readState = iota
	readAnswered
)

// Answered is a source that answered. No rows means a measured, empty pool.
func Answered(rows ...Row) Reading { return Reading{state: readAnswered, rows: rows} }

// Unread is a source that did not answer. reason is printed as given, so the
// caller makes it short and safe first. An empty reason prints as
// "read failed".
func Unread(reason string) Reading { return Reading{state: readUnread, reason: reason} }

// Box is a box as the daemon has it, built by exactly one of BoxCurrent,
// BoxLastGood and BoxBodiless. The zero Box is no box and is skipped.
type Box struct {
	name   string
	link   LinkState
	rows   []Row
	asOf   time.Time
	reason string
}

// LinkState is what the daemon holds for a box.
type LinkState uint8

const (
	// LinkNone is the zero value: no box.
	LinkNone LinkState = iota
	// LinkCurrent is a body the daemon's latest read returned.
	LinkCurrent
	// LinkLastGood is an older body the daemon kept because its latest read
	// of the box failed.
	LinkLastGood
	// LinkBodiless is a box the daemon holds no body for.
	LinkBodiless
)

// BoxCurrent is a box the daemon reached, with the body it read at asOf.
// A zero asOf counts with no age and no rebase of its reset clocks.
func BoxCurrent(name string, asOf time.Time, rows ...Row) Box {
	return Box{name: name, link: LinkCurrent, rows: rows, asOf: asOf}
}

// BoxLastGood is a box the daemon's latest read failed on, with the last
// body it holds. A zero asOf is "of unknown age" and is never counted. An
// empty reason prints as "its latest read failed".
func BoxLastGood(name string, asOf time.Time, reason string, rows ...Row) Box {
	return Box{name: name, link: LinkLastGood, rows: rows, asOf: asOf, reason: reason}
}

// BoxBodiless is a box the daemon holds no body for. An empty reason prints
// as "no reading yet".
func BoxBodiless(name, reason string) Box {
	return Box{name: name, link: LinkBodiless, reason: reason}
}

// Row is one account as a daemon published it: the facts the read-out uses
// and the windows. Which window is the week is this package's rule
// (weekRules), so a Row carries all of them.
type Row struct {
	Provider    string // only providers in weekRules are counted or named
	ID          string // "" is never counted and never named
	Label       string // what the page calls the account; "" names it by its ID
	AuthMode    string // "", "oauth", or anything else; gates only the naming of a left-out row
	AuthChecked bool
	AuthValid   bool
	SweepCut    bool
	Error       string
	// Size is the plan's week in weeks of its provider's standard plan; 0 counts as 1.
	Size    float64
	Windows []Window
}

// Window is one quota window of a Row, in the daemon's own units.
type Window struct {
	Name string
	// Feature names the model pool a window belongs to; "" is account-wide.
	Feature           string
	UsedPercent       float64
	LimitSeconds      int64
	ResetAfterSeconds int64 // relative to the reading, not to now
}

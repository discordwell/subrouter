package ledger

import (
	"time"

	"github.com/discordwell/subrouter/internal/models"
)

const (
	day  = int64(24 * 3600)
	week = 7 * day
	// DayWait is how long after its midnight (UTC) a day is whole: by then every worker has written what it counted.
	DayWait = int64(3600)
)

// Page is a daemon's ledger of the last weeks.
type Page struct {
	// Box is the name of the box that it is of, and Unread why there is nothing of it.
	Box    string `json:"box,omitempty"`
	Unread string `json:"unread,omitempty"`
	// From and To bound the weeks, each of seven whole days. Began is when the ledger begins, 0 while it is empty.
	From  int64  `json:"from"`
	To    int64  `json:"to"`
	Began int64  `json:"began,omitempty"`
	Names []Name `json:"names,omitempty"`
	Lines []Line `json:"lines"`
	Boxes []Page `json:"boxes,omitempty"`
}

// Name is an account that a daemon holds now.
type Name struct {
	Of
	Label string `json:"label,omitempty"`
	Plan  string `json:"plan,omitempty"`
}

// PageOf is the lines of the last weeks before now. The days of a week are one line for each model, or two where its price
// changed on one of them, so that a page of a year still crosses a thin line.
func PageOf(lines []Line, weeks int, now time.Time) Page {
	to := now.Unix() - DayWait
	to -= to % day
	page := Page{From: to - int64(weeks)*week, To: to, Lines: []Line{}}
	type key struct {
		Of
		model, price string
		week         int64
	}
	sums := map[key]*Day{}
	for _, line := range lines {
		at := line.since()
		if page.Began == 0 || at < page.Began {
			page.Began = at
		}
		if line.Budget != nil {
			if line.To >= page.From {
				page.Lines = append(page.Lines, line)
			}
			continue
		}
		if at < page.From || at >= to {
			continue
		}
		_, price, _ := models.PriceOn(line.Model, line.Date)
		in := key{line.Of(), line.Model, price, (at - page.From) / week}
		sum := sums[in]
		if sum == nil {
			sum = &Day{Date: line.Date, Model: line.Model}
			sums[in] = sum
			page.Lines = append(page.Lines, Line{Provider: line.Provider, Account: line.Account, Day: sum})
		}
		sum.Date = min(sum.Date, line.Date)
		sum.Turns += line.Turns
		sum.Add(line.Tokens)
	}
	return page
}

func (l Line) since() int64 {
	if l.Budget != nil {
		return l.From
	}
	at, _ := time.Parse(time.DateOnly, l.Date)
	return at.Unix()
}

package session

import (
	"slices"
	"time"
)

// Spent is what a session's turns took of one account: tokens, the ones read from a cache too, and what they cost at the API's list
// prices.
type Spent struct {
	Place
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	InputTokens  int64     `json:"input_tokens,omitempty"`
	OutputTokens int64     `json:"output_tokens,omitempty"`
	CostUSD      float64   `json:"cost_usd,omitempty"`
	// Unpriced is how many of the tokens are of a model without a list price.
	Unpriced int64 `json:"unpriced_tokens,omitempty"`
	// Since is from when it is counted, where the session had turns there before that. Nobody saves it: a daemon says it with its answer
	// (Assignment.UncountedBefore).
	Since time.Time `json:"counted_since,omitzero"`
}

func (s *Spent) add(more Spent, sign int64) {
	s.InputTokens += sign * more.InputTokens
	s.OutputTokens += sign * more.OutputTokens
	s.CostUSD += float64(sign) * more.CostUSD
	s.Unpriced += sign * more.Unpriced
}

// AddSpent is spent with more in it, by account, in the order in which each first served. It leaves both as they are.
func AddSpent(spent []Spent, more ...Spent) []Spent {
	spent = slices.Clone(spent)
	for _, turn := range more {
		i := slices.IndexFunc(spent, func(s Spent) bool { return s.Place == turn.Place })
		if i < 0 {
			spent = append(spent, turn)
			continue
		}
		sum := &spent[i]
		sum.add(turn, 1)
		if turn.From.Before(sum.From) {
			sum.From = turn.From
		}
		sum.To, sum.Since = later(sum.To, turn.To), later(sum.Since, turn.Since)
	}
	slices.SortStableFunc(spent, func(a, b Spent) int { return a.From.Compare(b.From) })
	return spent
}

// sinceSpent is what now has more than was.
func sinceSpent(now, was []Spent) []Spent {
	now = slices.Clone(now)
	for i := range now {
		for _, old := range was {
			if old.Place == now[i].Place {
				now[i].add(old, -1)
			}
		}
	}
	return now
}

// Spend adds what a turn took to the first of these sessions that has a record. No turn waits for that: a timer saves it.
func (s *Store) Spend(agentType string, sessionIDs []string, turn Spent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshLocked()
	for _, id := range sessionIDs {
		key := ScopedSessionKey(agentType, id)
		if known, ok := s.data.rows[key]; ok {
			known.Spent = AddSpent(known.Spent, turn)
			s.data.put(key, known)
			s.saveWithinLocked(timesSavedWithin)
			return
		}
	}
}

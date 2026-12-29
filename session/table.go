package session

import (
	"maps"
	"time"
)

// table is the assignments by scoped key, with what a walk over all of them
// would otherwise be needed for. Only put and drop change it, so neither can
// be forgotten: a request reads the counts several times, and the store holds
// thousands of sessions (PATCHES §154).
type table struct {
	rows map[string]Assignment
	// counts is how many rows each holder has.
	counts map[Holder]int
	// unsaved is the rows changed since the file was last read or written, each
	// as the file has it; nil for one the file does not have.
	unsaved map[string]*Assignment
}

func (t *table) put(key string, assignment Assignment) {
	t.changing(key)
	if t.rows == nil {
		t.rows, t.counts = map[string]Assignment{}, map[Holder]int{}
	}
	t.rows[key] = assignment
	t.counts[Holder{assignment.AgentType, assignment.AccountID}]++
}

func (t *table) drop(key string) {
	t.changing(key)
	delete(t.rows, key)
}

// changing takes the row at key out of the counts and notes it as unsaved.
func (t *table) changing(key string) {
	var was *Assignment
	if row, ok := t.rows[key]; ok {
		was = &row
		holder := Holder{row.AgentType, row.AccountID}
		if t.counts[holder]--; t.counts[holder] == 0 {
			delete(t.counts, holder)
		}
	}
	if _, noted := t.unsaved[key]; !noted {
		if t.unsaved == nil {
			t.unsaved = map[string]*Assignment{}
		}
		t.unsaved[key] = was
	}
}

// loadedTable is a file's assignments as this version keys them, with every
// agent type and session ID normalized. Where one does not say since when it is
// counted, that is the first turn that anybody in the file has counted, or now.
func loadedTable(file map[string]Assignment, now time.Time) table {
	var out table
	counting := now
	for _, assignment := range file {
		for _, spent := range assignment.Spent {
			if spent.From.Before(counting) {
				counting = spent.From
			}
		}
	}
	for key, assignment := range file {
		if assignment.SessionID == "" {
			assignment.SessionID = key
		}
		assignment.AgentType = NormalizeAgentType(assignment.AgentType)
		if assignment.AgentType == "" {
			assignment.AgentType = "codex"
		}
		assignment.SessionID = StickySessionID(assignment.AgentType, assignment.SessionID)
		if assignment.CountedSince.IsZero() {
			assignment.CountedSince = later(assignment.CreatedAt, counting)
		}
		nextKey := ScopedSessionKey(assignment.AgentType, assignment.SessionID)
		if existing, ok := out.rows[nextKey]; ok && existing.UpdatedAt.After(assignment.UpdatedAt) {
			continue
		}
		out.put(nextKey, assignment)
	}
	out.unsaved = nil
	return out
}

// redo makes the changes ours has not saved to t, which another process has
// written since. The outcome is as if each change had been written at once:
// theirs came later, so where both changed the same thing theirs stands.
func (t *table) redo(ours table) {
	for key, base := range ours.unsaved {
		mine, kept := ours.rows[key]
		theirs, there := t.rows[key]
		switch {
		case kept && there:
			if base == nil {
				base = &Assignment{}
			}
			t.put(key, mine.changedTo(theirs, *base))
		case kept && base == nil:
			t.put(key, mine)
		case !kept && there && base != nil && theirs.AccountID == base.AccountID && theirs.UpdatedAt.Equal(base.UpdatedAt):
			t.drop(key)
		}
	}
}

// changedTo is a with everything in which theirs differs from base.
func (a Assignment) changedTo(theirs, base Assignment) Assignment {
	if theirs.AccountID != base.AccountID {
		a.AccountID = theirs.AccountID
	}
	if theirs.UserEmail != base.UserEmail {
		a.UserEmail = theirs.UserEmail
	}
	if theirs.Chosen.At.After(a.Chosen.At) {
		a.Chosen = theirs.Chosen
	}
	if !maps.EqualFunc(theirs.Models, base.Models, func(t, b Served) bool { return t.Place == b.Place && t.At.Equal(b.At) }) {
		a.Models = maps.Clone(theirs.Models)
		if last, there := a.Models[a.MainModel]; there { // a's last answer was on that one
			last.At = later(last.At, a.AnsweredAt)
			a.Models[a.MainModel] = last
		}
	}
	if theirs.MainModel != base.MainModel {
		a.MainModel = theirs.MainModel
	}
	if !theirs.CreatedAt.Equal(base.CreatedAt) {
		a.CreatedAt = theirs.CreatedAt
	}
	if !theirs.CountedSince.Equal(base.CountedSince) {
		a.CountedSince = theirs.CountedSince
	}
	a.UpdatedAt, a.AnsweredAt = later(a.UpdatedAt, theirs.UpdatedAt), later(a.AnsweredAt, theirs.AnsweredAt)
	a.Spent = AddSpent(theirs.Spent, sinceSpent(a.Spent, base.Spent)...)
	return a
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

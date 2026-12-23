package session

import "time"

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
// agent type and session ID normalized.
func loadedTable(file map[string]Assignment) table {
	var out table
	for key, assignment := range file {
		if assignment.SessionID == "" {
			assignment.SessionID = key
		}
		assignment.AgentType = NormalizeAgentType(assignment.AgentType)
		if assignment.AgentType == "" {
			assignment.AgentType = "codex"
		}
		assignment.SessionID = StickySessionID(assignment.AgentType, assignment.SessionID)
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
	if theirs.MainModel != base.MainModel {
		a.MainModel = theirs.MainModel
	}
	if !theirs.CreatedAt.Equal(base.CreatedAt) {
		a.CreatedAt = theirs.CreatedAt
	}
	if !theirs.Held.Since.Equal(base.Held.Since) || !theirs.Held.Last.Equal(base.Held.Last) {
		a.Held = theirs.Held
	}
	if !same(theirs.Refugee, base.Refugee, func(a, b Refugee) bool { return a.Origin == b.Origin && a.PlacedAt.Equal(b.PlacedAt) }) {
		a.Refugee = theirs.Refugee
	}
	if !same(theirs.Waiting, base.Waiting, func(a, b Waiting) bool {
		return a.Peer == b.Peer && a.Account == b.Account && a.Since.Equal(b.Since)
	}) {
		a.Waiting = theirs.Waiting
	}
	a.UpdatedAt, a.AnsweredAt = later(a.UpdatedAt, theirs.UpdatedAt), later(a.AnsweredAt, theirs.AnsweredAt)
	return a
}

func same[T any](a, b *T, equal func(a, b T) bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return equal(*a, *b)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

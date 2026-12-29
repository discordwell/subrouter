package session

import (
	"iter"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/storepath"
)

// MaxRetainedAssignments bounds the on-disk and HTTP-visible routing history.
// The client may further cap its snapshot, but the daemon must never
// materialize an unbounded session map first.
const MaxRetainedAssignments = 512

// UserEmailRetention limits how long inactive self-reported identity metadata
// remains attached to a sticky routing assignment. The assignment itself is
// retained so a resumed session still reaches the same account.
const UserEmailRetention = 30 * 24 * time.Hour

// sessionActivityWriteInterval keeps active-session retention accurate without
// rewriting the shared store for every proxied request. It bounds how far a
// persisted UpdatedAt can lag real use, so it must stay well inside the warm
// window: upstream's 24h let a session in active use carry an UpdatedAt from
// yesterday, which the 512-entry prune then read as the oldest in the store.
const sessionActivityWriteInterval = 10 * time.Minute

// warmAssignmentRetention is the age below which the MaxRetainedAssignments
// prune never drops an assignment: for as long as its chat stays warm. A warm session moves only when its account
// is evicted; losing its assignment to a size cap would re-pick it cold, which
// is a move that is not an eviction. The write interval and timesSavedWithin
// are added because a persisted UpdatedAt lags the last turn by up to that
// much. If more than
// MaxRetainedAssignments assignments are warm at once, the store keeps them
// all: the bound yields to the warm rule, never the other way round.
func warmAssignmentRetention() time.Duration {
	return config.InForce().ChatStaysWarm.Duration + sessionActivityWriteInterval + timesSavedWithin
}

// answeredWriteInterval coalesces NoteAnswered's writes, as
// sessionActivityWriteInterval does Touch's: a session answered every few
// seconds rewrites the store once a minute, not once a turn.
const answeredWriteInterval = time.Minute

type Assignment struct {
	AgentType string    `json:"agent_type"`
	SessionID string    `json:"session_id"`
	AccountID string    `json:"account_id"`
	UserEmail string    `json:"user_email,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// AnsweredAt is when one of the session's model turns was last answered here:
	// from then its prompt cache lasts an hour. It lags the last answer by less than
	// answeredWriteInterval, and in the file by up to timesSavedWithin more.
	AnsweredAt time.Time `json:"answered_at,omitzero"`
	// MainModel is the pool model the client asked for on the session's
	// last main-thread model turn (NoteMainModel), before any router
	// rewrite. Empty is none recorded. A placement keeps it.
	MainModel string `json:"main_model,omitempty"`
	// Models is where the session's other main models were last served (Warm).
	Models map[string]Served `json:"models,omitempty"`
	// Chosen is the last choice of an account for the session that this daemon
	// made, or was told of.
	Chosen Chosen `json:"chosen,omitzero"`
	// Spent is what its turns took of each account of this daemon (Spend).
	Spent []Spent `json:"spent,omitempty"`
	// CountedSince is from when its turns are in Spent: its beginning, and for a session that is older than the counting the time at which
	// that began. A file of a build before this one has it not (loadedTable).
	CountedSince time.Time `json:"counted_since,omitzero"`
}

// UncountedBefore is until when the session had turns that are not in Spent, and zero where all of them are.
func (a Assignment) UncountedBefore() time.Time {
	if a.CountedSince.After(a.CreatedAt) {
		return a.CountedSince
	}
	return time.Time{}
}

// Place is an account, and the peer that has it, "" for the daemon that says so.
type Place struct {
	Account string `json:"account"`
	On      string `json:"on,omitempty"`
}

// Served is where a session was last answered on a model, and when.
type Served struct {
	Place
	At time.Time `json:"at"`
}

// Warm is where the session's other main models may still have their prompt cache.
func (a Assignment) Warm(now time.Time) map[string]Served {
	warm := map[string]Served{}
	for model, served := range a.Models {
		if now.Sub(served.At) < config.InForce().ChatStaysWarm.Duration {
			warm[model] = served
		}
	}
	return warm
}

// Chosen is where a session was sent, for a person who asks, and for a daemon that has
// forgotten in a restart which box it gave the session to.
type Chosen struct {
	Place
	At time.Time `json:"since,omitzero"`
	// Why is what spoke for the account, and Left why the session left From.
	Why  string `json:"why,omitempty"`
	From Place  `json:"before,omitzero"`
	Left string `json:"left,omitempty"`
	// Told: another daemon chose, and knows the rest.
	Told bool `json:"told,omitempty"`
}

// Holder is what sessions are counted by: an account and the agent type that
// uses it. A Codex account and a Claude profile may share an ID.
type Holder struct{ AgentType, AccountID string }

type Store struct {
	path string
	// saving is held through one save, or one change saved at once, and taken
	// before the lock file, which is taken before mu. So nothing that holds mu
	// waits for a disk or for another process.
	saving sync.Mutex
	mu     sync.Mutex
	data   table
	// lastUsed records, in memory only, when this process last looked a
	// session up (Get) or touched it. The prune reads it alongside UpdatedAt so
	// a session in active use through this daemon is never pruned even when
	// its persisted UpdatedAt is older (Touch coalesces writes, and a proxy
	// that does not call Touch leaves UpdatedAt at the last assignment).
	lastUsed map[string]time.Time
	// onDisk is the file that data was last read from or written to, and
	// known is false when the two may differ; a nil onDisk that is known is no
	// file. A file that is still that one is not read again: every request
	// looks sessions up several times (PATCHES §150). Every write replaces the
	// file, so another process's write is another file.
	onDisk os.FileInfo
	known  bool
	// writing is set while a save replaces the file. This process then holds
	// the lock file, so the new file is its own.
	writing bool
	// swept is when what has expired was last dropped (sweepLocked).
	swept time.Time
	// crowded is set when the last prune left more than
	// MaxRetainedAssignments, all of them warm. A new session then prunes
	// nothing: the next sweep does.
	crowded bool
	// behind is SaveBehind's mode, with the time of the next save, zero for
	// none, and its timer.
	behind bool
	saveAt time.Time
	timer  *time.Timer
	// torn is set when the file does not parse, until a save replaces it.
	torn bool
	// failing: a save failed, the log says so, and none has written the file since.
	failing atomic.Bool
	// lines is the file as last written, under saving; its of is under mu too.
	lines savedLines
	// writeFile durably replaces s.path; nil means fsutil.WriteFileAtomic.
	// Tests set it to make a rewrite fail, which a root-run container cannot
	// otherwise arrange with file permissions.
	writeFile func(path string, body []byte, mode os.FileMode) error
}

func NewStore(path string) (*Store, error) {
	store := &Store{path: path}
	err := store.saveWith(nil)
	if fsutil.Refused(err) {
		// Closed to this user, or a folder: as good as a torn one
		// (recoverCorruptLocked).
		if aside, moveErr := fsutil.SetAside(path); moveErr == nil {
			slog.Warn("session store cannot be read; moved it aside and starting with no sticky assignments", "path", path, "error", err, "moved_to", aside)
			err = store.saveWith(nil)
		}
	}
	if err != nil {
		return nil, err
	}
	return store, nil
}

func (s *Store) Get(agentType, sessionID string) (assignment Assignment, ok bool) {
	key := ScopedSessionKey(agentType, sessionID)
	// Recorded before the look, whose prune must already see this lookup: a
	// request for a session is use of it.
	s.mu.Lock()
	s.noteUsedLocked(key, time.Now().UTC())
	s.mu.Unlock()
	s.read(func() { assignment, ok = s.data.rows[key] })
	return assignment, ok
}

func (s *Store) noteUsedLocked(key string, at time.Time) {
	if s.lastUsed == nil {
		s.lastUsed = map[string]time.Time{}
	}
	s.lastUsed[key] = at
}

// blank is a session's record as the store keys it, on no account.
func blank(agentType, sessionID string, now time.Time) (key string, assignment Assignment) {
	agentType = NormalizeAgentType(agentType)
	if agentType == "" {
		agentType = "codex"
	}
	sessionID = StickySessionID(agentType, sessionID)
	return ScopedSessionKey(agentType, sessionID), Assignment{AgentType: agentType, SessionID: sessionID, CreatedAt: now, UpdatedAt: now, CountedSince: now}
}

// placedOn is a new placement of was, the session's record before it, on
// accountID. What belongs to the session stays.
func (a Assignment) placedOn(accountID, userEmail string, was Assignment) Assignment {
	a.AccountID, a.UserEmail = accountID, NormalizeUserEmail(userEmail)
	a.CreatedAt, a.AnsweredAt, a.Chosen = was.CreatedAt, was.AnsweredAt, was.Chosen
	a.MainModel, a.Models, a.Spent, a.CountedSince = was.MainModel, was.Models, was.Spent, was.CountedSince
	if a.UserEmail == "" {
		a.UserEmail = was.UserEmail
	}
	return a
}

func (s *Store) Put(agentType, sessionID, accountID, userEmail string) (assignment Assignment, err error) {
	err = s.edit(placementSavedWithin, func(now time.Time) bool {
		key, fresh := blank(agentType, sessionID, now)
		was, ok := s.data.rows[key]
		if !ok {
			was = fresh
		}
		assignment = fresh.placedOn(accountID, userEmail, was)
		s.data.put(key, assignment)
		s.pruneLocked()
		return true
	})
	return assignment, err
}

// Touch records recent use of an existing sticky assignment. Updates are
// coalesced because this path runs for ordinary requests and the store may be
// shared by several processes.
func (s *Store) Touch(agentType, sessionID string) (assignment Assignment, ok bool, err error) {
	key := ScopedSessionKey(agentType, sessionID)
	err = s.edit(timesSavedWithin, func(now time.Time) bool {
		if assignment, ok = s.data.rows[key]; !ok {
			return false
		}
		s.noteUsedLocked(key, now)
		if now.Sub(assignment.UpdatedAt) < sessionActivityWriteInterval {
			return false
		}
		assignment.UpdatedAt = now
		s.data.put(key, assignment)
		return true
	})
	if err != nil {
		return Assignment{}, false, err
	}
	return assignment, ok, nil
}

// NoteAnswered records that one of an existing assignment's model turns was
// answered at at. Nothing changes while the stored AnsweredAt is less than
// answeredWriteInterval older, or later (another process answered one since).
func (s *Store) NoteAnswered(agentType, sessionID string, at time.Time) error {
	key := ScopedSessionKey(agentType, sessionID)
	due := func(assignment Assignment, ok bool) bool {
		return ok && at.Sub(assignment.AnsweredAt) >= answeredWriteInterval
	}
	s.mu.Lock()
	assignment, ok := s.data.rows[key]
	s.mu.Unlock()
	if ok && !due(assignment, ok) {
		return nil
	}
	return s.edit(timesSavedWithin, func(time.Time) bool {
		assignment, ok := s.data.rows[key]
		if !due(assignment, ok) {
			return false
		}
		assignment.AnsweredAt = at.UTC()
		s.data.put(key, assignment)
		return true
	})
}

// NoteMainModel records model as the session's main model, and where the one
// before it was served: held, on a peer, or else the session's account. It
// returns the session's record before that. A session with no assignment gets one
// that names no account, as Wait gives one: a session a peer serves has no
// local pin (PATCHES §49), and its main model must still outlive this
// process. Nothing changes when model is already the one recorded.
func (s *Store) NoteMainModel(agentType, sessionID, model string, held Place) (was Assignment, err error) {
	err = s.edit(placementSavedWithin, func(now time.Time) bool {
		key, assignment := blank(agentType, sessionID, now)
		s.noteUsedLocked(key, now)
		if known, ok := s.data.rows[key]; ok {
			assignment = known
		}
		if was = assignment; was.MainModel == model {
			return false
		}
		assignment.MainModel, assignment.Models = model, was.Warm(now)
		delete(assignment.Models, model)
		if held.Account == "" {
			held.Account = was.AccountID
		}
		if was.MainModel != "" {
			assignment.Models[was.MainModel] = Served{held, was.AnsweredAt}
		}
		s.data.put(key, assignment)
		s.pruneLocked()
		return true
	})
	return was, err
}

// Choose records where an existing session was sent. Sent to where it is, it came
// there when it did.
func (s *Store) Choose(agentType, sessionID string, to Chosen) error {
	key := ScopedSessionKey(agentType, sessionID)
	return s.edit(placementSavedWithin, func(now time.Time) bool {
		assignment, ok := s.data.rows[key]
		if !ok || assignment.Chosen.Place == to.Place {
			return false
		}
		if to.At, to.From = now, assignment.Chosen.Place; to.From.Account == "" {
			to.Left = ""
		}
		assignment.Chosen = to
		s.data.put(key, assignment)
		return true
	})
}

// CompareAndPut replaces one sticky assignment only while it still points at
// expectedAccountID. Deferred proxy responses use it so an older stream cannot
// overwrite a newer forced/admin move that completed while the stream was in
// flight. swapped is false, without error, when another writer won the race.
func (s *Store) CompareAndPut(agentType, sessionID, expectedAccountID, accountID, userEmail string) (assignment Assignment, swapped bool, err error) {
	err = s.edit(placementSavedWithin, func(now time.Time) bool {
		key, fresh := blank(agentType, sessionID, now)
		was, ok := s.data.rows[key]
		if !ok || was.AccountID != expectedAccountID {
			assignment = was
			return false
		}
		assignment, swapped = fresh.placedOn(accountID, userEmail, was), true
		s.data.put(key, assignment)
		return true
	})
	if err != nil {
		return Assignment{}, false, err
	}
	return assignment, swapped, nil
}

// Delete removes one sticky assignment, returning whether one was there. It
// backs the admin-only sessions endpoint's DELETE and the pool board.
//
// The store had no removal at all, which is why assignments are immortal and
// why CountByAccount grows without bound (see the warning on
// activeSessionCountsByAccount in internal/proxy). Every other route to
// changing an assignment is a Put, so "stop pinning this session" could only be
// expressed as "pin it somewhere else" -- which is not the same thing, and
// leaves the account it pointed at still counted in the spread signal.
func (s *Store) Delete(agentType, sessionID string) (bool, error) {
	removed, err := s.DeleteMany([]Ref{{AgentType: agentType, SessionID: sessionID}})
	return removed > 0, err
}

// DeleteMany removes several assignments in one change, and reports how many
// existed.
func (s *Store) DeleteMany(refs []Ref) (removed int, err error) {
	if len(refs) == 0 {
		return 0, nil
	}
	err = s.edit(placementSavedWithin, func(time.Time) bool {
		for _, ref := range refs {
			key := ScopedSessionKey(ref.AgentType, ref.SessionID)
			if _, ok := s.data.rows[key]; ok {
				s.data.drop(key)
				removed++
			}
		}
		return removed > 0
	})
	return removed, err
}

// Ref names one assignment. Callers pass the raw agent type and session ID and
// let ScopedSessionKey normalize -- notably the codex truncate-at-first-colon
// rule, which a caller assembling keys by hand gets wrong.
type Ref struct {
	AgentType string `json:"agent_type"`
	SessionID string `json:"session_id"`
}

func (s *Store) All() (assignments []Assignment) {
	s.read(func() { assignments = slices.Collect(maps.Values(s.data.rows)) })
	sort.Slice(assignments, func(i, j int) bool {
		if assignments[i].UpdatedAt.Equal(assignments[j].UpdatedAt) {
			return assignments[i].SessionID < assignments[j].SessionID
		}
		return assignments[i].UpdatedAt.After(assignments[j].UpdatedAt)
	})
	return assignments
}

func (s *Store) CountByAccount() map[string]int {
	counts := map[string]int{}
	for holder, count := range s.Counts() {
		counts[holder.AccountID] += count
	}
	return counts
}

// Counts is how many assignments each holder has.
func (s *Store) Counts() (counts map[Holder]int) {
	s.read(func() { counts = maps.Clone(s.data.counts) })
	return counts
}

// CountsOf is Counts of the sessions with these scoped keys alone.
func (s *Store) CountsOf(keys iter.Seq[string]) map[Holder]int {
	counts := map[Holder]int{}
	s.read(func() {
		for key := range keys {
			if assignment, ok := s.data.rows[key]; ok {
				counts[Holder{assignment.AgentType, assignment.AccountID}]++
			}
		}
	})
	return counts
}

// sweepEvery is how often a store that nothing writes to drops what has
// expired since. A minute late is soon enough for limits of an hour and more.
const sweepEvery = time.Minute

// sweepLocked drops what has expired, when that is due.
func (s *Store) sweepLocked() {
	if time.Since(s.swept) < sweepEvery {
		return
	}
	s.swept, s.crowded = time.Now(), false
	now := time.Now().UTC()
	for key, used := range s.lastUsed {
		if now.Sub(used) >= warmAssignmentRetention() {
			delete(s.lastUsed, key)
		}
	}
	for key, assignment := range s.data.rows {
		if assignment.UserEmail != "" && now.Sub(assignment.UpdatedAt) >= UserEmailRetention {
			assignment.UserEmail = ""
			s.data.put(key, assignment)
		}
	}
	s.pruneLocked()
}

// pruneLocked bounds the store to MaxRetainedAssignments, dropping the least
// recently used first. It never drops an assignment used within
// warmAssignmentRetention -- by its persisted UpdatedAt or by this process's
// in-memory lastUsed -- even when that leaves the store over the cap (see
// warmAssignmentRetention).
func (s *Store) pruneLocked() {
	if s.crowded || len(s.data.rows) <= MaxRetainedAssignments {
		return
	}
	now := time.Now().UTC()
	type entry struct {
		key      string
		lastUsed time.Time
	}
	entries := make([]entry, 0, len(s.data.rows))
	for key, assignment := range s.data.rows {
		used := assignment.UpdatedAt
		if seen := s.lastUsed[key]; seen.After(used) {
			used = seen
		}
		entries = append(entries, entry{key: key, lastUsed: used})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].lastUsed.Equal(entries[j].lastUsed) {
			return entries[i].key < entries[j].key
		}
		return entries[i].lastUsed.After(entries[j].lastUsed)
	})
	for _, stale := range entries[MaxRetainedAssignments:] {
		if now.Sub(stale.lastUsed) < warmAssignmentRetention() {
			// Warm. Everything ranked above it is at least as recent, so the
			// warm set alone exceeds the cap; keep it rather than move a warm
			// session cold.
			continue
		}
		s.data.drop(stale.key)
	}
	s.crowded = len(s.data.rows) > MaxRetainedAssignments
}

func DefaultStorePath() string { return filepath.Join(storepath.StateDir(), "sessions.json") }

func ScopedSessionKey(agentType, sessionID string) string {
	normalizedAgent := NormalizeAgentType(agentType)
	if normalizedAgent == "" {
		normalizedAgent = "codex"
	}
	return normalizedAgent + ":" + StickySessionID(normalizedAgent, sessionID)
}

func StickySessionID(agentType, sessionID string) string {
	if NormalizeAgentType(agentType) == "codex" {
		return BaseSessionID(sessionID)
	}
	return sessionID
}

func BaseSessionID(sessionID string) string {
	if before, _, ok := strings.Cut(sessionID, ":"); ok {
		return before
	}
	return sessionID
}

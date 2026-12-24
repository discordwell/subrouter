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
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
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

// WarmSessionWindow is how long after its last turn a session is still warm:
// the upstream prompt-cache lifetime (PATCHES.md sections 20, 21 and 67), for
// Codex and Claude sessions alike. The proxy's warm rule reads it
// (warmSessionIdleTTL).
const WarmSessionWindow = 60 * time.Minute

// WarmAssignmentRetention is the age below which the MaxRetainedAssignments
// prune never drops an assignment. A warm session moves only when its account
// is evicted; losing its assignment to a size cap would re-pick it cold, which
// is a move that is not an eviction. The write interval and timesSavedWithin
// are added because a persisted UpdatedAt lags the last turn by up to that
// much. If more than
// MaxRetainedAssignments assignments are warm at once, the store keeps them
// all: the bound yields to the warm rule, never the other way round.
const WarmAssignmentRetention = WarmSessionWindow + sessionActivityWriteInterval + timesSavedWithin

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
	// Refugee is set when the session was placed on this account because the
	// box its cache was on could not be reached (PATCHES §67). It stays while
	// the assignment keeps the account.
	Refugee *Refugee `json:"refugee,omitempty"`
	// AnsweredAt is when one of the session's model turns was last answered:
	// the clock a stranded chat gives up on (PATCHES §67), kept here so a
	// chain of holds that moves to another process keeps it. It lags the
	// last answer by less than answeredWriteInterval, and in the file by up
	// to timesSavedWithin more.
	AnsweredAt time.Time `json:"answered_at,omitzero"`
	// Held is the session's chain of held turns while it waits for a box
	// (PATCHES §67), kept here so the next process carries it on. Zero is no
	// chain.
	Held HeldChain `json:"held_chain,omitzero"`
	// Waiting is set when the chat gave up waiting for the box its cache was
	// on (PATCHES §67): its next turn goes home, is placed as a refugee, or
	// gets the give-up again. An answered turn or a new placement ends it.
	Waiting *Waiting `json:"waiting,omitempty"`
	// MainModel is the pool model the client asked for on the session's
	// last main-thread model turn (NoteMainModel), before any router
	// rewrite. Empty is none recorded. A placement keeps it.
	MainModel string `json:"main_model,omitempty"`
	// Models is where the session's other main models were last served (Warm).
	Models map[string]Served `json:"models,omitempty"`
	// Chosen is the last choice of an account for the session that this daemon
	// made, or was told of.
	Chosen Chosen `json:"chosen,omitzero"`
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
		if now.Sub(served.At) < WarmSessionWindow {
			warm[model] = served
		}
	}
	return warm
}

// Chosen is where a session was sent, for a person who asks. It decides nothing.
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

// Waiting is a chat's home while it waits for room: the box its cache was
// on, that box's account, and when it gave up.
type Waiting struct {
	Peer    string    `json:"peer"`
	Account string    `json:"account"`
	Since   time.Time `json:"since"`
}

// HeldChain is a stranded chat's chain of held turns: Claude Code resends
// each 502 a hold answers within seconds, so its held attempts come close
// together. Since is the chain's first held turn, which its give-up counts
// from, and Last its latest held attempt. Both are on the wall clock.
type HeldChain struct {
	Since time.Time `json:"since"`
	Last  time.Time `json:"last"`
}

// IsZero reports no chain.
func (c HeldChain) IsZero() bool {
	return c.Since.IsZero()
}

// HeldAt is the chain after a held attempt at now: c carried on, or a new
// chain from now when c has had no held attempt for gap or there is none.
func (c HeldChain) HeldAt(now time.Time, gap time.Duration) HeldChain {
	now = now.Round(0)
	if c.IsZero() || now.Sub(c.Last) >= gap {
		return HeldChain{Since: now, Last: now}
	}
	return HeldChain{Since: c.Since, Last: now}
}

// Refugee marks a chat placed on an account because the box its prompt
// cache was on was found down (PATCHES §67): where it came from and when it
// was placed. An account takes a bounded number of warm refugees.
type Refugee struct {
	Origin   string    `json:"origin"`
	PlacedAt time.Time `json:"placed_at"`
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
	return ScopedSessionKey(agentType, sessionID), Assignment{AgentType: agentType, SessionID: sessionID, CreatedAt: now, UpdatedAt: now}
}

// placedOn is a new placement of was, the session's record before it, on
// accountID. What belongs to the session stays, and a wait ends.
func (a Assignment) placedOn(accountID, userEmail string, was Assignment) Assignment {
	a.AccountID, a.UserEmail = accountID, NormalizeUserEmail(userEmail)
	a.CreatedAt, a.AnsweredAt, a.Held, a.Chosen = was.CreatedAt, was.AnsweredAt, was.Held, was.Chosen
	a.MainModel, a.Models = was.MainModel, was.Models
	if a.UserEmail == "" {
		a.UserEmail = was.UserEmail
	}
	if was.AccountID == accountID {
		a.Refugee = was.Refugee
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

// PutRefugee places a session on accountID as a refugee, with mark, unless
// accountID already holds slots refugees that count (counts): the count and
// the placement happen under one lock, so two placements cannot both take the
// last slot. held is the account's refugees, this one included when it is
// placed.
func (s *Store) PutRefugee(agentType, sessionID, accountID string, mark Refugee, slots int, counts func(Assignment) bool) (held int, placed bool, err error) {
	err = s.edit(placementSavedWithin, func(now time.Time) bool {
		key, fresh := blank(agentType, sessionID, now)
		held = s.refugeesLocked(key, counts)[accountID]
		if held >= slots {
			return false
		}
		was, ok := s.data.rows[key]
		if !ok {
			was = fresh
		}
		assignment := fresh.placedOn(accountID, "", was)
		assignment.Refugee = &mark
		s.data.put(key, assignment)
		s.pruneLocked()
		held, placed = held+1, true
		return true
	})
	return held, placed, err
}

// RefugeesByAccount is, per account, the refugees counts accepts other than
// the session named: the count PutRefugee checks, read without placing.
func (s *Store) RefugeesByAccount(agentType, sessionID string, counts func(Assignment) bool) (held map[string]int) {
	s.read(func() { held = s.refugeesLocked(ScopedSessionKey(agentType, sessionID), counts) })
	return held
}

func (s *Store) refugeesLocked(except string, counts func(Assignment) bool) map[string]int {
	held := map[string]int{}
	for key, assignment := range s.data.rows {
		if key != except && assignment.Refugee != nil && counts(assignment) {
			held[assignment.AccountID]++
		}
	}
	return held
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
// answered at at, which ends its chain of held turns and its wait. Nothing
// changes while the stored AnsweredAt is less than answeredWriteInterval
// older, or later (another process answered one since), unless a chain or a
// wait is stored.
func (s *Store) NoteAnswered(agentType, sessionID string, at time.Time) error {
	key := ScopedSessionKey(agentType, sessionID)
	due := func(assignment Assignment, ok bool) bool {
		return ok && (at.Sub(assignment.AnsweredAt) >= answeredWriteInterval || !assignment.Held.IsZero() || assignment.Waiting != nil)
	}
	s.mu.Lock()
	assignment, ok := s.data.rows[key]
	s.mu.Unlock()
	if ok && !due(assignment, ok) {
		return nil
	}
	within := timesSavedWithin
	if !assignment.Held.IsZero() || assignment.Waiting != nil {
		within = placementSavedWithin
	}
	return s.edit(within, func(time.Time) bool {
		assignment, ok := s.data.rows[key]
		if !due(assignment, ok) {
			return false
		}
		if at.After(assignment.AnsweredAt) {
			assignment.AnsweredAt = at.UTC()
		}
		assignment.Held, assignment.Waiting = HeldChain{}, nil
		s.data.put(key, assignment)
		return true
	})
}

// Wait marks a session as waiting for room, with home: its assignment keeps
// its account, or, with none, gets one that names no account. Its chain of
// held turns ends.
func (s *Store) Wait(agentType, sessionID string, home Waiting) error {
	home.Since = home.Since.UTC()
	return s.edit(placementSavedWithin, func(now time.Time) bool {
		key, assignment := blank(agentType, sessionID, now)
		if was, ok := s.data.rows[key]; ok {
			assignment = was
		}
		assignment.UpdatedAt, assignment.Held, assignment.Waiting = now, HeldChain{}, &home
		s.data.put(key, assignment)
		s.pruneLocked()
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

// NoteHeld records a held attempt at now of an existing assignment's chain
// (HeldChain.HeldAt) and returns the assignment with it. ok is false, and
// nothing changes, for a session with no assignment. A new chain is recorded
// at once; a later attempt only once the stored Last is
// answeredWriteInterval older, so the stored Last lags by less than that.
func (s *Store) NoteHeld(agentType, sessionID string, now time.Time, gap time.Duration) (assignment Assignment, ok bool, err error) {
	key := ScopedSessionKey(agentType, sessionID)
	err = s.edit(placementSavedWithin, func(time.Time) bool {
		if assignment, ok = s.data.rows[key]; !ok {
			return false
		}
		stored := assignment.Held
		assignment.Held = stored.HeldAt(now, gap)
		if assignment.Held.Since.Equal(stored.Since) && assignment.Held.Last.Sub(stored.Last) < answeredWriteInterval {
			return false
		}
		s.data.put(key, assignment)
		return true
	})
	return assignment, ok, err
}

// EndHeld ends an existing assignment's chain of held turns.
func (s *Store) EndHeld(agentType, sessionID string) error {
	key := ScopedSessionKey(agentType, sessionID)
	return s.edit(placementSavedWithin, func(time.Time) bool {
		assignment, ok := s.data.rows[key]
		if !ok || assignment.Held.IsZero() {
			return false
		}
		assignment.Held = HeldChain{}
		s.data.put(key, assignment)
		return true
	})
}

// EndWait ends an existing assignment's wait for room: the chat was placed.
func (s *Store) EndWait(agentType, sessionID string) error {
	key := ScopedSessionKey(agentType, sessionID)
	return s.edit(placementSavedWithin, func(time.Time) bool {
		assignment, ok := s.data.rows[key]
		if !ok || assignment.Waiting == nil {
			return false
		}
		assignment.Waiting = nil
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
		if now.Sub(used) >= WarmAssignmentRetention {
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
// WarmAssignmentRetention -- by its persisted UpdatedAt or by this process's
// in-memory lastUsed -- even when that leaves the store over the cap (see
// WarmAssignmentRetention).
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
		if now.Sub(stale.lastUsed) < WarmAssignmentRetention {
			// Warm. Everything ranked above it is at least as recent, so the
			// warm set alone exceeds the cap; keep it rather than move a warm
			// session cold.
			continue
		}
		s.data.drop(stale.key)
	}
	s.crowded = len(s.data.rows) > MaxRetainedAssignments
}

func DefaultStorePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".subrouter/sessions.json"
	}
	return filepath.Join(home, ".subrouter", "sessions.json")
}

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

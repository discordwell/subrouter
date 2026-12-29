package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
)

// Claude API-credit and revocation state.
//
// Anthropic exposes neither the balance of an API key nor the day on which its
// free grant ends, so this file keeps the router's own view: an operator-set (or
// defaulted) grant and expiry, spend metered from response usage at API list
// prices, and a "credit balance is too low" hold that lasts until the period
// rolls over (with one re-probe a day).
//
// It also records Claude OAuth credentials that Anthropic has revoked, so
// they stay out of routing until the credential changes, across restarts.
//
// Several workers share one state file during a canary rollout, so every
// write is a locked read-modify-write and metered spend is added as a delta.

const (
	// claudeCreditDefaultGrantUSD is the Claude Max monthly API-credit grant,
	// assumed until an operator sets the real amount.
	claudeCreditDefaultGrantUSD = 200.0
	// claudeCreditDefaultPeriod is the assumed grant period when the expiry
	// is unknown: grant date + 30 days.
	claudeCreditDefaultPeriod = 30 * 24 * time.Hour
	// claudeCreditReprobeInterval is how often a key held for a spent balance
	// gets one probe request before its period rolls over.
	claudeCreditReprobeInterval = 24 * time.Hour
	// claudeCostStateFlushInterval bounds how long metered spend stays only
	// in memory, and how stale another worker's writes can look.
	claudeCostStateFlushInterval = 15 * time.Second
	// claudeCostLockWait is how long a write waits for another worker's.
	claudeCostLockWait = 2 * time.Second
)

// What sr says of a key that has nothing left.
const (
	claudeCreditSpent      = "spent"
	claudeCreditReprobe    = "spent, re-probing"
	claudeCreditMeteredOut = "metered out"
)

type claudeCreditKeyState struct {
	AmountUSD   float64   `json:"amount_usd"`
	AmountSet   bool      `json:"amount_set,omitempty"`
	PeriodStart time.Time `json:"period_start"`
	ExpiresAt   time.Time `json:"expires_at"`
	ExpirySet   bool      `json:"expiry_set,omitempty"`
	SpentUSD    float64   `json:"spent_usd"`
	ExhaustedAt time.Time `json:"exhausted_at,omitzero"`
	ProbeAfter  time.Time `json:"probe_after,omitzero"`
}

type claudeRevokedState struct {
	CredentialFingerprint string    `json:"credential_fingerprint"`
	FirstSeen             time.Time `json:"first_seen"`
	// The evidence of the death. Entries written before these fields existed
	// carry none; their kind is "revoked".
	Kind         string `json:"kind,omitempty"`
	Status       int    `json:"status,omitempty"`
	ErrorType    string `json:"error_type,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	RequestID    string `json:"request_id,omitempty"`
	Source       string `json:"source,omitempty"`
}

// kind is the death kind, defaulting entries recorded before kinds existed.
func (s claudeRevokedState) kind() string {
	if s.Kind == "" {
		return agentclaude.CredentialDeathRevoked
	}
	return s.Kind
}

type claudeCostStateFile struct {
	Keys    map[string]*claudeCreditKeyState `json:"keys"`
	Revoked map[string]claudeRevokedState    `json:"revoked"`
}

func newClaudeCostStateFile() claudeCostStateFile {
	return claudeCostStateFile{Keys: map[string]*claudeCreditKeyState{}, Revoked: map[string]claudeRevokedState{}}
}

func (f claudeCostStateFile) clone() claudeCostStateFile {
	out := newClaudeCostStateFile()
	for id, state := range f.Keys {
		copied := *state
		out.Keys[id] = &copied
	}
	for id, state := range f.Revoked {
		out.Revoked[id] = state
	}
	return out
}

type claudeCostStore struct {
	path string
	now  func() time.Time

	mu        sync.Mutex
	cache     claudeCostStateFile
	loadedAt  time.Time
	pending   map[string]float64
	successes map[string]bool
	lastFlush time.Time
}

func newClaudeCostStore(path string) *claudeCostStore {
	return &claudeCostStore{path: path, now: time.Now, cache: newClaudeCostStateFile()}
}

func (s *claudeCostStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// readLocked loads the state file. A missing file is empty state; an
// unreadable or corrupt one is an error, so a write can never replace
// operator-set grants with defaults.
func (s *claudeCostStore) readLocked() (claudeCostStateFile, error) {
	if s.path == "" {
		return s.cache.clone(), nil
	}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return newClaudeCostStateFile(), nil
	}
	if err != nil {
		return claudeCostStateFile{}, err
	}
	file := newClaudeCostStateFile()
	if err := json.Unmarshal(data, &file); err != nil {
		return claudeCostStateFile{}, fmt.Errorf("decode %s: %w", filepath.Base(s.path), err)
	}
	if file.Keys == nil {
		file.Keys = map[string]*claudeCreditKeyState{}
	}
	if file.Revoked == nil {
		file.Revoked = map[string]claudeRevokedState{}
	}
	return file, nil
}

func (s *claudeCostStore) writeLocked(file claudeCostStateFile) error {
	s.cache = file.clone()
	s.loadedAt = s.clock()
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.path, data, 0o600)
}

// mutate runs one locked read-modify-write. Pending metered spend is folded
// in on every write.
func (s *claudeCostStore) mutate(change func(*claudeCostStateFile, time.Time)) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateLocked(change)
}

func (s *claudeCostStore) mutateLocked(change func(*claudeCostStateFile, time.Time)) error {
	if s.path != "" {
		// Without the lock where there is none to be had, as on a file system that
		// knows no locks: metering goes on, and two workers may lose a few cents.
		wait, cancel := context.WithTimeout(context.Background(), claudeCostLockWait)
		defer cancel()
		if lock, err := fsutil.LockFile(wait, s.path+".lock"); err == nil {
			defer lock.Close()
		}
	}
	now := s.clock()
	file, err := s.readLocked()
	if err != nil {
		// Keep the cached view and pending spend; retry on the next write.
		s.loadedAt = now
		return err
	}
	s.applyPendingLocked(&file, now)
	if change != nil {
		change(&file, now)
	}
	s.lastFlush = now
	return s.writeLocked(file)
}

func (s *claudeCostStore) applyPendingLocked(file *claudeCostStateFile, now time.Time) {
	for id, usd := range s.pending {
		state := file.Keys[id]
		if state == nil {
			continue
		}
		rollClaudeCreditPeriod(state, now)
		state.SpentUSD += usd
	}
	for id := range s.successes {
		if state := file.Keys[id]; state != nil {
			state.ExhaustedAt = time.Time{}
			state.ProbeAfter = time.Time{}
		}
	}
	s.pending = nil
	s.successes = nil
}

// snapshot returns the current state, refreshed from disk (and flushing local
// pending spend) at most every claudeCostStateFlushInterval.
func (s *claudeCostStore) snapshot() claudeCostStateFile {
	if s == nil {
		return newClaudeCostStateFile()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	switch {
	case !s.loadedAt.IsZero() && now.Sub(s.loadedAt) < claudeCostStateFlushInterval:
	case len(s.pending) > 0 || len(s.successes) > 0:
		_ = s.mutateLocked(nil)
	default:
		if file, err := s.readLocked(); err == nil {
			s.cache = file
		}
		s.loadedAt = now
	}
	return s.cache.clone()
}

// ensureKeys creates default state for keys the store has not seen: a
// $200 grant starting at the key's add date, expiring 30 days later.
func (s *claudeCostStore) ensureKeys(keys map[string]time.Time) {
	if s == nil || len(keys) == 0 {
		return
	}
	current := s.snapshot()
	missing := false
	for id := range keys {
		if current.Keys[id] == nil {
			missing = true
			break
		}
	}
	if !missing {
		return
	}
	_ = s.mutate(func(file *claudeCostStateFile, now time.Time) {
		for id, added := range keys {
			if file.Keys[id] != nil {
				continue
			}
			start := added
			if start.IsZero() || start.After(now) {
				start = now
			}
			file.Keys[id] = &claudeCreditKeyState{
				AmountUSD:   claudeCreditDefaultGrantUSD,
				PeriodStart: start.UTC(),
				ExpiresAt:   start.Add(claudeCreditDefaultPeriod).UTC(),
			}
		}
	})
}

// recordSpend meters one successful response on a key. A success also ends a
// spent-balance hold: the re-probe went through.
func (s *claudeCostStore) recordSpend(accountID string, usd float64) {
	if s == nil || accountID == "" {
		return
	}
	s.mu.Lock()
	if usd > 0 {
		if s.pending == nil {
			s.pending = map[string]float64{}
		}
		s.pending[accountID] += usd
	}
	if s.cache.Keys[accountID] != nil && !s.cache.Keys[accountID].ExhaustedAt.IsZero() {
		if s.successes == nil {
			s.successes = map[string]bool{}
		}
		s.successes[accountID] = true
	}
	due := s.clock().Sub(s.lastFlush) >= claudeCostStateFlushInterval || len(s.successes) > 0
	s.mu.Unlock()
	if due {
		_ = s.mutate(nil)
	}
}

// markExhausted holds a key whose balance Anthropic reports spent until its
// period rolls over, with one re-probe per claudeCreditReprobeInterval.
func (s *claudeCostStore) markExhausted(accountID string) time.Time {
	var probe time.Time
	_ = s.mutate(func(file *claudeCostStateFile, now time.Time) {
		state := file.Keys[accountID]
		if state == nil {
			state = &claudeCreditKeyState{AmountUSD: claudeCreditDefaultGrantUSD, PeriodStart: now, ExpiresAt: now.Add(claudeCreditDefaultPeriod)}
			file.Keys[accountID] = state
		}
		rollClaudeCreditPeriod(state, now)
		state.ExhaustedAt = now
		probe = now.Add(claudeCreditReprobeInterval)
		if state.ExpiresAt.Before(probe) {
			probe = state.ExpiresAt
		}
		state.ProbeAfter = probe
	})
	return probe
}

// set records an operator's grant, expiry, and optionally spend. It starts a
// fresh period ending at expiresAt and clears any spent-balance hold.
func (s *claudeCostStore) set(accountID string, amount float64, expiresAt time.Time, spent *float64) error {
	return s.mutate(func(file *claudeCostStateFile, now time.Time) {
		state := file.Keys[accountID]
		if state == nil {
			state = &claudeCreditKeyState{}
			file.Keys[accountID] = state
		}
		if amount > 0 {
			state.AmountUSD = amount
			state.AmountSet = true
		}
		if !expiresAt.IsZero() {
			state.ExpiresAt = expiresAt.UTC()
			state.PeriodStart = expiresAt.AddDate(0, -1, 0).UTC()
			state.ExpirySet = true
		}
		if spent != nil {
			state.SpentUSD = *spent
		}
		state.ExhaustedAt = time.Time{}
		state.ProbeAfter = time.Time{}
		rollClaudeCreditPeriod(state, now)
	})
}

func claudeCredentialFingerprint(identity string) string {
	sum := sha256.Sum256([]byte("claude-credential\x00" + identity))
	return hex.EncodeToString(sum[:12])
}

// markDead records a dead credential with its evidence. It reports the
// stored state and whether this call is the alive-to-dead transition. A
// later answer for the same dead credential keeps the first evidence, except
// that an entry recorded without evidence gains it.
func (s *claudeCostStore) markDead(accountID, credentialIdentity string, evidence claudeRevokedState) (claudeRevokedState, bool) {
	fingerprint := claudeCredentialFingerprint(credentialIdentity)
	var stored claudeRevokedState
	transition := false
	_ = s.mutate(func(file *claudeCostStateFile, now time.Time) {
		existing, ok := file.Revoked[accountID]
		if ok && existing.CredentialFingerprint == fingerprint {
			if existing.Kind == "" && evidence.Kind != "" {
				first := existing.FirstSeen
				existing = evidence
				existing.CredentialFingerprint, existing.FirstSeen = fingerprint, first
				file.Revoked[accountID] = existing
			}
			stored = existing
			return
		}
		stored = evidence
		stored.CredentialFingerprint, stored.FirstSeen = fingerprint, now.UTC()
		file.Revoked[accountID] = stored
		transition = true
	})
	return stored, transition
}

// clearDead removes accountID's dead record, returning it when one existed.
func (s *claudeCostStore) clearDead(accountID string) (claudeRevokedState, bool) {
	var prior claudeRevokedState
	found := false
	_ = s.mutate(func(file *claudeCostStateFile, _ time.Time) {
		prior, found = file.Revoked[accountID]
		if found {
			delete(file.Revoked, accountID)
		}
	})
	return prior, found
}

// revokedSince reports whether accountID's current credential is the one
// recorded as revoked.
func claudeRevokedSince(file claudeCostStateFile, accountID, credentialIdentity string) (time.Time, bool) {
	state, ok := file.Revoked[accountID]
	if !ok || credentialIdentity == "" || state.CredentialFingerprint != claudeCredentialFingerprint(credentialIdentity) {
		return time.Time{}, false
	}
	return state.FirstSeen, true
}

// rollClaudeCreditPeriod advances an expired period by whole months: unused
// credit is gone, spend and any spent-balance hold reset.
func rollClaudeCreditPeriod(state *claudeCreditKeyState, now time.Time) {
	if state == nil || state.ExpiresAt.IsZero() {
		return
	}
	for !now.Before(state.ExpiresAt) {
		state.PeriodStart = state.ExpiresAt
		state.ExpiresAt = state.ExpiresAt.AddDate(0, 1, 0)
		state.SpentUSD = 0
		state.ExhaustedAt = time.Time{}
		state.ProbeAfter = time.Time{}
	}
}

// claudeCreditView is the evaluated state of one key at one instant.
type claudeCreditView struct {
	AmountUSD    float64
	SpentUSD     float64
	RemainingUSD float64
	PeriodStart  time.Time
	ExpiresAt    time.Time
	Defaulted    bool
	// HeldUntil is set while a spent-balance hold excludes the key.
	HeldUntil time.Time
	State     string
}

func evaluateClaudeCredit(state claudeCreditKeyState, now time.Time) claudeCreditView {
	rollClaudeCreditPeriod(&state, now)
	view := claudeCreditView{
		AmountUSD:    state.AmountUSD,
		SpentUSD:     state.SpentUSD,
		RemainingUSD: max(0, state.AmountUSD-state.SpentUSD),
		PeriodStart:  state.PeriodStart,
		ExpiresAt:    state.ExpiresAt,
		Defaulted:    !state.AmountSet || !state.ExpirySet,
	}
	switch {
	case !state.ExhaustedAt.IsZero() && now.Before(state.ProbeAfter):
		view.HeldUntil, view.State = state.ProbeAfter, claudeCreditSpent
	case !state.ExhaustedAt.IsZero():
		view.State = claudeCreditReprobe
	case view.RemainingUSD <= 0:
		// The meter is an estimate: the key is used until Anthropic itself
		// reports the balance spent.
		view.State = claudeCreditMeteredOut
	}
	return view
}

func (s *claudeCostStore) views(now time.Time) map[string]claudeCreditView {
	file := s.snapshot()
	out := make(map[string]claudeCreditView, len(file.Keys))
	for id, state := range file.Keys {
		out[id] = evaluateClaudeCredit(*state, now)
	}
	return out
}

// claudeAPIListCostUSD prices one response's usage at Anthropic API list
// prices. Cache writes are priced at the 5-minute rate because the normalized
// usage does not keep the TTL split, so 1-hour writes are under-metered.
func claudeAPIListCostUSD(model string, usage tokenUsage) float64 {
	price := bedrockPriceFor(model)
	uncached := usage.InputTokens - usage.CachedInputTokens - usage.CacheWriteInputTokens
	if uncached < 0 {
		uncached = 0
	}
	return (float64(uncached)*price.input +
		float64(usage.CachedInputTokens)*price.cacheRead +
		float64(usage.CacheWriteInputTokens)*price.cacheWrite +
		float64(usage.OutputTokens)*price.output) / 1_000_000
}

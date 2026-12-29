package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
)

// Every saved reset an account holds is shown, with its kind and expiry
// (PATCHES §91.1). A Claude row lists the grants its cedar_ember block
// carries. A Codex usage page carries only a count, and when each credit ends
// stands in a list of its own (GET wham/rate-limit-reset-credits), in Codex's
// name. A date does not change. So the list that somebody last read is kept,
// for the next worker too, and is asked for again when the count contradicts
// it (codexCredits.due). A claim reads it once more before it uses a credit.

const (
	// codexCreditsGoOld is when the list is read again though the count stands:
	// one credit may have gone unseen as another came, which may end sooner.
	codexCreditsGoOld = 24 * time.Hour
	// codexCreditsRetry is how long a list that could not be read is left alone
	// while the count stands. A decision about an account with no known credit
	// waits no longer than codexCreditsRest, and only after a list that took too long.
	codexCreditsRetry = time.Hour
	codexCreditsRest  = 10 * time.Minute
	// unknownResetWarnEvery bounds the unknown-kind line to one per account
	// and kind an hour: every usage-status read lists the resets.
	unknownResetWarnEvery = time.Hour
)

const (
	codexCreditsFailedMessage = "codex reset credit list read failed; the last good expiry dates stand"
	unknownResetMessage       = "saved reset of a kind this daemon does not know; shown, never claimed automatically"
)

// heldResets is the daemon's memory for the resets list: the Codex credit
// lists, and when each unknown kind was last logged.
type heldResets struct {
	mu    sync.Mutex
	codex map[string]*codexCredits
	// counts is each Codex account's credits as its usage page last counted them,
	// whoever read it.
	counts  map[string]codexCount
	warned  map[string]time.Time
	timeout time.Duration
	// now nil is time.Now: the clock the list is published by.
	now   func() time.Time
	reads sync.WaitGroup
	// file keeps codex for the next worker, "" without a state directory.
	file   string
	loaded sync.Once
}

type codexCount struct {
	read *accounts.ComplimentaryResetInfo
	at   time.Time
}

// codexCredits is what is known of one Codex account's saved credits.
type codexCredits struct {
	// Organization is whose they are: another login may take the account's name.
	Organization string `json:"organization,omitempty"`
	// Credits is the list as read at ReadAt, less the credits used here since, the last one at UsedAt.
	Credits []accounts.RateLimitResetCredit `json:"credits,omitempty"`
	ReadAt  time.Time                       `json:"read_at,omitzero"`
	UsedAt  time.Time                       `json:"used_at,omitzero"`
	// Beyond is how many more than the list the usage page counts.
	Beyond int `json:"beyond,omitempty"`
	// Failed is that a read at TriedAt, for a page that counted Count, failed since.
	Failed  bool      `json:"failed,omitempty"`
	TriedAt time.Time `json:"tried_at,omitzero"`
	Count   int       `json:"count,omitempty"`

	asking bool
	slow   bool // it ran out of its time
}

// held is how many credits of the list the account had at a time.
func (c *codexCredits) held(at time.Time) (n int) {
	for _, credit := range c.Credits {
		if accounts.CreditHeldAt(credit, at) {
			n++
		}
	}
	return n
}

// contradicts reports a usage page, read at, whose count the list does not explain, with
// the credits that have ended or were used here since.
func (c *codexCredits) contradicts(count int, at time.Time) bool {
	return at.After(c.ReadAt) && at.After(c.UsedAt) && count != c.held(at)+c.Beyond
}

// due reports whether the list is read now, when the usage page counted count at a time.
func (c *codexCredits) due(count int, at, now time.Time) bool {
	switch {
	case count <= 0 || c.asking:
		return false
	case c.Failed && count == c.Count:
		return now.Sub(c.TriedAt).Abs() >= codexCreditsRetry // a clock that was wrong may have written a time to come
	}
	return c.Failed || now.Sub(c.ReadAt).Abs() >= codexCreditsGoOld || c.contradicts(count, at)
}

func newHeldResets() *heldResets {
	return &heldResets{codex: map[string]*codexCredits{}, counts: map[string]codexCount{}, warned: map[string]time.Time{}, timeout: accounts.UsagePageTimeout}
}

// sharedHeldResets returns the daemon's memory, created on first use.
// Handlers and the reader run on separate copies of Server, so it lives on
// the ref they share.
func (r *AccountRef) sharedHeldResets() *heldResets {
	if r == nil {
		return newHeldResets()
	}
	if memory := r.heldResetMemory.Load(); memory != nil {
		return memory
	}
	r.heldResetMemory.CompareAndSwap(nil, newHeldResets())
	return r.heldResetMemory.Load()
}

// heldResets is that memory with what the last worker knew of the credits.
func (s Server) heldResets() *heldResets {
	memory := s.AccountRef.sharedHeldResets()
	if s.AccountRef == nil || s.AutoResetStateDir == "" {
		return memory
	}
	memory.loaded.Do(func() {
		memory.mu.Lock()
		defer memory.mu.Unlock()
		memory.file = filepath.Join(s.AutoResetStateDir, "codex-credits.json")
		known := map[string]*codexCredits{}
		if raw, err := os.ReadFile(memory.file); err == nil && json.Unmarshal(raw, &known) == nil { // without it each list is read once more
			maps.DeleteFunc(known, func(_ string, c *codexCredits) bool { return c == nil })
			maps.Copy(memory.codex, known)
		}
	})
	return memory
}

// keep writes what is known of the credits down for the next worker. h.mu is held.
func (h *heldResets) keep() {
	if h.file == "" {
		return
	}
	raw, err := json.Marshal(h.codex)
	if err == nil {
		err = fsutil.WriteFileAtomic(h.file, raw, 0o600)
	}
	if err != nil {
		slog.Warn("could not keep the lists of Codex credits, so the next worker reads them once more", "path", h.file, "error", err)
	}
}

// of is what is known of account's credits, nothing at first. h.mu is held.
func (h *heldResets) of(account accounts.Account) *codexCredits {
	c := h.codex[account.ID]
	if c == nil || c.Organization != account.AccountID {
		c = &codexCredits{Organization: account.AccountID}
		h.codex[account.ID] = c
	}
	return c
}

func (h *heldResets) count(id string, read *accounts.ComplimentaryResetInfo, at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.counts[id] = codexCount{cloneResetInfo(read), at}
}

func (h *heldResets) counted(id string) *accounts.ComplimentaryResetInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return cloneResetInfo(h.counts[id].read)
}

func (h *heldResets) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// RunCodexCreditReader looks every interval, until ctx ends, whether a list of Codex
// credits is due, and returns once its reads have ended with it.
func (s Server) RunCodexCreditReader(ctx context.Context, every time.Duration) {
	if s.AccountRef == nil || every <= 0 {
		return
	}
	memory := s.heldResets()
	defer memory.reads.Wait()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.readDueCodexCredits(ctx, memory.clock())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// readDueCodexCredits is one pass at now. It goes by the last count of each
// account (autoResetRows), so it adds no usage read, and starts a list read for
// each account due. Only an account this daemon holds a credential for is
// read: a peer's account is never in its sweep, and in team mode the daemon
// holds no credential of its own.
func (s Server) readDueCodexCredits(ctx context.Context, now time.Time) {
	if ctx.Err() != nil || s.AccountRef == nil || s.CredentialBroker != nil || s.Lifecycle.Draining() {
		return
	}
	memory, rows := s.heldResets(), s.autoResetRows()
	held := map[string]accounts.Account{}
	for _, account := range oauthAccounts(filterAccountsForProvider(s.accountList(), accounts.ProviderCodex)) {
		if account.Token != "" {
			held[account.ID] = account
		}
	}
	memory.mu.Lock()
	defer memory.mu.Unlock()
	for _, row := range rows {
		count, _, ok := codexResetCount(row)
		account, holds := held[row.ID]
		if !ok || !holds {
			continue
		}
		at := row.UsageMeasuredAt
		if counted, ok := memory.counts[row.ID]; ok {
			at = counted.at
		}
		c := memory.of(account)
		if count <= 0 && !c.asking && (c.Failed || c.contradicts(count, at)) { // its credits are gone, and the next one is new
			delete(memory.codex, row.ID)
			memory.keep()
		}
		if c.due(count, at, now) {
			s.startCodexCreditsRead(ctx, account, c, count, at)
		}
	}
}

// startCodexCreditsRead reads account's list in the background, since its usage page
// counted count at a time. The caller holds the memory's lock. A read that fails is only
// logged: it marks nothing and moves no session.
func (s Server) startCodexCreditsRead(ctx context.Context, account accounts.Account, c *codexCredits, count int, at time.Time) {
	memory := s.heldResets()
	contradicted := !c.ReadAt.IsZero() && c.contradicts(count, at)
	c.asking, c.Count = true, count
	memory.reads.Add(1)
	if s.AccountRef.startBackground(s.Lifecycle, func() {
		defer memory.reads.Done()
		readCtx, cancel := context.WithTimeout(ctx, memory.timeout)
		defer cancel()
		_, _, err := s.listCodexCredits(readCtx, account)
		memory.mu.Lock()
		c.asking = false
		if beyond := count - c.held(at); err == nil && contradicted && beyond != 0 {
			// The page counts what the list does not show. Said once, that is no reason to ask again.
			c.Beyond = beyond
			memory.keep()
		}
		readAt := c.ReadAt
		memory.mu.Unlock()
		if err != nil {
			fields := []any{"account", account.ID, "error", err.Error()}
			if !readAt.IsZero() {
				fields = append(fields, "dates_read_at", readAt.UTC().Format(time.RFC3339))
			}
			s.heldResetLogger().Warn(codexCreditsFailedMessage, fields...)
		}
	}) {
		return
	}
	memory.reads.Done()
	c.asking = false
}

// listCodexCredits reads the list of account's credits, for whoever asks, and says when it
// was asked for. It is then what is known of them. A read that fails leaves the last good list.
func (s Server) listCodexCredits(ctx context.Context, account accounts.Account) ([]accounts.RateLimitResetCredit, time.Time, error) {
	memory := s.heldResets()
	now := memory.clock().UTC()
	credits, askedAt, err := s.AccountRef.readCodexCredits(ctx, account)
	if errors.Is(err, context.Canceled) {
		return credits, askedAt, err // who asked has left, which says nothing of the list
	}
	memory.mu.Lock()
	defer memory.mu.Unlock()
	c := memory.of(account)
	if c.TriedAt, c.Failed, c.slow = now, err != nil, ranOut(err); err == nil && !askedAt.Before(c.UsedAt) {
		c.ReadAt, c.Credits, c.Beyond = now, slices.Clone(credits), 0
	}
	memory.keep()
	return credits, askedAt, err
}

func (s Server) heldResetLogger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// codexResetCount is the credit count a Codex OAuth row's usage reading
// carries, and the key it came from.
func codexResetCount(row AccountUsageStatus) (int, string, bool) {
	reset := row.ComplimentaryReset
	if row.Provider != accounts.ProviderCodex || row.AuthMode != accounts.AuthModeOAuth || reset == nil || !reset.Known || reset.Remaining == nil {
		return 0, "", false
	}
	return *reset.Remaining, reset.Source, true
}

// withHeldResets sets each row's resets: a Claude row's from the block it
// carries, a Codex row's from its count and the credit list as last read.
// A row whose account's last landed claim no reading has replaced carries
// the block that claim left first (§102.1), and its resets are built from it.
// It logs each unknown kind. The input may be the shared cached snapshot, so
// it is copied, not mutated.
func (s Server) withHeldResets(statuses []AccountUsageStatus) []AccountUsageStatus {
	memory := s.heldResets()
	now := memory.clock()
	out := append([]AccountUsageStatus(nil), statuses...)
	s.withResetsFromClaims(out)
	for i := range out {
		out[i].Resets = nil
		if reset := out[i].ComplimentaryReset; reset != nil && reset.Source == agentclaude.ResetProgram {
			// Nil on a block restored from the persisted snapshot, which
			// does not keep the list: not read, never "none".
			out[i].Resets = reset.Held
		} else if count, source, ok := codexResetCount(out[i]); ok {
			out[i].Resets = memory.codexHeld(out[i].ID, count, source, now)
		}
		memory.warnUnknown(s.heldResetLogger(), out[i], now)
	}
	return out
}

// codexHeld is a Codex row's resets: each credit the last good list read
// holds, then whatever the count has beyond them, whose expiry was not read.
// With the reader off every credit is that.
func (h *heldResets) codexHeld(id string, count int, source string, now time.Time) []accounts.HeldReset {
	if count <= 0 {
		return []accounts.HeldReset{}
	}
	var readings []accounts.HeldResetReading
	listed := 0
	h.mu.Lock()
	if c := h.codex[id]; c != nil {
		state := accounts.ResetExpiryRead
		if c.Failed {
			state = accounts.ResetExpiryLastGood
		}
		for _, credit := range c.Credits {
			if !accounts.CreditHeldAt(credit, now) {
				continue
			}
			expiry := state
			if strings.TrimSpace(credit.ExpiresAt) == "" {
				expiry = accounts.ResetExpiryNoneGiven
			}
			readings = append(readings, accounts.HeldResetReading{
				ResetReading: accounts.ResetReading{Provider: accounts.ProviderCodex, Type: credit.ResetType},
				Count:        1,
				ExpiresAt:    credit.ExpiresAt,
				Expiry:       expiry,
				ExpiryReadAt: c.ReadAt,
			})
			listed++
		}
	}
	h.mu.Unlock()
	if count > listed {
		readings = append(readings, accounts.HeldResetReading{
			ResetReading: accounts.ResetReading{Provider: accounts.ProviderCodex, Source: source},
			Count:        count - listed,
			Expiry:       accounts.ResetExpiryNotRead,
		})
	}
	return accounts.HeldResets(readings, now)
}

// nextCredit is the credit that a redeem on account would use, by the list that is known:
// the one that expires soonest. asks is that none is known, and that a decision which needs
// one may ask for the list.
func (h *heldResets) nextCredit(account accounts.Account, now time.Time) (next autoResetNext, asks bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.codex[account.ID]
	if c == nil || c.Organization != account.AccountID {
		return autoResetNext{none: "the account's reset credits have not been listed"}, true
	}
	if credit, ok := accounts.FirstAvailableRateLimitResetCredit(c.Credits, now); ok {
		return autoResetNextCredit(credit), false
	}
	switch {
	case c.slow && now.Sub(c.TriedAt) < codexCreditsRest:
		return autoResetNext{none: "the account's reset credits could not be listed: OpenAI took too long"}, false
	case c.ReadAt.IsZero():
		return autoResetNext{none: "the account's reset credits have not been listed"}, true
	}
	return autoResetNext{none: "the account holds no reset credit that can be redeemed now"}, now.Sub(c.ReadAt) >= codexCreditsRetry
}

// forgetCredit drops a credit redeemed on account id from the list that is known: it is
// spent at the provider (§102.1).
func (h *heldResets) forgetCredit(id, creditID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.codex[id]; c != nil {
		c.Credits = slices.DeleteFunc(slices.Clone(c.Credits), func(credit accounts.RateLimitResetCredit) bool {
			return credit.ID == creditID
		})
		c.UsedAt = h.clock().UTC()
		h.keep()
	}
}

// warnUnknown logs each unknown kind on row, once an hour per account and
// kind.
func (h *heldResets) warnUnknown(logger *slog.Logger, row AccountUsageStatus, now time.Time) {
	for _, entry := range row.Resets {
		if entry.Kind != accounts.ResetKindUnknown {
			continue
		}
		key := strings.Join([]string{string(row.Provider), row.ID, entry.RawType, strings.Join(entry.GivesBack, ",")}, "\x00")
		h.mu.Lock()
		last, seen := h.warned[key]
		if seen && now.Sub(last) < unknownResetWarnEvery {
			h.mu.Unlock()
			continue
		}
		h.warned[key] = now
		h.mu.Unlock()
		logger.Warn(unknownResetMessage, "account", row.ID, "provider", string(row.Provider),
			"raw_type", entry.RawType, "clears", entry.GivesBack, "count", entry.Count, "expires_at", entry.ExpiresAt)
	}
}

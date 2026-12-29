package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// RateLimitResetResult is the per-account outcome of a rate-limit reset
// request, whether the account was a single target or part of an --all sweep.
type RateLimitResetResult struct {
	// Email is the id that a request takes, often a codex-owner-<hash>, and Name what a person reads for it, as in `sr status`.
	Email         string                         `json:"email"`
	Name          string                         `json:"name,omitempty"`
	Eligible      bool                           `json:"eligible"`
	Reset         bool                           `json:"reset"`
	DryRun        bool                           `json:"dry_run,omitempty"`
	Credit        *accounts.RateLimitResetCredit `json:"credit,omitempty"`
	WindowsBefore []accounts.UsageWindow         `json:"windows_before,omitempty"`
	WindowsAfter  []accounts.UsageWindow         `json:"windows_after,omitempty"`
	// WeeklyWaitSeconds is how long the account would wait for its weekly
	// window to reset on its own; CreditExpiresAt is its soonest-expiring
	// available credit. Both are set for sweep candidates (all=true and
	// best=true), so the CLI can preview what --all would spend and a
	// --min-wait client can check the server honored min_wait_seconds.
	WeeklyWaitSeconds int64  `json:"weekly_wait_seconds,omitempty"`
	CreditExpiresAt   string `json:"credit_expires_at,omitempty"`
	// EarlyUse marks an anytime redeem (PATCHES §46.8) of an account that
	// was not at its weekly limit: the credit was (or, in a dry run, would
	// be) spent before it was needed.
	EarlyUse bool `json:"early_use,omitempty"`
	// Reason is why the background spender chose the account (early_cook,
	// expiring, pool_blocked); empty for manual redeems.
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
	// Unconfirmed is that nobody knows whether the redeem Lost used the credit, and
	// FoundUsed that no answer, but a reading after it says it did.
	Unconfirmed bool       `json:"unconfirmed,omitempty"`
	FoundUsed   bool       `json:"found_used,omitempty"`
	Lost        *LostClaim `json:"lost,omitempty"`
	// usedNothing is a consume that was refused; one that failed otherwise may
	// have landed (§93.4).
	usedNothing bool
	// readAfter is how the read behind WindowsAfter went, for an automatic
	// claim (§99).
	readAfter resetReadAfter
}

// handleRateLimitReset redeems a ChatGPT Pro "rate-limit reset" credit for one
// account (?email=...) or for every cooked OAuth account that still has a
// credit available (?all=true). Pass dry_run=true to list candidates without
// consuming a credit. The handler is admin-gated like the other _subrouter
// endpoints because redeeming a credit is a real, externally-visible action on
// the upstream account.
//
// anytime=true (PATCHES §46.8) redeems the one named account whether or not
// it is at its weekly limit. Only `sr codex reset <name|email>`, the explicit
// single-account verb, sends it (the owner's decision, 2026-09-29); it is
// refused beside all=true or best=true and without an email, and `sr reset`,
// the smart pick and the Codex auto-reset never send it, so they keep the
// cooked-only rule. That is the CLI's convention: the daemon honours it from
// any admin credential, and logs each one (logAnytimeRedeem).
func (s Server) handleRateLimitReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.AccountRef == nil {
		http.Error(w, "account store not configured", http.StatusInternalServerError)
		return
	}
	ctx := r.Context()
	dryRun := parseBoolParam(r, "dry_run", "dry-run")
	all := parseBoolParam(r, "all", "all_accounts")
	// min_wait_seconds drops sweep candidates whose weekly window resets on
	// its own sooner than this: a credit never renews, and one spent on an
	// account that is back in a few hours buys a few hours. It applies to
	// all=true and best=true; a named email is the user's explicit choice.
	var minWait int64
	if raw := strings.TrimSpace(r.URL.Query().Get("min_wait_seconds")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			http.Error(w, "min_wait_seconds must be a non-negative integer", http.StatusBadRequest)
			return
		}
		minWait = parsed
	}
	email := strings.TrimSpace(r.URL.Query().Get("email"))
	if email == "" && r.URL.Query().Has("account") {
		email = strings.TrimSpace(r.URL.Query().Get("account"))
	}
	anytime := parseBoolParam(r, "anytime")
	if anytime && (all || email == "" || parseBoolParam(r, "best")) {
		http.Error(w, "anytime=true redeems one named account (email=...); it is refused beside all=true or best=true, and without an email", http.StatusBadRequest)
		return
	}

	var results []RateLimitResetResult
	var err error
	switch {
	case all:
		results, err = s.rateLimitResetAllAccounts(ctx, dryRun, minWait)
	case email != "":
		var asked struct {
			Seen *SeenReset `json:"seen"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&asked); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid rate-limit-reset request", http.StatusBadRequest)
			return
		}
		results = []RateLimitResetResult{s.rateLimitResetOne(ctx, email, redeemAsk{dryRun: dryRun, anytime: anytime, patient: true, byHand: true, seen: asked.Seen})}
	case parseBoolParam(r, "best"):
		results, err = s.rateLimitResetBest(ctx, dryRun, minWait)
	default:
		http.Error(w, "email, all=true, or best=true is required", http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	resetCount := 0
	for i := range results {
		if results[i].Reset {
			resetCount++
		}
	}
	if anytime && !dryRun {
		s.logAnytimeRedeem(r, results)
	}
	// Invalidate the cached usage-status snapshot so the next status read
	// reflects the freshly reset windows instead of the pre-reset picture.
	s.AccountRef.InvalidateUsageStatusCache()
	writeJSON(w, map[string]any{
		"ok":      true,
		"reset":   resetCount,
		"dry_run": dryRun,
		"results": results,
	})
}

// ResetCreditsAccount is one account's redeemable rate-limit reset credits,
// including each credit's expiry so callers can see when they lapse.
type ResetCreditsAccount struct {
	Email   string                          `json:"email"`
	Count   int                             `json:"count"`
	Credits []accounts.RateLimitResetCredit `json:"credits,omitempty"`
	Error   string                          `json:"error,omitempty"`
}

// handleResetCredits lists every stored OAuth account's available reset credits
// with granted/expiry timestamps. This is read-only (a GET) but still admin
// gated because it makes an authenticated call per account against the upstream.
func (s Server) handleResetCredits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.AccountRef == nil {
		http.Error(w, "account store not configured", http.StatusInternalServerError)
		return
	}
	ctx := r.Context()
	storedAccounts, err := s.AccountRef.store.ListStored()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	var mu sync.Mutex
	out := make([]ResetCreditsAccount, 0, len(storedAccounts))
	for i := range storedAccounts {
		stored := storedAccounts[i]
		if stored.IsAPIKey() {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			account, ok := stored.Account(stored.SourcePath(s.AccountRef.store))
			if !ok || account.Token == "" {
				return
			}
			// This value is also the selector clients send back to the reset
			// endpoint, so expose the stable routing ID rather than the OAuth
			// identity email decoded from the token.
			entry := ResetCreditsAccount{Email: account.ID}
			credits, err := accounts.ListRateLimitResetCredits(ctx, s.AccountRef.client, account)
			if err != nil {
				entry.Error = err.Error()
			} else {
				for _, c := range credits {
					if c.Status == "" || c.Status == "available" {
						entry.Credits = append(entry.Credits, c)
					}
				}
				entry.Count = len(entry.Credits)
			}
			mu.Lock()
			out = append(out, entry)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	writeJSON(w, map[string]any{"ok": true, "accounts": out})
}

// logAnytimeRedeem records every anytime redeem (PATCHES §46.8) at WARN, by
// caller and listener. It can spend a finite credit on an account that did
// not need it, and the daemon honours it from any admin credential -- a named
// admin token on the public listener included -- so a leaked token burning
// credits must be visible as such, not as one more admin request.
func (s Server) logAnytimeRedeem(r *http.Request, results []RateLimitResetResult) {
	if s.Logger == nil {
		return
	}
	caller := "loopback"
	if token, ok := s.namedAdminToken(r); ok {
		caller = token.Name
	} else if matchesConfiguredBearerToken(r, s.AdminToken, adminTokenHeader) {
		caller = callerStaticAdmin
	}
	listener := "private"
	if s.publicSurface {
		listener = "public"
	}
	for _, result := range results {
		s.Logger.Warn("codex reset credit redeem anytime", "caller", caller, "listener", listener,
			"account", result.Email, "redeemed", result.Reset, "early_use", result.EarlyUse,
			"remote_addr", clientRemoteIP(r), "error", result.Error)
	}
}

// rateLimitResetOne resolves a single account by email and redeems a credit if
// it is cooked on its 7d window and has a credit available -- or, with
// anytime, whenever it has one.
func (s Server) rateLimitResetOne(ctx context.Context, email string, ask redeemAsk) RateLimitResetResult {
	result := RateLimitResetResult{Email: email, DryRun: ask.dryRun}
	account, ok, err := s.AccountRef.ResolvedAccount(ctx, email)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	if !ok {
		result.Error = "account not found"
		return result
	}
	return s.redeemAccount(ctx, account, ask)
}

// resetCreditExpiringSoon is how close to expiry a credit must be for the
// best pick to spend it ahead of accounts with longer waits: a credit that
// lapses unused is lost anyway.
const resetCreditExpiringSoon = 48 * time.Hour

// resetCreditExpiringMinWait is the shortest weekly wait for which an
// expiring credit still jumps the queue. Below it the account recovers on
// its own soon enough that the credit is better spent on a longer wait.
const resetCreditExpiringMinWait = int64(6 * 60 * 60)

// rateLimitResetCandidates is a scan for somebody who asks, its candidates in
// the order of sortResetCandidates: a sweep that is interrupted has then used
// the credits that would be lost first. It fails when no account's usage could
// be read, since nobody knows then whether a reset would help one.
func (s Server) rateLimitResetCandidates(ctx context.Context, minWait int64) (rateLimitResetScan, error) {
	scan, err := s.scanRateLimitReset(ctx, minWait)
	if unread := len(scan.failures); unread > 0 && unread == scan.total {
		why := ""
		for _, failure := range scan.failures {
			why += "\n  " + failure.Name + ": " + failure.Error
		}
		err = fmt.Errorf("no account's usage could be read (%d tried), so nothing could be checked for a reset and none was used:%s", unread, why)
	}
	sortResetCandidates(scan.candidates, time.Now())
	return scan, err
}

// rateLimitResetScan is one pass over the stored OAuth accounts: the ones
// cooked on their weekly window with a credit available and a natural weekly
// wait of at least minWait (candidates), the ones whose usage could not be read
// (failures), and how many were looked at (total) and could take a request
// right now (serving), which the background spender (reset_autospend.go) reads.
// An account whose usage could not be read counts toward both, so an
// unreadable pool never looks blocked.
type rateLimitResetScan struct {
	candidates []rateLimitResetCandidate
	failures   []RateLimitResetResult
	total      int
	serving    int
}

func (s Server) scanRateLimitReset(ctx context.Context, minWait int64) (rateLimitResetScan, error) {
	storedAccounts, err := s.AccountRef.store.ListStored()
	if err != nil {
		return rateLimitResetScan{}, err
	}
	var total, serving int
	// Cap concurrent usage fetches so a large pool does not trip the upstream
	// usage endpoint's per-IP rate limit (the same reason the usage windows
	// are cached). Eligibility is decided from usage, then redemption runs serially.
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	candidates := make([]rateLimitResetCandidate, 0, len(storedAccounts))
	var failures []RateLimitResetResult
	names := accounts.CodexRecordNames(storedAccounts, accounts.StoredCodexAccount.DisplayName)
	var mu sync.Mutex
	for i := range storedAccounts {
		stored := storedAccounts[i]
		if stored.IsAPIKey() {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			account, ok := stored.Account(stored.SourcePath(s.AccountRef.store))
			if !ok || account.Token == "" {
				return
			}
			account.Label = names[stored.Email]
			details, err := accounts.FetchCodexUsageDetails(ctx, s.AccountRef.client, account)
			if err != nil {
				mu.Lock()
				total++
				serving++
				failures = append(failures, RateLimitResetResult{Email: account.ID, Name: account.Label, Error: err.Error()})
				mu.Unlock()
				return
			}
			mu.Lock()
			total++
			if codexAccountServing(details) {
				serving++
			}
			mu.Unlock()
			if !rateLimitCooked(details) {
				return
			}
			if !rateLimitHasCredit(details) {
				return
			}
			wait := weeklyResetWait(details.Windows)
			if wait < minWait {
				return
			}
			candidate := rateLimitResetCandidate{account: account, before: details.Windows, wait: wait}
			// Expiry only orders candidates; a failed list leaves it unknown
			// rather than dropping an otherwise eligible account.
			if credits, err := accounts.ListRateLimitResetCredits(ctx, s.AccountRef.client, account); err == nil {
				candidate.creditExpires = soonestAvailableCreditExpiry(credits)
			}
			mu.Lock()
			candidates = append(candidates, candidate)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(failures, func(i, j int) bool { return failures[i].Name < failures[j].Name })
	return rateLimitResetScan{candidates: candidates, failures: failures, total: total, serving: serving}, nil
}

// rateLimitResetAllAccounts redeems a credit for every stored OAuth account
// that is cooked on its weekly window and still has a credit available.
// Accounts that are healthy or out of credits are skipped silently, and the
// ones whose usage could not be read come last, with why.
func (s Server) rateLimitResetAllAccounts(ctx context.Context, dryRun bool, minWait int64) ([]RateLimitResetResult, error) {
	scan, err := s.rateLimitResetCandidates(ctx, minWait)
	if err != nil {
		return nil, err
	}
	return append(s.redeemRateLimitResetCandidates(ctx, scan.candidates, dryRun), scan.failures...), nil
}

// rateLimitResetBest redeems a credit for the single best candidate, ordered
// by sortResetCandidates: an expiring credit on a stuck account first, then
// the longest natural weekly wait.
// Selection happens here rather than in the CLI so the account picked is
// always one this server's eligibility rule accepts.
func (s Server) rateLimitResetBest(ctx context.Context, dryRun bool, minWait int64) ([]RateLimitResetResult, error) {
	scan, err := s.rateLimitResetCandidates(ctx, minWait)
	if err != nil {
		return nil, err
	}
	return s.redeemRateLimitResetCandidates(ctx, scan.candidates[:min(1, len(scan.candidates))], dryRun), nil
}

// sortResetCandidates orders candidates by how much a credit is worth on
// each: accounts stuck at least resetCreditExpiringMinWait that hold a
// credit expiring within resetCreditExpiringSoon come first (that credit is
// lost otherwise), then the longest natural weekly wait. Ties break on
// account ID for stable output.
func sortResetCandidates(candidates []rateLimitResetCandidate, now time.Time) {
	expiring := func(c rateLimitResetCandidate) bool {
		return c.wait >= resetCreditExpiringMinWait && !c.creditExpires.IsZero() && c.creditExpires.Sub(now) <= resetCreditExpiringSoon
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if expiring(a) != expiring(b) {
			return expiring(a)
		}
		if a.wait != b.wait {
			return a.wait > b.wait
		}
		return a.account.ID < b.account.ID
	})
}

// soonestAvailableCreditExpiry returns the earliest future expiry among
// available credits, or the zero time when none reports one. Lapsed credits
// are skipped, matching FirstAvailableRateLimitResetCredit.
func soonestAvailableCreditExpiry(credits []accounts.RateLimitResetCredit) time.Time {
	var soonest time.Time
	for _, credit := range credits {
		if credit.Status != "" && credit.Status != "available" {
			continue
		}
		expires, err := time.Parse(time.RFC3339, credit.ExpiresAt)
		if err != nil || !expires.After(time.Now()) {
			continue
		}
		if soonest.IsZero() || expires.Before(soonest) {
			soonest = expires
		}
	}
	return soonest
}

func (s Server) redeemRateLimitResetCandidates(ctx context.Context, candidates []rateLimitResetCandidate, dryRun bool) []RateLimitResetResult {
	results := make([]RateLimitResetResult, 0, len(candidates))
	for _, c := range candidates {
		results = append(results, s.redeemRateLimitResetCandidate(ctx, c, dryRun, nil))
	}
	return results
}

// redeemRateLimitResetCandidate redeems one scanned candidate, re-checked
// live by redeemAccount, and fills in the scan's wait and expiry.
func (s Server) redeemRateLimitResetCandidate(ctx context.Context, c rateLimitResetCandidate, dryRun bool, approve resetApproval) RateLimitResetResult {
	res := s.redeemAccount(ctx, c.account, redeemAsk{dryRun: dryRun, approve: approve})
	res.WeeklyWaitSeconds = c.wait
	if !c.creditExpires.IsZero() {
		res.CreditExpiresAt = c.creditExpires.UTC().Format(time.RFC3339)
	}
	// Preserve the before-windows captured during the sweep when the
	// redeem path could not refetch them.
	if len(res.WindowsBefore) == 0 {
		res.WindowsBefore = c.before
	}
	return res
}

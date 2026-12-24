package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
)

// credFailure remembers a terminal credential error for an account. These
// errors recover through re-authentication, not by retrying the same refresh
// request, so repeated status sweeps must not probe the account again.
type credFailure struct {
	err         error
	at          time.Time
	irreparable bool // provider rejected a single-use refresh grant; only re-login changes it
}

// A rejected single-use OAuth refresh grant cannot become usable merely by
// waiting. Cache that verdict until the credential identity changes, while
// keeping the existing TTL for other terminal errors.
func irreparableClaudeRefreshFailure(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "invalid_grant") ||
		strings.Contains(message, "refresh_token_reused")
}

const credFailureTTL = credentialExhaustionTTL

func (r *AccountRef) terminalCredFailure(account accounts.Account) (error, bool) {
	if r == nil {
		return nil, false
	}
	r.credFailMu.Lock()
	failure, ok := r.credFail[credFailureKey(account)]
	r.credFailMu.Unlock()
	if ok && (failure.irreparable || time.Since(failure.at) <= credFailureTTL) {
		return failure.err, true
	}
	// Refresh refusals of single-use grants are durable. After a daemon
	// restart, do not make a new provider request for the same dead grant.
	return r.persistedClaudeTerminalFailure(account)
}

func (r *AccountRef) noteCredResult(account accounts.Account, err error) {
	if r == nil {
		return
	}
	if err != nil {
		r.hearLogin(account, err, time.Time{})
	}
	r.credFailMu.Lock()
	defer r.credFailMu.Unlock()
	if r.credFail == nil {
		r.credFail = make(map[string]credFailure)
	}
	now := time.Now()
	for candidate, failure := range r.credFail {
		if !failure.irreparable && now.Sub(failure.at) > credFailureTTL {
			delete(r.credFail, candidate)
		}
	}
	key := credFailureKey(account)
	if prior, exists := r.credFail[key]; exists && prior.irreparable {
		// A no-op result, a transient failure, or another late terminal result
		// cannot rehabilitate a single-use grant that was already rejected.
		// A fresh login has a different credential identity and its own key.
		return
	}
	if isTerminalCredentialError(err) {
		r.credFail[key] = credFailure{
			err: err, at: now,
			irreparable: account.Provider == accounts.ProviderClaude && irreparableClaudeRefreshFailure(err),
		}
		if r.credFail[key].irreparable {
			r.persistClaudeTerminalFailure(account, err)
		}
		return
	}
	delete(r.credFail, key)
}

func credFailureKey(account accounts.Account) string {
	fingerprint := sha256.Sum256([]byte(account.CredentialIdentity()))
	return string(account.Provider) + "\x00" + account.ID + "\x00" + string(fingerprint[:])
}

// refreshReachedNoVerdict is sweepCut for the sweep's token refresh: the
// sweep's own clock or a silent credential store (sweepCut), and also every
// refresh the request path already calls a blip -- the token endpoint's
// 429/5xx, a dial, DNS or reset error (refreshFailureIsTransient). The proxy
// keeps a session on its account for exactly these (errRefreshTransient), and
// the published row must say the same thing a peer's hold hears: nobody got
// an answer, so sweep_cut and auth_checked:false, never auth_valid:false.
//
// It used to publish only the first two as a cut. A blip on a row with a
// last-good reading was papered over by the backfill below, but a row with
// none -- the first 15 minutes after every restart, i.e. every deploy, a
// newly added account, or a row whose usage reads have failed for 15 minutes
// -- went out as a checked, invalid credential. The deciding daemon reads that
// as a dead login: it stops placing there (fair) and ENDS every warm hold on
// the account as a forced switch (not fair: owner rule P8 lists "a refresh
// with no verdict" as transient). PATCHES §31, R3 fix 1.
//
// Kept apart from sweepCut on purpose: sweepCut also judges the USAGE fetch,
// whose credential already refreshed, and a network blip there is a stale
// reading of a live account, not an unchecked one.
func refreshReachedNoVerdict(err error) bool {
	return sweepCut(err) || refreshFailureIsTransient(nil, err)
}

func authLikeUsageError(message string) bool {
	lower := strings.ToLower(message)
	for _, marker := range []string{"401", "403", "unauthorized", "forbidden", "invalid_grant", "no access token", "no usable credential"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// isTerminalCredentialError reports whether an account refresh failed because
// its credential is dead and re-auth is required (so the account should be
// dropped from selection), as opposed to a transient or context failure.
// errRefreshTransient marks a refresh that reached no verdict on the account.
// The handler serves such a turn once from elsewhere WITHOUT moving the
// session, and a peer answers it with a marked 502 rather than the 503 that
// reads as "my pool is spent" -- see remotePoolTransientHeader.
var errRefreshTransient = errors.New("account token refresh did not complete")

// claudeRefreshStatus pulls the HTTP status out of the Claude store's
// "Claude OAuth refresh failed: <status> ..." error.
var claudeRefreshStatus = regexp.MustCompile(`OAuth refresh failed: (\d{3})\b`)

// refreshFailureIsTransient reports a refresh failure that is about the
// request or the token endpoint, not the account: the client went away, a
// deadline passed, the network failed before the endpoint answered, or the
// endpoint itself was rate limited or erroring (429/5xx). None of these is
// evidence the account cannot serve, so none may mark it or move a session.
func refreshFailureIsTransient(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if m := claudeRefreshStatus.FindStringSubmatch(err.Error()); m != nil {
		if code, convErr := strconv.Atoi(m[1]); convErr == nil && (code == http.StatusTooManyRequests || code >= 500) {
			return true
		}
	}
	var codexRefresh *accounts.CodexAuthRefreshError
	if errors.As(err, &codexRefresh) && (codexRefresh.StatusCode == http.StatusTooManyRequests || codexRefresh.StatusCode >= 500) {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// The local credential store did not answer: `security` killed on its own
	// 5 s clock while this request's is still running, a fork that failed
	// under load, a credentials file that would not read. The account was
	// never looked at (agentclaude.ErrCredentialUnchecked).
	if errors.Is(err, agentclaude.ErrCredentialUnchecked) {
		return true
	}
	// url.Error wraps only failures that happened before an HTTP response
	// existed; a token endpoint that ANSWERED (400/401 and the like) comes back
	// as a parsed refresh error instead.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

// refreshFailureCannotServe is the failover gate for a refresh that reached a
// verdict: upstream's terminal credential allowlist, plus the two local
// "nothing to refresh" states -- the profile is gone, or it holds no access
// token. Neither is on upstream's list, and the fork measured 1,382 of them in
// one fortnight (2026-09-10..24, PATCHES section 20): a session waiting on one
// is stranded, because like invalid_grant only a re-add revives the account.
// They are kept out of isTerminalCredentialError on purpose, so the credential
// failure cache and the long credential hold do not change for them.
func refreshFailureCannotServe(err error) bool {
	if err == nil {
		return false
	}
	if isTerminalCredentialError(err) {
		return true
	}
	// The local credential store refused, or has not answered for longer than
	// a transient may last: the account cannot serve until someone fixes the
	// store, and a session waiting on it would 502 every turn.
	if errors.Is(err, agentclaude.ErrCredentialUnavailable) || unavailableHere(err) {
		return true
	}
	// Anthropic put the account on hold (account_on_hold, a 403 from the
	// token endpoint): no refresh, retry or re-login lifts it. It is off
	// isTerminalCredentialError on purpose (PATCHES §29.2), so it keeps the
	// short mark and not the credential failure cache; but it is a verdict,
	// and without it here an unpinned request surfaced the refusal unmarked,
	// the turn ended in a 503, and the next pick could land on the account
	// again (PATCHES §35). A pin still gets §29.2's final 403.
	if accountOnHold(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "has no access token") ||
		(strings.Contains(msg, `profile "`) && strings.Contains(msg, `" not found`))
}

// unavailableHere is a login whose file cannot be read, or could not take a
// new one. The provider has said nothing about it.
func unavailableHere(err error) bool {
	return errors.Is(err, accounts.ErrCredentialUnavailable) || errors.Is(err, fsutil.ErrNoRoom)
}

func isTerminalCredentialError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || unavailableHere(err) {
		return false
	}
	var storedCodexFailure *accounts.CodexStoredRefreshFailureError
	if errors.As(err, &storedCodexFailure) {
		return true
	}
	var unisolatedCredential *accounts.CodexUnisolatedCredentialError
	if errors.As(err, &unisolatedCredential) {
		return true
	}
	var foreignHostClaim *accounts.CodexForeignHostClaimError
	if errors.As(err, &foreignHostClaim) {
		return true
	}
	var codexRefreshFailure *accounts.CodexAuthRefreshError
	if errors.As(err, &codexRefreshFailure) {
		return codexRefreshFailure.StatusCode == http.StatusUnauthorized ||
			codexRefreshFailure.ProviderCode == "refresh_token_reused" ||
			codexRefreshFailure.ProviderCode == "invalid_grant"
	}
	msg := strings.ToLower(err.Error())
	for _, terminal := range []string{
		"invalid_grant",
		"refresh_token_reused",
		"reauth required",
		"refresh token not found",
		"no refresh token",
		"has no refresh token",
		"no usable credential",
		// A stored credential that will not decode cannot be refreshed, so it
		// needs re-auth exactly like a rejected refresh token does. Treating it
		// as transient would retry the same unparseable blob forever instead of
		// failing over to an account that still works.
		"unreadable credential",
		"kimi credential for",
		"grok subscription credential was not found",
		"invalid_client",
		"unauthorized_client",
	} {
		if strings.Contains(msg, terminal) {
			return true
		}
	}
	return false
}

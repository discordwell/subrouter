package proxy

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

func (s Server) markAccountExhausted(provider accounts.Provider, accountID, poolKey string) {
	if s.SchedulerRef != nil {
		s.SchedulerRef.MarkExhausted(schedulerAccountProvider(provider), accountID, poolKey)
	}
}

// markAccountExhaustedFromResponseForAccount marks the account exhausted until the reset
// time the upstream itself reported, so the mark self-expires exactly when the
// account's window recovers. Observed live: an account whose weekly window had
// reset (real quota available) stayed zero-scored for hours because marks only
// cleared on a successful usage refresh, which the loaded usage endpoint kept
// failing; failover then burned its attempts on genuinely-cooked accounts and
// never reached the recovered one.
func (s Server) markAccountExhaustedFromResponseForAccount(account accounts.Account, poolKey string, status int, header http.Header) {
	if s.SchedulerRef == nil {
		return
	}
	if status == http.StatusUnauthorized {
		// A dead/expired credential is repaired by replacing its OAuth chain.
		s.markAccountExhaustedCredentialForAccount(account)
		return
	}
	// Kimi is the exception: its documented quota limits are 403s, and the
	// caller reaches this method only after matching an exact quota message.
	if status == http.StatusForbidden && account.Provider != accounts.ProviderKimi && account.Provider != accounts.ProviderClaude {
		s.SchedulerRef.MarkAccountUnavailableUntil(
			schedulerAccountProvider(account.Provider), account.ID, time.Now().Add(credentialExhaustionTTL),
		)
		return
	}
	// No weekly-cooked branch (upstream 2269757's MarkWeeklyExhaustedUntil):
	// that mark existed only to authorize the paid extra-usage fallback, which
	// this fork does not route to, and its overlay zeroes WeeklyHeadroom --
	// here the weekly-pace ranking input, not a raw meter. A 7d rejection is
	// marked like any other, until the reset the response names. Upstream
	// #547's family scoping is kept: an account-wide rejection holds every
	// model family until the account-wide reset, and a later model-specific
	// reset extends only its own pool.
	if account.Provider == accounts.ProviderClaude &&
		claudeRejectionIsExplicitlyAccountWide(status, header) {
		now := time.Now()
		accountResetAt := claudeExhaustionExpiryForPool(header, now, "")
		poolResetAt := claudeExhaustionExpiryForPool(header, now, poolKey)
		s.SchedulerRef.MarkExhaustedUntil(
			schedulerAccountProvider(account.Provider), account.ID, "", accountResetAt,
		)
		// An account-wide mark does not hold the other pool, which Anthropic
		// admits where it refuses the families (PATCHES §130). Its own
		// rejection holds it, as long as the account's.
		if claudePoolModel(poolKey) == agentclaude.OtherFeature && !poolResetAt.After(accountResetAt) {
			s.SchedulerRef.MarkExhaustedUntil(
				schedulerAccountProvider(account.Provider), account.ID, poolKey, accountResetAt,
			)
		}
		if poolKey != "" && poolResetAt.After(accountResetAt) {
			s.SchedulerRef.MarkExhaustedUntil(
				schedulerAccountProvider(account.Provider), account.ID, poolKey, poolResetAt,
			)
		}
		return
	}
	s.SchedulerRef.MarkExhaustedUntil(schedulerAccountProvider(account.Provider), account.ID, poolKey, claudeExhaustionExpiryForPool(header, time.Now(), poolKey))
}

// claudeResponseCooksWeeklyWindow reports that the rejected response proves
// the account's weekly (7d) window is exhausted, via Anthropic's per-window
// unified headers. Missing headers mean the rejection might be session-level,
// which is never weekly evidence.
func claudeResponseCooksWeeklyWindow(header http.Header) bool {
	if strings.EqualFold(strings.TrimSpace(claudeHeaderGet(header, "anthropic-ratelimit-unified-7d-status")), "rejected") {
		return true
	}
	if raw := strings.TrimSpace(claudeHeaderGet(header, "anthropic-ratelimit-unified-7d-utilization")); raw != "" {
		// The ordinary provider header is fractional (1 means fully used),
		// while some compatible gateways use percentages (100 means fully
		// used). A raw 81 is 81%, not 8100%: it must never cook the weekly
		// pool or authorize fallback spending.
		if utilization, err := strconv.ParseFloat(raw, 64); err == nil && (utilization == 1 || utilization == 100) {
			return true
		}
	}
	return false
}

// credentialExhaustionTTL is how long an account with a dead credential
// (401 / invalid_grant) stays out of routing before one re-probe. Credentials
// only recover via human re-auth, so probes are pure overhead; but the mark
// must still lapse so a re-authed account rejoins without waiting for a
// successful usage refresh.
const credentialExhaustionTTL = time.Hour

// forgetClaudeKeychainAnswer is agentclaude.ForgetKeychainAnswer, a var so a
// test can see it called.
var forgetClaudeKeychainAnswer = agentclaude.ForgetKeychainAnswer

func (s Server) markAccountExhaustedCredentialForAccount(account accounts.Account) {
	s.markCredentialEnded(account, nil)
}

// markCredentialEnded marks a login that no retry brings back, for cause (see
// refusedByProvider).
func (s Server) markCredentialEnded(account accounts.Account, cause error) {
	if s.SchedulerRef == nil {
		return
	}
	if s.AccountRef == nil {
		s.markCredentialRefused(account, credentialExhaustionTTL, cause)
		return
	}
	loaded, _, _ := s.AccountRef.CredentialSnapshot()
	current := false
	var refused accounts.Account
	for _, candidate := range loaded {
		if !sameCredentialProvider(candidate.Provider, account.Provider) || candidate.ID != account.ID {
			continue
		}
		// A Claude credential the provider refused is never served again from
		// the keychain answer the store remembers (PATCHES §34): the next
		// refresh reads the store, where a rotation another process made
		// shows up and replaces the refused credential's generation.
		if candidate.Provider == accounts.ProviderClaude {
			forgetClaudeKeychainAnswer(candidate.Source)
		}
		if candidate.CredentialIdentity() == account.CredentialIdentity() {
			current, refused = true, candidate
			break
		}
	}
	if !current {
		return
	}
	if refused.Provider == accounts.ProviderClaude && s.AccountRef.adoptReplacedClaudeCredential(refused) {
		return
	}
	s.markCredentialRefused(account, credentialExhaustionTTL, cause)
}

// markCredentialRefused is the one mark of a refused login: the choice of
// accounts skips the account by it, and a refusal names the account by it.
// cause is nil where a new sign-in is what helps.
func (s Server) markCredentialRefused(account accounts.Account, retry time.Duration, cause error) {
	provider, until := schedulerAccountProvider(account.Provider), time.Now().Add(retry)
	// Legacy/test servers without a reloadable AccountRef have no credential
	// generation to advance, so retain the historical TTL-backed behavior.
	if s.AccountRef == nil {
		s.SchedulerRef.MarkExhaustedUntil(provider, account.ID, "", until)
		return
	}
	loaded, generation, credentialRevision := s.AccountRef.CredentialSnapshot()
	s.SchedulerRef.MarkCredentialExhaustedForSnapshot(
		provider, account.ID, account.CredentialIdentity(), until, cause,
		generation, credentialRevision, SchedulerAccounts(loaded),
	)
}

// markPersistentAuthorizationDenial excludes an account's exact credential
// until a credential update restores it. The scheduler keeps this separate
// from expiring quota and refresh marks, so stale usage snapshots cannot make
// a denied OAuth credential selectable again.
func (s Server) markPersistentAuthorizationDenial(account accounts.Account) {
	if s.SchedulerRef == nil || account.ID == "" {
		return
	}
	if s.AccountRef == nil {
		// Legacy/test servers without an AccountRef cannot bind a denial to a
		// credential generation. Keep their historical bounded exclusion.
		s.SchedulerRef.MarkAccountUnavailableUntil(
			schedulerAccountProvider(account.Provider), account.ID, time.Now().Add(credentialExhaustionTTL),
		)
		return
	}
	loaded, generation, credentialRevision := s.AccountRef.CredentialSnapshot()
	s.SchedulerRef.MarkCredentialUnavailableForSnapshot(
		schedulerAccountProvider(account.Provider), account.ID, account.CredentialIdentity(),
		generation, credentialRevision, SchedulerAccounts(loaded),
	)
}

// hearLogin takes in what a turn, a renewal, a probe or a usage read was told
// about a login, whoever asked. said is nil when the provider took the login
// for a request sent at asked. A failure that reached no verdict changes
// nothing. What is heard stands until something newer is heard about the same
// login.
func (s Server) hearLogin(account accounts.Account, said error, asked time.Time) {
	var probe *agentclaude.ProbeError
	var usage *accounts.CodexUsageStatusError
	switch {
	case s.SchedulerRef == nil, refreshFailureIsTransient(nil, said):
	case said == nil:
		s.SchedulerRef.CredentialAccepted(schedulerAccountProvider(account.Provider), account.ID, account.CredentialIdentity(), asked)
	case errors.As(said, &probe) && probe.StatusCode == http.StatusUnauthorized,
		errors.As(said, &usage) && usage.StatusCode == http.StatusUnauthorized,
		isTerminalCredentialError(said):
		s.markCredentialEnded(account, said)
	case refreshFailureCannotServe(said):
		s.markCredentialRefused(account, selectacct.DefaultExhaustedTTL, said)
	}
}

func (r *AccountRef) hearLogin(account accounts.Account, said error, asked time.Time) {
	if hear := r.loginHeard.Load(); hear != nil {
		(*hear)(account, said, asked)
	}
}

// claudeExhaustionExpiry picks when an exhaustion mark should lapse:
// anthropic-ratelimit-unified-reset (epoch seconds, the authoritative window
// reset) when present, else Retry-After delta-seconds or HTTP-date, else the
// scheduler default.
// Clamped to [now+1m, now+8d]: the floor guards clock skew / already-passed
// resets, the ceiling guards a nonsense far-future header pinning an account
// out forever.
// claudeExhaustionExpiry keeps the account-wide legacy behavior for callers
// without a request model (for example a broker lease report).
func claudeExhaustionExpiry(header http.Header, now time.Time) time.Time {
	return claudeExhaustionExpiryForPool(header, now, "")
}

// claudeExhaustionExpiryForPool uses the reset of the *binding rejected*
// quota windows, rather than an arbitrary cooldown. Account-wide 5h and 7d
// windows always bind. Model-specific windows only bind matching requests.
// When two windows reject, the later reset wins: both must recover.
// Aggregate reset and Retry-After remain fallbacks when the per-window
// headers are absent.
func claudeExhaustionExpiryForPool(header http.Header, now time.Time, poolModel string) time.Time {
	until := time.Time{}
	observe := func(raw string) {
		if seconds, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && seconds > 0 {
			candidate := time.Unix(seconds, 0)
			if candidate.After(until) {
				until = candidate
			}
		}
	}
	prefixes := []string{"5h", "7d"}
	if prefix := claudeQuotaWindowPrefixForPool(poolModel); prefix != "" {
		prefixes = append(prefixes, prefix)
	}
	windowResetKnown := false
	windowResetMissing := false
	relevantRejection := false
	for _, prefix := range prefixes {
		if !strings.EqualFold(strings.TrimSpace(claudeHeaderGet(header, "anthropic-ratelimit-unified-"+prefix+"-status")), "rejected") {
			continue
		}
		relevantRejection = true
		raw := strings.TrimSpace(claudeHeaderGet(header, "anthropic-ratelimit-unified-"+prefix+"-reset"))
		if epoch, err := strconv.ParseInt(raw, 10, 64); err == nil && epoch > 0 {
			observe(raw)
			windowResetKnown = true
		} else {
			windowResetMissing = true
		}
	}
	// Aggregate reset may refer to a completely different, healthy window.
	// Only use it when the rejected binding windows did not supply every
	// reset time; otherwise it could hold a recovered model unnecessarily.
	if (!windowResetKnown || windowResetMissing) &&
		(poolModel == "" || relevantRejection || claudeUnifiedStatus(header) == "rejected") {
		observe(claudeHeaderGet(header, "anthropic-ratelimit-unified-reset"))
	}
	if retryAt := parseRetryAfter(strings.TrimSpace(claudeHeaderGet(header, "Retry-After")), now); retryAt.After(until) {
		until = retryAt
	}
	if until.IsZero() {
		until = now.Add(selectacct.DefaultExhaustedTTL)
	}
	if min := now.Add(time.Minute); until.Before(min) {
		return min
	}
	if max := now.Add(8 * 24 * time.Hour); until.After(max) {
		return max
	}
	return until
}

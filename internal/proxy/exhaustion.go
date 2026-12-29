package proxy

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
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
	// The caller has read what the answer of a provider in the table means
	// (readAnswer): its plan or its money is spent, whatever the status.
	inTable := isKeyedProvider(account.Provider)
	if status == http.StatusUnauthorized && !inTable {
		// A dead/expired credential is repaired by replacing its OAuth chain.
		s.markAccountExhaustedCredentialForAccount(account)
		return
	}
	if status == http.StatusForbidden && !inTable && account.Provider != accounts.ProviderClaude {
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
		if models.Pool(poolKey) == models.SmallPool && !poolResetAt.After(accountResetAt) {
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

// credentialExhaustionTTL is how long an account whose login was refused stays
// out of routing before one more try. Only a person brings most of them back,
// so tries are pure overhead; but the provider may have been wrong.
const credentialExhaustionTTL = time.Hour

// markAccountExhaustedCredentialForAccount takes in the provider's 401 to a turn.
func (s Server) markAccountExhaustedCredentialForAccount(account accounts.Account) {
	s.refuseLogin(account, loginRefusal{Kind: loginDenied, Status: http.StatusUnauthorized, Source: "proxy"})
}

// markPersistentAuthorizationDenial takes in that the organization of an
// account lets nobody in with a login.
func (s Server) markPersistentAuthorizationDenial(account accounts.Account) {
	s.refuseLogin(account, loginRefusal{Kind: loginForbidden, Source: "proxy"})
}

// claudeExhaustionExpiry picks when an exhaustion mark should lapse:
// anthropic-ratelimit-unified-reset (epoch seconds, the authoritative window
// reset) when present, else Retry-After delta-seconds or HTTP-date, else the
// scheduler default.
// A reset that has passed by this machine's clock counts as a minute ahead, and
// one that is still ahead is taken as named, however near. The ceiling of 8d guards
// a nonsense far-future header pinning an account out forever.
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
	if !until.After(now) {
		return now.Add(time.Minute)
	}
	if max := now.Add(8 * 24 * time.Hour); until.After(max) {
		return max
	}
	return until
}

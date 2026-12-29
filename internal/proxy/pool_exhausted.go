package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/session"
)

// poolExhaustedError is the account-selection failure when every candidate
// account of a provider is exhausted. Its message keeps the historical prefix
// "no non-exhausted <provider> accounts available" and, when subrouter knows
// when the first account frees up, appends
//
//	; next account frees up in <human> (retry after <N>s)
//
// The "(retry after <N>s)" token is a cross-repo contract: cmux's agent
// auto-resume parses `retry after (\d+)s` from the agent's error text to wait
// for capacity instead of re-sending on a blind backoff ladder. Do not change
// its spelling. The same N goes into the 503's Retry-After header, except
// that an end client is told at most Server.ClientRetryAfterMax of it
// (clientRetryAfter, PATCHES §78).
type poolExhaustedError struct {
	provider accounts.Provider
	// refused are the accounts that wait for a new sign-in, and for no time.
	refused []refusedLogin
	// retryAfterSeconds is fixed at construction so the body and the
	// Retry-After header always agree; zero means no hint.
	retryAfterSeconds int64
}

func newPoolExhaustedError(provider accounts.Provider, nextAvailable time.Time, now time.Time) *poolExhaustedError {
	err := &poolExhaustedError{provider: provider}
	if !nextAvailable.IsZero() && nextAvailable.After(now) {
		err.retryAfterSeconds = ceilSeconds(nextAvailable.Sub(now))
	}
	return err
}

func (e *poolExhaustedError) Error() string {
	message := fmt.Sprintf("no non-exhausted %s accounts available", e.provider)
	if e.retryAfterSeconds <= 0 {
		return message
	}
	return fmt.Sprintf("%s; next account frees up in %s (retry after %ds)",
		message, humanRetryDuration(e.retryAfterSeconds), e.retryAfterSeconds)
}

// ceilSeconds rounds a positive duration up to whole seconds, minimum 1.
func ceilSeconds(d time.Duration) int64 {
	seconds := int64((d + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

// humanRetryDuration renders a wait as "45s", "47m", "2h5m" or "9d3h"
// (minutes are dropped once the wait is a day or more). Past the first minute
// it rounds up, so it never promises capacity earlier than the exact
// retry-after seconds.
func humanRetryDuration(seconds int64) string {
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	minutes := (seconds + 59) / 60
	days := minutes / (24 * 60)
	hours := minutes % (24 * 60) / 60
	mins := minutes % 60
	var b strings.Builder
	if days > 0 {
		fmt.Fprintf(&b, "%dd", days)
	}
	if hours > 0 {
		fmt.Fprintf(&b, "%dh", hours)
	}
	if mins > 0 && days == 0 {
		fmt.Fprintf(&b, "%dm", mins)
	}
	return b.String()
}

// poolExhaustedError builds the selection failure for an exhausted pool,
// with the earliest time any candidate becomes usable again, and those that no
// time brings back.
func (s Server) poolExhaustedError(provider accounts.Provider, candidates []accounts.Account, poolModel string) *poolExhaustedError {
	now := time.Now()
	var refused []refusedLogin
	var waiting []accounts.Account
	for _, candidate := range candidates {
		if login, ended := s.refusedLogin(candidate); ended {
			refused = append(refused, login)
		} else {
			waiting = append(waiting, candidate)
		}
	}
	if provider == accounts.ProviderClaude {
		refused = append(refused, s.AccountRef.unloadedClaudeLogins()...)
	}
	err := newPoolExhaustedError(provider, s.poolNextAvailable(waiting, poolModel, now), now)
	err.refused = refused
	return err
}

// noAccount is err, that no account of provider is there, or what keeps this
// machine's logins out where they are there and could not be loaded.
func (s Server) noAccount(provider accounts.Provider, err error) error {
	if refusal := s.poolExhaustedError(provider, nil, ""); len(refusal.refused) > 0 {
		return refusal
	}
	return err
}

// tell is what the caller of r reads for err, which e is or is wrapped in.
func (e *poolExhaustedError) tell(r *http.Request, err error) string {
	switch {
	case len(e.refused) == 0:
		return err.Error()
	case e.retryAfterSeconds > 0:
		return e.Error() + "; " + refusedLoginsMessage(r, e.provider, e.refused)
	}
	return "subrouter: " + refusedLoginsMessage(r, e.provider, e.refused) + ", and no other account took this turn"
}

// poolNextAvailable is the earliest time any candidate OAuth account stops
// being exhausted. One account is usable again only when all of its
// exhausting conditions clear: every measured usage window at zero headroom
// (short/5h and weekly alike, read from the measured scores without the
// request-time overlays) and the reset that an upstream 429 named
// (LimitRollsAt). Accounts with any unknown part are skipped;
// zero means no account's recovery time is known, and the caller must not
// guess.
func (s Server) poolNextAvailable(candidates []accounts.Account, poolModel string, now time.Time) time.Time {
	base := s.Scheduler
	if s.SchedulerRef != nil {
		base = s.SchedulerRef.RefreshSeed()
	}
	base = base.ForModel(poolModel)
	var earliest time.Time
	for _, account := range candidates {
		if account.AuthMode != accounts.AuthModeOAuth {
			continue
		}
		provider := schedulerAccountProvider(account.Provider)
		clears, known := base.ScoreFor(provider, account.ID).ExhaustionClearsAt()
		if !known {
			continue
		}
		if s.SchedulerRef != nil {
			rolls, known := s.SchedulerRef.LimitRollsAt(provider, account.ID, poolModel, now)
			if !known {
				continue
			}
			if rolls.After(clears) {
				clears = rolls
			}
		}
		if clears.IsZero() {
			// Nothing measured or marked holds this account; whatever made
			// selection reject it is not something with a known end.
			continue
		}
		if earliest.IsZero() || clears.Before(earliest) {
			earliest = clears
		}
	}
	return earliest
}

var retryAfterTokenPattern = regexp.MustCompile(`retry after \d+s`)

// accountSelectionFailureReason labels a failed account selection for the
// traffic sample, the log, and X-Subrouter-Reason: pool_exhausted when every
// account is out of quota, login_refused when no time brings one back, or
// login_unusable when that is for something on this machine, and
// account_selection for anything else (a refresh failure, a broker error, no
// account for the provider).
func accountSelectionFailureReason(err error) string {
	var exhausted *poolExhaustedError
	if errors.As(err, &exhausted) {
		switch {
		case len(exhausted.refused) == 0 || exhausted.retryAfterSeconds > 0:
			return "pool_exhausted"
		case anyRefusedByProvider(exhausted.refused):
			return loginRefusedReason
		}
		return loginUnusableReason
	}
	if pinnedAccountNotFound(err) {
		return pinNotHeldReason
	}
	return "account_selection"
}

// writeAccountSelectionUnavailable answers r, whose account selection
// failed. An exhausted pool with a known recovery time sets Retry-After to the
// same N its message carries, capped for an end client (clientRetryAfter). A
// hosted broker's Retry-After is relayed, and because the broker error
// deliberately never copies the hosted body, the "(retry after <N>s)" token is
// appended so agents see it in the error text.
func (s Server) writeAccountSelectionUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	message := err.Error()
	var exhausted *poolExhaustedError
	var brokerHTTPError *broker.HTTPStatusError
	switch {
	case errors.As(err, &exhausted):
		message = exhausted.tell(r, err)
		if exhausted.retryAfterSeconds > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(s.clientRetryAfter(r, exhausted.retryAfterSeconds), 10))
		}
	case errors.As(err, &brokerHTTPError) && brokerHTTPError.RetryAfter != "":
		w.Header().Set("Retry-After", brokerHTTPError.RetryAfter)
		now := time.Now()
		if retryAt := parseRetryAfter(strings.TrimSpace(brokerHTTPError.RetryAfter), now); retryAt.After(now) && !retryAfterTokenPattern.MatchString(message) {
			message = fmt.Sprintf("%s (retry after %ds)", message, ceilSeconds(retryAt.Sub(now)))
		}
	}
	http.Error(w, message+s.tokenRefusals(r)+s.paidWaysHint(r, providerForRequest(session.ExtractAgentType(r), r.URL.Path)), http.StatusServiceUnavailable)
}

// poolExhaustedResponse is the transport equivalent of
// writeAccountSelectionUnavailable. Failover discovers exhaustion after the
// request has already entered ReverseProxy, so it must synthesize the same
// local 503 instead of returning one account's provider 429 body.
func (s Server) poolExhaustedResponse(exhausted *poolExhaustedError, req *http.Request) *http.Response {
	header := make(http.Header)
	header.Set("Content-Type", "text/plain; charset=utf-8")
	header.Set(subrouterReasonHeader, accountSelectionFailureReason(exhausted))
	if exhausted.retryAfterSeconds > 0 {
		header.Set("Retry-After", strconv.FormatInt(s.clientRetryAfter(req, exhausted.retryAfterSeconds), 10))
	}
	return &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Status:     "503 Service Unavailable",
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(exhausted.tell(req, exhausted) + s.tokenRefusals(req) + s.paidWaysHint(req, exhausted.provider) + "\n")),
		Request:    req,
	}
}

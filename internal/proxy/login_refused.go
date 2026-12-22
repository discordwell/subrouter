package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// loginRefusedReason is X-Subrouter-Reason when no account took the turn, the
// provider refused the login of one or more, and none is known to come back by
// itself.
const loginRefusedReason = "login_refused"

// loginRefused reports a provider's answer that is about a pool account's
// login. No client may see one: the login is not the client's, so Claude Code
// would swap in its own, Codex would renew its own, and neither tries the turn
// again. A 503 is tried again, and each try chooses anew.
func loginRefused(response *http.Response) bool {
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return true
	case http.StatusForbidden:
		return claudeSocketRevokedAnswer(peekResponseBodyPrefix(response), response.Header)
	}
	return false
}

// markRefusedSocket reports a Codex socket that was refused for its account, and
// marks the account as the same answer over HTTP does. reason is why the chat
// leaves it, "" where only this socket does: too many requests at once.
func (s Server) markRefusedSocket(account accounts.Account, poolModel string, response *http.Response) (refused bool, reason accountMoveReason) {
	switch {
	case response == nil || s.SchedulerRef == nil || accountProviderOrCodex(account) != accounts.ProviderCodex:
		return false, ""
	case loginRefused(response):
		s.markAccountExhaustedCredentialForAccount(account)
		return true, accountMoveCredential
	case response.StatusCode != http.StatusTooManyRequests:
		return false, ""
	}
	if body := peekResponseBodyPrefix(response); usageLimitJSON(body) {
		s.markAccountExhaustedFromResponseBodyForAccount(account, poolModel, response.StatusCode, response.Header, body)
		return true, accountMoveUsageLimit
	}
	s.markCodexAccountRateLimited(account.ID, response)
	return true, ""
}

// refusedLogin is an account that only a new sign-in brings back.
type refusedLogin struct {
	accountID string
	cause     error // what was said to its renewal, nil when a turn was refused
}

// refusedLogin reports an account whose login has ended, by a mark that a turn
// or a renewal left or by what is on record for its credential.
func (s Server) refusedLogin(account accounts.Account, now time.Time) (refusedLogin, bool) {
	login := refusedLogin{accountID: account.ID}
	if account.AuthMode != accounts.AuthModeOAuth {
		return login, false
	}
	if cause, dead := s.AccountRef.terminalCredFailure(account); dead {
		login.cause = errors.New(cause)
		return login, true
	}
	_, revoked := claudeCredentialRevokedSince(s.claudeCostStore(), account)
	return login, revoked || s.SchedulerRef.CredentialRefused(schedulerAccountProvider(account.Provider), account.ID, now)
}

// refusedLoginsMessage names the accounts and how to sign each in again.
func refusedLoginsMessage(r *http.Request, provider accounts.Provider, refused []refusedLogin) string {
	if servingAccountHidden(r) {
		return fmt.Sprintf("%s refused an account's login", provider)
	}
	var logins []string
	for _, login := range refused {
		repair, _ := pinnedAccountHints(provider, login.accountID, login.cause, pinnedAccountRepairHost(r))
		logins = append(logins, fmt.Sprintf("account %q (%s)", login.accountID, repair))
	}
	return fmt.Sprintf("%s refused the login of %s", provider, strings.Join(logins, " and of "))
}

// loginRefusedError is the refusal of a turn once the provider refused the login
// of account. others are the accounts that may take the turn as well.
func (s Server) loginRefusedError(account accounts.Account, others []accounts.Account, poolModel string) *poolExhaustedError {
	others = slices.DeleteFunc(slices.Clone(others), func(other accounts.Account) bool { return other.ID == account.ID })
	err := s.poolExhaustedError(accountProviderOrCodex(account), others, poolModel)
	err.refused = append(err.refused, refusedLogin{accountID: account.ID})
	return err
}

// answerLoginRefused makes response the client's 503. The answer it replaces is
// read first, since that is what records the refusal on the account.
func (s Server) answerLoginRefused(r *http.Request, response *http.Response, account accounts.Account, others []accounts.Account, poolModel string) {
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, usageLimitInspectMaxBytes))
	_ = response.Body.Close()
	refusal := s.loginRefusedError(account, others, poolModel)
	answer := s.poolExhaustedResponse(refusal, r)
	answer.Header.Set(subrouterReasonHeader, accountSelectionFailureReason(refusal))
	for _, name := range []string{subrouterAccountHeader, subrouterPoolHeader} {
		if value := response.Header.Get(name); value != "" {
			answer.Header.Set(name, value)
		}
	}
	answer.Request = response.Request
	*response = *answer
}

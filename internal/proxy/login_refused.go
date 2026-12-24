package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// loginRefusedReason is X-Subrouter-Reason when no account took the turn, the
// provider refused the login of one or more, and none is known to come back by
// itself.
const loginRefusedReason = "login_refused"

// loginUnusableReason is the same where no provider refused one: what is wrong
// is wrong on this machine.
const loginUnusableReason = "login_unusable"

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
	s.admissionGate().observe(admissionKeyFor(accounts.ProviderCodex, account.ID, poolModel), response.StatusCode, response.Header, time.Now())
	return true, ""
}

// refusedLogin is an account that no time brings back, but a person: with a new
// sign-in, or with what the provider asks for where it holds the account.
type refusedLogin struct {
	accountID string
	cause     error // what was heard about it, nil for the provider's 401 to a turn
}

// refusedLogin reports an account whose login does not work, by the mark that the
// choice goes by (markCredentialRefused) or by what is on record for its
// credential.
func (s Server) refusedLogin(account accounts.Account) (refusedLogin, bool) {
	login := refusedLogin{accountID: account.ID}
	if account.AuthMode != accounts.AuthModeOAuth {
		return login, false
	}
	if cause, dead := s.AccountRef.terminalCredFailure(account); dead {
		login.cause = cause
		return login, true
	}
	if _, revoked := claudeCredentialRevokedSince(s.claudeCostStore(), account); revoked {
		return login, true
	}
	cause, refused := s.SchedulerRef.CredentialRefused(schedulerAccountProvider(account.Provider), account.ID)
	login.cause = cause
	return login, refused
}

// unloadedClaudeLogins are this machine's Claude logins where not one could be
// loaded, each with what keeps it out. They are in no list of candidates.
func (r *AccountRef) unloadedClaudeLogins() (out []refusedLogin) {
	if r == nil || slices.ContainsFunc(r.All(), func(account accounts.Account) bool { return account.Provider == accounts.ProviderClaude }) {
		return nil
	}
	if err := r.claudeStore.ProfilesUnknown(); err != nil {
		return []refusedLogin{{cause: err}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), claudeRefusalStoreRead)
	defer cancel()
	for _, profile := range r.claudeStore.ListProfiles() {
		if _, err := r.claudeStore.ProfileCredential(ctx, profile); err != nil && profile.MovingTo == "" {
			out = append(out, refusedLogin{accountID: profile.Name, cause: err})
		}
	}
	return out
}

// refusedByProvider reports whether the provider's own answer is behind cause:
// nil, which is its 401 to a turn, or what it said to a renewal or a probe.
// Whatever else keeps a login from working went wrong on this machine, and no
// text may put it on the provider.
func refusedByProvider(cause error) bool {
	var renewal *accounts.CodexAuthRefreshError
	var earlier *accounts.CodexStoredRefreshFailureError
	var probe *agentclaude.ProbeError
	var usage *accounts.CodexUsageStatusError
	if cause == nil || errors.As(cause, &renewal) || errors.As(cause, &earlier) || errors.As(cause, &probe) || errors.As(cause, &usage) {
		return true
	}
	said := strings.ToLower(cause.Error())
	return claudeRefreshStatus.MatchString(cause.Error()) || slices.ContainsFunc([]string{
		"invalid_grant", "refresh_token_reused", "invalid_client", "unauthorized_client", "the provider refuses the refresh token",
	}, func(words string) bool { return strings.Contains(said, words) })
}

func anyRefusedByProvider(refused []refusedLogin) bool {
	return slices.ContainsFunc(refused, func(login refusedLogin) bool { return refusedByProvider(login.cause) })
}

// signInHelps reports whether a new sign-in brings the login back: the provider
// refused it, or what is stored of it is no use. A disk, a lock or a Keychain
// that is put right brings it back as it is.
func signInHelps(cause error) bool {
	var record *accounts.UnreadableRecordError
	return refusedByProvider(cause) || isTerminalCredentialError(cause) || errors.As(cause, &record) && !errors.Is(record.Err, os.ErrPermission) ||
		strings.Contains(cause.Error(), "has no access token")
}

// failedHere says what keeps a login from working that the provider did not
// refuse, and what helps.
func failedHere(cause error, repair string) string {
	if !signInHelps(cause) {
		repair = "once that is put right it works again, without a new sign-in"
	}
	return fmt.Sprintf("cannot be used on the machine that holds it (%s; %s)", cause, repair)
}

// refusedLoginsMessage names the accounts and what brings each back.
func refusedLoginsMessage(r *http.Request, provider accounts.Provider, refused []refusedLogin) string {
	if servingAccountHidden(r) {
		if anyRefusedByProvider(refused) {
			return fmt.Sprintf("%s refused an account's login", provider)
		}
		return "an account's login cannot be used on the machine that holds it"
	}
	var ended, says, faults []string
	failed := map[string][]string{} // the accounts by what is wrong here: one full disk stops them all
	for _, login := range refused {
		repair, _ := pinnedAccountHints(provider, login.accountID, login.cause, pinnedAccountRepairHost(r))
		switch {
		case accountOnHold(login.cause):
			says = append(says, fmt.Sprintf("%s has put account %q on hold and says %q (a new sign-in does not lift that: ask its support, or add another account)",
				provider, login.accountID, holdMessage(login.cause)))
		case claudeSetupTokenExpired(login.cause):
			says = append(says, fmt.Sprintf("the one-year setup token of account %q has expired (%s)", login.accountID, repair))
		case refusedByProvider(login.cause):
			ended = append(ended, fmt.Sprintf("account %q (%s)", login.accountID, repair))
		default:
			fault := failedHere(login.cause, repair)
			if failed[fault] == nil {
				faults = append(faults, fault)
			}
			name := fmt.Sprintf("account %q", login.accountID)
			if login.accountID == "" {
				name = "every " + string(provider) + " account"
			}
			failed[fault] = append(failed[fault], name)
		}
	}
	for _, fault := range faults {
		says = append(says, fmt.Sprintf("the login of %s %s", strings.Join(failed[fault], " and of "), fault))
	}
	if len(ended) > 0 {
		says = append(says, fmt.Sprintf("%s refused the login of %s", provider, strings.Join(ended, " and of ")))
	}
	return strings.Join(says, "; ")
}

// holdMessage is the provider's own sentence in the refusal of a renewal.
func holdMessage(cause error) string {
	_, body, _ := strings.Cut(cause.Error(), "{")
	if said := agentclaude.ParseErrorEnvelope([]byte("{" + body)).Message; said != "" {
		return said
	}
	return "account_on_hold"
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
	for _, name := range []string{subrouterAccountHeader, subrouterPoolHeader} {
		if value := response.Header.Get(name); value != "" {
			answer.Header.Set(name, value)
		}
	}
	answer.Request = response.Request
	*response = *answer
}

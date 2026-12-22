package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
)

// loginRefusedReason is X-Subrouter-Reason when the provider refused the login
// of an account and no other one took the turn.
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

func loginRefusedMessage(r *http.Request, provider accounts.Provider, accountID string) string {
	if servingAccountHidden(r) {
		return fmt.Sprintf("subrouter: %s refused an account's login, and no other account took this turn", provider)
	}
	repair, _ := pinnedAccountHints(provider, accountID, nil, pinnedAccountRepairHost(r))
	return fmt.Sprintf("subrouter: %s refused the login of account %q, and no other account took this turn; %s", provider, accountID, repair)
}

// answerLoginRefused makes response the client's 503. The answer it replaces is
// read first, since that is what records the refusal on the account.
func answerLoginRefused(r *http.Request, response *http.Response, provider accounts.Provider, accountID string) {
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, usageLimitInspectMaxBytes))
	_ = response.Body.Close()
	header := http.Header{subrouterReasonHeader: {loginRefusedReason}, "Content-Type": {"text/plain; charset=utf-8"}}
	for _, name := range []string{subrouterAccountHeader, subrouterPoolHeader} {
		if value := response.Header.Get(name); value != "" {
			header.Set(name, value)
		}
	}
	body := loginRefusedMessage(r, provider, accountID) + "\n"
	header.Set("Content-Length", strconv.Itoa(len(body)))
	response.StatusCode, response.Status = http.StatusServiceUnavailable, "503 Service Unavailable"
	response.Header, response.Trailer = header, nil
	response.Body, response.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
}

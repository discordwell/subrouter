package proxy

import (
	"context"
	"errors"
	"net/http"

	"github.com/discordwell/subrouter/internal/accounts"
)

type routedResponseAccountKey struct{}

type routedAttemptError struct {
	err     error
	request *http.Request
	account accounts.Account
}

func (e *routedAttemptError) Error() string { return e.err.Error() }
func (e *routedAttemptError) Unwrap() error { return e.err }

func routedErrorAttempt(err error) (*http.Request, accounts.Account, bool) {
	var routed *routedAttemptError
	if !errors.As(err, &routed) || routed == nil || routed.request == nil || routed.account.ID == "" {
		return nil, accounts.Account{}, false
	}
	return routed.request, routed.account, true
}

func tagRoutedAttemptError(err error, request *http.Request, account accounts.Account) error {
	if err == nil {
		return nil
	}
	if _, _, ok := routedErrorAttempt(err); ok {
		return err
	}
	return &routedAttemptError{err: err, request: request, account: account}
}

// attemptAccountKey carries the account an outer failover layer switched a
// request to, so usageLimitRetryTransport marks, retries and attributes
// against that account instead of the one it was constructed with. Upstream
// #371 (a794582).
type attemptAccountKey struct{}

func withAttemptAccount(ctx context.Context, account accounts.Account) context.Context {
	return context.WithValue(ctx, attemptAccountKey{}, account)
}

func attemptAccount(ctx context.Context) (accounts.Account, bool) {
	if ctx == nil {
		return accounts.Account{}, false
	}
	account, ok := ctx.Value(attemptAccountKey{}).(accounts.Account)
	return account, ok && account.ID != ""
}

func tagRoutedResponseAccount(response *http.Response, routed accounts.Account) *http.Response {
	if response == nil {
		return nil
	}
	request := response.Request
	if request == nil {
		request = &http.Request{}
	}
	response.Request = request.WithContext(context.WithValue(request.Context(), routedResponseAccountKey{}, routed))
	return response
}

func routedResponseAccount(response *http.Response) (accounts.Account, bool) {
	if response == nil || response.Request == nil {
		return accounts.Account{}, false
	}
	routed, ok := response.Request.Context().Value(routedResponseAccountKey{}).(accounts.Account)
	return routed, ok
}

// failoverLeaveKey carries why usageLimitRetryTransport first left the
// account it was built with (its firstLeave), beside the routed account, so
// the Codex capacity layer above it -- which commits every move the layer
// below made -- keeps the pin on the same transient leaves this layer does
// (owner rule P8, PATCHES §35). Set only once the layer has left that account.
type failoverLeaveKey struct{}

func tagFailoverLeave(response *http.Response, leave accountSwitch) *http.Response {
	if response == nil || leave.Kind == switchNone {
		return response
	}
	request := response.Request
	if request == nil {
		request = &http.Request{}
	}
	response.Request = request.WithContext(context.WithValue(request.Context(), failoverLeaveKey{}, leave))
	return response
}

// failoverLeave is the leave tagFailoverLeave recorded, or switchNone.
func failoverLeave(response *http.Response) accountSwitch {
	if response == nil || response.Request == nil {
		return accountSwitch{}
	}
	leave, _ := response.Request.Context().Value(failoverLeaveKey{}).(accountSwitch)
	return leave
}

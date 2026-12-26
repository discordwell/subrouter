package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

// A turn that fails for a reason that passes, with nothing yet for its client, is
// marked here, and its answer tells the front to wait and to bring it again
// (againWriter). This daemon itself waits for nothing.

// holdMark is what the code that saw a transient failure says about it.
type holdMark struct {
	// status is the status the marked error is about to be written with, and only
	// that answer says so.
	status  int
	reason  string
	agent   string
	session string
	account string
	// until is when the pause ends that refused the turn: no try before it. Any
	// refusal is swallowed then, since a box may have said that it pauses before
	// it was known who answers in its place.
	until time.Time
	// mayRun: the provider may be running it, on this account.
	mayRun bool
}

// holdAttempt rides one attempt's request context. The handler's failure
// sites mark it; the hold writer reads it.
type holdAttempt struct {
	mu   sync.Mutex
	mark holdMark
	set  bool
	// mayRun is the peers that may be running the request, shared by every
	// attempt of it (PATCHES §67).
	mayRun *mayRunPeers
}

type holdAttemptKey struct{}

// heldByAHold reports that a front brings the request: it brings it again after an
// answer that the attempt marks.
func heldByAHold(r *http.Request) bool {
	attempt, ok := r.Context().Value(holdAttemptKey{}).(*holdAttempt)
	return ok && attempt != nil
}

// answerAgain answers a turn that the same daemon may serve later.
func answerAgain(w http.ResponseWriter, r *http.Request, agent, sessionID, reason, message string) {
	noteHoldable(r.Context(), holdMark{status: http.StatusBadGateway, reason: reason, agent: agent, session: sessionID})
	http.Error(w, message, http.StatusBadGateway)
}

// holdMayRun is the peers that may be running the request ctx carries.
func holdMayRun(ctx context.Context) *mayRunPeers {
	if attempt, ok := ctx.Value(holdAttemptKey{}).(*holdAttempt); ok && attempt != nil {
		return attempt.mayRun
	}
	return &mayRunPeers{}
}

// noteHoldable marks the attempt carried by ctx as failed for a transient
// reason, about to be answered with status. Without a hold in ctx (holding
// off, a request that cannot be held) it does nothing.
func noteHoldable(ctx context.Context, mark holdMark) {
	if ctx == nil {
		return
	}
	attempt, ok := ctx.Value(holdAttemptKey{}).(*holdAttempt)
	if !ok || attempt == nil {
		return
	}
	attempt.mu.Lock()
	if sooner := attempt.mark.until; !mark.until.IsZero() && !sooner.IsZero() && sooner.Before(mark.until) {
		mark.until = sooner // of a box and this machine, the first to be free counts
	}
	attempt.mark, attempt.set = mark, true
	attempt.mu.Unlock()
}

func (a *holdAttempt) holdable(status int) (holdMark, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	refused := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
	return a.mark, a.set && (a.mark.status == status || refused && !a.mark.until.IsZero())
}

// holdableUpstreamStatus is an upstream answer the hold waits out: a server
// failure that says nothing about the account. 529 (overloaded) is NOT one:
// it keeps its existing same-account retries and then reaches the client.
func holdableUpstreamStatus(status int) bool {
	switch status {
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// transientNetworkCause classifies an error from a round trip that produced
// no response. ok is false for anything that is not a network failure -- a
// cancel, a deadline on a request that was already sent, a certificate the
// far end should not have presented, a local error. neverSent reports a
// failure before the request could leave (DNS, dial, TLS handshake), so the
// upstream cannot have served it.
//
// The client's own deadline is not excluded here: every caller that marks a
// hold does so only while the client's context has no error.
func transientNetworkCause(err error) (cause string, neverSent, ok bool) {
	if err == nil || errors.Is(err, context.Canceled) {
		return "", false, false
	}
	// A certificate that does not verify is a network that is lying (a
	// captive portal, an intercepting proxy), not one that is down. Waiting
	// it out would hide it for eight minutes.
	var certErr *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidCert x509.CertificateInvalidError
	if errors.As(err, &certErr) || errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameErr) || errors.As(err, &invalidCert) {
		return "", false, false
	}
	// A lookup or a dial is classified before the deadline check below,
	// because one that ran out of time is a context.DeadlineExceeded to
	// errors.Is: a timed-out dial wraps net's timeout error, whose Is matches
	// it, and a timed-out lookup's DNSError unwraps to it. Both are the
	// network being down -- `dial tcp4 160.79.104.10:443: i/o timeout` was
	// more than half of the 10/20 dial failures.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns", true, true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		switch {
		case errors.Is(err, syscall.ECONNREFUSED):
			return "connection_refused", true, true
		case opErr.Timeout():
			return "dial_timeout", true, true
		default:
			return "dial", true, true
		}
	}
	// Any other deadline ran out on a request that was already sent:
	// net/http's response-header timeout, or a context deadline this process
	// set. The upstream may be running it, and waiting longer is not the
	// hold's call.
	if errors.Is(err, context.DeadlineExceeded) {
		return "", false, false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		if errors.Is(err, peerHandshakeTimeout{}) || strings.Contains(err.Error(), "TLS handshake timeout") {
			return "tls_handshake_timeout", true, true
		}
		return "timeout", false, true
	}
	if opErr != nil {
		return "connection", false, true
	}
	switch {
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE),
		errors.Is(err, syscall.ECONNABORTED), errors.Is(err, net.ErrClosed):
		return "connection", false, true
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection_closed", false, true
	}
	return "", false, false
}

// refundUnservedDebit gives back the live debit (SchedulerRef.NoteRouted) of
// an attempt the upstream never served: a DNS or dial failure, or a server
// error. A held request makes many attempts, and each one used to debit its
// account 2% of headroom until the next successful usage read -- which an
// outage also prevents -- so a few minutes of holding would read a healthy
// account as spent.
func (s Server) refundUnservedDebit(provider accounts.Provider, accountID string) {
	if s.SchedulerRef == nil || s.CredentialBroker != nil || accountID == "" {
		return
	}
	s.SchedulerRef.RefundRouted(schedulerAccountProvider(provider), accountID)
}

// noteAnswered records that the session's account answered a turn here now: where
// it was answered last, and when, says whose the chat is (relay.Front) and whether
// its cache is worth a wait.
func (s Server) noteAnswered(agentType, sessionID string) {
	at := time.Now().Round(0)
	key := session.ScopedSessionKey(agentType, sessionID)
	for _, peer := range s.peers() {
		peer.delegations.answered(key, at)
	}
	if s.Sessions == nil {
		return
	}
	if err := s.Sessions.NoteAnswered(agentType, sessionID, at); err != nil && s.Logger != nil {
		s.Logger.Warn("session answered time not saved", "agent", agentType, "session", sessionID, "error", err)
	}
}

// refreshHoldReason names a token refresh that reached no verdict
// (errRefreshTransient).
func refreshHoldReason(err error) string {
	if cause, _, ok := transientNetworkCause(err); ok {
		return "token_refresh:" + cause
	}
	return "token_refresh:no_verdict"
}

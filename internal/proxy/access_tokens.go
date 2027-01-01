package proxy

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
)

// Named access tokens (PATCHES §43): each caller has their own secret, with a
// role fixed at mint, an expiry and a revoked flag, and their name is on every
// request that they make. What each role opens where stands in
// testdata/callers.txt. An administrator's never pays for a turn at the public
// address, where the more powerful secret must not travel. A peer's is what a
// box needs of another (§43.1): it spends, and reads the usage-status that the
// box is ranked on (§31).
//
// A membership caller also never learns a pooled account's name on the proxy
// path: the selectors it could pin or probe an account with are dropped from
// its request (dropAccountSelectors), and the headers naming the account or
// peer that served it are dropped from its response (hideServingAccount).

type requestCallerKey struct{}

// withRequestCaller records who authorized r, for the proxy request log line
// and for hideServingAccount.
func withRequestCaller(r *http.Request, caller requestCaller) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), requestCallerKey{}, caller))
}

// requestCallerLabel is the logged caller: a token name, or static:proxy,
// static:admin, static:machine or open. Empty for a request the gate never saw.
func requestCallerLabel(r *http.Request) string {
	if r == nil {
		return ""
	}
	return callerIn(r).label
}

// callerIn is the caller whom withRequestCaller recorded.
func callerIn(r *http.Request) requestCaller {
	caller, _ := r.Context().Value(requestCallerKey{}).(requestCaller)
	return caller
}

// namedCaller is the name of the access token that let r in, or "" when it was
// something else.
func namedCaller(r *http.Request) string {
	caller := callerIn(r)
	if caller.role == "" {
		return ""
	}
	return caller.label
}

// presentedCredential reads a credential the way every admin-family gate
// always has: the dedicated header first, then a bearer. The static and the
// named admin check both read through it, so they can never see different
// credentials in one request.
func presentedCredential(r *http.Request, dedicatedHeader string) string {
	if got := strings.TrimSpace(r.Header.Get(dedicatedHeader)); got != "" {
		return got
	}
	return bearerToken(r.Header.Get("Authorization"))
}

// namedToken classifies a presented credential against the named-token store.
// It never logs: whether a refusal is worth a line depends on whether the
// request was refused at all, which only the gate knows
// (logNamedTokenRefusal).
func (s Server) namedToken(presented string) accesstoken.Result {
	if s.AccessTokens == nil {
		return accesstoken.Result{Verdict: accesstoken.VerdictUnknown}
	}
	return s.AccessTokens.Check(presented)
}

// logNamedTokenRefusal names the holder of a real named token that a gate has
// just REFUSED: revoked, expired, or an admin token on the public listener.
// Gates call it only on their refusal path, so a request some other grant let
// through (an open gate, loopback) never logs a refusal. Never the secret.
func (s Server) logNamedTokenRefusal(result accesstoken.Result) {
	reason := string(result.Verdict)
	switch {
	case result.Verdict == accesstoken.VerdictRevoked, result.Verdict == accesstoken.VerdictExpired:
	case result.Verdict == accesstoken.VerdictValid && s.publicSurface && !s.PublicAdmin &&
		result.Token.Role == accesstoken.RoleAdmin:
		reason = "admin_token_on_public_listener"
	default:
		return
	}
	s.logTokenRefused(result.Token, reason)
}

// logTokenRefused is logNamedTokenRefusal's line, for a gate that knows the
// reason itself.
func (s Server) logTokenRefused(token accesstoken.Token, reason string) {
	if s.Logger != nil {
		s.Logger.Warn("access token refused", "caller", token.Name,
			"role", string(token.Role), "reason", reason,
			"expires_at", token.ExpiresAt)
	}
}

// staticCredentialUseInterval is how often a request made with a STATIC token
// outside the proxy path is logged. The proxy path logs every request with
// caller=; the roster reads and admin requests the static tokens still make
// (the peer link, sr) would otherwise never show, and "caller=static:*
// has stopped appearing" is how an operator knows a static token can go.
const staticCredentialUseInterval = time.Hour

// logAdminCredentialUse records an admin request by the credential it
// presented: every request made with a named token, by name, and one an hour
// made with the static admin token.
func (s Server) logAdminCredentialUse(r *http.Request) {
	if s.Logger == nil {
		return
	}
	c := s.pageCaller(r)
	if c.admin && c.role != "" {
		attrs := []any{"caller", c.label, "method", r.Method, "path", r.URL.Path, "remote_addr", clientRemoteIP(r)}
		if s.publicSurface {
			// Only public_admin gets a named admin token this far on the
			// public listener (PATCHES §43.1). Every such call is logged, and
			// says where it came in.
			attrs = append(attrs, "listener", "public")
		}
		s.Logger.Info("admin request by access token", attrs...)
		return
	}
	if c.by&adminToken != 0 &&
		s.AccessTokens.ShouldLog("admin-use:"+callerStaticAdmin, staticCredentialUseInterval) {
		s.Logger.Info("admin request by static token", "caller", callerStaticAdmin,
			"method", r.Method, "path", r.URL.Path, "remote_addr", clientRemoteIP(r),
			"sampled", "hourly")
	}
}

// proxyCaller is the proxy gate: whether r may spend the pool, and on whose
// credential. localProxyAuthorized is its boolean.
//
// An administrator may do what a client may. A named token is identified before
// the place is asked, so that the log names it: where no token is needed
// (needsNoToken), a bad one changes nothing.
//
// Whoever refuses the request on its word asks this, since it names the caller in the log. One that passes the request on asks turnCaller.
func (s Server) proxyCaller(r *http.Request) (requestCaller, bool) {
	c, ok := s.turnCaller(r)
	switch {
	case ok:
		return c, true
	case c.role == accesstoken.RoleAdmin && s.PublicAdmin:
		s.logTokenRefused(c.named.Token, "admin_token_spends_privately_only")
	default:
		s.logNamedTokenRefusal(c.named)
	}
	if c.named.Verdict == accesstoken.VerdictRevoked || c.named.Verdict == accesstoken.VerdictExpired {
		progressOf(r.Context()).isLetDown() // by the person who ended the token, which another build refuses too
	}
	return requestCaller{}, false
}

// turnCaller is proxyCaller without a word in the log. Of a caller who may not, it says whose token was shown.
func (s Server) turnCaller(r *http.Request) (requestCaller, bool) {
	shown := bearerToken(r.Header.Get("Authorization"))
	c := s.who(r, shown)
	switch {
	case c.by&(proxyToken|adminToken) != 0:
		return c, true
	case s.showsMachineToken(r, shown):
		return requestCaller{label: callerThisMachine, place: c.place}, true
	case c.named.Verdict == accesstoken.VerdictUnknown:
		c = s.withName(r, c, s.clientOfAnotherBox(r.Context(), shown))
	}
	switch {
	// An administrator's token is refused at the public address, with
	// public_admin too: that opens the admin routes to it (pageCaller), and one
	// in a client's config must not work there quietly.
	// One for imports pays for no turn anywhere.
	case c.role != "" && c.role != accesstoken.RoleImport && !(c.place == atPublic && c.role == accesstoken.RoleAdmin):
		return c, true
	case s.needsNoToken(r):
		return requestCaller{label: callerOpen, place: c.place}, true
	}
	return c, false
}

// accountSelectorHeaders are the request headers that pin a turn to a named
// pooled account, or prefer one: the forced selector, the peer's hard target
// (§31) and the soft preference. Pinning answers "does this account exist?"
// -- a 409 unknown_account for a guess, a 200 for a member -- and chooses whose
// subscription pays, so none of them is a membership caller's to send.
var accountSelectorHeaders = []string{
	"X-Subrouter-Account-ID",
	"X-Subrouter-Account",
	remotePoolTargetAccountHeader,
	"X-Subrouter-Preferred-Account-ID",
}

// dropAccountSelectors removes every account selector from a membership
// caller's request, so it gets the pool's own pick. Dropped rather than
// refused: `sr` launchers send a preference by default, and the answer to
// "which account?" is still "whichever the pool chooses".
func dropAccountSelectors(header http.Header) {
	for _, name := range accountSelectorHeaders {
		header.Del(name)
	}
}

// servingAccountHidden reports whether r's caller must not learn which pooled
// account or peer served it: a membership token spends the pool and nothing
// else (PATCHES §43). A Codex account's ID is its email, and a caller that
// varied its session could otherwise collect the roster one response at a
// time.
func servingAccountHidden(r *http.Request) bool {
	if r == nil {
		return false
	}
	caller, turn := callerIn(r), relayTurnOf(r.Context())
	return caller.role == accesstoken.RoleMembership || turn != nil && turn.hide
}

// hideServingAccount drops, for a membership caller, the response headers that
// name the pooled account or the peer that served the request. Every site that
// stamps them calls it after stamping: HTTP and websocket, served here or
// relayed from a peer. A peer daemon never presents a membership token (it
// needs the roster, which membership cannot read): it presents a peer token
// (PATCHES §43.1) or a static one, and keeps both its selectors and these
// headers, so the forwarding side's own use of them is unaffected.
func hideServingAccount(r *http.Request, header http.Header) {
	if servingAccountHidden(r) {
		header.Del(subrouterAccountHeader)
		header.Del(subrouterPeerHeader)
		header.Del(claudeOrganizationHeader)
	}
}

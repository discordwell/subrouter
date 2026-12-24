package proxy

import (
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
)

// handleAccountsAdmin serves the admin-gated /_subrouter/accounts route. DELETE
// lives here and ONLY here: the public listener reaches this path with the proxy
// token, which every pooled caller holds, and that token must never be able to
// destroy an account. With --public-admin (PATCHES §43.1) the public listener
// also serves this handler, to named admin-role tokens only
// (publicAdminOrPublic); every other public caller still gets
// handleAccountsPublic, which is read-only.
//
// Removal previously had no route at all on this code path -- handleTenantAccountDelete
// exists but is reachable only through tenantScopedHandler, which is built per
// resolved tenant, and a single-tenant box has none. So `DELETE /_subrouter/accounts/x`
// 404'd with a valid admin token and the only way to drop an account was editing
// claude.json over a root shell.
//
// The handler calls reloadAccounts so the removal is reflected and rescored
// immediately. That is NOT what keeps /_subrouter/accounts honest -- reads go
// through accountListSnapshotContext, which already reloads when the disk
// generation changes, and a test with the reload removed still saw the account
// disappear from the listing. Do not describe this call as the fix for a stale
// in-memory registry; it makes the effect immediate and deterministic, nothing
// more.
// requireAccountsAuth splits authorization on /_subrouter/accounts by method.
//
// GET stays admin-only: the listing carries every pooled account's identity and
// spend, and the existing separation test pins that the account-import token
// cannot read it.
//
// DELETE also accepts the account-import token, so ONE narrow key can add
// (account-import) and remove accounts without being able to enumerate them.
// Combined with the fact that no route anywhere returns a credential, that key
// manages pool membership without any path to take a credential off the box --
// which is the whole point: a duplicate account is resolved by deleting the
// box's copy, never by moving the secret back.
func (s Server) requireAccountsAuth(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			s.requireAccountImportAuth(next)(w, r)
			return
		}
		s.requireAdmin(next)(w, r)
	}
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// clientRemoteIP returns the authoritative source IP for request attribution:
// the socket peer (RemoteAddr) host with the port stripped. subrouter is reached
// directly on the tailnet with no trusted proxy in front, so X-Forwarded-For is
// deliberately ignored (a caller could spoof it to frame another device); the
// socket peer cannot be forged. On the tailnet this maps to a device via
// `tailscale status`.
func clientRemoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// requireAdminOrPeerRead is requireAdmin for usage-status, which a named PEER
// token may also GET on the private listener (PATCHES §128), as it may on the
// public one (§43.1, requireProxyToken): it is what the peer's daemon ranks
// this pool on, and what tells it which peer holds a pinned account (§127). A
// daemon published through a relay has no public listener, so every caller
// arrives on this one. Browser fetch metadata is checked first, as for any
// admin read. The token is checked without proxyCaller, whose refusals log:
// anything but a peer token falls through to requireAdmin untouched. The public
// listener keeps its own gate (requireProxyToken).
func (s Server) requireAdminOrPeerRead(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	admin := s.requireAdmin(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.publicSurface && r.Method == http.MethodGet && adminBrowserSignalsAllowed(r) {
			if got := bearerToken(r.Header.Get("Authorization")); got != "" {
				if named := s.namedToken(got); named.Verdict == accesstoken.VerdictValid && named.Token.Role == accesstoken.RolePeer {
					s.logRosterRead(named.Token.Name, r)
					next(w, r)
					return
				}
			}
		}
		admin(w, r)
	}
}

func (s Server) requireAdmin(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// No up-front rejection (upstream #374's first lines, which git
		// spliced back in): authorizeAdmin runs the same checks first on the
		// private listener, and the public listener must answer a flat 401.
		if s.authorizeAdmin(r) {
			next(w, r)
			return
		}
		// authorizeAdmin is the whole decision; this only picks the status. A
		// request refused for its browser metadata or its Host gets 403 and
		// the reason, because a token would not help it and "admin token
		// required" would send whoever hit it looking in the wrong place. The
		// public listener's copy keeps the flat 401: it is admin to nobody, and
		// there is nothing on it to diagnose.
		if !s.publicSurface {
			if reason := s.adminRequestRejection(r); reason != "" {
				http.Error(w, reason, http.StatusForbidden)
				return
			}
		}
		http.Error(w, "admin token required", http.StatusUnauthorized)
	}
}

// adminRequestRejection reports why an admin request is refused before any
// credential is considered, or "" when it may go on to authorization. Ported
// from upstream manaflow-ai/subrouter #374 (f4c6f99), PATCHES §29.
//
// The admin surface is for command-line clients and the same-origin pages
// the daemon serves (the dashboard and the pool board). The laptop daemon
// listens on 127.0.0.1:31415 and trusts every loopback peer, and the owner's
// browser IS a loopback peer, whichever page it is showing. Before this, any
// page could blind-POST rate-limit-reset?all=true (redeeming every cooked
// account's reset credit, which does not come back), drain the
// daemon, unpin every session on the board, or mint a tenant key -- a no-cors
// request needs no response to do that. A page that DNS-rebinds its own name
// to 127.0.0.1 could also READ the admin surface (sessions, accounts, usage),
// because to the browser that is same-origin.
//
// Two checks close those, and they are deliberately independent:
//
//   - Browser fetch metadata, on every admin request whatever authorizes it.
//     A request the browser labels cross-site, or whose Origin is not its own
//     Host, is refused. The sr CLI, srq,
//     the peer fallthrough client and every SDK send neither header, so they
//     are unaffected.
//   - The Host header, only where loopback position is the credential. A
//     rebinding page is same-origin, so it carries clean metadata; the one
//     thing it cannot fake is the name it reached us by. A loopback peer must
//     name a loopback host or the configured public host.
//
// The Host check is waived where the request proves more than position: the
// admin token, a store-handshake connection (a same-machine secret), or a
// tenant-scoped server, which the MultiTenant router reaches only after
// validating the tenant key. None of those is ambient authority a page can
// borrow, and demanding a loopback Host of them would only break a loopback
// reverse proxy in front of a hosted deployment.
func (s Server) adminRequestRejection(r *http.Request) string {
	if !adminBrowserSignalsAllowed(r) {
		return "cross-site admin request rejected"
	}
	if isLoopbackRemote(r.RemoteAddr) &&
		!s.tenantControlAuthorized &&
		!localDataConnectionAuthorized(r) &&
		!s.loopbackAdminHostAllowed(r.Host) &&
		!s.matchesConfiguredAdminToken(r) {
		return "admin request host must be a loopback address"
	}
	return ""
}

// adminBrowserSignalsAllowed accepts requests that carry no browser fetch
// metadata (CLI and SDK clients) and browser requests that are same-origin or
// user-initiated (Sec-Fetch-Site "none": typed in, bookmarked). Any other
// Sec-Fetch-Site value -- including "same-site", which is every other port on
// 127.0.0.1 -- or an Origin that does not match the request's own Host, is
// refused. An Origin of "null" (sandboxed frames, some redirects) is refused
// too: it names no site that could be checked.
func adminBrowserSignalsAllowed(r *http.Request) bool {
	if adminPageNavigation(r) {
		return true
	}
	if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site != "" &&
		site != "same-origin" && site != "none" {
		return false
	}
	if values := r.Header.Values("Origin"); len(values) > 0 {
		if len(values) != 1 {
			return false
		}
		origin, err := url.Parse(strings.TrimSpace(values[0]))
		if err != nil || origin.Host == "" || (origin.Scheme != "http" && origin.Scheme != "https") {
			return false
		}
		if !strings.EqualFold(origin.Host, r.Host) {
			return false
		}
	}
	return true
}

// adminPageNavigation reports a top-level GET navigation to one of the two
// read-only admin PAGES, such as following a link to the board from chat.
// Upstream (as dashboardNavigation) exempts /_subrouter/dashboard only; this
// fork also serves the pool board at /_subrouter/pool and links it the same
// way.
//
// Safe because a navigation's response goes to the user's tab, never to the
// linking site, and both handlers only render: the board is a static document
// and the dashboard a template over data the owner is already entitled to.
// Everything either page does next -- pool.json, pin, unpin, prune, the
// transcript links -- is its own same-origin request and passes the ordinary
// checks. The exemption is narrow on purpose: GET/HEAD, those two exact paths,
// mode navigate, destination document. A form POST, a fetch, an iframe or a
// navigation to any other admin path is still refused, and the Host check
// still applies, so a rebinding page gains nothing from it.
func adminPageNavigation(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		(r.URL.Path == "/_subrouter/dashboard" || r.URL.Path == "/_subrouter/pool") &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")), "navigate") &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest")), "document")
}

// loopbackAdminHostAllowed reports whether a Host header names this machine's
// loopback interface (localhost, 127.0.0.0/8, ::1) or the configured public
// host. Only the name is compared: a rebinding page reaches our port under its
// own name (evil.example:31415), so the port is ours either way and says
// nothing. An empty Host (an HTTP/1.0 client) is accepted because browsers
// always send one.
func (s Server) loopbackAdminHostAllowed(hostHeader string) bool {
	hostname := normalizedHostname(hostHeader)
	if hostname == "" {
		return strings.TrimSpace(hostHeader) == ""
	}
	if hostname == "localhost" {
		return true
	}
	if ip := net.ParseIP(hostname); ip != nil && ip.IsLoopback() {
		return true
	}
	if public := strings.TrimSpace(s.PublicURL); public != "" {
		if parsed, err := url.Parse(public); err == nil && parsed.Hostname() != "" &&
			hostname == normalizedHostname(parsed.Host) {
			return true
		}
	}
	return false
}

// normalizedHostname lowercases a Host header and strips its port, IPv6
// brackets and a trailing root dot, so "LOCALHOST.:31415" and "[::1]:31415"
// compare as the names they are.
func normalizedHostname(hostHeader string) string {
	host := strings.TrimSpace(hostHeader)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// trustedLoopbackAdminRequest reports whether a request is authorized purely
// by arriving over loopback, after the browser-origin and Host checks. It is
// for the gates that grant loopback on their own terms rather than through
// authorizeAdmin: the session-lease admin and the MultiTenant reload hook.
// The Host is checked again here because adminRequestRejection waives it for a
// token-bearing request, and these callers are asking about position alone.
func (s Server) trustedLoopbackAdminRequest(r *http.Request) bool {
	return s.loopbackPeer(r) && s.adminRequestRejection(r) == "" &&
		s.loopbackAdminHostAllowed(r.Host)
}

// requireProxyToken gates a route on the SPEND credential rather than the admin
// one.
//
// This is what makes stats readable on the public listener without putting an
// admin token on the internet. The two credentials are deliberately different
// powers: the proxy token spends the pool and reads what the pool looks like;
// the admin token enumerates, drains, imports and mints, and is a strict
// superset -- matchesConfiguredAdminToken opens this gate too. A surface that
// accepted the admin token as its ONLY credential would therefore be inviting
// the more powerful secret onto the wire for no extra capability.
//
// It needs a CONFIGURED proxy token. localProxyAuthorized opens for everyone
// when none is set -- right for the local spend path, wrong for the account
// roster on a listener the internet reaches. serve already refuses
// --public-addr without a proxy token; this keeps the roster closed even for a
// PublicHandler built some other way.
//
// A named MEMBERSHIP token passes the proxy gate and is refused here with 403
// (PATCHES §43): it spends the pool and nothing else, and the roster is the
// leak the static token has. A named PEER token (§43.1) reads the route only
// where peerMayRead says so -- usage-status, which its daemon ranks this pool
// on -- and is refused /_subrouter/accounts with 403. A named admin token
// never passes here: the proxy gate refuses it on this listener whatever
// --public-admin says, and with --public-admin the route's admin handler
// serves it instead (publicAdminOrPublic). Everything that opened this gate before still does,
// and a read is logged once an hour per caller -- the peer link polls this,
// and it is the one static-token use no proxy request line shows.
func (s Server) requireProxyToken(next func(http.ResponseWriter, *http.Request), peerMayRead bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(s.LocalProxyToken) != "" {
			if caller, ok := s.proxyCaller(r); ok {
				refusal := ""
				switch {
				case caller.role == accesstoken.RoleMembership:
					refusal = "a membership access token spends the pool; it cannot read the account roster"
				case caller.role == accesstoken.RolePeer && !peerMayRead:
					refusal = "a peer access token spends the pool and reads usage-status; it cannot list the accounts"
				}
				if refusal != "" {
					// A client configured with the wrong token polls this
					// every few seconds; one line a minute per name says it.
					if s.Logger != nil && s.AccessTokens.ShouldLog("roster-refused:"+caller.label, time.Minute) {
						s.Logger.Info("access token refused the account roster", "caller", caller.label,
							"role", string(caller.role), "path", r.URL.Path, "remote_addr", clientRemoteIP(r))
					}
					http.Error(w, refusal, http.StatusForbidden)
					return
				}
				s.logRosterRead(caller.label, r)
				next(w, r)
				return
			}
		}
		http.Error(w, "proxy token required", http.StatusUnauthorized)
	}
}

// logRosterRead records a public roster read by a credential that is not
// admin (the static proxy token, a named peer token) once an hour per caller:
// the peer link polls it, and it is the one use of those credentials no proxy
// request line shows.
func (s Server) logRosterRead(caller string, r *http.Request) {
	if s.Logger != nil && s.AccessTokens.ShouldLog("roster-read:"+caller, staticCredentialUseInterval) {
		s.Logger.Info("account roster read", "caller", caller,
			"path", r.URL.Path, "remote_addr", clientRemoteIP(r), "sampled", "hourly")
	}
}

// requireLoopback is the same gate handleReloadAccounts applies inline, as a
// wrapper. A bearer token proves possession of a secret; it
// does not prove the caller is sitting at this machine, and these handlers
// mutate state the local daemon reads on every proxied request.
func (s Server) requireLoopback(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.loopbackPeer(r) {
			http.Error(w, "this control is only available from loopback", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (s Server) requireAccountImportAuth(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.publicSurface {
			// On the public listener (mounted only with --public-admin,
			// PATCHES §43.1) the import gate is the admin gate and nothing
			// more: a named admin-role token that passes the browser checks.
			// None of the grants below applies there -- the static tokens are
			// blanked on this copy, the tailnet authorizer and the handshake
			// mark are stripped, and no tenant is routed here -- and asking
			// only publicAdminGranted keeps it that way.
			if s.publicAdminGranted(r) {
				s.logAdminCredentialUse(r)
				next(w, r)
				return
			}
			s.logNamedTokenRefusal(s.namedToken(presentedCredential(r, adminTokenHeader)))
			http.Error(w, "protected account import credential required", http.StatusUnauthorized)
			return
		}
		if s.tenantAccountImportAuthorized {
			next(w, r)
			return
		}
		if localDataConnectionAuthorized(r) {
			next(w, r)
			return
		}
		if s.matchesConfiguredAccountImportToken(r) || s.matchesConfiguredAdminToken(r) {
			s.logAdminCredentialUse(r)
			next(w, r)
			return
		}
		if identity, ok := s.authorizeTailnet(r); ok {
			// Name who onboarded an account. A tailnet identity is the one
			// thing a shared token could never tell us.
			if s.Logger != nil {
				s.Logger.Info("account import authorized by tailnet identity", "peer", identity.String())
			}
			next(w, r)
			return
		}
		s.logNamedTokenRefusal(s.namedToken(presentedCredential(r, adminTokenHeader)))
		http.Error(w, "protected account import credential required", http.StatusUnauthorized)
	}
}

func (s Server) matchesConfiguredAccountImportToken(r *http.Request) bool {
	if s.publicSurface {
		// A static secret, like the admin token: never a credential on the
		// public listener, where --public-admin admits named admin tokens
		// alone (PATCHES §43.1).
		return false
	}
	return matchesConfiguredBearerToken(r, s.AccountImportToken, "X-Subrouter-Account-Import-Token")
}

// matchesConfiguredAdminToken is the static admin token, or an active
// admin-role named token on the private listener (PATCHES §43). Every admin
// gate reaches a token through here, so this one edit is what makes a named
// admin token admin.
func (s Server) matchesConfiguredAdminToken(r *http.Request) bool {
	if matchesConfiguredBearerToken(r, s.AdminToken, adminTokenHeader) {
		return true
	}
	_, ok := s.namedAdminToken(r)
	return ok
}

// adminTokenHeader is the dedicated header the admin token may ride in
// instead of a bearer.
const adminTokenHeader = "X-Subrouter-Admin-Token"

func matchesConfiguredBearerToken(r *http.Request, configuredToken, dedicatedHeader string) bool {
	token := strings.TrimSpace(configuredToken)
	if token == "" {
		return false
	}
	got := presentedCredential(r, dedicatedHeader)
	return len(got) == len(token) && subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// authorizeAdmin is every admin grant: requireAdmin, tenant CRUD
// (MultiTenant.handleTenantAdmin) and the session-lease gate all ask it. So it
// is also where an admin request is logged by the credential it presented
// (PATCHES §43): a named token by name every time, the static admin token once
// an hour. A refusal of a revoked, expired or misplaced named token is logged
// by name here too, and only when the answer is no.
func (s Server) authorizeAdmin(r *http.Request) bool {
	if !s.adminGranted(r) {
		s.logNamedTokenRefusal(s.namedToken(presentedCredential(r, adminTokenHeader)))
		return false
	}
	s.logAdminCredentialUse(r)
	return true
}

func (s Server) adminGranted(r *http.Request) bool {
	if s.publicSurface {
		// Nothing is admin on the internet-facing listener: not loopback (a
		// relay on the box presents 127.0.0.1), not a store-handshake
		// connection, and above all not the tokenless fallback below, which
		// would read PublicHandler's blanked AdminToken as "none configured".
		// With --public-admin, a named admin-role token is, and nothing else
		// (PATCHES §43.1).
		return s.publicAdminGranted(r)
	}
	// Browser metadata and the loopback Host check run before every grant
	// below, including the tenant delegation and the tokenless fallback: a
	// cross-site page must not borrow ANY of them (PATCHES §29). After
	// publicSurface, so the public listener's answer stays a flat no.
	if s.adminRequestRejection(r) != "" {
		return false
	}
	if s.tenantControlAuthorized {
		// The MultiTenant router validated the tenant key before routing here,
		// and only the tenant-visible control paths are routed here at all.
		return true
	}
	// A store handshake proves the caller shares this machine's account store
	// and marks only its own connection. PublicHandler masks that mark, so it
	// can never authorize anything on the public listener.
	if localDataConnectionAuthorized(r) {
		return true
	}
	if isLoopbackRemote(r.RemoteAddr) {
		// adminRequestRejection above already refused a loopback peer naming
		// a foreign Host without the admin token, so what reaches here is a
		// local client that named this machine.
		return true
	}
	if _, ok := s.authorizeTailnet(r); ok {
		return true
	}
	if s.TailnetAuth != nil {
		// Tailnet identity is this server's configured mechanism, so a caller it
		// does not recognize gets only the token path. Falling through to the
		// unsecured legacy default would make enabling authentication widen
		// access to anything that can route to the port.
		return s.matchesConfiguredAdminToken(r)
	}
	if strings.TrimSpace(s.AdminToken) == "" {
		// Upstream's tokenless fallback (owner decision 8, 2026-09 merge round
		// 2): preserve explicitly unsecured legacy/local configurations, but
		// never let a scoped import token become the only barrier around
		// remote admin APIs. It applies to the PRIVATE handler only --
		// publicSurface returns above, and even with --public-admin its answer
		// there is publicAdminGranted -- so it cannot expose
		// drain/import/delete to the internet.
		// A named admin token (PATCHES §43) is admin here too, including when
		// the import token closes the fallback.
		return strings.TrimSpace(s.AccountImportToken) == "" || s.matchesConfiguredAdminToken(r)
	}
	return s.matchesConfiguredAdminToken(r)
}

func (s Server) localProxyAuthorized(r *http.Request) bool {
	_, ok := s.proxyCaller(r)
	return ok
}

// bearerMatches compares in constant time and treats an unset expectation as no
// match, so an empty AdminToken can never turn into a wildcard.
func bearerMatches(got, want string) bool {
	if want == "" {
		return false
	}
	return len(got) == len(want) &&
		subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

package proxy

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// serverRoute is one mounted path plus the single fact that decides whether the
// PUBLIC listener may serve it.
//
// The visibility lives in the route table rather than in the listener because it
// has to FAIL CLOSED: `public` defaults to false, so a route added later without
// anyone thinking about exposure is private automatically. The opposite default
// -- a denylist of admin paths -- leaks the first route somebody forgets, and
// the leak is silent.
type serverRoute struct {
	pattern string
	handler http.Handler
	// public marks a route the internet may reach. The admin surface is not
	// merely gated on the public listener, it is NOT MOUNTED there, because
	// authorizeAdmin short-circuits on loopback before any token check and
	// gating that correctly is a far weaker guarantee than not serving it. The
	// one exception is the owner's opt-in, public_admin (PATCHES §43.1):
	// then the routes marked publicAdmin below are mounted too, and only a
	// named admin-role token opens them.
	public bool
	// publicHandler serves this route on the PUBLIC listener when it needs a
	// different gate there than it uses privately.
	//
	// Stats are the case: privately they sit behind requireAdmin, which is
	// convenient because loopback already satisfies it. Publicly they must sit
	// behind the PROXY token instead -- the admin token is a strict superset
	// that also drains, imports and mints, so accepting it as the credential
	// for a read would put the more powerful secret on the wire for no extra
	// capability.
	publicHandler http.Handler
	// describesDaemon marks a public route whose body reports the daemon's
	// CONFIGURATION (health: auth mode, account-import state). PublicHandler
	// serves such a route from the configured server rather than from its
	// credential-stripped copy, which would misreport a token-protected box as
	// auth "open" with account import "disabled".
	describesDaemon bool
	// publicAdmin marks a PRIVATE admin route that the public listener also
	// mounts when serve runs with public_admin (PATCHES §43.1), served by
	// the public copy's handler, so only a named admin-role token opens it.
	// An allowlist: a route added to the table is NOT publicly administrable
	// until someone marks it. Never set on a route whose gate grants on
	// network position (loopback-only controls, the session-lease gate), on
	// a self-authenticating or unauthenticated one, or on one that relays a
	// peer's roster. On a public route with a publicHandler it means a named
	// admin token is served by handler, and every other caller by
	// publicHandler as before.
	publicAdmin bool
}

// routeTable is the single definition of what this daemon serves and to whom.
// Handler and PublicHandler both build from it, so the two listeners cannot
// drift into disagreeing about which surface a path belongs to.
//
// Every route added here is PRIVATE unless it says public:true. That includes
// the routes merged from upstream (cutover-challenge,
// qwen-console, azure-codex-cost):
// upstream mounts them on a flat mux, and pasting that mux in place of this
// table would silently drop the fail-closed default for the whole surface.
func (s Server) routeTable() []serverRoute {
	fn := func(pattern string, h http.HandlerFunc, public bool) serverRoute {
		return serverRoute{pattern: pattern, handler: h, public: public}
	}
	// admin is a PRIVATE admin route that public_admin also mounts on the
	// public listener (serverRoute.publicAdmin). Everything else private stays
	// off that listener whatever the flag says.
	admin := func(pattern string, h http.HandlerFunc) serverRoute {
		return serverRoute{pattern: pattern, handler: h, publicAdmin: true}
	}
	routes := []serverRoute{
		fn("/internal/v1/session-leases", s.requireSessionLeaseAdmin(s.handleSessionLeases), false),
		fn("/internal/v1/session-leases/", s.requireSessionLeaseAdmin(s.handleSessionLease), false),
		// Liveness is public: a peer must be able to tell "unreachable" from
		// "up but refusing me" without holding a credential. Both listeners
		// serve upstream's full body -- auth mode, account-import state,
		// fallback endpoint names and (on request) store and shadow
		// attestation proofs. Owner decision 6 (2026-09 merge, round 2): what
		// this tells the internet about the box is acceptable, and a client
		// reaching the box by its public URL reads account_import from here.
		{
			pattern:         "/_subrouter/health",
			handler:         http.HandlerFunc(s.handleHealth),
			public:          true,
			describesDaemon: true,
		},
		fn("/_subrouter/ready", s.handleReady, true),
		// stream-stats is unauthenticated but NOT public -- it reports dropped
		// stream counts, which is operational detail the internet has no claim
		// to.
		fn("/_subrouter/stream-stats", s.handleStreamStats, false),
		admin("/_subrouter/drain", s.requireAdmin(s.handleDrain)),
		admin("/_subrouter/drain-status", s.requireAdmin(s.handleDrainStatus)),
		fn(SettingsPath, s.requireAdmin(s.handleSettings), false),
		admin("/_subrouter/resume", s.requireAdmin(s.handleResume)),
		// STATS. Readable publicly with the SPEND credential, because a peer has
		// to see capacity to be rankable at all -- the cross-pool ranking reads usage-status,
		// and without it a publicly-reached peer is invisible to the scheduler
		// and would simply never be chosen. Privately these keep requireAdmin,
		// so loopback tooling (srq, the board) is unchanged.
		//
		// A named PEER token (PATCHES §43.1) reads usage-status, the roster
		// its daemon ranks this pool on, here on the public listener, and
		// never /_subrouter/accounts. Privately it is not admin, so both stay
		// closed to it there, as they are to the static proxy token. With
		// public_admin, a named admin token on the public listener is served
		// by the admin handler (publicAdmin).
		{
			pattern:       "/_subrouter/accounts",
			handler:       s.requireAccountsAuth(s.handleAccountsAdmin),
			public:        true,
			publicHandler: s.requireProxyToken(s.handleAccountsPublic, false),
			publicAdmin:   true,
		},
		admin("/_subrouter/account-status", s.requireAdmin(s.handleAccountStatus)),
		{
			pattern:       "/_subrouter/usage-status",
			handler:       s.requireAdminOrPeerRead(s.handleUsageStatus),
			public:        true,
			publicHandler: s.requireProxyToken(s.handleUsageStatus, true),
			publicAdmin:   true,
		},
		// What each account gave and what was done with it, for `sr stats`: behind the same gates as usage-status, since a
		// box is read over the same link and with the same token.
		{
			pattern:       AccountLedgerPath,
			handler:       s.requireAdminOrPeerRead(s.handleAccountLedger),
			public:        true,
			publicHandler: s.requireProxyToken(s.handleAccountLedger, true),
			publicAdmin:   true,
		},
		// The other boxes ask what this one offers a session, place it here and ask
		// whose it is (PATCHES §153). Public, because the boxes' link is the public
		// listener; handoverAllowed is the gate.
		fn(offerPath, s.saysWho(s.handleOffer), true),
		fn(placePath, s.saysWho(s.handlePlace), true),
		fn(whosePath, s.saysWho(s.handleWhose), true),
		fn(clientTokensPath, s.handleClientTokens, true),
		admin("/_subrouter/qwen-console", s.requireAccountImportAuth(s.handleQwenConsoleImport)),
		admin("/_subrouter/rate-limit-reset", s.requireAdmin(s.handleRateLimitReset)),
		admin("/_subrouter/reset-credits", s.requireAdmin(s.handleResetCredits)),
		// Spends a Claude account's one saved usage-limit reset (PATCHES §46).
		// Admin-gated as rate-limit-reset is. Marked publicAdmin since §46.9
		// (owner decision 2026-09-30, "make them work over public admin"):
		// with public_admin on, a NAMED admin-role token claims through the
		// public listener too, behind the same gate, rate limiter and by-name
		// log as every other public admin route; static admin/import tokens,
		// loopback and tailnet identity are refused there. With the flag off
		// it is private, as before.
		admin(ClaudeResetPath, s.requireAdmin(s.handleClaudeReset)),
		// The same people may put an account first.
		admin(FirstPath, s.requireAdmin(s.handleFirst)),
		fn("/_subrouter/reload-accounts", s.requireAdmin(s.handleReloadAccounts), false),
		admin("/_subrouter/account-import", s.requireAccountImportAuth(s.handleAccountImport)),
		admin("/_subrouter/sessions", s.requireAdmin(s.handleSessions)),
		fn("/_subrouter/cutover-challenge", s.requireAdmin(s.handleCutoverChallenge), false),
		fn("/_subrouter/dashboard", s.requireAdmin(s.handleDashboard), false),
		// Switchboard. The two reads are admin-gated like every other read, which
		// on this daemon means loopback authorizes a browser for free. The three
		// writes take the same loopback-only gate
		// handleReloadAccounts uses: they rewrite sessions.json, which the daemon
		// re-reads on every proxied request, and that is not something a bearer
		// token from across the tailnet should be able to do.
		fn("/_subrouter/pool", s.requireAdmin(s.handlePoolPage), false),
		fn("/_subrouter/pool.json", s.requireAdmin(s.handlePoolData), false),
		fn("/_subrouter/pool/pin", s.requireAdmin(s.requireLoopback(s.handlePoolPin)), false),
		fn("/_subrouter/pool/unpin", s.requireAdmin(s.requireLoopback(s.handlePoolUnpin)), false),
		fn("/_subrouter/pool/prune", s.requireAdmin(s.requireLoopback(s.handlePoolPrune)), false),
		// Every peer's usage body as this daemon's peer link last read it, for
		// `sr status` when the box's own address is out of reach (PATCHES §32).
		// Loopback on top of admin: it relays another daemon's roster, read
		// with a peer credential the caller never presented, so this daemon's
		// admin token from across the tailnet must not be a way to read it.
		fn(PeersUsageStatusPath, s.requireAdmin(s.requireLoopback(s.handlePeersUsageStatus)), false),
		// The names those peers hold, for tab completion: loopback for the
		// same reason.
		fn(PeerAccountNamesPath, s.requireAdmin(s.requireLoopback(s.handlePeerAccountNames)), false),
		// Transcripts are every session's request and response bodies: admin
		// on the private listener only, and NOT marked publicAdmin, so
		// public_admin never mounts them on :31416 (the owner's package
		// when he turned the opt-in on, PATCHES §43.2). A named admin token
		// that leaks off the tailnet reads no conversation.
		fn("/_subrouter/transcripts", s.requireAdmin(s.handleTranscriptList), false),
		fn("/_subrouter/transcripts/", s.requireAdmin(s.handleTranscriptDetail), false),
		admin("/_subrouter/bedrock-cost", s.requireAdmin(s.handleBedrockCost)),
		admin("/_subrouter/azure-codex-cost", s.requireAdmin(s.handleAzureCodexCost)),
		// Routes merged from upstream after 1f9bf38 (2026-11 merge). All
		// PRIVATE and none publicAdmin: the opt-in public admin surface is an
		// allowlist the owner extends route by route (PATCHES §43.1).
		// traffic is request outcome counts, client versions and account
		// hashes (#428), for an admin or this machine (PATCHES §120).
		fn("/_subrouter/traffic", s.requireAdmin(s.handleTraffic), false),
		fn("/_subrouter/claude-key-credit", s.requireAdmin(s.handleClaudeKeyCredit), false),
		// Transcript analytics stay with the transcripts: private only
		// (PATCHES §43.2).
		fn("/_subrouter/transcript-stats", s.requireAdmin(s.handleTranscriptStats), false),
		fn("/_subrouter/token-usage", s.requireAdmin(s.handleTokenUsage), false),
		fn(ErrorEventsPath, s.requireAdmin(s.handleErrorEvents), false),
		fn("/_subrouter/device-usage", s.requireAdmin(s.handleDeviceUsage), false),
		// The pool's burn (PATCHES §92.2) and its budgets (§146.2): private
		// and admin-gated, as pool.json is, since they relay every peer's
		// accounts.
		fn(UsageBurnPath, s.requireAdmin(s.handleUsageBurn), false),
		fn(BudgetPath, s.requireAdmin(s.handleBudget), false),
		// Loopback, as PeersUsageStatusPath: it tells what other daemons know.
		fn(ChatPath, s.requireAdmin(s.requireLoopback(s.handleChat)), false),
		fn(ChatLinePath, s.requireAdmin(s.requireLoopback(s.handleChatLine)), false),
		// Unlisted /_subrouter/* must 404 rather than fall through to the
		// catch-all proxy handler below.
		fn("/_subrouter/", http.NotFound, false),
	}
	if s.Bedrock != nil && !s.RequireSessionLease {
		// Private: /bedrock/ is reached by the local `sr claude-aws` launcher,
		// never by a forwarding peer, so it stays off the public surface.
		routes = append(routes, serverRoute{pattern: "/bedrock/", handler: s.bedrockHandler()})
	}
	// The provider proxy: /v1/*, /backend-api/*, and everything else a client
	// sends. This is the whole reason a public listener exists. It is token-
	// gated by localProxyAuthorized like every other caller.
	// The front brings each turn, and waits. keepTurnBody reads the request
	// body once for all of it (§152), and
	// the client-boundary transcript (PATCHES §71) records what the
	// client sent and received, whoever served it.
	routes = append(routes, serverRoute{pattern: "/", handler: s.recordClientExchange(s.keepTurnBody(s.fronted(s.answersFronts(s.proxyHandler())))), public: true})
	return routes
}

// PublicHandler mounts ONLY the routes marked public. See serverRoute.
func (s Server) PublicHandler() http.Handler {
	s = s.normalized()

	// Routes that report configuration are served from the configured server,
	// captured before publicSurfaceServer strips it. See describesDaemon. Only
	// publicSurface is set on that copy, so health can leave out what the
	// public listener must not name; no credential is stripped from it.
	describingServer := s
	describingServer.publicSurface = true
	describing := map[string]http.Handler{}
	for _, route := range describingServer.routeTable() {
		if route.public && route.describesDaemon {
			describing[route.pattern] = route.handler
		}
	}

	s = s.publicSurfaceServer()
	s.rootHealth = describing["/_subrouter/health"]

	mux := http.NewServeMux()
	for _, route := range s.routeTable() {
		if !route.public {
			switch {
			case route.publicAdmin && s.PublicAdmin:
				mux.Handle(route.pattern, route.handler)
			case route.publicAdmin:
				mux.Handle(route.pattern, s.adminOverTailnet(route.handler))
			}
			continue
		}
		handler := route.handler
		if route.publicHandler != nil {
			handler = route.publicHandler
			if route.publicAdmin {
				handler = s.publicAdminOrPublic(route.handler, route.publicHandler)
			}
		}
		if route.describesDaemon {
			handler = describing[route.pattern]
		}
		mux.Handle(route.pattern, handler)
	}
	// Belt and braces around the catch-all: without these, a private path would
	// fall through to the proxy handler and be forwarded upstream rather than
	// refused. Registered as subtrees, so the public exact matches above
	// (/_subrouter/health, /_subrouter/ready) still win.
	mux.Handle("/_subrouter/", http.NotFoundHandler())
	mux.Handle("/internal/v1/", http.NotFoundHandler())

	// Rate limiting is PUBLIC-ONLY. The private listener is reached over the
	// tailnet or loopback by our own fleet, where the limiter could only ever
	// throttle real work.
	// Traffic counting (upstream #428) sees the public listener's client
	// requests too; it skips /_subrouter/* and counts a request once.
	return newRateLimiter(s.PublicRateLimit, s.Logger).middleware(s.Traffic.trafficCounted(mux))
}

// publicSurfaceServer is the copy of s that serves the public listener: every
// authority that comes from network position or from the admin secret is
// stripped, and publicSurface makes authorizeAdmin refuse outright.
func (s Server) publicSurfaceServer() Server {
	s.publicSurface = true

	// Network position carries no authority on this surface.
	//
	// The admin routes are already absent, so this is defence in depth -- but
	// the exemptions below are the places where "where you connected from"
	// substitutes for a credential, and none of them should ever apply to a
	// listener the internet can reach. Clearing them on the COPY costs nothing
	// and means a future route promoted to public cannot inherit them by
	// accident.
	//
	// Nobody spends the pool here without a token: needsNoToken is no on this
	// surface, wherever the caller stands.
	s.AllowUnauthenticatedProxy = false
	// TailnetAuth grants admin and account import to a tailnet identity. That
	// is network position too, just a better-authenticated one: a public caller
	// cannot pass `tailscale whois`, but a relay or Funnel in front of this
	// listener would make the assumption false without anyone noticing.
	s.TailnetAuth = nil

	// The admin token is not a credential on this surface AT ALL.
	//
	// It is a strict superset -- localProxyAuthorized accepts it for the proxy
	// gate too -- so leaving it valid here would buy a public caller nothing it
	// could not do with the proxy token, while putting the more powerful secret
	// on the public wire where it can be captured. Clearing it on the COPY makes
	// the split real: proxy token spends and reads stats publicly, admin token
	// works only where it is not exposed.
	//
	// A named admin token (PATCHES §43) is held to the same rule by
	// proxyCaller and namedAdminToken, which refuse it on publicSurface.
	//
	// bearerMatches treats an empty expectation as NO MATCH rather than a
	// wildcard, so the proxy gate cannot become an open door. authorizeAdmin's
	// tokenless fallback WOULD read the blank as "no admin token configured";
	// publicSurface is what stops that (see its field comment).
	s.AdminToken = ""
	// The import token likewise (PATCHES §43.1). It opens account import and
	// the account DELETE, which public_admin mounts here; on this listener
	// those take a named admin-role token alone (requireAccountImportAuth),
	// and a copy that does not hold the static secret cannot match it however
	// a gate is later rewritten. The health handler, which reports whether
	// import is configured, reads the unstripped server (describesDaemon).
	s.AccountImportToken = ""
	return s
}

func (s Server) Handler() http.Handler {
	s = s.normalized()
	mux := http.NewServeMux()
	for _, route := range s.routeTable() {
		mux.Handle(route.pattern, route.handler)
	}
	return s.Traffic.trafficCounted(mux)
}

// ControlHandler serves control.sock: every command and every page of this daemon, with no token, for whoever the socket lets in,
// and those are root and the daemon's own user. It takes no turns.
func (s Server) ControlHandler() http.Handler {
	s = s.normalized()
	s.control = true
	mux := http.NewServeMux()
	for _, route := range s.routeTable() {
		if strings.HasPrefix(route.pattern, "/_subrouter/") || strings.HasPrefix(route.pattern, "/internal/") {
			mux.Handle(route.pattern, route.handler)
		}
	}
	mux.HandleFunc(AtPath, s.requireAdmin(s.handleAtBox))
	return mux
}

// parseBoolParam accepts a few truthy spellings ("1", "true", "yes", "on") for
// a boolean query parameter, checking aliases in order.
func parseBoolParam(r *http.Request, aliases ...string) bool {
	q := r.URL.Query()
	for _, alias := range aliases {
		v := strings.ToLower(strings.TrimSpace(q.Get(alias)))
		if v == "1" || v == "true" || v == "yes" || v == "on" {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(value)
}

// writeLargeJSON is writeJSON, gzipped for a caller that takes it. A peer asks
// for gzip by itself, as every Go client does, and must read the whole answer
// within remotePoolAdminTimeout (PATCHES §148).
func writeLargeJSON(w http.ResponseWriter, r *http.Request, value any) {
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		writeJSON(w, value)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Add("Vary", "Accept-Encoding")
	compressed := gzip.NewWriter(w)
	defer compressed.Close()
	writeJSON(jsonBody{w, compressed}, value)
}

// jsonBody is a response whose body goes through another writer.
type jsonBody struct {
	http.ResponseWriter
	body io.Writer
}

func (j jsonBody) Write(p []byte) (int, error) { return j.body.Write(p) }

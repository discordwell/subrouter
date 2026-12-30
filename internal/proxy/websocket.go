package proxy

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// socketUpgrade is a client's request for a socket, and the account that it opens on.
type socketUpgrade struct {
	account              accounts.Account
	lease                *broker.Lease // where the account is a lent one
	agent, session, user string
	// poolModel is what the account is chosen for, and model what the turns are taken for that name none.
	poolModel, model string
	// moves: the chat leaves the account from for account, which is written down once the socket is open.
	moves bool
	from  string
	why   accountMoveReason
	// tried is the accounts that have refused the socket, nil where no other one may open it.
	tried map[string]struct{}
	// lent: account serves one turn for the chat's own, which pauses. The chat stays there, and the
	// socket ends after the turn, or the next ones would find no cache.
	lent bool
	// divert is the paid way out for a turn that the pool has no room for, or nil.
	divert func(model string) bool
}

// openedSocket is a socket that the provider has opened.
type openedSocket struct {
	conn     *websocket.Conn
	response *http.Response
	url      string
	host     string
	headers  http.Header
	region   int
	plan     *codexWebSocketRegionPlan
	// ends has the account count this socket no longer.
	ends func()
}

// proxyWebSocket opens the client's socket at the provider and carries it.
func (s Server) proxyWebSocket(w http.ResponseWriter, r *http.Request, up socketUpgrade) {
	if !webSocketOriginAllowed(r) {
		http.Error(w, "websocket origin not allowed", http.StatusForbidden)
		return
	}
	if up.tried != nil {
		ends := s.admissionGate().pauses(schedulerAccountProvider(up.account.Provider), up.poolModel, time.Now())[up.account.ID]
		long := time.Until(ends) > accountWaits
		if long || !ends.IsZero() && s.cacheAt(up.agent, up.session) != up.account.ID {
			if next, err := s.freeForSocket(r, up, long); err == nil {
				s.opensOn(&up, next, "")
			}
		}
	}
	for {
		// Recorded for each try, under an id of its own.
		r := r.WithContext(withTranscriptRequestID(r.Context(), nextTranscriptRequestID()))
		opened, next := s.openSocket(w, r, &up)
		if next {
			continue
		}
		if opened != nil {
			defer opened.ends()
			s.carryOpenSocket(w, r, up, opened)
		}
		return
	}
}

// cacheAt is the account that keeps the chat's cache, and "" for a chat without one: nobody has answered it
// within the hour. Only a chat with its cache waits for an account that pauses.
func (s Server) cacheAt(agent, sessionID string) string {
	if s.Sessions == nil {
		return ""
	}
	chat, _ := s.Sessions.Get(agent, sessionID)
	if time.Since(chat.AnsweredAt) >= warmSessionIdleTTL() {
		return ""
	}
	return chat.AccountID
}

// nextForSocket is another account that may open the socket.
func (s Server) nextForSocket(r *http.Request, up socketUpgrade) (accounts.Account, error) {
	up.tried[up.account.ID] = struct{}{}
	return s.oauthRetryCandidate(r.Context(), up.account.Provider, up.agent, up.session, up.user, up.poolModel, up.tried, codexOAuthRequiredPath(r.URL.Path), false)
}

// freeForSocket is another account that may open the socket while its own one pauses: one that does not pause.
// long: the own one pauses for longer than a turn waits, so one that pauses for less will do too.
func (s Server) freeForSocket(r *http.Request, up socketUpgrade, long bool) (next accounts.Account, err error) {
	up.tried[up.account.ID] = struct{}{}
	for _, wait := range []time.Duration{0, accountWaits} {
		tried := maps.Clone(up.tried)
		for id := range s.admissionGate().pauses(schedulerAccountProvider(up.account.Provider), up.poolModel, time.Now().Add(wait)) {
			tried[id] = struct{}{}
		}
		next, err = s.oauthRetryCandidate(r.Context(), up.account.Provider, up.agent, up.session, up.user, up.poolModel, tried, true, true)
		if err == nil || !long {
			break
		}
	}
	return next, err
}

// opensOn has the socket open on another account. why is the reason for which the chat leaves its own, and ""
// where that one only pauses. Then a chat with a cache stays, and one without lives where it is served.
func (s Server) opensOn(up *socketUpgrade, account accounts.Account, why accountMoveReason) {
	if why == "" && !up.moves && s.cacheAt(up.agent, up.session) == "" {
		why = accountMovePlacement
	}
	if up.lent = why == "" && !up.moves; why != "" {
		if !up.moves {
			up.from = up.account.ID
		}
		up.moves, up.why = true, why
	}
	up.account = account
}

// openSocket dials the provider. Where it refuses the account, next is true once up names another one.
// With neither a socket nor a next account the client has its answer.
func (s Server) openSocket(w http.ResponseWriter, r *http.Request, up *socketUpgrade) (opened *openedSocket, next bool) {
	account := up.account
	upstream := s.upstreamForRequest(r.URL.Path, account)
	at := cloneURL(r.URL)
	at.Scheme = websocketScheme(upstream.Scheme)
	at.Host = upstream.Host
	at.Path = joinURLPath(upstream.Path, s.pathForUpstream(at.Path, account))
	at.RawPath = ""

	headers := r.Header.Clone()
	stripWebSocketDialHeaders(headers)
	session.StripSubrouterHeaders(headers)
	s.setDelegatedSessionHeaders(headers, up.agent, up.session)
	stripOutboundForwardingHeaders(headers)
	if !s.upstreamIsSubrouter() {
		// 2026-11-23: no subrouter-internal header reaches a provider (PATCHES 101).
		stripInternalHeaders(headers)
	}
	setAccountAuthHeaders(headers, account, up.model)
	s.recordWebSocketMeta(r, transcriptRequestIDFrom(r.Context()), at, headers, up.agent, up.session, up.user, account, upstream)

	plan := codexWebSocketRegionPlanFrom(r.Context())
	if plan != nil && plan.allFaulted {
		http.Error(w, errCodexRegionsFaulted.Error(), http.StatusServiceUnavailable)
		return nil, false
	}
	// The socket counts among what runs on its account until it ends. It takes no place in the
	// account's queue: Codex keeps it open between turns, and seven idle ones would have held up
	// every other chat of the account (PATCHES §33, §38).
	ends := func() {}
	if s.SchedulerRef != nil && s.CredentialBroker == nil {
		ends = s.SchedulerRef.BeginInflight(schedulerAccountProvider(account.Provider), account.ID)
	}
	dialed := time.Now()
	conn, response, region, err := s.dialCodexWebSocket(r.Context(), plan, at.String(), headers)
	if err == nil {
		s.logins().works(account, dialed, byTurn)
		return &openedSocket{conn: conn, response: response, url: at.String(), host: at.Host, headers: headers, region: region, plan: plan, ends: ends}, false
	}
	ends()
	progressOf(r.Context()).isLetDown()
	status, answered := http.StatusBadGateway, http.Header(nil)
	if response != nil {
		status, answered = response.StatusCode, response.Header
	}
	// The provider's status and headers tell a challenge of its edge from a refusal of its own,
	// and they are gone once this returns.
	if s.Logger != nil {
		s.Logger.Warn("websocket upstream dial failed",
			"agent", up.agent,
			"session", up.session,
			"account", account.ID,
			"upstream", at.Host,
			"region", s.codexRegions.name(region),
			"path", at.Path,
			"status", status,
			"error", err,
			"upstream_server", answered.Get("Server"),
			"cf_mitigated", answered.Get("Cf-Mitigated"),
			"cf_ray", answered.Get("Cf-Ray"),
			"content_type", answered.Get("Content-Type"))
	}
	if up.lease != nil {
		s.reportCredentialLease(up.lease.ID, account.Provider, account.AuthMode, status, answered)
	} else if refused, reason := s.markRefusedSocket(account, up.poolModel, response); refused {
		other, pickErr := accounts.Account{}, errors.New("no other account may open this socket")
		if up.tried != nil {
			other, pickErr = s.nextForSocket(r, *up)
		}
		if pickErr == nil {
			if reason != "" && handsBack(w, r, string(reason)) {
				return nil, false
			}
			s.opensOn(up, other, reason)
			return nil, true
		}
		if reason == accountMoveCredential {
			var others []accounts.Account // that may open the socket too
			if up.tried != nil {
				others = filterAccountsForProvider(s.accountListContext(r.Context()), accounts.ProviderCodex)
			}
			pickErr = s.loginRefusedError(account, others, up.poolModel)
		}
		if reason == accountMoveCredential || reason == accountMoveUsageLimit && up.tried != nil {
			w.Header().Set(subrouterReasonHeader, accountSelectionFailureReason(pickErr))
			s.writeAccountSelectionUnavailable(w, r, pickErr)
			return nil, false
		}
	}
	if status == http.StatusTooManyRequests {
		// Codex ends a turn whose 429 names no time.
		w.Header().Set("Retry-After", strconv.FormatInt(s.clientRetryAfter(r, ceilSeconds(time.Until(s.pauseEnds(account.Provider, up.poolModel, "", time.Now())))), 10))
	}
	markUpstreamResponse(r.Context(), response != nil)
	http.Error(w, err.Error(), status)
	return nil, false
}

// carryOpenSocket answers the client's upgrade and carries the socket until one side ends it.
func (s Server) carryOpenSocket(w http.ResponseWriter, r *http.Request, up socketUpgrade, opened *openedSocket) {
	account := up.account
	link := newWebSocketUpstreamLink(opened.conn)
	link.setRegion(opened.region)
	link.regional = opened.plan != nil
	defer link.close()
	responseHeader := http.Header{}
	if opened.response != nil {
		if opened.response.Body != nil {
			defer opened.response.Body.Close()
		}
		responseHeader = cloneWebSocketResponseHeaders(opened.response.Header)
	}

	// The line of a turn over HTTP, with the same fields in the same order. transport tells
	// them apart.
	if s.Logger != nil {
		s.Logger.Info("proxy request",
			"agent", up.agent,
			"session", up.session,
			"user_hash", userEmailHash(up.user),
			"account", account.ID,
			"method", r.Method,
			"path", r.URL.Path,
			"upstream", opened.host,
			"transport", "websocket",
			"remote_addr", clientRemoteIP(r),
			"user_agent", r.UserAgent(),
			"caller", requestCallerLabel(r))
	}

	// Name the account, as HTTP responses do: when this daemon is the peer,
	// the forwarding side records it on the session's hold, which otherwise
	// could only say "somewhere on the peer".
	if account.ID != "" {
		responseHeader.Set(subrouterAccountHeader, account.ID)
	}
	hideServingAccount(r, responseHeader)
	if link.regional {
		responseHeader.Set(codexRegionHeader, s.codexRegions.name(opened.region))
	}
	clientConn, err := (&websocket.Upgrader{}).Upgrade(w, r, responseHeader)
	if err != nil {
		return
	}
	markWebSocketUpgraded(r.Context())
	defer clientConn.Close()
	if up.moves {
		s.commitSuccessfulHTTPResponseWithReason(nil, up.agent, up.session, up.from, account.ID, up.user, up.why)
	}
	clientConn.SetReadLimit(maxWebSocketMessageBytes)
	opened.conn.SetReadLimit(maxWebSocketMessageBytes)

	turns := &webSocketModelState{
		model:    up.model,
		turns:    newWebSocketTurnGate(s, r),
		realtime: codexLivePath(r.URL.Path),
	}
	defer turns.ends()
	codexTurns := account.Provider == accounts.ProviderCodex && !turns.realtime
	if codexTurns {
		why := "subrouter is restarting; reconnect"
		if up.lent {
			why = "this was one turn on another account; reconnect"
		}
		stopWatching := turns.turns.closeWhenRetired(up.lent, func() {
			closeWebSocketWithServiceRestart(clientConn, why)
			link.close()
		})
		defer stopWatching()
	}
	// A connection that could dial other regions retries a self-contained
	// turn there behind the open socket, a few times, before falling back
	// to the 1012 reconnect (upstream #666). Dormant without egress regions
	// (SUBROUTER_CODEX_EGRESS_PROXIES): link.regional is false.
	if turns.regionRetry = link.regional && codexTurns; turns.regionRetry {
		link.redial = s.redialOtherRegion(r, up, opened, link, turns)
	}
	if s.TokenUsage != nil {
		turns.usageClient, turns.usageClientBlocking = s.TokenUsage.tokenUsageClient(r, up.user)
	}
	if tokenUsageTrackedSession(r, up.session) {
		turns.usageSession = up.session
	}
	var reported sync.Once // a lease hears of one outcome
	report := func(status int) {
		if up.lease != nil {
			reported.Do(func() { s.reportCredentialLease(up.lease.ID, account.Provider, account.AuthMode, status, nil) })
		}
	}
	carried := &socketRelay{Server: s, r: r, account: account, opened: responseHeader, agent: up.agent, session: up.session, user: up.user, poolModel: up.poolModel,
		turns: turns, client: clientConn, link: link, refused: report, mayMove: up.tried != nil || up.lease != nil, divert: up.divert}
	var wg sync.WaitGroup
	wg.Go(func() {
		carried.toProvider()
		turns.turns.endedBy(true, nil)
		link.close()
	})
	wg.Go(func() {
		carried.toClient()
		turns.turns.endedBy(false, nil)
		_ = clientConn.Close()
	})
	wg.Wait()
	report(http.StatusSwitchingProtocols)
}

// redialOtherRegion opens the socket anew for a turn that its region has no room for.
func (s Server) redialOtherRegion(r *http.Request, up socketUpgrade, opened *openedSocket, link *webSocketUpstreamLink, turns *webSocketModelState) func(context.Context) (*websocket.Conn, error) {
	account, key := up.account, azureCodexSessionKeyFor(up.agent, up.session)
	return func(ctx context.Context) (*websocket.Conn, error) {
		slot := link.nextRedialSlot(s.codexRegions, webSocketTurnModel(turns, up.model), codexFaultFrom(r.Context()), key)
		conn, response, err := s.codexWebSocketDialer(slot).DialContext(ctx, opened.url, opened.headers)
		if err == nil {
			link.setRegion(slot)
		} else if response == nil && slot != codexRegionLocalSlot && ctx.Err() == nil {
			s.codexRegions.note(webSocketTurnModel(turns, up.model), slot, true)
			link.markRegionTried(slot)
		}
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if err != nil {
			if response != nil && response.StatusCode == http.StatusUnauthorized {
				// A dead credential does not recover by waiting. Retire it
				// like any other 401 so the 1012 reconnect the retry falls
				// back to lands on another account.
				s.markAccountExhaustedCredentialForAccount(account)
				if up.lease != nil {
					s.reportCredentialLease(up.lease.ID, account.Provider, account.AuthMode, response.StatusCode, response.Header)
				}
				return nil, webSocketRedialCredentialError{err: err}
			}
			return nil, err
		}
		conn.SetReadLimit(maxWebSocketMessageBytes)
		return conn, nil
	}
}

// anotherTakes is whether an account of this daemon or of another box would take the chat of a socket
// whose own account has met its limit. None takes a chat that is pinned.
func (s Server) anotherTakes(r *http.Request, agent, sessionID, model string) bool {
	if s.Front == nil || !s.peerForwardingAllowed(r) {
		return false
	}
	found := s.takesForLess(r, agent, sessionID, model, budget.Spent)
	progressOf(r.Context()).at(phaseWebSocketOpen, "") // askBoxes leaves a request that still chooses
	return found
}

// takesForLess is whether an account of this daemon or of another box would take the chat in a way that comes before this one
// (budget.Standing): before Spent is any way at all. A chat that has a way meanwhile does not wait for a box that is slow.
func (s Server) takesForLess(r *http.Request, agent, sessionID, model string, than budget.Standing) bool {
	if _, pinned, _ := session.ExtractAccountIDWithPresence(r); pinned {
		return false
	}
	r = r.Clone(r.Context())
	r.Header.Del("ChatGPT-Account-ID") // the spent account's, which is no box's business
	question := s.questionFor(r, agent, sessionID, model, nil)
	asked := []string{"this machine"}
	var here []accountOffer
	if own, err := question.request(r.Context(), ""); err == nil {
		here, _, _ = s.offersFor(own)
	}
	less := func(o accountOffer) bool {
		// A chat gives up its cache on an account with credits only for a plan with room for all of it, or it would soon move again.
		return o.way() < than && (than != budget.Credits || o.room() && o.Lasts())
	}
	found := slices.ContainsFunc(here, less)
	if !found && s.Front != nil && s.peerForwardingAllowed(r) {
		// The next socket is a new request of this daemon's own front, which reaches every box that is there
		// by then, and not only those that were when this one opened. Another machine's front has said which
		// it reaches.
		turn := relayTurnOf(r.Context())
		boxes := slices.DeleteFunc(slices.Clone(s.peers()), func(p *RemotePool) bool {
			return turn != nil && !turn.here && !p.handsTo(r.Context())
		})
		own := budget.Spent
		if than < budget.Spent {
			own = budget.Open // it goes on where it is
		}
		for _, h := range s.askBoxes(r.Context(), 0, time.Now().Add(relay.AskFor()), boxes, question, func() budget.Standing { return own }, heardBox.hasRoom) {
			asked, found = append(asked, h.String()), found || slices.ContainsFunc(h.Offers, less)
		}
	}
	if s.Logger != nil {
		s.Logger.Info("a chat looks for another account", "agent", agent, "session", sessionID, "its_own", than, "another_takes_it", found, "asked", strings.Join(asked, ", "))
	}
	return found
}

// looksEvery is how long a chat that is past the plans goes on before it looks for one again. One that costs money looks at each
// turn, or each minute where another daemon has to look (behind): then each look is a turn that goes there and comes back, or a
// socket that opens anew.
func looksEvery(paid, behind bool) time.Duration {
	switch {
	case !paid:
		return 5 * time.Minute
	case behind:
		return time.Minute
	}
	return 0
}

// leavesForLess is whether a chat whose account serves it out of credits, or for money, is to be placed anew, since a plan or a
// credit has room for it by now. Till then it stays where its cache is. A daemon that stands behind the turn's front sees more
// accounts, so there it is that one's to look.
func (s Server) leavesForLess(r *http.Request, account accounts.Account, agent, sessionID, model string) bool {
	paid, behind := s.costsMoney(account, model), decidedBehind(r)
	if !paid && !s.metered(account) {
		return false
	}
	way := budget.Credits
	if paid {
		way = budget.Paid
	}
	if !s.ActiveSessions.looks(agent, sessionID, looksEvery(paid, behind)) {
		return false
	}
	return behind || s.takesForLess(r, agent, sessionID, model, way)
}

// costsMoney is whether each turn on the account does: it is a key, or it is past its plan and goes on with its extra usage.
func (s Server) costsMoney(account accounts.Account, model string) bool {
	return providers.PaidKey(account) || s.onExtraUsage(account, model)
}

func (s Server) onExtraUsage(account accounts.Account, model string) bool {
	return s.scheduler().ForModel(models.Pool(model)).OnExtraUsage(schedulerAccountProvider(account.Provider), account.ID)
}

func (s Server) metered(account accounts.Account) bool {
	return account.AuthMode == accounts.AuthModeOAuth && s.scheduler().Metered(schedulerAccountProvider(account.Provider), account.ID)
}

func webSocketOriginAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		// Native Codex and Claude clients do not send Origin. Browser clients do,
		// and must be constrained to the host they reached.
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Host != "" && strings.EqualFold(parsed.Host, r.Host)
}

// setDelegatedSessionHeaders preserves routing affinity only for an explicit
// --upstream proxy chain. Provider endpoints never receive these internal
// headers through their normal provider-specific upstream configuration.
func (s Server) setDelegatedSessionHeaders(headers http.Header, agentType, sessionID string) {
	if !s.upstreamIsSubrouter() {
		return
	}
	headers.Set("X-Subrouter-Agent", agentType)
	headers.Set("X-Subrouter-Session", sessionID)
}

func stripWebSocketDialHeaders(headers http.Header) {
	for _, key := range []string{
		"Connection",
		"Upgrade",
		"Sec-Websocket-Key",
		"Sec-WebSocket-Key",
		"Sec-Websocket-Version",
		"Sec-WebSocket-Version",
		"Sec-Websocket-Extensions",
		"Sec-WebSocket-Extensions",
		"Sec-Websocket-Accept",
		"Sec-WebSocket-Accept",
	} {
		headers.Del(key)
	}
}

func cloneWebSocketResponseHeaders(headers http.Header) http.Header {
	out := http.Header{}
	for key, values := range headers {
		lower := strings.ToLower(key)
		if lower == "connection" || lower == "upgrade" || strings.HasPrefix(lower, "sec-websocket-") {
			continue
		}
		out[key] = append([]string(nil), values...)
	}
	return out
}

func websocketScheme(scheme string) string {
	if scheme == "https" {
		return "wss"
	}
	return "ws"
}

package proxy

import (
	"cmp"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/gorilla/websocket"
)

// socketRelay carries the messages of one open socket between its client and the provider. A socket gets
// its account once, when it opens, so what a refusal means for the chat is decided here.
type socketRelay struct {
	Server
	r                    *http.Request // the client's upgrade
	account              accounts.Account
	agent, session, user string
	poolModel            string
	turns                *webSocketModelState
	client               *websocket.Conn
	link                 *webSocketUpstreamLink
	// refused tells a credential lease how the provider answered. mayMove is whether another account may
	// serve the chat: not one that the caller has pinned. divert is the paid way out, or nil.
	refused func(status int)
	mayMove bool
	divert  func(model string) bool
	opened  http.Header // what the provider opened the socket with
	// tries is how often the turn in flight went out again behind the open socket, and unhold ends its
	// count among those that wait for room. Only toClient uses them.
	tries  int
	unhold func()
	// shed is how many tries of the turn in flight failed for want of room.
	shed int
}

// sendAgain holds back the message that refused a turn: the turn goes out once more after a while, and
// its client hears nothing of it.
type sendAgain struct{ after time.Duration }

func (sendAgain) Error() string { return "the turn is sent again behind the open socket" }

// errRefusedTry holds back what is left of an answer whose turn has gone out again.
var errRefusedTry = errors.New("the answer was refused, and its turn sent again")

// reopen closes the client's socket so that Codex opens another one and sends the whole turn there.
func reopen(code int, why string) error { return &websocket.CloseError{Code: code, Text: why} }

func (c *socketRelay) codex() bool { return c.account.Provider == accounts.ProviderCodex }

func (c *socketRelay) model() string { return webSocketTurnModel(c.turns, c.poolModel) }

func (c *socketRelay) warn(message string, more ...any) {
	if c.Logger != nil {
		c.Logger.Warn(message, append([]any{"agent", c.agent, "session", c.session, "account", c.account.ID}, more...)...)
	}
}

func (c *socketRelay) toProvider() {
	side := c.webSocketSide(c.r.Context(), c.agent, c.session, "client_to_upstream")
	for {
		err := side.carry(c.client, func(m *webSocketMessage) error {
			if m.kind != websocket.TextMessage || !c.codex() || c.turns.realtime {
				return nil
			}
			if c.goesForLess(m) {
				c.ActiveSessions.markForcedRerank(c.agent, c.session)
				return errGoesForLess
			}
			if !c.turns.admitTurn(m) {
				return errWebSocketTurnRefused
			}
			return nil
		}, func(write func(*websocket.Conn) error) error {
			return c.link.write(func(provider *websocket.Conn) error {
				c.turns.turns.passesOn()
				return write(provider)
			})
		})
		if err != nil {
			c.turns.turns.endedBy(true, err)
		}
		if errors.Is(err, errWebSocketTurnRefused) {
			// The provider never had it. Codex sends it again to the process that comes after this one.
			closeWebSocketWithServiceRestart(c.client, "subrouter is restarting; reconnect")
			return
		}
		if errors.Is(err, errGoesForLess) {
			forwardWebSocketClose(c.client, reopen(websocket.CloseTryAgainLater, "another account may have room in its plan; reconnecting"))
			return
		}
		if err != nil {
			forwardWebSocketClose(c.link.current(), err)
			return
		}
	}
}

// errGoesForLess holds back a turn whose chat goes on another account's plan (goesForLess).
var errGoesForLess = errors.New("the chat leaves its account for one that costs less")

// goesForLess is leavesForLess at the start of a turn, while none is under way.
func (c *socketRelay) goesForLess(m *webSocketMessage) bool {
	if !c.mayMove || c.CredentialBroker != nil || !c.metered(c.account) && !providers.PaidKey(c.account) {
		return false
	}
	turn, starts := codexTurnStart(m)
	return starts && !c.turns.busy() && c.leavesForLess(c.r, c.account, c.agent, c.session, cmp.Or(turn.model, c.model()))
}

func (c *socketRelay) toClient() {
	defer c.turnOver()
	side := c.webSocketSide(c.r.Context(), c.agent, c.session, "upstream_to_client")
	client := func(write func(*websocket.Conn) error) error { return write(c.client) }
	for {
		var over func()
		var e codexEvent
		answered, inFlight := false, false
		err := side.carry(c.link.current(), func(m *webSocketMessage) error {
			c.turns.turns.noteUpstream()
			if m.kind != websocket.TextMessage || c.turns.realtime {
				return nil
			}
			if !c.codex() {
				c.hearOther(m.body)
				return nil
			}
			e = readCodexEvent(m)
			whose := c.turns.whose(e)
			switch {
			case whose == refusedTry:
				return errRefusedTry
			case whose == unknownTurn:
				return reopen(websocket.CloseServiceRestart, "nobody can tell which try this answers; reconnect")
			case whose == turnBefore && !e.completes():
				return nil
			}
			if err := c.hear(e); err != nil {
				return err
			}
			inFlight = whose == turnInFlight
			if answered = e.completes(); e.ends() && inFlight {
				switch {
				case answered:
					c.capacityOver(capacityAbsorbed, "")
				case e.refusal() == refusedNoRoom:
					c.capacityOver(capacityVisible, "")
				default:
					c.capacityOver(capacityFailedOther, "")
				}
				over = c.turns.complete(e)
				c.turnOver()
			}
			return nil
		}, client)
		if over != nil {
			// The client has the end of the turn, so a restart need not wait for it any longer. The chat was
			// used just now, and the store drops the ones that were not for a while.
			over()
			c.touchSessionBestEffort(c.agent, c.session)
		} else if err == nil && inFlight {
			c.turns.turns.answered()
		}
		if answered && err == nil {
			c.noteAnswered(c.agent, c.session)
		}
		var again sendAgain
		switch {
		case err == nil, errors.Is(err, errRefusedTry):
			continue
		case errors.As(err, &again):
			err = c.sendAgain(e, again.after)
		case errors.Is(err, errCodexWebSocketTurnRetry):
			if err = nil; !c.retryCodexWebSocketTurn(c.r.Context(), c.link, c.turns, c.agent, c.session, c.account.ID, true) {
				err = reopen(websocket.CloseServiceRestart, "codex capacity retry; reconnect")
			}
		}
		if err == nil {
			continue
		}
		c.turns.turns.endedBy(false, err)
		c.capacityOver(capacityVisible, "reconnect_1012")
		forwardWebSocketClose(c.client, err)
		return
	}
}

func (c *socketRelay) turnOver() {
	if c.unhold != nil {
		c.unhold()
	}
	c.tries, c.unhold = 0, nil
}

// sendAgain sends the turn in flight once more, which refused has ended. OpenAI forgets the answer that a
// refused turn went on from, so such a turn is only whole at its client, which opens another socket for it.
func (c *socketRelay) sendAgain(refused codexEvent, after time.Duration) error {
	if !c.link.wait(c.r.Context(), after) {
		return c.r.Context().Err()
	}
	c.tries++
	err := c.link.write(func(provider *websocket.Conn) error { // so that no turn of the client comes in between
		turn, only := c.turns.again(refused)
		if !only || turn.create == nil || turn.chained {
			return errors.New("the turn cannot go out again here")
		}
		return provider.WriteMessage(websocket.TextMessage, turn.create)
	})
	if err != nil {
		return reopen(websocket.CloseServiceRestart, "the turn has to be sent again; reconnect")
	}
	return nil
}

// hearOther is hear for a provider that is not OpenAI.
func (c *socketRelay) hearOther(body []byte) {
	if usageLimitJSON(body) {
		c.markCodexAccountExhaustedFromBody(c.account.Provider, c.account.ID, c.poolModel, body)
		c.refused(http.StatusTooManyRequests)
	} else if credentialUnauthorizedJSON(body) {
		c.refused(http.StatusUnauthorized)
	}
}

// hear is told of a message of OpenAI before its client gets it. An error holds it back.
func (c *socketRelay) hear(e codexEvent) error {
	switch e.refusal() {
	case refusedSpent:
		return c.spent(e.body)
	case refusedPausing:
		return c.pausing(e)
	case refusedNoRoom:
		if err := c.noRoom(e); err != nil {
			return err
		}
	}
	switch {
	case credentialUnauthorizedMap(e.fields):
		c.refused(http.StatusUnauthorized)
	case codexChatGPTModelUnsupportedMap(e.fields):
		if model := c.turns.current(); model != "" {
			// The turn cannot go out again on this socket, so the chat's next one opens on the next account.
			if err := c.rerouteModelIncompatibilityForReconnect(c.r.Context(), c.account.Provider, c.agent, c.session, c.user, c.account.ID, model); err != nil {
				c.warn("websocket model reroute could not persist next account", "model", model, "error", err)
			}
		}
	}
	c.turns.noteOutput(e)
	c.turns.noteUpstreamMessage(time.Now())
	if e.ends() {
		c.recordWebSocketTokenUsage(c.account.Provider, c.account.ID, c.agent, c.turns.usageSession, c.turns, c.poolModel, e.body)
	}
	if e.completes() {
		c.served()
	}
	return nil
}

// served is a turn that the account has answered.
func (c *socketRelay) served() {
	c.noteOnCredits(c.account, "socket", http.StatusSwitchingProtocols, c.opened, nil)
	region := c.link.currentRegion()
	c.codexRegions.note(c.model(), region, false)
	if c.link.regional && region == codexRegionLocalSlot {
		// At home again: a pin that is left on an exit would only keep the next socket away from here.
		c.codexEgressSessions.unpin(azureCodexSessionKeyFor(c.agent, c.session))
	}
	c.clearAccountCapacity(c.account.ID, c.model())
}

// spent is a turn whose account has met its limit. Codex ends a turn that hears of one. So where another
// account can take the chat, here or on another box, the socket closes for a new start, and the client hears
// of the limit only where none can. Nor does it start anew once it has part of the answer, which it would
// print twice.
func (c *socketRelay) spent(body []byte) error {
	c.noteOnCredits(c.account, "socket", http.StatusSwitchingProtocols, c.opened, func() []byte { return body })
	began := c.turns.hasForwardedOutput()
	if c.AccountRef.claimedBefore(c.account, c.turns.turnSent()) {
		if began {
			return nil
		}
		return reopen(websocket.CloseTryAgainLater, "the account's limit was reset since this turn was sent; reconnecting")
	}
	c.markCodexAccountExhaustedFromBody(c.account.Provider, c.account.ID, c.poolModel, body)
	c.refused(http.StatusTooManyRequests)
	next, err := "", errors.New("the chat may not move")
	if began {
		err = errors.New("its client has part of the answer")
	} else if c.mayMove {
		next, err = c.next()
	}
	turn := autoResetTurnReconnect
	if err != nil {
		turn = autoResetTurnRefusalDelivered
	}
	if autoResetOn() {
		if meter, ok := codexAutoResetWallMeter(body, time.Now()); ok {
			c.autoResetAtTheWall(autoResetWall{account: c.account, meter: meter}, turn)
		}
	}
	// The chat's next socket is a new request, and only that can go to another machine. So it is told to choose
	// anew among all accounts, and next is where the chat stands meanwhile. A daemon behind this one sees more
	// of them: it has the client start anew if it knows one that takes the chat (relayPeerSocket).
	behind := decidedBehind(c.r)
	across := behind || err == nil && c.CredentialBroker == nil && c.peerForwardingAllowed(c.r)
	if across {
		c.ActiveSessions.markForcedRerank(c.agent, c.session)
	}
	if err != nil {
		c.warn("codex quota failover found no alternate account", "model", c.turns.current(), "behind", behind, "error", err)
		return nil
	}
	c.warn("codex quota failover reconnect", "next_account", next, "rerank_across_pools", across)
	return reopen(websocket.CloseTryAgainLater, "account quota exhausted; reconnecting with available account")
}

// next is the account that a spent one's chat goes on with, "" for one of another box.
func (c *socketRelay) next() (string, error) {
	ctx, tried := c.r.Context(), map[string]struct{}{c.account.ID: {}}
	var next accounts.Account
	var err error
	if c.CredentialBroker != nil {
		var lease broker.Lease
		lease, err = c.CredentialBroker.Lease(ctx, broker.LeaseRequest{
			Provider: c.account.Provider, RequiredAuthMode: accounts.AuthModeOAuth,
			AgentType: c.agent, SessionID: c.session, UserEmail: c.user, Model: c.turns.current(),
		})
		next = lease.Account
	} else {
		next, err = c.oauthRetryAccount(ctx, c.account.Provider, c.agent, c.session, c.user, c.turns.current(), tried, true)
	}
	if err == nil && next.ID != "" && next.ID != c.account.ID {
		return next.ID, nil
	}
	if !decidedBehind(c.r) && c.anotherTakes(c.r, c.agent, c.session, c.turns.current()) {
		return "", nil
	}
	return "", cmp.Or(err, errors.New("no other account"))
}

// pausing is a turn that came while its account took no more for a moment. That spends nothing and moves
// nobody (the owner, 2026-09-28): the turn waits the pause out, with its cache. One that would wait for longer
// than accountWaits, or has no cache here, goes on at another account that is free: there its next socket
// opens (proxyWebSocket).
func (c *socketRelay) pausing(e codexEvent) error {
	named, began := e.pause(), c.turns.hasForwardedOutput()
	pause := max(named, time.Second<<min(c.tries, 6))
	pause += rand.N(pause/8 + 1) // those that were refused together do not come back together
	waits := !began && time.Since(c.turns.turnSent())+pause < accountWaits
	warm, elsewhere := c.cacheAt(c.agent, c.session) == c.account.ID, false
	if !began && c.mayMove && c.CredentialBroker == nil && !(waits && warm) {
		_, err := c.freeForSocket(c.r, socketUpgrade{account: c.account, agent: c.agent, session: c.session, user: c.user,
			poolModel: c.model(), tried: map[string]struct{}{}}, !waits)
		elsewhere = err == nil
	}
	if elsewhere && warm {
		pause = max(pause, 2*accountWaits) // or the next socket would open here again
	}
	c.admissionGate().pauseWithRecovery(admissionKeyFor(accounts.ProviderCodex, c.account.ID, c.model()), time.Now().Add(pause), false)
	// Nobody has recorded yet how OpenAI says on a socket that an account pauses, nor whether it says for how long.
	c.warn("codex rate limit on a socket", "event", e.kind, "named", named, "waits", waits && !elsewhere, "elsewhere", elsewhere)
	switch {
	case elsewhere:
		return reopen(websocket.CloseTryAgainLater, "the account pauses; reconnecting with another one")
	case waits:
		return sendAgain{after: pause}
	}
	c.refused(http.StatusTooManyRequests)
	return nil
}

// noRoom is a turn that failed at the provider, most often since the model had no room.
func (c *socketRelay) noRoom(e codexEvent) error {
	model, tier, config := c.model(), c.turns.currentTier(), c.CodexOverloadFailover
	size, reason := c.turns.inputTokenEstimate(), codexCapacityReason(e.body, "websocket")
	wait := roomWaitOf(c.r, c.account.Provider)
	kept := wait.asked || config.failoverKeepsAccount(size) || config != nil && config.Enabled && !config.enabled() // by codex_moves_at_capacity
	moves := config.enabled() && !kept
	mark := func() {
		if moves {
			c.markAccountOverloadedReason(c.account.ID, model, tier, reason, codexCapacityMarkTTL(codexRetryHintJSON(e.body)))
		}
	}
	c.codexRegions.note(model, c.link.currentRegion(), true)
	c.lacksRoom(reason)
	switch {
	case c.turns.hasForwardedOutput():
		mark()
		c.warn("codex websocket turn failed after output was forwarded; passing the failure through")
		return nil
	case c.turns.turnRetryable():
		mark()
		c.codexCapacity.count(triedThereAgain)
		c.warn("codex websocket turn hit a capacity error; retrying in another region behind the open client socket")
		return errCodexWebSocketTurnRetry
	case kept:
		if after, ok := c.stays(e, reason, size, wait); ok {
			c.codexCapacity.count(triedThereAgain)
			return sendAgain{after: after}
		}
	case moves && c.codexOverloadWebSocketReroute(c.agent, c.session, c.account.ID, model, tier, e.body):
		c.refused(http.StatusServiceUnavailable)
		return reopen(websocket.CloseServiceRestart, "the model is at capacity; reconnect")
	}
	if c.divert != nil && c.divert(model) {
		return reopen(websocket.CloseServiceRestart, "codex pool is at capacity; reconnect")
	}
	return nil
}

// stays is when a chat that keeps its account asks it once more, for as long as over HTTP
// (codexOverloadFailoverTransport.planStayRetry).
func (c *socketRelay) stays(e codexEvent, reason string, size int64, wait roomWait) (after time.Duration, ok bool) {
	config := c.CodexOverloadFailover
	after = config.stayDelay(c.tries, wait)
	if c.tries == 0 && config.failoverKeepsAccount(size) {
		c.logFailoverKeptAccount("websocket", c.agent, c.session, c.account.ID, size)
	}
	if !e.poolFailed() || time.Since(c.turns.turnSent())+after > c.codexCapacityBudget(true, wait) {
		return 0, false
	}
	if c.unhold == nil {
		c.unhold = c.enterOverloadHold(accounts.ProviderCodex)
	}
	c.warn("retrying codex request after capacity failure", "transport", "websocket", "reason", reason, "attempt", c.tries+2, "gap", after.String())
	return after, true
}

const webSocketCloseWriteTimeout = time.Second

var errWebSocketTurnRefused = errors.New("websocket turn refused: this subrouter generation is going away")

// closeWebSocketWithServiceRestart ends the client connection with 1012
// (service restart), which Codex handles by reconnecting with a full
// response.create.
func closeWebSocketWithServiceRestart(dst *websocket.Conn, reason string) {
	_ = dst.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseServiceRestart, reason),
		time.Now().Add(webSocketCloseWriteTimeout),
	)
}

// forwardWebSocketClose preserves the close handshake across the proxy. A raw
// TCP close makes the other peer report abnormal closure 1006 even when the
// first peer sent a valid WebSocket close frame. Unexpected transport loss is
// translated to 1011 so the proxy still terminates with a valid close frame.
func forwardWebSocketClose(dst *websocket.Conn, readErr error) {
	code := websocket.CloseInternalServerErr
	reason := "peer connection closed unexpectedly"
	var closeErr *websocket.CloseError
	if errors.Is(readErr, websocket.ErrReadLimit) {
		code = websocket.CloseMessageTooBig
		reason = "websocket message exceeds proxy limit"
	} else if errors.As(readErr, &closeErr) && webSocketCloseCodeCanBeForwarded(closeErr.Code) {
		code = closeErr.Code
		reason = closeErr.Text
	}
	_ = dst.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(code, reason),
		time.Now().Add(webSocketCloseWriteTimeout),
	)
}

func webSocketCloseCodeCanBeForwarded(code int) bool {
	switch code {
	case websocket.CloseNoStatusReceived, websocket.CloseAbnormalClosure, websocket.CloseTLSHandshake:
		return false
	default:
		return true
	}
}

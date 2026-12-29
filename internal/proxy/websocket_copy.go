package proxy

import (
	"cmp"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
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
	// tries is how often the turn in flight went out again behind the open socket, and unhold ends its
	// count among those that wait for room. Only toClient uses them.
	tries  int
	unhold func()
}

// socketWaits is how long a turn on a socket waits in all for an account that pauses.
const socketWaits = DefaultClientRetryAfterMax

// sendAgain holds back the message that refused a turn: the turn goes out once more after a while, and
// its client hears nothing of it.
type sendAgain struct{ after time.Duration }

func (sendAgain) Error() string { return "the turn is sent again behind the open socket" }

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
	for {
		err := c.forwardWebSocketMessage(c.r.Context(), c.agent, c.session, "client_to_upstream", c.client, c.link.openWriter, func(kind int, body, head []byte) error {
			if kind == websocket.TextMessage && c.codex() && !c.turns.realtime && !c.turns.admitTurn(body, head) {
				return errWebSocketTurnRefused
			}
			return nil
		})
		if errors.Is(err, errWebSocketTurnRefused) {
			// The provider never had it whole. Codex sends it again to the process that comes after this one.
			closeWebSocketWithServiceRestart(c.client, "subrouter is restarting; reconnect")
			return
		}
		if err != nil {
			forwardWebSocketClose(c.link.current(), err)
			return
		}
	}
}

func (c *socketRelay) toClient() {
	defer func() { c.turnOver() }()
	for {
		// A message is held until it is known whether the client gets it: the socket goes on after one
		// that it does not get.
		held := func(kind int) (io.WriteCloser, error) {
			return &bufferedWebSocketWriter{conn: c.client, messageType: kind}, nil
		}
		if !c.codex() || c.turns.realtime {
			held = c.client.NextWriter
		}
		var over func()
		answered := false
		err := c.forwardWebSocketMessage(c.r.Context(), c.agent, c.session, "upstream_to_client", c.link.current(), held, func(kind int, body, head []byte) error {
			c.turns.turns.noteUpstream()
			if kind != websocket.TextMessage || c.turns.realtime {
				return nil
			}
			if err := c.hear(body); err != nil || !c.codex() {
				return err
			}
			answered = codexWebSocketTurnCompleted(body, head)
			// body is nil for a message that is too large to be read whole, and then its head tells whether
			// the turn is over. One that is missed would hold up each later restart to its deadline.
			if codexWebSocketTurnFinished(body, head) {
				over = c.turns.complete()
				c.turnOver()
				c.link.takeTurnCapacityFailures()
			}
			return nil
		})
		if over != nil {
			// The client has the end of the turn, so a restart need not wait for it any longer. The chat was
			// used just now, and the store drops the ones that were not for a while.
			over()
			c.touchSessionBestEffort(c.agent, c.session)
		}
		if answered && err == nil {
			c.noteAnswered(c.agent, c.session)
		}
		var again sendAgain
		switch {
		case err == nil:
			continue
		case errors.As(err, &again):
			err = c.sendAgain(again.after)
		case errors.Is(err, errCodexWebSocketTurnRetry):
			if err = nil; !c.retryCodexWebSocketTurn(c.r.Context(), c.link, c.turns, c.agent, c.session, c.account.ID, true) {
				err = reopen(websocket.CloseServiceRestart, "codex capacity retry; reconnect")
			}
		}
		if err == nil {
			continue
		}
		select {
		case <-c.link.done: // the client has gone
			return
		default:
		}
		if failures := c.link.takeTurnCapacityFailures(); failures > 0 {
			c.capacityEvent(codexCapacityOutcomeClientVisible, "reconnect_1012", failures)
		}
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

// sendAgain sends the turn in flight once more. OpenAI forgets the answer that a refused turn went on from,
// so such a turn is only whole at its client, which opens another socket for it.
func (c *socketRelay) sendAgain(after time.Duration) error {
	if !c.link.wait(c.r.Context(), after) {
		return c.r.Context().Err()
	}
	c.tries++
	if turn := c.turns.again(); turn != nil && !codexWebSocketCreateChained(turn) && c.link.send(turn) == nil {
		return nil
	}
	return reopen(websocket.CloseServiceRestart, "the turn has to be sent again; reconnect")
}

// hear reads a message of the provider before its client gets it. An error holds it back.
func (c *socketRelay) hear(body []byte) error {
	if !c.codex() {
		if usageLimitJSON(body) {
			c.markCodexAccountExhaustedFromBody(c.account.Provider, c.account.ID, c.poolModel, body)
			c.refused(http.StatusTooManyRequests)
		} else if credentialUnauthorizedJSON(body) {
			c.refused(http.StatusUnauthorized)
		}
		return nil
	}
	switch codexSocketRefusal(body) {
	case refusedSpent:
		return c.spent(body)
	case refusedPausing:
		return c.pausing(body)
	case refusedNoRoom:
		if err := c.noRoom(body); err != nil {
			return err
		}
	}
	switch {
	case credentialUnauthorizedJSON(body):
		c.refused(http.StatusUnauthorized)
	case codexChatGPTModelUnsupportedJSON(body):
		if model := c.turns.current(); model != "" {
			// The turn cannot go out again on this socket, so the chat's next one opens on the next account.
			if err := c.rerouteModelIncompatibilityForReconnect(c.r.Context(), c.account.Provider, c.agent, c.session, c.user, c.account.ID, model); err != nil {
				c.warn("websocket model reroute could not persist next account", "model", model, "error", err)
			}
		}
	}
	c.turns.noteOutput(body)
	c.turns.noteUpstreamMessage(time.Now())
	c.recordWebSocketTokenUsage(c.account.Provider, c.account.ID, c.turns.usageSessionKey, c.turns, c.poolModel, body)
	if codexWebSocketResponseCompleted(body) {
		c.served()
	}
	return nil
}

// served is a turn that the account has answered.
func (c *socketRelay) served() {
	region := c.link.currentRegion()
	c.codexRegions.note(c.model(), region, false)
	if failures := c.link.takeTurnCapacityFailures(); failures > 0 {
		c.capacityEvent(codexCapacityOutcomeAbsorbed, "", failures)
	}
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
// nobody (the owner, 2026-09-28): the turn waits the pause out, with its cache. Only one that would wait for
// longer than socketWaits is lent to another account here, where its next socket opens (proxyWebSocket).
func (c *socketRelay) pausing(body []byte) error {
	named, began := codexPauseNamed(body), c.turns.hasForwardedOutput()
	pause := max(named, time.Second<<c.tries)
	pause += rand.N(pause/8 + 1) // those that were refused together do not come back together
	waits := !began && time.Since(c.turns.turnSent())+pause < socketWaits
	lent := false
	if !began && !waits && c.mayMove && c.livesHere() {
		_, err := c.oauthRetryCandidate(c.r.Context(), c.account.Provider, c.agent, c.session, c.user, c.model(), map[string]struct{}{c.account.ID: {}}, true, true)
		lent = err == nil
	}
	if lent {
		pause = max(pause, 2*socketWaits) // or the next socket would open here again
	}
	c.admissionGate().pauseWithRecovery(admissionKeyFor(accounts.ProviderCodex, c.account.ID, c.model()), time.Now().Add(pause), false)
	// Nobody has recorded yet how OpenAI says on a socket that an account pauses, nor whether it says for how long.
	c.warn("codex rate limit on a socket", "event", webSocketEventType(body), "named", named, "waits", waits, "lent", lent)
	switch {
	case waits:
		return sendAgain{after: pause}
	case lent:
		return reopen(websocket.CloseTryAgainLater, "the account pauses; reconnecting with another one for this turn")
	}
	c.refused(http.StatusTooManyRequests)
	return nil
}

// livesHere is whether the socket is on the chat's own account, and not on one that it is lent to.
func (c *socketRelay) livesHere() bool {
	if c.CredentialBroker != nil || c.Sessions == nil {
		return false
	}
	chat, known := c.Sessions.Get(c.agent, c.session)
	return known && chat.AccountID == c.account.ID
}

// noRoom is a turn that failed at the provider, most often since the model had no room.
func (c *socketRelay) noRoom(body []byte) error {
	model, tier, config := c.model(), c.turns.currentTier(), c.CodexOverloadFailover
	size, reason := c.turns.inputTokenEstimate(), codexCapacityReason(body, "websocket")
	kept := config.failoverKeepsAccount(size)
	moves := config.enabled() && !kept
	mark := func() {
		if moves {
			c.markAccountOverloadedReason(c.account.ID, model, tier, reason, codexCapacityMarkTTL(codexRetryHintJSON(body)))
		}
	}
	c.codexRegions.note(model, c.link.currentRegion(), true)
	c.capacityEvent(codexCapacityOutcomeAttempt, reason, 0)
	c.link.noteTurnCapacityFailure()
	switch {
	case c.turns.hasForwardedOutput():
		mark()
		c.capacityEvent(codexCapacityOutcomeClientVisible, reason, c.link.takeTurnCapacityFailures())
		c.warn("codex websocket turn failed after output was forwarded; passing the failure through")
		return nil
	case c.turns.turnRetryable():
		mark()
		c.codexCapacityCounters.add(codexCapacityCounterSameAccountRetry)
		c.warn("codex websocket turn hit a capacity error; retrying in another region behind the open client socket")
		return errCodexWebSocketTurnRetry
	case kept:
		if after, ok := c.stays(body, reason, size); ok {
			return sendAgain{after: after}
		}
	case moves && c.codexOverloadWebSocketReroute(c.agent, c.session, c.account.ID, model, tier, body):
		c.refused(http.StatusServiceUnavailable)
		return reopen(websocket.CloseServiceRestart, "the model is at capacity; reconnect")
	}
	if c.divert != nil && c.divert(model) {
		return reopen(websocket.CloseServiceRestart, "codex pool is at capacity; reconnect")
	}
	c.capacityEvent(codexCapacityOutcomeClientVisible, reason, c.link.takeTurnCapacityFailures())
	return nil
}

// stays is when a chat that is too long to move asks its account once more, for as long as over HTTP
// (codexOverloadFailoverTransport.planStayRetry).
func (c *socketRelay) stays(body []byte, reason string, size int64) (after time.Duration, ok bool) {
	config := c.CodexOverloadFailover
	after = config.stayDelay(c.tries)
	if c.tries == 0 {
		c.logFailoverKeptAccount("websocket", c.agent, c.session, c.account.ID, size)
	}
	if !codexSocketPoolFailed(body) || time.Since(c.turns.turnSent())+after > c.codexStayBudget() {
		return 0, false
	}
	if c.unhold == nil {
		c.unhold = c.enterOverloadHold()
	}
	c.codexCapacityCounters.add(codexCapacityCounterSameAccountRetry)
	c.warn("retrying codex request after capacity failure", "transport", "websocket", "reason", reason, "attempt", c.tries+2, "gap", after.String())
	return after, true
}

func (c *socketRelay) capacityEvent(outcome, reason string, attempts int) {
	c.recordCodexCapacityEvent(CodexCapacityEvent{
		Transport: "websocket", Region: c.codexRegions.name(c.link.currentRegion()), Account: c.account.ID,
		Model: c.model(), Tier: c.turns.currentTier(), Reason: reason, Agent: c.agent, Session: c.session,
		Outcome: outcome, Attempts: attempts,
	})
}

// forwardWebSocketMessage relays one message from src into the writer that openWriter
// gives. observe runs once the message is read and may still hold it back. It gets the whole
// message, or, for one too large to inspect, a nil body and the message's head
// (webSocketMessageObserver.uninspectedHead).
func (s Server) forwardWebSocketMessage(ctx context.Context, agentType, sessionID, direction string, src *websocket.Conn, openWriter func(messageType int) (io.WriteCloser, error), observe func(int, []byte, []byte) error) error {
	messageType, reader, err := src.NextReader()
	if err != nil {
		return err
	}
	observer := newWebSocketMessageObserver(s.Transcripts, agentType, sessionID, direction, messageType)
	observer.requestID = transcriptRequestIDFrom(ctx)
	_, release, err := streamWebSocketMessage(ctx, reader, func() (io.WriteCloser, error) {
		return openWriter(messageType)
	}, observer, webSocketForwardBuffers, func(body []byte) error {
		return observe(messageType, body, observer.uninspectedHead())
	})
	if release != nil {
		release()
	}
	return err
}

func streamWebSocketMessage(
	ctx context.Context,
	reader io.Reader,
	openWriter func() (io.WriteCloser, error),
	observer *webSocketMessageObserver,
	buffers *webSocketCopyBufferPool,
	beforeClose func([]byte) error,
) ([]byte, func(), error) {
	buffer, releaseBuffer, err := buffers.acquire(ctx)
	if err != nil {
		observer.abort()
		return nil, nil, err
	}
	defer releaseBuffer()

	writer, err := openWriter()
	if err != nil {
		observer.abort()
		return nil, nil, err
	}
	writerOpen := true
	closeWriter := func() error {
		if !writerOpen {
			return nil
		}
		writerOpen = false
		return writer.Close()
	}
	defer func() { _ = closeWriter() }()
	// abandon drops a held message on a failed read or write. Closing a
	// bufferedWebSocketWriter would deliver the bytes read so far as if they
	// were a complete message; a streaming writer keeps its old close.
	abandon := func() {
		if _, held := writer.(*bufferedWebSocketWriter); held {
			writerOpen = false
		}
	}

	var total int64
	for {
		n, readErr := reader.Read(buffer)
		if n > 0 {
			if total+int64(n) > maxWebSocketMessageBytes {
				abandon()
				observer.abort()
				return nil, nil, websocket.ErrReadLimit
			}
			chunk := buffer[:n]
			observer.observe(chunk)
			_, writeErr := writer.Write(chunk)
			if writeErr != nil {
				abandon()
				observer.abort()
				return nil, nil, writeErr
			}
			total += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			abandon()
			observer.abort()
			return nil, nil, readErr
		}
	}
	body, release := observer.finish()
	if beforeClose != nil {
		if err := beforeClose(body); err != nil {
			// The message must not be delivered: mark the writer closed
			// without closing it, so the final frame is never flushed, and
			// surface the veto to the copy loop. A link writer holds the
			// link's lock until it closes; abandon releases it (and ends the
			// link) without flushing.
			writerOpen = false
			if held, ok := writer.(interface{ abandon() }); ok {
				held.abandon()
			}
			return body, release, err
		}
	}
	if err := closeWriter(); err != nil {
		return body, release, err
	}
	return body, release, nil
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

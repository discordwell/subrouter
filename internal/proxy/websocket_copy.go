package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/gorilla/websocket"
)

// rerankAcrossPools: the daemon behind this connection's front has the say
// (decidedBehind), or its turn could have gone to a peer (the
// dial passed peerForwardingAllowed), so a quota failover marks the reconnect
// as a forced re-rank across every pool (markForcedRerank).
func (s Server) copyWebSocketMessages(ctx context.Context, provider accounts.Provider, agentType, sessionID, userEmail, accountID, poolModel string, modelState *webSocketModelState, direction string, client *websocket.Conn, link *webSocketUpstreamLink, reportLeaseFailure func(int), azureDivert func(model string) bool, rerankAcrossPools bool) {
	// A Codex quota event on this relay goes through ONE of two paths, never
	// both:
	//
	//   - the filter below (the fork's), for any quota event small
	//     enough to inspect before delivery -- which is every real one. It marks
	//     the account, looks for an alternate (holdout-filtered), may redeem a
	//     rate-limit-reset credit when the whole pool is cooked, and either
	//     closes 1013 so the client reconnects onto the alternate, or, when
	//     nothing can take the turn, DELIVERS the provider's own error;
	//   - upstream's 1012 reroute in observeMessage (cebc2c0), only for a quota
	//     event the filter did not see.
	//
	// filterHandledQuota carries "the filter already acted on this message"
	// from the filter to the observer of the same message (one goroutine per
	// direction, so no lock), so a quota error the filter chose to deliver is
	// neither swallowed behind a 1012 nor marked and reported twice.
	filterHandledQuota := false
	noteCodexQuota := func(body []byte) {
		if said := bytes.ToLower(body); s.Logger != nil && bytes.Contains(said, []byte("rate_limit_exceeded")) {
			// Nobody has recorded yet how OpenAI says on a socket that an account
			// pauses, nor whether it says for how long.
			s.Logger.Warn("codex rate limit on a socket", "account", accountID, "event", webSocketEventType(body),
				"field_names_time", codexRetryHintJSON(body) > 0, "header_names_time", bytes.Contains(said, []byte(`"retry-after"`)),
				"text_names_time", bytes.Contains(said, []byte("try again in")))
		}
		s.markCodexAccountExhaustedFromBody(provider, accountID, poolModel, body)
		if reportLeaseFailure != nil {
			reportLeaseFailure(http.StatusTooManyRequests)
		}
	}
	// A quota event on this relay is a wall (PATCHES §93.1); turn is what the
	// relay does with the turn.
	autoResetWallOnRelay := func(body []byte, turn string) {
		if provider != accounts.ProviderCodex || !autoResetOn() {
			return
		}
		if meter, ok := codexAutoResetWallMeter(body, time.Now()); ok {
			s.autoResetAtTheWall(autoResetWall{account: accounts.Account{ID: accountID, Provider: provider}, meter: meter}, turn)
		}
	}
	codexQuotaEvent := func(body []byte) bool {
		return !codexChatGPTModelUnsupportedJSON(body) &&
			(usageLimitJSON(body) || codexTurnFailureClass(body) == codexFailureQuota)
	}
	// A websocket is selected ONCE, at the upgrade; after that nothing on
	// this relay reaches the session store. Without a touch per turn, a socket
	// that stays open longer than session.WarmAssignmentRetention while its
	// turns keep finishing carries the upgrade's UpdatedAt, and the store's
	// 512-entry prune reads that live session as idle and drops it -- the next
	// reconnect then re-picks it cold, a move that is not an eviction
	// (PATCHES sections 20 and 21). finishCodexTurn ends the turn's model
	// state and asks for a touch; the loop below touches once the finishing
	// frame has been delivered, so the client never waits on the store lock.
	// Touch records in-memory use every call and rewrites UpdatedAt at most
	// once per write interval, the cost the HTTP sticky path pays per turn.
	// Only the upstream_to_client goroutine sets or reads touchPending.
	touchPending := false
	// A response.completed is a turn answered (noteAnswered), recorded like
	// touchPending once it has been delivered.
	answeredPending := false
	// The finished turn's lifecycle release, held like touchPending until the
	// finishing frame has been delivered (webSocketModelState.complete).
	// Only the upstream_to_client goroutine sets or reads it.
	endFinishedTurn := func() {}
	finishCodexTurn := func() {
		endFinishedTurn = modelState.complete()
		touchPending = true
	}
	// body is nil for a message too large for the global inspect budget, and
	// head is then its first bytes: every check below reads nothing from it,
	// but a turn's start and end are still told from the head. A missed end
	// would keep the turn counted while the socket idles and hold every later
	// shutdown to its deadline (PATCHES §38).
	observeMessage := func(messageType int, body, head []byte) error {
		if modelState.realtime {
			// Voice events are not Responses turns (upstream #603).
			return nil
		}
		if messageType == websocket.TextMessage && direction == "client_to_upstream" && provider == accounts.ProviderCodex {
			if !modelState.admitTurn(body, head) {
				return errWebSocketTurnRefused
			}
		}
		if direction == "upstream_to_client" {
			modelState.turns.noteUpstream()
		}
		if direction == "upstream_to_client" && messageType == websocket.TextMessage {
			if filterHandledQuota {
				filterHandledQuota = false
				if provider == accounts.ProviderCodex && codexWebSocketTurnFinished(body, head) {
					finishCodexTurn()
					// A turn's capacity count ends with the turn.
					link.takeTurnCapacityFailures()
				}
				return nil
			}
			failureClass := codexFailureNone
			if provider == accounts.ProviderCodex && !codexChatGPTModelUnsupportedJSON(body) {
				failureClass = codexTurnFailureClass(body)
			}
			capacityEvent := func(outcome string, attempts int) {
				s.recordCodexCapacityEvent(CodexCapacityEvent{
					Transport: "websocket", Region: s.codexRegions.name(link.currentRegion()), Account: accountID,
					Model: webSocketTurnModel(modelState, poolModel), Tier: modelState.currentTier(),
					Reason: codexCapacityReason(body, "websocket"), Agent: agentType, Session: sessionID,
					Outcome: outcome, Attempts: attempts,
				})
			}
			// The failover's 32k size cap (owner, PATCHES §27): a conversation
			// it keeps never marks its account and never switches.
			keptForSize := s.CodexOverloadFailover.failoverKeepsAccount(modelState.inputTokenEstimate())
			if failureClass == codexFailureServer {
				s.codexRegions.note(webSocketTurnModel(modelState, poolModel), link.currentRegion(), true)
				capacityEvent(codexCapacityOutcomeAttempt, 0)
				link.noteTurnCapacityFailure()
			}
			if failureClass != codexFailureNone && modelState.hasForwardedOutput() {
				if failureClass == codexFailureServer {
					capacityEvent(codexCapacityOutcomeClientVisible, link.takeTurnCapacityFailures())
				}
				// The client already has part of this response. Rerouting
				// now would replay response.create elsewhere and duplicate
				// that output, so the failure reaches the client as is. The
				// account is still marked so the next turn avoids it (quota
				// by the usage-limit case below). Upstream #373, with #454's
				// size gate: a size-kept conversation never marks its account.
				// (A quota event normally never gets here: the filter below
				// applies the same rule to it before delivery.)
				if failureClass == codexFailureServer && s.CodexOverloadFailover.enabled() && !keptForSize {
					s.markAccountOverloadedReason(accountID, webSocketTurnModel(modelState, poolModel), modelState.currentTier(), codexCapacityReason(body, "websocket"), s.CodexOverloadFailover.capacityMarkTTL(codexRetryHintJSON(body)))
				}
				if s.Logger != nil {
					s.Logger.Warn("codex websocket turn failed after output was forwarded; passing the failure through",
						"agent", agentType, "session", sessionID, "account", accountID, "class", int(failureClass))
				}
				failureClass = codexFailureNone
			}
			if failureClass != codexFailureNone {
				switch failureClass {
				case codexFailureQuota:
					// Reached only for a quota event the filter could not
					// inspect. The event is terminal for Codex, so it must not
					// be delivered: mark the account and close 1012, and the
					// reconnect picks another account (or, with nothing left,
					// reaches the handler's fallbacks).
					noteCodexQuota(body)
					autoResetWallOnRelay(body, autoResetTurnReconnect)
					if s.Logger != nil {
						s.Logger.Warn("codex websocket turn hit a usage limit; rerouting session to another account",
							"agent", agentType, "session", sessionID, "account", accountID, "pool", poolModel)
					}
					return errCodexWebSocketReroute
				case codexFailureServer:
					if provider == accounts.ProviderCodex && modelState.turnRetryable() {
						// A region retry in budget (upstream #666; only with
						// egress regions) keeps the account and its prompt
						// cache and moves only the region. The failure still
						// marks the account as the 1012 reroute below would
						// (§27): with the failover on, never a size-kept
						// conversation.
						if s.CodexOverloadFailover.enabled() && !keptForSize {
							s.markAccountOverloadedReason(accountID, webSocketTurnModel(modelState, poolModel), modelState.currentTier(), codexCapacityReason(body, "websocket"), s.CodexOverloadFailover.capacityMarkTTL(codexRetryHintJSON(body)))
						}
						s.codexCapacityCounters.add(codexCapacityCounterSameAccountRetry)
						if s.Logger != nil {
							s.Logger.Warn("codex websocket turn hit a capacity error; retrying in another region behind the open client socket",
								"agent", agentType, "session", sessionID, "account", accountID)
						}
						return errCodexWebSocketTurnRetry
					}
					if s.codexOverloadWebSocketReroute(agentType, sessionID, accountID, webSocketTurnModel(modelState, poolModel), modelState.currentTier(), body, modelState.inputTokenEstimate()) {
						if reportLeaseFailure != nil {
							reportLeaseFailure(http.StatusServiceUnavailable)
						}
						return errCodexWebSocketReroute
					}
					if azureDivert != nil {
						model := modelState.current()
						if model == "" {
							model = poolModel
						}
						if azureDivert(model) {
							return errAzureCodexWebSocketDivert
						}
					}
					// No layer took the turn: the failure goes to the client.
					capacityEvent(codexCapacityOutcomeClientVisible, link.takeTurnCapacityFailures())
				}
			}
			switch {
			case usageLimitJSON(body):
				s.markCodexAccountExhaustedFromBody(provider, accountID, poolModel, body)
				if reportLeaseFailure != nil {
					reportLeaseFailure(http.StatusTooManyRequests)
				}
				autoResetWallOnRelay(body, autoResetTurnRefusalDelivered)
			case credentialUnauthorizedJSON(body):
				if reportLeaseFailure != nil {
					reportLeaseFailure(http.StatusUnauthorized)
				}
			case provider == accounts.ProviderCodex && codexChatGPTModelUnsupportedJSON(body):
				if model := modelState.current(); model != "" {
					// A WebSocket cannot replay the rejected turn in-place. The
					// selected account is therefore the destination for the next
					// reconnect, unlike replayable HTTP where it stays provisional
					// until a replacement response succeeds.
					err := s.rerouteModelIncompatibilityForReconnect(ctx, provider, agentType, sessionID, userEmail, accountID, model)
					if err != nil && s.Logger != nil {
						s.Logger.Warn("websocket model reroute could not persist next account", "agent", agentType, "session", sessionID, "account", accountID, "model", model, "error", err)
					}
				}
			}
			if provider == accounts.ProviderCodex {
				// Upstream #373: remember visible output, so a later failure
				// in this response passes through instead of rerouting.
				modelState.noteOutput(body)
				modelState.noteUpstreamMessage(time.Now())
				// Also the size cap's websocket estimate (§27): it notes the
				// finished turn's input tokens with the failover's cap set.
				s.recordWebSocketTokenUsage(provider, accountID, modelState.usageSessionKey, modelState, poolModel, body)
				if codexWebSocketResponseCompleted(body) {
					// Before finishCodexTurn: it dequeues the turn's model.
					region := link.currentRegion()
					s.codexRegions.note(webSocketTurnModel(modelState, poolModel), region, false)
					if failures := link.takeTurnCapacityFailures(); failures > 0 {
						s.recordCodexCapacityEvent(CodexCapacityEvent{
							Transport: "websocket", Region: s.codexRegions.name(region), Account: accountID,
							Model: webSocketTurnModel(modelState, poolModel), Tier: modelState.currentTier(),
							Agent: agentType, Session: sessionID, Outcome: codexCapacityOutcomeAbsorbed, Attempts: failures,
						})
					}
					if link.regional && region == codexRegionLocalSlot {
						// Served at home again: a leftover egress pin would only
						// keep the next reconnect away from the closest region.
						key := azureCodexSessionKeyFor(agentType, sessionID)
						if _, pinned := s.codexEgressSessions.lookup(key); pinned {
							s.codexEgressSessions.unpin(key)
						}
					}
					s.clearAccountCapacity(accountID, webSocketTurnModel(modelState, poolModel))
				}
				answeredPending = codexWebSocketTurnCompleted(body, head)
				if codexWebSocketTurnFinished(body, head) {
					finishCodexTurn()
					// A turn's capacity count ends with the turn.
					link.takeTurnCapacityFailures()
				}
			}
		}
		return nil
	}
	var filter func(int, []byte) error
	if provider == accounts.ProviderCodex && direction == "upstream_to_client" {
		filter = func(messageType int, body []byte) error {
			if modelState.realtime || messageType != websocket.TextMessage || !codexQuotaEvent(body) {
				return nil
			}
			if s.AccountRef.claimedBefore(accounts.Account{ID: accountID, Provider: provider}, modelState.turnSent()) {
				// The limit came back since (PATCHES §171.3): the client sends the
				// turn again on the same account, unless it has part of the answer.
				if filterHandledQuota = modelState.hasForwardedOutput(); filterHandledQuota {
					return nil
				}
				return &websocket.CloseError{Code: websocket.CloseTryAgainLater, Text: "the account's limit was reset since this turn was sent; reconnecting"}
			}
			if modelState.hasForwardedOutput() {
				// Upstream #373's after-output rule, applied to the fork's
				// quota path: the client already rendered part of this
				// response, and a 1013 would make Codex replay
				// response.create on the alternate and duplicate that
				// output. Deliver the provider's error instead -- marked and
				// reported once, exactly like the no-alternate branch below
				// -- and let the next turn pick another account. Before any
				// visible output the rotate-and-1013 below is unchanged.
				noteCodexQuota(body)
				autoResetWallOnRelay(body, autoResetTurnRefusalDelivered)
				if s.Logger != nil {
					s.Logger.Warn("codex websocket turn failed after output was forwarded; passing the failure through",
						"agent", agentType, "session", sessionID, "account", accountID, "class", int(codexFailureQuota))
				}
				filterHandledQuota = true
				return nil
			}
			// Report and rotate before the client can reconnect. A terminal quota
			// event stops Codex's turn; a retryable close uses its native recovery,
			// including rebuilding account-local previous_response_id state.
			noteCodexQuota(body)
			var next accounts.Account
			var err error
			if s.CredentialBroker != nil {
				var lease broker.Lease
				lease, err = s.CredentialBroker.Lease(ctx, broker.LeaseRequest{
					Provider: provider, RequiredAuthMode: accounts.AuthModeOAuth,
					AgentType: agentType, SessionID: sessionID, UserEmail: userEmail,
					Model: modelState.current(),
				})
				next = lease.Account
			} else {
				// oauthRetryAccount commits the session to the alternate so the
				// reconnect lands there; it never offers an evicted account.
				next, err = s.oauthRetryAccount(ctx, provider, agentType, sessionID,
					userEmail, modelState.current(), map[string]struct{}{accountID: {}}, true)
			}
			if err != nil || next.ID == "" || next.ID == accountID {
				// Every account is cooked. Before surrendering the turn to the
				// upstream's quota error, try to BUY an alternate: a cooked
				// account may still hold a rate-limit-reset credit. Gated and
				// off by default -- see codex_quota_reset_failover.go.
				revived, ok := s.redeemForFailover(ctx, provider, agentType, sessionID, userEmail,
					map[string]struct{}{accountID: {}})
				if !ok {
					if s.Logger != nil && !s.failoverRedeems() {
						// The silent give-up is the failure mode this whole
						// path exists to prevent: the client sees "usage limit
						// reached" and the daemon's log shows nothing tried.
						s.Logger.Warn("codex quota failover found no alternate account",
							"session", sessionID, "account", accountID,
							"model", modelState.current(), "error", err)
					}
					// No usable alternate: deliver the actual upstream error, and
					// tell the observer not to swallow it behind a 1012.
					autoResetWallOnRelay(body, autoResetTurnRefusalDelivered)
					filterHandledQuota = true
					return nil
				}
				next = revived
			}
			autoResetWallOnRelay(body, autoResetTurnReconnect)
			// The quota event is a spent window, a FORCED switch (P8), and
			// where the session goes is the one ranking across every pool
			// (D7). It cannot run here -- mid-socket there is no turn to
			// forward -- so the reconnect runs it: next is committed as the
			// placeholder local failover always wrote, and the mark makes the
			// reconnect a forced re-rank rather than a warm turn on next.
			// Only where a peer could win; with none, the reconnect lands on
			// next exactly as before.
			if rerankAcrossPools {
				s.ActiveSessions.markForcedRerank(agentType, sessionID)
			}
			if s.Logger != nil {
				s.Logger.Warn("codex quota failover reconnect", "session", sessionID,
					"account", accountID, "next_account", next.ID, "rerank_across_pools", rerankAcrossPools)
			}
			return &websocket.CloseError{Code: websocket.CloseTryAgainLater, Text: "account quota exhausted; reconnecting with available account"}
		}
	}
	toUpstream := direction == "client_to_upstream"
	// reconnectVisible records a 1012 close that ends a turn which hit
	// capacity: the client sees the turn fail and reconnects.
	reconnectVisible := func() {
		if failures := link.takeTurnCapacityFailures(); failures > 0 {
			s.recordCodexCapacityEvent(CodexCapacityEvent{
				Transport: "websocket", Region: s.codexRegions.name(link.currentRegion()), Account: accountID,
				Model: webSocketTurnModel(modelState, poolModel), Tier: modelState.currentTier(),
				Reason: "reconnect_1012", Agent: agentType, Session: sessionID,
				Outcome: codexCapacityOutcomeClientVisible, Attempts: failures,
			})
		}
	}
	for {
		src, dst := client, link.current()
		openWriter := func(messageType int) (io.WriteCloser, error) { return link.openWriter(messageType) }
		if !toUpstream {
			src, dst = link.current(), client
			openWriter = func(messageType int) (io.WriteCloser, error) {
				if modelState.regionRetry {
					return &bufferedWebSocketWriter{conn: client, messageType: messageType}, nil
				}
				return client.NextWriter(messageType)
			}
		}
		err := s.forwardWebSocketMessageFiltered(ctx, agentType, sessionID, direction, src, openWriter, observeMessage, filter)
		endFinishedTurn()
		endFinishedTurn = func() {}
		if touchPending {
			touchPending = false
			s.touchSessionBestEffort(agentType, sessionID)
		}
		if answeredPending && err == nil {
			s.noteAnswered(agentType, sessionID)
		}
		answeredPending = false
		if err != nil {
			// A region retry covers capacity failures only: an upstream drop
			// or refusal still reaches the client as before.
			if !toUpstream && provider == accounts.ProviderCodex && errors.Is(err, errCodexWebSocketTurnRetry) {
				// A failure event leaves the upstream socket usable.
				if s.retryCodexWebSocketTurn(ctx, link, modelState, agentType, sessionID, accountID, true) {
					continue
				}
				select {
				case <-link.done:
					return
				default:
				}
				reconnectVisible()
				closeWebSocketWithServiceRestart(dst, "codex capacity retry; reconnect")
				return
			}
			if errors.Is(err, errAzureCodexWebSocketDivert) {
				reconnectVisible()
				closeWebSocketWithServiceRestart(dst, "codex pool is at capacity; reconnect")
				return
			}
			if errors.Is(err, errCodexWebSocketReroute) {
				reconnectVisible()
				closeWebSocketWithServiceRestart(dst, "codex account exhausted; reconnect")
				return
			}
			if errors.Is(err, errWebSocketTurnRefused) {
				// The refused message came FROM the client (this direction's
				// src) and never reached upstream whole; the 1012 makes Codex
				// replay it on the process that replaces this one.
				closeWebSocketWithServiceRestart(src, "subrouter is restarting; reconnect")
				return
			}
			forwardWebSocketClose(dst, err)
			return
		}
	}
}

// forwardWebSocketMessage relays one message from src to dst. The peer relay
// (remote_pool.go) uses it as is; the local relay goes through
// forwardWebSocketMessageFiltered with its own writer.
func (s Server) forwardWebSocketMessage(ctx context.Context, agentType, sessionID, direction string, src, dst *websocket.Conn, observe func(int, []byte, []byte) error) error {
	return s.forwardWebSocketMessageFiltered(ctx, agentType, sessionID, direction, src, dst.NextWriter, observe, nil)
}

// forwardWebSocketMessageFiltered is forwardWebSocketMessage with a filter that
// sees a small text message BEFORE any of it reaches the writer, so it can end
// the connection instead of delivering the message (the Codex quota failover),
// and with the writer opened by openWriter (upstream #505: the upstream link's
// current socket, or a buffered client writer that a retried turn can drop).
// observe runs after the message is read and may still veto delivery. It gets
// the whole message, or, for one too large to inspect, a nil body and the
// message's head (webSocketMessageObserver.uninspectedHead).
func (s Server) forwardWebSocketMessageFiltered(ctx context.Context, agentType, sessionID, direction string, src *websocket.Conn, openWriter func(messageType int) (io.WriteCloser, error), observe func(int, []byte, []byte) error, filter func(int, []byte) error) error {
	messageType, reader, err := src.NextReader()
	if err != nil {
		return err
	}
	if filter != nil && messageType == websocket.TextMessage {
		// Quota errors are small JSON envelopes. Bound lookahead so large
		// output messages retain streaming and bounded memory behavior.
		prefix, readErr := io.ReadAll(io.LimitReader(reader, 4097))
		if readErr != nil {
			return readErr
		}
		if len(prefix) <= 4096 {
			if err := filter(messageType, prefix); err != nil {
				return err
			}
		}
		reader = io.MultiReader(bytes.NewReader(prefix), reader)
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

// forwardWebSocketClose preserves the close handshake across the proxy. A raw
// TCP close makes the other peer report abnormal closure 1006 even when the
// first peer sent a valid WebSocket close frame. Unexpected transport loss is
// translated to 1011 so the proxy still terminates with a valid close frame.
// errAzureCodexWebSocketDivert says an upstream Codex websocket message was a
// capacity failure the Azure fallback will absorb: the message must not reach
// the client (Codex treats it as terminal), the session is already pinned,
// and both connections close so the client reconnects — its next upgrade is
// refused with 426, which is the one status Codex answers by switching to the
// HTTP transport, where the sticky pin serves the turn from Azure.
var errAzureCodexWebSocketDivert = errors.New("codex websocket turn diverted to the azure fallback")

// errCodexWebSocketReroute says an upstream Codex websocket message was an
// account-level failure (quota): the account is already marked exhausted, the
// message must not reach the client, and the connection closes with 1012 so
// the client reconnects and the account pick lands somewhere usable. No pin:
// the pool's other accounts are free and come first; the fallback catches the
// reconnect only when nothing in the pool can start it.
var errCodexWebSocketReroute = errors.New("codex websocket turn rerouted off an exhausted account")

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

package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// proxyWebSocket opens the client's socket on account. When the provider refuses
// it for that account, the next one opens it. tried is the accounts refused so
// far, nil for a socket that no other account may open.
func (s Server) proxyWebSocket(w http.ResponseWriter, r *http.Request, account accounts.Account, credentialLease *broker.Lease, agentType, sessionID, userEmail, poolModel, compatibilityModel string, upstream *url.URL, azureDivert func(model string) bool, pendingSessionCommit bool, pendingSessionExpectedAccount string, pendingSessionMoveReason accountMoveReason, tried map[string]struct{}) {
	if !webSocketOriginAllowed(r) {
		http.Error(w, "websocket origin not allowed", http.StatusForbidden)
		return
	}

	// A WebSocket is one long-lived physical attempt on the selected account.
	// Keep it in the same live-load signal as streaming HTTP until the
	// connection ends. Broker leases are centrally selected and do not use the
	// local SchedulerRef, so they stay outside this accounting.
	//
	// It takes no admission slot. Upstream #589 held one of an account's six
	// for the socket's whole life, but a Codex socket stays open, idle,
	// between turns (PATCHES §33, §38: turns are counted, not sockets), and
	// this fork's placement neither reads free slots nor spills Codex: the
	// seventh session pinned to an account hung on its upgrade, and every
	// model-less Codex request on that account queued behind it, until some
	// other socket on the account closed.
	releaseInflight := func() {}
	if s.SchedulerRef != nil && s.CredentialBroker == nil {
		releaseInflight = s.SchedulerRef.BeginInflight(schedulerAccountProvider(account.Provider), account.ID)
	}
	defer releaseInflight()

	upstreamURL := cloneURL(r.URL)
	upstreamURL.Scheme = websocketScheme(upstream.Scheme)
	upstreamURL.Host = upstream.Host
	upstreamURL.Path = joinURLPath(upstream.Path, s.pathForUpstream(upstreamURL.Path, account))
	upstreamURL.RawPath = ""

	headers := r.Header.Clone()
	stripWebSocketDialHeaders(headers)
	session.StripSubrouterHeaders(headers)
	s.setDelegatedSessionHeaders(headers, agentType, sessionID)
	stripOutboundForwardingHeaders(headers)
	if !s.upstreamIsSubrouter() {
		// 2026-11-23: no subrouter-internal header reaches a provider (PATCHES 101).
		stripInternalHeaders(headers)
	}
	setAccountAuthHeaders(headers, account, compatibilityModel)
	transcriptRequestID := nextTranscriptRequestID()
	r = r.WithContext(withTranscriptRequestID(r.Context(), transcriptRequestID))
	s.recordWebSocketMeta(r, transcriptRequestID, upstreamURL, headers, agentType, sessionID, userEmail, account, upstream)

	regionPlan := codexWebSocketRegionPlanFrom(r.Context())
	if regionPlan != nil && regionPlan.allFaulted {
		http.Error(w, errCodexRegionsFaulted.Error(), http.StatusServiceUnavailable)
		return
	}
	dialed := time.Now()
	upstreamConn, response, upstreamSlot, err := s.dialCodexWebSocket(r.Context(), regionPlan, upstreamURL.String(), headers)
	// Codex opens every model turn as a websocket, and this dial does not go
	// through Server.transport(): it is the same evidence about this machine's
	// own network that a peer's breaker reads before it ends holds (PATCHES
	// §54). A handshake refused with a status is the upstream answering. The
	// dial carries the client's context (upstream #665), so a dial the client
	// cancelled is no evidence (clientGone), and a failed dial through an
	// egress region is that region's, not this machine's.
	if peers := s.peers(); len(peers) > 0 && (err == nil || response != nil || upstreamSlot == codexRegionLocalSlot) {
		answered := err == nil || response != nil
		if answered {
			noteConnected(peers, time.Now())
		}
		noteLocalUpstream(peers, answered, r.Context().Err() != nil, time.Now())
	}
	if err != nil {
		status := 502
		if response != nil {
			status = response.StatusCode
		}
		// Log it. A failed dial previously produced no log line at all, so a
		// client seeing "Connection reset without closing handshake" left
		// nothing behind to explain it: the whole log had zero websocket
		// entries despite every attempt failing. The upstream's status and the
		// first bytes of its body are what distinguish an edge challenge from
		// an origin rejection, and they are discarded once this returns.
		if s.Logger != nil {
			s.Logger.Warn("websocket upstream dial failed",
				"agent", agentType,
				"session", sessionID,
				"account", account.ID,
				"upstream", upstreamURL.Host,
				"region", s.codexRegions.name(upstreamSlot),
				"path", upstreamURL.Path,
				"status", status,
				"error", err,
				"upstream_server", websocketResponseHeader(response, "Server"),
				"cf_mitigated", websocketResponseHeader(response, "Cf-Mitigated"),
				"cf_ray", websocketResponseHeader(response, "Cf-Ray"),
				"content_type", websocketResponseHeader(response, "Content-Type"))
		}
		message := err.Error()
		if credentialLease != nil {
			var responseHeader http.Header
			if response != nil {
				responseHeader = response.Header
			}
			s.reportCredentialLease(
				credentialLease.ID,
				account.Provider,
				account.AuthMode,
				status,
				responseHeader,
			)
		} else if refused, reason := s.markRefusedSocket(account, poolModel, response); refused {
			pickErr := errors.New("no other account may open this socket")
			var next accounts.Account
			if tried != nil {
				tried[account.ID] = struct{}{}
				next, pickErr = s.oauthRetryCandidate(r.Context(), account.Provider, agentType, sessionID, userEmail, poolModel, tried, codexOAuthRequiredPath(r.URL.Path), false)
			}
			if pickErr == nil && reason != "" && handsBack(w, r, string(reason)) {
				return
			}
			if pickErr == nil {
				releaseInflight()
				s.SchedulerRef.NoteRouted(schedulerAccountProvider(next.Provider), next.ID)
				markTrafficAccount(r.Context(), next.ID)
				if reason != "" {
					if !pendingSessionCommit {
						pendingSessionExpectedAccount = account.ID
					}
					pendingSessionCommit, pendingSessionMoveReason = true, reason
				}
				s.proxyWebSocket(w, r, next, nil, agentType, sessionID, userEmail, poolModel, compatibilityModel, s.upstreamForRequest(r.URL.Path, next), azureDivert,
					pendingSessionCommit, pendingSessionExpectedAccount, pendingSessionMoveReason, tried)
				return
			}
			if reason == accountMoveCredential {
				var others []accounts.Account // that may open the socket too
				if tried != nil {
					others = filterAccountsForProvider(s.accountListContext(r.Context()), accounts.ProviderCodex)
				}
				pickErr = s.loginRefusedError(account, others, poolModel)
			}
			if reason == accountMoveCredential || reason == accountMoveUsageLimit && tried != nil {
				w.Header().Set(subrouterReasonHeader, accountSelectionFailureReason(pickErr))
				s.writeAccountSelectionUnavailable(w, r, pickErr)
				return
			}
		}
		if status == http.StatusTooManyRequests {
			// Codex ends a turn whose 429 names no time.
			w.Header().Set("Retry-After", strconv.FormatInt(s.clientRetryAfter(r, ceilSeconds(time.Until(s.pauseEnds(account.Provider, poolModel, "", time.Now())))), 10))
		}
		http.Error(w, message, status)
		return
	}
	s.hearLogin(account, nil, dialed)
	link := newWebSocketUpstreamLink(upstreamConn)
	link.setRegion(upstreamSlot)
	link.regional = regionPlan != nil
	defer link.close()
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}

	// A SUCCESSFUL upgrade used to log nothing at all. Only the dial failure
	// above had a log line, so a working pool produced an empty log while a
	// broken one was loud -- exactly backwards. Codex opens every model turn as
	// a websocket, so on a daemon serving Codex this was every turn: the account
	// that spent the quota appeared nowhere.
	//
	// Same message as the HTTP path on purpose, with the same fields in the same
	// order, so existing greps and log tooling pick both up and `transport`
	// tells them apart.
	if s.Logger != nil {
		s.Logger.Info("proxy request",
			"agent", agentType,
			"session", sessionID,
			"user_hash", userEmailHash(userEmail),
			"account", account.ID,
			"method", r.Method,
			"path", r.URL.Path,
			"upstream", upstreamURL.Host,
			"transport", "websocket",
			"remote_addr", clientRemoteIP(r),
			"user_agent", r.UserAgent(),
			"caller", requestCallerLabel(r))
	}

	upgrader := websocket.Upgrader{}
	responseHeader := http.Header{}
	if response != nil {
		responseHeader = cloneWebSocketResponseHeaders(response.Header)
	}
	// Name the account, as HTTP responses do: when this daemon is the peer,
	// the forwarding side records it on the session's hold, which otherwise
	// could only say "somewhere on the peer".
	if account.ID != "" {
		responseHeader.Set(subrouterAccountHeader, account.ID)
	}
	hideServingAccount(r, responseHeader)
	if regionPlan != nil {
		responseHeader.Set(codexRegionHeader, s.codexRegions.name(upstreamSlot))
	}
	clientConn, err := upgrader.Upgrade(w, r, responseHeader)
	if err != nil {
		return
	}
	markWebSocketUpgraded(r.Context())
	defer clientConn.Close()
	if pendingSessionCommit {
		if err := s.commitSuccessfulHTTPResponseWithReason(nil, agentType, sessionID, pendingSessionExpectedAccount, account.ID, userEmail, pendingSessionMoveReason); err != nil {
			if s.Logger != nil {
				s.Logger.Warn("closing websocket after session reassignment persistence failed", "agent", agentType, "session", sessionID, "account", account.ID, "error", err)
			}
			return
		}
	}
	clientConn.SetReadLimit(maxWebSocketMessageBytes)
	upstreamConn.SetReadLimit(maxWebSocketMessageBytes)

	modelState := &webSocketModelState{
		model:    compatibilityModel,
		turns:    webSocketTurnGate{lifecycle: s.Lifecycle},
		realtime: codexLivePath(r.URL.Path),
	}
	defer modelState.turns.releaseAll()
	if account.Provider == accounts.ProviderCodex && !modelState.realtime {
		stopWatching := modelState.turns.closeWhenRetired(func() {
			closeWebSocketWithServiceRestart(clientConn, "subrouter is restarting; reconnect")
			link.close()
		})
		defer stopWatching()
	}
	// A connection that could dial other regions retries a self-contained
	// turn there behind the open socket, a few times, before falling back
	// to the 1012 reconnect (upstream #666). Dormant without egress regions
	// (SUBROUTER_CODEX_EGRESS_PROXIES): link.regional is false.
	modelState.regionRetry = link.regional && !modelState.realtime &&
		account.Provider == accounts.ProviderCodex
	if modelState.regionRetry {
		regionKey := azureCodexSessionKeyFor(agentType, sessionID)
		link.redial = func(ctx context.Context) (*websocket.Conn, error) {
			slot := link.nextRedialSlot(s.codexRegions, webSocketTurnModel(modelState, compatibilityModel), codexFaultFrom(r.Context()), regionKey)
			conn, response, err := s.codexWebSocketDialer(slot).DialContext(ctx, upstreamURL.String(), headers)
			if err == nil {
				link.setRegion(slot)
			} else if response == nil && slot != codexRegionLocalSlot && ctx.Err() == nil {
				s.codexRegions.note(webSocketTurnModel(modelState, compatibilityModel), slot, true)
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
					if credentialLease != nil {
						s.reportCredentialLease(credentialLease.ID, account.Provider, account.AuthMode, response.StatusCode, response.Header)
					}
					return nil, webSocketRedialCredentialError{err: err}
				}
				return nil, err
			}
			conn.SetReadLimit(maxWebSocketMessageBytes)
			return conn, nil
		}
	}
	if s.TokenUsage != nil {
		modelState.usageClient, modelState.usageClientBlocking = s.TokenUsage.tokenUsageClient(r, userEmail)
		if tokenUsageTrackedSession(r, sessionID) {
			modelState.usageSessionKey = tokenUsageSessionKey(account.Provider, agentType, sessionID)
		}
	}
	var leaseFailureReported atomic.Bool
	reportLeaseFailure := func(statusCode int) {
		if credentialLease == nil ||
			!leaseFailureReported.CompareAndSwap(false, true) {
			return
		}
		s.reportCredentialLease(
			credentialLease.ID,
			account.Provider,
			account.AuthMode,
			statusCode,
			nil,
		)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s.copyWebSocketMessages(r.Context(), account.Provider, agentType, sessionID, userEmail, account.ID, poolModel, modelState, "client_to_upstream", clientConn, link, nil, nil, false)
		link.close()
	}()
	go func() {
		defer wg.Done()
		s.copyWebSocketMessages(r.Context(), account.Provider, agentType, sessionID, userEmail, account.ID, poolModel, modelState, "upstream_to_client", clientConn, link, reportLeaseFailure, azureDivert,
			credentialLease == nil && s.CredentialBroker == nil && (s.peerForwardingAllowed(r) || decidedBehind(r)))
		_ = clientConn.Close()
	}()
	wg.Wait()
	if credentialLease != nil &&
		leaseFailureReported.CompareAndSwap(false, true) {
		s.reportCredentialLease(
			credentialLease.ID,
			account.Provider,
			account.AuthMode,
			http.StatusSwitchingProtocols,
			nil,
		)
	}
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

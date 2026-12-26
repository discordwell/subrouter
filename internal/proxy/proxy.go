package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

func userEmailHash(value string) string {
	value = session.NormalizeUserEmail(value)
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

// proxyHandler builds the routing handler and publishes successful quota
// response evidence before the response is written to the client.
func (s Server) proxyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Token usage latency runs from here, when the request arrived.
		requestStarted := time.Now()
		if baseURLProbeRequest(r) {
			if s.RequireSessionLease || !s.localProxyAuthorized(r) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// The client-facing proxy is intentionally transport-shaped. ChatGPT and
		// Codex add endpoints and HTTP verbs over time, so an unsupported verb
		// must not make the proxy stale. Keep the two methods that can turn this
		// service into a generic tunnel out of the forwarding surface. CONNECT
		// would permit arbitrary TCP tunnelling; TRACE can reflect credentials.
		if injectedProxyFault != nil && injectedProxyFault(r) {
			// Only builds with the subrouter_bakefault tag set this; see
			// bake_fault_injection.go.
			http.Error(w, "injected proxy fault", http.StatusBadGateway)
			return
		}
		if !proxyMethodAllowed(r.Method) {
			w.Header().Set("Allow", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		caller, authorized := s.proxyCaller(r)
		if !authorized {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// Whose credential this is rides the request to the proxy request log
		// line and to hideServingAccount (PATCHES §43).
		r = withRequestCaller(r, caller)
		if caller.role == accesstoken.RoleMembership {
			// Before the session lease below, which installs its own account
			// header on r.
			dropAccountSelectors(r.Header)
		}
		if !s.RequireSessionLease && rootHealthProbeRequest(r) {
			if s.rootHealth != nil {
				s.rootHealth.ServeHTTP(w, r)
				return
			}
			s.handleHealth(w, r)
			return
		}
		// The client's model, read before the session lease, the realtime
		// call or a Fable rewrite below can change what r names (PATCHES §119).
		r = withClientModel(r, s.MaxBodyBytes)
		agentType := session.ExtractAgentType(r)
		requestProvider := providerForRequest(agentType, r.URL.Path)
		if requestProvider == accounts.ProviderCodex && strings.HasPrefix(r.URL.Path, "/v1/live/") && !codexLivePath(r.URL.Path) {
			http.Error(w, "invalid realtime call id", http.StatusBadRequest)
			return
		}
		if requestProvider == accounts.ProviderCodex && r.Method == http.MethodPost && r.URL.Path == "/v1/live" && s.Upstream == nil {
			if err := rewriteRealtimeCallBody(r); err != nil {
				http.Error(w, "invalid realtime call: "+err.Error(), http.StatusBadRequest)
				return
			}
			r.URL.Path = "/backend-api/codex/realtime/calls"
			r.URL.RawPath = ""
			query := r.URL.Query()
			query.Set("intent", "quicksilver")
			query.Set("architecture", "avas")
			r.URL.RawQuery = query.Encode()
		}
		modelCatalogRequest := requestProvider == accounts.ProviderCodex && codexModelCatalogRequest(r)
		sessionID := session.ExtractID(r, s.MaxBodyBytes)
		if modelCatalogRequest {
			sessionID = codexModelCatalogSessionID
		}
		var boundLease *sessionLease
		if lease, presented, err := s.resolveSessionLease(r); presented {
			if err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			if !lease.allowsRequest(r) {
				http.Error(w, "session lease does not allow the requested endpoint", http.StatusForbidden)
				return
			}
			if err := lease.validateRequestModel(r); err != nil {
				if s.Logger != nil {
					s.Logger.Warn("session lease model request rejected",
						"provider", lease.Provider,
						"model", lease.Model,
						"method", r.Method,
						"path", r.URL.Path,
						"content_type", r.Header.Get("Content-Type"),
						"content_encoding", r.Header.Get("Content-Encoding"),
						"content_length", r.ContentLength,
						"reason", err,
					)
				}
				http.Error(w, "session lease does not allow the requested model", http.StatusForbidden)
				return
			}
			boundLease = &lease
			agentType = lease.Agent
			sessionID = lease.SessionKey
			requestProvider = lease.Provider
			r.Header.Set("X-Subrouter-Agent", lease.Agent)
			r.Header.Set("X-Subrouter-Session", lease.SessionKey)
			r.Header.Set("X-Subrouter-Account-ID", lease.AccountID)
			if lease.Model != "" {
				r.Header.Set("X-Subrouter-Model", lease.Model)
			}
		} else if s.RequireSessionLease {
			http.Error(w, "session lease required", http.StatusUnauthorized)
			return
		}
		if serveCodexWorkspaceDiscovery(w, r) {
			return
		}
		if requestProvider == accounts.ProviderCodex && codexLivePath(r.URL.Path) && r.URL.Path != "/v1/live" && s.Upstream == nil {
			callID := strings.TrimPrefix(r.URL.Path, "/v1/live/")
			assignment, ok := s.Sessions.Get("codex-realtime", sessionID+":"+callID)
			if !ok {
				http.Error(w, "realtime call is not bound to this session; start a new voice call", http.StatusNotFound)
				return
			}
			if forced := session.ExtractAccountID(r); forced != "" && forced != assignment.AccountID {
				http.Error(w, "realtime call account does not match requested account", http.StatusConflict)
				return
			}
			r.Header.Set("X-Subrouter-Account-ID", assignment.AccountID)
			// Keep this call's forced identity separate from the chat session;
			// reconnecting voice must not move subsequent text turns back.
			agentType = "codex-realtime"
			sessionID += ":" + callID
		}
		r = s.withCodexFault(r)
		routingRequest := r
		if modelCatalogRequest && boundLease == nil {
			var pinnedCatalogAccount string
			routingRequest, pinnedCatalogAccount = s.codexModelCatalogRoutingRequest(r)
			if pinnedCatalogAccount != "" {
				sessionID = codexPinnedModelCatalogSessionID(pinnedCatalogAccount)
			}
		}
		// A caller-supplied account selector is a strict per-request binding, not
		// a preference. Session leases install the same header internally but are
		// already exact-bound by their lease, so keep this flag scoped to ordinary
		// caller routing.
		forcedAccountID := ""
		forcedAccountSelection := false
		noRetry := subrouterNoRetryRequest(routingRequest)
		if boundLease == nil {
			var err error
			forcedAccountID, forcedAccountSelection, err = session.ExtractAccountIDWithPresence(routingRequest)
			if err != nil {
				http.Error(w, "invalid forced account selector", http.StatusBadRequest)
				return
			}
		}
		// A peer's targeted forward (PATCHES §31) is a HARD placement, stricter
		// than a preference and, unlike X-Subrouter-Account-ID, judged by the
		// new-session verdict. Folding it into forcedAccountSelection disarms
		// every stage that could substitute another account or re-forward:
		// peerAllowed, Fable/Bedrock, Opus substitution, Azure, usage-limit and
		// Codex-overload failover. (The same-account overload/capacity retries
		// stay: targetedOverloadRetryTransport, and the Codex capacity layer
		// as its ladder only.) Selection reads the header itself, like the
		// forced one, and refuses rather than substitutes (target_placement.go).
		targetAccountID := ""
		if boundLease == nil && s.CredentialBroker == nil && !forcedAccountSelection {
			targetAccountID = targetAccountFromRequest(routingRequest)
		}
		forcedAccountSelection = forcedAccountSelection || targetAccountID != ""
		preferredAccountID := ""
		if !forcedAccountSelection {
			preferredAccountID = session.NormalizeAccountID(routingRequest.Header.Get("X-Subrouter-Preferred-Account-ID"))
		}
		// The peer pool (remote_pool.go) is one more failover stage, so it obeys
		// the same two switches the local stages do: a strict account pin must
		// be served by that account or fail, and X-Subrouter-No-Retry (the
		// cutover canary) gets exactly one observable attempt. Every hook that
		// can hand this request to the peer checks it.
		peerAllowed := !noRetry && !forcedAccountSelection
		// A chat that this daemon has no account for is for the daemon behind its
		// front to place, if one is there: it sees more accounts than this one.
		placesOnPeers := peerAllowed && !decidedBehind(r)

		if s.Lifecycle != nil && s.Lifecycle.Draining() && !holdRetry(r) && !s.allowDrainingProxyRequest(agentType, sessionID) {
			w.Header().Set(relay.ReasonHeader, relay.ReasonDraining)
			http.Error(w, "subrouter is draining", http.StatusServiceUnavailable)
			return
		}
		if !holdRetry(r) && !countedByItsFront(r) {
			defer s.Lifecycle.BeginProxyRequest()()
		}
		progress := progressOf(r.Context())
		progress.identify(agentType, sessionID)
		progress.at(phaseRouting, "")
		// Claude Fable routing order: subscription pool (Max accounts) first, then
		// AWS Bedrock, then the dedicated Anthropic API key. The fallback stages
		// run when the pool gives up (usageLimitRetryTransport exhausts failover)
		// or cannot start (no usable OAuth account). Other Claude models use the
		// normal pool unchanged.
		requestModel := session.ExtractModel(routingRequest, s.MaxBodyBytes)
		// The session is settled (lease, realtime call and catalog rewrites
		// done) and nothing has been served: the client-boundary transcript
		// learns its file here (PATCHES §71).
		identifyClientExchange(r, agentTypeForProviderSession(agentType, requestProvider), sessionID, requestModel)
		requestPoolModel := ""
		retryPoolModel := requestModel
		fableFallbackConfigured := false
		opusSubstitutable := false
		if requestProvider == accounts.ProviderClaude {
			requestPoolModel = claudePoolModel(requestModel)
			retryPoolModel = requestPoolModel
			// A Fable Messages call on the local subscription pool. boundLease ==
			// nil and CredentialBroker == nil carry over to the Opus stage too: a
			// bound lease pins the model, so serving a different one would violate
			// the lease contract. A forced account selector or X-Subrouter-No-Retry
			// disarms every stage, Opus included: a strict pin must be served by
			// that account or fail, and a canary gets one observable attempt.
			fableRequest := !noRetry && !forcedAccountSelection && boundLease == nil && s.CredentialBroker == nil &&
				claudeFableModel(requestModel) &&
				r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/v1/messages")
			fableFallbackConfigured = fableRequest && s.claudeFableEnabled()
			// Opus substitution is the chain's LAST stage and, unlike Bedrock and
			// the dedicated API key, needs nothing configured: Fable and Opus are
			// metered separately on the same subscription.
			opusSubstitutable = fableRequest
		}
		opusSubstituted := false
		// Bedrock-primary: when enabled, serve Fable straight from Bedrock before
		// touching the subscription pool. A non-2xx or unreachable Bedrock restores
		// the body and falls through to the normal pool path (which still carries
		// its own Bedrock/API-key fallback), so this never hard-fails Fable.
		if preferredAccountID == "" && s.FableBedrockPrimary && fableFallbackConfigured && s.Bedrock != nil && s.Bedrock.configured() {
			if s.serveRecorded(w, r, agentTypeForProviderSession(agentType, requestProvider), sessionID, "fable-bedrock-primary", s.serveClaudeFableBedrockPrimary) {
				return
			}
		}
		sessionAgentType := agentTypeForProviderSession(agentType, requestProvider)
		// Codex Azure fallback: the pool stays primary, and Azure answers only
		// after the pool has spent its retry budget or cannot start. Once it
		// has answered, the session is pinned so the following turns reuse the
		// same Azure prompt cache instead of alternating providers, which would
		// re-upload the whole conversation as a cache miss every turn.
		azureCodexConfigured := !forcedAccountSelection && boundLease == nil && s.CredentialBroker == nil &&
			requestProvider == accounts.ProviderCodex && s.AzureCodex.configured() &&
			azureCodexRequest(r.Method, r.URL.Path)
		azureCodexSessionKey := ""
		// A forced request must never quietly fall through to the pool: it is
		// the command that proves the Azure route works, so a misconfigured
		// endpoint has to surface as an error rather than a ChatGPT answer.
		if azureCodexForced(r) && requestProvider == accounts.ProviderCodex {
			if !azureCodexRequest(r.Method, r.URL.Path) {
				http.Error(w, "exclusive Codex providers support only POST /responses; this request will not use the subscription pool", http.StatusBadRequest)
				return
			}
			if forcedCodexProvider(r) == "conflict" {
				http.Error(w, "choose only one Codex provider: Azure or OpenAI", http.StatusBadRequest)
				return
			}
			if !azureCodexConfigured {
				http.Error(w, azureCodexForceUnavailableMessage(s, boundLease != nil, r), http.StatusServiceUnavailable)
				return
			}
			if s.serveRecorded(w, r, sessionAgentType, sessionID, "azure-codex", func(w http.ResponseWriter, r *http.Request) bool {
				return s.serveAzureCodex(w, r, azureCodexSessionKeyFor(sessionAgentType, sessionID), -1, "forced", false)
			}) {
				return
			}
			http.Error(w, forcedCodexProvider(r)+" codex route could not serve this request; configure an API-key endpoint for this provider and check the daemon log", http.StatusBadGateway)
			return
		}
		if azureCodexConfigured {
			azureCodexSessionKey = azureCodexSessionKeyFor(sessionAgentType, sessionID)
			if !noRetry {
				if pinned, found := s.azureCodexSessions.lookup(azureCodexSessionKey); found {
					if s.serveRecorded(w, r, sessionAgentType, sessionID, "azure-codex", func(w http.ResponseWriter, r *http.Request) bool {
						return s.serveAzureCodex(w, r, azureCodexSessionKey, pinned, "sticky_session", true)
					}) {
						return
					}
				}
			}
		}
		// A side request (telemetry, count_tokens, MCP on the conversation's
		// key) reads where the conversation lives and never moves it: no pin,
		// no sticky re-pick, no comparator, and a peer hold it only follows.
		sideChannel := sideChannelRequest(requestProvider, sessionAgentType, sessionID, r)
		// A relay's turn whose session lives on another box goes there, and
		// that box decides the rest (PATCHES §153). One that this daemon's own front
		// brings on another main model is placed here (startOf), and so is one that its box
		// sends back (goBehind).
		freed := countedByItsFront(r) && (relayTurnOf(r.Context()).mustLeave() || s.changesMainModel(r, requestProvider, sessionAgentType, sessionID, requestModel))
		if peerAllowed && boundLease == nil && !freed && s.sendToItsBox(w, r, requestProvider, sessionAgentType, sessionID) {
			return
		}
		// The client's model, before any rewrite below, on a turn this daemon
		// places. A turn the Bedrock-primary stage above served is on no pool
		// account, so it records nothing. A change of it releases the session
		// from its pin and its hold for this turn (PATCHES §114).
		var mainModelRelease *mainModelRelease
		if mainModel := s.mainModelOfTurn(r, requestProvider, sessionID, requestModel,
			!peerAllowed || boundLease != nil || s.CredentialBroker != nil); mainModel != "" {
			mainModelRelease = s.releaseOnMainModelChange(sessionAgentType, sessionID, mainModel)
		}
		// What a forward to the peer may do to the session's hold: a model
		// turn the peer takes sets it; a turn served there for a non-eviction
		// reason leaves it alone; a side request only ever reads it.
		peerHoldMode, oneTurnHoldMode := remotePoolHoldSet, remotePoolHoldNone
		if sideChannel {
			peerHoldMode, oneTurnHoldMode = remotePoolHoldReadOnly, remotePoolHoldReadOnly
		}
		userEmail := session.ExtractUserEmail(r)
		var account accounts.Account
		// Set by selection: how much the chosen local account actually has
		// left, which is what the peer gets compared against.
		localCapacity := routingCapacity{}
		// One client request's cross-pool state (PATCHES §31): what failed on
		// which peer this turn, and the refusal bound, shared by every entry
		// point below that can forward. crossPool is the turn's ranking, set
		// only when this turn may go to a peer.
		turn := newRemotePoolTurn(r.Context())
		turn.mainModelRelease = mainModelRelease
		// Logged at the turn's first placement decision; a turn that reaches
		// none logs it here, placed nowhere.
		defer s.logMainModelRelease(turn, "", "")
		// A subagent is placed on its own, under its own session id (PATCHES
		// §115, §141, subagent_placement.go).
		subagent, ownPlacement := s.subagentOwnPlacement(r, requestProvider, sessionAgentType, sessionID, requestPoolModel,
			sideChannel, !peerAllowed || boundLease != nil || s.CredentialBroker != nil)
		if ownPlacement {
			sessionID = subagent.session
			defer s.noteSubagentPlaced(subagent)
		}
		// The turn's placement in flight (PATCHES §117), on a turn that counts
		// as live once under way; a side request places nothing.
		if !sideChannel && activeSessionRequest(sessionAgentType, r) {
			turn.placement = s.openPlacement(sessionAgentType, sessionID)
			defer turn.placement.endTurn(r.Context())
			r = r.WithContext(withPlacement(r.Context(), turn.placement))
		}
		// A subagent's Fable turn does not move its session: on a pinned
		// account whose Fable pool is spent but which serves Opus, it is
		// served there as Opus (claude_subagent_fable.go). A held session's
		// turn is decided in serveHeldTurn; a local pin is rewritten here, so
		// selection keeps the session on its account on the Opus pool.
		turn.subagentFable = opusSubstitutable && !sideChannel && !ownPlacement && claudeSubagentRequest(r)
		if decidedBehind(r) && !turn.subagentFable {
			// Fable becomes Opus only once no account has it, and the daemon behind
			// this turn's front sees accounts that this one does not.
			opusSubstitutable = false
		}
		turn.fable = opusSubstitutable && !sideChannel && !turn.subagentFable
		if turn.subagentFable && s.pinSubagentFableToOpus(r, sessionAgentType, sessionID) {
			requestPoolModel, retryPoolModel = agentclaude.OpusFeature, agentclaude.OpusFeature
			opusSubstituted, fableFallbackConfigured = true, false
		}
		// A session the Codex websocket quota failover forced off its account
		// mid-socket (markForcedRerank): this turn is that forced switch, so
		// it re-ranks across every pool like a hold ended by force. Local can
		// serve it, so no peer is asked untargeted (targetedOnly).
		forcedRerank := !sideChannel && peerAllowed && s.ActiveSessions.takeForcedRerank(sessionAgentType, sessionID)
		if forcedRerank {
			if handsBack(w, r, string(accountMoveUsageLimit)) {
				return
			}
			turn.forcedSwitch = true
		}
		if why := s.leaveFor(r, sessionAgentType, sessionID); why != "" {
			turn.leaves(why)
		}
		if brought := relayTurnOf(r.Context()); brought != nil && brought.others {
			ranking := s.newCrossPoolRanking(r, requestProvider, requestPoolModel, turn)
			ranking.targetedPeersOnly()
			if !peerAllowed || !s.servePeersAlone(w, r, ranking, sessionAgentType, sessionID, peerHoldMode, crossPoolLocal{}, "its box does not answer and its cache there is gone; best eligible peer account") {
				w.Header().Set(relay.ReasonHeader, relay.ReasonNoOtherBox)
				http.Error(w, "no other box has room for this session", http.StatusServiceUnavailable)
			}
			return
		}
		var crossPool *crossPoolRanking
		var credentialLease *broker.Lease
		var pendingSessionCommit bool
		var pendingSessionExpectedAccount string
		// The account selection chose, before its refresh could fail over
		// (refreshSelectedAccount), and whether the session is pinned there.
		var selectedAccountID string
		sessionPinned := false
		var pendingSessionMoveReason accountMoveReason
		var placementReservation *selectacct.PlacementReservation
		defer func() { placementReservation.Release() }()
		selectionOptions := accountSelectionOptions{
			oauthOnly: modelCatalogRequest, preferredAccountID: preferredAccountID,
			pendingSessionCommit: &pendingSessionCommit, pendingSessionMoveReason: &pendingSessionMoveReason,
			sideChannel: sideChannel, placement: turn.placement,
		}
		// HTTP placements hand the pending debit to the existing routed-request
		// boundary below. WebSocket connection/turn accounting has a separate
		// lifetime and retains its current behavior.
		if !websocket.IsWebSocketUpgrade(r) {
			selectionOptions.placementReservation = &placementReservation
		}
		var err error
		if s.CredentialBroker != nil {
			requiredAuthMode := accounts.AuthMode("")
			if requestProvider == accounts.ProviderCodex &&
				(codexOAuthRequiredPath(r.URL.Path) || modelCatalogRequest) {
				requiredAuthMode = accounts.AuthModeOAuth
			}
			lease, leaseErr := s.CredentialBroker.Lease(r.Context(), broker.LeaseRequest{
				Provider:         requestProvider,
				RequiredAuthMode: requiredAuthMode,
				AgentType:        sessionAgentType,
				SessionID:        sessionID,
				UserEmail:        userEmail,
				PreferAccountID:  preferredAccountID,
				ForceAccountID:   forcedAccountID,
				Model:            session.ExtractModel(routingRequest, s.MaxBodyBytes),
			})
			if leaseErr != nil {
				err = leaseErr
			} else {
				account = lease.Account
				credentialLease = &lease
				if forcedAccountSelection && !accountMatches(account, forcedAccountID) {
					err = fmt.Errorf("requested account %q is unavailable", forcedAccountID)
				}
			}
		} else if peerAllowed && s.resumeWaitingRefugee(w, r, requestProvider, requestPoolModel, sessionAgentType, sessionID, peerHoldMode, turn) {
			return
		} else if peerAllowed && s.serveHeldTurn(w, r, requestProvider, requestPoolModel, sessionAgentType, sessionID, peerHoldMode, turn) {
			// This conversation is already being served by a peer, on the
			// ACCOUNT it was sent for (P4): the held turn names that account
			// (PATCHES §31). Keep it there rather than re-running local
			// selection, because prompt-cache warmth is per ACCOUNT: a local 5h
			// window rolling mid-conversation would otherwise pull the session
			// back and cold-cache it. The hold ends only on a FORCED switch
			// (classifyAccountSwitch): the account is evicted or refused, or the
			// peer declines (its pool is spent) -- or when the session idles
			// past remotePoolDelegationTTLFor, is placed as a refugee from a
			// peer found down, or gives up stranded (unlinkStranded) (PATCHES
			// §54, §67).
			// A turn the peer cannot take now waits for its account until the
			// peer is found down, and is then a refugee (strandedOnPeer,
			// PATCHES §67); a client cancel serves this one turn locally and
			// keeps the hold. A side request follows the hold without
			// refreshing it, and its own 429/503 ends nothing.
			return
		} else if s.clientLeft(w, r, sessionAgentType, sessionID) {
			return
		} else {
			// The ONE cross-pool ranking (PATCHES §31, D7) rides selection
			// for a turn that may go to a peer: every ranking selection runs --
			// a new session, a cold session (P9), a session whose hold just
			// ended by force (P8) -- weighs every eligible peer account next to
			// the local ones. A side request never places, and a held turn that
			// failed transiently is served locally without asking anyone else.
			if placesOnPeers && !sideChannel && !turn.stayLocal && s.peerForwardingAllowed(r) {
				crossPool = s.newCrossPoolRanking(r, requestProvider, requestPoolModel, turn)
				if forcedRerank {
					crossPool.targetedPeersOnly()
				}
			}
			// Read at the call: serveHeldTurn above may have ended a hold by
			// force, which makes this turn a forced switch (P8).
			selectionOptions.forcedSwitch = turn.forcedSwitch
			selectionOptions.mainModelChanged = mainModelRelease != nil
			selectionOptions.crossPool = crossPool
			account, sessionID, userEmail, localCapacity, err = s.accountForSessionProviderWithOptions(
				requestProvider,
				sessionAgentType,
				sessionID,
				routingRequest,
				selectionOptions,
			)
			if err == nil {
				pendingSessionExpectedAccount = account.ID
				selectedAccountID = account.ID
				if s.Sessions != nil {
					if assignment, ok := s.Sessions.Get(sessionAgentType, sessionID); ok {
						pendingSessionExpectedAccount = assignment.AccountID
						sessionPinned = true
					}
				}
				var refreshPendingSessionCommit bool
				account, refreshPendingSessionCommit, err = s.refreshSelectedAccount(
					r.Context(),
					requestProvider,
					sessionAgentType,
					sessionID,
					userEmail,
					routingRequest,
					account,
				)
				// A side request places nothing: a refresh that failed over to
				// another account serves it there and leaves the pin alone.
				pendingSessionCommit = !sideChannel && (pendingSessionCommit || refreshPendingSessionCommit)
				if refreshPendingSessionCommit && !sideChannel {
					pendingSessionMoveReason = accountMoveCredential
				}
				if err == nil && pendingSessionCommit && handsBack(w, r, string(pendingSessionMoveReason)) {
					return
				}
				if err != nil {
					err = fmt.Errorf("refresh selected account: %w", err)
				} else if account.ID != selectedAccountID && placementReservation != nil {
					placementReservation.Release()
					placementReservation = nil
					_, placementReservation, err = pickAndReserveRoutingAccount(r.Context(), s.scheduler(), s.SchedulerRef, []accounts.Account{account})
				}
				if err == nil && refreshPendingSessionCommit && crossPool != nil {
					// The selected account's credential is dead
					// (refreshFailureCannotServe), a FORCED switch (P8):
					// retryAccount named the best LOCAL replacement, and where
					// the session goes is the one ranking over it and every
					// peer account (D7), exactly as a forced switch inside the
					// usage failover is (forcedSwitchAcrossPools). A peer
					// account that won the turn's ranking already stands; the
					// dead account's placement is what is replaced.
					if !crossPool.rankedAlready() || crossPool.placement.Peer == nil {
						forcedScheduler := s.selectionSchedulerFrom(s.scheduler(), retryPoolModel, "")
						localCapacity = s.routingCapacityFor(s.scheduler(), forcedScheduler, account)
						if _, rankErr := crossPool.forcedRerank(forcedScheduler, account); rankErr != nil {
							crossPool.invalidate()
						}
					}
				}
			}
		}
		if targetAccountID != "" && err != nil && !errors.Is(err, errRefreshTransient) {
			// The target cannot take this turn: refuse it before upstream and
			// let the decider recompute (P6). Selection names every refusal it
			// makes, before any session-store write; a refresh verdict against
			// the target arrives as auth_invalid from refreshSelectedAccount,
			// after selection pinned it (KNOWN-ISSUES, §31 gaps). Anything else
			// (a session-store error) takes today's error path below, which
			// answers 503 -- a decline the decider already treats as a refusal
			// of this peer.
			if s.refuseTarget(w, r, sessionAgentType, sessionID, err) {
				return
			}
		}
		if err != nil && errors.Is(err, errRefreshTransient) && s.clientLeft(w, r, sessionAgentType, sessionID) {
			return
		}
		if err != nil && errors.Is(err, errRefreshTransient) {
			// The account's token refresh reached no verdict -- a cancel, a
			// network blip, the token endpoint rate limited. That is not an
			// eviction, so the session keeps its account: this one turn is
			// served by the peer WITHOUT a hold if it can take it, and otherwise
			// fails retryably. Running the no-account chain below instead would
			// hand the session to the peer with an hour-long hold (or bill
			// Bedrock).
			//
			// The turn leaves a measured account for a reason nothing else
			// records, so it is named here and on the decision line: the line
			// used to carry an empty local (account "", local_known=false) and
			// no cause, which read as an unmeasured pool rather than a
			// credential read that ran out its clock (PATCHES §34).
			//
			// account is the one whose refresh reached no verdict. That is the
			// account selection chose -- a warm session's own, or a new
			// session's pick -- unless that one was just found dead and the
			// failover candidate's refresh is the one that reached no verdict;
			// then failed_over_from names the dead account, which a pinned
			// session is still on until its next turn moves it.
			failedOverFrom := ""
			if selectedAccountID != account.ID {
				failedOverFrom = selectedAccountID
			}
			if s.Logger != nil && !endedByClient(r.Context(), err) {
				s.Logger.Warn("selected account refresh reached no verdict; this turn is not served on it",
					"agent", sessionAgentType, "session", sessionID, "account", account.ID,
					"failed_over_from", failedOverFrom, "session_pinned", sessionPinned, "error", err)
			}
			// Selection reports no capacity for a warm session it kept (warm
			// sessions are not compared), so the account is measured here, the
			// way the forced line measures its local candidate.
			local := crossPoolLocal{
				Account:        account.ID,
				Capacity:       s.routingCapacityFor(s.scheduler(), s.selectionSchedulerFrom(s.scheduler(), retryPoolModel, ""), account),
				Cause:          err.Error(),
				FailedOverFrom: failedOverFrom,
			}
			if peerAllowed && !broughtByAFront(r) && s.serveAcrossPeers(w, r, requestProvider, requestPoolModel, sessionAgentType, sessionID, oneTurnHoldMode, turn, local) {
				return
			}
			// No verdict is not a failure the client has to see: the hold
			// (PATCHES §58) waits it out and runs the turn again.
			if r.Context().Err() == nil {
				mark := holdMark{status: http.StatusBadGateway, reason: refreshHoldReason(err),
					agent: sessionAgentType, session: sessionID, account: account.ID}
				if errors.Is(err, errStillRenewing) { // it goes on, and may end any moment
					mark.until = time.Now().Add(renewalPatience / 3)
				}
				noteHoldable(r.Context(), mark)
			}
			w.Header().Set(remotePoolTransientHeader, "1")
			w.Header().Set("Retry-After", "2")
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		var identityRefusal *controlPlaneIdentityError
		if err != nil && errors.As(err, &identityRefusal) {
			// Nothing else may answer a control-plane call: no fallback stage,
			// peer or other account (control_plane.go).
			s.writeControlPlaneIdentityUnavailable(w, r, sessionAgentType, sessionID, identityRefusal)
			return
		}
		if err != nil {
			if s.SchedulerRef != nil && s.CredentialBroker == nil {
				// Turned away is still demand: the reset-credit spender
				// reads it to tell a blocked pool nobody is using from one
				// that is stopping work (see codexPoolLooksBlocked).
				s.SchedulerRef.NoteUnserved(schedulerAccountProvider(requestProvider))
			}
			if fableFallbackConfigured && s.serveRecorded(w, r, sessionAgentType, sessionID, "fable-fallback", s.serveClaudeFableFallback) {
				return
			}
			// No local account takes this turn on the Fable pool, and Bedrock and
			// the dedicated key, when configured, declined it. A peer account
			// with Fable left serves it as Fable before anything is rewritten to
			// Opus (PATCHES §116): the Opus stage below ranks on the Opus pool,
			// where an account whose Fable is spent goes first. After a §71
			// rewrite this is already an Opus turn.
			if opusSubstitutable && !opusSubstituted && crossPool != nil &&
				s.serveFableAcrossPeers(w, r, sessionAgentType, sessionID, peerHoldMode, turn, crossPoolLocal{Cause: err.Error()}) {
				return
			}
			// The Fable pool cannot even start this request: every OAuth account is
			// scored exhausted for the fable quota. Anthropic meters Fable in a
			// separate weekly bucket from the account-wide 5h/7d windows that gate
			// Opus, so the same subscription routinely still has Opus capacity.
			// Rewrite the model and re-run selection against the Opus pool;
			// everything downstream (auth headers, transports, exhaustion
			// accounting, transcripts) then runs unchanged on the correct pool.
			// When the Opus pool is also out, selection fails again and the original
			// Fable error is surfaced verbatim.
			if opusSubstitutable {
				if from, to, undoOpusRewrite, rewritten := s.rewriteRequestToClaudeOpus(r); rewritten {
					// The request now draws on the Opus pool, so the turn's
					// ranking does too: every ranking the Opus selection runs
					// weighs peer accounts on THEIR Opus pool (P2/D7), never on
					// the Fable pool the turn's first ranking read. Local
					// cannot serve Fable, but it can serve Opus, so no peer is
					// asked untargeted (targetedOnly).
					var opusRanking *crossPoolRanking
					if crossPool != nil {
						opusRanking = s.newCrossPoolRanking(r, requestProvider, agentclaude.OpusFeature, turn)
						opusRanking.targetedPeersOnly()
					}
					// Provisional, like the main selection: a session moving off
					// its pin commits only once the Opus account answers 2xx. It
					// used to be written here, before any Opus request went out,
					// so a turn the Opus account refused -- or a peer served --
					// left the session on an account that never answered.
					var opusSelectionPending bool
					opusAccount, opusSession, opusEmail, opusCapacity, opusErr :=
						s.accountForSessionProviderWithOptions(requestProvider, sessionAgentType, sessionID, r,
							accountSelectionOptions{crossPool: opusRanking, pendingSessionCommit: &opusSelectionPending, placement: turn.placement})
					opusPending := false
					if opusErr == nil {
						opusAccount, opusPending, opusErr = s.refreshSelectedAccount(
							r.Context(), requestProvider, sessionAgentType, opusSession, opusEmail, r, opusAccount)
					}
					if opusErr == nil {
						if s.Logger != nil {
							s.Logger.Warn("substituting claude opus for exhausted fable pool",
								"agent", sessionAgentType,
								"session", opusSession,
								"account", opusAccount.ID,
								"from_model", from,
								"to_model", to,
								"stage", "pool_selection",
								"fable_error", err)
						}
						account, sessionID, userEmail, err = opusAccount, opusSession, opusEmail, nil
						localCapacity, crossPool = opusCapacity, opusRanking
						if opusPending || opusSelectionPending {
							// Selection moved the session, or the refresh failed over
							// to another Opus account. As on the main path, that
							// replacement stays provisional until it answers 2xx.
							pendingSessionCommit = true
							pendingSessionExpectedAccount = opusAccount.ID
							if s.Sessions != nil {
								if assignment, ok := s.Sessions.Get(sessionAgentType, opusSession); ok {
									pendingSessionExpectedAccount = assignment.AccountID
								}
							}
						}
						requestPoolModel = agentclaude.OpusFeature
						retryPoolModel = agentclaude.OpusFeature
						opusSubstituted = true
						// The body now names Opus, so the Fable chain must not be
						// handed it: the dedicated Fable API key would be billed for
						// an Opus completion. It was already tried and declined a few
						// lines above, so disarming it here loses nothing.
						fableFallbackConfigured = false
					} else {
						// No local Opus account either. The turn goes on to the
						// peer chain below as the Fable request the client sent:
						// that chain ranks the peers on their FABLE pool (and its
						// untargeted last resort lets the peer run its own chain,
						// Opus stage included), and a held session's later turns
						// are forwarded un-rewritten. Forwarding the rewrite ran
						// the session's first turn on Opus and the rest on Fable
						// (PATCHES section 50).
						undoOpusRewrite()
						if s.Logger != nil {
							s.Logger.Warn("claude opus substitution unavailable; surfacing the fable error",
								"agent", sessionAgentType,
								"session", sessionID,
								"from_model", from,
								"to_model", to,
								"opus_error", opusErr,
								"fable_error", err)
						}
					}
				}
			}
			// Local selection produced nothing usable. This is the primary
			// remote-pool case: the retry transport is only installed once an
			// account exists, so an empty pool never reaches the stage below.
			// The peer is free, so it is asked before the paid Azure stage.
			if err != nil && placesOnPeers && s.serveAcrossPeers(w, r, requestProvider, requestPoolModel, sessionAgentType, sessionID, peerHoldMode, turn, crossPoolLocal{Cause: err.Error()}) {
				return
			}
			// The client pinned an account this daemon does not have: the
			// peers are asked for it, the pin on each forward (PATCHES §124).
			pinOnPeers := pinNotAsked
			if err != nil && forcedAccountID != "" && targetAccountID == "" && !noRetry && pinnedAccountNotFound(err) {
				switch pinOnPeers = s.servePinAcrossPeers(w, r, sessionAgentType, sessionID, forcedAccountID, turn); pinOnPeers {
				case pinServed:
					return
				case pinHeldNowhere:
					err = pinnedAccountNotFoundError{accountID: forcedAccountID, peersAsked: true}
				}
			}
			if err != nil {
				if !noRetry && azureCodexConfigured && s.serveRecorded(w, r, sessionAgentType, sessionID, "azure-codex", func(w http.ResponseWriter, r *http.Request) bool {
					return s.serveAzureCodex(w, r, azureCodexSessionKey, -1, "no_usable_account", true)
				}) {
					return
				}
				if !forcedAccountSelection && azureCodexUpgradeShouldFallBack(s, boundLease, requestProvider, r) {
					http.Error(w, "codex pool has no usable account; retry over https", http.StatusUpgradeRequired)
					return
				}
				// The caller pinned an account whose credential is dead, or that
				// Anthropic has on hold. No retry can serve the pin, and the 503
				// below made Claude Code retry it ten times; answer once, finally
				// (PATCHES section 28, pinned_account_unusable.go). forcedAccountID,
				// not forcedAccountSelection: only the caller's own selector sets
				// it, never a session lease or any other placement that recovers
				// by being asked again.
				if forcedAccountID != "" && pinnedAccountCannotRecover(r.Context(), err) {
					writePinnedAccountUnusable(w, r, requestProvider, forcedAccountID, err)
					return
				}
				// Nothing upstream was tried, so without this the 503 reaches the
				// traffic sample with no account and no class, and the log has no
				// line for it at all (#614). writeAccountSelectionUnavailable
				// carries a broker's Retry-After as before, and a spent pool's
				// next reset (#530).
				reason := accountSelectionFailureReason(err)
				markTrafficErrorClass(r.Context(), reason)
				if s.Logger != nil {
					s.Logger.Warn("account selection failed",
						"agent", sessionAgentType,
						"session", sessionID,
						"provider", requestProvider,
						"pool_model", requestPoolModel,
						"reason", reason,
						"error", err,
						"considered", s.selectionVerdicts(r.Context(), requestProvider, requestPoolModel))
				}
				w.Header().Set(subrouterReasonHeader, reason)
				// The caller pinned an account inside its owner's holdout. The
				// holdout ends with the account's week, not between two tries,
				// and a client that waits hours for a daemon that is gone would
				// ask again for as long: answer once, finally (PATCHES section
				// 89, pinned_account_held_out.go). forcedAccountID, as above.
				var heldOut pinnedAccountHeldOutError
				if forcedAccountID != "" && errors.As(err, &heldOut) {
					score, _ := s.scheduler().LookupScore(schedulerAccountProvider(requestProvider), forcedAccountID)
					writePinnedAccountHeldOut(w, requestProvider, forcedAccountID, score.WeeklyResetAt)
					return
				}
				// Local cannot serve and no peer could be asked: a peer that
				// comes back can serve it, so the hold (PATCHES §58) waits, as
				// for a stranded chat (PATCHES §67), and gives up an hour
				// after its first held turn. However it ends, the client gets
				// a 502 Claude Code retries, not this 503, whose body names
				// the pool's reset. A peer that answered means the pool really
				// is out, and the 503 goes out at once: like a client that
				// left, it ends the chat's chain of held turns.
				if peerAllowed && !sideChannel && heldByAHold(r) {
					if peers := s.peersUnreachable(r, turn); r.Context().Err() == nil && len(peers) > 0 {
						holdForABox(w, r, sessionAgentType, sessionID, peers, "peers_unreachable:"+reason, "no account can serve this turn and no peer could be reached")
						return
					}
					s.endHeldChain(holdMark{agent: sessionAgentType, session: sessionID, stranded: waitsForABox})
				}
				// A pinned account no reachable peer could be asked for waits
				// the same way: the peer that holds it may be stopped, and is
				// woken (PATCHES §122, §124).
				if pinOnPeers == pinUnreached && !sideChannel && heldByAHold(r) && r.Context().Err() == nil {
					holdForABox(w, r, sessionAgentType, sessionID, turn.unsentPeerNames(), "peers_unreachable:"+reason, "the pinned account is not on this daemon and no peer could be reached")
					return
				}
				s.writeAccountSelectionUnavailable(w, r, err)
				return
			}
		}
		// Local vs peer is ONE ranking (PATCHES §31, D7): the shared
		// comparator over this daemon's accounts and every eligible account of
		// every configured peer, each peer account judged by its owner's own
		// published verdict, and for an agent here this machine's own counting
		// double. Selection ran it (the
		// crossPool option) wherever it ranked; this acts on the answer. The
		// reserve is NOT local as a whole -- it is the per-account weekly
		// holdout (Score.Reserve), which selection enforces account by
		// account, and a peer enforces in its verdict.
		//
		// A warm sticky session is never ranked (accountForSessionProviderWithOptions):
		// it stays on its account exactly as a delegated one stays on the
		// peer's. A COLD one is ranked across every pool (owner rule P9) and
		// the decision line says which it was. The winning peer account is
		// TARGETED; a refusal or a failed attempt recomputes the same ranking
		// without it, at most remotePoolMaxTargetRefusals times per turn, then
		// local -- which is still selected, so asking costs no availability.
		//
		// This sits OUTSIDE the `if err != nil` handler above, and that
		// placement is the whole feature: it acts on a selection that
		// SUCCEEDED. Local numbers come from selection's own ForModel-narrowed
		// scheduler, never a post-hoc s.scheduler() lookup, which defaults an
		// unknown account to fully healthy (selectacct/scheduler.go:524).
		//
		// A side request never asks: it would move the conversation on a
		// request that is not one of its turns. A turn whose selection was
		// re-run for the Opus pool acts on the Opus ranking that selection ran
		// (crossPool was replaced with it above).
		if crossPool == nil {
			s.logMainModelRelease(turn, account.ID, "")
		}
		if crossPool != nil && s.serveCrossPoolDecision(w, r, sessionAgentType, sessionID, peerHoldMode,
			crossPoolLocal{Account: account.ID, Capacity: localCapacity}, crossPool) {
			return
		}
		// A broker lease already carries its own short-lived credential and the
		// account is not in the local store, so refreshing it here would strip
		// the very token the lease provided. The non-broker branch above does
		// its own refresh.
		if boundLease != nil && !boundLease.allowsAccount(account) {
			http.Error(w, "session lease account binding is unavailable", http.StatusServiceUnavailable)
			return
		}
		markTrafficAccount(r.Context(), account.ID)

		auth := account.AuthorizationHeader()
		if auth == "" {
			if fableFallbackConfigured && s.serveRecorded(w, r, sessionAgentType, sessionID, "fable-fallback", s.serveClaudeFableFallback) {
				return
			}
			if !noRetry && azureCodexConfigured && s.serveRecorded(w, r, sessionAgentType, sessionID, "azure-codex", func(w http.ResponseWriter, r *http.Request) bool {
				return s.serveAzureCodex(w, r, azureCodexSessionKey, -1, "no_usable_credential", true)
			}) {
				return
			}
			if !forcedAccountSelection && azureCodexUpgradeShouldFallBack(s, boundLease, requestProvider, r) {
				http.Error(w, "codex pool has no usable credential; retry over https", http.StatusUpgradeRequired)
				return
			}
			http.Error(w, "selected account has no usable credential", http.StatusServiceUnavailable)
			return
		}

		endActive := func() {}
		if activeSessionRequest(sessionAgentType, r) {
			endActive = s.ActiveSessions.Begin(sessionAgentType, sessionID)
			defer endActive()
		}

		setAccountAuthHeaders(r.Header, account, requestModel)

		upstream := s.upstreamForRequest(r.URL.Path, account)
		if upstream == nil {
			http.Error(w, "no upstream configured", http.StatusServiceUnavailable)
			return
		}
		if websocket.IsWebSocketUpgrade(r) {
			// A voice sideband joins an already-created call. Responses-only
			// egress diversion and turn replay cannot recreate that call.
			realtimeSocket := codexLivePath(r.URL.Path)
			var azureDivert func(model string) bool
			if !realtimeSocket && !forcedAccountSelection && boundLease == nil && s.CredentialBroker == nil &&
				requestProvider == accounts.ProviderCodex && s.CodexEgress.configured() {
				// The dial itself goes out of the session's region: its pinned
				// egress, else a region that is not cooling for the model.
				if plan := s.planCodexWebSocketRegions(r.Context(), sessionAgentType, sessionID, retryPoolModel); plan != nil {
					r = r.WithContext(withCodexWebSocketRegionPlan(r.Context(), plan))
				}
				// The divert parameter is named for Azure but any capacity
				// divert fits: egress first, since it is the same model on
				// the same account, then Azure.
				azureDivert = func(model string) bool {
					if s.codexEgressWebSocketDivert(sessionAgentType, sessionID, model) {
						return true
					}
					if s.AzureCodex.configured() {
						return s.azureCodexWebSocketDivert(sessionAgentType, sessionID, model)
					}
					return false
				}
			}
			if !realtimeSocket && azureDivert == nil && !forcedAccountSelection && boundLease == nil && s.CredentialBroker == nil &&
				requestProvider == accounts.ProviderCodex && s.AzureCodex.configured() {
				key := azureCodexSessionKeyFor(sessionAgentType, sessionID)
				if _, pinned := s.azureCodexSessions.lookup(key); pinned {
					// 426 is the one refusal Codex answers by switching the
					// session to the HTTP transport, where the sticky pin
					// serves it from Azure. Any other status ends the turn.
					http.Error(w, "codex session is pinned to the azure fallback; retry over https", http.StatusUpgradeRequired)
					return
				}
				azureDivert = func(model string) bool {
					return s.azureCodexWebSocketDivert(sessionAgentType, sessionID, model)
				}
			}
			var tried map[string]struct{}
			if !realtimeSocket && !forcedAccountSelection && !noRetry && boundLease == nil && s.CredentialBroker == nil {
				tried = map[string]struct{}{}
			}
			s.proxyWebSocket(w, r, account, credentialLease, sessionAgentType, sessionID, userEmail, requestPoolModel, retryPoolModel, upstream, azureDivert, pendingSessionCommit, pendingSessionExpectedAccount, pendingSessionMoveReason, tried)
			return
		}
		proxyRequest := r.Clone(r.Context())
		proxyRequest.URL = cloneURL(r.URL)
		proxyRequest.URL.Path = s.pathForUpstream(proxyRequest.URL.Path, account)
		proxyRequest.URL.RawPath = ""
		if requestProvider == accounts.ProviderCodex {
			ensureCodexCatalogClientVersion(proxyRequest, account)
		}
		session.StripSubrouterHeaders(proxyRequest.Header)
		proxyRequest.Header.Del("X-Subrouter-Preferred-Account-ID")
		// Every outbound attempt (retries, replays, fallbacks, catalog pages)
		// is cloned from proxyRequest, so this covers all of them.
		stripClientAcceptEncoding(proxyRequest.Header)
		s.setDelegatedSessionHeaders(proxyRequest.Header, sessionAgentType, sessionID)
		stripOutboundForwardingHeaders(proxyRequest.Header)
		retryPost := retryableUpstreamPostRequest(requestProvider, proxyRequest)
		postReplayable := false
		if retryPost {
			var replayErr error
			postReplayable, replayErr = makeRequestBodyReplayable(proxyRequest)
			if replayErr != nil {
				http.Error(w, "buffer retryable request body: "+replayErr.Error(), http.StatusBadGateway)
				return
			}
			if !postReplayable && s.Logger != nil {
				s.Logger.Warn("retryable request body exceeds retry buffer", "agent", sessionAgentType, "session", sessionID, "account", account.ID, "method", r.Method, "path", proxyRequest.URL.Path, "content_length", r.ContentLength, "max_bytes", replayablePostMaxBodyBytes)
			}
		}
		transcriptRequestID := nextTranscriptRequestID()
		if clientExchangeFrom(r.Context()) != nil {
			// The client-boundary transcript records this exchange (PATCHES
			// §71); it only learns where the turn was placed.
			noteExchangeServed(r.Context(), localExchangeServed(account, upstream))
		} else {
			s.recordHTTPMeta(proxyRequest, transcriptRequestID, transcriptClientName(r), sessionAgentType, sessionID, userEmail, account, upstream)
			if retryPost && postReplayable {
				s.recordReplayableRequestBody(proxyRequest, transcriptRequestID, sessionAgentType, sessionID)
			} else {
				s.captureRequestBody(proxyRequest, transcriptRequestID, sessionAgentType, sessionID)
			}
		}

		rp := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(upstream)
				stripOutboundForwardingHeaders(pr.Out.Header)
				stripClientAcceptEncoding(pr.Out.Header)
			},
		}
		transport := s.transport()
		if requestProvider == accounts.ProviderCodex {
			// chatgpt.com streams a Codex turn with no Content-Type, and every
			// layer stacked on this transport tells a stream from a body by
			// it: the usage-limit layer's commit, the capacity layer (#373's
			// stream check, #389's stay ladder, the marks and their clear, its
			// commit on the terminal event), the fallbacks, ModifyResponse's
			// commit, and the client. So the label goes on HERE, under all of
			// them. Labelled only as high as the capacity layer (fix-up 389-1),
			// a quota or model-compatibility move the usage-limit layer
			// made was still an opaque body to that layer, which committed the
			// move at EOF: a stream that failed after output pinned the session
			// to the account that failed it. Upstream #450's line as written
			// (proxy.go, sniffContentTypeTransport on s.transport()), limited
			// to Codex: upstream wraps every provider, which is the owner's
			// call, and Codex is the provider whose streams arrive unlabelled.
			// It waits only for the first body bytes and leaves the body byte
			// for byte. Fork, PATCHES section 27, fix-up 389-2.
			transport = sniffContentTypeTransport{base: transport}
		}
		azureCodexFallbackReady := !noRetry && azureCodexConfigured && retryPost && postReplayable
		_, keyedRequestProvider := keyedProviderFor(requestProvider)
		localUsageFailover := account.AuthMode == accounts.AuthModeOAuth &&
			(requestProvider == accounts.ProviderCodex || requestProvider == accounts.ProviderClaude ||
				keyedRequestProvider)
		localUsageFailover = localUsageFailover ||
			(account.AuthMode == accounts.AuthModeAPIKey && (keyedRequestProvider || requestProvider == accounts.ProviderClaude))
		usageRetryMaxAttempts := 0
		installUsageFailover := !noRetry && !forcedAccountSelection && boundLease == nil && retryPost &&
			postReplayable && localUsageFailover && s.CredentialBroker == nil
		if installUsageFailover {
			usageRetryMaxAttempts = s.usageLimitRetryMaxAttempts(r.Context(), requestProvider)
		}
		usageFailoverInstalled := false
		if retryPost && postReplayable {
			requestMaxAttempts := replayablePostMaxAttempts
			quotaRetryBudget := requestMaxAttempts - 1
			if requestProvider == accounts.ProviderClaude && usageRetryMaxAttempts > 0 {
				quotaRetryBudget = usageRetryMaxAttempts - 1
				if quotaRetryBudget < 0 {
					quotaRetryBudget = 0
				}
			}
			requestRetryBudget := newAttemptBudgetWithQuota(requestMaxAttempts-1, quotaRetryBudget)
			// Every layer below reads and updates this one per-request state:
			// the account the request is addressed to, the shared retry budget
			// and the buffered body.
			attempt := &upstreamAttempt{
				server:    &s,
				provider:  requestProvider,
				agent:     sessionAgentType,
				session:   sessionID,
				userEmail: userEmail,
				// Keep the client path, before the initially selected account's
				// auth-mode rewrite, so a mixed-auth retry can derive its own path.
				path:      r.URL.Path,
				poolModel: retryPoolModel,
				account: accounts.Account{
					ID: account.ID, Provider: requestProvider, CredentialVersion: account.CredentialIdentity(),
				},
				// One retry budget per client request, shared by every layer. It
				// is required even without a fallback: otherwise each outer POST
				// replay gets a fresh account-failover allowance and six attempts
				// multiply into 36.
				budget:    requestRetryBudget,
				getBody:   proxyRequest.GetBody,
				forwarded: remotePoolInboundHop(r) > 0,
			}
			var layers upstreamLayers
			if installUsageFailover {
				var fableFallback func() (*http.Response, bool)
				if fableFallbackConfigured {
					fableFallback = func() (*http.Response, bool) {
						fallbackBody, ok := attempt.body(proxyRequest.Context())
						if !ok {
							return nil, false
						}
						return s.claudeFableFallbackResponse(proxyRequest, fallbackBody)
					}
				}
				var fablePeers, opusSubstitute func(reason string) (*http.Response, bool)
				if opusSubstitutable && !opusSubstituted {
					// !opusSubstituted: the handler already moved this request onto the
					// Opus pool, so there is nothing left to substitute - the first of
					// the two no-double-substitution guards (onceOpusSubstitute is the
					// second). Session identity comes from handler scope, not
					// proxyRequest: StripSubrouterHeaders already removed those headers.
					// The Opus pick is a forced switch ranked across every pool, on
					// the Opus pool, wherever this turn may go to a peer.
					var opusCrossPool func(*http.Request, accounts.Account) (*http.Response, bool)
					if crossPool != nil {
						clientPath, clientQuery := r.URL.Path, r.URL.RawQuery
						opusCrossPool = func(opusRequest *http.Request, next accounts.Account) (*http.Response, bool) {
							return s.forcedSwitchAcrossPools(opusRequest,
								s.newCrossPoolRanking(r, requestProvider, agentclaude.OpusFeature, turn),
								s.selectionSchedulerFrom(s.scheduler(), agentclaude.OpusFeature, ""), next,
								sessionAgentType, sessionID, clientPath, clientQuery, "opus_substitute")
						}
						fablePeers = onceRemotePoolStage(func(reason string) (*http.Response, bool) {
							return s.fableStageAcrossPeers(proxyRequest, sessionAgentType, sessionID, clientPath, clientQuery, reason, turn)
						})
					}
					// The pin a successful Opus answer moves the session from: the
					// one the retry transport would commit from (expectedAccount).
					opusExpectedAccount := pendingSessionExpectedAccount
					if opusExpectedAccount == "" {
						opusExpectedAccount = account.ID
					}
					opusSubstitute = onceOpusSubstitute(func(reason string) (*http.Response, bool) {
						return s.claudeOpusSubstituteResponseAcross(
							proxyRequest, sessionAgentType, sessionID, userEmail, account.ID, opusExpectedAccount, reason, opusCrossPool)
					})
				}
				// Armed for every model and both providers, unlike the two stages
				// above: a local pool with no headroom left cannot serve anything,
				// whatever the model. Nil when no peer is configured, which is what
				// keeps this inert by default.
				var remotePool func(reason string) (*http.Response, bool)
				// A forced switch inside local failover recomputes across every
				// pool (P8), with the turn's ranking and next in it; nil wherever
				// this turn may not go to a peer at all.
				var failoverCrossPool func(next accounts.Account, reason string) (*http.Response, bool)
				if placesOnPeers && len(s.peers()) > 0 {
					// Path and query come from r, NOT proxyRequest: line ~2637
					// already rewrote proxyRequest's path via pathForUpstream for
					// the chosen account. That rewrite is identity for Claude but
					// not for Codex, where /backend-api/... has been stripped, and
					// the peer needs what the client actually sent. Session identity
					// likewise comes from handler scope, since
					// StripSubrouterHeaders has removed those headers.
					clientPath, clientQuery := r.URL.Path, r.URL.RawQuery
					// The same ranking and refusal loop as every other entry point,
					// with local absent (it just burned through its accounts), and
					// the same per-turn bound (PATCHES §31).
					remotePool = onceRemotePoolStage(func(reason string) (*http.Response, bool) {
						return s.remotePoolStageAcrossPeers(
							proxyRequest, requestProvider, requestPoolModel, sessionAgentType, sessionID,
							clientPath, clientQuery, reason, turn)
					})
					// Not once-wrapped, and not remotePool: every forced switch of
					// the turn recomputes (the per-turn refusal bound still holds),
					// and one that hands the turn back to local failover must
					// leave the give-up stage armed for when local runs out.
					if crossPool != nil {
						failoverCrossPool = func(next accounts.Account, reason string) (*http.Response, bool) {
							return s.forcedSwitchAcrossPools(proxyRequest, crossPool,
								s.selectionSchedulerFrom(s.scheduler(), retryPoolModel, ""), next,
								sessionAgentType, sessionID, clientPath, clientQuery, reason)
						}
					}
				}
				if decidedBehind(r) {
					failoverCrossPool = func(_ accounts.Account, reason string) (*http.Response, bool) {
						return goBehind(proxyRequest, reason), true
					}
				}
				layers.usageLimit = &usageLimitRetryTransport{
					logger:             s.Logger,
					method:             r.Method,
					upstream:           upstream.Host,
					maxAttempts:        usageRetryMaxAttempts,
					fableFallback:      fableFallback,
					fablePeers:         fablePeers,
					opusSubstitute:     opusSubstitute,
					remotePool:         remotePool,
					crossPool:          failoverCrossPool,
					commitFirstSuccess: pendingSessionCommit,
					expectedAccount:    pendingSessionExpectedAccount,
					pendingMoveReason:  pendingSessionMoveReason,
					peerForwarded:      remotePoolInboundHop(r) > 0,
					placement:          turn.placement,
				}
				usageFailoverInstalled = true
			}
			postMaxAttempts := replayablePostMaxAttempts
			if noRetry {
				// Deployment canaries need one observable upstream attempt. This is
				// independent of forced-account routing, whose ordinary traffic keeps
				// bounded same-account transport recovery.
				postMaxAttempts = 1
			}
			layers.replayablePost = &replayablePostRetryTransport{
				logger:      s.Logger,
				method:      r.Method,
				path:        proxyRequest.URL.Path,
				upstream:    upstream.Host,
				maxAttempts: postMaxAttempts,
			}
			attempt.uploads = largeUploads
			// Installed by default (upstream #389): without the failover it only
			// retries capacity failures on the session's own account (its prompt
			// cache lives there); the failover adds account switching.
			//
			// A TARGETED turn (PATCHES §31) is folded into forcedAccountSelection,
			// but still gets this layer, as the same-account ladder only
			// (codexOverloadFailoverTransport.targeted): a provider-side capacity
			// failure is not the account's, and a box without it handed one bare
			// 503 to the decider, which read it as the box's pool being spent and
			// ended the session's hold (P8). The Claude twin is
			// targetedOverloadRetryTransport, below.
			codexOverloadFailoverReady := !noRetry && (!forcedAccountSelection || targetAccountID != "") &&
				requestProvider == accounts.ProviderCodex && azureCodexRequest(r.Method, r.URL.Path) &&
				account.AuthMode == accounts.AuthModeOAuth && boundLease == nil && s.CredentialBroker == nil
			if codexOverloadFailoverReady {
				layers.codexOverload = &codexOverloadFailoverTransport{
					targeted: targetAccountID != "",
					// The layer below commits this move whatever the reason
					// (commitFirstSuccess); this one must not report it kept.
					pendingCommit: pendingSessionCommit,
					// Read from the buffered, replayable body, so the upstream
					// request is unchanged.
					serviceTier: session.ExtractServiceTier(proxyRequest, s.MaxBodyBytes),
					// Same cached inspection; the decoded length, so a zstd body
					// is not mistaken for a short conversation (§27's size cap).
					inputTokens: codexInputTokensFromBytes(session.ExtractBodySize(proxyRequest, s.MaxBodyBytes)),
				}
			}
			codexEgressReady := !noRetry && s.CodexEgress.configured() &&
				requestProvider == accounts.ProviderCodex && azureCodexRequest(r.Method, r.URL.Path)
			// Region rotation and the capacity outcome record cover every
			// Codex Responses request, with or without a fixed account.
			layers.codexRegional = !noRetry && s.CodexEgress.configured() && requestProvider == accounts.ProviderCodex &&
				azureCodexRequest(r.Method, r.URL.Path) && s.CredentialBroker == nil
			layers.codexOutcome = layers.codexRegional
			if codexEgressReady {
				layers.codexEgress = &codexEgressFallbackTransport{
					sessionKey: azureCodexSessionKeyFor(sessionAgentType, sessionID),
				}
			}
			if azureCodexFallbackReady {
				layers.azureCodex = &azureCodexFallbackTransport{
					sessionKey: azureCodexSessionKey,
					// requestPoolModel, not retryPoolModel: a Codex usage limit is
					// account-wide, so the mark must not be scoped to one model.
					poolModel: requestPoolModel,
				}
			}
			transport = layers.build(transport, attempt)
			// A targeted turn (PATCHES §31) has no usage failover -- it would
			// substitute an account -- but keeps the same-account overload retry
			// that the failover carries for every other Claude turn. It wraps the
			// built stack, so each of its retries is a physical attempt through
			// the layers below (admission, in-flight accounting, error events).
			if !installUsageFailover && targetAccountID != "" && requestProvider == accounts.ProviderClaude && !noRetry {
				transport = targetedOverloadRetryTransport{
					base:    transport,
					logger:  s.Logger,
					agent:   sessionAgentType,
					session: sessionID,
					account: account.ID,
					budget:  requestRetryBudget,
				}
			}
			if layers.codexOutcome {
				transport = codexCapacityOutcomeTransport{base: transport, attempt: attempt}
			}
		} else if (s.SchedulerRef != nil || s.admission != nil) && s.CredentialBroker == nil {
			// Non-replayable requests bypass the retry stack, so give their
			// single physical attempt the same response-lifetime accounting.
			transport = inflightAttemptTransport{
				base: transport,
				attempt: &upstreamAttempt{
					server:    &s,
					provider:  requestProvider,
					agent:     sessionAgentType,
					session:   sessionID,
					path:      r.URL.Path,
					poolModel: requestPoolModel,
					account:   accounts.Account{ID: account.ID, Provider: requestProvider},
				},
			}
		}
		rp.Transport = transport
		pinnedID := ""
		if forcedAccountSelection {
			pinnedID = account.ID
		}
		rp.ModifyResponse = func(response *http.Response) error {
			if requestProvider == accounts.ProviderCodex && r.Method == http.MethodPost && r.URL.Path == "/backend-api/codex/realtime/calls" && response.StatusCode >= 200 && response.StatusCode < 300 {
				callID := realtimeCallID(response.Header.Get("Location"))
				if callID == "" {
					return fmt.Errorf("realtime call response missing valid call id")
				}
				if _, err := s.Sessions.Put("codex-realtime", sessionID+":"+callID, account.ID, userEmail); err != nil {
					return fmt.Errorf("bind realtime call account: %w", err)
				}
			}
			if pendingSessionCommit && !usageFailoverInstalled && response.StatusCode >= 200 && response.StatusCode < 300 {
				if err := s.commitSuccessfulHTTPResponseWithReason(response, sessionAgentType, sessionID, pendingSessionExpectedAccount, account.ID, userEmail, pendingSessionMoveReason); err != nil {
					return fmt.Errorf("persist successful session reassignment: %w", err)
				}
			}
			// ReverseProxy writes this response's status next. A
			// ModifyResponse error below never reaches here, so it still
			// counts as subrouter's own 502.
			markTrafficUpstreamStatus(r.Context(), response.StatusCode)
			defer markUpstreamResponse(r.Context(), true)
			// Name the account that actually answered: after a failover that
			// is not the one this handler started with, and blaming the
			// starting account for another account's 429/401 marked a healthy
			// account exhausted and evicted every warm session on it.
			//
			// The retry transport tags every response with the account that
			// produced it (tagRoutedResponseAccount), and a fallback stage --
			// Bedrock, the API key, the Opus substitute, the peer, Azure -- with
			// an EMPTY account, so nothing is marked on or debited to a
			// subscription that did not answer. The tag replaced the retry
			// transport's `answered` pointer: one attribution mechanism, and it
			// also survives the Azure/egress/overload transports wrapped around
			// the retry transport, which the pointer could not see.
			responseAccount := account
			if routed, ok := routedResponseAccount(response); ok {
				responseAccount = routed
			}
			if responseAccount.ID != "" {
				response.Header.Set(subrouterAccountHeader, responseAccount.ID)
				if !sideChannel && response.StatusCode >= 200 && response.StatusCode < 300 {
					s.noteAnswered(sessionAgentType, sessionID)
				}
				if holdableUpstreamStatus(response.StatusCode) {
					// A server failure from a pool account, after the same-
					// account overload retries below gave up: nothing about
					// the account, and nothing served. The hold (PATCHES §58)
					// runs the turn again; the attempt's debit comes back.
					noteHoldable(r.Context(), holdMark{status: response.StatusCode,
						reason: fmt.Sprintf("upstream_status:%d", response.StatusCode),
						agent:  sessionAgentType, session: sessionID, account: responseAccount.ID})
					s.refundUnservedDebit(requestProvider, responseAccount.ID)
				}
			}
			response.Header.Set(subrouterPoolHeader, "local")
			// A fallback stage (the peer) leaves its own stamp, so this
			// deletes rather than skips.
			hideServingAccount(r, response.Header)
			if requestProvider == accounts.ProviderClaude && s.AccountRef != nil && responseAccount.ID != "" &&
				response.StatusCode >= 200 && response.StatusCode < 300 &&
				!claudeResponseRejected(response.Header) && requestPoolModel != agentclaude.OtherFeature {
				// Learn usable model quota from an ordinary response. No
				// additional upstream request is made at this boundary (#544).
				// Only a pool account's answer: a fallback stage's headers
				// describe no account here. Not an other-pool answer (PATCHES
				// §130): Anthropic admits that pool where it refuses the
				// families, so its account-wide reading (Haiku's 0.99 on a
				// week read as 100%) would let an Opus turn through to a 429.
				observed, ok, generation, orderAt := s.AccountRef.observeClaudeQuotaHeaders(responseAccount, response.Header, attemptSent(response, requestStarted))
				if ok {
					s.mergeClaudeResponseQuotaScore(responseAccount, observed, generation, responseAccount.CredentialIdentity(), orderAt)
				}
			}
			noteExchangeLocalAnswer(r.Context(), responseAccount, upstream)
			if response.StatusCode >= 200 && response.StatusCode < 300 {
				s.hearLogin(responseAccount, nil, requestStarted)
			}
			s.captureResponseBodyForRequest(response, r.Context(), transcriptRequestID, sessionAgentType, sessionID, responseAccount, requestPoolModel, retryPoolModel, proxyRequest.URL.Path)
			if targetAccountID != "" {
				// After the capture, so an exhaustion it just marked is read.
				s.stampTargetedResponse(response, responseAccount, requestPoolModel)
			}
			usageSessionKey := ""
			if tokenUsageTrackedSession(r, sessionID) {
				usageSessionKey = tokenUsageSessionKey(requestProvider, sessionAgentType, sessionID)
			}
			s.wrapTokenUsageBody(response, r, tokenUsageRequest{
				userEmail:    userEmail,
				requestModel: requestModel,
				sessionKey:   usageSessionKey,
				// The Claude pool model, or the Codex request model.
				sessionModel:    retryPoolModel,
				placedAccountID: account.ID,
				agentID:         claudeSubagentID(r),
				started:         requestStarted,
			}, responseAccount)
			if credentialLease != nil && responseAccount.ID == account.ID {
				s.reportCredentialLease(
					credentialLease.ID,
					account.Provider,
					account.AuthMode,
					response.StatusCode,
					response.Header,
				)
			}
			// What failover could not get past goes to the client in words that
			// it can use. A targeted turn's refusal is another daemon's to read,
			// and stamped.
			if (requestProvider == accounts.ProviderClaude || requestProvider == accounts.ProviderCodex) &&
				targetAccountID == "" && credentialLease == nil {
				// Another machine's front may have an account that lets it in.
				barred := broughtFromAfar(r) && response.StatusCode == http.StatusForbidden && persistentAuthorizationDenialJSON(peekResponseBodyPrefix(response))
				if barred { // while the chat's own account rests, that is worth the wait
					s.notePause(r, requestProvider, holdMark{agent: sessionAgentType, session: sessionID, account: account.ID},
						s.pauseEnds(requestProvider, retryPoolModel, account.ID, requestStarted))
				}
				if barred || loginRefused(response) {
					var others []accounts.Account // that may take the turn too
					if !forcedAccountSelection && !controlPlanePath(r.URL.Path) {
						others = filterAccountsForProvider(s.accountListContext(r.Context()), requestProvider)
					}
					responseAccount.Provider = requestProvider
					s.answerLoginRefused(r, response, responseAccount, others, requestPoolModel)
				}
				// The turn that meets a pause waits it out, and so does one that meets
				// a spent account while another pauses. A 429 without a time can be
				// about the request alone: that one is the client's to read.
				if response.StatusCode == http.StatusTooManyRequests {
					body := peekResponseBodyPrefix(response)
					spent := claudeResponseRejected(response.Header) || usageLimitJSON(body) || codexAccountRefusalJSON(body)
					if response.Header.Get("Retry-After") != "" || spent && pinnedID == "" {
						s.notePause(r, requestProvider, holdMark{agent: sessionAgentType, session: sessionID, account: responseAccount.ID},
							s.pauseEnds(requestProvider, retryPoolModel, pinnedID, requestStarted))
					}
				}
				if !forcedAccountSelection {
					// Another account may serve in a minute, but never a pin's.
					s.capProviderWait(r, response)
					if broughtByAFront(r) && response.StatusCode == http.StatusTooManyRequests &&
						(claudeResponseRejected(response.Header) || usageLimitJSON(peekResponseBodyPrefix(response))) {
						response.Header.Set(relay.ReasonHeader, relay.ReasonAccountLimit)
					}
				}
			}
			return nil
		}
		if s.Logger != nil {
			rp.ErrorLog = log.New(proxyErrorWriter{
				logger:   s.Logger,
				agent:    sessionAgentType,
				session:  sessionID,
				account:  account.ID,
				method:   r.Method,
				path:     proxyRequest.URL.Path,
				upstream: upstream.Host,
			}, "", 0)
		}
		rp.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
			markUpstreamResponse(r.Context(), false)
			markTrafficErrorClass(r.Context(), trafficErrorClass(err))
			if admissionRejected(err) {
				// The gate turned the request away before anything was sent,
				// on the account the error names (a failover may have moved
				// it off the one placed here): that account gives its debit
				// back, as every attempt that never left does (PATCHES §58).
				rejected := account
				if _, routed, ok := routedErrorAttempt(err); ok {
					rejected = routed
				}
				s.refundUnservedDebit(requestProvider, rejected.ID)
				if targetAccountID != "" {
					s.writeTargetedAdmissionRejected(w, err, accounts.Account{ID: rejected.ID, Provider: requestProvider}, requestPoolModel)
					return
				}
				// The hold (PATCHES §58, §67) waits for a slot in a full queue, and
				// for the end of a short pause if no box takes this one turn (P8).
				mark := holdMark{status: http.StatusServiceUnavailable, reason: admissionReasonQueueFull,
					agent: sessionAgentType, session: sessionID, account: rejected.ID}
				seconds := int64(admissionRetryAfterSeconds(err))
				if !errors.Is(err, errAdmissionPaused) {
					noteHoldable(r.Context(), mark)
				} else if peerAllowed && poolModelTurnRequest(requestProvider, r) && s.spillUnreachableTurn(w, r, proxyRequest, requestProvider, requestPoolModel,
					sessionAgentType, sessionID, oneTurnHoldMode, turn, account.ID, admissionReasonPaused) {
					return
				} else {
					seconds = s.notePause(r, requestProvider, mark, s.pauseEnds(requestProvider, retryPoolModel, pinnedID, requestStarted))
				}
				writeAdmissionRejected(w, err, seconds)
				return
			}
			if s.Logger != nil && !endedByClient(r.Context(), err) {
				s.Logger.Warn("proxy request failed", "agent", sessionAgentType, "session", sessionID, "account", account.ID, "method", r.Method, "path", proxyRequest.URL.Path, "upstream", upstream.Host, "error", err)
			}
			// The upstream could not be reached at all -- DNS, a refused or
			// timed-out dial, a reset -- and nothing has reached the client:
			// the hold (PATCHES §58) waits it out. A request that never left
			// also gives back the debit it took above, and may be served by a
			// peer for this turn instead (the outage spill, PATCHES §59).
			if cause, neverSent, transient := transientNetworkCause(err); transient && r.Context().Err() == nil {
				mark := holdMark{status: http.StatusBadGateway, reason: "upstream_unreachable:" + cause,
					agent: sessionAgentType, session: sessionID, account: account.ID, mayRun: !neverSent}
				if neverSent {
					s.refundUnservedDebit(requestProvider, account.ID)
					switch {
					case !peerAllowed, broughtByAFront(r):
					case s.waitsForItsUpstream(r, sessionAgentType, sessionID, oneTurnHoldMode, crossPool.keptWarm()):
						mark.reason, mark.stranded = "warm_wait:"+mark.reason, waitsForItsCache
					case s.spillUnreachableTurn(w, r, proxyRequest, requestProvider, requestPoolModel,
						sessionAgentType, sessionID, oneTurnHoldMode, turn, account.ID, mark.reason):
						return
					}
				}
				noteHoldable(r.Context(), mark)
			}
			if credentialLease != nil {
				s.reportCredentialLease(
					credentialLease.ID,
					account.Provider,
					account.AuthMode,
					http.StatusBadGateway,
					nil,
				)
			}
			http.Error(w, "upstream request failed", http.StatusBadGateway)
		}

		if s.SchedulerRef != nil && s.CredentialBroker == nil {
			// Live debit: the scheduler sees its own routed traffic draining
			// the usage snapshot between refreshes (sticky and fresh picks
			// both consume quota).
			if placementReservation != nil {
				placementReservation.Commit()
				placementReservation = nil
			} else {
				s.SchedulerRef.NoteRouted(schedulerAccountProvider(requestProvider), account.ID)
			}
		}
		if s.Logger != nil {
			// remote_addr + user_agent attribute each request to a source (tailnet
			// device / client type). Without them a concurrency spike is an
			// anonymous wall of user="" sessions that cannot be traced to whatever
			// fired it (a load-test loader, an agent fleet, etc.).
			// transport discriminates this from the websocket turn logged under
			// the same message in proxyWebSocket. One grep for "proxy request"
			// must find every routed turn regardless of how it was carried.
			if markerHash, armed := cutoverCanaryRequestEvidence(proxyRequest, sessionAgentType, sessionID, s.activeSession(sessionAgentType, sessionID), s.cutoverChallenges, time.Now().UTC()); armed {
				// Gate-5 evidence must bind the exact challenged request without
				// publishing the selected account identity. The normal non-canary log
				// shape below remains unchanged for operational compatibility.
				s.Logger.Info("proxy request", privacySafeCutoverRequestLogAttrs(sessionAgentType, sessionID, userEmailHash(userEmail), r.Method, r.URL.Path, upstream.Host, clientRemoteIP(r), r.UserAgent(), markerHash, requestCallerLabel(r))...)
			} else {
				s.Logger.Info("proxy request", "agent", sessionAgentType, "session", sessionID, "user_hash", userEmailHash(userEmail), "account", account.ID, "method", r.Method, "path", r.URL.Path, "upstream", upstream.Host, "transport", "http", "remote_addr", clientRemoteIP(r), "user_agent", r.UserAgent(), "caller", requestCallerLabel(r))
			}
		}

		// Read-heavy polling endpoints: identical concurrent requests share
		// one upstream fetch, and the whole catalog walk happens inside the
		// flight so a burst of cold clients costs one walk, not one each.
		// Nothing is retained after the flight completes.
		if r.Method == http.MethodGet && coalescablePath(r.URL.Path) {
			flight, _ := s.CacheFlight.do(flightKey(r), func() (result flightResult) {
				// ReverseProxy panics with http.ErrAbortHandler when the
				// upstream body breaks mid-copy: flightRequest below keeps
				// http.ServerContextKey (WithoutCancel drops only the cancel),
				// which is how ReverseProxy decides it is serving a client it
				// should hang up on. Here it is not. It is writing into rec,
				// nothing has reached any client yet, and every waiter shares
				// this result, so answer 502 for all of them instead of
				// letting the panic drop the leader's connection. Without this
				// the leader's client sees a bare EOF, and before singleFlight
				// released panicked keys the flight's key was orphaned and
				// every later request for this catalog hung until a restart.
				defer func() {
					if recovered := recover(); recovered != nil {
						if s.Logger != nil {
							s.Logger.Warn("coalesced upstream fetch aborted", "account", account.ID,
								"path", r.URL.Path, "error", fmt.Sprint(recovered))
						}
						result = flightFailedResult()
					}
				}()
				// The flight's work is shared by every waiter, so it must not
				// die with the leader: detach it from the leader's context or
				// one disconnecting client cancels the walk for everyone.
				flightRequest := proxyRequest.Clone(context.WithoutCancel(proxyRequest.Context()))
				rec := &responseRecorder{}
				rp.ServeHTTP(rec, flightRequest)
				body := rec.buf.Bytes()
				if rec.code >= 200 && rec.code < 300 {
					merged, pages, entries, ok, err := aggregateCatalogPages(transport, flightRequest, upstream, body)
					if err != nil {
						// A partial catalog has no continuation token, so the
						// client would cache it as complete (codex pins it on
						// disk for 3 hours). Fail the request instead; a retry
						// is cheap, undoing wrong data is not.
						if s.Logger != nil {
							s.Logger.Warn("catalog aggregation failed", "account", account.ID,
								"path", r.URL.Path, "pages", pages, "entries", entries, "error", err)
						}
						return flightResult{
							statusCode: http.StatusBadGateway,
							header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
							body:       []byte("catalog aggregation failed upstream\n"),
						}
					}
					if ok {
						body = merged
						if s.Logger != nil {
							s.Logger.Info("aggregated plugin catalog pages", "account", account.ID,
								"path", r.URL.Path, "pages", pages, "entries", entries)
						}
					}
				}
				header := rec.header
				if header == nil {
					header = make(http.Header)
				}
				header.Del("Content-Length")
				return flightResult{statusCode: rec.code, header: header, body: body, upstream: true}
			})
			markUpstreamResponse(r.Context(), flight.upstream)
			for k, vs := range flight.header {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			if flight.statusCode != 0 {
				w.WriteHeader(flight.statusCode)
			}
			_, _ = w.Write(flight.body)
			return
		}

		rp.ServeHTTP(w, proxyRequest)
	})
}

func privacySafeCutoverRequestLogAttrs(agent, sessionID, userHash, method, path, upstream, remoteAddr, userAgent, markerHash, caller string) []any {
	return []any{
		"agent", agent,
		"session", sessionID,
		"user_hash", userHash,
		"method", method,
		"path", path,
		"upstream", upstream,
		"remote_addr", remoteAddr,
		"user_agent", userAgent,
		"cutover_marker_hash", markerHash,
		// A token name or a fixed label: it names a credential, never an
		// account, so it is as safe here as on the ordinary line (PATCHES §43).
		"caller", caller,
	}
}

// azureCodexUpgradeShouldFallBack reports whether a Codex websocket upgrade
// that the pool cannot start should be refused with 426 instead of 503. Codex
// switches the session to the HTTP transport only on 426, and only the HTTP
// path can serve the turn from Azure; a 503 ends the turn with nothing tried.
func azureCodexUpgradeShouldFallBack(s Server, boundLease *sessionLease, provider accounts.Provider, r *http.Request) bool {
	return boundLease == nil && s.CredentialBroker == nil &&
		provider == accounts.ProviderCodex && s.AzureCodex.configured() &&
		websocket.IsWebSocketUpgrade(r)
}

func proxyMethodAllowed(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return true
	default:
		return false
	}
}

// rootHealthProbeRequest reports a liveness probe aimed at the router root.
// Clients and agents checking whether the router is up try these paths.
// Forwarded, they reached chatgpt.com on a pooled account and came back as a
// Cloudflare 403 page, which reads as "the router is broken". No supported
// agent calls them upstream, so the proxy answers with this worker's health.
// HEAD / keeps its own base-URL answer (baseURLProbeRequest).
func rootHealthProbeRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/", "/health", "/healthz", "/v1/health", "/status":
		return true
	}
	return false
}

func baseURLProbeRequest(r *http.Request) bool {
	return r.Method == http.MethodHead && (r.URL.Path == "" || r.URL.Path == "/")
}

type proxyErrorWriter struct {
	logger   *slog.Logger
	agent    string
	session  string
	account  string
	method   string
	path     string
	upstream string
}

func (w proxyErrorWriter) Write(p []byte) (int, error) {
	message := strings.TrimSpace(string(p))
	if message != "" && w.logger != nil {
		w.logger.Warn("reverse proxy error", "agent", w.agent, "session", w.session, "account", w.account, "method", w.method, "path", w.path, "upstream", w.upstream, "message", message)
	}
	return len(p), nil
}

func (s Server) allowDrainingProxyRequest(agentType, sessionID string) bool {
	if s.activeSession(agentType, sessionID) {
		return true
	}
	if s.Sessions == nil {
		return false
	}
	_, ok := s.Sessions.Get(agentType, sessionID)
	return ok
}

package proxy

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/session"
)

// The daemon's side of its front (internal/relay). A turn of one of its clients
// goes to the front first. The front brings it to the box of its chat, and for
// a chat that lives here, or nowhere yet, back into this daemon. The daemon says
// whether the turn is served, belongs on another box, or could be served later.
// It does not wait and passes nothing on.

// NewFront is a front to the peers of s, whose turns it carries once it is
// s.Front, for as long as life.
func (s Server) NewFront(life context.Context) *relay.Front {
	f := relay.NewFront(life, func() []*relay.Box { return s.frontBoxes(nil) }, s.Logger)
	f.Room.Bytes = s.bodyBudget().limit / 2 // a share of what serve keeps, so that an outage leaves room for others
	f.Elsewhere = s.dialAProvider
	f.NewToken = "\"sr box add <name> --token-file <file>\" puts a new one in here."
	if s.Lifecycle != nil {
		f.Leaving = s.Lifecycle.Leaving()
		f.Draining = s.Lifecycle.Draining
	}
	s.Front = f // whoever carries a socket asks the boxes over it
	s.ActiveSessions = cmp.Or(s.ActiveSessions, s.AccountRef.sharedActiveSessions())
	f.Socket = s.carrySocket
	f.Moved = func(in *http.Request, bytes int) { progressOf(in.Context()).moved(bytes, nil) }
	f.Asks = func(in *http.Request, box string) { progressOf(in.Context()).at(phasePeer, box) }
	f.Held = func(in *http.Request) {
		progressOf(in.Context()).isLetDown()
		progressOf(in.Context()).at(phaseHeld, "")
	}
	f.Stamp = func(in *http.Request, box string, header http.Header) {
		markTrafficPassedOn(in.Context())
		noteExchangeServed(in.Context(), exchangeServed{route: "peer", peer: box, peerAcct: header.Get(subrouterAccountHeader)})
		progressOf(in.Context()).at(phasePeer, box)
		header.Set(subrouterPoolHeader, "remote")
		header.Set(subrouterPeerHeader, box)
		hideServingAccount(in, header)
	}
	return f
}

// frontBoxes is the peers that the front may take this turn to.
func (s Server) frontBoxes(r *http.Request) (boxes []*relay.Box) {
	if r != nil && !s.peerForwardingAllowed(r) {
		return nil
	}
	for _, p := range s.peers() {
		boxes = append(boxes, p.forFront())
	}
	return boxes
}

// dialAProvider opens a new connection to a provider and closes it. It asks
// nothing and names nobody. A laptop with one box has no other way to tell
// whether the box or the laptop itself is offline. An answer on an open
// connection would not do: a gateway that refuses new ones lets those pass
// (2026-11-19).
func (s Server) dialAProvider(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	last := errors.New("no provider is known")
	for _, at := range []*url.URL{s.ClaudeUpstream, s.CodexUpstream, {Scheme: "https", Host: "api.anthropic.com"}, {Scheme: "https", Host: "chatgpt.com"}} {
		if at == nil || at.Scheme != "https" {
			continue
		}
		var conn net.Conn
		if conn, last = (&tls.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(at.Hostname(), cmp.Or(at.Port(), "443"))); last == nil {
			return conn.Close()
		}
	}
	return last
}

// haveFront gives a server of this package's tests a front (front_every_test.go).
// Serve gives its own one, and a tenant's has none.
var haveFront = func(*Server) {}

// fronted sends the turns of this daemon's own clients through its front, and
// every other request to next: one that a relay, a front or another daemon
// brings, and one that is refused, before its body is read.
func (s Server) fronted(next http.Handler) http.Handler {
	haveFront(&s)
	if s.Front == nil {
		return next
	}
	here := &relay.Box{Name: relay.ThisMachine, Pin: s.FrontPin, Here: s.answersFronts(s.proxyHandler()), Used: s.lastServedHere}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, authorized := s.turnCaller(r)
		if !authorized || relayTurnOf(r.Context()) != nil || remotePoolInboundHop(r) != 0 || s.RequireSessionLease || s.CredentialBroker != nil ||
			!proxyMethodAllowed(r.Method) || rootHealthProbeRequest(r) || websocket.IsWebSocketUpgrade(r) && !webSocketOriginAllowed(r) {
			next.ServeHTTP(w, r)
			return
		}
		body, err := keepBody(r)
		if err != nil {
			next.ServeHTTP(w, r) // too large to be sent twice, or cut on its way here
			return
		}
		defer s.Lifecycle.BeginProxyRequest()()
		r = withRequestCaller(r, caller)
		if servingAccountHidden(r) { // a client's token, which names no account either
			dropAccountSelectors(r.Header)
			r.Header.Set(relay.HideHeader, "1")
		}
		if !choosesWaits(caller) { // another box would take this machine's word for it
			for _, name := range []string{RetryHeader, CapacityRetryHeader, CapacityRetryBudgetHeader} {
				r.Header.Del(name)
			}
		}
		if name := statedClient(r); name != "" { // another box sees this one's token (PATCHES §166)
			r.Header.Set(ClientNameHeader, name)
		}
		boxes := func() []*relay.Box { return append([]*relay.Box{here}, s.frontBoxes(r)...) }
		s.Front.Carry(w, r, boxes, body, s.startOf(r))
	})
}

// startOf is where the front starts with a turn. A chat that asks for another main
// model than last time is free of its account (releaseOnMainModelChange), and only
// this daemon sees every account. One that has gone on with several within the hour has a
// place for each, and its front only knows where it was answered last. One that is served as
// Opus goes back to Fable once an account has some.
func (s Server) startOf(r *http.Request) relay.Start {
	pin, _, _ := session.ExtractAccountIDWithPresence(r)
	provider := providerForRequest(session.ExtractAgentType(r), r.URL.Path)
	agent, id := agentTypeForProviderSession(session.ExtractAgentType(r), provider), session.ExtractID(r, s.MaxBodyBytes)
	fork := strings.TrimSpace(r.Header.Get("X-Claude-Code-Agent-Type")) == claudeForkAgentType
	if pin != "" || s.Sessions == nil {
		return relay.AtHome
	}
	if sub := claudeSubagentID(r); sub != "" && !fork {
		if id = subagentSessionID(id, sub); s.Front.Place(session.ScopedSessionKey(agent, id)).As == "" {
			return relay.AtHome
		}
	}
	key := session.ScopedSessionKey(agent, id)
	if s.ActiveSessions.forcedRerankDue(agent, id) {
		return relay.Anew // its box would keep it, if it is of an older build
	}
	changes, last := s.changesMainModel(r, provider, agent, id, session.ExtractModel(r, s.MaxBodyBytes)), s.Front.Place(key)
	if !changes && last.As == "" && !s.remembersModels(agent, id) {
		return relay.AtHome
	}
	at := s.livesAt(agent, id)
	for _, p := range s.peers() {
		if p.name() == at.Box {
			s.clearHoldElsewhere(key, p)
			p.delegations.set(key, at.Used, warmSessionIdleTTL(), at.Account, at.Box)
			_ = s.Sessions.NoteAnswered(agent, id, at.Used) // it says itself what it could not save
		}
	}
	switch {
	case changes:
		return relay.Anew
	case fork || last.As != "" || at.Box != last.Box:
		return relay.ViaHere
	}
	return relay.AtHome
}

// livesOn is the other box where a chat lives.
func (s Server) livesOn(agent, id string) (session.Place, bool) {
	at := s.livesAt(agent, id)
	return session.Place{Account: at.Account, On: at.Box}, at.Box != ""
}

// livesAt is the other box where a chat lives, zero for one that lives here or nowhere yet:
// by this daemon's hold, or by what its front knows, since the front goes there by itself. A
// restart forgets the holds, so until this process sees the chat the box counts that was chosen
// last. An answer here since then counts, as when the process before this one moved the chat. The
// front only knows where a chat was answered last, on whichever model, so for one that goes on
// with several what this daemon chose last for it counts.
func (s Server) livesAt(agent, id string) relay.Place {
	chat, _ := s.Sessions.Get(agent, id)
	return s.recordLivesAt(agent, id, chat)
}

// recordLivesAt is livesAt by a record that the caller has read already. To ask the store for a chat counts as use of it.
func (s Server) recordLivesAt(agent, id string, chat session.Assignment) relay.Place {
	key := session.ScopedSessionKey(agent, id)
	var last relay.Place
	if s.Front != nil {
		last = s.Front.Place(key)
	}
	at := last
	_, seen := s.ActiveSessions.IdleSince(agent, id)
	switch p, hold, held := s.peerHold(key); {
	case held:
		at = relay.Place{Box: p.name(), Account: hold.Account, Used: hold.Until.Add(-warmSessionIdleTTL())}
	case len(chat.Warm(time.Now())) > 0 && chat.Chosen.Account != "":
		at = relay.Place{Box: chat.Chosen.On, Account: chat.Chosen.Account, Used: chat.AnsweredAt}
	case !seen && chat.Chosen.On != "" && chat.Chosen.At.After(chat.AnsweredAt) && chat.Chosen.At.After(last.Used):
		at = relay.Place{Box: chat.Chosen.On, Account: chat.Chosen.Account, Used: chat.Chosen.At}
	case chat.AnsweredAt.After(last.Used):
		return relay.Place{}
	}
	if at.Box == last.Box && last.Used.After(at.Used) {
		at.Used = last.Used
	}
	if time.Since(at.Used) >= warmSessionIdleTTL() {
		return relay.Place{}
	}
	return at
}

// lastServedHere is when a chat that is on an account of this daemon was last
// used.
func (s Server) lastServedHere(agent, sessionID string) time.Time {
	account, idle, _ := s.warmHere(agent, sessionID)
	if account == "" {
		return time.Time{}
	}
	return time.Now().Add(-idle)
}

// countedByItsFront is a turn that this daemon's own front brings. The front
// counts it from its arrival to its answer, waits and other boxes included.
func countedByItsFront(r *http.Request) bool {
	turn := relayTurnOf(r.Context())
	return turn != nil && turn.here
}

// cacheGone: the chat that hold names has nothing left on that peer to wait for.
func (hold remotePoolDelegation) cacheGone(r *http.Request) bool {
	answered := hold.AnsweredAt
	if answered.IsZero() {
		answered = hold.Until.Add(-warmSessionIdleTTL())
	}
	var raw []byte
	if body := session.BodyFrom(r.Body); body != nil {
		raw, _ = body.Bytes()
	}
	return relay.CacheGone(answered, raw)
}

// broughtByAFront is a turn whose front does the waiting and the going on.
func broughtByAFront(r *http.Request) bool {
	turn := relayTurnOf(r.Context())
	return turn != nil && turn.front
}

// waitsForItsAccount: the turn's account has not put it off for as long as a turn waits for one.
func (t *relayTurn) waitsForItsAccount() bool {
	return t == nil || t.putOff.IsZero() || time.Since(t.putOff) < accountWaits
}

// broughtFromAfar: another machine's front brings it.
func broughtFromAfar(r *http.Request) bool {
	return broughtByAFront(r) && !countedByItsFront(r)
}

// answersFronts serves a turn that a front brings. Where the handler marks a
// failure as one to wait out (noteHoldable), the answer says so.
func (s Server) answersFronts(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if carried := relay.CarriedFrom(r.Context()); carried != nil {
			turn := &relayTurn{front: true, here: true, reaches: map[string]bool{}, left: carried.Left, others: carried.Others, came: carried.Came, putOff: carried.PutOff}
			for _, pin := range carried.Reaches {
				turn.reaches[pin] = true
			}
			r = r.WithContext(context.WithValue(r.Context(), relayTurnKey{}, turn))
		}
		if !broughtByAFront(r) {
			next.ServeHTTP(w, r)
			return
		}
		if s.Lifecycle != nil && !countedByItsFront(r) {
			w.Header().Set(relay.WorkerHeader, s.Lifecycle.turns.Worker())
			if r.Header.Get(relay.TookHeader) != "" {
				progressOf(r.Context()).reportsHome()
			}
		}
		attempt := &holdAttempt{}
		defer progressOf(r.Context()).at(phaseHeld, "") // if this was no answer, the front waits or goes elsewhere
		next.ServeHTTP(&againWriter{ResponseWriter: w, attempt: attempt, body: relayTurnOf(r.Context()).body}, r.WithContext(context.WithValue(r.Context(), holdAttemptKey{}, attempt)))
	})
}

// againWriter puts relay.AgainHeader on the answer that the attempt marked. A turn that was
// taken back has run nowhere, whatever the handler makes of its missing body.
type againWriter struct {
	http.ResponseWriter
	attempt *holdAttempt
	body    *lateBody // nil for a turn of this daemon's own front
}

func (w *againWriter) WriteHeader(status int) {
	if mark, ok := w.attempt.holdable(status); ok {
		w.Header().Set(relay.AgainHeader, mark.reason)
		if !mark.until.IsZero() {
			w.Header().Set(relay.AgainInHeader, time.Until(mark.until).String())
		}
		if mark.mayRun {
			w.Header().Set(relay.AgainOnlyHereHeader, "1")
		}
	}
	if w.body != nil {
		if why := w.body.again.Load(); why != nil {
			w.Header().Set(relay.AgainHeader, *why)
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *againWriter) Flush() { _ = w.FlushError() }

func (w *againWriter) FlushError() error { return http.NewResponseController(w.ResponseWriter).Flush() }

func (w *againWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *againWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// decidedBehind: such a daemon is there.
func decidedBehind(r *http.Request) bool {
	turn := relayTurnOf(r.Context())
	return turn != nil && turn.decides
}

// handsBack has the daemon behind a turn's front place its chat anew, which has to leave
// its account here for this reason. That daemon sees accounts that this one does not, and
// the budget that is lost first may be one of them.
func handsBack(w http.ResponseWriter, r *http.Request, reason string) bool {
	if !decidedBehind(r) {
		return false
	}
	writeResponse(w, goTo(r, relay.GoBehind, reason, ""))
	return true
}

// mustLeave: the chat's box can't keep it, though it may have another account of its own
// for it by now.
func (t *relayTurn) mustLeave() bool { return t.left != "" && t.left != relay.LeftSilent }

// leaveFor drops what this daemon knows of where a chat lives, once its front
// says that the chat has left there or cannot get there, and is why.
func (s Server) leaveFor(r *http.Request, agent, sessionID string) (why string) {
	if turn := relayTurnOf(r.Context()); turn != nil && turn.left != "" {
		s.clearHoldElsewhere(session.ScopedSessionKey(agent, sessionID), nil)
		return turn.left
	}
	return ""
}

// carrySocket carries an open WebSocket between a client and a box, turn by
// turn, so that a worker that leaves ends it between two of them.
func (s Server) carrySocket(w http.ResponseWriter, r *http.Request, box string, peer *websocket.Conn, answer *http.Response, used func()) {
	client, err := (&websocket.Upgrader{}).Upgrade(w, r, cloneWebSocketResponseHeaders(answer.Header))
	if err != nil {
		return // Upgrade has answered
	}
	markWebSocketUpgraded(r.Context())
	defer client.Close()
	defer used()
	client.SetReadLimit(maxWebSocketMessageBytes)
	peer.SetReadLimit(maxWebSocketMessageBytes)
	agent, sessionID := session.ExtractAgentType(r), session.ExtractID(r, s.MaxBodyBytes)
	r = s.recordPeerWebSocketMeta(r, box, answer.Header.Get(subrouterAccountHeader), agent, sessionID)
	s.relayPeerSocket(r, client, peer, agent, sessionID, used)
}

// relayPeerSocket carries the messages of a socket between a client and the box
// that serves it, until one of them closes it or this worker retires. used hears of its
// traffic now and then.
func (s Server) relayPeerSocket(r *http.Request, clientConn, peerConn *websocket.Conn, agentType, sessionID string, used func()) {
	// What a refusal means for the account is decided at the box that has it (socketRelay). Here it would mark
	// an account of this daemon. Only where a chat may go from there is this daemon's to say.
	turns := newWebSocketTurnGate(s, r)
	defer turns.releaseAll()
	countTurns := providerForRequest(agentType, r.URL.Path) == accounts.ProviderCodex && !codexLivePath(r.URL.Path)
	if countTurns {
		stopWatching := turns.closeWhenRetired(false, func() {
			closeWebSocketWithServiceRestart(clientConn, "subrouter is restarting; reconnect")
			_ = peerConn.Close()
		})
		defer stopWatching()
	}
	var last atomic.Int64
	var asks atomic.Value // the model of the last turn
	asks.Store("")
	began := false // the client has something of the answer
	relay := func(direction string, src, dst *websocket.Conn) {
		side := s.webSocketSide(r.Context(), agentType, sessionID, direction)
		for {
			var over func()
			err := side.carry(src, func(m *webSocketMessage) error {
				if direction == "upstream_to_client" {
					turns.noteUpstream()
				}
				if now := time.Now().UnixNano(); now-last.Load() > int64(remotePoolWebSocketTouchInterval) {
					last.Store(now) // both directions come through here, and an extra note costs nothing
					used()
				}
				if !countTurns || m.kind != websocket.TextMessage {
					return nil
				}
				if direction == "client_to_upstream" {
					turn, start := codexTurnStart(m)
					if start && !turns.admit() {
						return errWebSocketTurnRefused
					}
					if start && turn.model != "" {
						asks.Store(turn.model)
					}
					return nil
				}
				// The box has no other account for the chat, or its client would not hear of the limit. This
				// daemon sees more of them, and gives the chat its place when it comes back.
				e := readCodexEvent(m)
				if !began && e.refusal() == refusedSpent && s.anotherTakes(r, agentType, sessionID, asks.Load().(string)) {
					s.ActiveSessions.markForcedRerank(agentType, sessionID)
					return reopen(websocket.CloseTryAgainLater, "account quota exhausted; reconnecting with available account")
				}
				began = began || codexStreamVisibleOutput(e.body)
				if e.ends() {
					began, over = false, turns.finish(e.became())
				}
				return nil
			}, func(write func(*websocket.Conn) error) error {
				if direction == "client_to_upstream" {
					turns.passesOn()
				}
				return write(dst)
			})
			if err != nil {
				turns.endedBy(direction == "client_to_upstream", err)
			}
			if over != nil {
				over()
			} else if err == nil && direction == "upstream_to_client" {
				turns.answered()
			}
			if errors.Is(err, errWebSocketTurnRefused) {
				closeWebSocketWithServiceRestart(src, "subrouter is restarting; reconnect")
				return
			}
			if err != nil {
				forwardWebSocketClose(dst, err)
				return
			}
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		relay("client_to_upstream", clientConn, peerConn)
		turns.endedBy(true, nil)
		_ = peerConn.Close()
	}()
	go func() {
		defer wg.Done()
		relay("upstream_to_client", peerConn, clientConn)
		turns.endedBy(false, nil)
		_ = clientConn.Close()
	}()
	wg.Wait()
}

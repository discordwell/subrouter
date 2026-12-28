package proxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/pieces"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/session"
)

// Handing a session to the box that holds its account (PATCHES §153). The
// owner, 2026-12-22: "All right here you go. It looks like they are the best
// option so instead of serving to me, you're going to serve to them."
//
// A turn placed on a peer's account is passed on to the peer: its whole
// conversation crosses between the boxes, and both hold it. A client that can
// reach the peer itself has no need of that. Such a client comes through a
// relay (internal/relay), which names the boxes it reaches in relay.ReachesHeader
// and keeps a turn's body back until a box asks for it. This box decides where the
// session goes exactly as it always has. Where it would pass the turn on, it
// has the peer place the session, and answers 421 with the peer's certificate
// pin in relay.GoToHeader. The relay sends this turn and every later one there.
//
// A session has one box, the one it is pinned on. The box that hands it over
// keeps a hold on the peer, and the box that takes it drops any hold it has.
// A box that is sent a session it does not know asks its peers whose it is
// before it places it, so a relay that restarts, or that has lost a box, moves
// no warm session.
//
// Everything else is passed on as before: a client with no relay, a peer the
// relay does not reach, a peer with no pin, and a peer of an older build.

const (
	placePath = "/_subrouter/place"
	whosePath = "/_subrouter/whose"

	handoverMaxBytes = 256 << 10
	// handoverTimeout bounds a question to a peer that no turn waits on, and one that
	// goes over no front.
	handoverTimeout = 3 * time.Second
	// placedAwaits is how long a session placed here for a relay counts as
	// live before its first turn has come.
	placedAwaits = 30 * time.Second
	// justUsed is how long after its last turn here a session is surely here still.
	justUsed = time.Minute
	// noHandoverPause is how long a peer of an older build is not asked.
	noHandoverPause = time.Minute
)

// relayTurn is a turn a relay sent: the boxes it reaches, and its body, which
// the relay sends only once it is read.
type relayTurn struct {
	reaches map[string]bool
	body    *lateBody
	// keptBack: the relay sends the body only once it is asked for.
	keptBack bool
	// handedOver: the peer took the session (placeOnPeer).
	handedOver bool
	// front: a front brings it (relay.FrontHeader), this daemon's own one here.
	front, here bool
	// decides: a daemon that sees more accounts than this one stands behind the
	// front.
	decides bool
	// hide: its client may not learn which accounts there are.
	hide bool
	// left is why its session is no longer on the box that this daemon may know, "" when
	// it may be (relay.LeftHeader).
	left string
	// others: it may only go on at another box (relay.Carried).
	others bool
	// number is the front's for this turn, "" from an older one (relay.Numbers).
	number string
	// came is when the turn came to its front here, or to this box.
	came time.Time
	// heard is what the boxes have said about it, for heardModel (crossPoolRanking.hear).
	heard      []heardBox
	heardModel string
	waited     time.Duration
}

type relayTurnKey struct{}

// withRelayTurn reads relay.ReachesHeader. A turn another daemon passed on has none.
func withRelayTurn(r *http.Request) *http.Request {
	// An empty list is a relay's too: it reaches no other box.
	named, isRelay := r.Header[relay.ReachesHeader]
	packed, list := r.Header.Get(relay.PackedHeader), r.Header.Get(relay.PiecesHeader)
	front := r.Header.Get(relay.FrontHeader)
	r.Header.Del(relay.ReachesHeader)
	r.Header.Del(relay.PackedHeader)
	r.Header.Del(relay.PiecesHeader)
	left, number := r.Header.Get(relay.LeftHeader), r.Header.Get(relay.NumberHeader)
	r.Header.Del(relay.FrontHeader)
	r.Header.Del(relay.LeftHeader)
	r.Header.Del(relay.NumberHeader)
	if !isRelay || remotePoolInboundHop(r) != 0 {
		return r
	}
	turn := &relayTurn{reaches: map[string]bool{}, keptBack: r.Header.Get("Expect") != "", front: front != "", decides: front == relay.FrontDecides, hide: r.Header.Get(relay.HideHeader) != "", left: left, number: number, came: time.Now(),
		body: &lateBody{from: r.Body, length: r.ContentLength, turn: turnBodiesFrom(r.Context())}}
	r.Header.Del("Expect") // the relay's word to net/http here, and no provider's
	if how, length, ok := strings.Cut(packed, " "); ok && how == relay.PackedZstd {
		turn.body.packed = true
		turn.body.length, _ = strconv.ParseInt(length, 10, 64)
		turn.body.list = pieces.Parse(list, turn.body.length)
	}
	for pin := range strings.SplitSeq(strings.Join(named, ","), ",") {
		turn.reaches[strings.ToLower(strings.TrimSpace(pin))] = true
	}
	delete(turn.reaches, "")
	r = r.WithContext(context.WithValue(r.Context(), relayTurnKey{}, turn))
	if r.Body != nil && r.Body != http.NoBody {
		r.Body, r.ContentLength = turn.body, turn.body.length
		if turn.body.length > 0 {
			r.TransferEncoding = nil // the pieces came without a length, and the provider is told that of the whole
		}
		r.GetBody = turn.body.open
	}
	return r
}

func relayTurnOf(ctx context.Context) *relayTurn {
	turn, _ := ctx.Value(relayTurnKey{}).(*relayTurn)
	return turn
}

// handsTo reports whether this turn's client can go to the peer itself.
func (p *RemotePool) handsTo(ctx context.Context) bool {
	turn := relayTurnOf(ctx)
	return turn != nil && p != nil && p.Fingerprint != "" && turn.reaches[p.Fingerprint] &&
		time.Now().UnixNano() >= p.noHandoverUntil.Load()
}

// lateBody is a front's request body, read and put together the first time the turn
// needs it, and kept from then on as any turn's is (PATCHES §152).
type lateBody struct {
	from   io.ReadCloser
	packed bool
	length int64 // the client's, -1 when unknown
	turn   *turnBodies
	// list names the pieces of a long body. Those that this box still has are in later,
	// under caller, and say tells a front that waits for it which ones it lacks.
	list   *pieces.List
	later  *pieces.Kept
	caller string
	say    func(lacks string)
	// again is why the front has to send the turn once more (relay.AgainHeader): it came
	// whole after the box had said that it had not come, or it is not the body that its
	// list names.
	again atomic.Pointer[string]
	// part is told of each piece of the body that comes. begin is asked once all of
	// it has, and before anything runs: it is false when this box has told the turn's
	// front that it does not have it.
	part  func()
	begin func() bool

	begun  sync.Once
	coming *pieces.Coming // nil for a body without a list
	once   sync.Once
	kept   *session.Body
	reader io.ReadCloser
	err    error
}

// load reads all of the body. It belongs on the handler's own goroutine, where this
// box may write to the front.
func (b *lateBody) load() { b.ask(b.say); b.read() }

// ask looks up what is here of the body, and says what is not.
func (b *lateBody) ask(say func(lacks string)) {
	b.begun.Do(func() {
		if b.list == nil || b.later == nil {
			return
		}
		b.coming = b.later.Begin(b.caller, b.list)
		b.turn.helps(b.coming)
		if say != nil {
			say(b.coming.Lacks.String())
		}
	})
}

func (b *lateBody) read() {
	b.once.Do(func() {
		from := io.Reader(b.from)
		if b.part != nil {
			b.part()
			from = tellingReader{b.from, b.part}
		}
		data, err := b.join(from)
		if err == nil && int64(len(data)) > replayablePostMaxBodyBytes {
			err = errBodyTooLarge
		}
		if err == nil && b.begin != nil && !b.begin() {
			err = errTakenBack
			b.again.Store(new("taken_back"))
		}
		if b.err = err; err == nil {
			b.kept = b.turn.keep(data)
			b.reader, b.err = b.kept.Open()
		}
	})
}

// join makes the client's own bytes of what crosses.
func (b *lateBody) join(from io.Reader) ([]byte, error) {
	switch {
	case b.coming != nil:
		data, err := b.coming.Read(from)
		if errors.Is(err, pieces.ErrNotAsNamed) {
			b.again.Store(new(relay.NotAsNamed))
		}
		return data, err
	case b.packed:
		unpack, err := pieces.Unpack(from)
		if err != nil {
			return nil, err
		}
		// Its window is as large as a small turn, and the turn runs on.
		defer unpack.Close()
		from = unpack
	}
	return readBody(from, b.length)
}

// whole waits for all of the body, or for ctx to end.
func (b *lateBody) whole(ctx context.Context) error {
	b.ask(b.say)
	loaded := make(chan struct{})
	go func() { b.read(); close(loaded) }()
	select {
	case <-loaded:
		return b.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// errTakenBack goes with relay.AgainHeader (againWriter): the front may never have
// heard the "no", and then it still waits for this answer.
var errTakenBack = errors.New("this turn came after its front was told that it had not")

// tellingReader tells of each piece that it reads.
type tellingReader struct {
	io.Reader
	tell func()
}

func (r tellingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.tell()
	return n, err
}

// Kept is the whole body, or nil when it could not be read or was read from.
// session.BodyFrom asks for it.
func (b *lateBody) Kept() *session.Body {
	if b.load(); b.err != nil {
		return nil
	}
	if b.kept.Size() == 0 {
		return b.kept
	}
	return session.BodyFrom(b.reader)
}

// Read may come from a transport's own goroutine, where nothing can be said to the
// front. Then all of the body crosses.
func (b *lateBody) Read(p []byte) (int, error) {
	b.ask(nil)
	if b.read(); b.err != nil {
		return 0, b.err
	}
	return b.reader.Read(p)
}

// Close leaves the network's body to net/http: a later attempt may still ask
// for it.
func (b *lateBody) Close() error {
	if b.reader != nil {
		return b.reader.Close()
	}
	return nil
}

// open is http.Request.GetBody.
func (b *lateBody) open() (io.ReadCloser, error) {
	if b.load(); b.err != nil {
		return nil, b.err
	}
	return b.kept.Open()
}

// placement is a turn as one box describes it to another: without its body.
type placement struct {
	Method string      `json:"method"`
	URL    string      `json:"url"`
	Header http.Header `json:"header"`
	// Crowded: the box that chose knows that the account has its number of chats, and
	// nobody has an account with room.
	Crowded bool `json:"crowded,omitempty"`
}

// request is the described turn, as the box it is described to reads it.
func (p placement) request(ctx context.Context, remoteAddr string) (*http.Request, error) {
	at, err := url.ParseRequestURI(p.URL)
	if err != nil || p.Header == nil {
		return nil, errors.New("invalid placement")
	}
	r := &http.Request{Method: p.Method, URL: at, Header: p.Header, Body: http.NoBody, RemoteAddr: remoteAddr}
	return r.WithContext(ctx), nil
}

// placeOnPeer has the peer place the session of out, the turn this daemon would
// pass on, on the account out targets or on the peer's own choice. The answer
// is the 421 for the relay, or the peer's refusal, which reads as the refusal
// of a passed-on turn. Nil with no error: the peer's build hands nothing over.
func (s Server) placeOnPeer(pool *RemotePool, out *http.Request, path, model string) (*http.Response, error) {
	header := out.Header.Clone()
	header.Del("Authorization")
	if model != "" {
		header.Set("X-Subrouter-Model", model)
	}
	at := url.URL{Path: path, RawQuery: out.URL.RawQuery}
	knows, until := attemptedOf(out.Context()), waitsUntil(out)
	if knows.elsewhere {
		until = time.Now().Add(2 * lateBox)
	}
	ctx, cancel := context.WithDeadline(out.Context(), until)
	defer cancel()
	said, err := s.askPeer(ctx, pool, placePath, placement{Method: out.Method, URL: at.RequestURI(), Header: header, Crowded: knows.crowded})
	switch {
	case err != nil:
		return nil, err
	case said.Status == http.StatusNotFound:
		pool.noHandoverUntil.Store(time.Now().Add(noHandoverPause).UnixNano())
		return nil, nil
	case said.Status != http.StatusNoContent:
		return &http.Response{Status: http.StatusText(said.Status), StatusCode: said.Status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Request: out, Header: said.Header, ContentLength: int64(len(said.Body)), Body: io.NopCloser(bytes.NewReader(said.Body))}, nil
	}
	if turn := relayTurnOf(out.Context()); turn != nil {
		turn.handedOver = true
	}
	message := "this session's account is on another box: " + relay.GoToHeader + " names it\n"
	return &http.Response{
		Status: "421 Misdirected Request", StatusCode: http.StatusMisdirectedRequest,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Request: out,
		Header: http.Header{
			relay.GoToHeader:       {pool.Fingerprint},
			subrouterAccountHeader: {said.Header.Get(subrouterAccountHeader)},
			"Content-Type":         {"text/plain; charset=utf-8"},
			http.CanonicalHeaderKey(subrouterReasonHeader): {livesOnAnotherBox},
		},
		ContentLength: int64(len(message)), Body: io.NopCloser(strings.NewReader(message)),
	}, nil
}

// handedOver reports a 421 this daemon made for a relay.
func handedOver(response *http.Response) bool {
	return response != nil && response.StatusCode == http.StatusMisdirectedRequest && response.Header.Get(relay.GoToHeader) != ""
}

// ask puts a question to a peer to which no front goes.
func (p *RemotePool) ask(ctx context.Context, path string, question []byte) (*relay.Answer, error) {
	at := *p.URL
	at.Path = p.URL.Path + path
	at.RawQuery = ""
	ctx, cancel := context.WithTimeout(ctx, handoverTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, at.String(), bytes.NewReader(question))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	if p.Token != "" {
		request.Header.Set("Authorization", "Bearer "+p.Token)
	}
	response, err := p.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, handoverMaxBytes))
	return &relay.Answer{Status: response.StatusCode, Header: response.Header, Body: body}, err
}

// handoverAllowed is the gate of both questions: a caller that may target an
// account of this daemon with a turn, which a membership token may not
// (dropAccountSelectors). Every other caller gets the 404 of an older build.
func (s Server) handoverAllowed(r *http.Request) bool {
	if r.Method != http.MethodPost || s.AccountRef == nil && len(s.Accounts) == 0 || s.Sessions == nil ||
		s.CredentialBroker != nil || s.RequireSessionLease {
		return false
	}
	caller, ok := s.proxyCaller(r)
	return ok && caller.role != accesstoken.RoleMembership && caller.role != accesstoken.RoleAdmin
}

// saysWho has the answer to another box name the process that gives it, and say that a body
// may come packed, as a look at the box would (handleReady). The next turn may go out on the
// same connection with no look before it.
func (s Server) saysWho(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Lifecycle != nil && s.handoverAllowed(r) {
			w.Header().Set(relay.WorkerHeader, s.Lifecycle.turns.Worker())
			w.Header().Set(relay.PackedHeader, relay.PackedPieces)
		}
		next(w, r)
	}
}

// handlePlace places a session here for the peer that decided, as a turn it
// passed on would have been placed, and counts it as live until its first turn.
func (s Server) handlePlace(w http.ResponseWriter, r *http.Request) {
	if !s.handoverAllowed(r) {
		http.NotFound(w, r)
		return
	}
	var described placement
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, handoverMaxBytes)).Decode(&described) != nil {
		http.Error(w, "invalid placement", http.StatusBadRequest)
		return
	}
	turn, err := described.request(r.Context(), r.RemoteAddr)
	if err != nil || remotePoolInboundHop(turn) == 0 {
		// With no hop the session could be placed on a peer again.
		http.Error(w, "invalid placement", http.StatusBadRequest)
		return
	}
	agent := agentOfTurn(turn)
	provider := providerForRequest(agent, turn.URL.Path)
	sessionID := session.ExtractID(turn, s.MaxBodyBytes)
	if s.Lifecycle.Draining() && !s.allowDrainingProxyRequest(agent, sessionID) {
		w.Header().Set(subrouterReasonHeader, relay.ReasonDraining)
		http.Error(w, "subrouter is draining", http.StatusServiceUnavailable)
		return
	}
	model := session.ExtractModel(turn, s.MaxBodyBytes)
	side := sideChannelRequest(provider, agent, sessionID, turn)

	var choice *turnPlacement
	if !side && activeSessionRequest(agent, turn) {
		choice = s.openPlacement(agent, sessionID)
		defer choice.end()
	}
	account, _, userEmail, _, err := s.accountForSessionProviderWithOptions(provider, agent, sessionID, turn,
		accountSelectionOptions{sideChannel: side, placement: choice, crowded: described.Crowded})
	if err == nil {
		// The turn will need it, and a login that cannot serve is refused now.
		account, _, err = s.refreshSelectedAccount(withPlacement(r.Context(), choice), provider, agent, sessionID, userEmail, turn, account)
	}
	switch {
	case err == nil:
	case errors.Is(err, errRefreshTransient):
		w.Header().Set(remotePoolTransientHeader, "1")
		w.Header().Set("Retry-After", "2")
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	case s.refuseTarget(w, r, agent, sessionID, err):
		return
	default:
		w.Header().Set(subrouterReasonHeader, accountSelectionFailureReason(err))
		s.writeAccountSelectionUnavailable(w, turn, err)
		return
	}
	if !side {
		s.clearHoldElsewhere(session.ScopedSessionKey(agent, sessionID), nil)
		if main := s.mainModelOfTurn(turn, provider, sessionID, model, false); main != "" {
			s.noteMainModel(agent, sessionID, main)
		}
		time.AfterFunc(placedAwaits, s.ActiveSessions.Begin(agent, sessionID))
	}
	w.Header().Set(subrouterAccountHeader, account.ID)
	w.WriteHeader(http.StatusNoContent)
}

// whoseQuestion asks a peer whether any of these sessions is warm on it.
type whoseQuestion struct {
	Agent    string   `json:"agent"`
	Sessions []string `json:"sessions"`
	// Person: somebody asks where the chat is whose id begins so, warm or not.
	Person bool `json:"person,omitempty"`
}

// whoseAnswer is the first of them that is, its account, and how long ago it
// was answered there. A turn that was refused there went on elsewhere, so it is
// no use of the session.
type whoseAnswer struct {
	Session string        `json:"session"`
	Account string        `json:"account"`
	Idle    time.Duration `json:"idle"`
	// Placed: it was only given its place there, and nobody has answered it yet. So it has
	// no cache to wait for.
	Placed bool `json:"placed,omitempty"`
	// Chats is for a person who asks.
	Chats []chatPlace `json:"chats,omitempty"`
}

func (s Server) handleWhose(w http.ResponseWriter, r *http.Request) {
	if !s.handoverAllowed(r) {
		http.NotFound(w, r)
		return
	}
	var question whoseQuestion
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, handoverMaxBytes)).Decode(&question) != nil {
		http.Error(w, "invalid question", http.StatusBadRequest)
		return
	}
	if question.Person && len(question.Sessions) == 1 && len(question.Sessions[0]) >= ChatIDMin {
		writeJSON(w, whoseAnswer{Chats: s.chatPlaces(question.Sessions[0], 0)})
		return
	}
	writeJSON(w, s.whose(question.Agent, question.Sessions))
}

// warmHere is the account of a session that is pinned on this daemon, with a
// prompt cache worth keeping, and not handed to another box: "" for none. idle
// is since its last use here. sure is false when this process has not seen the
// session itself, as after a restart: then the pin may be of a session that
// has lived on another box since.
func (s Server) warmHere(agent, sessionID string) (account string, idle time.Duration, sure bool) {
	if sessionID == "" {
		return "", 0, false
	}
	assignment, ok := s.Sessions.Get(agent, sessionID)
	if !ok || assignment.AccountID == "" || !s.sessionWarm(agent, sessionID) {
		return "", 0, false
	}
	if _, elsewhere := s.livesOn(agent, sessionID); elsewhere {
		return "", 0, false
	}
	if s.activeSession(agent, sessionID) {
		return assignment.AccountID, 0, true
	}
	idle, sure = s.ActiveSessions.IdleSince(agent, sessionID)
	if !sure {
		idle = max(min(time.Since(assignment.UpdatedAt), time.Since(assignment.AnsweredAt)), 0)
		if time.Since(cmp.Or(assignment.AnsweredAt, assignment.UpdatedAt)) >= warmSessionIdleTTL {
			return "", 0, false // by what is written down it is cold, though this process has not seen it
		}
	}
	return assignment.AccountID, idle, sure
}

// sendToItsBox answers a relay's turn when its session is warm on a peer the
// relay reaches: this box holds the session there, or does not know it and the
// peer does. The peer decides everything else about the turn.
func (s Server) sendToItsBox(w http.ResponseWriter, r *http.Request, provider accounts.Provider, agent, sessionID string) bool {
	turn := relayTurnOf(r.Context())
	if turn == nil || s.Sessions == nil || sessionID == "" || strings.HasPrefix(sessionID, "fallback:") ||
		!s.peerForwardingAllowed(r) || s.CredentialBroker != nil ||
		provider != accounts.ProviderClaude && provider != accounts.ProviderCodex {
		return false
	}
	sessions := []string{sessionID}
	if id := claudeSubagentID(r); provider == accounts.ProviderClaude && placeableSubagentID(id) {
		// Its own placement, or its session's box, which places it. For its own front's
		// turn this daemon does, which sees more accounts than that box.
		if sessions = []string{subagentSessionID(sessionID, id), sessionID}; turn.here {
			sessions = sessions[:1]
		}
	}
	var ask []*RemotePool
	hereFor := time.Duration(-1) // since the session was used here, if it was
	for i, id := range sessions {
		if id == sessionID && s.remembersModels(agent, id) {
			return false
		}
		if account, idle, sure := s.warmHere(agent, id); account != "" {
			// A front goes on with another box when this one has no room, and the
			// agent may go on on another machine, whose front remembers this one.
			// So a session that was not used here just now may have lived elsewhere
			// since. This daemon's own front knows.
			if sure && (!turn.front || turn.here || idle < justUsed) {
				return false
			}
			hereFor, sessions = idle, sessions[:i+1]
			break
		}
		if p, _, held := s.peerHold(session.ScopedSessionKey(agent, id)); held {
			ask = []*RemotePool{p}
			break
		}
	}
	model := session.ExtractModel(r, s.MaxBodyBytes)
	question := s.questionFor(r, agent, sessions[0], model, sessions)
	knows, side := ask != nil, sideChannelRequest(provider, agent, sessionID, r)
	if ask == nil {
		ask = s.peers()
	}
	ask = slices.DeleteFunc(slices.Clone(ask), func(p *RemotePool) bool { return !p.handsTo(r.Context()) || !s.peerOpenTo(p, r) })
	itsBox := func(h heardBox) bool { return h.Session != "" && (hereFor < 0 || h.Idle < hereFor) }
	began := time.Now()
	heard := s.askBoxes(r.Context(), waitsUntil(r), ask, question, func() bool {
		return knows || side || hereFor >= 0 || s.hasRoom(r.Context(), question)
	}, itsBox)
	for _, h := range heard {
		if !itsBox(h) {
			continue
		}
		p, key, now := h.peer, session.ScopedSessionKey(agent, h.Session), time.Now()
		p.breaker.success(now)
		reason := livesOnAnotherBox
		if !side {
			s.clearHoldElsewhere(key, p)
			if h.Placed {
				reason = relay.ReasonPlaced
				p.delegations.claimTarget(key, now, remotePoolDelegationTTLFor(agent), p.name(), h.Account)
			} else {
				p.delegations.set(key, now, remotePoolDelegationTTLFor(agent), h.Account, p.name())
			}
		}
		if s.Logger != nil {
			s.Logger.Info("session sent to its own box", "remote", p.name(), "agent", agent, "session", h.Session, "account", h.Account, "answered_there", !h.Placed)
		}
		writeGoTo(w, p.Fingerprint, reason)
		return true
	}
	if !knows && !side {
		turn.heard, turn.heardModel, turn.waited = heard, model, time.Since(began)
	}
	return false
}

const livesOnAnotherBox = "session_on_another_box"

func writeGoTo(w http.ResponseWriter, pin, reason string) {
	w.Header().Set(relay.GoToHeader, pin)
	w.Header().Set(subrouterReasonHeader, reason)
	http.Error(w, "this session's account is on another box: "+relay.GoToHeader+" names it", http.StatusMisdirectedRequest)
}

// callerIsHere: the agent runs on this machine. Only then are this daemon's
// accounts the machine's own, and preferred to a box's (budget.Offer.SeenHere).
// The owner, 2026-12-22: "The 2x priority is only for local system accounts
// ... all box accounts are considered the same."
func callerIsHere(r *http.Request) bool {
	if r == nil {
		return true
	}
	turn := relayTurnOf(r.Context())
	if caller, _ := r.Context().Value(requestCallerKey{}).(requestCaller); caller.role != "" || turn != nil && !turn.here {
		// A client machine's own token, whatever tunnel it came through.
		return false
	}
	return fromThisMachine(r)
}

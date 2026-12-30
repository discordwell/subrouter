package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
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
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/pieces"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/session"
)

// Handing a session to the box that holds its account (PATCHES §153). The
// owner, 2026-12-22: "All right here you go. It looks like they are the best
// option so instead of serving to me, you're going to serve to them."
//
// This box decides where a session goes. Where that is another box, it has that one
// place the session, and answers 421 with its certificate's pin in relay.GoToHeader. The
// turn's front, this daemon's own one or one on the client's machine, takes this turn and
// every later one there, and names in relay.ReachesHeader the boxes that it can take it to.
// Nothing is passed on from here.
//
// A session has one box, the one it is pinned on. The box that hands it over
// keeps a hold on the peer, and the box that takes it drops any hold it has.
// A box that is sent a session it does not know asks its peers whose it is
// before it places it, so a relay that restarts, or that has lost a box, moves
// no warm session.

const (
	placePath = "/_subrouter/place"
	whosePath = "/_subrouter/whose"

	handoverMaxBytes = 256 << 10
	// placedAwaits is how long a session placed here for a relay counts as
	// live before its first turn has come.
	placedAwaits = 30 * time.Second
	// justUsed is how long after its last turn here a session is surely here still.
	justUsed = time.Minute
)

// relayTurn is a turn a relay sent: the boxes it reaches, and its body, which
// the relay sends only once it is read.
type relayTurn struct {
	reaches map[string]bool
	body    *lateBody
	// keptBack: the relay sends the body only once it is asked for.
	keptBack bool
	// handedOver: a box took the session (handTo).
	handedOver bool
	// front: a front brings it (relay.FrontHeader), this daemon's own one here.
	front, here bool
	// decides: a daemon that sees more accounts than this one stands behind the
	// front.
	decides bool
	// as is the model as which that daemon has this chat served here (relay.AsHeader).
	as string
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
	// putOff is since when its account puts it off, zero if it does not (relay.PutOffHeader).
	putOff time.Time
	// heard is what the boxes have said about it, for heardModel (crossPoolRanking.hear), and
	// waited how long that took.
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
	left, number, as := r.Header.Get(relay.LeftHeader), r.Header.Get(relay.NumberHeader), r.Header.Get(relay.AsHeader)
	putOff, putOffErr := time.ParseDuration(r.Header.Get(relay.PutOffHeader))
	r.Header.Del(relay.FrontHeader)
	r.Header.Del(relay.LeftHeader)
	r.Header.Del(relay.AsHeader)
	r.Header.Del(relay.NumberHeader)
	r.Header.Del(relay.PutOffHeader)
	if !isRelay || remotePoolInboundHop(r) != 0 {
		return r
	}
	turn := &relayTurn{reaches: map[string]bool{}, keptBack: r.Header.Get("Expect") != "", front: front != "", decides: front == relay.FrontDecides, hide: r.Header.Get(relay.HideHeader) != "", left: left, as: as, number: number, came: time.Now(),
		body: &lateBody{from: r.Body, length: r.ContentLength, turn: turnBodiesFrom(r.Context())}}
	if putOffErr == nil {
		turn.putOff = turn.came.Add(-putOff)
	}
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

// handsTo reports whether this turn's front can take it to the peer.
func (p *RemotePool) handsTo(ctx context.Context) bool {
	turn := relayTurnOf(ctx)
	return turn != nil && turn.reaches[p.forFront().Pin]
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
	// Crowded: the box that chose knows that the account has its number of chats or runs
	// low, and nobody has an account with room.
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

// handing is one attempt to give a turn's chat to an account of another box.
type handing struct {
	// answer sends the turn's front there, nil when the box did not take the chat.
	answer *http.Response
	// why it did not: forced when that account, or that box, cannot have the chat now, and
	// transient when that says nothing about either.
	why accountSwitch
	// continuing: it was refused as the account that the chat is on.
	continuing bool
	status     int
	silent     bool // the box did not answer
	left       bool // nor did anybody wait for that any more: the client has gone
}

// peerDeclined is a box that takes the chat on no account.
const peerDeclined = "peer_declined"

// handTo has a box take the turn's chat, on the account target or for "" on its own choice.
// The path is the one that the client sent: at the transport stage the request has been
// rewritten for a provider.
func (s Server) handTo(p *RemotePool, r *http.Request, agentType, sessionID, path, rawQuery, target string) handing {
	if r.Context().Err() != nil {
		return handing{left: true}
	}
	at := url.URL{Path: path, RawQuery: rawQuery}
	question := s.questionFor(r, agentType, sessionID, session.ExtractModel(r, s.MaxBodyBytes), nil).placement
	question.URL = at.RequestURI()
	if target != "" {
		question.Header.Set(remotePoolTargetAccountHeader, target)
	}
	knows, until := attemptedOf(r.Context()), waitsUntil(r)
	if question.Crowded = knows.crowded; knows.elsewhere {
		until = time.Now().Add(2 * lateBox)
	}
	// The session is held there before the box is asked, so that another turn of it goes to
	// the same account meanwhile, and is not served here.
	key, now, ttl := session.ScopedSessionKey(agentType, sessionID), time.Now(), warmSessionIdleTTL()
	s.clearHoldElsewhere(key, p)
	claimed := p.delegations.claimTarget(key, now, ttl, p.name(), target)
	not := func(out handing) handing {
		p.delegations.release(key, claimed)
		return out
	}
	progressOf(r.Context()).at(phasePeer, p.name()+"/"+target)
	ctx, cancel := context.WithDeadline(r.Context(), until)
	defer cancel()
	said, err := s.askPeer(ctx, p, placePath, question)
	if r.Context().Err() != nil {
		return not(handing{left: true})
	}
	progressOf(r.Context()).at(phaseRouting, "")
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("a box did not answer whether it takes a chat", "remote", p.name(), "agent", agentType, "session", sessionID, "target_account", target, "error", err)
		}
		return not(handing{silent: true, why: classifyAccountSwitch(accountSwitchEvidence{PeerErr: err})})
	}
	if p.refusal.Heard(said.Status, said.Header, now) {
		return not(handing{silent: true, status: said.Status, why: accountSwitch{switchTransient, tokenRefusedReason}})
	}
	if said.Status != http.StatusNoContent {
		out := handing{status: said.Status, why: classifyAccountSwitch(accountSwitchEvidence{PeerStatus: said.Status, PeerHeader: said.Header})}
		if out.continuing = readTargetRefusal(said).Continuing; out.why.Kind == switchForced {
			p.delegations.clearIfHeldOn(key, target)
		}
		return not(out)
	}
	account := cmp.Or(said.Header.Get(subrouterAccountHeader), target)
	p.delegations.setIfHeld(key, now, ttl, account, p.name())
	placementOf(r.Context()).takenOver()
	if turn := relayTurnOf(r.Context()); turn != nil {
		turn.handedOver = true
	}
	s.chose(agentType, sessionID, account, p.name(), "")
	reason := livesOnAnotherBox
	if claimed != 0 {
		reason = relay.ReasonPlaced
	}
	answer := goTo(r, p.forFront().Pin, reason, account)
	if model := session.ExtractModel(r, s.MaxBodyBytes); clientModel(r) != "" && clientModel(r) != model {
		answer.Header.Set(relay.AsHeader, model)
	}
	return handing{answer: answer}
}

// sentOn is an answer of goTo. Its front goes on elsewhere, so nobody was refused anything.
func sentOn(status int, header http.Header) bool {
	return status == http.StatusMisdirectedRequest && header.Get(relay.GoToHeader) != ""
}

// goTo sends the front of a turn to another box, or back to the daemon behind it.
func goTo(r *http.Request, to, reason, account string) *http.Response {
	const message = "this session's account is on another box: " + relay.GoToHeader + " names it\n"
	header := http.Header{relay.GoToHeader: {to}, relay.ReasonHeader: {reason}, "Content-Type": {"text/plain; charset=utf-8"}}
	if account != "" {
		header.Set(subrouterAccountHeader, account)
	}
	hideServingAccount(r, header) // a relay with a client's token reads this head
	return &http.Response{
		Status: "421 Misdirected Request", StatusCode: http.StatusMisdirectedRequest,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Request: r, Header: header,
		ContentLength: int64(len(message)), Body: io.NopCloser(strings.NewReader(message)),
	}
}

func writeResponse(w http.ResponseWriter, response *http.Response) {
	maps.Copy(w.Header(), response.Header)
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

// serveHeldTurn sends a turn of a chat that is held on another box there, on the ACCOUNT
// that the hold names: a prompt cache is one account's (P4). It reports whether it answered.
//
// The hold ends, and the turn is ranked across every pool with the local pin treated as
// cold (turn.forcedSwitch), only on a FORCED switch: the box refuses the account, or takes
// the chat on none. A side request places nothing and is sent after its chat unasked.
func (s Server) serveHeldTurn(w http.ResponseWriter, r *http.Request, agentType, sessionID string, side bool, turn *remotePoolTurn) bool {
	key := session.ScopedSessionKey(agentType, sessionID)
	p, hold, ok := s.peerHold(key)
	switch {
	case !ok || !s.peerForwardingAllowed(r):
		return false // not this caller's to spend: the hold is left as it is
	case !p.handsTo(r.Context()):
		return !side && s.strandedOnPeer(w, r, p, hold, agentType, sessionID, turn, "peer_silent")
	case side:
		writeResponse(w, goTo(r, p.forFront().Pin, livesOnAnotherBox, hold.Account))
		return true
	case s.Front != nil && s.Front.Place(key).As != "" && s.claudeFableRequest(r):
		if s.fableIsBack(r, agentType, sessionID, turn) {
			s.clearHoldElsewhere(key, nil)
			turn.leaves(leftForFable)
			return false
		}
		if _, _, undo, ok := s.rewriteRequestToClaudeOpus(r); ok { // for its box, which goes by the same model
			defer undo()
		}
	}
	out := s.handTo(p, r, agentType, sessionID, r.URL.Path, r.URL.RawQuery, hold.Account)
	switch {
	case out.answer != nil:
		writeResponse(w, out.answer)
		return true
	case out.left:
		return false
	case out.why.Kind == switchForced:
		turn.leaves(out.why.Reason)
		s.bookFailedAttempt(p, hold.Account, out, turn, agentType, sessionID)
		if s.Logger != nil {
			s.Logger.Warn("remote pool hold ended", "remote", p.name(), "agent", agentType, "session", sessionID,
				"account", hold.Account, "reason", out.why.Reason, "kind", out.why.Kind.String())
		}
		return false
	}
	return s.strandedOnPeer(w, r, p, hold, agentType, sessionID, turn, out.why.Reason)
}

// strandedOnPeer is a held turn whose box does not take it now. Its front waits for that
// box, or brings the turn again, for as long as the chat's prompt cache is there. Without
// one, or once the box goes on refusing this machine's token, the chat is placed anew. It
// reports whether it answered.
func (s Server) strandedOnPeer(w http.ResponseWriter, r *http.Request, p *RemotePool, hold remotePoolDelegation, agentType, sessionID string, turn *remotePoolTurn, why string) bool {
	key, reaches := session.ScopedSessionKey(agentType, sessionID), p.handsTo(r.Context())
	switch {
	case hold.claim != 0, p.refusal.Lasts(time.Now()), hold.cacheGone(r),
		countedByItsFront(r) && hold.AnsweredAt.IsZero() && s.Front.Place(key).Box == "", // it was only given its place there: its front knows of no answer
		broughtFromAfar(r) && !reaches: // its client cannot get there at all
		s.clearHoldElsewhere(key, nil)
		turn.leaves(relay.LeftSilent)
		return false
	case reaches:
		// The front waits for that box itself, and knows for how long. While it
		// waited for this one, and this one for that, neither ever ended (2026-12-23).
		writeResponse(w, goTo(r, p.forFront().Pin, livesOnAnotherBox, hold.Account))
		return true
	}
	answerAgain(w, r, agentType, sessionID, "warm_wait:"+why, "peer "+p.name()+" could not be reached")
	return true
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
	account, _, userEmail, err := s.accountForSessionProviderWithOptions(provider, agent, sessionID, turn,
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
		if main := s.mainModelOfTurn(turn, provider, sessionID, model, false); main != "" {
			s.noteMainModel(agent, sessionID, main) // while the hold still says where the model before it was served
		}
		s.clearHoldElsewhere(session.ScopedSessionKey(agent, sessionID), nil)
		s.ActiveSessions.Await(agent, sessionID, placedAwaits)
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
	// Spent asks what each of these chats took here, by scoped key and not by id.
	Spent bool `json:"spent,omitempty"`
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
	// Spent is what each chat took here. A box of a build from before 2026-12-29 does not say.
	Spent map[string][]session.Spent `json:"spent,omitzero"`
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
	if question.Spent {
		writeJSON(w, whoseAnswer{Spent: s.spentHere(question.Sessions)})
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
		if time.Since(cmp.Or(assignment.AnsweredAt, assignment.UpdatedAt)) >= warmSessionIdleTTL() {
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
	chat, _ := s.Sessions.Get(agent, sessionID)
	if _, known := chat.Warm(time.Now())[models.Main(session.ExtractModel(r, s.MaxBodyBytes))]; known ||
		turn.here && s.Front.Place(session.ScopedSessionKey(agent, sessions[0])).As != "" {
		return false // this daemon knows where the chat has its cache for this model (serveHeldTurn)
	}
	for i, id := range sessions {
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
	ask = slices.DeleteFunc(slices.Clone(ask), func(p *RemotePool) bool { return !p.handsTo(r.Context()) })
	itsBox := func(h heardBox) bool {
		// A box that has the subagent itself comes before the one with its chat. At the same
		// moment the chat was given its place here and was answered there. The box counted from
		// when it answered and not from when it was asked: over a slow line, a chat that went on
		// there a moment after it was here looked older there.
		return h.Session != "" && (hereFor < 0 || h.Idle-h.took <= hereFor || slices.Index(sessions, h.Session) < len(sessions)-1)
	}
	began := time.Now()
	heard := s.askBoxes(r.Context(), 0, waitsUntil(r), ask, question, func() budget.Standing {
		if knows || side || hereFor >= 0 {
			return budget.Open // it needs no new place
		}
		return s.standingHere(r.Context(), question, session.NormalizeAccountID(r.Header.Get("X-Subrouter-Preferred-Account-ID")))
	}, itsBox)
	for _, h := range heard {
		if !itsBox(h) {
			continue
		}
		p, key, now := h.peer, session.ScopedSessionKey(agent, h.Session), time.Now()
		reason := livesOnAnotherBox
		if !side {
			s.clearHoldElsewhere(key, p)
			if h.Placed {
				reason = relay.ReasonPlaced
				p.delegations.claimTarget(key, now, warmSessionIdleTTL(), p.name(), h.Account)
			} else {
				p.delegations.set(key, now, warmSessionIdleTTL(), h.Account, p.name())
			}
		}
		if s.Logger != nil {
			s.Logger.Info("session sent to its own box", "remote", p.name(), "agent", agent, "session", h.Session, "account", h.Account, "answered_there", !h.Placed)
		}
		writeResponse(w, goTo(r, p.forFront().Pin, reason, h.Account))
		return true
	}
	turn.heardModel, turn.waited = model, time.Since(began)
	if !knows && !side {
		turn.heard = heard
	}
	return false
}

const livesOnAnotherBox = "session_on_another_box"

// callerIsHere: the agent runs on this machine. Only then are this daemon's
// accounts the machine's own, and go before a box's that are as good. The owner,
// 2026-12-22: "all box accounts are considered the same."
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

package relay

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/session"
)

// ending is what came of sending a turn to one box.
type ending int

const (
	unasked   ending = iota
	answered         // the client has its answer
	elsewhere        // the box named another one
	later            // nothing ran, and the box may serve it later
	noRoom           // the box has no account for it
	notHeld          // the box does not have the account that it is pinned to
	unsent           // the box was not reached
	notOurs          // something else answers at its address
	broke            // it may be running there
)

func (e ending) String() string {
	return [...]string{"unasked", "answered", "elsewhere", "later", "no_room", "not_held", "unreachable", "wrong_certificate", "failed"}[e]
}

// turn is one request, from its arrival to its answer.
type turn struct {
	front          *Front
	in             *http.Request
	key            placeKey
	session, model string // what the body names, when the head does not
	body           *session.Body
	packed         func() []byte
	boxes          []*Box // in the order in which one without a place asks them
	side           bool   // it follows its chat's place and never sets it
	loose          bool   // no turn at all, such as a token count: any box can answer it
	small          bool   // a request on a small model, which can go where its chat does not
	once           bool   // one box, one try
	socket         bool
	began, ends    time.Time

	home    *Box // where its chat lives, nil for one that may go anywhere
	settled bool // its home expects it: the body goes at once
	evicted bool // its home has no room for it any more
	said    map[*Box]ending
	named   *Box // where askedBy has just given it a place
	askedBy *Box
	strayed bool // it could not get to a box where it was given a place

	refusedBy *Box // the last one that had no room for it
	looked    bool // for the boxes that were gone, after everybody else refused
	moves     int

	since     time.Time // it waits since then
	pause     time.Duration
	tries     int
	leaveRoom func()

	// The try under way.
	box   *Box
	final bool // whatever the box says is the answer
	last  bool // nobody else can be asked, so a refusal is the answer
	out   struct {
		kind   ending
		err    error
		to     *Box
		placed bool
	}
}

type turnKey struct{}

func turnFrom(ctx context.Context) *turn { return ctx.Value(turnKey{}).(*turn) }

// crossing is the longest that a close and a turn can pass each other on the
// line: a round trip, and some more.
const crossing = time.Second

const noRetryHeader = "X-Subrouter-No-Retry"

func (f *Front) newTurn(in *http.Request, boxes []*Box, body *session.Body) *turn {
	t := &turn{front: f, in: in, body: body, boxes: boxes, said: map[*Box]ending{}, began: time.Now(), ends: time.Now().Add(f.Wait), socket: websocket.IsWebSocketUpgrade(in)}
	switch strings.ToLower(strings.TrimSpace(in.Header.Get(noRetryHeader))) {
	case "1", "true", "yes":
		t.once = true
	}
	id := session.ExtractRoutingID(in)
	raw, _ := body.Bytes()
	named, model := session.NamedInBody(in.Header, raw)
	if stated := in.Header.Get("X-Subrouter-Model"); stated != "" {
		model = stated
	} else {
		t.model = model
	}
	t.small = strings.Contains(model, "haiku")
	if id == "" {
		id, t.session = named, named
	}
	agent := session.ExtractAgentType(in)
	subagent, rides := subagentOf(in)
	pin, _, _ := session.ExtractAccountIDWithPresence(in)
	t.key = placeKey{agent: agent, session: session.StickySessionID(agent, id), subagent: subagent, pin: pin}
	t.loose = !modelTurn(in)
	t.side = rides || t.loose
	f.findHome(t)
	if t.loose && t.home != nil && t.home.failing() {
		t.home = nil // it has no cache to wait for
	}
	return t
}

// modelTurn is a turn of a chat. Token counts, analytics and tool posts carry a
// chat's id too, and moved 2,029 chats in a week while they set places (PATCHES
// §21).
func modelTurn(in *http.Request) bool {
	if websocket.IsWebSocketUpgrade(in) {
		return true
	}
	path := in.URL.Path
	return in.Method == http.MethodPost && (strings.HasSuffix(path, "/messages") || strings.HasSuffix(path, "/responses") ||
		strings.HasSuffix(path, "/responses/compact"))
}

// findHome is where the chat was last answered, while its prompt cache lasts.
// The daemon in this process knows that for its own accounts, and the later use
// decides. A chat without a home starts at this machine's daemon, which sees
// every account, and on a machine without one at the box that is likely to know
// it.
func (f *Front) findHome(t *turn) {
	at, known := f.places.find(t.key)
	here := slices.IndexFunc(t.boxes, func(b *Box) bool { return b.Here != nil })
	if here >= 0 && t.boxes[here].Used != nil && t.key.session != "" && t.key.pin == "" {
		if used := t.boxes[here].Used(t.key.agent, t.key.id()); used.After(at.used) {
			at, known = place{box: t.boxes[here].Name, used: used}, true
		}
	}
	if known && at.warm() {
		if i := slices.IndexFunc(t.boxes, func(b *Box) bool { return b.Name == at.box }); i >= 0 {
			t.home, t.settled = t.boxes[i], time.Since(at.used) < bodyUnasked
			return
		}
	}
	if here >= 0 {
		return
	}
	if !known {
		key := t.key
		key.subagent = ""
		at, _ = f.places.find(key)
	}
	t.boxes = slices.Clone(t.boxes)
	slices.SortStableFunc(t.boxes, func(a, b *Box) int {
		if aKnows, bKnows := a.Name == at.box, b.Name == at.box; aKnows != bKnows {
			if aKnows {
				return -1
			}
			return 1
		}
		return bytes.Compare(weight(a.Pin, t.key.session), weight(b.Pin, t.key.session))
	})
}

func (t *turn) waiting() bool { return t.leaveRoom != nil }

func (t *turn) stopWaiting(in *http.Request, outcome string) {
	if !t.waiting() {
		return
	}
	t.leaveRoom()
	t.leaveRoom = nil
	t.front.logger.Info("proxy hold ended", "outcome", outcome, "agent", t.key.agent, "session", t.key.id(),
		"path", in.URL.Path, "tries", t.tries, "held", time.Since(t.since).Round(time.Millisecond).String())
}

func (t *turn) why() string {
	if t.out.kind == later && t.out.err != nil {
		return t.out.err.Error() // the box's own words, as in the line before there was a front
	}
	if t.out.err != nil {
		return t.out.kind.String() + ":" + t.out.err.Error()
	}
	if t.home != nil {
		return "unreachable:" + t.home.Name
	}
	return "unreachable"
}

// Carried is what the daemon in this process is told of a turn that its own
// front brings.
type Carried struct {
	// Reaches is the certificates of the boxes that the turn can be sent on to.
	Reaches []string
	// Left: the chat has left the box that this daemon may know it on.
	Left bool
}

type carriedKey struct{}

// CarriedFrom is nil for a turn that no front in this process brings.
func CarriedFrom(ctx context.Context) *Carried {
	carried, _ := ctx.Value(carriedKey{}).(*Carried)
	return carried
}

// attempt sends the turn to one box and notes what came of it.
func (f *Front) attempt(w http.ResponseWriter, in *http.Request, t *turn, box *Box, over bool) {
	t.box, t.out.kind, t.out.err, t.out.to, t.out.placed = box, unasked, nil, nil, false
	t.last = f.lastWord(t, box)
	atHome := box == t.home && !t.evicted // which is asked again before any other
	t.final = over || t.once || (t.last || atHome) && !f.canWait(t)
	if box.Here != nil {
		f.attemptHere(w, in, t)
		return
	}
	began := time.Now()
	if err := box.there(in.Context()); err != nil {
		t.out.kind, t.out.err = unsent, err
	} else if t.socket && f.Socket != nil {
		f.carrySocket(w, in, t)
	} else {
		f.proxy.ServeHTTP(w, t.request(in))
	}
	switch {
	case in.Context().Err() != nil:
		return // the client left, which says nothing about the box
	case t.out.kind == unsent, t.out.kind == broke:
		box.failed(began, t.out.err)
		if box.notOurs() != nil && t.out.kind == unsent {
			t.out.kind = notOurs
		}
		poke(f.look)
	default:
		box.answered()
	}
}

func (f *Front) attemptHere(w http.ResponseWriter, in *http.Request, t *turn) {
	s := &sieve{ResponseWriter: w, turn: t, header: http.Header{}}
	defer func() {
		// The daemon ends an answer that broke in its middle so. If the client was
		// to get none of it, the turn goes on.
		if aborted := recover(); aborted != nil && (aborted != http.ErrAbortHandler || !s.dropped) {
			panic(aborted)
		}
	}()
	t.box.Here.ServeHTTP(s, t.request(in))
	if !s.decided {
		s.WriteHeader(http.StatusOK)
	}
}

// judge reads the head of a box's answer. An error keeps it from the client.
func (t *turn) judge(status int, header http.Header) error {
	reason, far := header.Get(ReasonHeader), t.box.Here == nil
	drop := func(kind ending, why string) error {
		t.out.kind, t.out.err = kind, nil
		if why != "" {
			t.out.err = errors.New(why)
		}
		return errNotTheAnswer
	}
	switch why := header.Get(AgainHeader); {
	case status == http.StatusMisdirectedRequest && header.Get(GoToHeader) != "":
		pin := strings.ToLower(header.Get(GoToHeader))
		if i := slices.IndexFunc(t.boxes, func(b *Box) bool { return b.Pin == pin }); i >= 0 {
			t.out.to = t.boxes[i]
		}
		t.out.placed = reason == ReasonPlaced
		return drop(elsewhere, "")
	case far && status == http.StatusUnauthorized:
		// The box refuses this machine's token; it answers for a provider's 401 with
		// a 503. Passed on, it would make Claude Code change to the user's own login
		// (PATCHES §79). It may just be reading its list of tokens again. After a
		// minute it is a box that is closed to this machine.
		if t.waiting() && time.Since(t.since) > time.Minute {
			return drop(noRoom, tokenRefused)
		}
		return drop(later, tokenRefused)
	case t.final:
	case why != "":
		return drop(later, why)
	case status != http.StatusServiceUnavailable && status != http.StatusTooManyRequests:
	case reason == ReasonDraining:
		return drop(later, reason)
	case t.last:
	case reason == ReasonNotHeld && t.key.pin != "":
		return drop(notHeld, "")
	case t.key.pin == "" && slices.Contains([]string{ReasonExhausted, ReasonNoAccount, ReasonLoginRefused, ReasonAccountLimit}, reason),
		t.key.pin == "" && reason == ReasonPaused && t.small:
		return drop(noRoom, reason)
	}
	t.out.kind = answered
	header.Del(AgainHeader)
	if reason == ReasonAccountLimit {
		header.Del(ReasonHeader) // it was for the front, and the answer is the provider's own
	}
	if seconds, err := strconv.Atoi(header.Get("Retry-After")); far && err == nil && seconds > 60 && t.key.pin == "" {
		header.Set("Retry-After", "60") // Claude Code sleeps as long as it is told (PATCHES §78)
	}
	if (status == http.StatusSwitchingProtocols || status/100 == 2) && !t.side {
		t.front.places.set(t.key, t.box.Name, header.Get("X-Subrouter-Account"), t.small)
	}
	if far {
		t.front.logger.Info("turn carried to a box", "box", t.box.Name, "agent", t.key.agent, "session", t.key.id(), "account", header.Get("X-Subrouter-Account"),
			"method", t.in.Method, "path", t.in.URL.Path, "status", status, "moves", t.moves, "head_ms", time.Since(t.began).Milliseconds())
		if t.front.Stamp != nil {
			t.front.Stamp(t.in, t.box.Name, header)
		}
	}
	// It runs, or is done. Nothing sends it again.
	t.packed = nil
	t.body.Release()
	return nil
}

const tokenRefused = "it does not take this machine's token"

var errNotTheAnswer = errors.New("not the answer")

// receive judges a box's answer. A socket goes on for hours after its head, and
// its chat lives where it does for all that time.
func (t *turn) receive(r *http.Response) error {
	account := r.Header.Get("X-Subrouter-Account")
	if err := t.judge(r.StatusCode, r.Header); err != nil {
		return err
	}
	if line, ok := r.Body.(io.ReadWriteCloser); ok && r.StatusCode == http.StatusSwitchingProtocols {
		key, box := t.key, t.box.Name
		r.Body = &openSocket{ReadWriteCloser: line, used: func() { t.front.places.set(key, box, account, false) }}
	}
	return nil
}

// openSocket notes now and then that a box still talks on it.
type openSocket struct {
	io.ReadWriteCloser
	used func()
	last time.Time
}

func (s *openSocket) Read(p []byte) (int, error) {
	n, err := s.ReadWriteCloser.Read(p)
	if now := time.Now(); n > 0 && now.Sub(s.last) > usedEvery {
		s.last = now
		s.used()
	}
	return n, err
}

const usedEvery = 30 * time.Second

// failed is what ReverseProxy says of a turn that has no answer.
func (t *turn) failed(err error) {
	var unreached errNotSent
	switch {
	case errors.Is(err, errNotTheAnswer):
	case errors.As(err, &unreached):
		t.out.kind, t.out.err = unsent, unreached.err
	default:
		t.out.kind, t.out.err = broke, err
	}
}

// request is the turn as its box gets it. The daemon in this process gets the
// client's own head and body.
func (t *turn) request(in *http.Request) *http.Request {
	var reaches []string
	for _, box := range t.boxes {
		if box != t.box && box.Pin != "" && t.moves < movesPerTurn && t.said[box] == unasked && (t.box.Here == nil || !box.failing()) {
			reaches = append(reaches, box.Pin)
		}
	}
	if t.box.Here != nil {
		out := in.Clone(context.WithValue(in.Context(), carriedKey{}, &Carried{Reaches: reaches, Left: t.strayed || t.home != nil && t.home != t.box}))
		t.body.Attach(out)
		return out
	}
	out := in.Clone(in.Context())
	header := out.Header
	out.URL.Scheme, out.URL.Host, out.Host = t.box.base.Scheme, t.box.base.Host, t.box.base.Host
	if t.session != "" {
		header.Set("X-Subrouter-Session", t.session)
	}
	if t.model != "" {
		header.Set("X-Subrouter-Model", t.model)
	}
	header.Del("X-Api-Key")
	header.Del("Expect")
	if header.Del("Authorization"); t.box.token != "" {
		header.Set("Authorization", "Bearer "+t.box.token)
	}
	header.Set(ReachesHeader, strings.Join(reaches, ","))
	header.Set(FrontHeader, "1")
	if slices.ContainsFunc(t.boxes, func(b *Box) bool { return b.Here != nil }) {
		header.Set(FrontHeader, FrontDecides)
	}
	out.Body, out.ContentLength = http.NoBody, 0
	if t.body.Size() == 0 {
		return out
	}
	t.body.Attach(out)
	if t.box.unpacks.Load() {
		if t.packed == nil {
			t.packed = sync.OnceValue(func() []byte { raw, _ := t.body.Bytes(); return pack(in.Header, raw) })
		}
		if packed := t.packed(); packed != nil {
			header.Set(PackedHeader, PackedZstd+" "+strconv.FormatInt(t.body.Size(), 10))
			out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(packed)), nil }
			out.Body, _ = out.GetBody()
			out.ContentLength = int64(len(packed))
		}
	}
	if !(t.box == t.home && t.settled) && t.box != t.named {
		header.Set("Expect", "100-continue")
	}
	return out
}

// carrier sends a turn to its box once, and once more when the box closed an idle
// connection as the turn went out: one that reloads closes them. The box had not
// taken it. After a silence, or when the connection breaks later, it may be
// running the turn, so only the client sends that again.
type carrier struct{ *Front }

func (c carrier) RoundTrip(out *http.Request) (*http.Response, error) {
	t := turnFrom(out.Context())
	response, closed, err := c.send(out, t.box.transport)
	if closed && out.Context().Err() == nil {
		if out.GetBody != nil {
			if out.Body, err = out.GetBody(); err != nil {
				return nil, err
			}
		}
		response, _, err = c.send(out, t.box.fresh)
	}
	return response, err
}

func (c carrier) send(out *http.Request, over http.RoundTripper) (response *http.Response, closed bool, err error) {
	var sent, reused, answered atomic.Bool
	var got atomic.Int64
	trace := &httptrace.ClientTrace{
		Got100Continue:       func() { sent.Store(true) },
		GotFirstResponseByte: func() { answered.Store(true) },
		GotConn: func(conn httptrace.GotConnInfo) {
			got.Store(time.Now().UnixNano())
			// One that was opened for another turn, and then not needed, was idle too.
			if reused.Store(conn.Reused || conn.WasIdle); !conn.Reused {
				poke(c.warm)
			}
		},
	}
	if out.Header.Get("Expect") == "" {
		trace.WroteHeaders = func() { sent.Store(true) }
	}
	response, err = over.RoundTrip(out.WithContext(httptrace.WithClientTrace(quiet{out.Context()}, trace)))
	switch {
	case err == nil:
		response.Request = out
		return response, false, nil
	case reused.Load() && !answered.Load() && closedByTheBox(err) && time.Since(time.Unix(0, got.Load())) < crossing:
		return nil, true, err
	case !sent.Load(), websocket.IsWebSocketUpgrade(out):
		return nil, false, errNotSent{err}
	}
	return nil, false, fmt.Errorf("the box failed after it was sent the turn: %w", err)
}

// carrySocket opens a WebSocket at the box and hands both ends to Socket.
func (f *Front) carrySocket(w http.ResponseWriter, in *http.Request, t *turn) {
	out := t.request(in)
	for _, name := range []string{"Connection", "Upgrade", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions"} {
		out.Header.Del(name)
	}
	dialer := websocket.Dialer{NetDialTLSContext: t.box.transport.DialTLSContext}
	conn, answer, err := dialer.DialContext(quiet{in.Context()}, "wss://"+out.URL.Host+out.URL.RequestURI(), out.Header)
	if answer == nil {
		t.out.kind, t.out.err = unsent, err
		return
	}
	defer answer.Body.Close()
	if t.judge(answer.StatusCode, answer.Header) != nil {
		return
	}
	if err != nil {
		header := w.Header()
		for name, values := range answer.Header {
			header[name] = values
		}
		header.Del("Content-Length") // gorilla keeps the first kilobyte of it
		w.WriteHeader(answer.StatusCode)
		_, _ = io.Copy(w, answer.Body)
		return
	}
	defer conn.Close()
	account := answer.Header.Get("X-Subrouter-Account")
	f.Socket(w, in, t.box.Name, conn, answer, func() { f.places.set(t.key, t.box.Name, account, false) })
}

// sieve is the client as the daemon in this process sees it. An answer that is
// not the turn's goes no further.
type sieve struct {
	http.ResponseWriter
	turn             *turn
	header           http.Header
	decided, dropped bool
}

func (s *sieve) Header() http.Header {
	if s.decided && !s.dropped {
		return s.ResponseWriter.Header()
	}
	return s.header
}

func (s *sieve) WriteHeader(status int) {
	if s.decided {
		if !s.dropped {
			s.ResponseWriter.WriteHeader(status)
		}
		return
	}
	if status < http.StatusOK && status != http.StatusSwitchingProtocols {
		return // the final status is not known yet, and nothing served here needs one
	}
	s.decided, s.dropped = true, s.turn.judge(status, s.header) != nil
	if s.dropped {
		return
	}
	header := s.ResponseWriter.Header()
	for name, values := range s.header {
		header[name] = values
	}
	s.ResponseWriter.WriteHeader(status)
}

func (s *sieve) Write(p []byte) (int, error) {
	if !s.decided {
		s.WriteHeader(http.StatusOK)
	}
	if s.dropped {
		return len(p), nil
	}
	return s.ResponseWriter.Write(p)
}

func (s *sieve) FlushError() error {
	if !s.decided {
		s.WriteHeader(http.StatusOK)
	}
	if s.dropped {
		return nil
	}
	return http.NewResponseController(s.ResponseWriter).Flush()
}

func (s *sieve) Flush() { _ = s.FlushError() }

// Hijack is how the daemon answers an upgrade: it writes the 101 itself.
func (s *sieve) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if !s.decided {
		s.decided = true
		_ = s.turn.judge(http.StatusSwitchingProtocols, s.header)
	}
	return http.NewResponseController(s.ResponseWriter).Hijack()
}

func (s *sieve) Unwrap() http.ResponseWriter { return s.ResponseWriter }

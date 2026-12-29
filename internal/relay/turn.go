package relay

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/pieces"
	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/session"
)

// ending is what came of asking one box to take a turn.
type ending int

const (
	unasked   ending = iota
	answered         // the client has its answer
	elsewhere        // the box named another one
	nowhere          // the daemon here knows no other box for a chat that lost its own
	refused          // the box has no account for it, and another may have one
	later            // nothing ran, and the same box may serve it later
	silent           // the box is not there
	gone             // nor has it been for so long that it is not waited for alone (Gone)
	notOurs          // something else answers at its address
	unsent           // nothing of it had left when the way there failed
	broke            // it may be running there
)

func (e ending) String() string {
	return [...]string{"unasked", "answered", "elsewhere", "nowhere", "refused", "later", "unreachable", "gone", "wrong_certificate", "unsent", "failed"}[e]
}

// word is the last that a turn knows of a box.
type word struct {
	ending
	err   error
	until time.Time       // when one that said "later" may take the turn, zero for unknown
	over  context.Context // ends with the silence of a silent one
	words string          // what was said of that silence then
}

// turn is one request, from its arrival to its answer.
type turn struct {
	front          *Front
	in             *http.Request
	key            placeKey
	session, model string // what the body names, when the head does not
	body           *session.Body
	boxes          []*Box // in the order in which one without a home asks them
	listed         []*Box // the same as the front was told them
	side           bool   // it follows its chat's place and never sets it
	loose          bool   // no turn at all, such as a token count: any box can answer it
	small          bool   // a request on a small model, which can go where its chat does not
	once           bool   // its client asks for no second try
	socket         bool
	began, ends    time.Time

	list   *pieces.List   // of a long body, made when a box first needs it
	parcel *pieces.Parcel // the one on its way
	out    time.Time      // when the latest try left for its box
	whole  bool           // a box could not put its pieces together, so none are named
	sent   atomic.Int64   // bytes of its body that have left, in all its tries

	home    *Box      // where its chat lives, nil for one that may go anywhere
	as      string    // the model as which it is served there (AsHeader)
	used    time.Time // when it was last answered there
	lost    time.Time // since when its cache there is known to be gone (cold)
	expects *Box      // the box that surely keeps it or was just given it, and wants the body at once

	round // what it was told since it last waited

	doubt *sending // it left for a box that may have it, and could not be asked yet
	only  *Box     // a provider may be running it for this box, so no other one may have it
	ran   int      // how often that was so: each time may be paid for
	freed string   // why its box had it placed anew by the daemon here (GoBehind)

	putOff time.Time // since when its account puts it off (PutOffHeader)

	seated bool      // it has a place among those that wait
	waits  time.Time // since when
	pause  time.Duration

	// The try under way.
	box      *Box
	mayGoTo  []*Box // where box may send it on to
	kind     ending
	err      error
	until    time.Time
	to       *Box   // where box sent it
	placedTo bool   // it was only given a place there
	at       string // the box that answered, by its name
	mayName  bool   // the daemon here may only name another box (Carried.Others)
}

// round is thrown away as a whole when the turn waits. Then every box is asked
// again.
type round struct {
	said      map[*Box]word
	moves     int      // how often a box sent it on
	refusal   *refusal // the client's answer if nobody takes the turn
	askedGone bool     // the boxes that are gone were asked once more
	noOther   bool     // the daemon here has said "nowhere"
}

type turnKey struct{}

func turnFrom(ctx context.Context) *turn { return ctx.Value(turnKey{}).(*turn) }

const noRetryHeader = "X-Subrouter-No-Retry"

func (f *Front) newTurn(in *http.Request, boxes []*Box, body *session.Body, from Start) *turn {
	t := &turn{front: f, in: in, body: body, boxes: boxes, listed: boxes, began: time.Now(), ends: time.Now().Add(f.Wait), socket: websocket.IsWebSocketUpgrade(in)}
	switch strings.ToLower(strings.TrimSpace(in.Header.Get(noRetryHeader))) {
	case "1", "true", "yes":
		t.once = true
	}
	id := session.ExtractRoutingID(in)
	named, model := body.Named(in.Header, id == "")
	if stated := in.Header.Get("X-Subrouter-Model"); stated != "" {
		model = stated
	} else {
		t.model = model
	}
	family, known := models.Of(model)
	t.small = known && family.Small
	if id == "" {
		// A box has to know the turn by the ID under which the daemon here has kept a place
		// there for it.
		id, t.session = named, cmp.Or(named, session.UnnamedID(in))
	}
	agent := session.ExtractAgentType(in)
	subagent, rides := subagentOf(in)
	pin, _, _ := session.ExtractAccountIDWithPresence(in)
	if f.Order != nil {
		t.boxes = f.Order(slices.Clone(boxes))
	}
	t.key = placeKey{agent: agent, session: session.StickySessionID(agent, id), subagent: subagent, pin: pin}
	t.loose = !modelTurn(in)
	t.side = rides || t.loose
	f.findHome(t, from)
	return t
}

// Start is where a turn of a chat starts, as the daemon in this process says. It is
// AtHome but for a chat that goes on with several models: that daemon alone knows where
// each was served.
type Start int

const (
	AtHome  Start = iota
	Anew          // its place counts for nothing: it has no cache for its model there
	ViaHere       // the daemon here passes it on to its place
)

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

// findHome is where the chat was last answered, for an hour, and for as long as that
// box is silent: a chat that lost its box comes to this machine last, also when it
// was idle meanwhile. The daemon in this process knows that for its own accounts, and
// the later use decides. A chat without a home starts at this machine's daemon,
// which sees every account, and on a machine without one at the box that is likely to
// know it.
func (f *Front) findHome(t *turn, from Start) {
	at, known := f.places.find(t.key)
	here := slices.IndexFunc(t.boxes, func(b *Box) bool { return b.Here != nil })
	if here >= 0 && from != AtHome {
		if from == ViaHere && at.warm() {
			t.home, t.used = t.boxes[here], at.used
		}
		return
	}
	if here >= 0 && t.boxes[here].Used != nil && t.key.session != "" && t.key.pin == "" {
		if used := t.boxes[here].Used(t.key.agent, t.key.id()); used.After(at.used) {
			at, known = place{box: t.boxes[here].Name, used: used}, true
		}
	}
	if i := slices.IndexFunc(t.boxes, func(b *Box) bool { return b.Name == at.box }); known && i >= 0 {
		if _, silent := t.boxes[i].silent(); at.warm() || silent != nil {
			if t.home, t.used, t.as = t.boxes[i], at.used, at.as; time.Since(at.used) < bodyUnasked {
				t.expects = t.home
			}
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
		if f.Order != nil {
			return 0
		}
		return bytes.Compare(weight(a.Pin, t.key.session), weight(b.Pin, t.key.session))
	})
}

// weight orders the boxes for a chat that none of them has.
func weight(pin, sessionID string) []byte {
	sum := sha256.New()
	_ = binary.Write(sum, binary.BigEndian, uint32(len(pin)))
	_, _ = io.WriteString(sum, pin+sessionID)
	return sum.Sum(nil)
}

func (t *turn) daemonHere() *Box {
	for _, box := range t.boxes {
		if box.Here != nil {
			return box
		}
	}
	return nil
}

// away: the chat's box can't take this turn now.
func (t *turn) away() bool {
	return t.home != nil && !t.loose && slices.Contains([]ending{later, silent, gone, notOurs}, t.said[t.home].ending)
}

// isLost: nor is there anything left to wait for. The chat goes on as a new one does,
// at another box first and on this machine last.
func (t *turn) isLost() bool { return t.away() && !t.lost.IsZero() && t.key.pin == "" }

// hasOther: another box can be asked for a chat that lost its own.
func (t *turn) hasOther() bool {
	return slices.ContainsFunc(t.boxes, func(b *Box) bool { return b.Here == nil && t.said[b].ending == unasked })
}

// left is why this turn comes to a box that is not its chat's (LeftHeader), "" when it
// is or when the chat has none.
func (t *turn) left() string {
	switch {
	case t.expects == t.box && t.box.Here == nil:
		return "" // it was just given its place there
	case t.freed != "":
		return t.freed
	case t.home != nil && t.home != t.box:
		if said := t.said[t.home]; said.ending == refused && said.err != nil && said.err != errTokenRefused {
			return said.err.Error()
		}
		return LeftSilent
	case t.expects != nil && t.expects != t.box:
		return "unreachable"
	}
	return ""
}

// asHere is as, at the box of the chat's place alone.
func (t *turn) asHere() string {
	if t.box != t.home && t.box != t.expects {
		return ""
	}
	return t.as
}

// know takes in the boxes as they are listed now: one may have another address since
// the turn waits. The order in which a turn asks them stays.
func (t *turn) know(listed []*Box) {
	if slices.Equal(listed, t.listed) {
		return
	}
	t.listed = listed
	now := func(was *Box) *Box {
		i := slices.IndexFunc(listed, func(b *Box) bool { return was != nil && b.Name == was.Name })
		if i < 0 {
			return nil
		}
		return listed[i]
	}
	var boxes []*Box
	for _, was := range t.boxes {
		if box := now(was); box != nil {
			boxes = append(boxes, box)
		}
	}
	for _, box := range listed {
		if !slices.Contains(boxes, box) {
			boxes = append(boxes, box)
		}
	}
	t.boxes, t.home, t.expects, t.only = boxes, now(t.home), now(t.expects), now(t.only)
	if t.doubt != nil {
		t.doubt.box = cmp.Or(now(t.doubt.box), t.doubt.box)
	}
}

// cold: nothing is left at the chat's home that is worth a wait.
func (t *turn) cold() bool {
	if t.home == nil {
		return false
	}
	raw, _ := t.body.Bytes()
	return CacheGone(t.used, raw)
}

// Carried is what the daemon in this process is told of a turn that its own
// front brings.
type Carried struct {
	// Reaches is the certificates of the boxes that the turn can be sent on to.
	Reaches []string
	// Left is why the chat has left the box that this daemon may know it on, or could
	// not get to the one where this daemon gave it a place (LeftHeader).
	Left string
	// Others: the chat's box is away and its cache gone, so it goes on at another box if
	// one has room for a new chat (ReasonNoOtherBox).
	Others bool
	// Came is when the turn came to the front, and PutOff since when its account puts it
	// off, zero if it does not.
	Came, PutOff time.Time
}

type carriedKey struct{}

// CarriedFrom is nil for a turn that no front in this process brings.
func CarriedFrom(ctx context.Context) *Carried {
	carried, _ := ctx.Value(carriedKey{}).(*Carried)
	return carried
}

// attempt asks one box to take the turn, and leaves what came of it in t.
func (f *Front) attempt(w http.ResponseWriter, in *http.Request, t *turn, box *Box) {
	t.box, t.mayGoTo = box, t.others(box)
	t.kind, t.err, t.until, t.to, t.placedTo = unasked, nil, time.Time{}, nil, false
	if box.Here != nil {
		f.attemptHere(w, in, t)
		return
	}
	if f.Asks != nil {
		f.Asks(in, box.Name)
		defer func() {
			if t.kind != answered && t.kind != elsewhere {
				f.held(t)
			}
		}()
	}
	// A stopped box may take a connection and never answer. A new chat could then go
	// nowhere else, once its body has left. So it looks first, which costs each chat
	// one round trip once. A chat that lives there goes at once: it would wait for
	// this box anyway, and on a dead connection it is sent again after askAfter.
	if box != t.home && box.quiet() && f.look(in.Context(), box) != nil {
		t.kind = silent
		return
	}
	// A turn that did not get through is sent again once a look has found the box,
	// and one that may have got through once the box has said that it did not. A long
	// one goes on as long as each try finds that the box lacks less.
	lacked := int64(math.MaxInt64)
	for tries := 0; tries < 2; tries++ {
		if t.doubt != nil {
			said := t.doubt.has(in.Context())
			for until := time.Now().Add(2 * askAfter); said == hasComes && time.Now().Before(until) && pause(in.Context(), time.Second); {
				said = t.doubt.has(in.Context()) // the connection has broken, and the box has yet to notice
			}
			switch said {
			case hasNot:
				t.doubt = nil
			case hasNobody:
				if t.kind, t.err = later, errors.New("it can't be asked for the turn"); f.look(in.Context(), box) != nil {
					t.kind = silent
				}
				return
			default:
				t.kind, t.err = broke, errors.New("the box says about the turn: "+said)
				return
			}
		}
		if t.socket && f.Socket != nil {
			f.carrySocket(w, in, t)
		} else {
			f.proxy.ServeHTTP(w, t.request(in))
		}
		if t.kind != unsent && (t.kind != broke || t.doubt == nil) {
			break
		}
		if p := t.parcel; p != nil && p.Lacks.Load() > 0 && p.Lacks.Load() < lacked && time.Now().Before(t.ends) {
			tries, lacked = 0, p.Lacks.Load()
		}
		if f.look(in.Context(), box) != nil {
			t.kind = silent
			return
		}
	}
	if t.kind == unsent {
		t.kind = later // the box is there, and the way to it is not open to a turn
	}
}

// others is the boxes that box may send the turn on to. It is told of a silent box
// too: the chat may live there, and then it waits, unless its cache there is gone, or it
// was only just given its place there and could not get to it. The daemon here places a
// new chat on it once it is back.
func (t *turn) others(box *Box) (others []*Box) {
	if t.moves >= movesPerTurn {
		return nil
	}
	for _, other := range t.boxes {
		said, justPlaced := t.said[other].ending, other == t.expects && other != t.home
		if other != box && other.Pin != "" && (said == unasked || said == silent && !justPlaced && !(other == t.home && !t.lost.IsZero())) {
			others = append(others, other)
		}
	}
	return others
}

func (f *Front) attemptHere(w http.ResponseWriter, in *http.Request, t *turn) {
	s := &sieve{ResponseWriter: w, turn: t, header: http.Header{}}
	defer func() {
		// The daemon ends an answer that broke in its middle so. If the client was
		// to get none of it, the turn goes on.
		if aborted := recover(); aborted != nil && (aborted != http.ErrAbortHandler || !s.dropped) {
			panic(aborted)
		}
		if s.dropped {
			t.keep(s.status, s.header, s.body.Bytes())
		}
	}()
	t.box.Here.ServeHTTP(s, t.request(in))
	if !s.decided {
		s.WriteHeader(http.StatusOK)
	}
}

// judge reads the head of a box's answer, and is the turn's ending with the
// reason for it.
func (t *turn) judge(status int, header http.Header) (kind ending, why error) {
	reason, now := header.Get(ReasonHeader), time.Now()
	closed := t.box.Here == nil && t.box.refusal.Heard(status, header, now)
	switch again := header.Get(AgainHeader); {
	case status == http.StatusMisdirectedRequest && header.Get(GoToHeader) == GoBehind:
		if here := t.daemonHere(); here != nil && here != t.box {
			t.to, t.placedTo, t.freed, t.home = here, true, cmp.Or(reason, LeftSilent), nil
		}
		return elsewhere, nil
	case status == http.StatusMisdirectedRequest && header.Get(GoToHeader) != "":
		pin := strings.ToLower(header.Get(GoToHeader))
		if i := slices.IndexFunc(t.mayGoTo, func(b *Box) bool { return b.Pin == pin }); i >= 0 {
			t.to, t.placedTo, t.as = t.mayGoTo[i], reason == ReasonPlaced, header.Get(AsHeader)
		}
		return elsewhere, nil
	case reason == ReasonNoOtherBox:
		return nowhere, nil
	case closed && t.box.refusal.Lasts(now):
		return refused, errTokenRefused
	case closed:
		return later, errTokenRefused // it may just be reading its list of tokens again
	case again != "":
		if in, err := time.ParseDuration(header.Get(AgainInHeader)); err == nil {
			t.until = now.Add(in)
		}
		if header.Get(AgainOnlyHereHeader) != "" {
			t.only = t.box
			t.ran++
			t.front.logger.Warn("a turn is sent again that a provider may be running", "box", t.box.Name, "session", t.key.id(), "try", t.ran+1, "reason", again)
		}
		if again == ReasonPaused && t.putOff.IsZero() {
			t.putOff = now
		}
		t.whole = t.whole || again == NotAsNamed
		return later, errors.New(again)
	case status != http.StatusServiceUnavailable && status != http.StatusTooManyRequests && reason != ReasonRefused:
	case reason == ReasonDraining:
		return later, errors.New(reason)
	case t.key.pin != "":
		if reason == ReasonNotHeld {
			return refused, errors.New(reason)
		}
	case slices.Contains([]string{ReasonExhausted, ReasonNoAccount, ReasonLoginRefused, ReasonLoginUnusable, ReasonAccountLimit, ReasonRefused}, reason), reason == ReasonPaused && (t.small || t.box != t.home):
		return refused, errors.New(reason)
	}
	return answered, nil
}

// errTokenRefused: the box itself answered 401 (Refusal.Heard).
var errTokenRefused = errors.New("the box does not take this machine's token")

// read judges a box's answer. When it is the turn's, nothing sends the turn
// again: it runs, or is done.
func (t *turn) read(status int, header http.Header) (theAnswer bool) {
	if t.kind, t.err = t.judge(status, header); t.kind != answered {
		return false
	}
	if (status == http.StatusSwitchingProtocols || status/100 == 2) && !t.side {
		at := place{box: t.box.Name, account: header.Get("X-Subrouter-Account"), small: t.small, as: t.asHere()}
		if to := header.Get(peerHeader); to != "" && t.box.Here != nil {
			at.box = to
		}
		t.at = at.box
		t.front.places.set(t.key, at)
		if t.home != nil && t.box != t.home {
			t.front.logger.Info("a chat went on at another box", "agent", t.key.agent, "session", t.key.id(), "from", t.home.Name, "to", t.box.Name,
				"why", t.said[t.home].String(), "last_answer_ago", time.Since(t.used).Round(time.Second).String())
		}
	}
	if t.box.Here == nil {
		// Status lines and the deploy scripts read this line by its words and names.
		t.front.logger.Info("serving from remote pool", "remote", t.box.Name, "agent", t.key.agent, "session", t.key.id(),
			"method", t.in.Method, "path", t.in.URL.Path, "status", status, "served_account", header.Get("X-Subrouter-Account"),
			"moves", t.moves, "head_ms", time.Since(t.began).Milliseconds(), "out_ms", t.out.Sub(t.began).Milliseconds(),
			"took", header.Get(TookHeader), "bytes", t.body.Size(), "sent", t.sent.Load())
	}
	t.forClient(t.box, header)
	t.body.Release()
	t.front.stopWaiting(t, "answered")
	return true
}

// forClient takes out of an answer's head what is for the front alone.
func (t *turn) forClient(box *Box, header http.Header) {
	header.Del(AgainHeader)
	header.Del(AgainInHeader)
	header.Del(AgainOnlyHereHeader)
	header.Del(WorkerHeader)
	header.Del(TookHeader)
	if reason := header.Get(ReasonHeader); reason == ReasonAccountLimit || reason == ReasonRefused {
		header.Del(ReasonHeader) // the answer is the provider's own
	}
	if box.Here != nil {
		return
	}
	if seconds, err := strconv.Atoi(header.Get("Retry-After")); err == nil && seconds > 60 && t.key.pin == "" {
		header.Set("Retry-After", "60") // Claude Code sleeps as long as it is told (PATCHES §78)
	}
	if t.front.Stamp != nil {
		t.front.Stamp(t.in, box.Name, header)
	}
}

// refusal is what a box said that did not take the turn. The daemon here sees
// more accounts than a far box, so its words stand.
type refusal struct {
	box    *Box
	status int
	header http.Header
	body   []byte
}

const refusalMax = 64 << 10

// stands: it is the provider's word on the request, which no box's own words replace.
func (r *refusal) stands() bool { return r != nil && r.header.Get(ReasonHeader) == ReasonRefused }

func (t *turn) keep(status int, header http.Header, body []byte) {
	if t.kind != refused && t.kind != later || t.err == errTokenRefused || t.refusal.stands() ||
		t.box.Here == nil && t.refusal != nil && t.refusal.box.Here != nil && header.Get(ReasonHeader) != ReasonRefused {
		return
	}
	t.refusal = &refusal{t.box, status, header.Clone(), body}
}

var errNotTheAnswer = errors.New("not the answer")

// receive judges a far box's answer. A socket goes on for hours after its head,
// and its chat lives where it does for all that time.
func (t *turn) receive(r *http.Response) error {
	if !t.read(r.StatusCode, r.Header) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, refusalMax))
		t.keep(r.StatusCode, r.Header, body)
		return errNotTheAnswer
	}
	if line, ok := r.Body.(io.ReadWriteCloser); ok && r.StatusCode == http.StatusSwitchingProtocols {
		key, box := t.key, t.at
		r.Body = &openSocket{ReadWriteCloser: line, used: func() { t.front.places.touch(key, box) }}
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
	switch {
	case errors.Is(err, errNotTheAnswer):
	case errors.As(err, new(errNotSent)):
		t.kind, t.err = unsent, err
	default:
		t.kind, t.err = broke, err
	}
}

// request is the turn as its box gets it. The daemon in this process gets the
// client's own head and body.
func (t *turn) request(in *http.Request) *http.Request {
	defer func() { t.out = time.Now() }()
	var reaches []string
	for _, box := range t.mayGoTo {
		reaches = append(reaches, box.Pin)
	}
	left := t.left()
	t.parcel = nil
	if t.box.Here != nil {
		out := in.Clone(context.WithValue(in.Context(), carriedKey{}, &Carried{Reaches: reaches, Left: left, Others: t.mayName, Came: t.began, PutOff: t.putOff}))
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
	header.Set(TookHeader, "1")
	header.Set(FrontHeader, "1")
	if here := t.daemonHere(); here != nil && (t.said[here].ending == unasked || t.refusal.stands()) && t.moves < movesPerTurn {
		header.Set(FrontHeader, FrontDecides)
	}
	if left != "" {
		header.Set(LeftHeader, left)
	}
	if as := t.asHere(); as != "" {
		header.Set(AsHeader, as)
	}
	if !t.putOff.IsZero() {
		header.Set(PutOffHeader, time.Since(t.putOff).String())
	}
	out.Body, out.ContentLength = http.NoBody, 0
	if t.body.Size() == 0 {
		return out
	}
	t.body.Attach(out)
	ask := t.box != t.expects
	if raw, _ := t.body.Bytes(); t.box.unpacks.Load() && len(raw) >= bodyCompressMin && header.Get("Content-Encoding") == "" {
		if t.list == nil {
			t.list = pieces.Cut(raw)
		}
		header.Set(PackedHeader, PackedZstd+" "+strconv.Itoa(len(raw)))
		parcel := pieces.NewParcel(t.list, raw)
		if t.box.joins.Load() {
			ask = ask || len(raw) >= bodyAskedMin
			if !t.whole {
				header.Set(PiecesHeader, t.list.String())
			}
			t.parcel, out.Body, out.ContentLength = parcel, parcel, -1
		} else {
			packed, _ := io.ReadAll(parcel)
			out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(packed)), int64(len(packed))
		}
	}
	if ask {
		header.Set("Expect", "100-continue")
	}
	return out
}

// errNotSent is a failure of a box that has not run the turn.
type errNotSent struct{ err error }

func (e errNotSent) Error() string { return e.err.Error() }
func (e errNotSent) Unwrap() error { return e.err }

// quiet ends with the client's request and carries nothing else of it. The
// transport would pass the box's "100 Continue" on to a client that asked for none.
type quiet struct{ context.Context }

func (quiet) Value(any) any { return nil }

// carrier sends a turn to its box, and once. Of a turn that got no answer it says
// whether the box can have it: errNotSent if nothing of it had left, or if the box
// says that it does not have it. Else the box may be running it, so only the client
// sends it again. A connection that breaks, and a write that fails, tell nothing
// about what the box already has: one such turn was paid for twice (2026-12-22).
type carrier struct{ *Front }

func (c carrier) RoundTrip(out *http.Request) (*http.Response, error) {
	t := turnFrom(out.Context())
	parcel, s := t.parcel, &sending{box: t.box, number: rand.Text()}
	trace := &httptrace.ClientTrace{GotConn: func(got httptrace.GotConnInfo) {
		if conn, ok := got.Conn.(*boxConn); ok {
			s.conn.Store(conn)
		}
		s.since.Store(time.Now().UnixNano())
		if out.ContentLength == 0 && !websocket.IsWebSocketUpgrade(out) {
			s.left.Store(true) // its head is all there is. An upgrade has no turn in it yet
		}
		if !got.Reused {
			c.wantConnections()
		}
	}, Got1xxResponse: func(_ int, header textproto.MIMEHeader) error {
		if conn := s.conn.Load(); conn != nil {
			conn.noteWorker(http.Header(header)) // so that a turn on a new connection that breaks can be asked about
		}
		if lacks := header.Get(LacksHeader); lacks != "" && parcel != nil {
			parcel.Hear(lacks)
			s.heard.Store(true)
		}
		return nil
	}, Got100Continue: func() {
		// It asks for the body and has not said what it lacks. It went back to a build that
		// knows no pieces, and would tell the provider of a turn without a length.
		s.older.Store(out.Header.Get(PiecesHeader) != "" && !s.heard.Load())
	}}
	ctx, giveUp := context.WithCancel(quiet{out.Context()})
	sent := out.WithContext(httptrace.WithClientTrace(ctx, trace))
	sent.GetBody = nil // with one net/http would send some turns again
	if out.ContentLength != 0 {
		sent.Body = &leaving{out.Body, s, t}
	}
	watch, watched := context.WithCancel(ctx)
	word := make(chan string, 1)
	if websocket.IsWebSocketUpgrade(out) {
		word <- "" // its turns come later, and Codex sends them again itself
	} else {
		sent.Header.Set(NumberHeader, s.number)
		go func() {
			said := s.watched(watch)
			if said != "" {
				giveUp()
			}
			word <- said
		}()
	}
	response, err := t.box.transport.RoundTrip(sent)
	watched()
	said := <-word
	if err == nil && said == "" {
		response.Request = out
		if conn := s.conn.Load(); conn != nil {
			conn.noteWorker(response.Header)
		}
		context.AfterFunc(out.Context(), giveUp) // the answer goes on until then
		return response, nil
	}
	giveUp()
	switch {
	case err == nil: // the box gave its word, and it holds
		_ = response.Body.Close()
		err = errors.New("the box answered a turn that it said it does not have")
	case said != "":
		err = errors.New("its connection fell silent, and the box says about the turn: " + said)
	}
	if said != "" {
		t.box.transport.CloseIdleConnections() // they are likely as dead as this one
	}
	if s.older.Load() {
		t.whole = true
	}
	if !s.left.Load() || said == hasNot {
		return nil, errNotSent{err}
	}
	if said == "" {
		t.doubt = s // the box can still be asked
	}
	return nil, fmt.Errorf("the box may have the turn: %w", err)
}

// leaving is the body of a turn on its way out.
type leaving struct {
	io.ReadCloser
	*sending
	turn *turn
}

func (l *leaving) Read(p []byte) (int, error) {
	if l.older.Load() {
		return 0, errors.New("the box says nothing of the pieces, so the turn goes to it whole")
	}
	l.left.Store(true)
	n, err := l.ReadCloser.Read(p)
	l.turn.sent.Add(int64(n))
	if moved := l.turn.front.Moved; moved != nil {
		moved(l.turn.in, n)
	}
	return n, err
}

// carrySocket opens a WebSocket at the box and hands both ends to Socket.
func (f *Front) carrySocket(w http.ResponseWriter, in *http.Request, t *turn) {
	out := t.request(in)
	for _, name := range []string{"Connection", "Upgrade", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions"} {
		out.Header.Del(name)
	}
	dialer := websocket.Dialer{NetDialContext: t.box.transport.DialContext, NetDialTLSContext: t.box.transport.DialTLSContext}
	conn, answer, err := dialer.DialContext(quiet{in.Context()}, "ws"+strings.TrimPrefix(out.URL.Scheme, "http")+"://"+out.URL.Host+out.URL.RequestURI(), out.Header)
	if answer == nil {
		t.kind, t.err = unsent, err
		return
	}
	defer answer.Body.Close()
	if t.receive(answer) != nil {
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
	f.Socket(w, in, t.box.Name, conn, answer, func() { f.places.touch(t.key, t.at) })
}

// sieve is the client as the daemon in this process sees it. An answer that is
// not the turn's goes no further.
type sieve struct {
	http.ResponseWriter
	turn             *turn
	header           http.Header
	decided, dropped bool
	status           int
	body             bytes.Buffer // of a dropped one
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
	s.decided, s.status, s.dropped = true, status, !s.turn.read(status, s.header)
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
		s.body.Write(p[:min(len(p), refusalMax-s.body.Len())])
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
		_ = s.turn.read(http.StatusSwitchingProtocols, s.header)
	}
	return http.NewResponseController(s.ResponseWriter).Hijack()
}

func (s *sieve) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// The front is the one program that carries a turn to a box, on a laptop, on a
// box and on a rented machine alike, and that waits when a turn has to wait.
//
// It chooses no account. The box of a chat does, and says with a 421 where the
// chat goes instead. The front knows where each chat was last answered, whether
// a box is there, and what may be sent twice. docs/design/front.md is one page
// about it.
package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httputil"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/session"
)

const (
	// DefaultWait is as long as an agent stays, and longer. Claude Code leaves a
	// request that has no answer after 3 to 5 minutes and sends it again, and each
	// time that costs it one of its tries, as our 503 does. So a shorter wait has an
	// agent give up sooner. Codex waits as long as it takes (both measured
	// 2026-12-23, docs/design/front.md).
	DefaultWait = 8 * time.Minute
	// DefaultRoom is how many turns may wait at once (PATCHES §58).
	DefaultRoom = 256

	// The pause between two rounds of a turn that waits, while nothing calls it.
	firstPause   = time.Second
	longestPause = 30 * time.Second
	// lookLast is how long a refused turn waits for an answer of the boxes that are
	// gone.
	lookLast = time.Second

	movesPerTurn    = 3
	bodyMax         = 128 << 20 // what a box can send twice
	bodyCompressMin = 32 << 10
	// bodyAskedMin is the length from which a turn waits to hear what the box lacks,
	// also where its chat lives. It costs a round trip.
	bodyAskedMin = 1 << 20
)

// Front answers at the one address that a machine's agents know.
type Front struct {
	// Wait is how long one request waits. Its client sends it again after that.
	Wait time.Duration
	// Room is for the turns that wait. A turn for which there is none gets its
	// failure at once.
	Room Room
	// Elsewhere opens a new connection to somewhere that is not a box. It is how
	// a machine that knows one box can tell that it is online itself.
	Elsewhere func(context.Context) error
	// Leaving is closed when another process has taken over. Whoever waits here
	// is sent there.
	Leaving <-chan struct{}
	// Draining says that this process takes no new work. A wait ends at its next
	// round.
	Draining func() bool
	// NewToken is how this machine gets a new token, for a person whose turn no box
	// took because of the old one.
	NewToken string
	// Order puts the boxes in the order in which a chat without a home asks them,
	// for tests that play each one. Without it the daemon here comes first, and else
	// the chat's id says who does.
	Order func(boxes []*Box) []*Box
	// Socket carries an open WebSocket between a client and a box, and calls used
	// while its chat goes on. Without it the bytes are passed on as they are.
	Socket func(w http.ResponseWriter, in *http.Request, box string, conn *websocket.Conn, answer *http.Response, used func())
	// Stamp is what the client is to read in the head of another box's answer.
	Stamp func(in *http.Request, box string, header http.Header)
	// Asks hears that another box has the word on a turn now, and Held that none has taken it, or that it has to wait for one. So this
	// machine's daemon knows how long it has kept a turn itself.
	Asks func(in *http.Request, box string)
	Held func(in *http.Request)
	// Moved hears of the bytes of a turn's body as they leave for a box.
	Moved func(in *http.Request, bytes int)

	// Three locks: a box's mu (is it there), places.mu (where chats live) and
	// Room.mu. Nobody holds one while it waits for a network, a disk or another.
	life   context.Context
	boxes  func() []*Box
	logger *slog.Logger
	proxy  *httputil.ReverseProxy
	places places
	cold   chan struct{} // a turn had to open a connection
}

// NewFront returns a front to boxes that lives as long as life. The list may
// change, so it is asked for at each turn.
func NewFront(life context.Context, boxes func() []*Box, logger *slog.Logger) *Front {
	if logger == nil {
		logger = slog.Default()
	}
	f := &Front{Wait: DefaultWait, Room: Room{Turns: DefaultRoom, Bytes: 512 << 20},
		life: life, boxes: boxes, logger: logger, cold: make(chan struct{}, 1)}
	f.proxy = &httputil.ReverseProxy{
		Rewrite:        func(*httputil.ProxyRequest) {},
		Transport:      carrier{f},
		FlushInterval:  -1,
		ModifyResponse: func(r *http.Response) error { return turnFrom(r.Request.Context()).receive(r) },
		ErrorHandler:   func(_ http.ResponseWriter, r *http.Request, err error) { turnFrom(r.Context()).failed(err) },
		ErrorLog:       slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	return f
}

// Room is how many turns may wait at once, and how many bytes of theirs.
type Room struct {
	Turns int
	Bytes int64

	mu    sync.Mutex
	turns int
	bytes int64
}

func (r *Room) take(size int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.turns >= r.Turns || r.bytes+size > r.Bytes {
		return false
	}
	r.turns, r.bytes = r.turns+1, r.bytes+size
	return true
}

func (r *Room) leave(size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.turns, r.bytes = r.turns-1, r.bytes-size
}

// Waiting is how many turns wait now.
func (r *Room) Waiting() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns
}

// ServeHTTP is a front that runs alone, on a machine without accounts.
func (f *Front) ServeHTTP(w http.ResponseWriter, in *http.Request) {
	switch {
	case in.URL.Path == "/_subrouter/health":
		f.health(w)
		return
	case strings.HasPrefix(in.URL.Path, "/_subrouter/"):
		http.Error(w, "this is a relay; ask a box", http.StatusNotFound)
		return
	case in.Header.Get("Origin") != "" || !slices.Contains([]string{"", "none"}, in.Header.Get("Sec-Fetch-Site")):
		// Whoever gets past here spends this machine's token. No agent sends these, and a browser puts an Origin on each POST of a page.
		http.Error(w, "this relay serves no web page", http.StatusForbidden)
		return
	}
	var whole bytes.Buffer
	if in.ContentLength > 0 && in.ContentLength <= bodyMax {
		whole.Grow(int(in.ContentLength) + bytes.MinRead)
	}
	if _, err := whole.ReadFrom(io.LimitReader(in.Body, bodyMax+1)); err != nil {
		http.Error(w, "the request body was cut", http.StatusBadRequest)
		return
	}
	if whole.Len() > bodyMax {
		http.Error(w, "the request body is too large", http.StatusRequestEntityTooLarge)
		return
	}
	in.Body, in.ContentLength = http.NoBody, 0
	f.Carry(w, in, f.boxes, session.NewBody(whole.Bytes()), AtHome)
}

// Carry brings one turn to the box of its chat, and its answer back. boxes is
// those that this client may use, this machine's own daemon first, and is asked
// again when the turn has waited. body is the whole of the turn's.
func (f *Front) Carry(w http.ResponseWriter, in *http.Request, boxes func() []*Box, body *session.Body, from Start) {
	t := f.newTurn(in, boxes(), body, from)
	in = in.WithContext(context.WithValue(in.Context(), turnKey{}, t))
	if !t.loose {
		defer f.places.begin(t.key.Key())()
	}
	defer func() {
		f.stopWaiting(t, "client_gone")
		if t.kind == answered && !t.side {
			f.places.touch(t.key, t.at) // its cache lasts from the end of the answer
		}
	}()
	for {
		t.round = round{said: map[*Box]word{}}
		for _, box := range t.boxes {
			f.hear(t, box)
		}
		if awaited := f.goRound(w, in, t); awaited == nil || !f.wait(w, in, t, awaited) {
			return
		}
		t.know(boxes())
	}
}

// hear notes a box that is silent now, and whether it is gone. That stands for
// the round, so that one step of it does not contradict another.
func (f *Front) hear(t *turn, box *Box) {
	over, err := box.silent()
	now, silence := time.Now(), box.Silence()
	words := silence.Words(now)
	switch {
	case err == nil || words == "":
		return
	case errors.As(err, new(errWrongBox)):
		t.said[box] = word{ending: notOurs, err: err}
	case silence.State(now) == Gone:
		t.said[box] = word{ending: gone, err: err, over: over, words: words}
	default:
		t.said[box] = word{ending: silent, err: err, over: over, words: words}
	}
}

// goRound asks one box after the other to take the turn. When none does, it is
// the boxes that are worth waiting for, or nil once the client has its answer or
// has left.
func (f *Front) goRound(w http.ResponseWriter, in *http.Request, t *turn) (awaited []*Box) {
	for {
		if t.lost.IsZero() && t.cold() {
			t.lost = time.Now()
		}
		box, awaited := t.next()
		switch {
		case len(awaited) > 0:
			return awaited
		case box == nil && f.askTheGone(in.Context(), t):
			continue
		case box == nil:
			f.refuse(w, t, "refused")
			return nil
		}
		t.mayName = box.Here != nil && t.isLost() && !t.noOther && t.hasOther()
		f.attempt(w, in, t, box)
		if t.kind == elsewhere || t.kind == refused {
			t.only = nil // whoever has tried it says so
		}
		switch {
		case t.kind == answered || in.Context().Err() != nil:
			return nil
		case t.kind == broke:
			f.logger.Warn("a box failed during a turn", "box", box.Name, "session", t.key.id(), "path", in.URL.Path, "error", t.err, "bytes", t.body.Size(), "sent", t.sent.Load())
			f.say(w, t, "failed", http.StatusBadGateway, failedDuring)
			return nil
		case t.kind == nowhere:
			t.noOther = true
			continue
		case t.kind == elsewhere && t.to == nil:
			f.say(w, t, "failed", http.StatusBadGateway, "the boxes do not agree on where this session goes")
			return nil
		case t.kind == elsewhere:
			f.logger.Info("session goes to another box", "session", t.key.id(), "from", box.Name, "to", t.to.Name, "lives_there", !t.placedTo)
			if t.moves++; t.box.Here != nil && t.said[t.to].ending == silent {
				delete(t.said, t.to) // the daemon here has just had its word
			}
			if t.expects = t.to; !t.placedTo {
				t.home, t.used, t.lost = t.to, time.Now(), time.Time{} // only that box knows how old its cache is
			}
			continue
		case t.kind == silent:
			f.hear(t, box)
		default:
			t.said[box] = word{ending: t.kind, err: t.err, until: t.until}
		}
		f.logger.Info("a box did not take a turn", "box", box.Name, "session", t.key.id(), "path", in.URL.Path, "why", t.said[box].String(), "error", t.said[box].err, "bytes", t.body.Size(), "sent", t.sent.Load())
		if t.once && t.refusal != nil {
			f.refuse(w, t, "refused")
			return nil
		}
	}
}

// next is the one place that decides where a turn goes, and it does so from what
// the boxes said in this round, from whether its chat's cache is gone, and from
// nothing else. It is the box to ask, or the boxes to wait for. Neither means that
// nobody will take the turn.
//
// The owner, 2026-12-25, on a chat whose box is silent: "can we run them on another
// box without busting cache. If we can't, we should wait for an hour." After that it
// is placed as a new chat is, on another box first and on this machine last ("I'm
// like Switzerland", 2026-11-19).
func (t *turn) next() (ask *Box, wait []*Box) {
	only := t.only
	if t.doubt != nil {
		only = t.doubt.box
	}
	if only != nil { // it may be running there
		if t.said[only].ending == unasked {
			return only, nil
		}
		return nil, []*Box{only}
	}
	for _, box := range []*Box{t.expects, t.home} {
		if box != nil && t.said[box].ending == unasked {
			return box, nil
		}
	}
	lost := t.isLost()
	switch {
	case lost || !t.away():
	case t.said[t.home].ending == notOurs:
		return nil, nil // that is no outage
	default:
		return nil, []*Box{t.home} // the chat stays where its cache is
	}
	var here, other *Box
	worthIt, first := false, false
	for _, box := range t.boxes {
		switch t.said[box].ending {
		case unasked:
			switch {
			case !lost:
				return box, nil
			case box.Here != nil:
				here = box
			case other == nil:
				other = box
			}
		case later, silent:
			worthIt = !t.refusal.stands() // it may have room for the turn
			wait = append(wait, box)
			// It comes before this machine, unless it answers and still takes no turn.
			first = first || worthIt && box != t.home && (t.said[box].ending == silent || time.Since(t.lost) < lasts)
		case gone:
			wait = append(wait, box) // nobody waits for it alone
		}
	}
	switch daemon := t.daemonHere(); {
	case other != nil && daemon != nil && !t.noOther:
		return daemon, nil // it knows which other box takes the chat (Carried.Others)
	case here != nil && first:
		return nil, wait
	case here != nil:
		return here, nil
	case other != nil:
		return other, nil
	case worthIt:
		return nil, wait
	}
	return nil, nil
}

// askTheGone: every box that is there has refused the turn. One that was gone may
// have come back since the last look, and then it is asked too. The turn asks for
// itself, since a look under way may have begun while the box was gone.
func (f *Front) askTheGone(ctx context.Context, t *turn) (back bool) {
	if t.askedGone {
		return false
	}
	t.askedGone = true
	ctx, cancel := context.WithTimeout(ctx, lookLast)
	defer cancel()
	there := make([]bool, len(t.boxes))
	var asking sync.WaitGroup
	for i, box := range t.boxes {
		if t.said[box].ending == gone {
			asking.Go(func() { there[i] = box.ask(ctx, box.fresh) == nil })
		}
	}
	asking.Wait()
	for i, box := range t.boxes {
		if there[i] {
			delete(t.said, box)
			back = true
		}
	}
	return back
}

// wait keeps the turn until one of the boxes is back that it needs, or for a
// while. It reports false once the client has its answer or has left.
func (f *Front) wait(w http.ResponseWriter, in *http.Request, t *turn, awaited []*Box) bool {
	f.held(t)
	switch draining := f.Draining != nil && f.Draining(); {
	case draining && t.seated:
		f.say(w, t, "draining", http.StatusBadGateway, "subrouter is draining. Retry.")
		return false
	case !time.Now().Before(t.ends):
		f.refuse(w, t, "deadline")
		return false
	case t.socket || t.once || draining || !f.startWaiting(t):
		f.refuse(w, t, "refused")
		return false
	}
	back, wake := context.WithCancel(in.Context())
	defer wake()
	for _, box := range awaited {
		if over := t.said[box].over; over != nil {
			defer context.AfterFunc(over, wake)()
		}
	}
	enough := t.rest(awaited)
	if enough == 0 {
		enough = t.pause/2 + rand.N(t.pause/2)
	}
	// By the clock on the wall, since the other one stands still while a laptop sleeps.
	for until := time.Now().Round(0).Add(min(enough, time.Until(t.ends))); time.Now().Before(until); {
		select {
		case <-time.After(min(time.Until(until), lookEvery)):
			continue
		case <-back.Done():
			// They do not all go at once.
			if !pause(in.Context(), rand.N(min(t.pause/4, time.Second))) {
				return false
			}
		case <-f.Leaving:
			f.say(w, t, "leaving", http.StatusBadGateway, "subrouter is restarting. Retry.")
			return false
		}
		break
	}
	t.pause = min(2*t.pause, longestPause)
	if t.expects != t.home {
		t.expects = nil // the place that it was given is not kept for so long
	}
	return true
}

// rest is in how long the first of these boxes will take the turn, as they said
// themselves, and firstPause at least. It is zero when one that is there did not say.
func (t *turn) rest(awaited []*Box) time.Duration {
	var first time.Time
	for _, box := range awaited {
		if said := t.said[box]; said.ending == later {
			if said.until.IsZero() {
				return 0
			}
			if first.IsZero() || said.until.Before(first) {
				first = said.until
			}
		}
	}
	if first.IsZero() {
		return 0
	}
	return max(time.Until(first), firstPause)
}

// startWaiting has the turn take its place among those that wait, if it has none
// yet.
func (f *Front) startWaiting(t *turn) bool {
	if t.seated {
		return true
	}
	if !f.Room.take(t.body.Size()) {
		return false
	}
	t.seated, t.waits, t.pause = true, time.Now(), firstPause
	why := "unreachable"
	for box, said := range t.said {
		if said.err != nil && (t.home == nil || box == t.home) {
			why = said.err.Error()
		}
	}
	f.logger.Info("proxy hold started", "reason", why, "agent", t.key.agent, "session", t.key.id(),
		"method", t.in.Method, "path", t.in.URL.Path, "waiting", f.Room.Waiting())
	return true
}

func (f *Front) held(t *turn) {
	if f.Held != nil {
		f.Held(t.in)
	}
}

// stopWaiting is the end of every wait: the answer has begun, or there will be
// none.
func (f *Front) stopWaiting(t *turn, outcome string) {
	if !t.seated {
		return
	}
	t.seated = false
	f.Room.leave(t.body.Size())
	f.logger.Info("proxy hold ended", "outcome", outcome, "agent", t.key.agent, "session", t.key.id(),
		"path", t.in.URL.Path, "held", time.Since(t.waits).Round(time.Millisecond).String())
}

// refuse ends a turn that nobody took, with what a box said to it if one said
// something.
func (f *Front) refuse(w http.ResponseWriter, t *turn, outcome string) {
	if t.doubt != nil {
		f.say(w, t, outcome, http.StatusBadGateway, failedDuring)
		return
	}
	r := t.refusal
	if message := f.shutOut(t); message != "" && (r == nil || r.box.Here == nil && !r.stands()) {
		if r != nil {
			message += " Another box says: " + strings.TrimSpace(string(r.body[:min(len(r.body), 4<<10)]))
		}
		f.say(w, t, outcome, http.StatusServiceUnavailable, message)
		return
	}
	if r != nil {
		f.stopWaiting(t, outcome)
		t.forClient(r.box, r.header)
		header := w.Header()
		for name, values := range r.header {
			header[name] = values
		}
		header.Del("Content-Length")
		w.WriteHeader(r.status)
		_, _ = w.Write(r.body)
		return
	}
	f.held(t)
	status, message := http.StatusServiceUnavailable, "no box can be reached. Retry shortly."
	if t.home != nil {
		switch said := t.said[t.home]; {
		case said.ending == notOurs:
			status, message = http.StatusBadGateway, "the box that has this session does not show the certificate it is known by"
		case said.ending == silent, said.ending == gone:
			message = "the box that has this session cannot be reached: " + said.words + ". Retry shortly."
		}
	}
	if t.socket {
		status = http.StatusBadGateway // for which Codex goes over to HTTPS
	}
	f.say(w, t, outcome, status, message)
}

// shutOut says which boxes did not take this machine's token, and what helps, or
// "" when each of them did. The daemon here says so itself (tokenRefusals).
func (f *Front) shutOut(t *turn) string {
	var names []string
	for _, box := range t.boxes {
		if t.said[box].err == errTokenRefused {
			names = append(names, strconv.Quote(box.Name))
		}
	}
	switch {
	case len(names) == 0:
		return ""
	case t.in.Header.Get(HideHeader) != "":
		return "another box did not take this one's token."
	}
	return "box " + strings.Join(names, " and ") + " did not take this machine's token. If that lasts, run \"subrouter token list\" there to see what became of it. " + f.NewToken
}

const failedDuring = "the box failed during this turn. Retry."

// say answers a turn in the front's own words, as a server error that Claude Code
// and Codex try again.
func (f *Front) say(w http.ResponseWriter, t *turn, outcome string, status int, message string) {
	f.stopWaiting(t, outcome)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "5")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": "subrouter: " + message}})
}

func (f *Front) health(w http.ResponseWriter) {
	type state struct {
		Box    string `json:"box"`
		Up     bool   `json:"up"`
		Silent string `json:"silent,omitempty"`
	}
	var boxes []state
	up := false
	for _, box := range f.boxes() {
		words := box.Silence().Words(time.Now())
		boxes, up = append(boxes, state{box.Name, words == "", words}), up || words == ""
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": up, "relay": true, "boxes": boxes, "sessions": f.places.count(), "waiting": f.Room.Waiting()})
}

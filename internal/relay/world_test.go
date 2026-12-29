package relay

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/pieces"
	"github.com/discordwell/subrouter/session"
)

// A world is a front with its boxes and a client, over a network in memory and in
// virtual time: a test waits for a quarter of an hour in a few milliseconds, and
// never hopes that something has happened by then. Everything is asked at the
// front's own door.
type world struct {
	*testing.T
	f        *Front
	boxes    []*fakeBox
	door     *memListener
	client   *http.Client
	own      []*Box                 // as this front knows them
	moved    atomic.Pointer[[]*Box] // the same once one has a new address
	exit     context.CancelFunc
	ends     []func()
	leaving  chan struct{}
	draining atomic.Bool
	provider error // what this machine meets on its way to the provider
	proofs   int   // how often it went there
	asks     atomic.Int64
	// likes is the box that every box would place a chat on. Else it stays with
	// whom it asks.
	likes *sync.Map
	order []string // in which the boxes are asked
	from  Start    // where turns start that come now
	log   strings.Builder
	mu    sync.Mutex
}

// fakeBox is a box, or for the name "here" the daemon in the front's process. It
// answers each turn with its name, unless reply does it.
type fakeBox struct {
	*Box
	w       *world
	name    string
	mu      sync.Mutex
	seen    []seen
	reply   http.HandlerFunc
	full    atomic.Bool // the daemon here knows that it has no room
	way     error       // what a new connection to it meets
	dials   int
	lines   []*memConn // this machine's ends
	cert    tls.Certificate
	turnsOf atomic.Pointer[Numbers] // what its process knows of turns, nil for an older build
	ran     int                     // turns whose whole body it had, and that it was free to run
	asked   int                     // whether it has a turn
	late    int                     // turns that came after a "no"
	at      At
	slowly  atomic.Int64 // how long it takes to answer a look
	packs   string       // how a body may come to its build
	deaf    atomic.Int64 // so many questions about a turn get no answer
	mute    atomic.Bool  // the box answers them, and its answers are lost
	broken  atomic.Bool  // something else answers in its place, with a 502
	srv     *http.Server
}

type seen struct {
	at   time.Duration // since the world began
	head http.Header
	size int // of its body, -1 when that was not read
}

var began = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC) // of every bubble

// What a new connection can meet, besides what the system says.
var (
	errSilent = errors.New("nothing comes back")
	errTakes  = errors.New("it is taken, and nobody speaks")
	errBreaks = errors.New("it breaks before a word was said")
)

// inWorld plays with the boxes named, "here" among them for a machine with a
// daemon of its own. It plays once for each order in which the other boxes can be
// asked: in use the chat's id decides that, and a fault hid behind it for a day
// (2026-12-22).
func inWorld(t *testing.T, names string, play func(w *world)) {
	t.Helper()
	var others []string
	for _, name := range strings.Fields(names) {
		if name != "here" {
			others = append(others, name)
		}
	}
	for _, order := range orders(others) {
		if !t.Run(strings.Join(order, ","), func(t *testing.T) { inOneWorld(t, names, order, play) }) {
			return
		}
	}
}

func orders(names []string) (all [][]string) {
	if len(names) < 2 {
		return [][]string{names}
	}
	for i, first := range names {
		for _, rest := range orders(append(slices.Clone(names[:i]), names[i+1:]...)) {
			all = append(all, append([]string{first}, rest...))
		}
	}
	return all
}

func inOneWorld(t *testing.T, names string, order []string, play func(w *world)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		w := &world{T: t, likes: &sync.Map{}, order: order}
		for _, name := range strings.Fields(names) {
			w.boxes = append(w.boxes, w.newBox(name))
		}
		for _, b := range w.boxes {
			w.own = append(w.own, b.Box)
		}
		w.ends = append(w.ends, w.start(t.Context()))
		defer func() {
			if t.Failed() {
				t.Log(w.log.String())
			}
		}()
		// Virtual time costs nothing, so a turn that waits for ever would fill the
		// memory in a minute with what is noted of its tries.
		tooLong := time.AfterFunc(12*time.Hour, func() { panic("this world does not end:\n" + w.logged()[:4000]) })
		defer tooLong.Stop()
		// What goes on after this keeps the bubble from ending, and fails the test. A
		// test that gives up ends its world too, or the panic would hide the others.
		defer func() {
			for _, end := range w.ends {
				end()
			}
			for _, b := range w.boxes {
				if b.srv != nil {
					b.srv.Close()
					b.cut(syscall.ECONNRESET)
				}
			}
			time.Sleep(minute) // dials that run out
		}()
		play(w)
	})
}

// start is a new process with a front, and end is how it ends.
func (w *world) start(life context.Context) (end func()) {
	life, w.exit = context.WithCancel(life)
	w.f = NewFront(life, func() []*Box { return *cmp.Or(w.moved.Load(), &w.own) }, slog.New(slog.NewTextHandler(w, nil)))
	w.leaving = make(chan struct{})
	w.f.Order = func(boxes []*Box) []*Box {
		slices.SortStableFunc(boxes, func(a, b *Box) int { return slices.Index(w.order, a.Name) - slices.Index(w.order, b.Name) })
		return boxes // the daemon here is none of them, and so the first
	}
	w.f.Leaving, w.f.Draining = w.leaving, w.draining.Load
	if w.own[0].Here != nil {
		w.f.Elsewhere = func(context.Context) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.proofs++
			return w.provider
		}
	}
	door := newMemListener()
	w.door = door
	carry := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if raw, _ := io.ReadAll(r.Body); w.from != AtHome {
			w.f.Carry(rw, r, w.f.boxes, session.NewBody(raw), w.from)
		} else {
			r.Body = io.NopCloser(bytes.NewReader(raw))
			w.f.ServeHTTP(rw, r)
		}
	})
	srv := &http.Server{Handler: carry, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0)}
	go srv.Serve(door)
	w.client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return door.dial(ctx) }}}
	go w.f.Run()
	synctest.Wait()
	return func() { w.exit(); srv.Close() }
}

// next is the process that takes over from the front of w, beside which it runs,
// with the same boxes.
func (w *world) next() *world {
	n := &world{order: w.order, T: w.T, likes: w.likes, boxes: w.boxes}
	for _, b := range w.boxes {
		box := b.Box
		if b.Here == nil {
			var err error
			if box, err = NewBox(b.at, pinnedTo); err != nil {
				w.Fatal(err)
			}
			box.dialTCP = b.dialTCP
		}
		n.own = append(n.own, box)
	}
	w.ends = append(w.ends, n.start(w.Context()))
	return n
}

func (w *world) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.log.Len() > 1<<20 {
		return len(p), nil
	}
	return w.log.Write(p)
}

// outside is what this machine meets from now on when it looks elsewhere.
func (w *world) outside(way error) { w.mu.Lock(); defer w.mu.Unlock(); w.provider = way }

func (w *world) looks() int { w.mu.Lock(); defer w.mu.Unlock(); return w.proofs }

func (w *world) logged() string { w.mu.Lock(); defer w.mu.Unlock(); return w.log.String() }

func (w *world) box(name string) *fakeBox {
	return w.boxes[slices.IndexFunc(w.boxes, func(b *fakeBox) bool { return b.name == name })]
}

// The packer is one for the process. Made in a bubble, it would belong to that one.
func init() {
	raw := make([]byte, bodyCompressMin)
	_, _ = io.ReadAll(pieces.NewParcel(pieces.Cut(raw), raw))
}

func pinnedTo(want string) *tls.Config {
	return &tls.Config{InsecureSkipVerify: true, VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
		if sum := sha256.Sum256(raw[0]); hex.EncodeToString(sum[:]) != want {
			return errors.New("another certificate")
		}
		return nil
	}}
}

func certificate() (tls.Certificate, string) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	raw, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1)}, &x509.Certificate{SerialNumber: big.NewInt(1)}, key.Public(), key)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(raw)
	return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key}, hex.EncodeToString(sum[:])
}

func (w *world) newBox(name string) *fakeBox {
	b := &fakeBox{w: w, name: name, packs: PackedPieces}
	if name == "here" {
		b.Box = &Box{Name: ThisMachine, Pin: strings.Repeat("e", 64), Here: http.HandlerFunc(b.serve)}
		return b
	}
	var pin string
	var err error
	b.cert, pin = certificate()
	b.at = At{Name: name, Address: "https://" + name + ".example.com:443", Pin: pin, Token: "tok"}
	if b.Box, err = NewBox(b.at, pinnedTo); err != nil {
		w.Fatal(err)
	}
	l := newMemListener()
	b.turnsOf.Store(NewNumbers())
	b.srv = &http.Server{Handler: http.HandlerFunc(b.serve), ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0)}
	go b.srv.Serve(tls.NewListener(l, &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &b.cert, nil }}))
	b.dialTCP = func(ctx context.Context, _, address string) (net.Conn, error) {
		b.mu.Lock()
		way := b.way
		b.dials++
		b.mu.Unlock()
		switch way {
		case nil, errTakes, errBreaks:
		case errSilent:
			<-ctx.Done()
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
		default:
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", way)}
		}
		near, far := newMemConn()
		b.mu.Lock()
		b.lines = append(b.lines, near)
		b.mu.Unlock()
		switch way {
		case nil:
			return near, l.take(ctx, far)
		case errBreaks:
			near.lose(syscall.ECONNRESET)
		case errTakes:
			near.lose(nil)
		}
		return near, nil
	}
	return b
}

func (b *fakeBox) serve(rw http.ResponseWriter, r *http.Request) {
	if b.broken.Load() {
		http.Error(rw, "bad gateway", http.StatusBadGateway)
		return
	}
	if r.URL.Path == "/_subrouter/ready" {
		rw.Header().Set(PackedHeader, b.packs)
		if turns := b.turnsOf.Load(); turns != nil {
			rw.Header().Set(WorkerHeader, turns.Worker())
			if question := r.Header.Get(HasHeader); question != "" {
				if b.deaf.Add(-1) >= 0 {
					<-r.Context().Done()
					return
				}
				b.mu.Lock()
				b.asked++
				b.mu.Unlock()
				said := turns.Has(question)
				if b.mute.Load() {
					<-r.Context().Done()
					return
				}
				rw.Header().Set(HasHeader, said)
			}
		}
		time.Sleep(time.Duration(b.slowly.Load()))
		return
	}
	if turns, number := b.turnsOf.Load(), r.Header.Get(NumberHeader); turns != nil && b.Here == nil {
		rw.Header().Set(WorkerHeader, turns.Worker())
		if number != "" && !turns.Come(number) {
			rw.Header().Set(AgainHeader, "taken_back") // as the daemon does (proxy.TestABoxKnowsATurnByItsNumber)
			http.Error(rw, "its front was told that it had not come", http.StatusServiceUnavailable)
			b.mu.Lock()
			b.late++
			b.mu.Unlock()
			return
		}
		r = r.WithContext(r.Context()) // net/http looks at the first one's body itself
		r.Body = &arriving{ReadCloser: r.Body, part: func() { turns.Part(number) }, whole: func() error {
			if number != "" && !turns.Begin(number) {
				return errors.New("its front was told that it had not come")
			}
			b.mu.Lock()
			b.ran++
			b.mu.Unlock()
			return nil
		}}
		defer turns.End(number)
	}
	b.mu.Lock()
	reply := b.reply
	n := len(b.seen)
	b.seen = append(b.seen, seen{time.Since(began), r.Header.Clone(), -1})
	b.mu.Unlock()
	if carried := CarriedFrom(r.Context()); carried != nil && carried.Others { // as the daemon ranks the boxes
		for _, name := range b.w.order {
			if other := b.w.box(name); slices.Contains(carried.Reaches, other.Pin) && !other.full.Load() {
				sendTo(other.Pin, ReasonPlaced)(rw, r)
				return
			}
		}
		refuses(ReasonNoOtherBox)(rw, r)
		return
	}
	if reply != nil {
		reply(rw, r)
		return
	}
	if likes, _ := b.w.likes.Load(r.Header.Get("X-Subrouter-Session")); likes != nil && likes != "" && likes != b.name {
		if pin := b.w.box(likes.(string)).Pin; slices.Contains(reaches(r), pin) {
			sendTo(pin, ReasonPlaced)(rw, r)
			return
		}
	}
	size, err := io.Copy(io.Discard, r.Body)
	if err != nil {
		return
	}
	b.mu.Lock()
	b.seen[n].size = int(size)
	b.mu.Unlock()
	_, _ = io.WriteString(rw, b.name)
}

// arriving is a turn's body as a box reads it: whole first, and then it runs.
type arriving struct {
	io.ReadCloser
	part  func()
	whole func() error
	err   error
}

func (a *arriving) Read(p []byte) (int, error) {
	if a.err != nil {
		return 0, a.err
	}
	a.part()
	n, err := a.ReadCloser.Read(p)
	a.part()
	if err == io.EOF {
		if a.err = a.whole(); a.err == nil {
			a.err = io.EOF
		}
		return n, a.err
	}
	return n, err
}

// reaches is the boxes that a turn can be sent on to, as its box is told.
func reaches(r *http.Request) []string {
	if carried := CarriedFrom(r.Context()); carried != nil {
		return carried.Reaches
	}
	return strings.Split(r.Header.Get(ReachesHeader), ",")
}

func (b *fakeBox) turns() int { b.mu.Lock(); defer b.mu.Unlock(); return len(b.seen) }

// latest is the head of the latest turn that came to the box.
func (b *fakeBox) latest() http.Header {
	b.w.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.seen) == 0 {
		b.w.Fatal("no turn came to ", b.name)
	}
	return b.seen[len(b.seen)-1].head
}

func (b *fakeBox) dialed() int { b.mu.Lock(); defer b.mu.Unlock(); return b.dials }

func (b *fakeBox) says(reply http.HandlerFunc) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reply = reply
	b.full.Store(false)
}

// fills has a box refuse new chats, and the daemon here know of it.
func (b *fakeBox) fills() {
	b.says(refuses(ReasonExhausted))
	b.full.Store(true)
}

// meets is what new connections to the box meet from now on. The open ones stay.
func (b *fakeBox) meets(way error) { b.mu.Lock(); defer b.mu.Unlock(); b.way = way }

// cut ends the open connections with err, or for nil leaves them dead: nothing
// passes, and this machine's system notices after a minute.
func (b *fakeBox) cut(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, line := range b.lines {
		line.lose(err)
	}
	b.lines = nil
}

// stall holds up what is under way on the open connections until goOn is called.
func (b *fakeBox) stall() (goOn func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	lines := b.lines
	b.lines = nil
	for _, line := range lines {
		line.w.change(func() { line.w.stalled = true })
	}
	return func() {
		for _, line := range lines {
			line.w.change(func() { line.w.stalled = false })
		}
	}
}

func (b *fakeBox) lates() int { b.mu.Lock(); defer b.mu.Unlock(); return b.late }

func (b *fakeBox) runs() int { b.mu.Lock(); defer b.mu.Unlock(); return b.ran }

func (b *fakeBox) questions() int { b.mu.Lock(); defer b.mu.Unlock(); return b.asked }

// away is a box that is not there, as new connections meet it. back undoes it.
func (b *fakeBox) away(way error) {
	b.meets(way)
	if way == errSilent || way == errTakes {
		b.cut(nil)
	} else {
		b.cut(syscall.ECONNRESET)
	}
}

func (b *fakeBox) back() { b.meets(nil) }

// answer is what a client got.
type answer struct {
	code int
	text string
	took time.Duration
	head http.Header
}

func (a answer) String() string { return fmt.Sprintf("%d %q after %v", a.code, a.text, a.took) }

func (w *world) request(ctx context.Context, session string, headers ...string) *http.Request {
	r, _ := http.NewRequestWithContext(ctx, "POST", "http://front/v1/messages", strings.NewReader(`{"model":"m"}`))
	r.Header.Set("X-Subrouter-Session", session)
	r.Header.Set("X-Subrouter-Agent", "claude")
	for i := 0; i < len(headers); i += 2 {
		switch headers[i] {
		case "path":
			r.URL.Path = headers[i+1]
			continue
		case "body":
			r.Body, r.ContentLength = io.NopCloser(strings.NewReader(headers[i+1])), int64(len(headers[i+1]))
			continue
		}
		r.Header.Set(headers[i], headers[i+1])
	}
	return r
}

func (w *world) ask(session string, headers ...string) answer {
	w.Helper()
	// A test that asks until it gets what it wants would do so for ever when it is
	// refused at once, since no time passes.
	if w.asks.Add(1) > 5000 {
		w.Fatal("this world is asked without end")
	}
	at := time.Now()
	response, err := w.client.Do(w.request(w.Context(), session, headers...))
	if err != nil {
		w.Fatal(err)
	}
	defer response.Body.Close()
	text, _ := io.ReadAll(response.Body)
	return answer{response.StatusCode, strings.TrimSpace(string(text)), time.Since(at), response.Header}
}

// sends has a client send a turn and go on. Its answer comes on the channel.
func (w *world) sends(session string, headers ...string) <-chan answer {
	got := make(chan answer, 1)
	go func() { got <- w.ask(session, headers...) }()
	synctest.Wait()
	return got
}

// Bodies of a chat that asks for the cache of five minutes, and of one that asks for
// both, whose text looks like a mark.
const (
	short = `{"model":"m","system":[{"type":"text","text":"x","cache_control": {"type":"ephemeral"}}]}`
	mixed = `{"model":"m","system":[{"text":"x","cache_control":{"type":"ephemeral", "ttl": "1h"}}],"messages":[{"cache_control":{"type":"ephemeral"}}]}`
	// The messages stand first in the JSON of some clients.
	mixedToo = `{"model":"m","messages":[{"cache_control":{"type":"ephemeral"}}],"system":[{"text":"x","cache_control":{"type":"ephemeral","ttl":"1h"}}]}`
	quoted   = `{"model":"m","cache_control":{"type":"ephemeral","ttl":"5m"},"messages":[{"content":"\"cache_control\":{\"ttl\":\"1h\"}"}]}`
)

// livesOn gives a chat a home by a turn that is answered there.
func (w *world) livesOn(session, box string) {
	w.Helper()
	w.likes.Store(session, box)
	if got := w.ask(session); got.text != box {
		w.Fatalf("the chat %s was to start on %s: %v", session, box, got)
	}
}

// home is where the front has the chat now.
func (w *world) home(session string) string {
	return w.f.lives(session)
}

// wants fails the test unless box answered, after low to high.
func (w *world) wants(what string, got answer, box string, low, high time.Duration) {
	w.Helper()
	if got.code != 200 || got.text != box || got.took < low || got.took > high {
		w.Errorf("%s: %v, want %q after %v to %v", what, got, box, low, high)
	}
}

func again(why string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(AgainHeader, why)
		http.Error(w, "not now: "+why, http.StatusBadGateway)
	}
}

func refuses(reason string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ReasonHeader, reason)
		http.Error(w, "refused: "+reason, http.StatusServiceUnavailable)
	}
}

func unauthorized(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unauthorized", 401) }

func sendTo(pin, reason string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(GoToHeader, pin)
		w.Header().Set(ReasonHeader, reason)
		http.Error(w, "elsewhere", http.StatusMisdirectedRequest)
	}
}

// The network. A connection is two pipes that hold what is not read yet.

type memListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newMemListener() *memListener {
	return &memListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *memListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *memListener) take(ctx context.Context, far net.Conn) error {
	select {
	case l.conns <- far:
		return nil
	case <-l.done:
		return syscall.ECONNREFUSED
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *memListener) dial(ctx context.Context) (net.Conn, error) {
	near, far := newMemConn()
	return near, l.take(ctx, far)
}

type memPipe struct {
	mu          sync.Mutex
	moved       *sync.Cond
	held        []byte
	ended, dead bool // by its writer, by the network
	closed      bool // by its reader
	stalled     bool // what is on it comes later
	err         error
	readBy      time.Time
	timer       *time.Timer
}

func newMemPipe() *memPipe { p := &memPipe{}; p.moved = sync.NewCond(&p.mu); return p }

func (p *memPipe) change(do func()) { p.mu.Lock(); do(); p.moved.Broadcast(); p.mu.Unlock() }

func (p *memPipe) read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		switch {
		case !p.readBy.IsZero() && !time.Now().Before(p.readBy):
			return 0, os.ErrDeadlineExceeded
		case p.closed:
			return 0, net.ErrClosed
		case p.err != nil:
			return 0, p.err
		case p.stalled:
		case len(p.held) > 0 && !p.dead:
			n := copy(b, p.held)
			p.held = p.held[n:]
			return n, nil
		case p.ended && !p.dead:
			return 0, io.EOF
		}
		p.moved.Wait()
	}
}

func (p *memPipe) write(b []byte) (n int, err error) {
	p.change(func() {
		switch {
		case p.err != nil:
			err = p.err
		case p.ended, p.closed:
			err = syscall.EPIPE
		default:
			p.held, n = append(p.held, b...), len(b)
		}
	})
	return n, err
}

type memConn struct{ r, w *memPipe }

func newMemConn() (near, far *memConn) {
	a, b := newMemPipe(), newMemPipe()
	return &memConn{a, b}, &memConn{b, a}
}

func (c *memConn) Read(b []byte) (int, error)  { return c.r.read(b) }
func (c *memConn) Write(b []byte) (int, error) { return c.w.write(b) }
func (c *memConn) Close() error {
	c.w.change(func() { c.w.ended = true })
	c.r.change(func() { c.r.closed = true })
	return nil
}
func (c *memConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *memConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *memConn) SetDeadline(t time.Time) error    { return c.SetReadDeadline(t) }
func (c *memConn) SetWriteDeadline(time.Time) error { return nil }
func (c *memConn) SetReadDeadline(t time.Time) error {
	c.r.change(func() {
		if c.r.timer != nil {
			c.r.timer.Stop()
		}
		if c.r.readBy = t; !t.IsZero() {
			c.r.timer = time.AfterFunc(max(0, time.Until(t)), func() { c.r.change(func() {}) })
		}
	})
	return nil
}

// lose ends the connection with err at both ends. For nil it goes dead: what is
// sent on it is lost, and after silentAfter the system gives it up, as it does
// with what giveUpAfter and the keep-alives set.
func (c *memConn) lose(err error) {
	for _, p := range []*memPipe{c.r, c.w} {
		p.change(func() {
			if p.dead = true; p.err == nil {
				p.err = err
			}
		})
	}
	if err == nil {
		time.AfterFunc(silentAfter, func() {
			c.lose(&net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ETIMEDOUT)})
		})
	}
}

// upgrade opens a WebSocket at the front's door by hand.
func (w *world) upgrade(session string) (*http.Response, net.Conn, *bufio.Reader) {
	w.Helper()
	conn, err := w.door.dial(w.Context())
	if err != nil {
		w.Fatal(err)
	}
	fmt.Fprintf(conn, "GET /v1/responses HTTP/1.1\r\nHost: x\r\nX-Subrouter-Session: %s\r\nX-Subrouter-Agent: claude\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==\r\n\r\n", session)
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		w.Fatal(err)
	}
	return response, conn, reader
}

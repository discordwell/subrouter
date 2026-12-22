package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeBox answers each turn with its name, unless reply does it.
type fakeBox struct {
	*Box
	srv   *httptest.Server
	mu    sync.Mutex
	seen  []*http.Request
	reply http.HandlerFunc
}

func pinnedTo(want string) *tls.Config {
	return &tls.Config{InsecureSkipVerify: true, VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
		if sum := sha256.Sum256(raw[0]); hex.EncodeToString(sum[:]) != want {
			return errors.New("another certificate")
		}
		return nil
	}}
}

func newFakeBox(t *testing.T, name string) *fakeBox {
	b := &fakeBox{}
	b.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_subrouter/ready" {
			w.Header().Set(PackedHeader, PackedZstd)
			return
		}
		b.mu.Lock()
		reply := b.reply
		b.mu.Unlock()
		if reply == nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		b.mu.Lock()
		b.seen = append(b.seen, r)
		b.mu.Unlock()
		if reply != nil {
			reply(w, r)
			return
		}
		_, _ = io.WriteString(w, name)
	}))
	b.srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0)
	b.srv.StartTLS()
	t.Cleanup(b.srv.Close)
	sum := sha256.Sum256(b.srv.Certificate().Raw)
	var err error
	// Every httptest server shows the same certificate, so the name goes into the pin that the others know.
	if b.Box, err = NewBox(At{Name: name, Address: b.srv.URL, Pin: hex.EncodeToString(sum[:]), Token: "tok"}, pinnedTo); err != nil {
		t.Fatal(err)
	}
	b.Pin = "pin-of-" + name
	return b
}

func (b *fakeBox) turns() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.seen)
}

func (b *fakeBox) say(reply http.HandlerFunc) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reply = reply
}

// lost makes the box silent for so long already, up to the last knock.
func (b *Box) lost(since, last time.Duration) {
	now := time.Now().Round(0)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.since, b.last, b.back = now.Add(-since), now.Add(-last), make(chan struct{})
	b.word.Store(0)
}

func again(why string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(AgainHeader, why)
		http.Error(w, "not now", http.StatusBadGateway)
	}
}

func refuses(reason string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ReasonHeader, reason)
		http.Error(w, "refused: "+reason, http.StatusServiceUnavailable)
	}
}

func sendTo(pin, reason string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(GoToHeader, pin)
		w.Header().Set(ReasonHeader, reason)
		http.Error(w, "elsewhere", http.StatusMisdirectedRequest)
	}
}

func says(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, text) }
}

func hereDaemon(serve http.HandlerFunc) *Box {
	return &Box{Name: "here", Pin: "pin-of-here", Here: serve}
}

func newFront(t *testing.T, boxes ...*Box) (*Front, string) {
	f := NewFront(func() []*Box { return boxes }, slog.New(slog.DiscardHandler))
	ctx, stop := context.WithCancel(context.Background())
	srv := httptest.NewServer(f)
	t.Cleanup(func() { stop(); srv.Close() })
	go f.Run(ctx)
	return f, srv.URL
}

var ofS = placeKey{agent: "claude", session: "s"}

func ask(t *testing.T, at, session string, headers ...string) (status int, answer string) {
	t.Helper()
	path := "/v1/messages"
	r, _ := http.NewRequest("POST", at+path, strings.NewReader(`{"model":"m"}`))
	r.Header.Set("X-Subrouter-Session", session)
	r.Header.Set("X-Subrouter-Agent", "claude")
	for i := 0; i < len(headers); i += 2 {
		if headers[i] == "path" {
			r.URL.Path = headers[i+1]
			continue
		}
		r.Header.Set(headers[i], headers[i+1])
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	got, _ := io.ReadAll(response.Body)
	return response.StatusCode, strings.TrimSpace(string(got))
}

func (f *Front) at(key placeKey) string {
	at, _ := f.places.find(key)
	return at.box
}

func TestTheDaemonHereSendsATurnToItsBox(t *testing.T) {
	b := newFakeBox(t, "b")
	var asked atomic.Int64
	here := hereDaemon(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if carried := CarriedFrom(r.Context()); carried == nil || len(carried.Reaches) != 1 || carried.Reaches[0] != b.Pin {
			t.Error("the daemon is not told which boxes can be reached:", carried)
		}
		sendTo(b.Pin, ReasonPlaced)(w, r)
	})
	_, at := newFront(t, here, b.Box)
	for range 3 {
		if code, got := ask(t, at, "s"); code != 200 || got != "b" {
			t.Fatal(code, got)
		}
	}
	if asked.Load() != 1 || b.turns() != 3 {
		t.Fatalf("asked here %d times, served by b %d", asked.Load(), b.turns())
	}
}

// Where a chat goes whose box, a, is silent. b is another box, and here this
// machine's own daemon.
func TestWhereAChatGoesWhenItsBoxIsSilent(t *testing.T) {
	const m = time.Minute
	for _, c := range []struct {
		name         string
		a            [2]time.Duration // silent since, and last looked for in vain
		online       [2]time.Duration // this machine opened new connections since, and last
		b            func(b *fakeBox)
		staysPut     bool
		want         string // "" for a turn that waits
		servedByHere bool
	}{
		{name: "silent for 20 minutes", a: [2]time.Duration{20 * m, 0}, online: [2]time.Duration{30 * m, 0}, want: "b"},
		{name: "silent for 10 minutes", a: [2]time.Duration{10 * m, 0}, online: [2]time.Duration{30 * m, 0}},
		{name: "the lid was closed after one failure", a: [2]time.Duration{20 * m, 20 * m}, online: [2]time.Duration{30 * m, 0}},
		{name: "this machine was awake and offline until a minute ago", a: [2]time.Duration{20 * m, 0}, online: [2]time.Duration{m, 0}},
		{name: "this machine is offline still", a: [2]time.Duration{20 * m, 0}, online: [2]time.Duration{60 * m, 19 * m}},
		{name: "this machine was never seen online", a: [2]time.Duration{20 * m, 0}},
		{name: "moving is not allowed yet", a: [2]time.Duration{20 * m, 0}, online: [2]time.Duration{30 * m, 0}, staysPut: true},
		{name: "the other box did not answer once", a: [2]time.Duration{20 * m, 0}, online: [2]time.Duration{30 * m, 0}, b: func(b *fakeBox) { b.lost(5*time.Second, 0) }},
		{name: "the other box reaches no provider", a: [2]time.Duration{20 * m, 0}, online: [2]time.Duration{30 * m, 0}, b: func(b *fakeBox) { b.say(again("dns")) }},
		{name: "the other box has no room", a: [2]time.Duration{20 * m, 0}, online: [2]time.Duration{30 * m, 0}, b: func(b *fakeBox) { b.say(refuses(ReasonExhausted)) }, want: "here"},
		{name: "the other box is gone too", a: [2]time.Duration{20 * m, 0}, online: [2]time.Duration{30 * m, 0}, b: func(b *fakeBox) { b.lost(16*m, 0) }, want: "here"},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, b := newFakeBox(t, "a"), newFakeBox(t, "b")
			boxes := []*Box{hereDaemon(says("here")), a.Box, b.Box}
			// Nobody knocks here: the test says what was found.
			f := NewFront(func() []*Box { return boxes }, slog.New(slog.DiscardHandler))
			f.Moves, f.Wait = !c.staysPut, 300*time.Millisecond
			srv := httptest.NewServer(f)
			defer srv.Close()
			f.places.set(ofS, "a", "", false)
			a.lost(c.a[0], c.a[1])
			if c.online[0] > 0 {
				now := time.Now().Round(0)
				f.online.since, f.online.last = now.Add(-c.online[0]), now.Add(-c.online[1])
			}
			if c.b != nil {
				c.b(b)
			}
			code, got := ask(t, srv.URL, "s")
			if c.want == "" {
				if code == 200 || f.at(ofS) != "a" {
					t.Errorf("%d %q, and it lives on %s; it was to wait for a", code, got, f.at(ofS))
				}
				return
			}
			if got != c.want || f.at(ofS) != c.want {
				t.Errorf("answered by %q and lives on %s, want %s", got, f.at(ofS), c.want)
			}
		})
	}
}

// A laptop that knows one box has nothing else but the provider to tell its own
// outage from the box's.
func TestAMachineWithOneBoxLooksElsewhere(t *testing.T) {
	for _, online := range []bool{true, false} {
		a := newFakeBox(t, "a")
		f := NewFront(func() []*Box { return []*Box{a.Box} }, slog.New(slog.DiscardHandler))
		var looked int
		f.Elsewhere = func(context.Context) error {
			looked++
			if online {
				return nil
			}
			return errors.New("connection refused")
		}
		f.round(t.Context(), []*Box{a.Box}, true)
		if looked != 0 {
			t.Fatal("it looked elsewhere while its box answered")
		}
		a.srv.Close()
		time.Sleep(200 * time.Millisecond) // a dial that lost its race to an open connection has ended too
		a.failed(time.Now(), errors.New("no answer"))
		a.connected.Store(0)
		f.round(t.Context(), []*Box{a.Box}, false)
		f.round(t.Context(), []*Box{a.Box}, false)
		if want := map[bool]int{true: 1, false: 2}[online]; looked != want {
			t.Errorf("online %v: looked elsewhere %d times in two rounds, want %d", online, looked, want)
		}
		if got := time.Since(f.provenOnline().last) < time.Minute; got != online {
			t.Errorf("online %v: taken for %v", online, got)
		}
	}
}

func TestOnlyASilenceOfTheBoxCounts(t *testing.T) {
	b := newFakeBox(t, "b")
	for _, own := range []error{syscall.ENETUNREACH, syscall.EADDRNOTAVAIL, errLeftTailnet} {
		b.failed(time.Now(), fmt.Errorf("dial: %w", own))
		if since, _ := b.silence(); !since.IsZero() || !b.failing() {
			t.Errorf("%v: silent since %v, and to be waited for: %v", own, since, b.failing())
		}
	}
	b.failed(time.Now(), syscall.ECONNREFUSED)
	if since, _ := b.silence(); since.IsZero() || since != since.Round(0) {
		t.Error("a refused connection does not count, or not on the wall clock:", since)
	}
	b.lost(20*time.Minute, 20*time.Minute) // and then this machine slept
	b.failed(time.Now(), syscall.ECONNREFUSED)
	if since, _ := b.silence(); time.Since(since) > time.Minute {
		t.Error("the time that this machine slept counts:", since)
	}
	began := time.Now()
	b.answered()
	b.failed(began, syscall.ECONNREFUSED)
	if b.failing() {
		t.Error("a try from before its last answer counts against it")
	}
}

func TestAWarmChatWaitsForItsBox(t *testing.T) {
	a, b := newFakeBox(t, "a"), newFakeBox(t, "b")
	f, at := newFront(t, a.Box, b.Box)
	f.Moves, f.Patience = true, 0 // it may leave a silent box at once, and this one is not silent
	f.places.set(ofS, "a", "", false)
	for name, busy := range map[string]http.HandlerFunc{"its box reloads": refuses(ReasonDraining), "its box reaches no provider": again("dns")} {
		a.say(busy)
		time.AfterFunc(200*time.Millisecond, func() { a.say(nil) })
		if code, got := ask(t, at, "s"); code != 200 || got != "a" {
			t.Errorf("%s: %d %s", name, code, got)
		}
	}
}

// An answer that streams for an hour keeps its chat warm to its end, but does
// not call back one that has moved meanwhile.
func TestAChatIsWarmFromTheEndOfItsAnswer(t *testing.T) {
	for _, moved := range []bool{false, true} {
		a := newFakeBox(t, "a")
		f, at := newFront(t, a.Box)
		a.say(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "it begins")
			_ = http.NewResponseController(w).Flush()
			time.Sleep(50 * time.Millisecond)
			f.places.mu.Lock()
			f.places.at[ofS] = place{box: map[bool]string{false: "a", true: "b"}[moved], used: time.Now().Add(-2 * time.Hour)}
			f.places.mu.Unlock()
		})
		ask(t, at, "s")
		if got, _ := f.places.find(ofS); got.warm() == moved || moved != (got.box == "b") {
			t.Errorf("moved meanwhile %v: it lives on %s, warm %v", moved, got.box, got.warm())
		}
	}
}

func TestAWaitingTurnGoesOnWhenItsBoxAnswersAKnock(t *testing.T) {
	a := newFakeBox(t, "a")
	f, at := newFront(t, hereDaemon(says("here")), a.Box)
	f.places.set(ofS, "a", "", false)
	a.lost(time.Hour, 0)
	f.places.at[ofS] = place{box: "a", used: time.Now().Round(0)}
	began := time.Now()
	if code, got := ask(t, at, "s"); code != 200 || got != "a" || time.Since(began) > 3*time.Second {
		t.Fatal(code, got, time.Since(began))
	}
	if f.Room.Waiting() != 0 {
		t.Error("it still counts as waiting")
	}
}

// The whole way, with a real box that goes away: the knocks find it, a new
// connection to the other box shows that this machine is online, and the chat
// moves once and for good.
func TestAChatLeavesABoxThatIsGone(t *testing.T) {
	a, b := newFakeBox(t, "a"), newFakeBox(t, "b")
	f, at := newFront(t, a.Box, b.Box)
	f.Moves, f.Patience = true, 2*time.Second
	f.places.set(ofS, "a", "", false)
	ask(t, at, "s")
	a.srv.CloseClientConnections()
	a.srv.Close()
	began := time.Now()
	if code, got := ask(t, at, "s"); code != 200 || got != "b" || time.Since(began) < f.Patience || time.Since(began) > 25*time.Second {
		t.Fatal(code, got, time.Since(began))
	}
	if code, got := ask(t, at, "s"); code != 200 || got != "b" {
		t.Error("it does not stay where it went:", code, got)
	}
}

func TestANewChatGoesOnAtOnce(t *testing.T) {
	for name, here := range map[string]http.HandlerFunc{
		"the provider cannot be reached from here": again("dns"),
		"no account here has room":                 refuses(ReasonExhausted),
	} {
		b := newFakeBox(t, "b")
		f, at := newFront(t, hereDaemon(here), b.Box)
		began := time.Now()
		if code, got := ask(t, at, "s"); code != 200 || got != "b" || time.Since(began) > time.Second || f.at(ofS) != "b" {
			t.Errorf("%s: %d %q after %v, lives on %s", name, code, got, time.Since(began), f.at(ofS))
		}
	}
}

func TestTheLastRefusalIsTheAnswer(t *testing.T) {
	a, b := newFakeBox(t, "a"), newFakeBox(t, "b")
	f, at := newFront(t, hereDaemon(refuses(ReasonExhausted)), a.Box, b.Box)
	a.say(refuses(ReasonExhausted))
	b.say(refuses(ReasonLoginRefused))
	if code, got := ask(t, at, "s"); code != 503 || got != "refused: "+ReasonLoginRefused {
		t.Error("a new chat:", code, got)
	}
	f.places.set(ofS, "a", "", false)
	if code, got := ask(t, at, "s"); code != 503 || !strings.HasPrefix(got, "refused") || a.turns() != 2 || b.turns() != 2 {
		t.Error("one whose box has no room any more:", code, got, a.turns(), b.turns())
	}
	b.say(nil)
	if code, got := ask(t, at, "s"); code != 200 || got != "b" || f.at(ofS) != "b" {
		t.Error("another box has room:", code, got)
	}
}

// One box was gone, and the others have no room. If it is back it takes the
// turn, and else the refusal is not held up.
func TestARefusedTurnLooksOnceMoreForABoxThatWasGone(t *testing.T) {
	for _, back := range []bool{true, false} {
		a, b := newFakeBox(t, "a"), newFakeBox(t, "b")
		boxes := []*Box{a.Box, b.Box}
		f := NewFront(func() []*Box { return boxes }, slog.New(slog.DiscardHandler)) // nobody knocks
		srv := httptest.NewServer(f)
		defer srv.Close()
		if a.say(refuses(ReasonExhausted)); !back {
			b.srv.Close()
		}
		b.lost(20*time.Minute, 0)
		now := time.Now().Round(0)
		f.online = stretch{now.Add(-time.Hour), now}
		want := map[bool]string{true: "b", false: "refused: " + ReasonExhausted}[back]
		began := time.Now()
		if _, got := ask(t, srv.URL, "s"); got != want || time.Since(began) > 2*lookLast {
			t.Errorf("back %v: %q after %v, want %q", back, got, time.Since(began), want)
		}
	}
}

func TestABoxThatMayRunATurnIsNotSentItAgain(t *testing.T) {
	a, b := newFakeBox(t, "a"), newFakeBox(t, "b")
	f, at := newFront(t, a.Box, b.Box)
	f.places.set(ofS, "a", "", false)
	a.say(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		conn, _, _ := http.NewResponseController(w).Hijack()
		_, _ = conn.Write([]byte("HT")) // it had begun to answer
		_ = conn.Close()
	})
	if code, got := ask(t, at, "s"); code != 502 || a.turns() != 1 || b.turns() != 0 || !strings.Contains(got, "the box failed during this turn") {
		t.Fatal(code, got, a.turns(), b.turns())
	}
}

func TestAnIdleConnectionTheBoxClosedCostsNothing(t *testing.T) {
	a := newFakeBox(t, "a")
	f, at := newFront(t, a.Box)
	var said strings.Builder
	f.logger = slog.New(slog.NewTextHandler(&said, nil))
	for range 20 {
		ask(t, at, "s")
		a.srv.CloseClientConnections()
		if code, got := ask(t, at, "s"); code != 200 {
			t.Fatalf("%d %s\n%s", code, got, said.String())
		}
	}
}

// The box took the turn over an open connection and worked on it when that broke.
func TestATurnThatABoxWorkedOnIsNotRunTwice(t *testing.T) {
	a := newFakeBox(t, "a")
	_, at := newFront(t, a.Box)
	ask(t, at, "s")
	a.say(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(crossing + 100*time.Millisecond)
		conn, _, _ := http.NewResponseController(w).Hijack()
		_ = conn.Close()
	})
	if code, _ := ask(t, at, "s"); code != 502 || a.turns() != 2 {
		t.Fatalf("%d after %d turns at the box, want 502 after 2", code, a.turns())
	}
}

// Only the kernel of a box that is gone confirms nothing. One that is slow is
// waited for, however long it takes, so nothing here counts the time to an
// answer.
func TestABoxWhoseMachineConfirmsNothingIsGivenUp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("macOS ends a connection that nobody confirms, and not one whose other end takes nothing")
	}
	defer func(before time.Duration) { silentAfter = before }(silentAfter)
	silentAfter = time.Second
	a := newFakeBox(t, "a")
	_, at := newFront(t, a.Box)
	stop := make(chan struct{})
	defer close(stop)
	a.say(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = r.Body.Read(make([]byte, 1))
		<-stop
	})
	body := make([]byte, 32<<20) // more than the line holds, also when it is packed
	_, _ = rand.Read(body)
	r, _ := http.NewRequest("POST", at+"/v1/messages", bytes.NewReader(body))
	began := time.Now()
	response, err := (&http.Client{Timeout: time.Minute}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 502 || time.Since(began) > 20*time.Second {
		t.Fatalf("%d after %v, want 502", response.StatusCode, time.Since(began))
	}
}

func upgrade(t *testing.T, at string) (*http.Response, net.Conn, *bufio.Reader) {
	conn, err := net.Dial("tcp", strings.TrimPrefix(at, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "GET /v1/responses HTTP/1.1\r\nHost: x\r\nX-Subrouter-Session: s\r\nX-Subrouter-Agent: claude\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==\r\n\r\n")
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	return response, conn, reader
}

func TestASocketGoesWhereItsChatIs(t *testing.T) {
	b := newFakeBox(t, "b")
	b.say(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, _ := http.NewResponseController(w).Hijack()
		defer conn.Close()
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		line, _ := buf.ReadString('\n')
		fmt.Fprintf(conn, "b got %s", line)
	})
	f, at := newFront(t, hereDaemon(sendTo(b.Pin, ReasonPlaced)), b.Box)
	response, conn, reader := upgrade(t, at)
	if response.StatusCode != 101 {
		t.Fatal(response.Status)
	}
	fmt.Fprintf(conn, "ping\n")
	f.places.mu.Lock()
	f.places.at[ofS] = place{box: "b", used: time.Now().Add(-2 * time.Hour)} // the socket has been open for so long
	f.places.mu.Unlock()
	if line, _ := reader.ReadString('\n'); line != "b got ping\n" {
		t.Fatal(line)
	}
	if at, _ := f.places.find(ofS); !at.warm() {
		t.Error("the chat went cold while its socket was in use")
	}
}

// What must have its failure at once: Codex goes over to HTTPS when a socket is
// refused, a request can ask not to be tried again, and another certificate is
// no outage.
func TestWhatNeverWaits(t *testing.T) {
	a := newFakeBox(t, "a")
	f, at := newFront(t, hereDaemon(says("here")), a.Box)
	f.places.set(ofS, "a", "", false)
	quick := func(name string, want int, get func() int) {
		t.Helper()
		began := time.Now()
		if got := get(); got != want || time.Since(began) > time.Second {
			t.Errorf("%s: %d after %v, want %d", name, got, time.Since(began), want)
		}
	}
	a.say(again("dns"))
	quick("a socket", 502, func() int { r, _, _ := upgrade(t, at); return r.StatusCode })
	quick("a request that says so", 502, func() int { code, _ := ask(t, at, "s", "X-Subrouter-No-Retry", "1"); return code })
	f.Room.Turns = 0
	quick("one more than there is room for", 502, func() int { code, _ := ask(t, at, "s"); return code })
	f.Room.Turns = DefaultRoom
	other, err := NewBox(At{Name: "a", Address: a.srv.URL, Pin: strings.Repeat("0", 64), Token: "tok"}, pinnedTo)
	if err != nil {
		t.Fatal(err)
	}
	f, at = newFront(t, hereDaemon(says("here")), other)
	f.places.set(ofS, "a", "", false)
	quick("another certificate at its box's address", 502, func() int { code, _ := ask(t, at, "s"); return code })
}

func TestALeavingProcessSendsItsWaitingTurnsOn(t *testing.T) {
	a := newFakeBox(t, "a")
	f, at := newFront(t, a.Box)
	leaving := make(chan struct{})
	f.Leaving = leaving
	a.say(again("dns"))
	time.AfterFunc(200*time.Millisecond, func() { close(leaving) })
	began := time.Now()
	if code, got := ask(t, at, "s"); code != 502 || !strings.Contains(got, "restarting") || time.Since(began) > time.Second {
		t.Fatal(code, got, time.Since(began))
	}
}

func TestADrainEndsAWait(t *testing.T) {
	a := newFakeBox(t, "a")
	f, at := newFront(t, a.Box)
	var draining atomic.Bool
	f.Draining = draining.Load
	a.say(again("dns"))
	time.AfterFunc(200*time.Millisecond, func() { draining.Store(true) })
	began := time.Now()
	if code, _ := ask(t, at, "s"); code != 502 || time.Since(began) > 5*time.Second {
		t.Fatal(code, time.Since(began))
	}
}

// A token count needs no cache, so it does not wait for the silent box of its
// chat, which does.
func TestATokenCountDoesNotWaitForItsChatsBox(t *testing.T) {
	a := newFakeBox(t, "a")
	boxes := []*Box{hereDaemon(says("here")), a.Box}
	f := NewFront(func() []*Box { return boxes }, slog.New(slog.DiscardHandler)) // nobody knocks
	srv := httptest.NewServer(f)
	defer srv.Close()
	f.Wait = 300 * time.Millisecond
	f.places.set(ofS, "a", "", false)
	a.srv.Close()
	for _, known := range []bool{false, true} { // that a is silent
		if code, got := ask(t, srv.URL, "s", "path", "/v1/messages/count_tokens"); code != 200 || got != "here" || f.at(ofS) != "a" {
			t.Errorf("known %v: %d %q, and the chat lives on %s", known, code, got, f.at(ofS))
		}
	}
	if code, _ := ask(t, srv.URL, "s"); code == 200 {
		t.Error("the chat itself did not wait")
	}
}

func TestOnlyATurnSetsAPlace(t *testing.T) {
	a, b := newFakeBox(t, "a"), newFakeBox(t, "b")
	here := hereDaemon(func(w http.ResponseWriter, r *http.Request) {
		if reaches := CarriedFrom(r.Context()).Reaches; slices.Contains(reaches, b.Pin) {
			sendTo(b.Pin, ReasonPlaced)(w, r)
		} else {
			refuses(ReasonExhausted)(w, r)
		}
	})
	f, at := newFront(t, here, a.Box, b.Box)
	f.places.set(ofS, "a", "", false)
	a.say(refuses(ReasonExhausted))
	fork := []string{"X-Claude-Code-Agent-Id", "f1", "X-Claude-Code-Agent-Type", "fork"}
	for name, headers := range map[string][]string{"a token count": {"path", "/v1/messages/count_tokens"}, "a fork": fork, "a title on a small model": {"X-Subrouter-Model", "claude-haiku-5"}, "analytics": {"path", "/backend-api/codex/analytics-events"}} {
		if _, got := ask(t, at, "s", headers...); got != "b" || f.at(ofS) != "a" {
			t.Errorf("%s was answered by %s, and now its chat lives on %s", name, got, f.at(ofS))
		}
	}
	ask(t, at, "s", "X-Claude-Code-Agent-Id", "7", "X-Claude-Code-Agent-Type", "general-purpose")
	if own := (placeKey{agent: "claude", session: "s", subagent: "7"}); f.at(own) != "b" || f.at(ofS) != "a" {
		t.Errorf("the subagent lives on %q and its session on %q, want b and a", f.at(own), f.at(ofS))
	}
	small := placeKey{agent: "claude", session: "small"}
	for _, box := range []*fakeBox{b, a} { // a chat that is all on the small model is free to move
		a.say(nil)
		if box == b {
			a.say(refuses(ReasonExhausted))
		} else {
			b.say(refuses(ReasonExhausted))
		}
		if ask(t, at, "small", "X-Subrouter-Model", "claude-haiku-5"); f.at(small) != box.Name {
			t.Errorf("a chat on Haiku lives on %q, want %s", f.at(small), box.Name)
		}
	}
	a.say(refuses(ReasonExhausted))
	b.say(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad request", 400) })
	if ask(t, at, "s"); f.at(ofS) != "a" {
		t.Error("a turn that failed moved the chat")
	}
}

func TestAPinIsServedWhereItsAccountIs(t *testing.T) {
	a, b := newFakeBox(t, "a"), newFakeBox(t, "b")
	f, at := newFront(t, hereDaemon(refuses(ReasonNotHeld)), a.Box, b.Box)
	a.say(refuses(ReasonNotHeld))
	pin := []string{"X-Subrouter-Account-ID", "x"}
	for range 2 {
		if code, got := ask(t, at, "s", pin...); code != 200 || got != "b" {
			t.Fatal(code, got)
		}
	}
	if a.turns() != 1 || f.at(ofS) != "" {
		t.Errorf("a was asked %d times, and the unpinned chat lives on %q", a.turns(), f.at(ofS))
	}
	b.say(refuses(ReasonExhausted))
	if code, got := ask(t, at, "s", pin...); code != 503 || got != "refused: "+ReasonExhausted {
		t.Error("its account is spent:", code, got)
	}
	b.say(refuses(ReasonNotHeld))
	if code, got := ask(t, at, "other", pin...); code != 503 || got != "refused: "+ReasonNotHeld {
		t.Error("nobody has it:", code, got)
	}
	b.srv.Close()
	b.failed(time.Now(), syscall.ECONNREFUSED)
	f.Wait = 100 * time.Millisecond
	if code, _ := ask(t, at, "third", pin...); code != 503 || f.at(placeKey{agent: "claude", session: "third"}) != "" {
		t.Error("a box that may have it cannot be asked:", code)
	}
}

func TestABoxThatRefusesThisMachineNeverSendsItsClientAway(t *testing.T) {
	a, b := newFakeBox(t, "a"), newFakeBox(t, "b")
	f, at := newFront(t, a.Box, b.Box)
	f.places.at = map[placeKey]place{ofS: {box: "a", used: time.Now().Add(-2 * time.Hour)}} // asked first, and nothing is lost
	a.say(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unauthorized", 401) })
	if code, got := ask(t, at, "s"); code != 200 || got != "b" {
		t.Error("the other box takes it:", code, got)
	}
	b.say(a.reply)
	f.Wait = 100 * time.Millisecond
	if code, _ := ask(t, at, "s"); code != 503 {
		t.Error("nobody does:", code)
	}
}

func TestATurnGoesOverTheTailnetWhileThisMachineIsOnIt(t *testing.T) {
	b := newFakeBox(t, "b")
	var dialed atomic.Int64
	near, _ := net.Listen("tcp", "127.0.0.1:0")
	defer near.Close()
	go func() {
		for {
			conn, err := near.Accept()
			if err != nil {
				return
			}
			dialed.Add(1)
			far, _ := net.Dial("tcp", b.base.Host)
			go func() { _, _ = io.Copy(far, conn); far.Close() }()
			go func() { _, _ = io.Copy(conn, far); conn.Close() }()
		}
	}()
	var on atomic.Bool
	b.near, b.onTailnet = near.Addr().String(), on.Load
	_, at := newFront(t, b.Box)
	b.transport.CloseIdleConnections()
	if ask(t, at, "s"); dialed.Load() != 0 {
		t.Error("it dialed the tailnet, and this machine is not on it")
	}
	on.Store(true)
	b.transport.CloseIdleConnections()
	if ask(t, at, "s"); dialed.Load() == 0 {
		t.Error("it did not take the tailnet")
	}
	on.Store(false)
	tunnel := dialed.Load()
	if code, got := ask(t, at, "s"); code != 200 || got != "b" || dialed.Load() != tunnel {
		t.Error("this machine left the tailnet:", code, got)
	}
}

func TestATurnsBodyIsGoneOnceItsAnswerStarts(t *testing.T) {
	_, at := newFront(t, hereDaemon(func(w http.ResponseWriter, r *http.Request) {
		if w.WriteHeader(200); turnFrom(r.Context()).body == nil {
			t.Error("no body")
		} else if _, err := turnFrom(r.Context()).body.Bytes(); err == nil {
			t.Error("the body is kept while the answer runs")
		}
	}))
	ask(t, at, "s")
}

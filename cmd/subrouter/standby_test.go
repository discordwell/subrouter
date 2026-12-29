//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	configfile "github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/storepath"
)

// These tests run a stand-in beside a supervisor, a real one with a real worker or one that says what the test has it say, on a socket
// path of their own, with boxes that are TLS servers. The stand-in's rules go by the test's clock, so a day passes when the test says
// so. It looks in real time, and a loaded machine is slow, so a wait for something takes up to standbyTestPatience.
const standbyTestPatience = 30 * time.Second

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

type standbyTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *standbyTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *standbyTestClock) advance(by time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(by)
}

type standbyTurn struct {
	Method, Path, Authorization, Agent, Session, Body string
	connection                                        int // 1 for the first that was made to the box
}

// standbyBox is a box with a certificate of its own. It answers a request that carries its stand-in token, and 401 to any other.
type standbyBox struct {
	name, token, pin, url string
	connections           atomic.Int32
	asked                 atomic.Int32
	together              int // it answers none before it has so many

	mu    sync.Mutex
	turns []standbyTurn
}

func startStandbyBox(t *testing.T, name string, adjust ...func(*standbyBox, *httptest.Server)) *standbyBox {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	box := &standbyBox{name: name, token: "srk_standin_" + name + "_" + hex.EncodeToString(sum[:8]), pin: hex.EncodeToString(sum[:])}
	server := httptest.NewUnstartedServer(http.HandlerFunc(box.serve))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			box.connections.Add(1)
		case http.StateClosed, http.StateHijacked:
			box.connections.Add(-1)
		}
	}
	made := 0
	server.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		made++
		return context.WithValue(ctx, box, made)
	}
	for _, change := range adjust {
		change(box, server)
	}
	server.StartTLS()
	// Close waits for the requests that are under way, and one that a failed test left at its gate would hold it for minutes.
	t.Cleanup(func() { server.CloseClientConnections(); server.Close() })
	box.url = server.URL
	return box
}

func (b *standbyBox) serve(w http.ResponseWriter, r *http.Request) {
	b.asked.Add(1)
	if r.Header.Get("Authorization") != "Bearer "+b.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodHead {
		return
	}
	body, _ := io.ReadAll(r.Body)
	connection, _ := r.Context().Value(b).(int)
	b.mu.Lock()
	b.turns = append(b.turns, standbyTurn{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Subrouter-Agent"), r.Header.Get("X-Subrouter-Session"), string(body), connection})
	b.mu.Unlock()
	w.Header().Set("X-Test-Box", b.name)
	gate := r.URL.Query().Get("gate")
	if gate != "" && r.URL.Path != "/slow" {
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
	}
	for wait := gate != "" || b.together > 0; wait; {
		_, err := os.Stat(gate)
		if wait = gate != "" && err != nil || len(b.seen()) < b.together; wait {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	_, _ = io.WriteString(w, "last\n")
}

func (b *standbyBox) seen() []standbyTurn {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.turns)
}

// standbyFixture is one Mac in a folder of its own: the daemon's state folder, the Claude socket and the supervisor's control socket.
type standbyFixture struct {
	stateDir, socket, control, daemonAddr string
	supervisor                            supervisorConfig
	clock                                 *standbyTestClock
	logs                                  *lockedLog
	boxes                                 []*standbyBox
}

func newStandbyFixture(t *testing.T, boxes ...*standbyBox) *standbyFixture {
	t.Helper()
	dir := claudeSocketTestDir(t)
	f := &standbyFixture{stateDir: filepath.Join(dir, "state"), socket: filepath.Join(dir, "claude.sock"), supervisor: testSupervisorConfig(t, dir),
		clock: &standbyTestClock{now: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)}, logs: &lockedLog{}, boxes: boxes}
	f.control, f.daemonAddr = f.supervisor.ControlSocket, f.supervisor.Addr
	f.writeConfig(t)
	for _, box := range boxes {
		putFile(t, filepath.Join(f.stateDir, "standby-tokens", box.name), box.token+"\n")
	}
	return f
}

// writeConfig writes the daemon's config.json, which has its boxes with a token that the stand-in never sends or shows.
func (f *standbyFixture) writeConfig(t *testing.T) {
	t.Helper()
	settings := configfile.Default()
	settings.Listen = f.daemonAddr
	for _, box := range f.boxes {
		settings.Boxes = append(settings.Boxes, configfile.Box{Name: box.name, Address: box.url, Token: configfile.Secret("srk_peerlink_" + box.name), Pin: box.pin})
	}
	if err := configfile.Write(f.stateDir, settings); err != nil {
		t.Fatal(err)
	}
}

func (f *standbyFixture) config() standbyConfig {
	return standbyConfig{
		StateDir: f.stateDir, Socket: f.socket, ControlSocket: f.control, Hold: standbyHold,
		StatusEvery: 20 * time.Millisecond, StatusEveryBusy: 20 * time.Millisecond, StatusTimeout: 10 * time.Second,
		LockPoll: 10 * time.Millisecond, OpenRetry: 50 * time.Millisecond, BoxReloadEvery: 20 * time.Millisecond,
		clock: f.clock.Now, logger: slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
}

// startStandby runs a stand-in in this process until the test ends or calls stop. One that ends itself does so as a process of its own.
func (f *standbyFixture) startStandby(t *testing.T) (stop func()) {
	t.Helper()
	config := f.config()
	config.exit = func(code int) { t.Errorf("the stand-in ended itself with exit code %d", code) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runStandby(ctx, config) }()
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the stand-in ended with %v", err)
			}
		case <-time.After(standbyTestPatience):
			t.Errorf("the stand-in did not stop\n%s", f.logs.String())
		}
	})
	t.Cleanup(stop)
	return stop
}

func (f *standbyFixture) startSupervisor(t *testing.T) (control *http.Client, end func()) {
	t.Helper()
	t.Setenv(claudeSocketEnv, f.socket)
	supervisor := startTestSupervisor(t, f.supervisor)
	control = unixHTTPClient(f.control)
	return control, func() {
		t.Helper()
		supervisor.signals <- syscall.SIGTERM
		if err := supervisor.waitExit(t, time.Minute, "after SIGTERM"); err != nil {
			t.Fatalf("the supervisor ended with %v", err)
		}
	}
}

// until waits for something to become so.
func (f *standbyFixture) until(t *testing.T, what string, so func() bool) {
	t.Helper()
	for deadline := time.Now().Add(standbyTestPatience); !so(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			view, _ := f.view()
			t.Fatalf("it never came to this: %s. The stand-in is %+v\n%s", what, view, f.logs.String())
		}
	}
}

// shows is whether a text has something that is nobody's business: a token, or what the daemon said to somebody's session.
func shows(raw []byte) bool {
	return bytes.Contains(raw, []byte("srk_")) || bytes.Contains(raw, []byte("test.signature"))
}

// view is what the stand-in's state file says, which only its own user may read.
func (f *standbyFixture) view() (view standbyView, err error) {
	path := filepath.Join(f.stateDir, standbyStateFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		return view, err
	}
	if info, statErr := os.Stat(path); statErr == nil && info.Mode().Perm() != 0o600 || shows(raw) {
		panic(fmt.Sprintf("the state file shows too much or is open to others:\n%s", raw))
	}
	return view, json.Unmarshal(raw, &view)
}

// becomes waits until the state file has the state, with the word for why, if there is one. Scripts read both words.
func (f *standbyFixture) becomes(t *testing.T, words string) (view standbyView) {
	t.Helper()
	f.until(t, words, func() bool {
		view, _ = f.view()
		return strings.TrimSpace(string(view.State)+" "+view.Reason) == words
	})
	return view
}

// health is what the stand-in says of itself at the path, by the words that scripts read.
func (f *standbyFixture) health() (view standbyView, err error) {
	client := unixClient(f.socket)
	defer client.CloseIdleConnections()
	response, err := client.Get("http://api.anthropic.com/_subrouter/health")
	if err != nil {
		return view, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	var health struct {
		OK           bool        `json:"ok"`
		ClaudeSocket string      `json:"claude_socket"`
		Standby      standbyView `json:"standby"`
	}
	if err = errors.Join(err, json.Unmarshal(raw, &health)); err == nil && (!health.OK || health.ClaudeSocket != "standby" || shows(raw)) {
		err = fmt.Errorf("the health is not the stand-in's, or shows too much: %s", raw)
	}
	return health.Standby, err
}

func (f *standbyFixture) parked(t *testing.T, n int64) {
	t.Helper()
	f.until(t, fmt.Sprintf("%d requests wait", n), func() bool { view, err := f.health(); return err == nil && view.Parked == n })
}

// pathAnswer is what one request through the socket path came back with, and who gave it: a box, the daemon's "worker" or "".
type pathAnswer struct {
	err    error
	status int
	body   string
	from   string
	close  bool // whether it said Connection: close
	header http.Header
}

func (a pathAnswer) String() string {
	return fmt.Sprintf("%d from %q (%v): %s", a.status, a.from, a.err, a.body)
}

// askThePath sends one request through the path on a connection of its own, as a Claude Code session does.
func askThePath(socket, method, path, body string, header map[string]string) pathAnswer {
	client := streamingUnixClient(socket)
	defer client.CloseIdleConnections()
	request, err := http.NewRequest(method, "http://api.anthropic.com"+path, strings.NewReader(body))
	if err != nil {
		return pathAnswer{err: err}
	}
	request.Header.Set("Authorization", "Bearer ssh-placeholder")
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		return pathAnswer{err: err}
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	from := response.Header.Get("X-Test-Box")
	if response.Header.Get("X-Fake-Worker-Pid") != "" {
		from = "worker"
	}
	return pathAnswer{err, response.StatusCode, string(answer), from, response.Close, response.Header}
}

const standbyChat = "11111111-2222-4333-8444-555555555555"

func (f *standbyFixture) turn(body string) pathAnswer {
	return askThePath(f.socket, http.MethodPost, "/v1/messages", body, map[string]string{"X-Claude-Code-Session-Id": standbyChat})
}

// inTurn sends a turn that may have to wait.
func (f *standbyFixture) inTurn(body string) <-chan pathAnswer {
	answered := make(chan pathAnswer, 1)
	go func() { answered <- f.turn(body) }()
	return answered
}

// answeredBy waits until whoever is meant answers a turn. A session tries one again whose connection ended without an answer.
func (f *standbyFixture) answeredBy(t *testing.T, whom string) (answer pathAnswer) {
	t.Helper()
	f.until(t, whom+" answers", func() bool { answer = f.turn("{}"); return answer.err == nil && answer.from == whom })
	return answer
}

// fakeSupervisor says what the test has it say: a supervisor of another build, or one in a state that a real one is slow to reach.
type fakeSupervisor struct {
	control *http.Server
	mu      sync.Mutex
	status  map[string]any
	// The daemon behind it answers ready while ready is set, and else to the next readyFor checks. asked counts the checks.
	ready           atomic.Bool
	readyFor, asked atomic.Int32
}

func startFakeSupervisor(t *testing.T, f *standbyFixture, word string) *fakeSupervisor {
	t.Helper()
	fake := &fakeSupervisor{}
	fake.say(word)
	listener, err := net.Listen("unix", f.control)
	if err != nil {
		t.Fatal(err)
	}
	fake.control = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		_ = json.NewEncoder(w).Encode(fake.status)
	})}
	go func() { _ = fake.control.Serve(listener) }()
	t.Cleanup(fake.gone)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defer fake.asked.Add(1)
		if !fake.ready.Load() && fake.readyFor.Add(-1) < 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(daemon.Close)
	f.daemonAddr = daemon.Listener.Addr().String()
	f.writeConfig(t)
	return fake
}

// say is the supervisor's word for its socket. One of before it waited for the lock is "older " and the word.
func (s *fakeSupervisor) say(word string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, is := strings.CutPrefix(word, "older "); is {
		s.status = map[string]any{"claude_socket": old}
	} else {
		s.status = map[string]any{"claude_socket": word, "claude_socket_waits_for_lock": true, "claude_socket_rebinds": 0}
	}
}

func (s *fakeSupervisor) gone() { _ = s.control.Close() }

// watchPath dials the path every 10 ms until it is asked how long the longest time was in which nobody answered there. That is 0 on a
// machine that stopped the dialling itself, which says nothing of the stand-in.
func (f *standbyFixture) watchPath() (dead func() time.Duration) {
	stop, done := make(chan struct{}), make(chan struct{})
	var longest, stalled time.Duration
	go func() {
		defer close(done)
		for good, last := time.Now(), time.Now(); ; {
			connection, err := net.DialTimeout("unix", f.socket, 5*time.Second)
			now := time.Now()
			if stalled, last = max(stalled, now.Sub(last)), now; err == nil {
				_ = connection.Close()
				longest, good = max(longest, now.Sub(good)), now
			}
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	return func() time.Duration {
		close(stop)
		if <-done; stalled > 200*time.Millisecond {
			return 0
		}
		return longest
	}
}

// The supervisor ends, as on 2026-11-21. The stand-in has the path at once, lets each request wait in case the daemon comes straight
// back, and then sends it to a box, with the box's own token and the chat's name. When a supervisor is back the path is its again. One
// that is back within the wait gets the requests too: their connections end without an answer, and nothing went to a box. At no time
// is the path without anybody for more than half a second.
func TestABoxAnswersWhenTheSupervisorEnds(t *testing.T) {
	box := startStandbyBox(t, "box-one")
	f := newStandbyFixture(t, box)
	_, end := f.startSupervisor(t)
	f.startStandby(t)
	f.becomes(t, "armed")
	f.answeredBy(t, "worker")
	// A token of a box that works no more is known before the day on which it is needed.
	f.until(t, "it tries the box's token while it has nothing to do", func() bool {
		view, err := f.view()
		return err == nil && view.Boxes != nil && len(view.Boxes.Boxes) == 1 && view.Boxes.Boxes[0].Token == "ok"
	})
	dead := f.watchPath()

	end()
	f.becomes(t, "holding")
	requireClaudeSocketLockHeld(t, f.socket, "while the stand-in has the path")
	answered := f.inTurn("a turn")
	f.parked(t, 1)
	f.clock.advance(standbyHold - time.Second)
	select {
	case answer := <-answered:
		t.Fatalf("a request was answered a second before the wait was over: %s", answer)
	case <-time.After(300 * time.Millisecond):
	}
	if turns := box.seen(); len(turns) > 0 {
		t.Fatalf("within the wait the box saw %+v", turns)
	}
	f.clock.advance(time.Second)
	if answer := <-answered; answer.err != nil || answer.status != http.StatusOK || answer.from != box.name {
		t.Fatalf("after the wait it gets %s\n%s", answer, f.logs.String())
	}
	if turns := box.seen(); len(turns) != 1 || turns[0].Authorization != "Bearer "+box.token || turns[0].Agent != "claude" || turns[0].Session != standbyChat || turns[0].Body != "a turn" {
		t.Fatalf("the box saw %+v", turns)
	}
	f.becomes(t, "serving")
	if answer := f.turn("another"); answer.from != box.name {
		t.Fatalf("the next one gets %s", answer)
	}
	f.parked(t, 0)

	_, end = f.startSupervisor(t)
	f.answeredBy(t, "worker")
	if view := f.becomes(t, "armed"); view.Takes != 1 {
		t.Errorf("it took the path %d times", view.Takes)
	}
	seen := len(box.seen())
	end()
	f.becomes(t, "holding")
	answered = f.inTurn("a third")
	f.parked(t, 1)
	control, _ := f.startSupervisor(t)
	if answer := <-answered; answer.err == nil {
		t.Errorf("as the supervisor is back, a request that waits gets %s", answer)
	}
	waitForWorkerThroughClaudeSocket(t, f.socket, control)
	if n := len(box.seen()); n != seen {
		t.Errorf("a box got %d of the turns that waited", n-seen)
	}
	if gap := dead(); gap > 500*time.Millisecond {
		t.Errorf("for %s nobody was at the path", gap)
	}
}

// The requests that waited go to a box in the order in which they came, each once the one before it is written and not once that is
// answered: this box answers none before it has them all. It speaks HTTP/1.1, so each comes on a connection of its own, and those are
// made one after another.
func TestTheRequestsThatWaitedGoInTheirOrder(t *testing.T) {
	const requests = 8
	box := startStandbyBox(t, "box-one", func(box *standbyBox, server *httptest.Server) { box.together, server.EnableHTTP2 = requests, false })
	f := newStandbyFixture(t, box)
	startFakeSupervisor(t, f, "yielded")
	f.startStandby(t)
	f.becomes(t, "holding")
	var answers []<-chan pathAnswer
	for i := range requests {
		answers = append(answers, f.inTurn(fmt.Sprint(i)))
		f.parked(t, int64(i+1))
	}
	began := time.Now()
	f.clock.advance(standbyHold)
	for _, answered := range answers {
		if answer := <-answered; answer.err != nil || answer.status != http.StatusOK {
			t.Fatalf("one of them gets %s", answer)
		}
	}
	if took := time.Since(began); took > requests*standbyReleaseWait/2 {
		t.Errorf("each waited for the answer of the one before it: %s", took)
	}
	turns := box.seen()
	slices.SortFunc(turns, func(a, b standbyTurn) int { return a.connection - b.connection })
	for i, turn := range turns {
		if turn.Body != fmt.Sprint(i) {
			t.Fatalf("they came as %+v", turns)
		}
	}
}

// Whether the stand-in takes the path, by what the supervisor says and what lies in the state folder. It takes it from nobody: not
// where the supervisor would not take it back, where that asks for it, or where another program listens, and not without a box to
// send to. On the day that it is needed nobody is there to be asked, so what the supervisor said last counts for a day. The script
// that installs it asks `standby --check` first, which says the same of now, by the same words, and does nothing: no lock, no file,
// no request to a box.
func TestWhetherTheStandInTakesThePath(t *testing.T) {
	const older, keepsNone, unheard = "disarmed supervisor_without_marker", "disarmed supervisor_keeps_no_socket", "disarmed no_supervisor_reading"
	const day = 24 * time.Hour
	config := func(text string) func(*testing.T, *standbyFixture) {
		return func(t *testing.T, f *standbyFixture) { putFile(t, configfile.PathIn(f.stateDir), text) }
	}
	for name, test := range map[string]struct {
		says    string        // what the supervisor says, "" when it is gone
		said    string        // what it said to an earlier run of the stand-in, "" when there was none
		ago     time.Duration // how long ago that run ended
		prepare func(*testing.T, *standbyFixture)
		becomes string
		check   string // where that is something else: it goes by the supervisor alone, and takes nothing
		then    func(*testing.T, *standbyFixture, *fakeSupervisor)
	}{
		"it yields the path":         {says: "yielded", becomes: "holding", check: "armed"},
		"it has the path":            {says: "serving", becomes: "armed", prepare: func(t *testing.T, f *standbyFixture) { holdClaudeSocketLock(t, f.socket, "for the supervisor") }},
		"it asks for the path":       {says: "waiting", becomes: "armed", then: func(_ *testing.T, _ *standbyFixture, s *fakeSupervisor) { s.gone() }},
		"it would not take it back":  {says: "older serving", becomes: older, then: func(_ *testing.T, _ *standbyFixture, s *fakeSupervisor) { s.say("yielded") }},
		"it keeps no socket":         {says: "stopped", becomes: keepsNone, then: func(_ *testing.T, _ *standbyFixture, s *fakeSupervisor) { s.say("yielded") }},
		"its socket was refused":     {says: "unavailable", becomes: keepsNone},
		"nobody has heard of it":     {becomes: unheard},
		"it is gone since yesterday": {said: "serving", ago: day - 5*time.Minute, becomes: "holding", check: unheard},
		"it is gone for a day":       {said: "serving", ago: day, becomes: unheard},
		"an older one is gone":       {said: "older serving", ago: time.Minute, becomes: older, check: unheard},
		"there is no config.json": {says: "yielded", becomes: "disarmed peers_file_missing", prepare: func(t *testing.T, f *standbyFixture) { _ = os.Remove(configfile.PathIn(f.stateDir)) },
			then: func(t *testing.T, f *standbyFixture, _ *fakeSupervisor) { f.writeConfig(t) }},
		"there is no box": {says: "yielded", becomes: "disarmed no_box", prepare: config(`{}`), then: func(t *testing.T, f *standbyFixture, _ *fakeSupervisor) { f.writeConfig(t) }},
		"its only box takes no turns": {says: "yielded", becomes: "disarmed no_box",
			prepare: config(`{"boxes":[{"name":"one","address":"https://203.0.113.5:31416","admin_token":"srk_commands-alone"}]}`)},
	} {
		// One red row is enough: each waits half a minute for what does not come.
		if !t.Run(name, func(t *testing.T) {
			box := startStandbyBox(t, "box-one")
			f := newStandbyFixture(t, box)
			if test.said != "" {
				// The run before heard it for a while, and what it wrote down is of the end of that.
				before := startFakeSupervisor(t, f, "serving")
				release := holdClaudeSocketLock(t, f.socket, "for the supervisor")
				stop := f.startStandby(t)
				f.becomes(t, "armed")
				for range 5 {
					f.clock.advance(4 * time.Minute)
					time.Sleep(3 * f.config().StatusEvery)
				}
				if before.say(test.said); test.said != "serving" {
					f.becomes(t, test.becomes)
				}
				stop()
				before.gone()
				release()
				f.clock.advance(test.ago)
			}
			var supervisor *fakeSupervisor
			if test.says != "" {
				supervisor = startFakeSupervisor(t, f, test.says)
			}
			if test.prepare != nil {
				test.prepare(t, f)
			}
			before, asked := snapshotTree(t, filepath.Dir(f.socket)), box.asked.Load()
			var checked bytes.Buffer
			if err := checkStandby(t.Context(), f.config(), &checked); err != nil {
				t.Fatal(err)
			}
			verdict := "\nverdict " + test.becomes + "\n"
			if test.check != "" {
				verdict = "\nverdict " + test.check + "\n"
			}
			if said := checked.String(); !strings.HasSuffix(said, verdict) || strings.Contains(said, "srk_") || fmt.Sprint(before) != fmt.Sprint(snapshotTree(t, filepath.Dir(f.socket))) || box.asked.Load() != asked {
				t.Errorf("the check says\n%swant %q, and nothing done", said, verdict)
			}
			for line, there := range map[string]bool{"\npeers_file file_missing ": strings.HasSuffix(test.becomes, "peers_file_missing"), "\nsupervisor no_answer\n": test.says == ""} {
				if strings.Contains(checked.String(), line) != there {
					t.Errorf("the check has the line %q: %t\n%s", line, !there, checked.String())
				}
			}

			_, unlocked := os.Lstat(f.socket + ".lock")
			f.startStandby(t)
			f.becomes(t, test.becomes)
			sends := func() {
				f.clock.advance(standbyHold)
				f.answeredBy(t, box.name)
			}
			if test.becomes == "holding" {
				sends()
				return
			}
			time.Sleep(10 * f.config().LockPoll)
			if _, err := os.Lstat(f.socket); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("it took the path (%v)\n%s", err, f.logs.String())
			}
			// Nor does it try: a supervisor of before tries its socket once, as it starts, and gives up when the lock is held just then.
			if _, err := os.Lstat(f.socket + ".lock"); (err == nil) != (unlocked == nil) {
				t.Errorf("it asked for the lock\n%s", f.logs.String())
			}
			if test.then != nil {
				requireClaudeSocketLockFree(t, f.socket, "beside a stand-in that has not taken the path")
				test.then(t, f, supervisor)
				f.becomes(t, "holding")
				sends()
			}
		}) {
			return
		}
	}
	t.Run("another program is at the path", func(t *testing.T) {
		f := newStandbyFixture(t, startStandbyBox(t, "box-one"))
		startFakeSupervisor(t, f, "yielded")
		foreign := startForeignSocket(t, f.socket)
		f.startStandby(t)
		f.becomes(t, "armed")
		time.Sleep(10 * f.config().LockPoll)
		requireForeignAnswer(t, f.socket, "with a stand-in armed beside it,")
		f.until(t, "it lets go of the lock between its tries", func() bool {
			lease, err := acquireLocalDataSocketLease(f.socket)
			if err == nil {
				_ = lease.Close()
			}
			return err == nil
		})
		foreign.die()
		f.becomes(t, "holding")
	})
}

// The command that the script runs: it prints its lines, of which the script reads some by their words, and ends.
func TestTheCheckOfTheStandInAsAScriptRunsIt(t *testing.T) {
	f := newStandbyFixture(t, startStandbyBox(t, "box-one"), startStandbyBox(t, "box-two"))
	startFakeSupervisor(t, f, "serving")
	if err := os.Remove(filepath.Join(f.stateDir, "standby-tokens", "box-two")); err != nil {
		t.Fatal(err)
	}
	ended := make(chan string, 1)
	go func() {
		out, err := captureStdout(t, func() error {
			return standbyCommand([]string{"--check", "--state-dir", f.stateDir, "--socket", f.socket, "--control-socket", f.control, "--daemon-addr", f.daemonAddr})
		})
		ended <- fmt.Sprintln(out, err)
	}()
	select {
	case said := <-ended:
		for _, line := range []string{"socket " + f.socket, "control_socket " + f.control, "state_dir " + f.stateDir, "peers_file ok " + configfile.PathIn(f.stateDir),
			"box box-one untested", "box box-two file_missing", "supervisor serving waits_for_lock=true", "verdict armed"} {
			if !strings.Contains(said, line+"\n") {
				t.Errorf("no line %q in\n%s", line, said)
			}
		}
	case <-time.After(standbyTestPatience):
		t.Fatal("it did not end: it ran as a stand-in")
	}
}

// The state file is for `install-standby.sh status` and the status line, which go by the names of its fields and not by this program's.
func TestTheStateOfTheStandInAsAScriptReadsIt(t *testing.T) {
	f := newStandbyFixture(t, startStandbyBox(t, "box-one"))
	supervisor := startFakeSupervisor(t, f, "serving")
	startPolicyDaemon(t, f)
	f.startStandby(t)
	has := func(lines ...string) {
		t.Helper()
		var raw []byte
		f.until(t, fmt.Sprintf("the file has %q", lines), func() bool {
			raw, _ = os.ReadFile(filepath.Join(f.stateDir, "standby-state.json"))
			return !slices.ContainsFunc(lines, func(line string) bool { return !bytes.Contains(raw, []byte(line)) })
		})
	}
	now := f.clock.Now().Format(time.RFC3339)
	has("\n  \"state\": \"armed\"", `"since": "`+now, fmt.Sprintf(`"pid": %d`, os.Getpid()), `"claude_socket": "serving"`, `"claude_socket_waits_for_lock": true`, `"supervisor_answering": true`,
		`"peers_file": "ok"`, `"name": "box-one"`, `"token": "ok"`, `"at": "`, `"held": true`, `"saved_at": "`+now)
	supervisor.say("older serving")
	has(`"state": "disarmed"`, `"reason": "supervisor_without_marker"`)
	supervisor.gone()
	has(`"supervisor_answering": false`)
}

// When the path goes back: once the supervisor asks for it and the daemon has said three times in a row that it is ready. To a daemon
// that comes and goes, from the third time within ten minutes on, it goes back only once that has been ready for a while, longer each
// time, and until then the chats stay with the box. A supervisor that would never take it back does not get it, and that is said.
func TestWhenThePathGoesBack(t *testing.T) {
	box := startStandbyBox(t, "box-one")
	f := newStandbyFixture(t, box)
	fake := startFakeSupervisor(t, f, "yielded")
	f.startStandby(t)
	f.becomes(t, "holding")
	checks := func(more int32, when string) {
		t.Helper()
		from := fake.asked.Load()
		f.until(t, when, func() bool { return fake.asked.Load() >= from+more })
		if view, err := f.health(); err != nil || view.State != standbyHolding && view.State != standbyServing {
			t.Fatalf("%s the stand-in is %q (%v)\n%s", when, view.State, err, f.logs.String())
		}
	}
	fake.say("waiting")
	checks(5, "with a daemon that is not ready")
	for range 3 {
		fake.readyFor.Store(2)
		checks(5, "with a daemon that was ready twice")
	}
	fake.ready.Store(true)
	f.becomes(t, "armed")
	requireClaudeSocketLockFree(t, f.socket, "after the path went back")
	if _, err := os.Lstat(f.socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the stand-in left its socket there: %v", err)
	}

	// The next times that the daemon goes. By the last one most of these are ten minutes old.
	for _, steady := range []time.Duration{0, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 0} {
		fake.say("yielded")
		if view := f.becomes(t, "holding"); view.HandBackAfterSeconds != steady.Seconds() {
			t.Fatalf("the %d. time within ten minutes it wants to see the daemon ready for %v s, want %v", view.Takes, view.HandBackAfterSeconds, steady)
		}
		if steady == time.Minute {
			f.clock.advance(standbyHold)
			f.answeredBy(t, box.name)
		}
		if fake.say("waiting"); steady > 0 {
			f.until(t, "it sees the daemon ready", func() bool { view, _ := f.health(); return view.ReadyChecks > 0 })
			f.clock.advance(steady - time.Second)
			checks(2*standbyReadyChecks, "with a daemon that has been ready for a second less")
			if answer := f.turn("{}"); steady == time.Minute && answer.from != box.name {
				t.Errorf("a turn then gets %s", answer)
			}
			f.clock.advance(time.Second)
		}
		f.becomes(t, "armed")
	}
}

// A supervisor of before it waited for the lock has given up on its socket, and says otherwise. The stand-in keeps the path, says so
// in a word that the status line reads, and goes on.
func TestThePathStaysWhereTheSupervisorWouldNotTakeIt(t *testing.T) {
	box := startStandbyBox(t, "box-one")
	f := newStandbyFixture(t, box)
	fake := startFakeSupervisor(t, f, "yielded")
	fake.ready.Store(true)
	f.startStandby(t)
	f.becomes(t, "holding")
	f.clock.advance(standbyHold)
	f.answeredBy(t, box.name)
	fake.say("older waiting")
	f.until(t, "it warns, by the name that scripts read", func() bool {
		raw, _ := os.ReadFile(filepath.Join(f.stateDir, standbyStateFile))
		return bytes.Contains(raw, []byte(`"warning": "supervisor_without_marker"`))
	})
	time.Sleep(10 * f.config().StatusEveryBusy)
	if answer := f.turn("{}"); answer.from != box.name {
		t.Errorf("a turn gets %s", answer)
	}
	f.becomes(t, "serving")
}

// Somebody has the supervisor yield the path and take it back. A stream from a box runs to its end, and so does a request that is
// under way. No session stays with the stand-in: an answer says that its connection ends, and one that rests is closed. Then the
// connections to the box are closed too.
func TestWhatIsUnderWayWhenThePathGoesBack(t *testing.T) {
	box := startStandbyBox(t, "box-one")
	f := newStandbyFixture(t, box)
	control, _ := f.startSupervisor(t)
	waitForWorkerThroughClaudeSocket(t, f.socket, control)
	f.startStandby(t)
	f.becomes(t, "armed")
	dead := f.watchPath()
	mustPostClaudeSocketRoute(t, control, "yield?for=10m")
	f.becomes(t, "holding")
	f.clock.advance(standbyHold)
	if answer := f.answeredBy(t, box.name); answer.close {
		t.Error("an answer says that the connection ends while the stand-in serves")
	}
	time.Sleep(10 * f.config().StatusEveryBusy)
	f.becomes(t, "serving") // a supervisor that yields does not ask

	gate := filepath.Join(filepath.Dir(f.socket), "gate")
	streams := streamingUnixClient(f.socket)
	defer streams.CloseIdleConnections()
	stream, err := streams.Get("http://api.anthropic.com/stream?gate=" + url.QueryEscape(gate))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "first\n" {
		t.Fatalf("the stream begins with %q, %v", line, err)
	}
	resting, err := net.Dial("unix", f.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer resting.Close()
	rests := bufio.NewReader(resting)
	if _, err := io.WriteString(resting, "GET /_subrouter/health HTTP/1.1\r\nHost: api.anthropic.com\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	first, err := http.ReadResponse(rests, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, first.Body); err != nil || first.Close {
		t.Fatalf("the connection that rests: %t, %v", first.Close, err)
	}

	slow, seen := make(chan pathAnswer, 1), len(box.seen())
	go func() { slow <- askThePath(f.socket, http.MethodGet, "/slow?gate="+url.QueryEscape(gate), "", nil) }()
	f.until(t, "the box has the request", func() bool { return len(box.seen()) > seen })

	if answer := mustPostClaudeSocketRoute(t, control, "reclaim"); answer.ClaudeSocket != "waiting" {
		t.Errorf("the supervisor says %q while the stand-in has the path", answer.ClaudeSocket)
	}
	waitForWorkerThroughClaudeSocket(t, f.socket, control)
	f.becomes(t, "armed")
	if gap := dead(); gap > 500*time.Millisecond {
		t.Errorf("for %s nobody was at the path", gap)
	}
	_ = resting.SetReadDeadline(time.Now().Add(standbyTestPatience))
	if _, err := rests.ReadByte(); !errors.Is(err, io.EOF) {
		t.Errorf("the connection that rests: %v, want it closed", err)
	}
	if box.connections.Load() < 1 {
		t.Error("the box lost the connection with the stream on it")
	}
	putFile(t, gate, "")
	if rest, err := io.ReadAll(reader); err != nil || string(rest) != "last\n" {
		t.Errorf("the stream ends with %q, %v", rest, err)
	}
	if answer := <-slow; answer.from != box.name || answer.body != "last\n" || !answer.close {
		t.Errorf("the request that was under way gets %s, and is told to connect anew: %t", answer, answer.close)
	}
	f.until(t, "the connections to the box are closed", func() bool { return box.connections.Load() == 0 })
}

// The stand-in finds the daemon's paths by itself, as serve and the supervisor do. A job that was installed before config.json names
// flags that are gone, and starts all the same. The daemon's address is that of config.json, by which each stand-in of these tests
// finds its own: the default was 127.0.0.1:31415 whatever stood there, and then the path never went back (2026-12-29).
func TestTheStandInFindsWhatTheDaemonUses(t *testing.T) {
	stateDir := storepath.StateDir()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for line, want := range map[string]standbyConfig{
		"":    {StateDir: stateDir, Socket: filepath.Join(stateDir, "claude.sock"), ControlSocket: filepath.Join(stateDir, "supervisor.sock"), Hold: standbyHold, PolicyEvery: standbyPolicyEvery},
		"env": {StateDir: stateDir, Socket: "/elsewhere/claude.sock", ControlSocket: filepath.Join(stateDir, "supervisor.sock"), Hold: standbyHold, PolicyEvery: standbyPolicyEvery},
		"--peers-file /flag/peers.json --tailnet box=100.64.0.3 --worker-config /flag/worker.json --socket /flag/claude.sock --control-socket /flag/supervisor.sock --daemon-addr 127.0.0.1:1 --hold 45s --policy-every 10m": {
			StateDir: stateDir, Socket: "/flag/claude.sock", ControlSocket: "/flag/supervisor.sock", DaemonAddr: "127.0.0.1:1", Hold: 45 * time.Second, PolicyEvery: 10 * time.Minute},
	} {
		env := map[string]string{}
		if line == "env" {
			line, env[claudeSocketEnv] = "", want.Socket
		}
		got, err := parseStandbyConfig(strings.Fields(line), func(name string) string { return env[name] })
		if err != nil || got.StateDir != want.StateDir || got.Socket != want.Socket || got.ControlSocket != want.ControlSocket || got.DaemonAddr != want.DaemonAddr || got.Hold != want.Hold || got.PolicyEvery != want.PolicyEvery || got.Check {
			t.Errorf("standby %s: %v, %+v\nwant %+v", line, err, got, want)
		}
	}
	for _, refused := range []string{"--hold 91s", "--hold -1s", "--state-dir relative", "--socket relative.sock", "--control-socket relative.sock", "extra", "--policy-every 59s", "--policy-every 24h"} {
		if _, err := parseStandbyConfig(strings.Fields(refused), func(string) string { return "" }); err == nil {
			t.Errorf("standby %s was accepted", refused)
		}
	}
	// One that nobody set would be 0, and the stand-in would ask without a pause.
	if c := (standbyConfig{}).withDefaults(); slices.Contains([]time.Duration{c.LockPoll, c.OpenRetry, c.StatusEvery, c.StatusEveryBusy, c.StatusTimeout, c.HandBackLimit, c.StopGrace, c.SelfCheckEvery, c.SelfCheckTimeout, c.PolicyEvery}, 0) {
		t.Errorf("an interval is 0: %+v", c)
	}
	// A supervisor gives whoever stands by five seconds to take the lock, and launchd a job ten to end.
	if standbyLockPoll >= yieldStandbyGrace || standbyStopGrace >= 10*time.Second {
		t.Errorf("it looks for the lock every %s, and takes %s to end", standbyLockPoll, standbyStopGrace)
	}
}

// standbyChild is a stand-in as a process of its own, for how it ends. TestMain runs it when SUBROUTER_TEST_STANDBY_CHILD is set. It
// goes by the real clock, and lets nobody wait.
type standbyChild struct {
	StateDir, Socket, ControlSocket string
	Fault                           string // "keeps the lock": it can't let go of it. "says nothing": it answers no request
}

type stuckCloseListener struct{ leasedListener }

func (stuckCloseListener) Close() error { select {} }

func runStandbyChild(spec string) {
	var child standbyChild
	if err := json.Unmarshal([]byte(spec), &child); err != nil {
		fmt.Fprintln(os.Stderr, "standby child:", err)
		os.Exit(2)
	}
	config := standbyConfig{
		StateDir: child.StateDir, Socket: child.Socket, ControlSocket: child.ControlSocket,
		StatusEvery: 20 * time.Millisecond, StatusEveryBusy: 20 * time.Millisecond, StatusTimeout: 10 * time.Second,
		HandBackLimit: 300 * time.Millisecond, StopGrace: 500 * time.Millisecond, SelfCheckEvery: 50 * time.Millisecond, SelfCheckTimeout: 200 * time.Millisecond, BoxReloadEvery: 20 * time.Millisecond,
	}
	switch child.Fault {
	case "keeps the lock":
		config.open = func(socket string) (leasedListener, error) {
			leased, err := openLeasedClaudeSocket(socket)
			if err != nil {
				return nil, err
			}
			return stuckCloseListener{leased}, nil
		}
	case "says nothing":
		config.wrap = func(http.Handler) http.Handler {
			return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		}
	}
	if err := runStandbyUntilSignalled(config); err != nil {
		fmt.Fprintln(os.Stderr, "standby child:", err)
		os.Exit(2)
	}
	os.Exit(0)
}

// A stand-in that cannot let go of the lock, or that has the path and answers nobody there, would keep a daemon that is well from its
// socket. So it ends itself, and the system frees the lock. One that answers goes on. One that is told to stop lets go at once, gives a
// stream a moment, and is gone before launchd kills it.
func TestAStandInDoesNotStayInTheWay(t *testing.T) {
	for name, test := range map[string]struct {
		fault string
		exit  int
		then  func(t *testing.T, f *standbyFixture, supervisor *fakeSupervisor, process *os.Process)
	}{
		"it cannot let go of the lock": {"keeps the lock", 1, func(t *testing.T, f *standbyFixture, supervisor *fakeSupervisor, _ *os.Process) {
			f.becomes(t, "serving")
			supervisor.ready.Store(true)
			supervisor.say("waiting")
		}},
		"it answers nobody": {"says nothing", 1, nil},
		"it is told to stop": {"", 0, func(t *testing.T, f *standbyFixture, _ *fakeSupervisor, process *os.Process) {
			f.becomes(t, "serving")
			time.Sleep(10 * 50 * time.Millisecond) // as many looks at itself
			requireClaudeSocketLockHeld(t, f.socket, "by a stand-in that answers")
			streams := streamingUnixClient(f.socket)
			t.Cleanup(streams.CloseIdleConnections)
			stream, err := streams.Get("http://api.anthropic.com/stream?gate=/nonexistent")
			if err == nil {
				t.Cleanup(func() { _ = stream.Body.Close() })
				_, err = stream.Body.Read(make([]byte, 1))
			}
			if err = errors.Join(err, process.Signal(syscall.SIGTERM)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStandbyFixture(t, startStandbyBox(t, "box-one"))
			supervisor := startFakeSupervisor(t, f, "yielded")
			spec, _ := json.Marshal(standbyChild{f.stateDir, f.socket, f.control, test.fault})
			child := exec.Command(os.Args[0])
			child.Env, child.Stderr = append(os.Environ(), "SUBROUTER_TEST_STANDBY_CHILD="+string(spec)), f.logs
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			go func() { _ = child.Wait(); close(ended) }()
			t.Cleanup(func() { _ = child.Process.Kill() })
			if test.then != nil {
				test.then(t, f, supervisor, child.Process)
			}
			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatalf("it is still there\n%s", f.logs.String())
			}
			if code := child.ProcessState.ExitCode(); code != test.exit {
				t.Errorf("it ends with %d, want %d\n%s", code, test.exit, f.logs.String())
			}
			requireClaudeSocketLockFree(t, f.socket, "after the stand-in ended")
			if test.exit == 0 {
				f.becomes(t, "stopped")
				if _, err := os.Lstat(f.socket); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("it left its socket: %v", err)
				}
			}
		})
	}
}

package standby_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/standby"
)

// testBox is a box's TLS listener. It answers 401 to any token but its own, as a box does, and a turn
// with its name unless the test says otherwise.
type testBox struct {
	*httptest.Server
	name   string
	silent atomic.Bool // its connections stay open and nothing comes through any more

	mu    sync.Mutex
	token string
	seen  []*http.Request
}

func startBox(t *testing.T, name string, turn http.HandlerFunc) *testBox {
	t.Helper()
	b := &testBox{name: name, token: "srk_standin_" + name}
	b.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.seen = append(b.seen, r)
		known := r.Header.Get("Authorization") == "Bearer "+b.token
		b.mu.Unlock()
		switch {
		case !known:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNoContent)
		case turn != nil:
			turn(w, r)
		default:
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, name)
		}
	}))
	b.Listener = silentListener{b.Listener, &b.silent}
	b.EnableHTTP2 = true
	b.Config.ErrorLog = log.New(io.Discard, "", 0)
	b.StartTLS()
	t.Cleanup(b.Close)
	return b
}

type silentListener struct {
	net.Listener
	silent *atomic.Bool
}

type silentConn struct {
	net.Conn
	silent *atomic.Bool
}

func (l silentListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	return silentConn{conn, l.silent}, err
}

func (c silentConn) Read(p []byte) (n int, err error) {
	for n, err = c.Conn.Read(p); err == nil && c.silent.Load(); n, err = c.Conn.Read(p) {
	}
	return n, err
}

// revoke has the box take another token from now on.
func (b *testBox) revoke(token string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.token = token
}

// got lists the requests that the box was sent: turns and calls, or with tests its token tests.
func (b *testBox) got(tests bool) (out []*http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.seen {
		if tests == (r.Method == http.MethodHead) {
			out = append(out, r)
		}
	}
	return out
}

func (b *testBox) turns() int { return len(b.got(false)) }

func (b *testBox) pin() string {
	sum := sha256.Sum256(b.Certificate().Raw)
	return hex.EncodeToString(sum[:])
}

// record is the box as config.json has it, with the daemon's own token for it.
func (b *testBox) record() config.Box {
	return config.Box{Name: b.name, Address: b.URL, Token: config.Secret("srk_peer_of_this_mac_" + b.name), Pin: b.pin()}
}

// mac is the daemon's state folder with a stand-in beside it.
type mac struct {
	dir, log, url string
	set           *standby.Set
}

// newMac has these boxes in its config.json, each with its token file.
func newMac(t *testing.T, boxes ...*testBox) *mac {
	t.Helper()
	m := &mac{dir: t.TempDir(), log: filepath.Join(t.TempDir(), "log")}
	if err := os.Mkdir(filepath.Join(m.dir, "standby-tokens"), 0o700); err != nil {
		t.Fatal(err)
	}
	var records []config.Box
	for _, b := range boxes {
		records = append(records, b.record())
		m.file(t, "standby-tokens/"+b.name, b.token+"\n", 0o600)
	}
	m.config(t, records...)
	return m
}

func (m *mac) config(t *testing.T, boxes ...config.Box) {
	t.Helper()
	settings := config.Default()
	settings.Boxes = boxes
	if err := config.Write(m.dir, settings); err != nil {
		t.Fatal(err)
	}
}

func (m *mac) file(t *testing.T, name, body string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(m.dir, name)
	if err := os.WriteFile(path+".new", []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

// start puts the stand-in on a plain server, as on Claude Code's socket. It reads its files every 20 ms
// and tests a token after testEvery. With 0 it does neither.
func (m *mac) start(t *testing.T, testEvery time.Duration) *mac {
	t.Helper()
	out, err := os.Create(m.log)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m.set, err = standby.NewSet(standby.Config{StateDir: m.dir, Logger: logger, ReloadEvery: 20 * time.Millisecond, TestEvery: testEvery})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(standby.NewHandler(m.set, logger))
	m.url = front.URL
	life, end := context.WithCancel(context.Background())
	var ended sync.WaitGroup
	if testEvery > 0 {
		ended.Go(func() { m.set.Run(life) })
	}
	t.Cleanup(func() { end(); ended.Wait(); front.Close(); out.Close() })
	return m
}

// chatOn is a chat that goes to this box first while the stand-in knows of no other reason.
func (m *mac) chatOn(t *testing.T, box string) string {
	t.Helper()
	for i := range 1000 {
		if id := fmt.Sprintf("5e0c1d2a-0000-4000-8000-%012d", i); strings.HasPrefix(m.order(id), box) {
			return id
		}
	}
	t.Fatalf("no chat of a thousand goes to %s first", box)
	return ""
}

// order names the ways for a chat, best first.
func (m *mac) order(chat string) string {
	var names []string
	for _, box := range m.set.Candidates(chat) {
		names = append(names, box.Name())
	}
	return strings.Join(names, " ")
}

func (m *mac) state(box string) standby.State {
	for _, b := range m.set.Status().Boxes {
		if b.Name == box {
			return b.Token
		}
	}
	return "absent"
}

type answer struct {
	status int
	body   string
	header http.Header
	err    error // the answer broke off
}

// send has Claude Code send a request of a chat, with more headers in pairs.
func (m *mac) send(t *testing.T, chat, method, path string, body io.Reader, header ...string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	r, err := http.NewRequestWithContext(ctx, method, m.url+path, body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer client_of_this_mac")
	r.Header.Set("X-Claude-Code-Session-Id", chat)
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (m *mac) ask(t *testing.T, chat, method, path string, header ...string) answer {
	t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(`{"model":"m"}`)
	}
	return read(m.send(t, chat, method, path, body, header...))
}

func (m *mac) turn(t *testing.T, chat string) answer {
	t.Helper()
	return m.ask(t, chat, http.MethodPost, "/v1/messages")
}

func read(resp *http.Response) answer {
	body, err := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, string(body), resp.Header, err}
}

// tryAgain says what is wrong with an answer that Claude Code should wait for and send again: it gives
// up at once when it is to wait for more than a minute, and it retries an api_error.
func (a answer) tryAgain() string {
	wait, err := strconv.Atoi(a.header.Get("Retry-After"))
	var said struct {
		Type  string
		Error struct{ Type string }
	}
	_ = json.Unmarshal([]byte(a.body), &said)
	if a.status != http.StatusServiceUnavailable || err != nil || wait < 1 || wait > 60 || said.Type != "error" || said.Error.Type != "api_error" {
		return fmt.Sprintf("%d with Retry-After %q and %q, want a 503 that the client sends again within a minute", a.status, a.header.Get("Retry-After"), a.body)
	}
	return ""
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within 15 s: %s", what)
		}
	}
}

// A box gets its own token on whatever it is sent, and whose turn it is. Nothing that the client or the
// daemon signs in with leaves this Mac, and no token is in the log.
func TestABoxGetsTheTurnAndNoCredentialOfThisMac(t *testing.T) {
	box := startBox(t, "a", nil)
	m := newMac(t, box).start(t, time.Hour)
	eventually(t, "the box's token was tested", func() bool { return m.state("a") == standby.StateOK })
	turn := m.ask(t, "chat", http.MethodPost, "/v1/messages?beta=true", "Anthropic-Beta", "a-beta",
		"X-Api-Key", "key_of_this_mac", "X-Pool-Hop", "of_this_mac", "X-Subrouter-Agent", "codex",
		"X-Subrouter-Lease", "of_this_mac", "X-Subrouter-Target-Account", "of_this_mac", "X-Subrouter-Of-Tomorrow", "of_this_mac")
	limits := m.ask(t, "chat", http.MethodGet, "/api/claude_code/policy_limits")
	if turn.body != "a" || limits.body != "a" { // Claude Code goes without some of its tools when nobody says its limits
		t.Fatalf("the box answered neither or one: %+v %+v", turn, limits)
	}
	for _, r := range append(box.got(true), box.got(false)...) {
		if sent := fmt.Sprint(r.Header); strings.Contains(sent, "of_this_mac") {
			t.Errorf("%s %s took a credential along: %s", r.Method, r.URL, sent)
		}
	}
	got := box.got(false)[0]
	for name, want := range map[string]string{"X-Subrouter-Agent": "claude", "X-Subrouter-Session": "chat", "Anthropic-Beta": "a-beta"} {
		if got.Header.Get(name) != want {
			t.Errorf("the box reads %s %q, want %q", name, got.Header.Get(name), want)
		}
	}
	if got.URL.String() != "/v1/messages?beta=true" || got.ProtoMajor != 2 { // one connection carries all chats
		t.Errorf("the box was sent %s by %s", got.URL, got.Proto)
	}
	if said, _ := os.ReadFile(m.log); !bytes.Contains(said, []byte("a box answered")) || bytes.Contains(said, []byte("of_this_mac")) || bytes.Contains(said, []byte("srk_")) {
		t.Errorf("the log has a token, or nothing:\n%s", said)
	}
}

// The token goes to the box with the certificate that somebody pinned, and to no other.
func TestABoxWithAnotherCertificateGetsNothing(t *testing.T) {
	box := startBox(t, "a", nil)
	m := newMac(t, box)
	other := box.record()
	other.Pin = strings.Repeat("0", 64)
	m.config(t, other)
	m.start(t, 0)
	if why := m.turn(t, "chat").tryAgain(); why != "" || len(box.seen) != 0 {
		t.Errorf("%s; the box saw %d requests, want none", why, len(box.seen))
	}
}

// Each event reaches the client as the box writes it. An answer that breaks off looks broken, and no
// other box is asked for it: the first has done the work.
func TestAnAnswerComesAsTheBoxWritesItAndFromOneBox(t *testing.T) {
	arrived := make(chan struct{})
	a := startBox(t, "a", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: one\n")
		_ = http.NewResponseController(w).Flush()
		<-arrived
		panic(http.ErrAbortHandler)
	})
	goOn := sync.OnceFunc(func() { close(arrived) })
	t.Cleanup(goOn)
	b := startBox(t, "b", nil)
	m := newMac(t, a, b).start(t, 0)
	resp := m.send(t, m.chatOn(t, "a"), http.MethodPost, "/v1/messages", strings.NewReader("{}"))
	stream := bufio.NewReader(resp.Body)
	if line, err := stream.ReadString('\n'); line != "event: one\n" {
		t.Fatalf("while the box holds the stream open the client reads %q (%v)", line, err)
	}
	goOn()
	if rest, err := io.ReadAll(stream); err == nil {
		t.Errorf("the client reads %q and a clean end, where the box broke off", rest)
	}
	if b.turns() != 0 {
		t.Error("the other box was asked too")
	}
}

// A box that cannot be reached costs a turn nothing: the next one gets it whole, and while the client is
// still sending it. Once a box may have read it nobody sends it again but the client, or two would do the work.
func TestATurnGoesToTheNextBoxOnlyWhileNobodyHasReadIt(t *testing.T) {
	const first, all = 1 << 20, 8 << 20
	begun := make(chan struct{})
	a := startBox(t, "a", nil)
	b := startBox(t, "b", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" { // it fails in the middle of the request
			_, _ = io.CopyN(io.Discard, r.Body, 64<<10)
			panic(http.ErrAbortHandler)
		}
		sum := sha256.New()
		_, _ = io.CopyN(sum, r.Body, first)
		close(begun)
		_, _ = io.Copy(sum, r.Body)
		_, _ = fmt.Fprintf(w, "%x", sum.Sum(nil))
	})
	m := newMac(t, a, b).start(t, 0)
	onA, onB := m.chatOn(t, "a"), m.chatOn(t, "b")

	if got := read(m.send(t, onB, http.MethodPost, "/v1/messages/count_tokens", bytes.NewReader(make([]byte, 1<<20)))); got.tryAgain() != "" || a.turns() != 0 {
		t.Errorf("a box failed in the middle of a request: %s; the other box was asked %d times, want 0", got.tryAgain(), a.turns())
	}

	a.Close()
	long := bytes.Repeat([]byte("0123456789abcde\n"), all/16)
	from, to := io.Pipe()
	go func() {
		_, _ = to.Write(long[:first])
		select {
		case <-begun:
			_, _ = to.Write(long[first:])
			to.Close()
		case <-time.After(20 * time.Second):
			to.CloseWithError(fmt.Errorf("no box has the beginning of a request while the client sends the rest"))
		}
	}()
	if got := read(m.send(t, onA, http.MethodPost, "/v1/messages", from)); got.body != fmt.Sprintf("%x", sha256.Sum256(long)) {
		t.Errorf("the next box did not get the whole request: %d %s", got.status, got.body)
	}
}

// What a box refuses reaches Claude Code as something that it waits for. A 401, or a 403 of a revoked
// token, would have it leave the pool for the person's own login, and it sleeps as long as it is told.
func TestARefusalOfABoxIsOneToWaitFor(t *testing.T) {
	var status int
	var said, wait string
	box := startBox(t, "a", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Www-Authenticate", "Bearer")
		if wait != "" {
			w.Header().Set("Retry-After", wait)
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"api_error","message":%q}}`, said)
	})
	m := newMac(t, box).start(t, 0)
	for _, c := range []struct {
		status     int
		said, wait string
		want       int
		wantWait   string // "" for any within a minute
	}{
		{401, "invalid token", "", 503, ""},
		{403, "OAuth token has been revoked", "", 503, ""},
		{403, "not allowed", "", 403, ""},
		{503, "busy", "", 503, ""},
		{503, "busy", "5", 503, "5"},
		{503, "busy", "60", 503, "60"},
		{503, "busy", "3600", 503, ""},
		{503, "busy", "Wed, 21 Oct 2099 07:28:00 GMT", 503, ""},
		{429, "slow down", "120", 429, ""},
	} {
		status, said, wait = c.status, c.said, c.wait
		got := m.turn(t, "chat")
		seconds, _ := strconv.Atoi(got.header.Get("Retry-After"))
		if hidden := c.status != c.want; got.status != c.want || strings.Contains(got.body, c.said) == hidden || hidden && got.header.Get("Www-Authenticate") != "" {
			t.Errorf("a box's %d %q reaches the client as %d %s %v", c.status, c.said, got.status, got.body, got.header)
		}
		if c.want != 403 && (seconds < 1 || seconds > 60) || c.wantWait != "" && got.header.Get("Retry-After") != c.wantWait {
			t.Errorf("a box's %d that asks for %q has the client wait %q", c.status, c.wait, got.header.Get("Retry-After"))
		}
	}
}

// What only the daemon may answer waits for the daemon: a chat that somebody pinned to an account, and
// each question who is signed in, which a box answers with its own account, and Claude Code then hides
// tools and models. The health is the stand-in's own: claude-route goes by its "ok".
func TestWhatOnlyTheDaemonMayAnswerGoesToNoBox(t *testing.T) {
	box := startBox(t, "a", nil)
	m := newMac(t, box).start(t, 0)
	alone := newMac(t).start(t, 0)
	for _, c := range []struct {
		on           *mac
		method, path string
		header       []string
	}{
		{m, http.MethodPost, "/v1/messages", []string{"X-Subrouter-Account-Id", "mine"}},
		{m, http.MethodPost, "/v1/messages", []string{"X-Subrouter-Account", "mine"}},
		{m, http.MethodGet, "/api/claude_code/policy_limits", []string{"X-Subrouter-Account-Id", "mine"}},
		{m, http.MethodGet, "/api/oauth/profile", nil},
		{m, http.MethodGet, "/v1/../api/oauth/profile", nil},
		{m, http.MethodGet, "/_subrouter/supervisor-status", nil},
		{alone, http.MethodPost, "/v1/messages", nil}, // there is no box
	} {
		if why := c.on.ask(t, "chat", c.method, c.path, c.header...).tryAgain(); why != "" {
			t.Errorf("%s %s %q: %s", c.method, c.path, c.header, why)
		}
	}
	var health map[string]any
	if got := m.ask(t, "", http.MethodGet, "/_subrouter/health"); json.Unmarshal([]byte(got.body), &health) != nil || got.status != http.StatusOK || health["ok"] != true || health["claude_socket"] != "standby" {
		t.Errorf("the health is %d %s", got.status, got.body)
	}
	if box.turns() != 0 {
		t.Errorf("the box was asked %d times, want 0", box.turns())
	}
}

// All chats on a box share one connection. When it falls silent (the Mac slept), they learn it from an
// unanswered ping after some 20 seconds and not after the 150 that an answer may take to begin.
func TestAConnectionThatFallsSilentIsGivenUp(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it waits twenty seconds on a silent connection")
	}
	t.Parallel()
	box := startBox(t, "a", nil)
	m := newMac(t, box).start(t, 0)
	if got := m.turn(t, "chat"); got.body != "a" {
		t.Fatalf("before the silence: %+v", got)
	}
	box.silent.Store(true)
	if why := m.turn(t, "chat").tryAgain(); why != "" { // send gives up after 45 s
		t.Error(why)
	}
}

// A request whose body nobody had read as its answer was done made Go's server panic and drop the
// connection, so the chat's next request on it failed, about one time in 20 (found on 2026-12-27).
func TestARequestThatNobodyReadLeavesTheConnectionToTheNext(t *testing.T) {
	hasty := startBox(t, "a", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}") })
	for _, c := range []struct {
		name string
		on   *mac
		path string
		size int
	}{
		{"no box", newMac(t), "/v1/messages", 13},
		{"a call that the stand-in answers itself", newMac(t), "/api/oauth/profile", 13},
		{"a box that answers a long request before it has read it", newMac(t, hasty), "/v1/messages", 1 << 20},
	} {
		c.on.start(t, 0)
		said := filepath.Join(t.TempDir(), "said")
		out, _ := os.Create(said)
		front := httptest.NewUnstartedServer(standby.NewHandler(c.on.set, slog.New(slog.DiscardHandler)))
		front.Config.ErrorLog = log.New(out, "", 0)
		front.Start()
		c.on.url = front.URL
		for range 20 {
			if got := read(c.on.send(t, "chat", http.MethodPost, c.path, bytes.NewReader(make([]byte, c.size)))); got.err != nil {
				t.Errorf("%s: %v", c.name, got.err)
			}
		}
		front.Close()
		out.Close()
		if text, _ := os.ReadFile(said); len(text) != 0 {
			t.Errorf("%s: the server says\n%.600s", c.name, text)
		}
	}
}

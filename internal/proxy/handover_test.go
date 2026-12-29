package proxy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/internal/testenv"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// PATCHES §153, end to end: two boxes that name each other as peers, each with
// its own certificate and accounts, a relay as a client machine runs it, and
// one fake provider behind both boxes.

// fakeProvider is Anthropic and OpenAI at once, shared by both boxes.
type fakeProvider struct {
	srv    *httptest.Server
	opened atomic.Int32 // requests of which the head has come
	mu     sync.Mutex
	got    []providerRequest
	// answer may answer a request itself.
	answer func(r providerRequest, w http.ResponseWriter) bool
	// socket answers one message of a Codex socket on the token's account, ""
	// for the plain answer.
	socket func(token string) (reply string)
}

type providerRequest struct {
	Method, Path string
	Header       http.Header
	Body         string // a socket's first message
	Token        string // names the account, which one box alone holds
}

func newFakeProvider(t *testing.T) *fakeProvider {
	p := &fakeProvider{}
	if err := p.listen(testenv.ReserveAddress(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.srv.Close() })
	return p
}

func (p *fakeProvider) listen(address string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	p.srv = &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(p.serve)}}
	p.srv.Start()
	return nil
}

func (p *fakeProvider) serve(w http.ResponseWriter, r *http.Request) {
	p.opened.Add(1)
	seen := providerRequest{Method: r.Method, Path: r.URL.RequestURI(), Header: r.Header.Clone(),
		Token: bearerToken(r.Header.Get("Authorization"))}
	seen.Header.Del("Sec-Websocket-Key")
	if websocket.IsWebSocketUpgrade(r) {
		p.serveSocket(w, r, seen)
		return
	}
	body, _ := io.ReadAll(r.Body)
	seen.Body = string(body)
	p.mu.Lock()
	p.got = append(p.got, seen)
	answer := p.answer
	p.mu.Unlock()
	if answer != nil && answer(seen, w) {
		return
	}
	if strings.Contains(r.URL.Path, "/responses") {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-6-astra\",\"usage\":{\"input_tokens\":70,\"output_tokens\":7}}}\n\n")
		return
	}
	claudeStream(w)
}

// claudeStream answers a Claude turn of 1,000 input and 42 output tokens on an
// account with 30% of its week used.
func claudeStream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed")
	w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.30")
	w.Header().Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(time.Now().Add(48*time.Hour).Unix(), 10))
	w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
	_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-6\",\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":990,\"cache_creation_input_tokens\":0,\"output_tokens\":1}}}\n\n")
	_ = http.NewResponseController(w).Flush()
	_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":42}}\n\n")
	_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

func (p *fakeProvider) serveSocket(w http.ResponseWriter, r *http.Request, seen providerRequest) {
	conn, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	for first := true; ; first = false {
		_, message, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if first {
			seen.Body = string(message)
			p.mu.Lock()
			p.got = append(p.got, seen)
			p.mu.Unlock()
		}
		p.mu.Lock()
		reply := p.socket
		p.mu.Unlock()
		answer := `{"type":"response.completed","response":{"model":"gpt-6-astra","usage":{"input_tokens":70,"output_tokens":7}}}`
		if reply != nil {
			answer = cmp.Or(reply(seen.Token), answer)
		}
		if conn.WriteMessage(websocket.TextMessage, []byte(answer)) != nil {
			return
		}
	}
}

func (p *fakeProvider) requests() []providerRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]providerRequest(nil), p.got...)
}

func (p *fakeProvider) last(t *testing.T) providerRequest {
	t.Helper()
	got := p.requests()
	if len(got) == 0 {
		t.Fatal("the provider was sent nothing")
	}
	return got[len(got)-1]
}

func (p *fakeProvider) setAnswer(answer func(providerRequest, http.ResponseWriter) bool) {
	p.mu.Lock()
	p.answer = answer
	p.mu.Unlock()
}

// countedListener counts the bytes that cross it, either way, and breaks a connection
// once on which more than breaks came.
type countedListener struct {
	net.Listener
	bytes, breaks atomic.Int64
}

func (l *countedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &countedConn{Conn: conn, l: l}, nil
}

type countedConn struct {
	net.Conn
	l    *countedListener
	came int64
}

func (c *countedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.l.bytes.Add(int64(n))
	c.came += int64(n)
	if most := c.l.breaks.Load(); most > 0 && c.came > most && c.l.breaks.CompareAndSwap(most, 0) {
		_ = c.Conn.(*net.TCPConn).SetLinger(0)
		_ = c.Conn.Close()
	}
	return n, err
}

func (c *countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.l.bytes.Add(int64(n))
	return n, err
}

func boxUsage(used float64) string {
	return e2eUsage(time.Now(), used, 4*time.Hour, used, 48*time.Hour)
}

// claudeCodeHeaders are what Claude Code sends that subrouter must not touch.
func claudeCodeHeaders() http.Header {
	return http.Header{
		"Content-Type":             {"application/json"},
		"User-Agent":               {"claude-cli/2.1.334 (external, cli)"},
		"Anthropic-Version":        {"2023-06-01"},
		"Anthropic-Beta":           {"claude-code-20250219,context-1m-2025-08-07", "prompt-caching-scope-2026-01-05"},
		"X-Claude-Code-Session-Id": {"cc-session"},
		"X-Stainless-Lang":         {"js"},
		"X-App":                    {"cli"},
		"Accept":                   {"application/json"},
	}
}

func claudeBody(size int) string {
	return `{"model":"claude-opus-5-6","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("x", size) + `"}]}`
}

type turnResult struct {
	status int
	header http.Header
	body   string
}

func codexHeaders() http.Header {
	return http.Header{
		"User-Agent":  {"codex_cli_rs/0.170.0 (Linux; x86_64) xterm"},
		"Originator":  {"codex_cli_rs"},
		"Openai-Beta": {"responses=experimental"},
	}
}

// pairBox is one of two equal boxes. It serves clients on one listener and its
// peer on another, as over a private address, with one certificate.
type pairBox struct {
	name    string
	server  Server
	dir     string
	logs    *syncBuffer
	pin     string
	clients *countedListener
	peers   *countedListener
	front   *httptest.Server
	back    *httptest.Server
}

const codexUsageBody = `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":5,"limit_window_seconds":604800,"reset_after_seconds":300000}}}`

func newPairBox(t *testing.T, name, provider string, claude map[string]string, codex []string) *pairBox {
	t.Helper()
	server, _, _, logs := e2eMeasuredServer(t, claude)
	// Not t.TempDir, which fails a test whose daemons still save as it ends.
	dir, err := os.MkdirTemp("", "pair-box-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	box := &pairBox{name: name, dir: dir, logs: logs}
	at := mustURL(t, provider)
	server.ClaudeUpstream, server.CodexUpstream, server.APIUpstream = at, at, at
	claudeUsage := server.AccountRef.client.Transport
	server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/wham/usage") {
			return claudeUsage.RoundTrip(r)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(codexUsageBody))}, nil
	})}
	for _, email := range codex {
		if err := server.AccountRef.store.SaveStored(proxyStoredOAuthAccount(email, email, time.Now().Add(240*time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	server.LocalProxyToken = "static-proxy-" + name
	if server.Lifecycle == nil {
		server.Lifecycle = NewLifecycle()
	}
	server.Lifecycle.bodies = &bodyBudget{limit: 1 << 30, help: 1 << 29}
	server.AutoResetStateDir = dir
	server.MaxBodyBytes = 8 << 20
	server.TokenUsage = NewTokenUsageRecorder("", nil)
	server.CodexOverloadFailover = withoutCapacityRetry()
	// Up for longer than a cache lasts: a session it has not seen is cold.
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	store := accesstoken.Store{Path: accesstoken.PathIn(box.dir)}
	server.AccessTokens = accesstoken.NewChecker(store.Path, nil)
	server.SharedClients = &SharedClients{Store: store, Boxes: []string{"a", "b"}}
	set := NewPeerSet(PeerSetConfig{StateDir: box.dir, Logger: server.Logger})
	set.every = 0
	set.next.Store(0)
	server.PeerSet = set
	waitsFor(2 * time.Second).on(&server)
	box.server = server.normalized()

	identity, err := LoadOrCreateBoxIdentity(box.dir)
	if err != nil {
		t.Fatal(err)
	}
	box.pin = identity.Fingerprint
	listen := func(address string) (*httptest.Server, *countedListener) {
		srv, link := box.listen(t, identity, address)
		return srv, link
	}
	box.front, box.clients = listen(testenv.ReserveAddress(t))
	box.back, box.peers = listen(testenv.ReserveAddress(t))
	return box
}

func (b *pairBox) listen(t testing.TB, identity BoxIdentity, address string) (*httptest.Server, *countedListener) {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	link := &countedListener{Listener: listener}
	handler := &inFlightHandler{next: b.server.PublicHandler()}
	srv := httptest.NewUnstartedServer(handler)
	_ = srv.Listener.Close()
	srv.Listener = link
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{identity.Certificate}, NextProtos: []string{"http/1.1"}}
	srv.Config.ErrorLog = slog.NewLogLogger(slog.NewTextHandler(b.logs, nil), slog.LevelWarn)
	srv.StartTLS()
	t.Cleanup(func() {
		srv.Close()
		handler.await(t, 0) // the server knows nothing of a socket, whose end is still written to the box's folder
	})
	return srv, link
}

func (b *pairBox) mint(t testing.TB, name string, role accesstoken.Role) string {
	t.Helper()
	secret, _, err := accesstoken.Store{Path: accesstoken.PathIn(b.dir)}.Mint(name, role, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

// asBox is what the box of that name says of b in its config.json.
func (b *pairBox) asBox(t testing.TB, there string) config.Box {
	return config.Box{Name: b.name, Address: b.back.URL, Token: config.Secret(b.mint(t, "box-"+there, accesstoken.RolePeer)), Pin: b.pin}
}

func (b *pairBox) peerWith(t testing.TB, other *pairBox) {
	t.Helper()
	writeBoxes(t, b.dir, other.asBox(t, b.name))
}

func (b *pairBox) peer() *RemotePool {
	peers := b.server.PeerSet.Peers()
	return peers[0]
}

// turns is how many client turns the box sent to the provider on its accounts,
// by the log line it writes for each.
func (b *pairBox) turns() int { return len(e2eLogLines(b.logs, "proxy request")) }

// pair is the two boxes and a client machine with a relay.
type pair struct {
	provider *fakeProvider
	a, b     *pairBox
	token    string // the client machine's
	relay    carrier
	address  string
}

func newPair(t *testing.T, claudeA, claudeB map[string]string, codexA, codexB []string) *pair {
	t.Helper()
	p := &pair{provider: newFakeProvider(t)}
	p.a = newPairBox(t, "a", p.provider.srv.URL, claudeA, codexA)
	p.b = newPairBox(t, "b", p.provider.srv.URL, claudeB, codexB)
	p.a.peerWith(t, p.b)
	p.b.peerWith(t, p.a)
	p.measure(t)
	p.token = p.a.mint(t, "client", accesstoken.RoleMembership)
	p.relay, p.address = p.newRelay(t)
	return p
}

// measure has each box read its own accounts and then the other's.
func (p *pair) measure(t *testing.T) {
	t.Helper()
	for _, box := range []*pairBox{p.a, p.b} {
		e2eMeasure(t, box.server)
	}
	for _, box := range []*pairBox{p.a, p.b} {
		box.peer().admin.mu.Lock()
		delete(box.peer().admin.entries, remotePoolUsagePath)
		box.peer().admin.mu.Unlock()
		e2ePrime(t, box.peer())
	}
}

// carrier is what a client machine runs.
type carrier struct {
	*relay.Front
	keepWarm func(context.Context)
	boxes    []*relay.Box
	logs     *syncBuffer // its warnings
}

// newRelay is a client machine's carrier, started afresh.
func (p *pair) newRelay(t testing.TB) (carrier, string) {
	t.Helper()
	var boxes []*relay.Box
	for _, box := range []*pairBox{p.a, p.b} {
		at, err := relay.ParseBox(box.front.URL+"#"+box.pin, PinnedTLSConfig)
		if err != nil {
			t.Fatal(err)
		}
		boxes = append(boxes, at)
	}
	r := newCarrier(t, boxes, p.token)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.keepWarm(ctx)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return r, srv.URL
}

// claude sends one Claude turn to address, a relay's or a box's own.
func (p *pair) claude(t testing.TB, address, sessionID string, extra http.Header) turnResult {
	t.Helper()
	header := claudeCodeHeaders()
	header.Set("X-Claude-Code-Session-Id", sessionID)
	for name, values := range extra {
		header[name] = values
	}
	return p.post(t, address, "/v1/messages?beta=true", claudeBody(60_000), header)
}

func (p *pair) codex(t testing.TB, address, sessionID string) turnResult {
	t.Helper()
	header := codexHeaders()
	header.Set("Session-Id", sessionID)
	header.Set("Content-Type", "application/json")
	return p.post(t, address, "/backend-api/codex/responses", `{"model":"gpt-6-astra","stream":true,"input":[]}`, header)
}

func (p *pair) post(t testing.TB, address, path, body string, header http.Header) turnResult {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, address+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header = header
	header.Set("Authorization", "Bearer "+p.token)
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(code int, _ textproto.MIMEHeader) error { t.Errorf("the client is told %d", code); return nil }}))
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableCompression: true}, Timeout: time.Minute}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		t.Error(err)
		return turnResult{}
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Errorf("the answer was cut: %v", err)
	}
	return turnResult{response.StatusCode, response.Header, string(answer)}
}

// socket opens a Codex socket at address and runs one turn on it.
func (p *pair) socket(t testing.TB, address, sessionID string) (reply string, err error) {
	t.Helper()
	header := codexHeaders()
	header.Set("Session-Id", sessionID)
	header.Set("Authorization", "Bearer "+p.token)
	dialer := websocket.Dialer{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(address, "http")+"/backend-api/codex/responses", header)
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		return "", fmt.Errorf("dial: %w (%d)", err, status)
	}
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","input":[]}`)); err != nil {
		return "", err
	}
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	_, message, err := conn.ReadMessage()
	return string(message), err
}

func (p *pair) logged() string {
	said := "A:\n" + p.a.logs.String() + "\nB:\n" + p.b.logs.String()
	if p.relay.logs != nil {
		said += "\nthe relay:\n" + p.relay.logs.String()
	}
	return said
}

func usageRolling(used float64, rollsIn time.Duration) string {
	return e2eUsage(time.Now(), used, 4*time.Hour, used, rollsIn)
}

// A turn goes from the client's machine to the box that holds the account: the
// other box never has its body, and the provider is sent what it was sent when
// the turn was passed on. The session began before the client had a relay.
func TestATurnGoesStraightToTheBoxOfItsAccount(t *testing.T) {
	spent := map[string]string{"ann": boxUsage(100)}
	for _, kind := range []struct {
		name  string
		token string // the account's, "" for Codex's
		turn  func(p *pair, t *testing.T, address string) turnResult
	}{
		{"Claude", "tok-bee", func(p *pair, t *testing.T, address string) turnResult { return p.claude(t, address, "s1", nil) }},
		{"Codex", "", func(p *pair, t *testing.T, address string) turnResult { return p.codex(t, address, "s2") }},
		{"Codex socket", "", func(p *pair, t *testing.T, address string) turnResult {
			reply, err := p.socket(t, address, "s3")
			if err != nil {
				t.Fatalf("%v\n%s", err, p.logged())
			}
			return turnResult{status: http.StatusOK, header: http.Header{}, body: reply}
		}},
	} {
		t.Run(kind.name, func(t *testing.T) {
			p := newPair(t, spent, map[string]string{"bee": boxUsage(0)}, nil, []string{"cody@example.com"})
			passedOn := kind.turn(p, t, p.a.front.URL)
			before := p.provider.last(t)
			if long := kind.name == "Claude"; long && before.Header.Get("Content-Length") == "" {
				t.Error("the provider is not told how long the turn is") // since bodies come in pieces, 2026-12-27
			}
			if passedOn.status != http.StatusOK || p.b.turns() != 1 {
				t.Fatalf("through A with no relay: status %d, %d turns on B\n%s", passedOn.status, p.b.turns(), p.logged())
			}
			between := p.b.peers.bytes.Load()
			if between > 30_000 {
				t.Errorf("%d bytes crossed for the first turn: a question had come before it, and its answer did not say that the box unpacks", between)
			}

			for turn := 2; turn <= 4; turn++ {
				got := kind.turn(p, t, p.address)
				if got.status != http.StatusOK || got.body != passedOn.body {
					t.Fatalf("turn %d: status %d %q\n%s", turn, got.status, got.body, p.logged())
				}
				after := p.provider.last(t)
				if !reflect.DeepEqual(before, after) {
					t.Errorf("turn %d: the provider was sent another request\npassed on: %+v\ndirect:    %+v", turn, before, after)
				}
			}
			if len(p.provider.requests()) != 4 || p.b.turns() != 4 || p.a.turns() != 0 {
				t.Errorf("%d requests at the provider for 4 turns; A sent %d and B %d", len(p.provider.requests()), p.a.turns(), p.b.turns())
			}
			if crossed := p.b.peers.bytes.Load() - between; crossed > 30_000 {
				t.Errorf("%d bytes crossed between the boxes for three turns", crossed)
			}
			if kind.token != "" && before.Token != kind.token {
				t.Errorf("served on %q", before.Token)
			}
		})
	}
}

// Whichever box is asked, the same account is chosen: a box's own accounts are
// no better to it than the other's. For an agent on the box itself they are.
func TestEitherBoxChoosesTheSameAccount(t *testing.T) {
	for name, usage := range map[string]struct{ a, b, want string }{
		"b rolls sooner":  {usageRolling(0, 150*time.Hour), usageRolling(0, 100*time.Hour), "bee"},
		"a rolls sooner":  {usageRolling(0, 100*time.Hour), usageRolling(0, 150*time.Hour), "ann"},
		"they are equal":  {usageRolling(10, 120*time.Hour), usageRolling(10, 120*time.Hour), "ann"},
		"untouched weeks": {usageRolling(0, 168*time.Hour), usageRolling(0, 168*time.Hour), "ann"},
	} {
		p := newPair(t, map[string]string{"ann": usage.a}, map[string]string{"bee": usage.b}, nil, nil)
		for _, box := range []*pairBox{p.a, p.b} {
			if got := p.claude(t, box.front.URL, "from-"+box.name, nil); got.status != http.StatusOK {
				t.Fatalf("%s, asked %s: status %d\n%s", name, box.name, got.status, p.logged())
			}
			if got := p.provider.last(t).Token; got != "tok-"+usage.want {
				t.Errorf("%s: box %s chose %s, want %s", name, box.name, got, usage.want)
			}
		}
	}
	here := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	here.RemoteAddr = "127.0.0.1:5000"
	there := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	there.RemoteAddr = "203.0.113.4:5000"
	named := withRequestCaller(here, requestCaller{label: "client", role: accesstoken.RoleMembership})
	if !callerIsHere(here) || callerIsHere(there) || callerIsHere(named) {
		t.Errorf("an agent on this machine %v, elsewhere %v, a client machine's token through a local tunnel %v; want true, false, false",
			callerIsHere(here), callerIsHere(there), callerIsHere(named))
	}
}

// Many sessions at once, from machines that ask either box: no account gets
// more than it allows, whoever decides. BURST_FILL=100 fills every place, where
// a turn that two accounts refused may still go one over (PATCHES §31).
func TestABurstKeepsToEachAccountsAllowance(t *testing.T) {
	// Each account has 22% of its week for six hours and takes five sessions, fewer
	// than its gate lets run side by side.
	soon := e2eUsage(time.Now(), 5, 4*time.Hour, 78, 6*time.Hour)
	p := newPair(t, map[string]string{"ann": soon, "abe": soon}, map[string]string{"bee": soon, "bob": soon}, nil, nil)
	allowed := map[string]int{}
	for _, box := range []*pairBox{p.a, p.b} {
		for _, name := range []string{"ann", "abe", "bee", "bob"} {
			if _, ok := box.server.scheduler().LookupScore(accounts.ProviderClaude, name); ok {
				allowed["tok-"+name] = box.server.selectionScheduler("", "").NewSessionVerdict(accounts.ProviderClaude, name, time.Now()).AllowedSessions
			}
		}
	}
	sessions := 0
	for _, n := range allowed {
		sessions += n
	}
	if len(allowed) != 4 || sessions < 8 || sessions > 60 {
		t.Fatalf("calibration: allowances %v", allowed)
	}
	fill, err := strconv.Atoi(os.Getenv("BURST_FILL"))
	if err != nil {
		fill = 75
	}
	sessions = sessions * fill / 100
	release := make(chan struct{})
	var running sync.WaitGroup
	running.Add(sessions)
	p.provider.setAnswer(func(_ providerRequest, w http.ResponseWriter) bool {
		running.Done()
		<-release
		claudeStream(w)
		return true
	})
	var turns sync.WaitGroup
	for i := range sessions {
		turns.Go(func() {
			if got := p.claude(t, p.address, "burst-"+strconv.Itoa(i), nil); got.status != http.StatusOK {
				t.Errorf("session %d: status %d %.200s", i, got.status, got.body)
			}
		})
	}
	reached := make(chan struct{})
	go func() { running.Wait(); close(reached) }()
	select {
	case <-reached:
	case <-time.After(60 * time.Second):
		t.Errorf("only %d of %d turns reached the provider", len(p.provider.requests()), sessions)
	}
	close(release)
	turns.Wait()
	got := map[string]int{}
	for _, request := range p.provider.requests() {
		got[request.Token]++
	}
	for token, n := range got {
		if n > allowed[token] {
			t.Errorf("%s took %d sessions at once; it allows %d (all: %v of %v)", token, n, allowed[token], got, allowed)
		}
	}
}

// An account that runs out in the middle of a session: the same turn is served
// by the other box's account, and the session stays there.
func TestAnAccountThatRunsOutMovesTheSessionToTheOtherBox(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	if got := p.claude(t, p.address, "s1", nil); got.status != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
		t.Fatalf("turn 1: status %d on %s", got.status, p.provider.last(t).Token)
	}
	p.provider.setAnswer(func(r providerRequest, w http.ResponseWriter) bool {
		if r.Token == "tok-bee" {
			e2eRejected(w)
			return true
		}
		return false
	})
	for turn := 2; turn <= 3; turn++ {
		if got := p.claude(t, p.address, "s1", nil); got.status != http.StatusOK || p.provider.last(t).Token != "tok-ann" {
			t.Fatalf("turn %d: status %d on %s\n%s", turn, got.status, p.provider.last(t).Token, p.logged())
		}
	}
	if got := len(p.provider.requests()); got != 4 {
		t.Errorf("%d requests at the provider; want the refused one and three served", got)
	}
}

// The same on a Codex socket: the client connects again, and the relay takes
// it to the other box, where the next turns stay.
func TestACodexSocketThatMeetsItsLimitGoesOnAtTheOtherBox(t *testing.T) {
	const limit = `{"type":"response.failed","response":{"error":{"code":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":7200}}}`
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)},
		[]string{"cora@example.com"}, []string{"cody@example.com"})
	if _, err := p.socket(t, p.address, "s1"); err != nil {
		t.Fatalf("turn 1: %v\n%s", err, p.logged())
	}
	spent := p.provider.last(t).Token
	p.provider.mu.Lock()
	p.provider.socket = func(token string) string {
		if token == spent {
			return limit
		}
		return ""
	}
	p.provider.mu.Unlock()
	reply, err := p.socket(t, p.address, "s1")
	t.Logf("the turn that met the limit: %q, %v", reply, err)
	for turn := 3; turn <= 4; turn++ {
		reply, err := p.socket(t, p.address, "s1")
		if err != nil || strings.Contains(reply, "usage_limit") || p.provider.last(t).Token == spent {
			t.Fatalf("turn %d: %q, %v, on the spent account %v\n%s", turn, reply, err, p.provider.last(t).Token == spent, p.logged())
		}
	}
}

// A box that is gone: new sessions go to the other at once, and so does one whose
// cache there is gone.
func TestAClientGoesOnWithTheOtherBox(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	if got := p.claude(t, p.address, "s1", nil); got.status != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
		t.Fatalf("turn 1: status %d on %s", got.status, p.provider.last(t).Token)
	}
	p.b.front.CloseClientConnections()
	p.b.front.Close()
	p.b.back.CloseClientConnections()
	p.b.back.Close()
	for _, id := range []string{"new-1", "new-2", "new-3"} {
		if got := p.claude(t, p.address, id, nil); got.status != http.StatusOK || p.provider.last(t).Token != "tok-ann" {
			t.Fatalf("%s with B gone: status %d on %s %s\n%s", id, got.status, p.provider.last(t).Token, got.body, p.logged())
		}
	}
	// The relay's next process reads that s1 was answered ten minutes ago.
	next, address := p.newRelay(t)
	book := filepath.Join(t.TempDir(), "relay-places.json")
	was := fmt.Sprintf(`{"claude:s1":{"Until":%q,"Peer":%q}}`, time.Now().Add(50*time.Minute).Format(time.RFC3339), strings.TrimPrefix(p.b.front.URL, "https://"))
	if err := os.WriteFile(book, []byte(was), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := next.Save(book, true); err != nil {
		t.Fatal(err)
	}
	for turn := range 2 {
		header := claudeCodeHeaders()
		header.Set("X-Claude-Code-Session-Id", "s1")
		if got := p.post(t, address, "/v1/messages?beta=true", shortCacheBody, header); got.status != http.StatusOK || p.provider.last(t).Token != "tok-ann" {
			t.Fatalf("turn %d of s1 with B gone: status %d on %s %s\n%s", turn, got.status, p.provider.last(t).Token, got.body, p.logged())
		}
	}
}

// A box that restarts keeps its warm sessions: their turns wait for it.
func TestAWarmSessionWaitsForItsBoxToRestart(t *testing.T) {
	t.Parallel()
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	p.claude(t, p.address, "s1", nil)
	address := p.b.clients.Addr().String()
	p.b.front.CloseClientConnections()
	p.b.front.Close()
	identity, err := LoadOrCreateBoxIdentity(p.b.dir)
	if err != nil {
		t.Fatal(err)
	}
	// A turn that goes out on a connection that is just closing may have reached the box.
	b := p.relay.boxes[1]
	p.relay.Doubt(b)
	waitFor(t, "the relay to find the box silent", func() bool { return !b.Silence().Began.IsZero() })
	time.AfterFunc(2500*time.Millisecond, func() { p.b.listen(t, identity, address) })
	if got := p.claude(t, p.address, "s1", nil); got.status != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
		t.Fatalf("status %d on %s; want 200 on its own account", got.status, p.provider.last(t).Token)
	}
}

// For a moment neither box reaches the provider, and the client asks again until
// it is back. The chat goes on where its cache is. Each box handed it to the
// other, and it stayed where it was when the provider returned.
func TestAnOutageMovesNoRelayedSession(t *testing.T) {
	t.Parallel()
	p := newPair(t, map[string]string{"ann": usageRolling(0, 45*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	at := p.provider.srv.Listener.Addr().String()
	for i := range 4 {
		id := "s" + strconv.Itoa(i)
		p.claude(t, p.address, id, nil)
		own := p.provider.last(t).Token
		p.provider.srv.CloseClientConnections()
		p.provider.srv.Close()
		time.AfterFunc(300*time.Millisecond, func() {
			if err := p.provider.listen(at); err != nil {
				t.Error(err)
			}
		})
		got := turnResult{status: http.StatusBadGateway}
		for until := time.Now().Add(20 * time.Second); got.status == http.StatusBadGateway && time.Now().Before(until); time.Sleep(30 * time.Millisecond) {
			got = p.claude(t, p.address, id, nil)
		}
		if got.status != http.StatusOK || p.provider.last(t).Token != own {
			t.Errorf("%s: status %d on %s; its cache is on %s", id, got.status, p.provider.last(t).Token, own)
		}
	}
	if spills := e2eLogLines(p.a.logs, "outage spill"); len(spills)+len(e2eLogLines(p.b.logs, "outage spill")) != 0 {
		t.Errorf("a relay's turn was spilled:\n%s", p.logged())
	}
}

// A relay that starts again knows no session, and moves no warm one: whichever
// box it asks first says whose the session is.
func TestARestartedRelayMovesNoWarmSession(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 45*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	served := map[string]string{}
	for i := range 6 {
		id := "s" + strconv.Itoa(i)
		if got := p.claude(t, p.address, id, nil); got.status != http.StatusOK {
			t.Fatalf("status %d", got.status)
		}
		served[id] = p.provider.last(t).Token
	}
	// The boxes' readings change, so that a new session would go elsewhere.
	for id, token := range served {
		_, fresh := p.newRelay(t)
		if got := p.claude(t, fresh, id, nil); got.status != http.StatusOK || p.provider.last(t).Token != token {
			t.Errorf("%s: status %d on %s; its cache is on %s", id, got.status, p.provider.last(t).Token, token)
		}
		// And through each box, as a client that lost the other would come.
		for _, box := range []*pairBox{p.a, p.b} {
			if got := p.claude(t, box.front.URL, id, nil); got.status != http.StatusOK {
				t.Errorf("%s through %s: status %d", id, box.name, got.status)
			}
		}
	}
}

// A subagent is placed on its own, on either box, and stays where it is put.
func TestASubagentHasItsOwnPlace(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 45*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	p.claude(t, p.address, "s1", nil)
	main := p.provider.last(t).Token
	places := map[string]string{}
	for i := range 6 {
		agent := "agent-" + strconv.Itoa(i)
		header := http.Header{"X-Claude-Code-Agent-Id": {agent}, "X-Claude-Code-Agent-Type": {"general-purpose"}}
		for turn := range 3 {
			if got := p.claude(t, p.address, "s1", header); got.status != http.StatusOK {
				t.Fatalf("%s turn %d: status %d", agent, turn, got.status)
			}
			token := p.provider.last(t).Token
			if before, ok := places[agent]; ok && before != token {
				t.Errorf("%s moved from %s to %s", agent, before, token)
			}
			places[agent] = token
		}
	}
	used := map[string]bool{}
	for _, token := range places {
		used[token] = true
	}
	if len(places) != 6 {
		t.Errorf("places %v", places)
	}
	p.claude(t, p.address, "s1", nil)
	if got := p.provider.last(t).Token; got != main {
		t.Errorf("the session moved from %s to %s with its subagents on %v", main, got, used)
	}
}

// One token for a client machine: minted at one box it is good at both, and
// withdrawn at either it is good at neither. It opens turns and nothing else.
func TestAClientsTokenIsGoodAtEveryBoxAndForTurnsOnly(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	for _, box := range []*pairBox{p.a, p.b} {
		if got := p.claude(t, box.front.URL, "s-"+box.name, nil); got.status != http.StatusOK {
			t.Fatalf("minted at A, presented at %s: status %d", box.name, got.status)
		}
	}
	for _, box := range []*pairBox{p.a, p.b} {
		for listener, handler := range map[string]http.Handler{"public": box.server.PublicHandler(), "private": box.server.Handler()} {
			for _, path := range []string{offerPath, placePath, whosePath, clientTokensPath, "/_subrouter/usage-status", "/_subrouter/accounts",
				"/_subrouter/sessions", "/_subrouter/token-usage", "/_subrouter/drain", "/_subrouter/account-import"} {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					request := httptest.NewRequest(method, path, strings.NewReader(`{}`))
					request.RemoteAddr = "203.0.113.4:5000"
					request.Header.Set("Authorization", "Bearer "+p.token)
					recorder := httptest.NewRecorder()
					handler.ServeHTTP(recorder, request)
					if recorder.Code < 400 {
						t.Errorf("box %s, %s listener: a client's token opened %s %s: %d", box.name, listener, method, path, recorder.Code)
					}
				}
			}
		}
	}
	// Another box is told hashes, never a token.
	response, err := p.a.peer().client.Do(func() *http.Request {
		request, _ := http.NewRequest(http.MethodGet, p.b.back.URL+clientTokensPath, nil)
		request.Header.Set("Authorization", "Bearer "+p.a.peer().Token)
		return request
	}())
	if err != nil {
		t.Fatal(err)
	}
	told, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !bytes.Contains(told, []byte(`"client"`)) || bytes.Contains(told, []byte(p.token)) || bytes.Contains(told, []byte("box-a")) {
		t.Errorf("B told A of its clients: %d %s", response.StatusCode, told)
	}

	// Withdrawn at B, where it was never minted.
	if _, err := (accesstoken.Store{Path: accesstoken.PathIn(p.b.dir)}).Revoke("client"); err != nil {
		t.Fatal(err)
	}
	p.a.server.adoptClients(context.Background())
	for _, box := range []*pairBox{p.a, p.b} {
		if got := p.claude(t, box.front.URL, "s-"+box.name, nil); got.status != http.StatusUnauthorized {
			t.Errorf("withdrawn at B, presented at %s: status %d", box.name, got.status)
		}
	}
}

// A body is kept back only for a session whose place is not known, and crosses
// compressed.
func TestABodyIsSentOnceAndSmall(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	waitUntil(t, "the relay to know what the boxes take", func() bool {
		return p.a.clients.bytes.Load() > 0 && p.b.clients.bytes.Load() > 0
	})
	time.Sleep(200 * time.Millisecond)
	turnBytes := func() (a, b int64) {
		beforeA, beforeB := p.a.clients.bytes.Load(), p.b.clients.bytes.Load()
		header := claudeCodeHeaders()
		header.Set("X-Claude-Code-Session-Id", "s1")
		body := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"` + strings.Repeat("the same words again and ", 80_000) + `"}]}`
		if got := p.post(t, p.address, "/v1/messages", body, header); got.status != http.StatusOK {
			t.Fatalf("status %d", got.status)
		}
		if p.provider.last(t).Body != body {
			t.Error("the provider was sent another body")
		}
		return p.a.clients.bytes.Load() - beforeA, p.b.clients.bytes.Load() - beforeB
	}
	for turn := 1; turn <= 3; turn++ {
		a, b := turnBytes()
		if a > 20_000 || b > 200_000 {
			t.Errorf("turn %d of 2 MB put %d bytes on the way to A and %d to B", turn, a, b)
		}
	}
}

// --- what a turn costs the two boxes, each a process of its own ---

const (
	costBoxEnv = "SUBROUTER_TEST_COST_BOX" // the provider's URL and the box's name
	costTurns  = 4                         // under the six turns an account runs at once
	costBytes  = 2 << 20
	costReady  = "box ready "
)

type costBoxInfo struct{ Front, Back, Pin, Dir, Control string }

// TestCostBoxProcess is one box in a process of its own, for
// TestWhatATurnCostsEachBox.
func TestCostBoxProcess(t *testing.T) {
	provider, name, ok := strings.Cut(os.Getenv(costBoxEnv), " ")
	if !ok {
		t.Skip("run by TestWhatATurnCostsEachBox")
	}
	usage := map[string]string{"bee": boxUsage(0)}
	if name == "a" {
		usage = map[string]string{"ann": boxUsage(100)}
	}
	box := newPairBox(t, name, provider, usage, nil)
	info := costBoxInfo{Front: box.front.URL, Back: box.back.URL, Pin: box.pin, Dir: box.dir}
	mux := http.NewServeMux()
	mux.HandleFunc("/measure", func(http.ResponseWriter, *http.Request) {
		e2eMeasure(t, box.server)
		e2ePrime(t, box.peer())
	})
	mux.HandleFunc("/cost", func(w http.ResponseWriter, _ *http.Request) {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		_, _ = fmt.Fprintf(w, "%d %d", stats.HeapAlloc, box.peers.bytes.Load())
	})
	control := httptest.NewServer(mux)
	info.Control = control.URL
	line, _ := json.Marshal(info)
	fmt.Println(costReady + string(line))
	_, _ = io.Copy(io.Discard, os.Stdin) // until the parent is done
}

// --- a box that reloads: the supervisor's two workers (PATCHES §151.3) ---

// doorListener is the supervisor's door as a worker sees it: each connection
// goes to the worker that was active when it came.
type doorListener struct {
	net.Listener
	mu     sync.Mutex
	active chan net.Conn
	opens  sync.Once
	open   chan struct{} // closed once there is a worker
}

func newDoor(t testing.TB) *doorListener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	door := &doorListener{Listener: listener, open: make(chan struct{})}
	t.Cleanup(func() { listener.Close() })
	go func() {
		<-door.open // the front of the other box may knock before that
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			door.mu.Lock()
			to := door.active
			door.mu.Unlock()
			to <- conn
		}
	}()
	return door
}

type workerListener struct {
	net.Listener
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *workerListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *workerListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// worker is one generation of a supervised box.
type worker struct {
	server Server
	store  *session.Store
}

// supervisedBox is a pairBox whose worker can be replaced while it serves.
type supervisedBox struct {
	*pairBox
	doors  []*doorListener
	worker *worker
}

// supervise puts the box's two listeners behind doors and starts its first
// worker, before anything talks to the box.
func supervise(t *testing.T, b *pairBox) *supervisedBox {
	t.Helper()
	b.front.Close()
	b.back.Close()
	s := &supervisedBox{pairBox: b, doors: []*doorListener{newDoor(t), newDoor(t)}}
	b.front = &httptest.Server{URL: "https://" + s.doors[0].Addr().String()}
	b.back = &httptest.Server{URL: "https://" + s.doors[1].Addr().String()}
	b.clients, b.peers = &countedListener{Listener: s.doors[0]}, &countedListener{Listener: s.doors[1]}
	return s
}

// start starts a worker on the box's state folder. Like serve's, it has its own
// memory and shares the files.
func (s *supervisedBox) start(t *testing.T) *worker {
	t.Helper()
	w := &worker{}
	store, err := session.NewStore(filepath.Join(s.dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	store.SaveBehind()
	w.store = store
	next := s.server
	next.Sessions = store
	next.ActiveSessions = NewActiveSessions()
	next.Lifecycle = NewLifecycle()
	next.admission = nil
	next.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	ref := s.server.AccountRef
	next.AccountRef = &AccountRef{store: ref.store, claudeStore: ref.claudeStore, client: ref.client}
	next.PeerSet = NewPeerSet(PeerSetConfig{StateDir: s.dir, Logger: next.Logger})
	w.server = next.normalized()
	return w
}

// activate gives w every new connection, and retires the worker before it.
func (s *supervisedBox) activate(t *testing.T, w *worker) {
	t.Helper()
	identity, err := LoadOrCreateBoxIdentity(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, door := range s.doors {
		conns := &workerListener{Listener: door, conns: make(chan net.Conn), closed: make(chan struct{})}
		srv := &http.Server{Handler: w.server.Lifecycle.TrackRequests(w.server.PublicHandler()), ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)}
		config := &tls.Config{Certificates: []tls.Certificate{identity.Certificate}, NextProtos: []string{"http/1.1"}}
		go func() { _ = srv.Serve(tls.NewListener(conns, config)) }()
		t.Cleanup(func() { srv.Close() })
		door.mu.Lock()
		door.active = conns.conns
		door.mu.Unlock()
		door.opens.Do(func() { close(door.open) })
	}
	previous := s.worker
	s.worker, s.server = w, w.server
	if previous == nil {
		return
	}
	// serveUntilSignal, on the supervisor's word.
	previous.server.Lifecycle.Retire()
	if err := previous.store.SaveAtOnce(); err != nil {
		t.Fatal(err)
	}
}

// reload is `systemctl reload subrouter`. meanwhile runs while the new worker
// gets ready and the old one serves.
func (s *supervisedBox) reload(t *testing.T, meanwhile func()) {
	t.Helper()
	next := s.start(t)
	e2eMeasure(t, next.server)
	if meanwhile != nil {
		meanwhile()
	}
	s.activate(t, next)
}

func newSupervisedPair(t *testing.T, claudeA, claudeB map[string]string, codexA, codexB []string) (*pair, *supervisedBox, *supervisedBox) {
	t.Helper()
	p := &pair{provider: newFakeProvider(t)}
	p.a = newPairBox(t, "a", p.provider.srv.URL, claudeA, codexA)
	p.b = newPairBox(t, "b", p.provider.srv.URL, claudeB, codexB)
	a, b := supervise(t, p.a), supervise(t, p.b)
	p.a.peerWith(t, p.b)
	p.b.peerWith(t, p.a)
	a.activate(t, a.start(t))
	b.activate(t, b.start(t))
	p.measure(t)
	p.token = p.a.mint(t, "client", accesstoken.RoleMembership)
	p.relay, p.address = p.newRelay(t)
	return p, a, b
}

// A session that the other box pinned is still there after a reload, and its
// client's relay stays with its box: nobody asks the other box, and no turn
// waits as for a box that is gone.
func TestAPinnedSessionAndItsRelayStayThroughAReload(t *testing.T) {
	p, a, b := newSupervisedPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": usageRolling(0, 45*time.Hour), "bob": usageRolling(0, 40*time.Hour)}, nil, []string{"cody@example.com"})
	places := map[string]string{}
	for i := range 6 {
		id := "s" + strconv.Itoa(i)
		if got := p.claude(t, p.address, id, nil); got.status != http.StatusOK {
			t.Fatalf("status %d\n%s", got.status, p.logged())
		}
		places[id] = p.provider.last(t).Token
	}
	if _, err := p.socket(t, p.address, "codex"); err != nil {
		t.Fatal(err)
	}
	for round, box := range []*supervisedBox{b, a, b} {
		box.reload(t, nil)
		for id, token := range places {
			started := time.Now()
			got := p.claude(t, p.address, id, nil)
			if got.status != http.StatusOK || p.provider.last(t).Token != token {
				t.Fatalf("%s after reload %d, of %s: status %d on %s, was on %s\n%s", id, round+1, box.name, got.status, p.provider.last(t).Token, token, p.logged())
			}
			if waited := time.Since(started); waited > 5*time.Second {
				t.Errorf("%s waited %v for a box that was reloading", id, waited)
			}
		}
		if _, err := p.socket(t, p.address, "codex"); err != nil {
			t.Fatalf("a Codex socket after reload %d: %v", round+1, err)
		}
	}
}

// What a box knows of sessions it handed over, or was handed, up to the moment
// its next worker takes over, that worker knows too.
func TestTheNextWorkerKnowsWhatWasHandedOverMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name string
		ask  func(p *pair) string // the box a client without a relay's memory asks
	}{
		{"asked at the box that decided", func(p *pair) string { return p.a.front.URL }},
		{"asked at the box that holds the account", func(p *pair) string { return p.b.front.URL }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// B's account goes first, and once A's comes first the session must
			// stay where its cache is.
			p, a, _ := newSupervisedPair(t, map[string]string{"ann": usageRolling(0, 60*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
			a.reload(t, func() {
				if got := p.claude(t, p.address, "s1", nil); got.status != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
					t.Fatalf("turn 1: status %d on %s", got.status, p.provider.last(t).Token)
				}
			})
			if got := p.claude(t, tc.ask(p), "s1", nil); got.status != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
				t.Fatalf("after A's reload: status %d on %s; its cache is on tok-bee\n%s", got.status, p.provider.last(t).Token, p.logged())
			}
		})
	}
}

// A client's open connection still brings the retired worker one turn. Where it
// places a session then, the next worker knows.
func TestTheNextWorkerKnowsWhatTheRetiredOnePlaced(t *testing.T) {
	p, a, _ := newSupervisedPair(t, map[string]string{"ann": usageRolling(0, 60*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	kept := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableCompression: true}, Timeout: time.Minute}
	defer kept.CloseIdleConnections()
	turn := func(id string) (told bool) {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, a.front.URL+"/v1/messages?beta=true", strings.NewReader(claudeBody(60_000)))
		if err != nil {
			t.Fatal(err)
		}
		request.Header = claudeCodeHeaders()
		request.Header.Set("X-Claude-Code-Session-Id", id)
		request.Header.Set("Authorization", "Bearer "+p.token)
		response, err := kept.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil || response.StatusCode != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
			t.Fatalf("%s: status %d on %s, %v\n%s", id, response.StatusCode, p.provider.last(t).Token, err, p.logged())
		}
		return response.Close
	}
	if turn("s0") {
		t.Fatal("told to reconnect by a worker that stays")
	}
	a.reload(t, nil)
	if !turn("s1") {
		t.Fatal("the retired worker does not end the connection")
	}
	time.Sleep(1200 * time.Millisecond) // the retired worker saves within a second
	if turn("s1") {
		t.Fatal("the connection after it goes to the retired worker as well")
	}
}

// Turns that go on while a box reloads: none fails, and none is served twice.
func TestNoTurnFailsWhileABoxReloads(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: eight clients at full speed through eight reloads")
	}
	p, a, b := newSupervisedPair(t, map[string]string{"ann": usageRolling(0, 60*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	stop := make(chan struct{})
	var turns sync.WaitGroup
	end := sync.OnceFunc(func() { close(stop); turns.Wait() })
	t.Cleanup(end)
	var sent atomic.Int64
	var answered [8]atomic.Int64
	for i := range answered {
		turns.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				sent.Add(1)
				if got := p.claude(t, p.address, "s"+strconv.Itoa(i), nil); got.status != http.StatusOK {
					t.Errorf("session %d, turn %d: status %d %.200s", i, n, got.status, got.body)
				}
				answered[i].Add(1)
			}
		})
	}
	// Each turn opens connections of its own. When the reloads went by the clock there were
	// thousands of turns, and for a minute the tests after this one found no free port.
	someTurns := func() {
		var before [8]int64
		for i := range answered {
			before[i] = answered[i].Load()
		}
		waitFor(t, "each session to have five more turns", func() bool {
			for i := range answered {
				if answered[i].Load() < before[i]+5 {
					return false
				}
			}
			return true
		})
	}
	for range 4 {
		someTurns()
		b.reload(t, nil)
		someTurns()
		a.reload(t, nil)
	}
	someTurns()
	end()
	if served := int64(len(p.provider.requests())); served != sent.Load() {
		t.Errorf("%d turns sent, %d reached the provider", sent.Load(), served)
		for _, r := range p.provider.requests() {
			if !strings.HasPrefix(r.Path, "/v1/messages") {
				t.Errorf("one was no turn: %s %s %v", r.Method, r.Path, r.Header)
			}
		}
		for line := range strings.Lines(p.logged()) {
			if strings.Contains(line, "WARN") {
				t.Error(line)
			}
		}
	}
}

// A box that has just started knows a session only by its record, and the
// session may have lived on the other box since: the one that used it last has
// its cache.
func TestAStartedBoxClaimsNoSessionThatWentOnElsewhere(t *testing.T) {
	p, a, b := newSupervisedPair(t, map[string]string{"ann": usageRolling(0, 60*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	if _, err := a.worker.store.Put("claude", "s1", "ann", ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	// A was silent, so a front brought it to B.
	left := http.Header{relay.ReachesHeader: {""}, relay.LeftHeader: {relay.LeftSilent}}
	if got := p.claude(t, p.b.front.URL, "s1", left); got.status != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
		t.Fatalf("the turn at B: status %d %v\n%s", got.status, got.header, p.logged())
	}
	a.reload(t, nil)
	// B's answer takes longer than the chat was at A before it went on at B.
	line := &b.doors[1].mu
	line.Lock()
	time.AfterFunc(300*time.Millisecond, line.Unlock)
	if got := p.claude(t, p.a.front.URL, "s1", http.Header{relay.ReachesHeader: {p.a.pin + "," + p.b.pin}}); got.status != http.StatusMisdirectedRequest || got.header.Get(relay.GoToHeader) != p.b.pin {
		t.Fatalf("A, asked by a relay that lost its memory: status %d to %q; want it sent to B\n%s", got.status, got.header.Get(relay.GoToHeader), p.logged())
	}
}

// A box that has just started has seen no session, and knows from its files which of
// them were last answered over an hour ago. Another box had chosen a better account for
// such a one, and got it back at the next restart (2026-12-26).
func TestAStartedBoxClaimsNoSessionWhoseCacheIsGone(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	server := p.a.server
	server.ActiveSessions.startedAt = time.Now()
	for id, ago := range map[string]time.Duration{"warm": 50 * time.Minute, "cold": 70 * time.Minute} {
		if _, err := server.Sessions.Put("claude", id, "ann", ""); err != nil {
			t.Fatal(err)
		}
		if err := server.Sessions.NoteAnswered("claude", id, time.Now().Add(-ago)); err != nil {
			t.Fatal(err)
		}
		if account, _, _ := server.warmHere("claude", id); (account != "") != (id == "warm") {
			t.Errorf("the %s session: the box says it lives on %q", id, account)
		}
	}
}

// Sessions the other box places count against an account's number at once,
// before any of their turns has come, and one over it is refused. The box that
// decides counts them too, with no new reading of the other.
func TestASessionPlacedByTheOtherBoxCountsAtOnce(t *testing.T) {
	// Both burn down, bee first: what is left of a last day takes a handful of
	// sessions.
	last := func(rollsIn time.Duration) string { return e2eUsage(time.Now(), 5, 4*time.Hour, 70, rollsIn) }
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": last(16 * time.Hour), "bob": last(22 * time.Hour)}, nil, nil)
	verdict := func(name string) selectacct.NewSessionVerdict {
		return p.b.server.selectionScheduler("", "").NewSessionVerdict(accounts.ProviderClaude, name, time.Now())
	}
	bee, bob := verdict("bee").AllowedSessions, verdict("bob").AllowedSessions
	if bee < 2 || bob < 2 {
		t.Fatalf("calibration: %+v, %+v", verdict("bee"), verdict("bob"))
	}
	relayed := http.Header{relay.ReachesHeader: {p.a.pin + "," + p.b.pin}}
	for i := 1; i <= bee+bob; i++ {
		got := p.claude(t, p.a.front.URL, "s"+strconv.Itoa(i), relayed)
		if got.status != http.StatusMisdirectedRequest {
			t.Fatalf("session %d: status %d\n%s", i, got.status, p.logged())
		}
		if live := verdict("bee").LiveSessions + verdict("bob").LiveSessions; live != i {
			t.Fatalf("B counts %d sessions after %d were placed", live, i)
		}
	}
	if on, other := verdict("bee"), verdict("bob"); on.LiveSessions != bee || other.LiveSessions != bob || on.Eligible || other.Eligible {
		t.Errorf("after %d sessions: %+v, %+v; want them full at %d and %d", bee+bob, on, other, bee, bob)
	}
	for _, decision := range e2eLogLines(p.a.logs, "remote pool decision") {
		if decision["target_account"] == "" {
			t.Fatalf("A named no account: %v", decision)
		}
	}
	if refused := e2eLogLines(p.b.logs, "targeted placement refused"); len(refused) != 0 {
		t.Errorf("B refused %d placements: A did not count what it had placed", len(refused))
	}
	if len(p.provider.requests()) != 0 {
		t.Error("a turn ran")
	}
	// Once a session's first turn is over it counts no more: until then its place did.
	if got := p.claude(t, p.b.front.URL, "s1", relayed); got.status != http.StatusOK {
		t.Fatalf("the first turn: status %d", got.status)
	}
	if live := verdict("bee").LiveSessions + verdict("bob").LiveSessions; live != bee+bob-1 {
		t.Errorf("B counts %d sessions after one's first turn; want %d", live, bee+bob-1)
	}
}

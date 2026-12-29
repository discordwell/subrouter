package proxy

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// The hold (PATCHES §58). Every test drives the whole handler through a real
// HTTP listener, as Claude Code does, against a fake Anthropic upstream; the
// failures are the shapes the laptop logged on 2026-10-20.

const holdTestProxyToken = "hold-test-proxy-token"

// holdRig is one daemon in front of one fake upstream.
type holdRig struct {
	daemon *httptest.Server
	logs   *syncBuffer
	sched  *selectacct.SchedulerRef
	store  *session.Store
	// storePath is the session store's file, for a second rig standing for
	// the next process.
	storePath string
	dials     atomic.Int64
	handled   chan struct{} // one value per finished handler run
	// pool is the peer, when the rig has one; peerTurns counts the requests
	// it served that were not its usage read or a health check, and
	// peerChecks the health checks it answered.
	pool       *RemotePool
	peerTurns  atomic.Int64
	peerChecks atomic.Int64
}

type holdRigOptions struct {
	hold      *frontWait
	upstream  http.HandlerFunc
	accounts  []accounts.Account
	failDials func(n int64) error // nth dial (1-based) fails with this, nil dials
	refresh   func(context.Context, accounts.Account) (accounts.Account, error)
	pin       string // session pinned to this account
	lifecycle *Lifecycle
	public    bool // serve PublicHandler, the box's internet-facing listener
	// peer, when set, is a peer daemon (SUBROUTER_REMOTE_POOL) that answers
	// every turn with this handler; its usage read is answered empty, so it
	// is served untargeted.
	peer http.HandlerFunc
	// exhausted spends every local account until a known reset, so a turn
	// local cannot serve gets the pool-exhausted 503 and its Retry-After.
	exhausted bool
	// peers, when set, are the configured peers in place of peer.
	peers []*RemotePool
	// peerSet, when set, is the daemon's peers file, re-read (PATCHES §125).
	peerSet *PeerSet
	// admission, when set, is the daemon's admission gate, so a test can
	// read its queue; nil is the default gate.
	admission *admissionControl
	// active is the daemon's session tracker; nil reads every session as
	// possibly warm.
	active *ActiveSessions
	// keepAlive keeps the daemon's connections to the upstream open between
	// turns, so failDials fails only the turns that need a new one.
	keepAlive bool
	// sessionsPath is the session store's file, shared by two rigs that
	// stand for two daemon processes; empty is the rig's own.
	sessionsPath string
	// onLog sees every log record as the daemon logs it, before the rig's
	// log has it, so a test can act at an exact point in a turn.
	onLog func(slog.Record)
	// retryAfterMax is Server.ClientRetryAfterMax; zero is off.
	retryAfterMax time.Duration
	// bodies bounds the request bodies kept; nil is the process's budget.
	bodies *bodyBudget
}

// hookedHandler runs hook on each record before next handles it.
type hookedHandler struct {
	next slog.Handler
	hook func(slog.Record)
}

func (h hookedHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h hookedHandler) Handle(ctx context.Context, record slog.Record) error {
	h.hook(record)
	return h.next.Handle(ctx, record)
}

func (h hookedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return hookedHandler{h.next.WithAttrs(attrs), h.hook}
}

func (h hookedHandler) WithGroup(name string) slog.Handler {
	return hookedHandler{h.next.WithGroup(name), h.hook}
}

func newHoldRig(t *testing.T, opts holdRigOptions) *holdRig {
	t.Helper()
	upstream := httptest.NewServer(opts.upstream)
	t.Cleanup(upstream.Close)
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rig := &holdRig{logs: &syncBuffer{}, handled: make(chan struct{}, 64)}
	if opts.peer != nil {
		peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if answeredHealth(w, r) {
				rig.peerChecks.Add(1)
				return
			}
			if r.URL.Path == offerPath {
				http.NotFound(w, r)
				return
			}
			if r.URL.Path == remotePoolUsagePath {
				return
			}
			rig.peerTurns.Add(1)
			opts.peer(w, r)
		}))
		t.Cleanup(peer.Close)
		rig.pool = NewRemotePool(peer.URL, "", "")
	}
	if len(opts.accounts) == 0 {
		opts.accounts = []accounts.Account{{ID: "one@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-one"}}
	}
	scores := make([]selectacct.Score, 0, len(opts.accounts))
	reset := time.Now().Add(90 * time.Minute)
	for _, account := range opts.accounts {
		score := selectacct.Score{AccountID: account.ID, Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1}
		if opts.exhausted {
			score = selectacct.Score{AccountID: account.ID, Provider: accounts.ProviderClaude, Fresh: true,
				WeeklyResetAt: reset, ExhaustedResetAt: reset}
		}
		scores = append(scores, score)
	}
	rig.sched = selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
	sessionsPath := opts.sessionsPath
	if sessionsPath == "" {
		sessionsPath = filepath.Join(t.TempDir(), "sessions.json")
	}
	store, err := session.NewStore(sessionsPath)
	if err != nil {
		t.Fatal(err)
	}
	rig.store, rig.storePath = store, sessionsPath
	if opts.pin != "" {
		if _, err := store.Put("claude", "hold-session", opts.pin, ""); err != nil {
			t.Fatal(err)
		}
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			n := rig.dials.Add(1)
			if opts.failDials != nil {
				if err := opts.failDials(n); err != nil {
					return nil, err
				}
			}
			return dialer.DialContext(ctx, network, addr)
		},
		// A fresh connection per attempt, so every attempt dials.
		DisableKeepAlives: !opts.keepAlive,
	}
	t.Cleanup(transport.CloseIdleConnections)
	var logHandler slog.Handler = slog.NewTextHandler(rig.logs, &slog.HandlerOptions{Level: slog.LevelDebug})
	if opts.onLog != nil {
		logHandler = hookedHandler{logHandler, opts.onLog}
	}
	server := Server{
		ClaudeUpstream:   upstreamURL,
		Accounts:         opts.accounts,
		Sessions:         store,
		SchedulerRef:     rig.sched,
		MaxBodyBytes:     1 << 20,
		Transport:        transport,
		Logger:           slog.New(logHandler),
		LocalProxyToken:  holdTestProxyToken,
		RefreshAccountFn: opts.refresh,
		Lifecycle:        opts.lifecycle,
		RemotePool:       rig.pool,
		RemotePeers:      opts.peers,
		PeerSet:          opts.peerSet,
		admission:        opts.admission,
		ActiveSessions:   opts.active,

		ClientRetryAfterMax: opts.retryAfterMax,
		bodies:              opts.bodies,
	}
	opts.hold.on(&server)
	handler := server.Handler()
	if opts.public {
		handler = server.PublicHandler()
	}
	rig.daemon = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { rig.handled <- struct{}{} }()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(rig.daemon.Close)
	return rig
}

// turn is one Claude Code model turn, authenticated with the daemon's proxy
// token exactly as a client configured by ANTHROPIC_AUTH_TOKEN sends it.
func (rig *holdRig) turn(t *testing.T, ctx context.Context, extra http.Header) (*http.Response, string, error) {
	t.Helper()
	return rig.post(t, ctx, "/v1/messages", extra)
}

// post is turn on another Claude path. /v1/messages/count_tokens has no
// usage failover, and so none of its same-account overload retries, which
// wait 1 s and 2 s on every Anthropic 5xx.
func (rig *holdRig) post(t *testing.T, ctx context.Context, path string, extra http.Header) (*http.Response, string, error) {
	t.Helper()
	return rig.send(t, ctx, path, `{"model":"claude-opus-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, extra)
}

func (rig *holdRig) send(t *testing.T, ctx context.Context, path, body string, extra http.Header) (*http.Response, string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rig.daemon.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+holdTestProxyToken)
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", "hold-session")
	for key, values := range extra {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	got, readErr := io.ReadAll(resp.Body)
	return resp, string(got), readErr
}

// settle waits for n handler runs to end, so the lines logged after the response went
// out are in the log.
func (rig *holdRig) settle(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-rig.handled:
		case <-time.After(10 * time.Second):
			t.Fatal("a handler run did not end")
		}
	}
}

func (rig *holdRig) countLog(fragment string) int {
	return strings.Count(rig.logs.String(), fragment)
}

func dnsFailure(host string) error {
	return &net.OpError{Op: "dial", Net: "tcp4", Err: &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}}
}

func refusedFailure() error {
	return &net.OpError{Op: "dial", Net: "tcp4", Err: &net.OpError{Op: "connect", Err: syscall.ECONNREFUSED}}
}

// The timeouts below are made by the standard library itself, never by a
// hand-written error type: a dial or a lookup that runs out of time answers
// errors.Is(err, context.DeadlineExceeded), and a stand-in without that
// method once let a classifier that dropped every deadline pass its test.
// Each helper checks the trap is present, so a fixture cannot lose it.

// realDialTimeout is the 10/20 log's `dial tcp4 160.79.104.10:443: i/o
// timeout`: a dial whose deadline has passed. An expired deadline sends
// nothing, and 192.0.2.1 is TEST-NET-1 besides.
func realDialTimeout(t *testing.T) error {
	t.Helper()
	conn, err := (&net.Dialer{Deadline: time.Now().Add(-time.Second)}).DialContext(context.Background(), "tcp4", "192.0.2.1:443")
	if err == nil {
		conn.Close()
		t.Fatal("a dial past its deadline connected")
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "dial" || !opErr.Timeout() || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a dial *net.OpError that times out and is a context.DeadlineExceeded, got %T %v", err, err)
	}
	return err
}

// realLookupTimeout is `dial tcp4: lookup api.anthropic.com: i/o timeout`:
// the dial's clock runs out during the DNS lookup. The resolver never
// answers, and its only way out of this process is the Dial below, which
// waits for the clock.
func realLookupTimeout(t *testing.T) error {
	t.Helper()
	silent := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	conn, err := (&net.Dialer{Timeout: 10 * time.Millisecond, Resolver: silent}).DialContext(context.Background(), "tcp4", "api.anthropic.com:443")
	if err == nil {
		conn.Close()
		t.Fatal("a dial through a silent resolver connected")
	}
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !dnsErr.IsTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a timed-out *net.DNSError that is a context.DeadlineExceeded, got %T %v", err, err)
	}
	return err
}

// realCanceledLookup is `dial tcp4: lookup api.anthropic.com: operation was
// canceled`: the client left during the lookup. A *net.DNSError, and a
// context.Canceled.
func realCanceledLookup(t *testing.T) error {
	t.Helper()
	silent := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conn, err := (&net.Dialer{Resolver: silent}).DialContext(ctx, "tcp4", "api.anthropic.com:443")
	if err == nil {
		conn.Close()
		t.Fatal("a canceled dial connected")
	}
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !errors.Is(err, context.Canceled) {
		t.Fatalf("want a *net.DNSError that is a context.Canceled, got %T %v", err, err)
	}
	return err
}

// silentListener accepts connections and never writes to them.
func silentListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(io.Discard, conn)
				conn.Close()
			}()
		}
	}()
	return ln
}

// realTLSHandshakeTimeout is net/http's `TLS handshake timeout`, against a
// server that never answers the ClientHello.
func realTLSHandshakeTimeout(t *testing.T) error {
	t.Helper()
	ln := silentListener(t)
	transport := &http.Transport{TLSHandshakeTimeout: 10 * time.Millisecond}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, "https://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("a TLS handshake with a silent server completed")
	}
	if err.Error() != "net/http: TLS handshake timeout" {
		t.Fatalf("want net/http's TLS handshake timeout, got %T %v", err, err)
	}
	return err
}

// realHeaderTimeout is net/http's `timeout awaiting response headers`: the
// request was sent and the upstream did not answer in time. It is a
// context.DeadlineExceeded.
func realHeaderTimeout(t *testing.T) error {
	t.Helper()
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer upstream.Close()
	defer close(release)
	transport := &http.Transport{ResponseHeaderTimeout: 10 * time.Millisecond}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, upstream.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("an upstream that never answers answered")
	}
	if !strings.Contains(err.Error(), "timeout awaiting response headers") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want net/http's response-header timeout as a context.DeadlineExceeded, got %T %v", err, err)
	}
	return err
}

// realReadTimeout is `read tcp …: i/o timeout` on a connection that is up:
// the read deadline passed. It is NOT a context.DeadlineExceeded.
func realReadTimeout(t *testing.T) error {
	t.Helper()
	conn, err := net.Dial("tcp", silentListener(t).Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = conn.Read(make([]byte, 1))
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "read" || !opErr.Timeout() || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a read *net.OpError that times out and is not a context.DeadlineExceeded, got %T %v", err, err)
	}
	return err
}

func answerOK(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"msg_held","type":"message"}`))
}

// The 10/20 outage, second half: the gateway refused connections, which
// reached clients as "502 upstream request failed".
func TestHoldRidesOutRefusedConnections(t *testing.T) {
	t.Parallel()
	rig := newHoldRig(t, holdRigOptions{
		hold:     waitsFor(5 * time.Second),
		upstream: answerOK,
		failDials: func(n int64) error {
			if n <= 2 {
				return refusedFailure()
			}
			return nil
		},
	})
	resp, body, err := rig.turn(t, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %q, want 200", resp.StatusCode, body)
	}
	if !strings.Contains(rig.logs.String(), "reason=upstream_unreachable:connection_refused") {
		t.Fatalf("hold start should name the refused dial; logs:\n%s", rig.logs.String())
	}
}

// The other half of the 10/20 dial failures: `dial tcp4 160.79.104.10:443:
// i/o timeout` (426 of them in the laptop log from 10/20 12:15, against 321
// refused), and its DNS twin `lookup api.anthropic.com: i/o timeout`. Both
// are context.DeadlineExceeded to errors.Is, and both are held. A request
// that never left gives back its debit.
func TestHoldRidesOutDialTimeouts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{"dial", realDialTimeout(t), "reason=upstream_unreachable:dial_timeout"},
		{"lookup", realLookupTimeout(t), "reason=upstream_unreachable:dns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newHoldRig(t, holdRigOptions{
				hold:     waitsFor(5 * time.Second),
				upstream: answerOK,
				failDials: func(n int64) error {
					if n <= 2 {
						return tc.err
					}
					return nil
				},
			})
			resp, body, err := rig.turn(t, context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_held") {
				t.Fatalf("status = %d body = %q dials = %d, want the upstream's 200 after two timed-out dials (%v)", resp.StatusCode, body, rig.dials.Load(), tc.err)
			}
			if got := rig.dials.Load(); got != 3 {
				t.Fatalf("dials = %d, want 2 timed out + 1 served", got)
			}
			logs := rig.logs.String()
			if rig.countLog("proxy hold started") != 1 || !strings.Contains(logs, tc.reason) {
				t.Fatalf("want one hold start with %s; logs:\n%s", tc.reason, logs)
			}
			total := 0
			for _, n := range rig.sched.LiveDebits() {
				total += n
			}
			if total != 1 {
				t.Fatalf("live debits = %v, want 1 (the served attempt only)", rig.sched.LiveDebits())
			}
		})
	}
}

// `502 refresh selected account: account token refresh did not complete:
// Post "https://platform.claude.com/v1/oauth/token": dial tcp4: lookup
// platform.claude.com: no such host` -- the refresh, not the turn, hit DNS.
func TestHoldRidesOutTokenRefreshNetworkFailure(t *testing.T) {
	t.Parallel()
	var refreshes atomic.Int64
	rig := newHoldRig(t, holdRigOptions{
		hold:     waitsFor(5 * time.Second),
		upstream: answerOK,
		refresh: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
			if refreshes.Add(1) <= 2 {
				return account, &url.Error{Op: "Post", URL: "https://platform.claude.com/v1/oauth/token", Err: dnsFailure("platform.claude.com")}
			}
			return account, nil
		},
	})
	resp, body, err := rig.turn(t, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %q, want 200 after the refresh recovers", resp.StatusCode, body)
	}
	if refreshes.Load() != 3 {
		t.Fatalf("refreshes = %d, want 2 failed + 1", refreshes.Load())
	}
	if !strings.Contains(rig.logs.String(), "reason=token_refresh:dns") {
		t.Fatalf("hold start should name the refresh's DNS failure; logs:\n%s", rig.logs.String())
	}
}

// Once the client has the status line, the attempt IS the answer: a stream
// that breaks after its first event is not replayed.
func TestHoldNeverRetriesAfterFirstByte(t *testing.T) {
	var hits atomic.Int64
	rig := newHoldRig(t, holdRigOptions{
		hold: waitsFor(5 * time.Second),
		upstream: func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\"}\n\n"))
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		},
	})
	resp, body, _ := rig.turn(t, context.Background(), nil)
	if resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("response = %v, want the 200 the stream started with", resp)
	}
	if !strings.Contains(body, "message_start") {
		t.Fatalf("body = %q, want the event that was streamed before the break", body)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1: nothing is retried after the first byte", hits.Load())
	}
	if rig.countLog("proxy hold started") != 0 {
		t.Fatalf("no hold may start after bytes reached the client; logs:\n%s", rig.logs.String())
	}
}

// The token-refresh 502 keeps its X-Subrouter-Transient and Retry-After at the
// deadline too: a peer reads that header as "no verdict".
func TestHoldDeadlineKeepsTheRefreshFailureHeaders(t *testing.T) {
	failing := func(_ context.Context, account accounts.Account) (accounts.Account, error) {
		return account, &url.Error{Op: "Post", URL: "https://platform.claude.com/v1/oauth/token", Err: dnsFailure("platform.claude.com")}
	}
	rig := newHoldRig(t, holdRigOptions{hold: waitsFor(150 * time.Millisecond), upstream: answerOK, refresh: failing})
	resp, body, err := rig.turn(t, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(remotePoolTransientHeader) != "1" || resp.Header.Get("Retry-After") != "2" {
		t.Fatalf("status = %d headers = %v, want today's 502 + X-Subrouter-Transient + Retry-After", resp.StatusCode, resp.Header)
	}
	if !strings.Contains(body, "account token refresh did not complete") {
		t.Fatalf("body = %q, want today's refresh error", body)
	}
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A drain (a restart) ends every hold: the client retries the next process.
func TestHoldEndsWhenTheDaemonDrains(t *testing.T) {
	lifecycle := NewLifecycle()
	rig := newHoldRig(t, holdRigOptions{
		hold:      waitsFor(time.Minute),
		upstream:  answerOK,
		lifecycle: lifecycle,
		failDials: func(n int64) error {
			if n == 2 {
				lifecycle.Drain()
			}
			return dnsFailure("api.anthropic.com")
		},
	})
	resp, _, err := rig.turn(t, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want today's 502 when the drain ends the hold", resp.StatusCode)
	}
	if !strings.Contains(rig.logs.String(), "outcome=draining") {
		t.Fatalf("hold end should say draining; logs:\n%s", rig.logs.String())
	}
}

// 429 and 529 keep their existing path: account failover for a spent
// account, the overload retries for 529, and then the client gets the
// answer. The hold never starts, and the upstream sees what it saw before.
func TestHoldLeaves429And529Alone(t *testing.T) {
	t.Parallel()
	twoAccounts := []accounts.Account{
		{ID: "cooked@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-cooked"},
		{ID: "fresh@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-fresh"},
	}
	type outcome struct {
		status     int
		body       string
		hits       string
		holdStarts int
	}
	run := func(t *testing.T, hold *frontWait, upstream func(*sync.Map) http.HandlerFunc) outcome {
		hits := &sync.Map{}
		rig := newHoldRig(t, holdRigOptions{hold: hold, accounts: twoAccounts, pin: "cooked@example.com", upstream: upstream(hits)})
		resp, body, err := rig.turn(t, context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var counts []string
		for _, token := range []string{"tok-cooked", "tok-fresh"} {
			n, _ := hits.Load(token)
			counts = append(counts, fmt.Sprintf("%s=%v", token, n))
		}
		return outcome{status: resp.StatusCode, body: body, hits: strings.Join(counts, " "), holdStarts: rig.countLog("proxy hold started")}
	}
	count := func(hits *sync.Map, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		n, _ := hits.LoadOrStore(token, new(atomic.Int64))
		n.(*atomic.Int64).Add(1)
	}
	cases := map[string]func(*sync.Map) http.HandlerFunc{
		"429 fails over": func(hits *sync.Map) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				count(hits, r)
				_, _ = io.Copy(io.Discard, r.Body)
				if r.Header.Get("Authorization") == "Bearer tok-cooked" {
					w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"limit"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"id":"msg_fresh"}`))
			}
		},
		"429 everywhere reaches the client": func(hits *sync.Map) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				count(hits, r)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"limit"}}`))
			}
		},
		"529 reaches the client": func(hits *sync.Map) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				count(hits, r)
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(529)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
			}
		},
	}
	for name, upstream := range cases {
		t.Run(name, func(t *testing.T) {
			without := run(t, nil, upstream)
			with := run(t, waitsFor(5*time.Second), upstream)
			if with.holdStarts != 0 {
				t.Fatalf("a hold started on %s", name)
			}
			if with.status != without.status || with.body != without.body || with.hits != without.hits {
				t.Fatalf("with the hold: %d %q [%s]; without: %d %q [%s]", with.status, with.body, with.hits, without.status, without.body, without.hits)
			}
		})
	}
}

// A request another daemon forwarded is never held here: the forwarding
// daemon decides, and a peer that goes quiet for minutes reads as a dead one.
func TestHoldNeverHoldsAPeerForward(t *testing.T) {
	rig := newHoldRig(t, holdRigOptions{
		hold:      waitsFor(5 * time.Second),
		upstream:  answerOK,
		failDials: func(int64) error { return dnsFailure("api.anthropic.com") },
	})
	resp, _, err := rig.turn(t, context.Background(), http.Header{remotePoolHopHeader: {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadGateway || rig.dials.Load() != 1 {
		t.Fatalf("status = %d dials = %d, want an immediate 502 after one dial", resp.StatusCode, rig.dials.Load())
	}
}

// A caller the proxy refuses gets its 401 before a byte of its body is read:
// the hold buffers only an authorized request.
func TestHoldReadsNoBodyBeforeTheCallerIsAuthorized(t *testing.T) {
	server := Server{
		LocalProxyToken: holdTestProxyToken,
		MaxBodyBytes:    1 << 20,
	}
	body := &countingReader{Reader: strings.NewReader(strings.Repeat("x", 4096))}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:31415/v1/messages", body)
	// A known length, as Claude Code sends: a chunked body is never held, so
	// without it this test could not fail.
	req.ContentLength = 4096
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer not-the-token")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if body.n.Load() != 0 {
		t.Fatalf("read %d body bytes before refusing the caller, want 0", body.n.Load())
	}
}

type countingReader struct {
	io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// An attempt that never left gives its live debit back: a held request that
// failed twice and was then served debits its account once, not three times.
func TestHoldRefundsTheDebitOfAttemptsThatNeverLeft(t *testing.T) {
	rig := newHoldRig(t, holdRigOptions{
		hold:     waitsFor(5 * time.Second),
		upstream: answerOK,
		failDials: func(n int64) error {
			if n <= 2 {
				return dnsFailure("api.anthropic.com")
			}
			return nil
		},
	})
	resp, _, err := rig.turn(t, context.Background(), nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("turn: %v %v", resp, err)
	}
	total := 0
	for _, n := range rig.sched.LiveDebits() {
		total += n
	}
	if total != 1 {
		t.Fatalf("live debits = %v, want 1 (the served attempt only)", rig.sched.LiveDebits())
	}
}

func TestTransientNetworkCause(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		cause     string
		neverSent bool
		ok        bool
	}{
		{"dns", dnsFailure("api.anthropic.com"), "dns", true, true},
		{"dns inside a url error", &url.Error{Op: "Post", URL: "https://platform.claude.com", Err: dnsFailure("platform.claude.com")}, "dns", true, true},
		{"refused", refusedFailure(), "connection_refused", true, true},
		{"dial timeout", realDialTimeout(t), "dial_timeout", true, true},
		{"lookup timeout", realLookupTimeout(t), "dns", true, true},
		{"lookup timeout inside a url error", &url.Error{Op: "Post", URL: "https://platform.claude.com/v1/oauth/token", Err: realLookupTimeout(t)}, "dns", true, true},
		{"addr not available", &net.OpError{Op: "read", Net: "tcp4", Err: syscall.EADDRNOTAVAIL}, "connection", false, true},
		{"reset", &net.OpError{Op: "read", Net: "tcp4", Err: syscall.ECONNRESET}, "connection", false, true},
		{"unexpected eof", io.ErrUnexpectedEOF, "connection_closed", false, true},
		{"tls handshake timeout", realTLSHandshakeTimeout(t), "tls_handshake_timeout", true, true},
		{"read timeout", realReadTimeout(t), "timeout", false, true},
		// Sent, and then a clock this process set ran out: not a network
		// that is down, and Claude Code's own 600 s wait is the bound.
		{"header timeout", realHeaderTimeout(t), "", false, false},
		{"client cancel", context.Canceled, "", false, false},
		{"lookup canceled", realCanceledLookup(t), "", false, false},
		{"deadline", fmt.Errorf("wrapped: %w", context.DeadlineExceeded), "", false, false},
		{"bad certificate", &url.Error{Op: "Post", URL: "https://api.anthropic.com", Err: x509.UnknownAuthorityError{}}, "", false, false},
		{"local error", errors.New("persist successful session reassignment: disk full"), "", false, false},
	}
	for _, tc := range cases {
		cause, neverSent, ok := transientNetworkCause(tc.err)
		if cause != tc.cause || neverSent != tc.neverSent || ok != tc.ok {
			t.Errorf("%s: got (%q, %v, %v), want (%q, %v, %v)", tc.name, cause, neverSent, ok, tc.cause, tc.neverSent, tc.ok)
		}
	}
}

// A spent local pool sends every turn to a peer, and a gateway can time out or
// refuse the dials to all of them. A peer this daemon cannot reach is waited
// out like an unreachable api.anthropic.com, not answered with the
// pool-exhausted 503, whose Retry-After Claude Code does not wait for.

func noLocalUpstream(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a spent pool reached the upstream: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func eligibleBoxAccount(id string) boxAccount {
	score := crossPoolClaudeScore(id, 1, 30*time.Hour)
	score.ShortHeadroom = 1
	return boxAccount{Score: score}
}

var digits = regexp.MustCompile(`\d+`)

// A spent pool whose one box refuses the account that it has just offered, and then the turn, is
// answered at once: the pool really is out, and nobody waits for minutes.
func TestSpentPoolAnswersAtOnceWhenAPeerAnswered(t *testing.T) {
	box := newContractBox(t, eligibleBoxAccount("acct-b"))
	box.refuse["acct-b"] = selectacct.VerdictExhausted
	box.declineUntargeted = true
	rig := newHoldRig(t, holdRigOptions{hold: waitsFor(5 * time.Second), upstream: noLocalUpstream(t), exhausted: true, peers: []*RemotePool{box.pool}})
	started := time.Now()
	resp, body, err := rig.turn(t, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(subrouterReasonHeader) != "pool_exhausted" || time.Since(started) > 4*time.Second {
		t.Fatalf("status = %d body = %q after %v, want an immediate pool-exhausted 503", resp.StatusCode, body, time.Since(started))
	}
	if turns := box.seen(); len(turns) != 2 || turns[0].Status != http.StatusConflict || turns[1].Status != http.StatusServiceUnavailable {
		t.Fatalf("the box saw %+v, want its refusal of the account and then of the turn", turns)
	}
	if rig.countLog("proxy hold started") != 0 {
		t.Fatalf("a hold started though the box answered; logs:\n%s", rig.logs.String())
	}
}

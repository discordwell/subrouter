package proxy

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/selectacct"
)

const holdTestProxyToken = "hold-test-proxy-token"

// holdRig is one daemon with a front before one made-up Anthropic. Claude Code asks it over HTTP.
type holdRig struct {
	daemon  *httptest.Server
	logs    *syncBuffer
	dials   atomic.Int64
	handled chan struct{} // one value for each request that the daemon is done with
}

type holdRigOptions struct {
	hold      *frontWait
	upstream  http.HandlerFunc
	accounts  []accounts.Account
	failDials func(n int64) error // the error of the nth dial, from 1 on
	refresh   func(context.Context, accounts.Account) (accounts.Account, error)
	lifecycle *Lifecycle
	public    bool          // the listener that is open to the internet
	exhausted bool          // each account here is spent, until a time that is known
	peers     []*RemotePool // or, in place of them,
	peerSet   *PeerSet      // the boxes of a config.json, which is read again
	admission *admissionControl
	keepAlive bool        // the connections to the provider stay open, so failDials is for turns that need a new one
	bodies    *bodyBudget // nil: that of the process
}

func newHoldRig(t *testing.T, opts holdRigOptions) *holdRig {
	t.Helper()
	upstream := httptest.NewServer(opts.upstream)
	t.Cleanup(upstream.Close)
	rig := &holdRig{logs: &syncBuffer{}, handled: make(chan struct{}, 64)}
	if len(opts.accounts) == 0 {
		opts.accounts = []accounts.Account{{ID: "one@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-one"}}
	}
	var scores []selectacct.Score
	reset := time.Now().Add(90 * time.Minute)
	for _, account := range opts.accounts {
		score := selectacct.Score{AccountID: account.ID, Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1}
		if opts.exhausted {
			score = selectacct.Score{AccountID: account.ID, Provider: accounts.ProviderClaude, Fresh: true, WeeklyResetAt: reset, ExhaustedResetAt: reset}
		}
		scores = append(scores, score)
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			n := rig.dials.Add(1)
			if opts.failDials != nil {
				if err := opts.failDials(n); err != nil {
					return nil, err
				}
			}
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		},
		DisableKeepAlives: !opts.keepAlive,
	}
	t.Cleanup(transport.CloseIdleConnections)
	if opts.peerSet == nil {
		opts.peerSet = boxes(opts.peers...)
	}
	server := Server{
		ClaudeUpstream:   mustURL(t, upstream.URL),
		Accounts:         opts.accounts,
		Sessions:         newSessionStore(t),
		SchedulerRef:     selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
		MaxBodyBytes:     1 << 20,
		Transport:        transport,
		Logger:           slog.New(slog.NewTextHandler(rig.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		LocalProxyToken:  holdTestProxyToken,
		RefreshAccountFn: opts.refresh,
		Lifecycle:        opts.lifecycle,
		PeerSet:          opts.peerSet,
		admission:        opts.admission,
		bodies:           opts.bodies,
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

func (rig *holdRig) turn(t *testing.T, ctx context.Context, extra http.Header) (*http.Response, string, error) {
	t.Helper()
	return rig.post(t, ctx, "/v1/messages", extra)
}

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

// settle waits until the daemon is done with n requests, so that the lines it writes after an answer are in the log.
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

func (rig *holdRig) countLog(fragment string) int { return strings.Count(rig.logs.String(), fragment) }

func answerOK(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"msg_held","type":"message"}`))
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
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

func dnsFailure(host string) error {
	return &net.OpError{Op: "dial", Net: "tcp4", Err: &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}}
}

func refusedFailure() error {
	return &net.OpError{Op: "dial", Net: "tcp4", Err: &net.OpError{Op: "connect", Err: syscall.ECONNREFUSED}}
}

// goSays is an error that Go's own network code makes, against a server that takes a connection and says nothing. A
// hand-written one is easily not what Go returns: a dial and a lookup that ran out of time are a context.DeadlineExceeded for
// errors.Is, as an answer is that did not come in time, and a stand-in without that once let a wrong rule pass.
func goSays(t *testing.T, what string) error {
	t.Helper()
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	noNames := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }}
	const soon = 10 * time.Millisecond
	switch what {
	case "dial tcp4 192.0.2.1:443: i/o timeout": // nothing is sent there
		_, err = (&net.Dialer{Deadline: time.Now().Add(-time.Second)}).Dial("tcp4", "192.0.2.1:443")
	case "dial tcp4: lookup api.anthropic.com: i/o timeout":
		_, err = (&net.Dialer{Timeout: soon, Resolver: noNames}).Dial("tcp4", "api.anthropic.com:443")
	case "net/http: TLS handshake timeout":
		_, err = (&http.Transport{TLSHandshakeTimeout: soon}).RoundTrip(httptest.NewRequest("GET", "https://"+silent.Addr().String(), nil))
	case "net/http: timeout awaiting response headers":
		_, err = (&http.Transport{ResponseHeaderTimeout: soon}).RoundTrip(httptest.NewRequest("GET", "http://"+silent.Addr().String(), nil))
	}
	if err == nil || err.Error() != what {
		t.Fatalf("calibration: Go says %v, want %s", err, what)
	}
	return err
}

// On 2026-10-20 the building's gateway refused connections and let others run out of time, for the turns and for the
// renewal of a login, and Claude Code got a 502 for each. Such an outage is waited out, and so is a connection that breaks
// before the answer. A turn that Anthropic has had for so long that the time for an answer is over is not sent again, and a certificate that is not Anthropic's is no outage: whoever sits there gets that at once.
func TestAnOutageIsWaitedOut(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name    string
		err     error // of the first two tries, or of each where nobody waits
		renewal bool  // it hits the renewal of the login, and not the turn
		waits   bool
	}{
		{"connections are refused", refusedFailure(), false, true},
		{"a dial runs out of time", goSays(t, "dial tcp4 192.0.2.1:443: i/o timeout"), false, true},
		{"a lookup runs out of time", goSays(t, "dial tcp4: lookup api.anthropic.com: i/o timeout"), false, true},
		{"a handshake runs out of time", goSays(t, "net/http: TLS handshake timeout"), false, true},
		{"the connection breaks", &net.OpError{Op: "read", Net: "tcp4", Err: syscall.ECONNRESET}, false, true},
		{"the connection ends", io.ErrUnexpectedEOF, false, true},
		{"the login cannot be renewed", &url.Error{Op: "Post", URL: "https://platform.claude.com/v1/oauth/token", Err: dnsFailure("platform.claude.com")}, true, true},
		{"the answer does not come in time", goSays(t, "net/http: timeout awaiting response headers"), false, false},
		{"the certificate is another one", &url.Error{Op: "Post", URL: "https://api.anthropic.com", Err: x509.UnknownAuthorityError{}}, false, false},
		{"it is no trouble of the network", errors.New("disk full"), false, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			fails := func(n int64) error {
				if n > 2 && row.waits {
					return nil
				}
				return row.err
			}
			opts, renewals := holdRigOptions{hold: waitsFor(5 * time.Second), upstream: answerOK, failDials: fails}, atomic.Int64{}
			if row.renewal {
				opts.failDials = nil
				opts.refresh = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
					return account, fails(renewals.Add(1))
				}
			}
			rig := newHoldRig(t, opts)
			got, body, err := rig.turn(t, t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			tries, status, want := rig.dials.Load(), http.StatusBadGateway, int64(1)
			if row.renewal {
				tries = renewals.Load()
			}
			if row.waits {
				status, want = http.StatusOK, 3
			}
			if got.StatusCode != status || tries != want {
				t.Errorf("%d %s after %d tries, want %d after %d\n%s", got.StatusCode, body, tries, status, want, rig.logs)
			}
		})
	}
}

// The pool here is spent, and only a box has room. When it refuses first the account that it has just offered and then the turn,
// nobody has any, so the client hears that at once and does not wait for minutes. A turn that another daemon sent here goes to
// no box: two daemons that point at each other would pass it on for ever.
func TestASpentPoolAsksItsBoxOnceAndAnswersAtOnce(t *testing.T) {
	for _, row := range []struct {
		name          string
		refuses       bool
		from          http.Header
		status, asked int
	}{
		{"the box has room", false, nil, http.StatusOK, 1},
		{"the box refuses", true, nil, http.StatusServiceUnavailable, 2},
		{"another daemon asks", false, http.Header{remotePoolHopHeader: {"1"}}, http.StatusServiceUnavailable, 0},
	} {
		box := newContractBox(t, eligibleBoxAccount("acct-b"))
		if row.refuses {
			box.refuse["acct-b"], box.declineUntargeted = selectacct.VerdictExhausted, true
		}
		rig := newHoldRig(t, holdRigOptions{hold: waitsFor(5 * time.Second), upstream: noLocalUpstream(t), exhausted: true, peers: []*RemotePool{box.pool}})
		started := time.Now()
		resp, body, err := rig.turn(t, t.Context(), row.from)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != row.status || (resp.Header.Get(subrouterReasonHeader) == "pool_exhausted") != (row.status != http.StatusOK) || time.Since(started) > 4*time.Second || len(box.seen()) != row.asked {
			t.Errorf("%s: %d %s after %v and %+v, want %d after %d questions\n%s", row.name, resp.StatusCode, body, time.Since(started), box.seen(), row.status, row.asked, rig.logs)
		}
	}
}

// A caller the proxy refuses gets its 401 before a byte of its body is read:
// the hold buffers only an authorized request, and saved transcripts (--transcripts)
// only what the turn itself reads.
func TestHoldReadsNoBodyBeforeTheCallerIsAuthorized(t *testing.T) {
	for _, saved := range []*transcript.Recorder{nil, transcript.NewRecorder(t.TempDir())} {
		server := Server{
			LocalProxyToken: holdTestProxyToken,
			MaxBodyBytes:    1 << 20,
			Transcripts:     saved,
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
		if read := body.n.Load(); rec.Code != http.StatusUnauthorized || read != 0 {
			t.Errorf("with transcripts saved %v: status %d after %d bytes of the body, want 401 after none", saved != nil, rec.Code, read)
		}
	}
}

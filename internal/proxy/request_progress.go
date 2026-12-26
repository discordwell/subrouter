package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A process that is leaving waits for the requests it still has (PATCHES
// section 151.2). It judges each by progress: one that moved a byte lately may
// go on for hours, and one that moved none for stuckAfter is cut. Its client
// gets a 502 when nothing was sent yet and a broken stream otherwise, and
// sends the request again, to the process that took over. The log line of a
// cut request is the only record of it.

const (
	stuckAfterEnv = "SUBROUTER_STUCK_AFTER"
	// defaultStuckAfter is when Claude Code gives a silent request up, and
	// Codex a silent stream, so nobody still waits for what is cut.
	defaultStuckAfter = 5 * time.Minute
	// cutGrace is how long a cut request's handler has to return before its
	// connection is closed under it.
	cutGrace        = 5 * time.Second
	stuckReason     = "stuck_in_drain"
	stuckCutMessage = "stuck request cut"
)

var errRequestStuck = errors.New("the request moved no bytes while the daemon was draining")

// stuckAfterFrom reads SUBROUTER_STUCK_AFTER. Zero, also written off, never
// cuts.
func stuckAfterFrom(value string) time.Duration {
	switch value = strings.ToLower(strings.TrimSpace(value)); value {
	case "":
		return defaultStuckAfter
	case "0", "off":
		return 0
	}
	after, err := time.ParseDuration(value)
	if err != nil || after < 0 {
		slog.Warn("ignoring an invalid duration", "env", stuckAfterEnv, "value", value, "using", defaultStuckAfter.String())
		return defaultStuckAfter
	}
	return after
}

// requestPhase is what a request is waiting for, as the log words it.
type requestPhase string

const (
	phaseReading       requestPhase = "reading the request"
	phaseRouting       requestPhase = "choosing an account"
	phaseHeld          requestPhase = "held for a retry"
	phaseAdmission     requestPhase = "waiting for a place on the account"
	phaseUploadSlot    requestPhase = "waiting for an upload slot"
	phaseProvider      requestPhase = "waiting for the provider's answer"
	phasePeer          requestPhase = "waiting for a peer's answer"
	phaseAnswering     requestPhase = "being answered"
	phaseWebSocketOpen requestPhase = "websocket open"
)

// requestProgress is one request in flight. Every method accepts nil, for a
// handler run without TrackRequests.
type requestProgress struct {
	started   time.Time
	method    string
	path      string
	remote    string
	http1Conn net.Conn
	cancel    context.CancelCauseFunc
	command   bool // it may say nothing for minutes, and is never cut

	lastByte atomic.Int64
	bytesIn  atomic.Int64
	bytesOut atomic.Int64
	cut      atomic.Bool

	mu       sync.Mutex
	agent    string
	session  string
	account  string
	phase    requestPhase
	upload   *peerUpload // the last one, nil before the first
	hijacked net.Conn
}

// peerUpload is a request on its way to a peer.
type peerUpload struct {
	peer  string
	size  int64
	sent  atomic.Int64
	since time.Time
}

type requestProgressKey struct{}

func progressOf(ctx context.Context) *requestProgress {
	p, _ := ctx.Value(requestProgressKey{}).(*requestProgress)
	return p
}

// moved notes bytes on any of the request's connections. They count as
// progress whichever way they go, and are added to total when it is given.
func (p *requestProgress) moved(n int, total *atomic.Int64) {
	if p == nil || n <= 0 {
		return
	}
	p.lastByte.Store(time.Now().UnixNano())
	if total != nil {
		total.Add(int64(n))
	}
}

func (p *requestProgress) identify(agent, session string) {
	if p != nil {
		p.mu.Lock()
		p.agent, p.session = agent, session
		p.mu.Unlock()
	}
}

// at notes what the request waits for. An empty account keeps the last one.
func (p *requestProgress) at(phase requestPhase, account string) {
	if p != nil {
		p.mu.Lock()
		p.phase = phase
		if account != "" {
			p.account = account
		}
		p.mu.Unlock()
	}
}

// toPeer notes that the request waits for account on peer now, and counts what of out,
// the request that goes there, leaves.
func (p *requestProgress) toPeer(peer, account string, out *http.Request) {
	if p == nil {
		return
	}
	p.at(phasePeer, account)
	upload := &peerUpload{peer: peer, size: out.ContentLength, since: time.Now()}
	p.mu.Lock()
	p.upload = upload
	p.mu.Unlock()
	if out.Body == nil || out.Body == http.NoBody {
		return
	}
	counted := func(body io.ReadCloser) io.ReadCloser {
		upload.sent.Store(0)
		return &progressBody{ReadCloser: body, progress: p, total: &upload.sent}
	}
	out.Body = counted(out.Body)
	if again := out.GetBody; again != nil {
		out.GetBody = func() (io.ReadCloser, error) {
			body, err := again()
			if err != nil {
				return nil, err
			}
			return counted(body), nil
		}
	}
}

// waitsFor is what the request waits for, for a log line.
func (p *requestProgress) waitsFor(now time.Time) []any {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	said := []any{"phase", string(p.phase), "account", p.account, "age", now.Sub(p.started).Round(time.Second).String()}
	if up := p.upload; up != nil && p.phase == phasePeer {
		said = append(said, "peer", up.peer, "sent_bytes", up.sent.Load(), "of_bytes", up.size, "waited", now.Sub(up.since).Round(time.Second).String())
	}
	return said
}

const clientLeftMessage = "the client left before its turn was answered; nothing else is tried for it"

// clientLeft ends a turn whose client hung up, and says once what it was waiting for
// (PATCHES §171.7). Whatever came after would be done for nobody, and its log lines
// would name accounts that had no part in the turn.
func (s Server) clientLeft(w http.ResponseWriter, r *http.Request, agentType, sessionID string) bool {
	err := r.Context().Err()
	if err == nil {
		return false
	}
	progress := progressOf(r.Context())
	if cut := progress != nil && progress.cut.Load(); s.Logger != nil && !cut { // cutNow says it
		s.Logger.Info(clientLeftMessage, append([]any{"agent", agentType, "session", sessionID}, progress.waitsFor(time.Now())...)...)
	}
	markTrafficErrorClass(r.Context(), trafficErrorClass(err))
	http.Error(w, "the client left before its turn was answered", http.StatusBadGateway)
	return true
}

func (p *requestProgress) silentFor(now time.Time) time.Duration {
	return now.Sub(time.Unix(0, p.lastByte.Load()))
}

func (p *requestProgress) webSocket() net.Conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hijacked
}

// cutNow ends the request and logs it, once. Its handler has grace to return.
func (p *requestProgress) cutNow(now time.Time, grace time.Duration) {
	if !p.cut.CompareAndSwap(false, true) {
		return
	}
	p.mu.Lock()
	slog.Info(stuckCutMessage,
		"agent", p.agent, "session", p.session, "account", p.account, "phase", string(p.phase),
		"age", now.Sub(p.started).Round(time.Second).String(), "silent", p.silentFor(now).Round(time.Second).String(),
		"bytes_in", p.bytesIn.Load(), "bytes_out", p.bytesOut.Load(),
		"method", p.method, "path", p.path, "remote_addr", p.remote)
	hijacked := p.hijacked
	p.mu.Unlock()
	p.cancel(errRequestStuck)
	if hijacked != nil {
		_ = hijacked.Close()
		return
	}
	if p.http1Conn != nil {
		time.AfterFunc(grace, func() { _ = p.http1Conn.Close() })
	}
}

// requestTable is a Lifecycle's requests in flight.
type requestTable struct {
	mu         sync.Mutex
	stuckAfter time.Duration
	grace      time.Duration
	live       map[*requestProgress]struct{}
	leaving    bool
	watching   bool
	// onlyStuck is closed when the process is leaving and every HTTP request
	// left was cut and has outlived its grace: its handler listens to nothing,
	// and nobody waits for it.
	onlyStuck chan struct{}
}

func (t *requestTable) add(p *requestProgress) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.live[p] = struct{}{}
	t.watchLocked()
}

func (t *requestTable) remove(p *requestProgress) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.live, p)
}

// leave starts cutting stuck requests, for good.
func (t *requestTable) leave() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.leaving = true
	t.watchLocked()
}

func (t *requestTable) watchLocked() {
	if !t.leaving || t.watching || t.stuckAfter <= 0 || len(t.live) == 0 {
		return
	}
	t.watching = true
	go func() {
		ticker := time.NewTicker(min(time.Second, max(t.stuckAfter/10, time.Millisecond)))
		defer ticker.Stop()
		for t.sweep(time.Now()) {
			<-ticker.C
		}
	}()
}

// sweep cuts what is stuck, and reports whether anything is left to watch.
func (t *requestTable) sweep(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.live) == 0 {
		t.watching = false
		return false
	}
	working, abandoned := 0, 0
	for p := range t.live {
		silent := p.silentFor(now)
		if silent >= t.stuckAfter && !p.command {
			p.cutNow(now, t.grace)
		}
		switch {
		case p.webSocket() != nil:
			// Shutdown does not wait for one.
		case p.cut.Load() && silent >= t.stuckAfter+2*t.grace:
			abandoned++
		default:
			working++
		}
	}
	if abandoned > 0 && working == 0 {
		select {
		case <-t.onlyStuck:
		default:
			close(t.onlyStuck)
		}
	}
	return true
}

// OnlyStuckRequests is closed once the process is leaving and nothing it could
// wait for is still being served.
func (l *Lifecycle) OnlyStuckRequests() <-chan struct{} {
	if l == nil {
		return nil
	}
	return l.requests.onlyStuck
}

// TrackRequests watches every request next serves for progress. It wraps the
// whole handler of a listener, so that a request counts from its first byte.
func (l *Lifecycle) TrackRequests(next http.Handler) http.Handler { return l.track(next, false) }

// TrackCommands is TrackRequests for control.sock. A claim by hand may take six silent minutes, and one that is cut may have been
// sent: so the process waits for a command as long as for a turn that still moves.
func (l *Lifecycle) TrackCommands(next http.Handler) http.Handler { return l.track(next, true) }

// Finished is whether a process that leaves has nothing more to answer: each turn, websocket, page and command has ended, or was
// cut and never returns.
func (l *Lifecycle) Finished() bool {
	select {
	case <-l.requests.onlyStuck:
		return true
	default:
	}
	l.requests.mu.Lock()
	defer l.requests.mu.Unlock()
	return len(l.requests.live) == 0
}

func (l *Lifecycle) track(next http.Handler, command bool) http.Handler {
	if l == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		now := time.Now()
		p := &requestProgress{started: now, method: r.Method, path: r.URL.Path, remote: clientRemoteIP(r), cancel: cancel, command: command, phase: phaseReading}
		if r.ProtoMajor == 1 {
			p.http1Conn, _ = ctx.Value(clientConnKey{}).(net.Conn)
		}
		p.lastByte.Store(now.UnixNano())
		r = r.WithContext(context.WithValue(ctx, requestProgressKey{}, p))
		if r.Body == nil || r.Body == http.NoBody {
			p.phase = phaseRouting
		} else {
			r.Body = &progressBody{ReadCloser: r.Body, progress: p, total: &p.bytesIn, atEOF: phaseRouting}
		}
		l.requests.add(p)
		defer l.requests.remove(p)
		writer := &progressWriter{ResponseWriter: w, progress: p, retired: l.Retired()}
		next.ServeHTTP(writer, r)
		if p.cut.Load() {
			writer.finishCut()
		}
	})
}

type clientConnKey struct{}

// ConnContext gives a server's requests their connection (http.Server).
func ConnContext(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, clientConnKey{}, conn)
}

// unusedConnections are the connections that wait for a client's next request, the
// one that has waited longest first.
type unusedConnections struct {
	mu      sync.Mutex
	waiting []unusedConnection
}

type unusedConnection struct {
	net.Conn
	since time.Time
}

// TrackConnection notes since when a connection waits for its next request
// (http.Server's ConnState).
func (l *Lifecycle) TrackConnection(conn net.Conn, state http.ConnState) {
	u := &l.unused
	u.mu.Lock()
	defer u.mu.Unlock()
	u.waiting = slices.DeleteFunc(u.waiting, func(known unusedConnection) bool { return known.Conn == conn })
	if state == http.StateIdle {
		u.waiting = append(u.waiting, unusedConnection{conn, time.Now()})
	}
}

// CloseUnused closes the connections that have waited for their next request that
// long. A client whose answer has only just ended may be sending one.
func (l *Lifecycle) CloseUnused(after time.Duration) {
	u := &l.unused
	u.mu.Lock()
	defer u.mu.Unlock()
	for len(u.waiting) > 0 && time.Since(u.waiting[0].since) >= after {
		_ = u.waiting[0].Close()
		u.waiting = u.waiting[1:]
	}
}

// progressBody counts a body's bytes as they are read.
type progressBody struct {
	io.ReadCloser
	progress *requestProgress
	total    *atomic.Int64
	atEOF    requestPhase
}

func (b *progressBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.progress.moved(n, b.total)
	if errors.Is(err, io.EOF) && b.atEOF != "" {
		b.progress.at(b.atEOF, "")
		b.atEOF = ""
	}
	return n, err
}

// progressWriter counts what the client is sent. Once the request is cut it
// takes nothing more from the handler, whose own answer would blame the client
// or the provider.
type progressWriter struct {
	http.ResponseWriter
	progress *requestProgress
	retired  <-chan struct{}
	started  bool
}

// start is called before an answer's status goes out. One of a retired worker
// ends the connection, so that the client opens its next one to the new worker.
func (w *progressWriter) start() {
	if w.started {
		return
	}
	w.started = true
	select {
	case <-w.retired:
		w.Header().Set("Connection", "close")
	default:
	}
}

func (w *progressWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *progressWriter) WriteHeader(status int) {
	if w.progress.cut.Load() {
		return
	}
	if status >= http.StatusOK {
		w.start()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	if w.progress.cut.Load() {
		return 0, errRequestStuck
	}
	w.start()
	n, err := w.ResponseWriter.Write(p)
	w.progress.moved(n, &w.progress.bytesOut)
	return n, err
}

func (w *progressWriter) Flush() { _ = w.FlushError() }

func (w *progressWriter) FlushError() error {
	if w.progress.cut.Load() {
		return errRequestStuck
	}
	w.start()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *progressWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffered, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	counted := &progressConn{Conn: conn, progress: w.progress}
	w.progress.mu.Lock()
	w.progress.hijacked, w.progress.phase = counted, phaseWebSocketOpen
	w.progress.mu.Unlock()
	return counted, buffered, nil
}

// finishCut answers a cut request once its handler has returned. Both answers
// are ones a client sends again.
func (w *progressWriter) finishCut() {
	if w.progress.webSocket() != nil {
		return
	}
	if w.started {
		panic(http.ErrAbortHandler)
	}
	header := w.ResponseWriter.Header()
	clear(header)
	header.Set("Content-Type", "application/json")
	header.Set("Connection", "close")
	header.Set(subrouterReasonHeader, stuckReason)
	w.ResponseWriter.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(w.ResponseWriter, `{"type":"error","error":{"type":"api_error","message":"subrouter is restarting and this request was stuck; send it again"}}`+"\n")
}

// progressConn counts a hijacked connection's bytes.
type progressConn struct {
	net.Conn
	progress *requestProgress
}

func (c *progressConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.progress.moved(n, &c.progress.bytesIn)
	return n, err
}

func (c *progressConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.progress.moved(n, &c.progress.bytesOut)
	return n, err
}

func newRequestTable() requestTable {
	return requestTable{
		stuckAfter: stuckAfterFrom(os.Getenv(stuckAfterEnv)),
		grace:      cutGrace,
		live:       map[*requestProgress]struct{}{},
		onlyStuck:  make(chan struct{}),
	}
}

// progressTransport watches one physical attempt: the upload, the wait for an
// answer, and the answer's own bytes.
type progressTransport struct {
	base     http.RoundTripper
	progress *requestProgress
}

func (t progressTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.progress.at(phaseProvider, "")
	if req.Body != nil && req.Body != http.NoBody {
		next := *req
		next.Body = &progressBody{ReadCloser: req.Body, progress: t.progress}
		req = &next
	}
	response, err := t.base.RoundTrip(req)
	if err != nil {
		return response, err
	}
	t.progress.at(phaseAnswering, "")
	// The body of a 101 is the connection, and must stay one.
	if response.Body != nil && response.Body != http.NoBody && response.StatusCode != http.StatusSwitchingProtocols {
		response.Body = &progressBody{ReadCloser: response.Body, progress: t.progress}
	}
	return response, nil
}

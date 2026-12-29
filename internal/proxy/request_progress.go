package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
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

// requestPhase is what a request is waiting for.
type requestPhase int

const (
	phaseReading requestPhase = iota
	phaseRouting
	phaseAsking
	phasePeer
	phaseAdmission
	phaseConnecting
	phaseSending
	phaseProvider
	phaseAnswering
	phaseHeld
	phaseWebSocketOpen
	phases
)

// phaseNames is how a line for a person words each phase, and its name in requestProgress.took.
var phaseNames = [phases]struct{ words, short string }{
	phaseReading:       {"reading the request", "body"},
	phaseRouting:       {"choosing an account", "choose"},
	phaseAsking:        {"asking the other boxes", "ask"},
	phasePeer:          {"waiting for a peer's answer", "place"},
	phaseAdmission:     {"waiting for a place on the account", "gate"},
	phaseConnecting:    {"connecting to the provider", "connect"},
	phaseSending:       {"sending the request to the provider", "send"},
	phaseProvider:      {"waiting for the provider's answer", "provider"},
	phaseAnswering:     {"being answered", "held"}, // until the client gets the first byte
	phaseHeld:          {"held for a retry", "retry"},
	phaseWebSocketOpen: {"websocket open", "socket"},
}

func (p requestPhase) String() string { return phaseNames[p].words }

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
	tries    atomic.Int64 // at a provider
	dialed   atomic.Int64 // connections opened for them

	mu       sync.Mutex
	agent    string
	session  string
	account  string
	phase    requestPhase
	since    time.Time             // when that began
	spent    [phases]time.Duration // in each phase before it
	reports  bool                  // to the front of another machine (relay.TookHeader)
	hijacked net.Conn

	// How long this daemon itself has kept the request (keeps), up to since. Whoever judges a new build asks for it (trial.go).
	own     time.Duration
	outside bool // somebody else was asked and has not begun to answer, or has not sent the rest that the request waits for
	errands int  // of others that it waits for
	letDown bool // a provider or a box has said no to it, or nothing
	brokeIt bool // the provider broke its answer off
	begun   bool // the client's answer
	// Answers that nobody had spoiled, and that the client never got; the time that others took for them, and for the last one so far.
	thrown         int
	wasted, others time.Duration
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

// at notes what the request waits for from now on. An empty account keeps the last one.
func (p *requestProgress) at(phase requestPhase, account string) {
	if p != nil {
		p.mu.Lock()
		p.turnTo(phase)
		if account != "" {
			p.account = account
		}
		p.mu.Unlock()
	}
}

// reportsHome: the front of another machine brings this turn, and writes down what it waited for here.
func (p *requestProgress) reportsHome() {
	if p != nil {
		p.mu.Lock()
		p.reports = true
		p.mu.Unlock()
	}
}

// after is at for word that comes from another goroutine and may come late: it counts only
// while the request still waits for was.
func (p *requestProgress) after(was, phase requestPhase) {
	if p != nil {
		p.mu.Lock()
		if p.phase == was {
			p.turnTo(phase)
		}
		p.mu.Unlock()
	}
}

// turnTo wants mu held.
func (p *requestProgress) turnTo(phase requestPhase) {
	if p.phase == phaseAnswering && phase != phaseAnswering {
		p.phase = phaseHeld // that answer was not the client's
		if !p.letDown {
			if p.thrown, p.wasted, p.others = p.thrown+1, p.wasted+p.others, 0; p.thrown > 1 { // it asks again and again for what it had
				p.own, p.wasted = p.own+p.wasted, 0
			}
		}
	}
	now := time.Now()
	p.spent[p.phase] += now.Sub(p.since)
	if p.keeps() {
		p.own += now.Sub(p.since)
	} else {
		p.others += now.Sub(p.since)
	}
	if phase == phaseConnecting {
		p.others = 0
	}
	p.outside = p.outside && phase == p.phase
	p.phase, p.since = phase, now
}

// keeps is whether the request waits for this daemon now and for nobody else. A box and a provider take their time, also a box that is
// asked for an offer while nobody here has room, and so does an account that has none. Between two tries it waits for whoever said no.
// It wants mu held.
func (p *requestProgress) keeps() bool {
	switch p.phase {
	case phaseAsking, phasePeer, phaseAdmission, phaseConnecting, phaseSending, phaseProvider, phaseWebSocketOpen:
		return false
	case phaseHeld:
		return !p.letDown
	}
	return !p.outside && p.errands == 0
}

// kept is how long this daemon itself has kept the request by now.
func (p *requestProgress) kept(now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.keeps() {
		return p.own + now.Sub(p.since)
	}
	return p.own
}

// asks says whether somebody else has the word. That counts until the client's answer begins.
func (p *requestProgress) asks(outside bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.begun && p.outside != outside {
		p.turnTo(p.phase)
		p.outside = outside
	}
}

// errand: the turn waits until a provider has renewed a login, used a saved reset or shown its accounts' usage, from its first word to
// its last, whichever turn has asked for that.
func (p *requestProgress) errand() (done func()) {
	if p == nil {
		return func() {}
	}
	add := func(waits int) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.turnTo(p.phase)
		p.errands += waits
	}
	add(1)
	return func() { add(-1) }
}

// isLetDown: a provider or a box has said no, or nothing, so what comes of the request is not this daemon's doing alone.
func (p *requestProgress) isLetDown() {
	if p != nil {
		p.mu.Lock()
		p.letDown = true
		p.mu.Unlock()
	}
}

// answers says where the time to the first byte went, as the answer to the client begins: to
// the front of another machine in the head, and in the log for a turn that a provider has
// answered on this machine.
func (p *requestProgress) answers(status int, header http.Header) {
	p.mu.Lock()
	defer p.mu.Unlock()
	served := p.phase == phaseAnswering
	p.turnTo(p.phase)
	p.begun = true
	switch {
	case p.reports:
		header.Set(relay.TookHeader, p.took())
	case served:
		slog.Info("turn times", "agent", p.agent, "session", p.session, "path", p.path, "status", status,
			"first_ms", p.since.Sub(p.started).Milliseconds(), "bytes", p.bytesIn.Load(), "took", p.took())
	}
}

// took is the time in each phase that had some, in milliseconds: "body=180 choose=2 provider=1240".
// It wants mu held.
func (p *requestProgress) took() string {
	var out strings.Builder
	for phase, spent := range p.spent {
		if ms := spent.Round(time.Millisecond).Milliseconds(); ms > 0 {
			fmt.Fprintf(&out, "%s=%d ", phaseNames[phase].short, ms)
		}
	}
	if tries := p.tries.Load(); tries > 1 {
		fmt.Fprintf(&out, "tries=%d ", tries)
	}
	if dialed := p.dialed.Load(); dialed > 0 {
		fmt.Fprintf(&out, "dialed=%d ", dialed)
	}
	return strings.TrimSpace(out.String())
}

// waitsFor is what the request waits for, for a log line.
func (p *requestProgress) waitsFor(now time.Time) []any {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return []any{"phase", p.phase.String(), "account", p.account, "age", now.Sub(p.started).Round(time.Second).String()}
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
		"agent", p.agent, "session", p.session, "account", p.account, "phase", p.phase.String(),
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
		p := &requestProgress{started: now, method: r.Method, path: r.URL.Path, remote: clientRemoteIP(r), cancel: cancel, command: command, since: now}
		if r.ProtoMajor == 1 {
			p.http1Conn, _ = ctx.Value(clientConnKey{}).(net.Conn)
		}
		p.lastByte.Store(now.UnixNano())
		r = r.WithContext(context.WithValue(ctx, requestProgressKey{}, p))
		if r.Body == nil || r.Body == http.NoBody {
			p.phase = phaseRouting
		} else {
			r.Body = &progressBody{ReadCloser: r.Body, progress: p, total: &p.bytesIn, awaited: true}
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
	awaited  bool // it is the client's, for which the request waits (phaseReading)
	answer   bool // it is a provider's
}

func (b *progressBody) Read(p []byte) (int, error) {
	if b.answer || b.awaited { // some answers are held until their first content, for which the model may think for minutes
		b.progress.asks(true)
	}
	n, err := b.ReadCloser.Read(p)
	b.progress.moved(n, b.total)
	if b.answer || b.awaited {
		b.progress.asks(false)
	}
	switch {
	case b.awaited && errors.Is(err, io.EOF):
		b.progress.after(phaseReading, phaseRouting)
	case b.answer && err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded): // those two are this side's
		b.progress.mu.Lock()
		b.progress.brokeIt = true
		b.progress.mu.Unlock()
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
func (w *progressWriter) start(status int) {
	if w.started {
		return
	}
	w.started = true
	w.progress.answers(status, w.Header())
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
		w.start(status)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	if w.progress.cut.Load() {
		return 0, errRequestStuck
	}
	w.start(http.StatusOK)
	n, err := w.ResponseWriter.Write(p)
	w.progress.moved(n, &w.progress.bytesOut)
	return n, err
}

func (w *progressWriter) Flush() { _ = w.FlushError() }

func (w *progressWriter) FlushError() error {
	if w.progress.cut.Load() {
		return errRequestStuck
	}
	w.start(http.StatusOK)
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

// progressTransport watches one physical attempt: the connection, the upload, the wait
// for an answer, and the answer's own bytes.
type progressTransport struct {
	base     http.RoundTripper
	progress *requestProgress
}

func (t progressTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.progress.tries.Add(1)
	t.progress.at(phaseConnecting, "")
	next := req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(got httptrace.GotConnInfo) {
			if t.progress.after(phaseConnecting, phaseSending); !got.Reused {
				t.progress.dialed.Add(1)
			}
		},
		WroteRequest: func(httptrace.WroteRequestInfo) { t.progress.after(phaseSending, phaseProvider) },
	}))
	if req.Body != nil && req.Body != http.NoBody {
		next.Body = &progressBody{ReadCloser: req.Body, progress: t.progress}
	}
	response, err := t.base.RoundTrip(next)
	if err != nil {
		if req.Context().Err() == nil {
			t.progress.isLetDown()
			t.progress.at(phaseHeld, "")
		}
		return response, err
	}
	t.progress.at(phaseAnswering, "")
	if response.StatusCode >= http.StatusBadRequest {
		t.progress.isLetDown()
	}
	// The body of a 101 is the connection, and must stay one.
	if response.Body != nil && response.Body != http.NoBody && response.StatusCode != http.StatusSwitchingProtocols {
		response.Body = &progressBody{ReadCloser: response.Body, progress: t.progress, answer: true}
	}
	return response, nil
}

// watched is base with the request of ctx watched on it (progressTransport).
func watched(ctx context.Context, base http.RoundTripper) http.RoundTripper {
	if progress := progressOf(ctx); progress != nil {
		return progressTransport{base: base, progress: progress}
	}
	return base
}

package proxy

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/buildversion"
)

// trafficErrorClass reduces transport errors to a stable report label.
func trafficErrorClass(err error) string {
	if errors.Is(err, context.Canceled) {
		return "context_canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context_deadline"
	}
	return "proxy_error"
}

// TrafficStats counts client request outcomes for this worker process.
//
// A release that answers /_subrouter/health but breaks routing passes every
// readiness check, and only the outcome rates of real traffic show it. The
// counters never reset, so a reader derives rates as count / (now - started_at)
// and compares one generation with the next. What each failure was stands in
// error-events.jsonl.
type TrafficStats struct {
	startedUnix atomic.Int64

	requests    atomic.Uint64
	responses2x atomic.Uint64
	responses4x atomic.Uint64
	responses5x atomic.Uint64
	sentOn      atomic.Uint64
	responseOth atomic.Uint64
	proxy5xx    atomic.Uint64
	upstream5xx atomic.Uint64
	// clientAborts counts proxy-generated 5xx written after the client had
	// already gone; they are in no response class.
	clientAborts atomic.Uint64
	turns        turnBook
	versionsMu   sync.Mutex
	versions     map[string]uint64
	accountsMu   sync.Mutex
	accounts     map[accountCount]uint64 // for MetricsPath
}

// ClientVersionHeader is the build of the sr that sent a request, which a host of several people counts to see who still has an old
// one. No provider gets it.
const ClientVersionHeader = "X-Subrouter-Client-Version"

// clientVersionsCounted bounds the versions, since any client can name one. Later ones count as "other".
const clientVersionsCounted = 64

// NormalizeClientVersion is value if a build version can look like that, else "".
func NormalizeClientVersion(value string) string {
	value = strings.TrimSpace(value)
	strange := func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-+", r))
	}
	if len(value) > 48 || strings.ContainsFunc(value, strange) || value == "unknown" || value == "other" {
		return ""
	}
	return value
}

func (t *TrafficStats) sentBy(version string) {
	version = cmp.Or(NormalizeClientVersion(version), "unknown")
	t.versionsMu.Lock()
	defer t.versionsMu.Unlock()
	if t.versions == nil {
		t.versions = map[string]uint64{}
	}
	if _, known := t.versions[version]; !known && len(t.versions) >= clientVersionsCounted {
		version = "other"
	}
	t.versions[version]++
}

// NewTrafficStats returns counters whose rate window starts at now.
func NewTrafficStats(now time.Time) *TrafficStats {
	stats := &TrafficStats{}
	stats.startedUnix.Store(now.Unix())
	return stats
}

// TrafficSnapshot is the /_subrouter/traffic payload.
type TrafficSnapshot struct {
	StartedAt     string         `json:"started_at,omitempty"`
	UptimeSeconds int64          `json:"uptime_seconds"`
	Version       string         `json:"version"`
	Requests      uint64         `json:"requests"`
	Responses     TrafficByClass `json:"responses"`
	Proxy5xx      uint64         `json:"proxy_5xx"`
	Upstream5xx   uint64         `json:"upstream_5xx"`
	// ClientAborts is requests the client cancelled before subrouter could
	// answer; the error the proxy then writes reaches nobody and is not a
	// proxy failure.
	ClientAborts uint64 `json:"client_aborts"`
	// ClientVersions is the requests by ClientVersionHeader. "unknown" is a
	// client that is no sr, or an old one.
	ClientVersions map[string]uint64     `json:"client_versions,omitempty"`
	Streams        StreamDropSummary     `json:"stream_drops"`
	Admission      admissionSnapshot     `json:"admission,omitempty"`
	CodexCapacity  *codexCapacityTraffic `json:"codex_capacity,omitempty"`
}

// TrafficByClass groups completed responses by status class.
type TrafficByClass struct {
	Class2xx uint64 `json:"2xx"`
	Class4xx uint64 `json:"4xx"`
	Class5xx uint64 `json:"5xx"`
	Other    uint64 `json:"other"`
	// SentOn is turns whose front was told which box answers them (sentOn).
	SentOn uint64 `json:"sent_on"`
}

// StreamDropSummary repeats the stream drop counts that matter for a bake.
type StreamDropSummary struct {
	Proxy uint64 `json:"proxy"`
	Total uint64 `json:"total"`
}

// Snapshot reads the counters. drops may be nil.
func (t *TrafficStats) Snapshot(drops *StreamDropStats, now time.Time) TrafficSnapshot {
	snapshot := TrafficSnapshot{Version: buildversion.Version()}
	streams := drops.Snapshot()
	snapshot.Streams = StreamDropSummary{Proxy: streams.Proxy, Total: streams.Total}
	if t == nil {
		return snapshot
	}
	if started := t.startedUnix.Load(); started != 0 {
		snapshot.StartedAt = time.Unix(started, 0).UTC().Format(time.RFC3339)
		if uptime := now.Unix() - started; uptime > 0 {
			snapshot.UptimeSeconds = uptime
		}
	}
	snapshot.Requests = t.requests.Load()
	snapshot.Responses = TrafficByClass{
		Class2xx: t.responses2x.Load(),
		Class4xx: t.responses4x.Load(),
		Class5xx: t.responses5x.Load(),
		Other:    t.responseOth.Load(),
		SentOn:   t.sentOn.Load(),
	}
	snapshot.Proxy5xx = t.proxy5xx.Load()
	snapshot.Upstream5xx = t.upstream5xx.Load()
	snapshot.ClientAborts = t.clientAborts.Load()
	t.versionsMu.Lock()
	defer t.versionsMu.Unlock()
	snapshot.ClientVersions = maps.Clone(t.versions)
	return snapshot
}

func (t *TrafficStats) observe(status int, header http.Header, upstream bool) {
	switch {
	case sentOn(status, header):
		t.sentOn.Add(1)
	case status >= 200 && status < 300:
		t.responses2x.Add(1)
	case status >= 400 && status < 500:
		t.responses4x.Add(1)
	case status >= 500 && status < 600:
		t.responses5x.Add(1)
		if upstream {
			t.upstream5xx.Add(1)
		} else {
			t.proxy5xx.Add(1)
		}
	default:
		t.responseOth.Add(1)
	}
}

type trafficRecordKey struct{}

// trafficRecord is the per-request state the counting middleware shares with
// the handlers below it through the request context.
type trafficRecord struct {
	// upstream is true when the status being written was passed through from
	// an upstream response rather than generated by subrouter itself.
	upstream atomic.Bool
	// websocketUpgraded records a completed handshake written directly to the
	// hijacked connection, bypassing ResponseWriter.WriteHeader.
	websocketUpgraded atomic.Bool
	stats             *TrafficStats

	// What a trial goes by (trial.go): whose request it is, since when, how long the daemon itself has kept it, whether a box's answer
	// goes to the client as it is, and what was noted when the answer began.
	caller   Caller
	came     time.Time
	progress *requestProgress
	passedOn atomic.Bool
	begun    outcome
	open     bool // that is not counted yet (Caller.badly)
	carried  bool // it is a socket, and its gate counts what becomes of each turn on it
}

// trafficRecordOf is nil for a request that nobody counts.
func trafficRecordOf(ctx context.Context) *trafficRecord {
	record, _ := ctx.Value(trafficRecordKey{}).(*trafficRecord)
	return record
}

// markTrafficPassedOn says that the answer is a box's.
func markTrafficPassedOn(ctx context.Context) {
	if record, ok := ctx.Value(trafficRecordKey{}).(*trafficRecord); ok {
		record.passedOn.Store(true)
	}
}

// markUpstreamResponse records that the response about to be written carries
// the upstream's status. Every path that copies an upstream status to the
// client calls it; any 5xx written without it counts as proxy-generated.
func markUpstreamResponse(ctx context.Context, upstream bool) {
	if record, ok := ctx.Value(trafficRecordKey{}).(*trafficRecord); ok {
		record.upstream.Store(upstream)
	}
}

// markWebSocketUpgraded must be called only after the client upgrade succeeds.
// Hijacking alone does not imply a successful WebSocket handshake.
func markWebSocketUpgraded(ctx context.Context) {
	if record, ok := ctx.Value(trafficRecordKey{}).(*trafficRecord); ok {
		record.websocketUpgraded.Store(true)
		record.stats.turns.forget(record)
	}
}

// trafficCounted wraps next so each non-control request is counted once. Claude Code
// asks HEAD / without a login each time that it starts, and its 401 is no refused turn:
// 5,000 new chats read as 5,000 refusals (2026-12-26).
func (t *TrafficStats) trafficCounted(next http.Handler) http.Handler {
	if t == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_subrouter/") || r.URL.Path == "/_subrouter" || baseURLProbeRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		if _, counted := r.Context().Value(trafficRecordKey{}).(*trafficRecord); counted {
			next.ServeHTTP(w, r)
			return
		}
		r, record := newTrafficRecord(t, r)
		t.requests.Add(1)
		t.sentBy(r.Header.Get(ClientVersionHeader))
		t.turns.asked(record)
		writer := &trafficResponseWriter{ResponseWriter: w}
		defer func() {
			recovered := recover()
			status := writer.status
			if status == 0 {
				if record.websocketUpgraded.Load() {
					status = http.StatusSwitchingProtocols
				} else if recovered != nil {
					status = http.StatusInternalServerError
				} else {
					// net/http sends 200 for a handler that wrote nothing.
					status = http.StatusOK
				}
			}
			switch {
			case status >= 500 && !writer.upstream && errors.Is(r.Context().Err(), context.Canceled):
				// The client hung up first; the proxy's error went nowhere.
				t.turns.begins(record, 0, nil)
				t.clientAborts.Add(1)
			default:
				t.turns.begins(record, status, writer.Header())
				t.observe(status, writer.Header(), writer.upstream)
				t.turns.ends(record, record.ending(recovered != nil, r.Context().Err() != nil))
			}
			if recovered != nil {
				panic(recovered)
			}
		}()
		writer.record = record
		// Whatever the daemon asks for a request, of whomever: a login's renewal too.
		ctx := httptrace.WithClientTrace(context.WithValue(r.Context(), trafficRecordKey{}, record), &httptrace.ClientTrace{
			GetConn: func(string) { record.progress.asks(true) }, GotFirstResponseByte: func() { record.progress.asks(false) }})
		next.ServeHTTP(writer, r.WithContext(ctx))
	})
}

// trafficResponseWriter captures the first status written. It forwards Flush
// and exposes Unwrap so http.ResponseController reaches the underlying writer.
// Gorilla's websocket upgrader checks http.Hijacker directly, so that interface
// must also be preserved explicitly.
type trafficResponseWriter struct {
	http.ResponseWriter
	record   *trafficRecord
	status   int
	upstream bool
}

func (w *trafficResponseWriter) WriteHeader(status int) {
	if w.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		w.begins(status)
	}
	w.ResponseWriter.WriteHeader(status)
}

// markImplicitOK records the 200 net/http sends when a handler writes or
// flushes before calling WriteHeader.
func (w *trafficResponseWriter) markImplicitOK() {
	if w.status == 0 {
		w.begins(http.StatusOK)
	}
}

func (w *trafficResponseWriter) begins(status int) {
	w.status = status
	w.upstream = w.record != nil && w.record.upstream.Load()
	if w.record != nil && (status < 500 || w.upstream) { // whether the router's own 5xx reached anybody is known at the end
		w.record.stats.turns.begins(w.record, status, w.Header())
	}
}

func (w *trafficResponseWriter) Write(body []byte) (int, error) {
	w.markImplicitOK()
	return w.ResponseWriter.Write(body)
}

func (w *trafficResponseWriter) Flush() {
	_ = w.FlushError()
}

// FlushError lets ResponseController propagate streaming write failures.
func (w *trafficResponseWriter) FlushError() error {
	// An unsupported flush commits nothing, so a later WriteHeader still decides
	// the status. Any other result may have committed an implicit 200.
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if !errors.Is(err, http.ErrNotSupported) {
		w.markImplicitOK()
	}
	return err
}

func (w *trafficResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *trafficResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// handleTraffic reports request outcome counts for this worker process: counts
// only, for an admin, which a loopback caller is whose Host names this machine
// (PATCHES §120). A router box publishes its private listener through a relay that
// connects from loopback with the public Host, and must not hand them to anybody.
func (s Server) handleTraffic(w http.ResponseWriter, _ *http.Request) {
	snapshot := s.Traffic.Snapshot(s.StreamDrops, time.Now())
	if s.admission != nil {
		snapshot.Admission = s.admission.snapshot()
	}
	snapshot.CodexCapacity = s.codexCapacityTraffic()
	writeJSON(w, snapshot)
}

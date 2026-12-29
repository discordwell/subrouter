package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/gorilla/websocket"
)

// unwrapOnlyTrafficWriter models middleware that exposes ResponseController
// unwrapping without implementing http.Hijacker itself.
type unwrapOnlyTrafficWriter struct {
	http.ResponseWriter
}

func (w unwrapOnlyTrafficWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type failedTrafficHijacker struct {
	http.ResponseWriter
	err error
}

func (w failedTrafficHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, w.err
}

func TestTrafficCountedPreservesWebSocketUpgrade(t *testing.T) {
	for _, nested := range []bool{false, true} {
		name := "direct"
		if nested {
			name = "nested_unwrap_only_writers"
		}
		t.Run(name, func(t *testing.T) {
			stats := NewTrafficStats(time.Now())
			done := make(chan struct{})
			handler := stats.trafficCounted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade through traffic middleware: %v", err)
					return
				}
				defer conn.Close()
				if err := conn.WriteMessage(websocket.TextMessage, []byte("OK")); err != nil {
					t.Errorf("write websocket message: %v", err)
				}
			}))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if nested {
					w = unwrapOnlyTrafficWriter{unwrapOnlyTrafficWriter{w}}
				}
				handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
			if err != nil {
				t.Fatalf("dial through traffic middleware: %v", err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, message, err := conn.ReadMessage()
			if err != nil || string(message) != "OK" {
				t.Fatalf("websocket message = %q, error = %v", message, err)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("websocket handler did not finish")
			}
		})
	}
}

type failedTrafficFlusher struct {
	http.ResponseWriter
	err error
}

func (w failedTrafficFlusher) FlushError() error { return w.err }

// A writer with neither Flush nor FlushError, as opposed to ResponseRecorder.
type unsupportedTrafficFlusher struct{ http.ResponseWriter }

// The relay has to see that a stream broke, and the upgrade that a connection cannot be taken
// over, also behind a writer that only unwraps.
func TestTrafficResponseWriterPreservesErrors(t *testing.T) {
	hijackErr := errors.New("underlying hijack failed")
	for name, test := range map[string]struct {
		writer http.ResponseWriter
		want   error
	}{
		"hijack_unsupported":             {httptest.NewRecorder(), http.ErrNotSupported},
		"hijack_underlying_error":        {failedTrafficHijacker{httptest.NewRecorder(), hijackErr}, hijackErr},
		"hijack_nested_underlying_error": {unwrapOnlyTrafficWriter{failedTrafficHijacker{httptest.NewRecorder(), hijackErr}}, hijackErr},
	} {
		t.Run(name, func(t *testing.T) {
			writer := &trafficResponseWriter{ResponseWriter: test.writer}
			if conn, _, err := writer.Hijack(); !errors.Is(err, test.want) || conn != nil || writer.status != 0 {
				t.Fatalf("Hijack gives %v and %v and records status %d, want %v and no status", conn, err, writer.status, test.want)
			}
		})
	}
	flushErr := errors.New("stream connection reset")
	for _, test := range []struct {
		name   string
		writer http.ResponseWriter
		want   error
	}{
		{"unsupported", unsupportedTrafficFlusher{httptest.NewRecorder()}, http.ErrNotSupported},
		{"underlying_error", failedTrafficFlusher{httptest.NewRecorder(), flushErr}, flushErr},
		{"nested_underlying_error", unwrapOnlyTrafficWriter{failedTrafficFlusher{httptest.NewRecorder(), flushErr}}, flushErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := &trafficResponseWriter{ResponseWriter: test.writer}
			if err := http.NewResponseController(writer).Flush(); !errors.Is(err, test.want) {
				t.Fatalf("ResponseController.Flush error = %v, want %v", err, test.want)
			}
			if test.want == http.ErrNotSupported && writer.status != 0 {
				t.Fatalf("unsupported flush recorded status %d", writer.status)
			}
		})
	}
	t.Run("legacy_flusher", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		writer := &trafficResponseWriter{ResponseWriter: recorder}
		var flusher http.Flusher = writer
		flusher.Flush()
		if !recorder.Flushed || writer.status != http.StatusOK {
			t.Fatalf("legacy Flush: flushed=%v status=%d", recorder.Flushed, writer.status)
		}
	})
}

func trafficSnapshotFrom(t *testing.T, handler http.Handler) TrafficSnapshot {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/_subrouter/traffic", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("traffic status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var snapshot TrafficSnapshot
	if err := json.Unmarshal(recorder.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("decode traffic: %v (%s)", err, recorder.Body.String())
	}
	return snapshot
}

func TestTrafficCountsClassifyUpstreamAndProxyFailures(t *testing.T) {
	var status int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()

	server := opencodeProviderTestServer(t, accounts.Account{
		ID:       "kimi:main",
		Provider: accounts.ProviderKimi,
		AuthMode: accounts.AuthModeAPIKey,
		Token:    "kimi-token",
	}, accounts.ProviderKimi, upstream.URL+"/coding/v1")
	server.Traffic = NewTrafficStats(time.Now().Add(-time.Minute))
	server.StreamDrops = &StreamDropStats{}
	server.StreamDrops.Observe("proxy", time.Now())
	handler := server.Handler()

	send := func() int {
		t.Helper()
		request := requestFromHere(http.MethodGet, "/kimi/models", nil)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}
	for _, want := range []int{http.StatusOK, http.StatusBadRequest, http.StatusServiceUnavailable} {
		status = want
		if got := send(); got != want {
			t.Fatalf("status = %d, want upstream %d passed through", got, want)
		}
	}
	// Control traffic is not client traffic.
	for _, path := range []string{"/_subrouter/health", "/_subrouter/stream-stats"} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.RemoteAddr = "127.0.0.1:4321"
		handler.ServeHTTP(recorder, request)
	}
	// A dead upstream is subrouter's own 502.
	upstream.Close()
	if got := send(); got < 500 {
		t.Fatalf("dead upstream status = %d, want a 5xx", got)
	}

	got := trafficSnapshotFrom(t, handler)
	if got.Requests != 4 {
		t.Fatalf("requests = %d, want 4 (control paths excluded): %+v", got.Requests, got)
	}
	if got.Responses.Class2xx != 1 || got.Responses.Class4xx != 1 || got.Responses.Class5xx != 2 {
		t.Fatalf("responses = %+v, want 1/1/2", got.Responses)
	}
	if got.Upstream5xx != 1 || got.Proxy5xx != 1 {
		t.Fatalf("upstream_5xx = %d proxy_5xx = %d, want 1 and 1", got.Upstream5xx, got.Proxy5xx)
	}
	if got.Streams.Proxy != 1 {
		t.Fatalf("stream proxy drops = %d, want 1", got.Streams.Proxy)
	}
	if got.StartedAt == "" || got.UptimeSeconds < 59 || got.Version == "" {
		t.Fatalf("started_at/uptime/version missing: %+v", got)
	}
}

// A client that hangs up mid-request leaves the proxy writing a 502 to nobody. That is the
// client's doing: counting it as proxy_5xx aborted canaries (v0.1.151, v0.1.173). What the
// provider answered is the provider's, whoever has left.
func TestTrafficCountsWhoseFailureItWas(t *testing.T) {
	fails := func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "failed", http.StatusBadGateway) }
	passesOn := func(w http.ResponseWriter, r *http.Request) { markUpstreamResponse(r.Context(), true); fails(w, r) }
	for name, test := range map[string]struct {
		handler http.HandlerFunc
		left    bool // the client has hung up
		want    TrafficSnapshot
	}{
		"its own":                          {fails, false, TrafficSnapshot{Proxy5xx: 1, Responses: TrafficByClass{Class5xx: 1}}},
		"its own, to a client that left":   {fails, true, TrafficSnapshot{ClientAborts: 1}},
		"the provider's":                   {passesOn, false, TrafficSnapshot{Upstream5xx: 1, Responses: TrafficByClass{Class5xx: 1}}},
		"the provider's, to one that left": {passesOn, true, TrafficSnapshot{Upstream5xx: 1, Responses: TrafficByClass{Class5xx: 1}}},
		"an answer without a status":       {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }, false, TrafficSnapshot{Responses: TrafficByClass{Class2xx: 1}}},
		"a stream that only flushed":       {func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush() }, false, TrafficSnapshot{Responses: TrafficByClass{Class2xx: 1}}},
		"a panic":                          {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, false, TrafficSnapshot{Proxy5xx: 1, Responses: TrafficByClass{Class5xx: 1}}},
		"a panic on a socket that was open": {func(_ http.ResponseWriter, r *http.Request) {
			markWebSocketUpgraded(r.Context())
			panic(http.ErrAbortHandler)
		}, false, TrafficSnapshot{Responses: TrafficByClass{Other: 1}}},
	} {
		t.Run(name, func(t *testing.T) {
			stats := NewTrafficStats(time.Now())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.left {
				cancel()
			}
			func() {
				defer func() { _ = recover() }()
				stats.trafficCounted(test.handler).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx))
			}()
			got := stats.Snapshot(nil, time.Now())
			if got.Requests != 1 || got.Responses != test.want.Responses || got.Proxy5xx != test.want.Proxy5xx || got.Upstream5xx != test.want.Upstream5xx || got.ClientAborts != test.want.ClientAborts {
				t.Fatalf("counted %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestTrafficCountsNoCheckThatAStartingAgentMakes(t *testing.T) {
	stats := NewTrafficStats(time.Now())
	refuses := stats.trafficCounted(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	for _, request := range []*http.Request{httptest.NewRequest(http.MethodHead, "/", nil), httptest.NewRequest(http.MethodPost, "/v1/messages", nil)} {
		refuses.ServeHTTP(httptest.NewRecorder(), request)
	}
	if got := stats.Snapshot(nil, time.Now()); got.Requests != 1 || got.Responses.Class4xx != 1 {
		t.Errorf("a check and a refused turn count as %d requests and %d refusals, want one of each", got.Requests, got.Responses.Class4xx)
	}
}

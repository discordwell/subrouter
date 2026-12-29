package proxy

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// regionProxy is one regional egress in front of that region's own pool.
// Plain proxied HTTP requests are forwarded to the pool with the region
// stamped in codexEgressHeader; CONNECT (how a websocket goes through a
// proxy) is tunnelled straight to the pool, whatever host it names.
func regionProxy(t *testing.T, name string, pool *url.URL, calls *atomic.Int32) *url.URL {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == http.MethodConnect {
			upstream, err := net.Dial("tcp", pool.Host)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				_ = upstream.Close()
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			client, buffered, err := hijacker.Hijack()
			if err != nil {
				_ = upstream.Close()
				return
			}
			go func() {
				defer upstream.Close()
				defer client.Close()
				if buffered.Reader.Buffered() > 0 {
					peek, _ := buffered.Reader.Peek(buffered.Reader.Buffered())
					_, _ = upstream.Write(peek)
				}
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(upstream, client); done <- struct{}{} }()
				go func() { _, _ = io.Copy(client, upstream); done <- struct{}{} }()
				<-done
			}()
			return
		}
		target := *r.URL
		target.Scheme, target.Host = pool.Scheme, pool.Host
		forward, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		forward.Header = r.Header.Clone()
		forward.Header.Set(codexEgressHeader, name)
		response, err := http.DefaultTransport.RoundTrip(forward)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for key, values := range response.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	t.Cleanup(server.Close)
	parsed, _ := url.Parse(server.URL)
	return parsed
}

// regionPool is one region's Codex backend: it serves HTTP turns and
// websocket turns, failing or completing each as fail says.
type regionPool struct {
	name    string
	fail    func() bool
	http    atomic.Int32
	creates atomic.Int32
	server  *httptest.Server
	url     *url.URL
	sawTest atomic.Bool
}

func newRegionPool(t *testing.T, name string, fail func() bool) *regionPool {
	t.Helper()
	pool := &regionPool{name: name, fail: fail}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	pool.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(codexFaultHeader) != "" {
			pool.sawTest.Store(true)
		}
		if websocket.IsWebSocketUpgrade(r) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				_, _, err := conn.ReadMessage()
				if err != nil {
					return
				}
				pool.creates.Add(1)
				if pool.fail() {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(turnRetryCapacityFailure))
					continue
				}
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"served-from-`+name+`"}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(turnRetryCompleted))
			}
		}
		pool.http.Add(1)
		if pool.fail() {
			codexEgressWriteOverloaded(w)
			return
		}
		codexEgressWriteCompleted(w, name)
	}))
	t.Cleanup(pool.server.Close)
	pool.url, _ = url.Parse(pool.server.URL)
	return pool
}

func always(v bool) func() bool { return func() bool { return v } }

type regionRig struct {
	local   *regionPool
	regions []*regionPool
	calls   []*atomic.Int32
	server  Server
}

func newRegionRig(t *testing.T, local *regionPool, regions ...*regionPool) *regionRig {
	t.Helper()
	rig := &regionRig{local: local, regions: regions}
	proxies := make([]*url.URL, 0, len(regions))
	for _, region := range regions {
		calls := &atomic.Int32{}
		rig.calls = append(rig.calls, calls)
		proxies = append(proxies, regionProxy(t, region.name, region.url, calls))
	}
	rig.server = codexEgressServer(t, local.url, proxies, 1)
	rig.server.CodexEgress.PinStorePath = ""
	return rig
}

// The same-account capacity ladder replays out of another region: the
// local pool refuses, the very next attempt leaves through an egress, and
// the request is absorbed without the egress fallback layer ever running.
func TestCodexRegionsLadderRotatesRegion(t *testing.T) {
	for _, path := range []string{"/responses", "/backend-api/codex/responses"} {
		local := newRegionPool(t, "local", always(true))
		fra := newRegionPool(t, "fra", always(false))
		rig := newRegionRig(t, local, fra)
		rig.server.CodexOverloadFailover = &CodexOverloadFailoverConfig{}
		status, body, _ := postRegionTurn(t, newProxyTestServer(t, rig.server.Handler()).URL+path, "")
		if status != http.StatusOK || !strings.Contains(body, "served-from-fra") || local.http.Load() != 1 || fra.http.Load() != 1 {
			t.Errorf("%s: status=%d body=%s after local=%d fra=%d, want the Frankfurt stream after one attempt each", path, status, body, local.http.Load(), fra.http.Load())
		}
	}
}

// postRegionTurn sends a turn, with a test fault unless it is "", and says which region answered.
func postRegionTurn(t *testing.T, at, fault string) (status int, body, region string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, at, strings.NewReader(`{"model":"gpt-6-astra","session_id":"region-turn","input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if fault != "" {
		req.Header.Set(codexFaultHeader, fault)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	got, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(got), response.Header.Get(codexRegionHeader)
}

// The test fault is honored only when enabled, and only from loopback; it
// never reaches upstream either way.
func TestCodexRegionsFaultInjection(t *testing.T) {
	local := newRegionPool(t, "local", always(false))
	fra := newRegionPool(t, "fra", always(false))
	off, on := newRegionRig(t, local, fra), newRegionRig(t, local, fra)
	on.server.CodexFaultInjection = true
	frankfurt := on.server.CodexEgress.Proxies[0].Host
	for _, c := range []struct {
		name, fault, body string
		rig               *regionRig
		local, fra        int32 // turns that each has had by then
	}{
		{"off", "capacity=local", "served-from-local", off, 1, 0},
		{"on", "capacity=local", "served-from-fra", on, 1, 1},
		{"on, every region", "capacity=local," + frankfurt, "", on, 1, 1},
	} {
		status, body, region := postRegionTurn(t, newProxyTestServer(t, c.rig.server.Handler()).URL+"/responses", c.fault)
		if (status == http.StatusOK) != (c.body != "") || !strings.Contains(body, c.body) || local.http.Load() != c.local || fra.http.Load() != c.fra {
			t.Errorf("%s: status=%d body=%s after local=%d fra=%d, want %q after %d and %d", c.name, status, body, local.http.Load(), fra.http.Load(), c.body, c.local, c.fra)
		}
		if c.body == "served-from-fra" && region != frankfurt {
			t.Errorf("%s=%q, want the Frankfurt proxy", codexRegionHeader, region)
		}
	}
	if local.sawTest.Load() || fra.sawTest.Load() {
		t.Error("the test fault header reached upstream")
	}
}

// noTurnRetryDelay removes the region retry's backoff. It and the turn
// fixtures below are upstream's, from its codex_websocket_turn_retry_test.go,
// whose autonomous tests (#505) this fork does not carry.
func noTurnRetryDelay(int) time.Duration { return 0 }

const (
	turnRetryCapacityFailure = `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"Selected model is at capacity."}}}`
	turnRetryCompleted       = `{"type":"response.completed","response":{"id":"resp_ok"}}`
)

func dialRegionWebSocket(t *testing.T, proxyURL, session string) *websocket.Conn {
	t.Helper()
	header := http.Header{"X-Subrouter-Session": []string{session}}
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(proxyURL, "http")+"/responses", header)
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("dial: %v (status %d)", err, status)
	}
	_ = response.Body.Close()
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readRegionTurn(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	var got []string
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("client read after %q: %v", got, err)
		}
		got = append(got, string(body))
		if strings.Contains(string(body), "response.failed") {
			t.Fatalf("client received failure event %q", body)
		}
		if strings.Contains(string(body), "response.completed") {
			return strings.Join(got, "\n")
		}
	}
}

// A session the HTTP path pinned to an egress used to be refused with 426;
// its websocket now dials through that egress.
func TestCodexRegionsPinnedSessionWebSocketDialsThroughEgress(t *testing.T) {
	local := newRegionPool(t, "local", always(true))
	fra := newRegionPool(t, "fra", always(false))
	rig := newRegionRig(t, local, fra)
	proxy := newProxyTestServer(t, rig.server.Handler())

	if status, body := codexEgressPost(t, proxy.URL, "pinned-ws"); status != http.StatusOK || !strings.Contains(body, "served-from-fra") {
		t.Fatalf("http turn status=%d body=%s, want Frankfurt", status, body)
	}
	conn := dialRegionWebSocket(t, proxy.URL, "pinned-ws")
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	if turn := readRegionTurn(t, conn); !strings.Contains(turn, "served-from-fra") {
		t.Fatalf("turn=%s, want it served from Frankfurt", turn)
	}
	if local.creates.Load() != 0 {
		t.Fatalf("local websocket creates=%d, want none", local.creates.Load())
	}
}

// A session that left local only because local was cooling is not pinned:
// once local recovers, its next turn is served at home again.
func TestCodexRegionsSessionReturnsHomeAfterCooldown(t *testing.T) {
	var localDown atomic.Bool
	localDown.Store(true)
	local := newRegionPool(t, "local", localDown.Load)
	fra := newRegionPool(t, "fra", always(false))
	rig := newRegionRig(t, local, fra)
	var mu sync.Mutex
	now := time.Now()
	rig.server.codexRegions = newCodexRegionHealth(rig.server.CodexEgress)
	rig.server.codexRegions.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	proxy := httptest.NewServer(rig.server.Handler())
	defer proxy.Close()

	// Another session's failure puts local in cooldown.
	_, _ = codexEgressPost(t, proxy.URL, "other-session")
	if status, body := codexEgressPost(t, proxy.URL, "home-1"); status != http.StatusOK || !strings.Contains(body, "served-from-fra") {
		t.Fatalf("while cooling: status=%d body=%s, want Frankfurt", status, body)
	}
	localDown.Store(false)
	mu.Lock()
	now = now.Add(codexRegionCooldown + time.Second)
	mu.Unlock()
	if status, body := codexEgressPost(t, proxy.URL, "home-1"); status != http.StatusOK || !strings.Contains(body, "served-from-local") {
		t.Fatalf("after cooldown: status=%d body=%s, want the local uplink", status, body)
	}
}

// A turn's region-retry redial skips an egress whose proxy is down instead
// of retrying it in a loop, and lands on the next region. (Upstream's test
// ran this on an autonomous connection, #505, which this fork does not port;
// the region retry, #666, redials the same way within its budget.)
func TestCodexRegionsRegionRetryRedialSkipsDeadEgress(t *testing.T) {
	local := newRegionPool(t, "local", always(true))
	tyo := newRegionPool(t, "tyo", always(false))
	var tyoCalls atomic.Int32
	server := codexEgressServer(t, local.url, []*url.URL{mustURL(t, "http://127.0.0.1:1"), regionProxy(t, "tyo", tyo.url, &tyoCalls)}, 1)
	server.codexWebSocketTurnRetryDelay = noTurnRetryDelay
	proxy := newProxyTestServer(t, server.Handler())

	for index := range 4 {
		conn := dialRegionWebSocket(t, proxy.URL, fmt.Sprintf("dead-egress-%d", index))
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","input":[]}`)); err != nil {
			t.Fatal(err)
		}
		if turn := readRegionTurn(t, conn); !strings.Contains(turn, "served-from-tyo") {
			t.Fatalf("session %d turn=%s, want Tokyo", index, turn)
		}
	}
}

func readWebSocketUntilCloseOrTurn(t *testing.T, conn *websocket.Conn) (string, int) {
	t.Helper()
	var got []string
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		_, body, err := conn.ReadMessage()
		if err != nil {
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				return strings.Join(got, "\n"), closeErr.Code
			}
			t.Fatalf("read after %q: %v", got, err)
		}
		got = append(got, string(body))
		if strings.Contains(string(body), "response.completed") || strings.Contains(string(body), "response.failed") {
			return strings.Join(got, "\n"), 0
		}
	}
}

// A non-autonomous client (Codex Desktop) used to get a 1012 reconnect on
// its first capacity failure; a self-contained turn is now served from the
// next region behind the open socket.
func TestCodexRegionsNonAutonomousTurnServedFromNextRegion(t *testing.T) {
	local := newRegionPool(t, "local", always(true))
	fra := newRegionPool(t, "fra", always(false))
	rig := newRegionRig(t, local, fra)
	rig.server.codexWebSocketTurnRetryDelay = noTurnRetryDelay
	proxy := newProxyTestServer(t, rig.server.Handler())

	conn := dialRegionWebSocket(t, proxy.URL, "desktop-1")
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	turn, code := readWebSocketUntilCloseOrTurn(t, conn)
	if code != 0 || !strings.Contains(turn, "served-from-fra") || strings.Contains(turn, "response.failed") {
		t.Fatalf("turn=%q close=%d, want Frankfurt on the open socket", turn, code)
	}
}

// A turn chained on previous_response_id cannot leave its connection, so a
// non-autonomous client keeps the old behavior.
func TestCodexRegionsNonAutonomousChainedTurnKeepsOldPath(t *testing.T) {
	local := newRegionPool(t, "local", always(true))
	fra := newRegionPool(t, "fra", always(false))
	rig := newRegionRig(t, local, fra)
	rig.server.codexWebSocketTurnRetryDelay = noTurnRetryDelay
	proxy := httptest.NewServer(rig.server.Handler())
	defer proxy.Close()

	conn := dialRegionWebSocket(t, proxy.URL, "desktop-chained")
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","previous_response_id":"resp_prev","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	turn, code := readWebSocketUntilCloseOrTurn(t, conn)
	if strings.Contains(turn, "served-from-fra") || fra.creates.Load() != 0 {
		t.Fatalf("turn=%q close=%d fra=%d, want no move to Frankfurt", turn, code, fra.creates.Load())
	}
}

// When every region refuses, a non-autonomous turn stops after the bounded
// region retries instead of waiting without end.
func TestCodexRegionsNonAutonomousRetriesAreBounded(t *testing.T) {
	local := newRegionPool(t, "local", always(true))
	fra := newRegionPool(t, "fra", always(true))
	tyo := newRegionPool(t, "tyo", always(true))
	rig := newRegionRig(t, local, fra, tyo)
	rig.server.codexWebSocketTurnRetryDelay = noTurnRetryDelay
	proxy := httptest.NewServer(rig.server.Handler())
	defer proxy.Close()

	conn := dialRegionWebSocket(t, proxy.URL, "desktop-bounded")
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	turn, code := readWebSocketUntilCloseOrTurn(t, conn)
	creates := local.creates.Load() + fra.creates.Load() + tyo.creates.Load()
	if creates != 1+codexWebSocketRegionRetries {
		t.Fatalf("creates=%d (turn=%q close=%d), want the first attempt plus %d region retries", creates, turn, code, codexWebSocketRegionRetries)
	}
	if code == 0 && !strings.Contains(turn, "response.failed") {
		t.Fatalf("turn=%q, want the failure or a close after the budget", turn)
	}
}

package proxy

import (
	"cmp"
	"errors"
	"fmt"
	"github.com/discordwell/subrouter/internal/fsutil"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	return mustURL(t, server.URL)
}

// regionPool is one region's Codex backend: it serves HTTP turns and
// websocket turns, failing or completing each as fail says.
type regionPool struct {
	name    string
	fail    func() bool
	http    atomic.Int32
	creates atomic.Int32
	url     *url.URL
}

func newRegionPool(t *testing.T, name string, fail func() bool) *regionPool {
	t.Helper()
	pool := &regionPool{name: name, fail: fail}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if told := internalHeaders(r.Header); len(told) > 0 && !slices.Equal(told, []string{codexEgressHeader}) { // which regionProxy puts on
			t.Errorf("OpenAI is told %v", told)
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
	t.Cleanup(server.Close)
	pool.url = mustURL(t, server.URL)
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

// Codex has room by region. A turn that the one here has none for goes out at once through the next, on the same account and by
// either address that Codex uses. X-Subrouter-Test-Fault plays that, but only where it is switched on, and only for this
// machine. Neither OpenAI nor the region is told of it.
func TestARegionWithoutRoomPassesATurnOn(t *testing.T) {
	for _, row := range []struct {
		name, path string
		full       bool   // the region here has no room
		on         bool   // faults are switched on
		from       string // another machine asks
		fault      string
		want       string // who serves. "": nobody
		local, fra int32  // turns that each has had
	}{
		{"no room here", "/responses", true, false, "", "", "fra", 1, 1},
		{"no room here, and the other address", "/backend-api/codex/responses", true, false, "", "", "fra", 1, 1},
		{"a fault, switched off", "/responses", false, false, "", "capacity=local", "local", 1, 0},
		{"a fault here", "/responses", false, true, "", "capacity=local", "fra", 0, 1},
		{"a fault from another machine", "/responses", false, true, "100.64.0.9:5000", "capacity=local", "local", 1, 0},
		{"a fault everywhere", "/responses", false, true, "", "capacity=local,FRA", "", 0, 0},
	} {
		local, fra := newRegionPool(t, "local", always(row.full)), newRegionPool(t, "fra", always(false))
		rig := newRegionRig(t, local, fra)
		rig.server.CodexOverloadFailover, rig.server.CodexFaultInjection = &CodexOverloadFailoverConfig{}, row.on
		exit := rig.server.CodexEgress.Proxies[0].Host
		r, client := requestFromHere(http.MethodPost, row.path, strings.NewReader(`{"model":"gpt-6-astra","session_id":"s","input":[]}`)), httptest.NewRecorder()
		if row.from != "" {
			rig.server.LocalProxyToken, r.RemoteAddr = "token", row.from
			r.Header.Set("Authorization", "Bearer token")
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Subrouter-Retry-Policy", "autonomous") // as some clients still say
		if row.fault != "" {
			r.Header.Set(codexFaultHeader, strings.Replace(row.fault, "FRA", exit, 1))
		}
		rig.server.Handler().ServeHTTP(client, r)
		served := row.want != ""
		if (client.Code == http.StatusOK) != served || served && !strings.Contains(client.Body.String(), "served-from-"+row.want) || local.http.Load() != row.local || fra.http.Load() != row.fra {
			t.Errorf("%s: %d %s after %d turns here and %d there, want %q after %d and %d", row.name, client.Code, client.Body, local.http.Load(), fra.http.Load(), row.want, row.local, row.fra)
		}
		if region := client.Header().Get(codexRegionHeader); row.want == "fra" && region != exit {
			t.Errorf("%s: %s is %q, want %s", row.name, codexRegionHeader, region, exit)
		}
	}
}

// noTurnRetryDelay removes the region retry's backoff.
func noTurnRetryDelay(int) time.Duration { return 0 }

const (
	turnRetryCapacityFailure = `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"Selected model is at capacity."}}}`
	turnRetryCompleted       = `{"type":"response.completed","response":{"id":"resp_ok"}}`
)

func dialRegionWebSocket(t *testing.T, proxyURL, session string) *websocket.Conn {
	t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(proxyURL, "http")+"/responses", http.Header{"X-Subrouter-Session": {session}})
	if err != nil {
		t.Fatalf("dial: %v (%+v)", err, response)
	}
	_ = response.Body.Close()
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// On a socket the turn moves to the next region too, and the socket to the client stays open: Codex Desktop was told to
// connect anew each time. A region whose exit is dead is passed over, a chat that has moved by HTTP opens its socket there, and
// when no region has room there is an end to it. A turn that is chained to the one before lives in its connection alone and
// cannot move.
func TestATurnOnASocketMovesToTheNextRegion(t *testing.T) {
	const most = 1 + codexWebSocketRegionRetries
	for _, row := range []struct {
		name    string
		fra     string // has room, is full, or its exit is dead
		tyo     bool   // has room
		moved   bool   // the chat has had a turn by HTTP, which went out there
		chained string
		want    string // who serves
		turns   int32  // that OpenAI has on sockets for it, at most
	}{
		{"the next one has room", "room", false, false, "", "fra", most},
		{"the exit of the next one is dead", "dead", true, false, "", "tyo", most},
		{"the chat has moved before", "room", false, true, "", "fra", 1},
		{"no region has room", "full", false, false, "", "", most},
		{"the turn is chained", "room", false, false, `"previous_response_id":"r",`, "", 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			local, fra, tyo := newRegionPool(t, "local", always(true)), newRegionPool(t, "fra", always(row.fra == "full")), newRegionPool(t, "tyo", always(!row.tyo))
			rig := newRegionRig(t, local, fra, tyo)
			if row.fra == "dead" {
				rig.server.CodexEgress.Proxies[0] = mustURL(t, "http://127.0.0.1:1")
			}
			rig.server.codexWebSocketTurnRetryDelay = noTurnRetryDelay
			daemon := newProxyTestServer(t, rig.server.Handler())
			for chat := range map[bool]int{false: 4, true: 1}[row.moved] { // which begin with different regions
				name := fmt.Sprint("chat-", chat)
				if row.moved {
					if _, got := codexEgressPost(t, daemon.URL, name); !strings.Contains(got, "served-from-") {
						t.Fatalf("by HTTP: %s", got)
					}
				}
				before := local.creates.Load() + fra.creates.Load() + tyo.creates.Load()
				conn := dialRegionWebSocket(t, daemon.URL, name)
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create",`+row.chained+`"model":"gpt-6-astra","input":[]}`)); err != nil {
					t.Fatal(err)
				}
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				said := ""
				for !strings.Contains(said, "response.completed") && !strings.Contains(said, "response.failed") {
					_, body, err := conn.ReadMessage()
					if said += string(body); err != nil {
						if !errors.As(err, new(*websocket.CloseError)) {
							t.Fatalf("read after %q: %v", said, err)
						}
						break
					}
				}
				served, turns := strings.Contains(said, "served-from-"), local.creates.Load()+fra.creates.Load()+tyo.creates.Load()-before
				if served != (row.want != "") || !strings.Contains(said, "served-from-"+row.want) && served || served && strings.Contains(said, "response.failed") || turns > row.turns || !served && turns != row.turns {
					t.Errorf("chat %d gets %q after %d turns, want %q after %d", chat, said, turns, row.want, row.turns)
				}
			}
		})
	}
}

// A chat that left the region here only because that was at rest comes home once it has rested.
func TestCodexRegionsSessionReturnsHomeAfterCooldown(t *testing.T) {
	var full atomic.Bool
	full.Store(true)
	local, fra := newRegionPool(t, "local", full.Load), newRegionPool(t, "fra", always(false))
	rig := newRegionRig(t, local, fra)
	var later atomic.Int64
	rig.server.codexRegions = newCodexRegionHealth(rig.server.CodexEgress)
	rig.server.codexRegions.now = func() time.Time { return time.Now().Add(time.Duration(later.Load())) }
	daemon := newProxyTestServer(t, rig.server.Handler())
	_, _ = codexEgressPost(t, daemon.URL, "another") // which finds out
	for _, want := range []string{"fra", "local"} {
		if status, got := codexEgressPost(t, daemon.URL, "chat"); status != http.StatusOK || !strings.Contains(got, "served-from-"+want) {
			t.Fatalf("%d %s, want %s", status, got, want)
		}
		full.Store(false)
		later.Store(int64(codexRegionCooldown + time.Second))
	}
}

// Upstream's codex-capacity-events.jsonl tells an owner of several exits where a model is short of room: each try that failed, with its
// region and tier, and once for each turn what the client got after how many of them. A machine without exits has it too.
func TestTheHistoryOfTurnsWithoutRoom(t *testing.T) {
	for name, c := range map[string]struct {
		socket       bool
		local, there bool // whether each region refuses
		alone        bool // there is no other region
		want         string
	}{
		"another region answers":              {local: true, want: "http local priority attempt_failed 0, http exit priority absorbed 1"},
		"no region answers":                   {local: true, there: true, want: "http local priority attempt_failed 0, http exit priority attempt_failed 0, http exit priority attempt_failed 0, http exit priority client_visible 3"},
		"without regions":                     {local: true, alone: true, want: "http _ priority attempt_failed 0, http _ priority attempt_failed 0, http _ priority client_visible 2"},
		"another region answers on a socket":  {socket: true, local: true, want: "websocket local priority attempt_failed 0, websocket exit priority absorbed 1"},
		"the socket is closed for a new try":  {socket: true, local: true, alone: true, want: "websocket _ priority attempt_failed 0, websocket _ priority client_visible 1"},
		"a turn that is answered leaves none": {want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newRegionRig(t, newRegionPool(t, "local", always(c.local)), newRegionPool(t, "fra", always(c.there)))
			if c.alone {
				rig.server.CodexEgress = nil
			}
			rig.server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: c.socket}
			fastCapacityGaps(rig.server.CodexOverloadFailover, time.Millisecond)
			rig.server.CodexOverloadFailover.stayRetryLimit = 1
			rig.server.codexWebSocketTurnRetryDelay = noTurnRetryDelay
			rig.server.CodexCapacityEventsPath = filepath.Join(t.TempDir(), CodexCapacityHistory)
			at := newProxyTestServer(t, rig.server.Handler()).URL
			const turn = `{"type":"response.create","model":"gpt-6-astra","service_tier":"priority","session_id":"chat","input":[]}`
			if c.socket {
				conn := dialRegionWebSocket(t, at, "chat")
				if err := conn.WriteMessage(websocket.TextMessage, []byte(turn)); err != nil {
					t.Fatal(err)
				}
				readWebSocketUntilCloseOrTurn(t, conn)
			} else {
				response, err := http.Post(at+"/responses", "application/json", strings.NewReader(turn))
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
			var said []string
			read := func() bool {
				said = nil
				_ = fsutil.ReadLines(rig.server.CodexCapacityEventsPath, func(e CodexCapacityEvent) {
					if e.Time.IsZero() || e.Account == "" || e.Model != "gpt-6-astra" || !strings.Contains(e.Session, "chat") || e.Outcome == capacityTryFailed && e.Reason == "" {
						t.Errorf("a line lacks something: %+v", e)
					}
					if _, err := strconv.Atoi(e.Region[strings.LastIndex(e.Region, ":")+1:]); err == nil {
						e.Region = "exit"
					}
					said = append(said, fmt.Sprintf("%s %s %s %s %d", e.Transport, cmp.Or(e.Region, "_"), e.Tier, e.Outcome, e.Attempts))
				})
				return len(said) >= len(strings.Split(c.want, ", "))
			}
			if c.want == "" {
				read()
			} else {
				waitFor(t, "the history", read)
			}
			if got := strings.Join(said, ", "); got != c.want {
				t.Errorf("the history has\n%s, want\n%s", got, c.want)
			}
		})
	}
}

// It had grown to 160 MB on the owner's machines. A file that has its size gives way to a new one, and only one before it is kept.
func TestTheHistoryOfTurnsWithoutRoomIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), CodexCapacityHistory)
	for _, name := range []string{path, path + ".1"} {
		if err := os.WriteFile(name, make([]byte, codexCapacityHistoryMost), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	record := Server{CodexCapacityEventsPath: path}.normalized().codexCapacity
	record.happened(CodexCapacityEvent{Outcome: capacityTryFailed})
	size := func(name string) int64 {
		info, err := os.Stat(name)
		if err != nil {
			return 0
		}
		return info.Size()
	}
	waitFor(t, "the full file to give way", func() bool { return size(path+".1") > codexCapacityHistoryMost && size(path) == 0 })
	record.happened(CodexCapacityEvent{Outcome: capacityTryFailed})
	waitFor(t, "a new file", func() bool { return size(path) > 0 && size(path) < 1000 })

	// No turn waits for the disk. A pipe that nobody reads is one that does not answer.
	if path += ".pipe"; exec.Command("mkfifo", path).Run() != nil {
		t.Skip("no mkfifo here")
	}
	record, noted := Server{CodexCapacityEventsPath: path}.normalized().codexCapacity, make(chan bool)
	go func() {
		for range 3 {
			record.happened(CodexCapacityEvent{Outcome: capacityTryFailed})
		}
		close(noted)
	}()
	select {
	case <-noted:
	case <-time.After(5 * time.Second):
		t.Error("a turn waits until the history is written")
	}
	for lines := 0; lines < 3; {
		if err := fsutil.ReadLines(path, func(CodexCapacityEvent) { lines++ }); err != nil {
			t.Fatal(err)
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

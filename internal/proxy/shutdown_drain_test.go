package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/tailnet"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// Whoever stops the daemon waits for the turns on Codex's sockets, and not for the sockets, which stay open between turns: else
// each restart would take until its deadline. A turn that comes after that is refused with the close by which Codex sends it to the
// next worker, and the provider never sees it. A socket that dies in mid-turn holds nobody. All that holds as well when many long
// messages, such as pictures, have used up what the daemon reads of them.
func TestStoppingWaitsForTheTurnsOnSocketsAndNotForTheSockets(t *testing.T) {
	for name, more := range map[string]string{"short messages": "}", "messages too long to be read whole": longer} {
		t.Run(name, func(t *testing.T) {
			if more == longer {
				leaveOfWebSocketBudget(t, 0)
			}
			var turns atomic.Int64
			release, lifecycle := make(chan struct{}), NewLifecycle()
			daemon := newProxyTestServer(t, shutdownDrainTestServer(t, startTurnHoldingCodexUpstream(t, &turns, release), lifecycle).Handler())
			opens := func(name string) (*websocket.Conn, <-chan socketEvent) {
				conn := dialShutdownDrainSocket(t, daemon.URL, name)
				t.Cleanup(func() { conn.Close() })
				return conn, readSocket(conn)
			}
			create := `{"type":"response.create","model":"gpt-5.6-sol"` + more
			busy, busyGets := opens("busy")
			idle, idleGets := opens("idle")
			dies, diesGets := opens("dies")
			for conn, gets := range map[*websocket.Conn]<-chan socketEvent{busy: busyGets, dies: diesGets} {
				send(t, conn, create)
				expectEvents(t, gets, "response.created")
			}
			waitForWebSocketTurns(t, lifecycle, 2, "with two under way")
			_ = dies.UnderlyingConn().Close()
			waitForWebSocketTurns(t, lifecycle, 1, "after a socket died")

			lifecycle.Stop()
			waited := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				waited <- lifecycle.WaitForWebSocketTurns(ctx)
			}()
			send(t, idle, create)
			expectServiceRestart(t, idleGets, "a turn that came after the stop")
			select {
			case err := <-waited:
				t.Fatalf("the daemon stops in the middle of a turn: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			close(release)
			expectEvents(t, busyGets, "response.completed")
			if err := <-waited; err != nil || turns.Load() != 2 {
				t.Errorf("waited until %v, and the provider saw %d turns, want the two from before", err, turns.Load())
			}
		})
	}
}

// longer makes a message longer than what a socket holds without the global budget.
var longer = `,"padding":"` + strings.Repeat("x", 2*webSocketOwnBytes) + `"}`

// leaveOfWebSocketBudget takes all of the global budget but left bytes until the test
// ends. With none left the long messages relayed meanwhile are not held whole: the
// state several image-heavy sockets at once leave it in.
func leaveOfWebSocketBudget(t *testing.T, left int64) {
	t.Helper()
	taken := webSocketBudget.limit - webSocketBudget.used.Load() - left
	webSocketBudget.used.Add(taken)
	t.Cleanup(func() { webSocketBudget.free(taken) })
}

func waitForWebSocketTurns(t *testing.T, lifecycle *Lifecycle, want int64, when string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for lifecycle.ActiveWebSocketTurns() != want {
		if time.Now().After(deadline) {
			t.Fatalf("turns in flight = %d %s, want %d", lifecycle.ActiveWebSocketTurns(), when, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startTurnHoldingCodexUpstream is a Codex websocket upstream that opens every
// turn with response.created and finishes it with response.completed only
// once release is closed.
func startTurnHoldingCodexUpstream(t *testing.T, creates *atomic.Int64, release <-chan struct{}) *url.URL {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if !strings.Contains(string(body), "response.create") {
				continue
			}
			creates.Add(1)
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created"}`)); err != nil {
				return
			}
			<-release
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1}}`+longer)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	parsed, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func shutdownDrainTestServer(t *testing.T, upstream *url.URL, lifecycle *Lifecycle) Server {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	return Server{
		Upstream: upstream,
		Accounts: []accounts.Account{{
			ID:       "a@example.com",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "token",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		Lifecycle:    lifecycle,
		MaxBodyBytes: 1024,
	}
}

func dialShutdownDrainSocket(t *testing.T, serverURL, sessionID string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + "/v1/responses"
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"X-Subrouter-Session": []string{sessionID}})
	if err != nil {
		t.Fatalf("dial %s: %v", sessionID, err)
	}
	_ = response.Body.Close()
	return conn
}

// A box has only its tailnet address, so whoever drains it before a restart comes from there: with the admin token, or as somebody
// whom the tailnet vouches for, and may take it back from there. A daemon with no token at all takes anybody as its administrator,
// but not for this.
func TestABoxIsDrainedAndResumedFromTheTailnet(t *testing.T) {
	known := func(allow bool) *stubTailnetAuth {
		return &stubTailnetAuth{identity: tailnet.Identity{LoginName: "a@example.com"}, allow: allow}
	}
	for name, c := range map[string]struct {
		server Server
		may    bool
	}{
		"the admin token": {Server{AdminToken: "admin-secret"}, true}, "somebody whom the tailnet knows": {Server{TailnetAuth: known(true)}, true},
		"somebody else": {Server{TailnetAuth: known(false)}, false}, "a daemon without a token": {Server{}, false},
	} {
		c.server.Lifecycle = NewLifecycle()
		for _, path := range []string{"drain", "resume"} {
			if path == "resume" {
				c.server.Lifecycle.Drain()
			}
			r := httptest.NewRequest(http.MethodPost, "/_subrouter/"+path, nil)
			r.RemoteAddr, r.Host = "100.64.10.3:51234", "100.64.10.1:31415"
			r.Header.Set("Authorization", "Bearer admin-secret")
			w := httptest.NewRecorder()
			c.server.Handler().ServeHTTP(w, r)
			if drained := c.server.Lifecycle.Draining(); (w.Code == http.StatusOK) != c.may || drained != (c.may == (path == "drain")) {
				t.Errorf("%s: %s is answered with %d, and the daemon is drained: %v", name, path, w.Code, drained)
			}
		}
	}
}

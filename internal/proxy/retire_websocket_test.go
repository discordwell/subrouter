package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/config"
)

const testResponseCreate = `{"type":"response.create","model":"gpt-5.6-sol"}`

type socketEvent struct {
	body string
	err  error
}

// readSocket relays every message conn receives, then the error that ended
// it, so a test can assert that nothing arrived without breaking the conn
// with a read deadline.
func readSocket(conn *websocket.Conn) <-chan socketEvent {
	events := make(chan socketEvent, 16)
	go func() {
		defer close(events)
		for {
			_, body, err := conn.ReadMessage()
			events <- socketEvent{body: string(body), err: err}
			if err != nil {
				return
			}
		}
	}()
	return events
}

// readSocketOnceRelayed is readSocket, returning only once the subrouter's
// relay reads conn. The dial returns at the 101, before the handler watches for
// Retire, and a socket first watched after Retire owes its first turn. The
// relay answers a ping only after the watch is set.
func readSocketOnceRelayed(t *testing.T, conn *websocket.Conn) <-chan socketEvent {
	t.Helper()
	pong := make(chan struct{}, 1)
	conn.SetPongHandler(func(string) error { pong <- struct{}{}; return nil })
	events := readSocket(conn)
	if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pong:
	case <-time.After(10 * time.Second):
		t.Fatal("no pong within 10s: the subrouter is not relaying the socket")
	}
	return events
}

func nextSocketEvent(t *testing.T, events <-chan socketEvent, what string) socketEvent {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s within 10s", what)
		return socketEvent{}
	}
}

func expectEvents(t *testing.T, events <-chan socketEvent, all ...string) {
	t.Helper()
	for _, want := range all {
		if event := nextSocketEvent(t, events, want); event.err != nil || !strings.Contains(event.body, want) {
			t.Fatalf("the client got %q, %v; want %s", event.body, event.err, want)
		}
	}
}

// expectServiceRestart waits for the close by which Codex comes back at once, to the worker that has taken over.
func expectServiceRestart(t *testing.T, events <-chan socketEvent, whose string) {
	t.Helper()
	if event := nextSocketEvent(t, events, "close of "+whose); !websocket.IsCloseError(event.err, websocket.CloseServiceRestart) {
		t.Fatalf("%s got %q, %v; want a close with 1012", whose, event.body, event.err)
	}
}

func expectNothing(t *testing.T, events <-chan socketEvent, d time.Duration, whose string) {
	t.Helper()
	select {
	case event := <-events:
		t.Fatalf("%s got %q, %v; want nothing yet", whose, event.body, event.err)
	case <-time.After(d):
	}
}

func send(t *testing.T, conn *websocket.Conn, message string) {
	t.Helper()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
		t.Fatal(err)
	}
}

func runTurn(t *testing.T, conn *websocket.Conn, events <-chan socketEvent) {
	t.Helper()
	send(t, conn, testResponseCreate)
	expectEvents(t, events, "response.created", "response.completed")
}

// startCodexOnSockets is a Codex whose slow turns end once release is closed. An odd one meets an error on the way.
func startCodexOnSockets(t *testing.T, turns *atomic.Int64, release <-chan struct{}) *url.URL {
	upgrader := websocket.Upgrader{}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, turn, err := conn.ReadMessage()
			if err != nil {
				return
			}
			turns.Add(1)
			says := func(event string) { _ = conn.WriteMessage(websocket.TextMessage, []byte(event)) }
			says(`{"type":"response.created"}`)
			switch {
			case strings.Contains(string(turn), "slow"):
				<-release
			case strings.Contains(string(turn), "odd"):
				says(`{"type":"error","error":{"type":"invalid_request_error","code":"side_message_rejected"}}`)
				time.Sleep(retiredWebSocketQuiet / 4)
			}
			says(`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1}}}`)
		}
	}))
	t.Cleanup(provider.Close)
	return mustURL(t, provider.URL)
}

// An update cuts no turn on a Codex socket, and an idle socket does not hold the old worker, as it once did for hours. So
// when the next worker takes over, a socket is closed as soon as nothing runs on it: at once, after the turns that were
// sent, or, if it was only just being opened, after its first one. An error on the way is not the end of a turn.
func TestAnUpdateClosesEachCodexSocketBetweenTwoTurns(t *testing.T) {
	t.Parallel()
	for name, server := range map[string]func(*testing.T, *url.URL, *Lifecycle) Server{
		"here": shutdownDrainTestServer,
		"on a box": func(t *testing.T, provider *url.URL, lifecycle *Lifecycle) Server {
			return Server{PeerSet: boxes(boxOf(config.Box{Address: daemonBefore(t, provider), Token: "peer-token"})), Sessions: newSessionStore(t), Lifecycle: lifecycle}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var turns atomic.Int64
			release, lifecycle := make(chan struct{}), NewLifecycle()
			daemon := newProxyTestServer(t, server(t, startCodexOnSockets(t, &turns, release), lifecycle).Handler())
			opens := func(name string) (*websocket.Conn, <-chan socketEvent) {
				conn := dialShutdownDrainSocket(t, daemon.URL, name)
				t.Cleanup(func() { conn.Close() })
				return conn, readSocketOnceRelayed(t, conn)
			}
			_, fresh := opens("fresh")
			idle, idleGets := opens("idle")
			busy, busyGets := opens("busy")
			odd, oddGets := opens("odd")
			runTurn(t, idle, idleGets)
			send(t, busy, `{"type":"response.create","input":"slow"}`)
			expectEvents(t, busyGets, "response.created")
			send(t, odd, `{"type":"response.create","input":"odd"}`)
			expectEvents(t, oddGets, "response.created", "side_message_rejected")

			lifecycle.Retire()
			expectServiceRestart(t, fresh, "a socket without a turn")
			expectEvents(t, oddGets, "response.completed")
			send(t, busy, testResponseCreate)
			waitForWebSocketTurns(t, lifecycle, 2, "with a second turn behind the first")
			late, lateGets := opens("late")
			expectNothing(t, lateGets, 300*time.Millisecond, "a socket that opened just now")
			runTurn(t, late, lateGets)
			expectNothing(t, busyGets, time.Millisecond, "a turn that runs")
			close(release)
			expectEvents(t, busyGets, "response.completed", "response.created", "response.completed")
			for whose, gets := range map[string]<-chan socketEvent{"idle": idleGets, "odd": oddGets, "late": lateGets, "busy": busyGets} {
				expectServiceRestart(t, gets, "the socket "+whose)
			}
			if got := turns.Load(); got != 5 {
				t.Errorf("the provider saw %d turns, want each of the five once", got)
			}
			waitForWebSocketTurns(t, lifecycle, 0, "after all sockets closed")
		})
	}
}

func TestATurnRacingRetireIsServedWholeOrNeverForwarded(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it plays a race many times")
	}
	var turns atomic.Int64
	lifecycle := NewLifecycle()
	daemon := newProxyTestServer(t, shutdownDrainTestServer(t, startCodexOnSockets(t, &turns, nil), lifecycle).Handler())
	var conns [24]*websocket.Conn
	var gets [24]<-chan socketEvent
	for i := range conns {
		conns[i] = dialShutdownDrainSocket(t, daemon.URL, fmt.Sprintf("racing-%d", i))
		defer conns[i].Close()
		gets[i] = readSocket(conns[i])
	}
	var sent sync.WaitGroup
	for _, conn := range conns {
		sent.Go(func() { _ = conn.WriteMessage(websocket.TextMessage, []byte(testResponseCreate)) })
	}
	lifecycle.Retire()
	sent.Wait()

	served := 0
	for i, events := range gets {
		first := nextSocketEvent(t, events, "the end of a racing socket")
		if first.err == nil {
			served++
			if !strings.Contains(first.body, "response.created") {
				t.Fatalf("socket %d got %q", i, first.body)
			}
			expectEvents(t, events, "response.completed")
			expectServiceRestart(t, events, "a socket whose turn was served")
		} else if !websocket.IsCloseError(first.err, websocket.CloseServiceRestart) {
			t.Fatalf("socket %d ended with %v, want a close with 1012", i, first.err)
		}
	}
	if got := turns.Load(); got != int64(served) {
		t.Fatalf("the provider saw %d turns, and %d reached their client whole", got, served)
	}
	waitForWebSocketTurns(t, lifecycle, 0, "after every racing socket closed")
}

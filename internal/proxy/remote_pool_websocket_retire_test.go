package proxy

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/config"
)

func TestStoppingWaitsForATurnForwardedToAPeer(t *testing.T) {
	var creates atomic.Int64
	release := make(chan struct{})
	peerURL := startTurnHoldingCodexUpstream(t, &creates, release)
	pool := boxOf(config.Box{Address: daemonBefore(t, peerURL), Token: "peer-token"})
	if pool == nil {
		t.Fatal("NewRemotePool returned nil")
	}
	lifecycle := NewLifecycle()
	busy, _, err := dialThroughSubrouter(t, Server{PeerSet: boxes(pool), Sessions: newSessionStore(t), Lifecycle: lifecycle}, "/v1/responses")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	events := readSocket(busy)
	if err := busy.WriteMessage(websocket.TextMessage, []byte(testResponseCreate)); err != nil {
		t.Fatal(err)
	}
	if event := nextSocketEvent(t, events, "response.created"); event.err != nil {
		t.Fatalf("forwarded turn did not start: %v", event.err)
	}

	lifecycle.Stop()
	if got := lifecycle.ActiveWebSocketTurns(); got != 1 {
		t.Fatalf("turns in flight = %d at Stop, want the forwarded one; the exit would cut it", got)
	}
	close(release)
	if event := nextSocketEvent(t, events, "response.completed"); event.err != nil || !strings.Contains(event.body, "response.completed") {
		t.Fatalf("the forwarded turn did not finish: body=%q err=%v", event.body, event.err)
	}
	waitForWebSocketTurns(t, lifecycle, 0, "after the forwarded turn finished")
}

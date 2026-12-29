package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/session"
)

func heldSessionServer(t *testing.T, peerURL string) (Server, string) {
	t.Helper()
	server := Server{PeerSet: boxes(boxOf(config.Box{Address: peerURL}))}
	key := session.ScopedSessionKey("claude", "s1")
	server.firstPeer().delegations.set(key, time.Now(), warmSessionIdleTTL(), "peer-acct", "box")
	return server, key
}

// A held chat's turn is on its way to the box when its client gives up. The turn ends
// there, with one line that says what it waited for. Seen on 2026-12-23: the daemon went
// on to the choice with the dead request, and the log named an account that had no part
// in it (PATCHES §171.7).
func TestATurnWhoseClientLeftEndsThere(t *testing.T) {
	arrived, over := make(chan struct{}), make(chan struct{})
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answeredHealth(w, r) {
			return
		}
		close(arrived) // the question whether it takes the chat
		<-over
	}))
	defer box.Close()
	defer close(over)
	held, key := heldSessionServer(t, box.URL)
	setAutoResetForTest(t, AutoResetOff, true)
	server, logs := newClaudeClaimFake(t, heldWeek()).daemon(t, "").server, &logRecords{}
	server.PeerSet, server.Logger, server.Lifecycle = held.PeerSet, slog.New(logs), NewLifecycle()

	ctx, cancel := context.WithCancel(t.Context())
	body := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"x"}]}`
	req := requestFromHere(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", "s1")
	go func() { <-arrived; cancel() }()
	server.Lifecycle.TrackRequests(server.Handler()).ServeHTTP(httptest.NewRecorder(), req)

	if n := len(logs.attrs(clientLeftMessage, "session")); n != 1 {
		t.Fatalf("the log says %q, want one line that the client left", logs.messages())
	}
	for _, about := range []string{placementMessage, "remote pool decision", "proxy request failed", "selected account refresh reached no verdict; this turn is not served on it"} {
		if slices.Contains(logs.messages(), about) {
			t.Errorf("after the client left the log says %q", about)
		}
	}
	if waited := logs.attrs(clientLeftMessage, "account"); !slices.Equal(waited, []string{server.firstPeer().name() + "/peer-acct"}) {
		t.Errorf("the line names %q, want the box and its account", waited)
	}
	if !server.firstPeer().delegations.active(key, time.Now()) {
		t.Error("the chat is no longer held by its box")
	}
}

// The other clock of a Mac stops while it sleeps, so a chat would still be held on its box
// after a night (PATCHES §54).
func TestAHoldIsDatedOnTheWallClock(t *testing.T) {
	var holds remotePoolDelegations
	holds.set("s", time.Now(), warmSessionIdleTTL(), "a", "box")
	holds.claimTarget("claimed", time.Now(), warmSessionIdleTTL(), "box", "a")
	for _, key := range []string{"s", "claimed"} {
		if hold, held := holds.lookup(key, time.Now()); !held || hold.Until != hold.Until.Round(0) {
			t.Errorf("%s is held: %v, and carries the clock that stops: %v", key, held, hold.Until)
		}
	}
}

package proxy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/session"
)

// A Codex socket chooses its account once, when it opens. When its turns did not renew the chat's date, a socket that had
// been open for hours read as the oldest chat of the store, which forgets the oldest past 512, and the next connection
// chose an account cold (C1 of the review in 2026-09).
func TestFinishedCodexWebSocketTurnKeepsSessionThroughWarmPrune(t *testing.T) {
	var creates atomic.Int64
	release := make(chan struct{})
	close(release)
	path := filepath.Join(t.TempDir(), "sessions.json")
	store, err := session.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	server := shutdownDrainTestServer(t, startTurnHoldingCodexUpstream(t, &creates, release), NewLifecycle())
	server.Sessions = store
	conn := dialShutdownDrainSocket(t, newProxyTestServer(t, server.Handler()).URL, "s")
	defer conn.Close()
	events := readSocketOnceRelayed(t, conn)

	opened, key := time.Now().UTC().Add(-2*time.Hour), session.ScopedSessionKey("codex", "s")
	rows := map[string]map[string]any{}
	body, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(body, &rows) != nil || rows[key] == nil {
		t.Fatalf("%s: %v", body, err)
	}
	rows[key]["updated_at"] = opened
	if body, err = json.Marshal(rows); err != nil || os.WriteFile(path, body, 0o600) != nil {
		t.Fatal("the chat cannot be made older")
	}
	date := func() time.Time { chat, _ := store.Get("codex", "s"); return chat.UpdatedAt }
	if !date().Equal(opened) {
		t.Fatalf("the chat's date is %v, want %v", date(), opened)
	}
	runTurn(t, conn, events)
	for start := time.Now(); date().Equal(opened); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("a finished turn did not renew the chat's date")
		}
	}
}

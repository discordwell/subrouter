package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// Review finding C1 (2026-09 upstream merge). A Codex websocket is selected
// once, at the upgrade. When the turns on it did not renew the chat's date, a
// socket open for hours read as the oldest chat of the store, which forgets the
// oldest past 512 (session/store_warm_prune_test.go), and the next reconnect
// picked an account cold.
func TestFinishedCodexWebSocketTurnKeepsSessionThroughWarmPrune(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-1"}}`))
		}
	}))
	defer upstream.Close()
	path := filepath.Join(t.TempDir(), "sessions.json")
	store, err := session.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	const id = "long-lived-ws"
	if _, err := store.Put("codex", id, "a@example.com", ""); err != nil {
		t.Fatal(err)
	}
	subrouter := newProxyTestServer(t, Server{ // its end waits for that of the socket, which writes to the folder
		Upstream:     mustParseURL(t, upstream.URL),
		Accounts:     []accounts.Account{{ID: "a@example.com", AuthMode: accounts.AuthModeOAuth, Token: "a-token"}},
		Sessions:     store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{AccountID: "a@example.com", Headroom: 0.80, ShortHeadroom: 0.80}})),
		MaxBodyBytes: 1024,
	}.Handler())
	defer subrouter.Close()
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(subrouter.URL, "http")+"/v1/responses", http.Header{"X-Subrouter-Session": {id}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	defer conn.Close()

	// The socket was opened two hours ago.
	opened, key := time.Now().UTC().Add(-2*time.Hour), session.ScopedSessionKey("codex", id)
	rows := map[string]session.Assignment{}
	body, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(body, &rows) != nil {
		t.Fatalf("%s: %v", body, err)
	}
	row := rows[key]
	row.UpdatedAt = opened
	rows[key] = row
	if body, err = json.Marshal(rows); err != nil || os.WriteFile(path, body, 0o600) != nil {
		t.Fatal("the chat cannot be made older")
	}
	date := func() time.Time { chat, _ := store.Get("codex", id); return chat.UpdatedAt }
	if !date().Equal(opened) {
		t.Fatalf("calibration: the chat's date is %v, want %v", date(), opened)
	}

	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	// The date is written once the last frame has been delivered.
	for start := time.Now(); date().Equal(opened); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("a finished turn did not renew the chat's date")
		}
	}
}

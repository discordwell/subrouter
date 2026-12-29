package proxy

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
)

// e2eSessionRows reads the daemon's /_subrouter/sessions as JSON, the way
// claude-route reads it: as untyped rows.
func e2eSessionRows(t *testing.T, server Server) []map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/_subrouter/sessions", nil)
	req.Header.Set("Authorization", "Bearer admin")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /_subrouter/sessions = %d: %s", recorder.Code, recorder.Body.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil {
		t.Fatalf("decode /_subrouter/sessions %q: %v", recorder.Body.String(), err)
	}
	return rows
}

func e2eSessionRowsFor(rows []map[string]any, agent, sessionID string) []map[string]any {
	var out []map[string]any
	for _, row := range rows {
		if row["agent_type"] == agent && row["session_id"] == sessionID {
			out = append(out, row)
		}
	}
	return out
}

// The list of chats, which the status line and other programs read (the story what-the-daemon-says-of-its-chats has turns). A chat
// that only a box has ever served has no record here, and is on the list all the same, for as long as the box may have its cache. A
// tenant sees none of that: which chats the operator has, and on whose account.
func TestTheListOfChatsNamesWhoServesEach(t *testing.T) {
	server := Server{
		Upstream: mustURL(t, "http://127.0.0.1:1"), Sessions: newSessionStore(t), ActiveSessions: NewActiveSessions(), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1024,
		AdminToken: "admin", PeerSet: boxes(boxOf(config.Box{Name: "box", Address: "http://127.0.0.1:1"})), Accounts: []accounts.Account{{ID: "mine"}, {ID: "stands in"}},
	}
	for chat, account := range map[[2]string]string{{"claude", "same"}: "mine", {"claude", "moved"}: "stands in", {"codex", "same"}: "mine", {"codex", "thread"}: "gone"} {
		if _, err := server.Sessions.Put(chat[0], chat[1], account, ""); err != nil {
			t.Fatal(err)
		}
	}
	defer server.ActiveSessions.Begin("codex", "same")()
	livesOnBox(t, &server, "moved", "box", "its", 0)
	livesOnBox(t, &server, "never here", "box", "its", 0)
	livesOnBox(t, &server, "cold", "box", "its", 3*time.Hour)
	registry := tenant.NewRegistry(t.TempDir())
	_, key, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	handler := (&MultiTenant{Base: server, Registry: registry}).Handler(server.Handler())
	all := map[string]string{"claude same": "mine local", "claude moved": "stands in remote its at box", "codex same": "mine local, runs", "codex thread": "gone ", "claude never here": " remote its at box"}
	only := func(chats ...string) map[string]string {
		some := map[string]string{}
		for _, chat := range chats {
			some[chat] = all[chat]
		}
		return some
	}
	for path, want := range map[string]map[string]string{
		"/_subrouter/sessions": all,
		"/_subrouter/sessions?agent_type=claude&session_id=same":    only("claude same"),
		"/_subrouter/sessions?agent_type=codex&session_id=thread:4": only("codex thread"), // Codex names a window of its thread
		"/_subrouter/sessions?agent_type=claude":                    only("claude same", "claude moved", "claude never here"),
		"/t/" + key + "/_subrouter/sessions":                        {},
	} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer admin")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var rows []SessionView
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		got := map[string]string{}
		for _, row := range rows {
			says := row.AccountID + " " + row.ServedBy
			if row.ServedBy == "remote" {
				says += fmt.Sprint(" ", row.ServedAccount, " at ", row.ServedPeer)
			}
			if row.Active {
				says += ", runs"
			}
			got[row.AgentType+" "+row.SessionID] = says
			if time.Since(row.UpdatedAt).Abs() > time.Minute {
				t.Errorf("%s was used at %v", row.SessionID, row.UpdatedAt)
			}
		}
		if len(rows) != len(got) || !maps.Equal(got, want) {
			t.Errorf("%s has %d rows, %v, want %v", path, len(rows), got, want)
		}
	}
}

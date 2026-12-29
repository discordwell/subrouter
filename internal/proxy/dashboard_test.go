package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/selectacct"
)

// What a daemon that keeps transcripts shows of them, from two people's turns on. It writes who asked as a hash, and for weeks its
// pages read another field, so everybody was one "(unknown)" (from 684e1ea, 2026-08-27, on): a test that wrote the file by hand had
// hidden it. No address stands among them, no page has a key that stands in the provider's URL, and what was said is only where it is asked for.
func TestDashboardGroupsProxiedTrafficByTheRequesterTheProxyRecorded(t *testing.T) {
	asked := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		asked <- r.URL.Query().Get("api_key")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"model":"gpt-5.5","usage":{"input_tokens":100,"output_tokens":7,"total_tokens":107}}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	handler := Server{
		Upstream:     mustParseURL(t, upstream.URL+"/?api_key=SECRET-KEY"),
		Accounts:     []accounts.Account{{ID: "a@example.com", AuthMode: accounts.AuthModeOAuth, Token: "a-token"}},
		Sessions:     newSessionStore(t),
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
		Transcripts:  transcript.NewRecorder(filepath.Join(t.TempDir(), "transcripts")),
	}.Handler()
	people := map[string]string{"alice-session": "alice@example.com", "bob-session": "bob@example.com"}
	for session, address := range people {
		r, w := requestFromHere(http.MethodPost, "/v1/responses", strings.NewReader(`{"session_id":"`+session+`:0","input":"what they said"}`)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Subrouter-User-Email", address)
		if handler.ServeHTTP(w, r); w.Code != http.StatusOK || <-asked != "SECRET-KEY" {
			t.Fatalf("the turn of %s is answered %d %s, or went out without the key", address, w.Code, w.Body)
		}
	}
	page := func(path string, private ...string) string {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, loopbackAdminRequest(http.MethodGet, "/_subrouter/"+path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s is answered %d", path, w.Code)
		}
		for _, word := range append(private, "SECRET-KEY") {
			if strings.Contains(w.Body.String(), word) {
				t.Errorf("%s shows %s", path, word)
			}
		}
		return w.Body.String()
	}
	dashboard := page("dashboard", "what they said", "(unknown)")
	var list []transcript.Summary
	if err := json.Unmarshal([]byte(page("transcripts", "what they said")), &list); err != nil || len(list) != 2 {
		t.Fatalf("the list has %+v, %v", list, err)
	}
	for _, one := range list {
		who := "user:" + userEmailHash(people[one.SessionID])
		if one.User != who || one.Usage.TotalTokens != 107 {
			t.Errorf("the list has %+v, want %s and 107 tokens", one, who)
		}
		_, users, _ := strings.Cut(dashboard, "<h2>Users</h2>")
		users, _, _ = strings.Cut(users, "<h2>Accounts</h2>")
		if !strings.Contains(users, "<code>"+who+"</code>") || strings.Contains(users, "@") ||
			!strings.Contains(dashboard, one.SessionID) || !strings.Contains(dashboard, "214") {
			t.Errorf("the dashboard lacks %s of %s, or that 214 tokens were used:\n%s", who, one.SessionID, dashboard)
		}
		detail := page("transcripts/codex/"+one.SessionID, "what they said", `"body_base64"`)
		if !strings.Contains(detail, "body_base64_redacted") || !strings.Contains(detail, upstream.URL) {
			t.Errorf("a transcript does not say which provider it was, or that something is left out: %s", detail)
		}
		if raw := page("transcripts/codex/" + one.SessionID + "/raw"); !strings.Contains(raw, "what they said") {
			t.Errorf("the whole transcript lacks what was said: %s", raw)
		}
	}
}

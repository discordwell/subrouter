package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// pooled is a daemon with some accounts before one made-up provider, which answers all of them.
type pooled struct {
	t     *testing.T
	url   string
	store *session.Store
	marks *selectacct.SchedulerRef

	mu   sync.Mutex
	sent []string // the login of each request that the provider got, in order
}

// codexLogin is an account of Codex, and scored one with that much of its week left.
func codexLogin(id string) accounts.Account {
	return accounts.Account{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: id + "-token"}
}

func scored(id string, left float64) selectacct.Score {
	return selectacct.Score{AccountID: id, Headroom: left, ShortHeadroom: 0.8}
}

// newPooled has the chat "chat" live on the first of the accounts.
func newPooled(t *testing.T, provider http.HandlerFunc, pool []accounts.Account, scores ...selectacct.Score) *pooled {
	t.Helper()
	p := &pooled{t: t, marks: selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.sent = append(p.sent, strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "-token"))
		p.mu.Unlock()
		provider(w, r)
	}))
	t.Cleanup(upstream.Close)
	at := mustParseURL(t, upstream.URL)
	codex := *at
	codex.Path = "/backend-api/codex"
	var err error
	if p.store, err = session.NewStore(filepath.Join(t.TempDir(), "sessions.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.store.Put("codex", "chat", pool[0].ID, ""); err != nil {
		t.Fatal(err)
	}
	p.url = newProxyTestServer(t, Server{CodexUpstream: &codex, ClaudeUpstream: at, APIUpstream: at, Accounts: pool, Sessions: p.store, SchedulerRef: p.marks,
		CodexOverloadFailover: &CodexOverloadFailoverConfig{Enabled: true}, MaxBodyBytes: 1 << 20}.Handler()).URL
	return p
}

// ask sends a request with these headers, given as name and value, and returns the whole answer.
func (p *pooled) ask(method, path, body string, header ...string) (int, string) {
	p.t.Helper()
	r, err := http.NewRequest(method, p.url+path, strings.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		p.t.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	return response.StatusCode, string(answer)
}

func (p *pooled) socket(path string, header ...string) *websocket.Conn {
	p.t.Helper()
	h := http.Header{}
	for i := 0; i < len(header); i += 2 {
		h.Set(header[i], header[i+1])
	}
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(p.url, "http")+path, h)
	if err != nil {
		p.t.Fatalf("dial %s: %v", path, err)
	}
	_ = response.Body.Close()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	p.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// wants holds the logins that the provider saw, and the account where the chat lives, against these.
func (p *pooled) wants(sent, lives string) {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	chat, _ := p.store.Get("codex", "chat")
	if got := strings.Join(p.sent, " "); got != sent || chat.AccountID != lives {
		p.t.Errorf("sent as %q and the chat lives on %q, want %q and %q", got, chat.AccountID, sent, lives)
	}
}

// onSockets is a provider that upgrades, and answers each message of a login with the next of its answers.
func onSockets(answers func(login string) []string) http.HandlerFunc {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	return func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for _, answer := range answers(strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "-token")) {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(answer))
		}
		_, _, _ = conn.ReadMessage()
	}
}

// Each address that a client uses, and what the provider gets for it. A paid key never stands in where a
// login is needed.
func TestEachPathReachesItsProvider(t *testing.T) {
	codex, key := codexLogin("codex"), accounts.Account{ID: "key", AuthMode: accounts.AuthModeAPIKey, Token: "key-token"}
	codex.AccountID = "workspace"
	claude := accounts.Account{ID: "claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "claude-token"}
	logins, keys := []accounts.Account{codex, claude}, []accounts.Account{key}
	for _, c := range []struct {
		how, path string
		pool      []accounts.Account
		want      string // path, login and workspace, "" for a 503 with nothing sent
	}{
		{"POST", "/v1/responses", logins, "/backend-api/codex/responses codex workspace"},
		{"POST", "/backend-api/codex/remote/control/client/enroll/start", logins, "/backend-api/codex/remote/control/client/enroll/start codex workspace"},
		{"GET", "/backend-api/wham/usage", logins, "/backend-api/wham/usage codex workspace"},
		{"claude", "/v1/messages", logins, "/v1/messages claude "},
		{"POST", "/responses", keys, "/v1/responses key "},
		{"socket", "/v1/responses", logins, "/backend-api/codex/responses codex workspace"},
		{"socket", "/v1/realtime?intent=quicksilver&model=snapshot", logins, "/backend-api/codex/realtime?intent=quicksilver&model=snapshot codex workspace"},
		{"socket", "/backend-api/codex/realtime", logins, "/backend-api/codex/realtime codex workspace"},
		{"POST", "/backend-api/codex/remote/control/client/enroll/start", keys, ""},
		{"GET", "/backend-api/wham/usage", keys, ""},
	} {
		t.Run(c.how+c.path, func(t *testing.T) {
			got := ""
			p := newPooled(t, func(w http.ResponseWriter, r *http.Request) {
				who := strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "-token")
				got = r.URL.RequestURI() + " " + who + " " + r.Header.Get("ChatGPT-Account-ID")
				onSockets(func(string) []string { return nil })(w, r)
			}, c.pool)
			status := http.StatusNoContent
			switch c.how {
			case "socket":
				p.socket(c.path)
			case "claude":
				status, _ = p.ask("POST", c.path, `{}`, "X-Claude-Code-Session-Id", "chat")
			default:
				status, _ = p.ask(c.how, c.path, `{}`)
			}
			if got != c.want || (c.want == "") != (status == http.StatusServiceUnavailable) {
				t.Errorf("the provider got %q, want %q. The client got %d", got, c.want, status)
			}
		})
	}
}

// Codex numbers the turns of a chat behind its name, and Claude Code does not.
func TestTheTurnsOfAChatStayOnOneAccount(t *testing.T) {
	served := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	p := newPooled(t, served, []accounts.Account{codexLogin("a"), codexLogin("b")}, scored("a", 0.8), scored("b", 0.8))
	for _, turn := range []string{"talk:4", "talk:7"} {
		p.ask("POST", "/v1/responses/compact", `{}`, "X-Subrouter-Session", turn)
	}
	if chat, _ := p.store.Get("codex", "talk:9"); chat.SessionID != "talk" || p.sent[0] != p.sent[1] || p.sent[0] != chat.AccountID {
		t.Errorf("Codex: %+v, sent as %v", chat, p.sent)
	}
	claude := func(id string) accounts.Account {
		return accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: id + "-token"}
	}
	p = newPooled(t, served, []accounts.Account{claude("a"), claude("b")})
	for range 2 {
		p.ask("POST", "/v1/messages", `{}`, "User-Agent", "claude-cli/2.1.150 (external, sdk-cli)", "X-Claude-Code-Session-Id", "talk")
	}
	if p.sent[0] != p.sent[1] {
		t.Errorf("Claude: sent as %v", p.sent)
	}
}

// Reading a chat's name must not change a byte of the request, or its cache is lost. Nor is one of the
// answer changed.
func TestBodiesPassUnchanged(t *testing.T) {
	const request = "{\n  \"input\": \"keep bytes: \\u2603\",\n  \"metadata\": {\"session_id\": \"json\"},\n  \"array\": [1, true, null]\n}"
	const answer = "event: response.output_text.delta\ndata: {\"delta\":\"hello\"}\n\nevent: response.completed\ndata: {}\n\n"
	p := newPooled(t, func(w http.ResponseWriter, r *http.Request) {
		if got, _ := io.ReadAll(r.Body); string(got) != request || r.ContentLength != int64(len(request)) || r.Header.Get("X-Client-Trace-Id") != "kept" {
			t.Errorf("the provider got %q of %d bytes, traced %q", got, r.ContentLength, r.Header.Get("X-Client-Trace-Id"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, answer)
	}, []accounts.Account{codexLogin("a")})
	if status, got := p.ask("POST", "/v1/responses", request, "Content-Type", "application/json", "X-Client-Trace-ID", "kept"); status != http.StatusAccepted || got != answer {
		t.Errorf("the client got %d %q", status, got)
	}
	if chat, _ := p.store.Get("codex", "json"); chat.AccountID != "a" {
		t.Errorf("the chat that the body names lives on %q", chat.AccountID)
	}
}

// A limit moves the chat to the next account, by HTTP within the turn, and on a socket with a new one. The
// client hears of it only where nobody else can go on.
func TestAUsageLimitMovesTheChat(t *testing.T) {
	const limit = `{"type":"usage_limit_reached","message":"The usage limit has been reached"}`
	const cap = `{"code":"workspace_usage_limit_reached","message":"You hit your spend cap set by the owner of your workspace. Ask an owner to increase your spend cap to continue."}`
	for name, c := range map[string]struct {
		failure string
		alone   bool
		left    float64 // of the other account's week
	}{
		"a limit":                               {limit, false, 0.8},
		"a spend cap":                           {cap, false, 0.8},
		"a limit, and little is left elsewhere": {limit, false, 0.01},
		"a spend cap, and nobody else":          {`{"message":"You hit your spend cap set by the owner of your workspace."}`, true, 0},
	} {
		pool := []accounts.Account{codexLogin("a"), codexLogin("b")}
		if c.alone {
			pool = pool[:1]
		}
		t.Run(name+", by HTTP", func(t *testing.T) {
			p := newPooled(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer a-token" {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"error":`+c.failure+`}`)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}, pool, scored("a", 0.8), scored("b", c.left))
			status, _ := p.ask("POST", "/v1/responses", `{}`, "X-Subrouter-Session", "chat")
			if c.alone {
				p.wants("a", "a")
				if status != http.StatusTooManyRequests {
					t.Errorf("status %d, want the provider's 429", status)
				}
				return
			}
			p.wants("a b", "b")
			if status != http.StatusNoContent {
				t.Errorf("status %d", status)
			}
		})
		t.Run(name+", on a socket", func(t *testing.T) {
			failure := `{"type":"error","error":` + c.failure + `}`
			p := newPooled(t, onSockets(func(string) []string { return []string{failure} }), pool, scored("a", 0.8), scored("b", c.left))
			conn := p.socket("/v1/responses", "X-Subrouter-Session", "chat", "X-Subrouter-Model", "gpt-5.6-sol")
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.6-sol"}`))
			_, body, err := conn.ReadMessage()
			if c.alone {
				p.wants("a", "a")
				if string(body) != failure {
					t.Errorf("the client got %q, %v, want the provider's refusal", body, err)
				}
				return
			}
			if !websocket.IsCloseError(err, websocket.CloseTryAgainLater) {
				t.Errorf("the client got %q, %v, want a close that Codex tries again after", body, err)
			}
			if _, spent := p.marks.ExhaustedUntilFor(accounts.ProviderCodex, "a", ""); !spent {
				t.Error("the limit holds for one model only, want the whole account")
			}
			p.ask("POST", "/v1/responses", `{}`, "X-Subrouter-Session", "chat")
			p.wants("a b", "b")
		})
	}
}

// A model that one account lacks is closed there, and the account is not. Two turns that go out one behind
// the other each keep their own model: only the second is refused. The chat's next socket opens where the
// model is served.
func TestAModelThatAnAccountLacksIsClosedThereAlone(t *testing.T) {
	const lacks = `{"type":"error","error":{"type":"invalid_request_error","message":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}}`
	const done = `{"type":"response.completed","response":{"id":"r"}}`
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	p := newPooled(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for range 2 {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(done))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(lacks))
		_, _, _ = conn.ReadMessage()
	}, []accounts.Account{codexLogin("a"), codexLogin("b")}, scored("a", 0.8), scored("b", 0.8))
	conn := p.socket("/v1/responses", "X-Subrouter-Session", "chat")
	for _, model := range []string{"gpt-5.6-luna", "gpt-5.6-sol"} {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+model+`"}`))
	}
	for _, want := range []string{done, lacks} {
		if _, body, err := conn.ReadMessage(); string(body) != want {
			t.Fatalf("the client got %q, %v, want %q", body, err, want)
		}
	}
	p.socket("/v1/responses", "X-Subrouter-Session", "chat")
	p.wants("a b", "b")
	_, luna := p.marks.ExplicitBlockedUntilFor(accounts.ProviderCodex, "a", "gpt-5.6-luna", time.Now())
	_, sol := p.marks.ExplicitBlockedUntilFor(accounts.ProviderCodex, "a", "gpt-5.6-sol", time.Now())
	_, all := p.marks.ExhaustedUntilFor(accounts.ProviderCodex, "a", "")
	if luna || !sol || all {
		t.Errorf("closed on a: the served model %v, the refused one %v, the account %v; want the refused one alone", luna, sol, all)
	}
}

// Codex sees how the provider ended a socket, and a lost connection as an end too. One that has other
// regions passes the provider's own close on as well, and does not ask again.
func TestASocketsEndReachesTheClient(t *testing.T) {
	for name, c := range map[string]struct {
		how  func(*websocket.Conn)
		code int
		exit bool
	}{
		"complete": {func(conn *websocket.Conn) {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "complete"), time.Now().Add(time.Second))
		}, websocket.CloseNormalClosure, false},
		"lost": {func(conn *websocket.Conn) { _ = conn.NetConn().Close() }, websocket.CloseInternalServerErr, false},
		"refused, with an exit": {func(conn *websocket.Conn) {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "policy"), time.Now().Add(time.Second))
		}, websocket.ClosePolicyViolation, true},
	} {
		t.Run(name, func(t *testing.T) {
			var turns atomic.Int32
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if _, _, err := conn.ReadMessage(); err == nil {
					turns.Add(1)
					c.how(conn)
				}
			}))
			defer upstream.Close()
			server, exit := codexEgressServer(t, mustParseURL(t, upstream.URL), nil, 1), newRegionPool(t, "fra", always(false))
			if c.exit {
				server = newRegionRig(t, &regionPool{name: "local", url: mustParseURL(t, upstream.URL)}, exit).server
			}
			server.codexWebSocketTurnRetryDelay = noTurnRetryDelay
			conn := dialRegionWebSocket(t, newProxyTestServer(t, server.Handler()).URL, "ends")
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","input":[]}`))
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			_, _, err := conn.ReadMessage()
			if !websocket.IsCloseError(err, c.code) || turns.Load() != 1 || exit.creates.Load() != 0 {
				t.Errorf("the client sees %v after %d turns, want close %d after one", err, turns.Load(), c.code)
			}
		})
	}
}

// An answer goes to the turn that it was given for. OpenAI can end a refused turn twice, with an "error" and with
// what its answer still had to say. The second end was taken for a refusal of the turn that had gone out again: it went
// out once more, and from then on each turn got the answer to the one before (found by the review of 2026-12-29).
// A supervisor that judges a new build reads of each turn once, however often it went out (trial.go).
func TestAnAnswerReachesItsOwnTurn(t *testing.T) {
	const burst = `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"Please try again in 1s."}}`
	const full = `{"type":"error","error":{"code":"server_is_overloaded","message":"Selected model is at capacity."}}`
	const created, piece = `{"type":"response.created","response":{"id":"ID"}}`, `{"type":"response.output_text.delta","delta":"to nobody"}`
	const failed = `{"type":"response.failed","response":{"id":"ID","error":{"code":"server_is_overloaded","message":"Selected model is at capacity."}}}`
	const completed = `{"type":"response.completed","response":{"id":"ID","usage":{"input_tokens":200000,"output_tokens":5}}}`
	served := []string{"to one", "to two", "to three", "to four"}
	for name, c := range map[string]struct {
		first, late []string // the answer to the second turn, and what of it comes only after the next message
		client      []string // what it gets for each turn
		provider    string   // the turns that it gets
		asksOn      bool     // the client sends the third turn while the second one waits
		counted     string   // what became of the turns. One that has to come again on another socket counts there anew
	}{
		"a pause, and its answer fails":              {[]string{created, burst, failed}, nil, served, "one two two three four", false, "map[served:4]"},
		"no room, and its answer fails":              {[]string{created, full, failed}, nil, served, "one two two three four", false, "map[served:4]"},
		"no room, and its answer goes on":            {[]string{created, full, piece, completed}, nil, served, "one two two three four", false, "map[served:4]"},
		"no room, and the end comes with the next":   {[]string{created, full}, []string{failed}, served, "one two two three four", false, "map[served:4]"},
		"no room, and nobody knows whose the end is": {[]string{full, failed}, nil, []string{"to one", "close 1012", "to three", "to four"}, "one two two three four", false, "map[elsewhere:1 served:3]"},
		"a pause, and its client asks on":            {[]string{burst}, nil, []string{"to one", "close 1012", "to three", "to four"}, "one two three three four", true, "map[elsewhere:2 served:3]"},
		"its client has a part, and asks the next": {[]string{created, piece, full}, []string{failed},
			[]string{"to one", "to nobody error", "response.failed to three", "to four"}, "one two three four", false, "map[elsewhere:1 served:3]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var got []string
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				var late []string
				for {
					_, turn, err := conn.ReadMessage()
					if err != nil {
						return
					}
					var asked struct{ Input []string }
					_ = json.Unmarshal(turn, &asked)
					mu.Lock()
					got = append(got, asked.Input[0])
					n := len(got)
					mu.Unlock()
					say := func(id int, events ...string) {
						for _, event := range events {
							_ = conn.WriteMessage(websocket.TextMessage, []byte(strings.Replace(event, "ID", fmt.Sprint("resp_", id), 1)))
						}
					}
					say(n-1, late...)
					if late = nil; n == 2 {
						say(n, c.first...)
						late = c.late
						continue
					}
					say(n, created, `{"type":"response.output_text.delta","delta":"to `+asked.Input[0]+`"}`, completed)
				}
			}))
			defer upstream.Close()
			server := codexEgressServer(t, mustParseURL(t, upstream.URL), nil, 1)
			server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: true}
			fastCapacityGaps(server.CodexOverloadFailover, time.Millisecond)
			server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
			server.Traffic = NewTrafficStats(time.Now())
			at := newProxyTestServer(t, server.Handler()).URL
			var conn *websocket.Conn
			var client []string
			for _, turn := range []string{"one", "two", "three", "four"} {
				if conn == nil {
					conn = dialRegionWebSocket(t, at, "chat")
				}
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","input":["`+turn+`"]}`))
				if c.asksOn && turn == "two" {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra","input":["three"]}`))
				}
				var saw []string
				for ends := false; !ends; {
					_, body, err := conn.ReadMessage()
					var event struct{ Type, Delta string }
					_ = json.Unmarshal(body, &event)
					switch end := (*websocket.CloseError)(nil); {
					case errors.As(err, &end):
						saw, ends, conn = append(saw, fmt.Sprint("close ", end.Code)), true, nil
					case err != nil:
						t.Fatalf("turn %s: %v after %q", turn, err, saw)
					case event.Delta != "":
						saw = append(saw, event.Delta)
					case event.Type == "error", event.Type == "response.failed":
						saw, ends = append(saw, event.Type), event.Type == "error"
					case event.Type == "response.completed":
						ends = true
					}
				}
				client = append(client, strings.Join(saw, " "))
			}
			waitUntil(t, "the turns count as "+c.counted, func() bool {
				counted := map[outcome]int{}
				for _, caller := range server.Traffic.Callers() {
					for how, turns := range caller.Turns {
						if turns > 0 {
							counted[how] += turns
						}
					}
				}
				return fmt.Sprint(counted) == c.counted
			})
			mu.Lock()
			defer mu.Unlock()
			if sent := strings.Join(got, " "); !slices.Equal(client, c.client) || sent != c.provider {
				t.Errorf("the client got %q, want %q\nthe provider got %q, want %q", client, c.client, sent, c.provider)
			}
		})
	}
}

// A message goes through as it is, a short one and one with pictures (a real limit of 8 MB cut those).
func TestASocketsMessagesPassUnchanged(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	p := newPooled(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Codex-Window-Id") != "window" {
			t.Errorf("the client's header came as %q", r.Header.Get("X-Codex-Window-Id"))
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			kind, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(kind, body)
		}
	}, []accounts.Account{codexLogin("a")})
	conn := p.socket("/v1/responses", "X-Codex-Window-ID", "window")
	for _, size := range []int{9, 12 << 20, 9} {
		sent := make([]byte, size)
		if _, err := rand.Read(sent); err != nil {
			t.Fatal(err)
		}
		_ = conn.WriteMessage(websocket.BinaryMessage, sent)
		if kind, got, err := conn.ReadMessage(); kind != websocket.BinaryMessage || !bytes.Equal(got, sent) {
			t.Fatalf("%d bytes came back as %d of kind %d: %v", size, len(got), kind, err)
		}
	}
}

// A broken connection or a 408 is not seen: the turn goes out whole once more.
func TestABrokenConnectionIsNotSeen(t *testing.T) {
	t.Parallel()
	const body = `{"model":"gpt-5.5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`
	for name, fails := range map[string]func(*http.Request) (*http.Response, error){
		"it breaks": func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}
		},
		"a 408": func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusRequestTimeout, Header: http.Header{}, Request: r,
				Body: io.NopCloser(strings.NewReader(`{"detail":"Request body read timed out"}`))}, nil
		},
	} {
		for _, path := range []string{"/v1/responses", "/v1/responses/compact"} {
			t.Run(name+path, func(t *testing.T) {
				var sent []string
				server := codexEgressServer(t, mustParseURL(t, "https://chatgpt.com/backend-api/codex"), nil, 1)
				server.CodexOverloadFailover = nil
				server.Transport = proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					got, _ := io.ReadAll(r.Body)
					if sent = append(sent, string(got)); len(sent) == 1 {
						return fails(r)
					}
					return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
				})
				response, err := http.Post(newProxyTestServer(t, server.Handler()).URL+path, "application/json", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				if got, _ := io.ReadAll(response.Body); response.StatusCode != http.StatusAccepted || string(got) != "ok" || !slices.Equal(sent, []string{body, body}) {
					t.Errorf("the client got %d %q, the provider %q", response.StatusCode, got, sent)
				}
			})
		}
	}
}

func TestHandlerProxiesWebSocketWithSelectedAccountAuth(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			t.Fatalf("expected websocket upgrade")
		}
		if got := r.Header.Get("Authorization"); got != "Bearer selected-token" {
			t.Fatalf("Authorization = %q, want selected token", got)
		}
		if got := r.Header.Get("ChatGPT-Account-ID"); got != "acct-1" {
			t.Fatalf("ChatGPT-Account-ID = %q, want acct-1", got)
		}
		if got := r.Header.Get("x-codex-window-id"); got != "window-1" {
			t.Fatalf("x-codex-window-id = %q, want window-1", got)
		}
		for _, header := range []string{"X-Subrouter-Account-ID", "X-Subrouter-Account"} {
			if got := r.Header.Get(header); got != "" {
				t.Fatalf("%s leaked upstream: %q", header, got)
			}
		}

		conn, err := upgrader.Upgrade(w, r, http.Header{"x-codex-turn-state": []string{"turn-1"}})
		if err != nil {
			t.Fatalf("upgrade: %v", err)
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, []byte("ok")); err != nil {
			t.Fatalf("write message: %v", err)
		}
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	stats := NewTrafficStats(time.Now())
	handler := Server{
		Traffic:  stats,
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:        "a@example.com",
			AuthMode:  accounts.AuthModeOAuth,
			Token:     "selected-token",
			AccountID: "acct-1",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
	}.Handler()
	done := make(chan struct{})
	subrouter := newProxyTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		handler.ServeHTTP(w, r)
	}))
	defer subrouter.Close()

	wsURL := "ws" + strings.TrimPrefix(subrouter.URL, "http") + "/v1/responses"
	header := http.Header{
		"x-codex-window-id":      []string{"window-1"},
		"X-Subrouter-Account-ID": []string{"a@example.com"},
		"X-Subrouter-Account":    []string{"a@example.com"},
	}
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	defer conn.Close()
	if got := response.Header.Get("x-codex-turn-state"); got != "turn-1" {
		t.Fatalf("x-codex-turn-state = %q, want turn-1", got)
	}

	_, body, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read message: %v", err)
	}
	if string(body) != "ok" {
		t.Fatalf("message = %q, want ok", string(body))
	}
	_ = conn.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("proxy WebSocket handler did not finish")
	}
	got := stats.Snapshot(nil, time.Now())
	if got.Requests != 1 || got.Responses.Other != 1 || got.Responses.Class2xx != 0 || got.Responses.Class5xx != 0 {
		t.Fatalf("successful WebSocket traffic = %+v, want one 101 response", got)
	}
}

// Nothing else hears it when an open Codex socket does not count among what runs on its account.
func TestWebSocketTracksInflightUntilConnectionCloses(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	upstreamStarted := make(chan struct{})
	upstreamRelease := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		close(upstreamStarted)
		<-upstreamRelease
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{
		AccountID: "a@example.com", Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1,
	}}))
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID: "a@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "selected-token",
		}},
		Sessions:     store,
		SchedulerRef: ref,
		MaxBodyBytes: 1024,
	}.Handler()
	proxy := newProxyTestServer(t, handler)
	defer proxy.Close()

	wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + "/v1/responses"
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"X-Codex-Session-ID": []string{"ws-inflight"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}
	defer conn.Close()
	<-upstreamStarted

	key := selectacct.ScoreKey(accounts.ProviderCodex, "a@example.com")
	if got := ref.InflightCounts()[key]; got != 1 {
		t.Fatalf("websocket inflight = %d, want 1", got)
	}

	close(upstreamRelease)
	_ = conn.Close()
	deadline := time.Now().Add(time.Second)
	for len(ref.InflightCounts()) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := ref.InflightCounts(); got != nil {
		t.Fatalf("websocket inflight after close = %v, want nil", got)
	}
}

func TestWebSocketCommitsSchedulerRerouteOnlyAfterBothUpgradesSucceed(t *testing.T) {
	for _, test := range []struct {
		name         string
		upgrades     bool
		breakStore   bool
		wantCommit   bool
		wantReadOkay bool
	}{
		{name: "upstream rejects", upgrades: false},
		{name: "both upgrades succeed", upgrades: true, wantCommit: true, wantReadOkay: true},
		{name: "assignment persistence fails", upgrades: true, breakStore: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") != "Bearer fresh-token" {
					t.Errorf("Authorization = %q, want scheduler-selected account", request.Header.Get("Authorization"))
				}
				if !test.upgrades {
					http.Error(w, "try later", http.StatusServiceUnavailable)
					return
				}
				conn, err := upgrader.Upgrade(w, request, nil)
				if err != nil {
					t.Errorf("upstream upgrade: %v", err)
					return
				}
				defer conn.Close()
				_ = conn.WriteMessage(websocket.TextMessage, []byte("ok"))
			}))
			defer upstream.Close()
			upstreamURL, err := url.Parse(upstream.URL)
			if err != nil {
				t.Fatal(err)
			}
			storePath := filepath.Join(t.TempDir(), "sessions.json")
			store, err := session.NewStore(storePath)
			if err != nil {
				t.Fatal(err)
			}
			const sessionID = "ws-scheduler-success-boundary"
			if _, err := store.Put("codex", sessionID, "spent@example.com", ""); err != nil {
				t.Fatal(err)
			}
			if test.breakStore {
				if err := os.Remove(storePath); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(storePath, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			handler := Server{
				Upstream: upstreamURL,
				Accounts: []accounts.Account{
					{ID: "spent@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "spent-token"},
					{ID: "fresh@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fresh-token"},
				},
				Sessions: store,
				// Cold: the reroute is a below-floor move, not an eviction, and a
				// warm session keeps its account until that account is evicted.
				ActiveSessions: coldActiveSessions(),
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
					{AccountID: "spent@example.com", Provider: accounts.ProviderCodex, Headroom: 0.01, ShortHeadroom: 0.01},
					{AccountID: "fresh@example.com", Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1},
				})),
				MaxBodyBytes: 1024,
			}.Handler()
			proxy := newProxyTestServer(t, handler)
			defer proxy.Close()

			wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + "/v1/responses"
			conn, response, dialErr := websocket.DefaultDialer.Dial(wsURL, http.Header{"X-Codex-Session-ID": []string{sessionID}})
			if test.upgrades {
				if dialErr != nil {
					t.Fatalf("dial: %v", dialErr)
				}
				defer conn.Close()
				_, _, readErr := conn.ReadMessage()
				if test.wantReadOkay && readErr != nil {
					t.Fatalf("read: %v", readErr)
				}
				if !test.wantReadOkay && readErr == nil {
					t.Fatal("websocket remained usable after sticky assignment persistence failed")
				}
			} else if dialErr == nil {
				conn.Close()
				t.Fatal("websocket unexpectedly upgraded")
			}
			if response != nil && response.Body != nil {
				response.Body.Close()
			}

			assignment, ok := store.Get("codex", sessionID)
			if !ok {
				t.Fatal("sticky assignment disappeared")
			}
			want := "spent@example.com"
			if test.wantCommit {
				want = "fresh@example.com"
			}
			if assignment.AccountID != want {
				t.Fatalf("sticky assignment = %q, want %q", assignment.AccountID, want)
			}
		})
	}
}

func TestHandlerRejectsCrossOriginBrowserWebSocketBeforeUpstreamDial(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		http.Error(w, "unexpected upstream dial", http.StatusInternalServerError)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "a@example.com",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "selected-token",
		}},
		Sessions:  store,
		Scheduler: selectacct.NewScheduler(nil),
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	wsURL := "ws" + strings.TrimPrefix(subrouter.URL, "http") + "/v1/responses"
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Origin": []string{"https://attacker.example"},
	})
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil {
		t.Fatal("cross-origin websocket upgrade succeeded")
	}
	if response == nil {
		t.Fatal("cross-origin websocket upgrade returned no HTTP response")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", response.StatusCode)
	}
	if got := upstreamHits.Load(); got != 0 {
		t.Fatalf("cross-origin request dialed upstream %d times, want 0", got)
	}
}

func TestHandlerRejectsOversizedWebSocketMessage(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		messageType, body, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.WriteMessage(messageType, body)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "a@example.com",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "selected-token",
		}},
		Sessions:  store,
		Scheduler: selectacct.NewScheduler(nil),
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	wsURL := "ws" + strings.TrimPrefix(subrouter.URL, "http") + "/v1/responses"
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	defer conn.Close()
	if err := conn.WriteMessage(websocket.BinaryMessage, make([]byte, maxWebSocketMessageBytes+1)); err != nil {
		t.Fatalf("write oversized message: %v", err)
	}
	_, _, err = conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) {
		t.Fatalf("read error = %v, want websocket close", err)
	}
	if closeErr.Code != websocket.CloseMessageTooBig {
		t.Fatalf("close code = %d, want %d", closeErr.Code, websocket.CloseMessageTooBig)
	}
}

func TestHandlerDoesNotNegotiateWebSocketCompression(t *testing.T) {
	var upstreamExtensions atomic.Value
	upstreamExtensions.Store("")
	upgrader := websocket.Upgrader{
		CheckOrigin:       func(_ *http.Request) bool { return true },
		EnableCompression: true,
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamExtensions.Store(r.Header.Get("Sec-WebSocket-Extensions"))
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("ok"))
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "a@example.com",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "selected-token",
		}},
		Sessions:  store,
		Scheduler: selectacct.NewScheduler(nil),
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	dialer := *websocket.DefaultDialer
	dialer.EnableCompression = true
	wsURL := "ws" + strings.TrimPrefix(subrouter.URL, "http") + "/v1/responses"
	conn, response, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	defer conn.Close()
	if got := response.Header.Get("Sec-WebSocket-Extensions"); got != "" {
		t.Fatalf("client compression negotiated: %q", got)
	}
	if got := upstreamExtensions.Load().(string); got != "" {
		t.Fatalf("upstream compression negotiated: %q", got)
	}
}

func TestHandlerProxiesClaudeOAuthSubscriptionRequest(t *testing.T) {
	requestBody := []byte(`{
		"model": "claude-haiku-4-5",
		"max_tokens": 8,
		"system": [
			{
				"type": "text",
				"text": "stable project instructions",
				"cache_control": {"type": "ephemeral", "ttl": "1h"}
			}
		],
		"messages": [
			{"role": "user", "content": "ping"}
		]
	}`)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Path; got != "/v1/messages" {
			t.Fatalf("path = %q, want /v1/messages", got)
		}
		if got := r.URL.Query().Get("beta"); got != "true" {
			t.Fatalf("beta query = %q, want true", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer claude-profile-token" {
			t.Fatalf("Authorization = %q, want Claude profile token", got)
		}
		beta := r.Header.Get("Anthropic-Beta")
		if !strings.Contains(beta, "claude-code-20250219") {
			t.Fatalf("Anthropic-Beta = %q, missing Claude Code beta", beta)
		}
		if !strings.Contains(beta, claudeOAuthBetaHeader) {
			t.Fatalf("Anthropic-Beta = %q, missing OAuth beta", beta)
		}
		if !strings.Contains(beta, "extended-cache-ttl-2025-04-11") {
			t.Fatalf("Anthropic-Beta = %q, missing extended cache TTL beta", beta)
		}
		if got := r.Header.Get("ChatGPT-Account-ID"); got != "" {
			t.Fatalf("ChatGPT-Account-ID = %q, want empty", got)
		}
		if got := r.Header.Get("X-Api-Key"); got != "" {
			t.Fatalf("X-Api-Key = %q, want empty", got)
		}
		if got := r.Header.Get("X-Subrouter-Agent"); got != "" {
			t.Fatalf("X-Subrouter-Agent leaked upstream: %q", got)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(body, []byte(`"cache_control"`)) {
			t.Fatalf("body = %s, missing cache_control", body)
		}
		if !bytes.Contains(body, []byte(`"ttl": "1h"`)) {
			t.Fatalf("body = %s, missing 1h cache TTL", body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	claudeUpstream, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		ClaudeUpstream: claudeUpstream,
		Accounts: []accounts.Account{{
			ID:       "work",
			Provider: accounts.ProviderClaude,
			AuthMode: accounts.AuthModeOAuth,
			Token:    "claude-profile-token",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/messages?beta=true", bytes.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer client-token")
	req.Header.Set("Anthropic-Beta", "claude-code-20250219,extended-cache-ttl-2025-04-11")
	req.Header.Set("X-Api-Key", "client-key")
	req.Header.Set("X-Claude-Code-Session-Id", "claude-session")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}
	assignment, ok := store.Get("claude", "claude-session")
	if !ok {
		t.Fatal("missing Claude session assignment")
	}
	if assignment.AccountID != "work" {
		t.Fatalf("AccountID = %q, want work", assignment.AccountID)
	}
}

func TestHandlerReroutesClaudeWhenStickyAccountRefreshFails(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer good-token" {
			t.Fatalf("Authorization = %q, want good token", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	claudeUpstream, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	claudeStore := agentclaude.Store{Dir: t.TempDir()}
	badDir, err := claudeStore.CreateProfile("bad-profile")
	if err != nil {
		t.Fatal(err)
	}
	goodDir, err := claudeStore.CreateProfile("good-profile")
	if err != nil {
		t.Fatal(err)
	}
	writeClaudeCredential(t, badDir, agentclaude.CredentialInfo{
		AccessToken:  "bad-token",
		RefreshToken: "bad-refresh",
		ExpiresAt:    time.Now().Add(-time.Hour).UnixMilli(),
	})
	writeClaudeCredential(t, goodDir, agentclaude.CredentialInfo{
		AccessToken:  "good-token",
		RefreshToken: "good-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
	})

	refreshClient := &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Status:     "400 Bad Request",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"Refresh token not found or invalid"}`)),
			Request:    req,
		}, nil
	})}
	accountRef := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, nil, refreshClient)
	accountRef.claudeStore = claudeStore
	loaded, err := claudeStore.ListAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	accountRef.accounts = loaded

	sessionStore, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionStore.Put("claude", "claude-session", "bad-profile", ""); err != nil {
		t.Fatal(err)
	}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "bad-profile", Headroom: 0.9, ShortHeadroom: 0.9},
		{AccountID: "good-profile", Headroom: 0.8, ShortHeadroom: 0.8},
	}))
	handler := Server{
		ClaudeUpstream: claudeUpstream,
		AccountRef:     accountRef,
		Sessions:       sessionStore,
		SchedulerRef:   schedulerRef,
		MaxBodyBytes:   1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Claude-Code-Session-Id", "claude-session")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}
	assignment, ok := sessionStore.Get("claude", "claude-session")
	if !ok {
		t.Fatal("missing Claude session assignment")
	}
	if assignment.AccountID != "good-profile" {
		t.Fatalf("sticky AccountID = %q, want good-profile", assignment.AccountID)
	}
}

func TestHandlerHandlesBaseURLHeadProbeLocally(t *testing.T) {
	upstreamCalled := false
	codexUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer codexUpstream.Close()
	claudeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer claudeUpstream.Close()

	codexURL, err := url.Parse(codexUpstream.URL + "/backend-api/codex")
	if err != nil {
		t.Fatal(err)
	}
	claudeURL, err := url.Parse(claudeUpstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		CodexUpstream:  codexURL,
		ClaudeUpstream: claudeURL,
		Accounts: []accounts.Account{
			{ID: "codex-account", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "codex-token"},
			{ID: "claude-account", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "claude-token"},
		},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodHead, subrouter.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "claude-cli/2.1.141 (external, sdk-cli)")
	req.Header.Set("Authorization", "Bearer client-token")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}
	if upstreamCalled {
		t.Fatal("base URL HEAD probe was proxied upstream")
	}
}

func TestHandlerDoesNotProxyUnknownInternalSubrouterPaths(t *testing.T) {
	upstreamCalled := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	codexUpstream, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		CodexUpstream: codexUpstream,
		Accounts: []accounts.Account{{
			ID:       "codex-account",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "oauth-token",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
	}.Handler()

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/_subrouter/newer-cli-endpoint", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
	if upstreamCalled {
		t.Fatal("unknown internal path was proxied upstream")
	}
}

func TestHandlerRefreshesExpiredOAuthBeforeProxying(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir()}
	stale := proxyStoredOAuthAccount("codex@example.com", "old", time.Now().Add(-time.Hour))
	fresh := proxyStoredOAuthAccount("codex@example.com", "new", time.Now().Add(time.Hour))
	if err := store.SaveStored(stale); err != nil {
		t.Fatal(err)
	}
	staleAccount, ok := stale.Account(stale.SourcePath(store))
	if !ok {
		t.Fatal("stale account did not convert")
	}
	freshAccount, ok := fresh.Account(fresh.SourcePath(store))
	if !ok {
		t.Fatal("fresh account did not convert")
	}

	refreshClient := &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			t.Fatalf("refresh method = %s", req.Method)
		}
		body, _ := json.Marshal(map[string]string{
			"access_token":  fresh.Auth.Tokens.AccessToken,
			"refresh_token": fresh.Auth.Tokens.RefreshToken,
			"id_token":      fresh.Auth.Tokens.IDToken,
		})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != freshAccount.AuthorizationHeader() {
			t.Fatalf("Authorization = %q, want refreshed token", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	codexUpstream, err := url.Parse(upstream.URL + "/backend-api/codex")
	if err != nil {
		t.Fatal(err)
	}
	sessionStore, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}

	handler := Server{
		CodexUpstream: codexUpstream,
		Accounts:      []accounts.Account{staleAccount},
		AccountRef:    NewAccountRef(store, []accounts.Account{staleAccount}, refreshClient),
		Sessions:      sessionStore,
		Scheduler:     selectacct.NewScheduler(nil),
		MaxBodyBytes:  1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	response, err := http.Post(subrouter.URL+"/v1/responses", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}

	stored, ok, err := store.FindStored("codex@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || stored.Auth.Tokens.RefreshToken != fresh.Auth.Tokens.RefreshToken {
		t.Fatalf("stored refresh token was not updated")
	}
}

func TestAccountStatusEndpointValidatesRefreshToken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir()}
	stale := proxyStoredOAuthAccount("codex@example.com", "old", time.Now().Add(-time.Hour))
	fresh := proxyStoredOAuthAccount("codex@example.com", "new", time.Now().Add(time.Hour))
	if err := store.SaveStored(stale); err != nil {
		t.Fatal(err)
	}
	staleAccount, ok := stale.Account(stale.SourcePath(store))
	if !ok {
		t.Fatal("stale account did not convert")
	}
	refreshClient := &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := json.Marshal(map[string]string{
			"access_token":  fresh.Auth.Tokens.AccessToken,
			"refresh_token": fresh.Auth.Tokens.RefreshToken,
			"id_token":      fresh.Auth.Tokens.IDToken,
		})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})}
	sessionStore, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Accounts:     []accounts.Account{staleAccount},
		AccountRef:   NewAccountRef(store, []accounts.Account{staleAccount}, refreshClient),
		Sessions:     sessionStore,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
	}.Handler()

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, loopbackAdminRequest(http.MethodPost, "/_subrouter/account-status", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var statuses []AccountStatus
	if err := json.Unmarshal(recorder.Body.Bytes(), &statuses); err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || !statuses[0].AuthValid || !statuses[0].Refreshed {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}
}

func TestUsageStatusEndpointFetchesUsageWithoutForcingFreshRefresh(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir()}
	fresh := proxyStoredOAuthAccount("codex@example.com", "fresh", time.Now().Add(time.Hour))
	if err := store.SaveStored(fresh); err != nil {
		t.Fatal(err)
	}
	if err := accounts.WriteActiveCodexAuth(fresh.Auth); err != nil {
		t.Fatal(err)
	}
	account, ok := fresh.Account(fresh.SourcePath(store))
	if !ok {
		t.Fatal("fresh account did not convert")
	}
	client := &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "auth.openai.com" {
			t.Fatalf("usage-status should not force OAuth refresh for a fresh access token")
		}
		if req.URL.Path != "/backend-api/wham/usage" {
			t.Fatalf("unexpected path: %s", req.URL.Path)
		}
		body, _ := json.Marshal(map[string]any{
			"plan_type": "pro",
			"rate_limit": map[string]any{
				"primary_window": map[string]any{
					"used_percent":         float64(20),
					"limit_window_seconds": int64((5 * time.Hour) / time.Second),
					"reset_after_seconds":  int64(time.Hour / time.Second),
				},
			},
			"complimentary_session_reset": map[string]any{
				"available": true,
			},
		})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})}
	sessionStore, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Accounts:     []accounts.Account{account},
		AccountRef:   NewAccountRef(store, []accounts.Account{account}, client),
		Sessions:     sessionStore,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
	}.Handler()

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, loopbackAdminRequest(http.MethodGet, "/_subrouter/usage-status", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var statuses []AccountUsageStatus
	if err := json.Unmarshal(recorder.Body.Bytes(), &statuses); err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || !statuses[0].AuthValid || statuses[0].Refreshed || statuses[0].PlanType != "pro" || !statuses[0].Active {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}
	if statuses[0].ComplimentaryReset == nil || !statuses[0].ComplimentaryReset.Available {
		t.Fatalf("missing complimentary reset status: %+v", statuses[0].ComplimentaryReset)
	}
}

func TestUsageStatusEndpointIncludesClaudeRequestTimeExhaustion(t *testing.T) {
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	ref.MarkExhaustedUntil(accounts.ProviderClaude, "claude@example.com", "", time.Now().Add(2*time.Hour))
	handler := Server{
		Accounts: []accounts.Account{{
			ID:       "claude@example.com",
			Provider: accounts.ProviderClaude,
			AuthMode: accounts.AuthModeOAuth,
			Email:    "claude@example.com",
		}},
		SchedulerRef: ref,
		MaxBodyBytes: 1024,
	}.Handler()

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, loopbackAdminRequest(http.MethodGet, "/_subrouter/usage-status", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var statuses []AccountUsageStatus
	if err := json.Unmarshal(recorder.Body.Bytes(), &statuses); err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 {
		t.Fatalf("statuses = %+v, want one", statuses)
	}
	for _, window := range statuses[0].Windows {
		if window.Name == fableWindow {
			if window.UsedPercent != 100 || window.ResetAfterSeconds <= 0 {
				t.Fatalf("Fable window = %+v, want saturated with reset", window)
			}
			if window.Feature != models.Fable {
				t.Fatalf("Fable Feature = %q, want %q", window.Feature, models.Fable)
			}
			return
		}
	}
	t.Fatalf("missing Fable window: %+v", statuses[0].Windows)
}

func TestReloadAccountsHotLoadsNewAccountWithoutRestart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	accountStore := accounts.CodexStore{Dir: t.TempDir()}
	initial := proxyStoredOAuthAccount("old@example.com", "old", time.Now().Add(time.Hour))
	added := proxyStoredOAuthAccount("new@example.com", "new", time.Now().Add(time.Hour))
	if err := accountStore.SaveStored(initial); err != nil {
		t.Fatal(err)
	}
	initialAccount, ok := initial.Account(initial.SourcePath(accountStore))
	if !ok {
		t.Fatal("initial account did not convert")
	}
	upstreamAuthorizations := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamAuthorizations <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	codexUpstream, err := url.Parse(upstream.URL + "/backend-api/codex")
	if err != nil {
		t.Fatal(err)
	}
	sessionStore, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	accountRef := NewAccountRef(accountStore, []accounts.Account{initialAccount}, nil)
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "old@example.com", Headroom: 0.90, ShortHeadroom: 0.90},
	}))
	handler := Server{
		CodexUpstream: codexUpstream,
		AccountRef:    accountRef,
		Sessions:      sessionStore,
		SchedulerRef:  schedulerRef,
		MaxBodyBytes:  1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	if err := accountStore.SaveStored(added); err != nil {
		t.Fatal(err)
	}
	reloadReq, err := http.NewRequest(http.MethodPost, subrouter.URL+"/_subrouter/reload-accounts", nil)
	if err != nil {
		t.Fatal(err)
	}
	reloadResp, err := http.DefaultClient.Do(reloadReq)
	if err != nil {
		t.Fatal(err)
	}
	if reloadResp.StatusCode != http.StatusOK {
		defer reloadResp.Body.Close()
		body, _ := io.ReadAll(reloadResp.Body)
		t.Fatalf("reload status = %d, body = %s", reloadResp.StatusCode, string(body))
	}
	var payload struct {
		OK       bool `json:"ok"`
		Accounts int  `json:"accounts"`
	}
	if err := json.NewDecoder(reloadResp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if err := reloadResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if !payload.OK || payload.Accounts != 2 {
		t.Fatalf("reload payload = %+v, want 2 accounts", payload)
	}

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "new-session")
	req.Header.Set("X-Subrouter-Account-ID", "new@example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if got := <-upstreamAuthorizations; got != "Bearer "+added.Auth.Tokens.AccessToken {
		t.Fatalf("Authorization = %q, want new account token", got)
	}
}

// A voice call begins with a form that ChatGPT gets as JSON, and is joined by a socket to OpenAI's API,
// which has to come from the same account.
func TestAVoiceCallAndItsSocketUseOneAccount(t *testing.T) {
	first, second := codexLogin("a"), codexLogin("b")
	first.AccountID, second.AccountID = "workspace-a", "workspace-b"
	var workspaces []string
	p := newPooled(t, func(w http.ResponseWriter, r *http.Request) {
		workspaces = append(workspaces, r.Header.Get("ChatGPT-Account-ID"))
		if websocket.IsWebSocketUpgrade(r) {
			if r.URL.Path != "/v1/live/rtc_test" {
				t.Errorf("the socket went to %s", r.URL.Path)
			}
			onSockets(func(string) []string { return nil })(w, r)
			return
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || string(body["sdp"]) != `"v=offer"` || string(body["session"]) != `{"type":"realtime","id":"client-session"}` {
			t.Errorf("the call came as %s, %v", body, err)
		}
		if at := r.URL.Path + "?" + r.URL.Query().Get("intent") + "," + r.URL.Query().Get("architecture"); at != "/backend-api/codex/realtime/calls?quicksilver,avas" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("the call came to %s as %s", at, r.Header.Get("Content-Type"))
		}
		w.Header().Set("Location", "/backend-api/codex/realtime/calls/rtc_test")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "v=0\r\n")
	}, []accounts.Account{first, second}, scored("a", 0.8), scored("b", 0.8))
	const form = "--edge\r\nContent-Disposition: form-data; name=\"sdp\"\r\nContent-Type: application/sdp\r\n\r\nv=offer\r\n" +
		"--edge\r\nContent-Disposition: form-data; name=\"session\"\r\nContent-Type: application/json\r\n\r\n" + `{"type":"realtime","id":"client-session"}` + "\r\n--edge--\r\n"
	if status, _ := p.ask("POST", "/v1/live", form, "Content-Type", "multipart/form-data; boundary=edge", "X-Subrouter-Session", "voice"); status != http.StatusCreated {
		t.Fatalf("the call got %d, want 201", status)
	}
	p.socket("/v1/live/rtc_test", "X-Subrouter-Session", "voice")
	if len(p.sent) != 2 || p.sent[0] != p.sent[1] || workspaces[0] != workspaces[1] {
		t.Errorf("sent as %v of %v, want both from one account", p.sent, workspaces)
	}
}

func TestHandlerRejectsUnknownOrInvalidRealtimeSidebandBeforeUpstream(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { calls.Add(1) }))
	defer upstream.Close()
	apiURL, _ := url.Parse(upstream.URL)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{APIUpstream: apiURL, Accounts: []accounts.Account{{ID: "oauth", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "token"}}, Sessions: store, Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1024}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()
	for _, path := range []string{"/v1/live/missing", "/v1/live/a/b"} {
		resp, err := http.Get(subrouter.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status=%d", path, resp.StatusCode)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("upstream calls = %d", calls.Load())
	}
}

type proxyRoundTripFunc func(*http.Request) (*http.Response, error)

func (f proxyRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func writeClaudeCredential(t *testing.T, dir string, credential agentclaude.CredentialInfo) {
	t.Helper()
	body, err := json.Marshal(map[string]agentclaude.CredentialInfo{"claudeAiOauth": credential})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func proxyStoredOAuthAccount(email, tokenPrefix string, exp time.Time) accounts.StoredCodexAccount {
	return accounts.StoredCodexAccount{
		Email:                 email,
		OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin,
		AddedAt:               time.Now().UTC().Format(time.RFC3339),
		Auth: accounts.CodexAuthFile{AuthMode: "chatgpt", Tokens: &accounts.CodexTokens{
			AccountID:    "workspace:" + email,
			AccessToken:  proxyTestCodexJWT(email, tokenPrefix+"-access", exp),
			RefreshToken: tokenPrefix + "-refresh",
			IDToken:      proxyTestCodexJWT(email, tokenPrefix+"-id", exp),
		}},
	}
}

func proxyTestCodexJWT(email, jwtID string, exp time.Time) string {
	header, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	payload, _ := json.Marshal(map[string]any{
		"exp":                         exp.Unix(),
		"iat":                         time.Now().Add(-time.Minute).Unix(),
		"jti":                         jwtID,
		"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": "user:" + email},
		"https://api.openai.com/profile": map[string]any{
			"email": email,
		},
	})
	return base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestHandlerUsesExplicitSubrouterAccountID(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Path; got != "/v1/responses" {
			t.Fatalf("path = %q, want /v1/responses", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer api-token" {
			t.Fatalf("Authorization = %q, want API token", got)
		}
		if got := r.Header.Get("X-Subrouter-Account-ID"); got != "" {
			t.Fatalf("X-Subrouter-Account-ID leaked upstream: %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	apiUpstream, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		APIUpstream: apiUpstream,
		Accounts: []accounts.Account{
			{ID: "oauth@example.com", AuthMode: accounts.AuthModeOAuth, Token: "oauth-token"},
			{ID: "apikey:team-codex-1", AuthMode: accounts.AuthModeAPIKey, Token: "api-token"},
		},
		Sessions: store,
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "oauth@example.com", Headroom: 1, ShortHeadroom: 1},
			{AccountID: "apikey:team-codex-1", Headroom: 0.01, ShortHeadroom: 0.01},
		}),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "session-1")
	req.Header.Set("X-Subrouter-Account-ID", "team-codex-1")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}

	assignment, ok := store.Get("codex", "session-1")
	if !ok {
		t.Fatal("missing assignment")
	}
	if assignment.AccountID != "apikey:team-codex-1" {
		t.Fatalf("AccountID = %q, want apikey:team-codex-1", assignment.AccountID)
	}
}

func TestHandlerUsesClaudeAPIKeyHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Path; got != "/v1/messages" {
			t.Fatalf("path = %q, want /v1/messages", got)
		}
		if got := r.Header.Get("X-Api-Key"); got != "anthropic-key" {
			t.Fatalf("X-Api-Key = %q, want API key", got)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Fatalf("Authorization leaked upstream: %q", got)
		}
		if strings.Contains(r.Header.Get("Anthropic-Beta"), "oauth-2025-04-20") {
			t.Fatalf("OAuth beta sent for API-key Claude account: %q", r.Header.Get("Anthropic-Beta"))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	claudeUpstream, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		ClaudeUpstream: claudeUpstream,
		Accounts: []accounts.Account{{
			ID:       "claude:team-key",
			Provider: accounts.ProviderClaude,
			AuthMode: accounts.AuthModeAPIKey,
			Token:    "anthropic-key",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer subrouter-client-token")
	req.Header.Set("X-Subrouter-Agent", "claude")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}
}

func TestNewOutboundTransportUsesPinnedAddressFamiliesAndPooledHTTP1(t *testing.T) {
	transport := NewOutboundTransport()
	if transport.DisableKeepAlives {
		t.Fatal("DisableKeepAlives = true, want pooled connections")
	}
	if transport.DialContext == nil {
		t.Fatal("DialContext = nil, want address-family-pinned dialer")
	}
	if transport.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 = true, want false")
	}
	if transport.TLSNextProto == nil {
		t.Fatal("TLSNextProto = nil, want empty map to disable HTTP/2")
	}
	if len(transport.TLSNextProto) != 0 {
		t.Fatalf("TLSNextProto = %#v, want empty map", transport.TLSNextProto)
	}
	if transport.TLSClientConfig == nil {
		t.Fatal("TLSClientConfig = nil, want ALPN constrained to HTTP/1.1")
	}
	if got := strings.Join(transport.TLSClientConfig.NextProtos, ","); got != "http/1.1" {
		t.Fatalf("NextProtos = %q, want http/1.1", got)
	}
}

func TestHandlerLogsUpstreamResponseStreamReadErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("response writer cannot hijack")
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			t.Fatalf("hijack: %v", err)
		}
		defer conn.Close()
		if _, err := rw.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n"); err != nil {
			t.Fatalf("write partial chunked response: %v", err)
		}
		if err := rw.Flush(); err != nil {
			t.Fatalf("flush partial chunked response: %v", err)
		}
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The proxy logs from its own goroutine while the assertions below read the
	// buffer, so an unsynchronised bytes.Buffer is a data race the race detector
	// reports on every run.
	logs := &syncBuffer{}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "a@example.com",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "a-token",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		Logger:       slog.New(slog.NewTextHandler(logs, nil)),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses/compact", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "codex-session:7")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(io.Discard, response.Body)
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if copyErr == nil {
		t.Fatal("copy error = nil, want truncated upstream response error")
	}

	gotLogs := logs.String()
	if !strings.Contains(gotLogs, "proxy response stream read failed") {
		t.Fatalf("logs missing stream read failure:\n%s", gotLogs)
	}
	if !strings.Contains(gotLogs, "path=/v1/responses/compact") {
		t.Fatalf("logs missing compact path:\n%s", gotLogs)
	}
	if strings.Contains(gotLogs, "a-token") {
		t.Fatalf("logs leaked token:\n%s", gotLogs)
	}
}

func TestHandlerRecordsHTTPTranscriptBodies(t *testing.T) {
	t.Parallel()
	requestBody := []byte(`{"session_id":"codex-session:0","input":"hello"}`)
	responseBody := []byte("event: done\ndata: {}\n\n")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := w.Write(responseBody); err != nil {
			t.Fatal(err)
		}
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	transcripts := transcript.NewRecorder(filepath.Join(t.TempDir(), "transcripts"))
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "a@example.com",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "a-token",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
		Transcripts:  transcripts,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", bytes.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer client-token")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}

	events := readTranscriptEventsEventually(t, transcripts.PathForSession("codex", "codex-session:0"), 3)
	assertTranscriptPayload(t, events, "http_body", "client_to_upstream", requestBody)
	assertTranscriptPayload(t, events, "http_body", "upstream_to_client", responseBody)
	if got := events[0]["payload"].(map[string]any)["agent_type"]; got != "codex" {
		t.Fatalf("agent_type = %v, want codex", got)
	}
	if got := events[0]["payload"].(map[string]any)["agent_session_id"]; got != "codex-session" {
		t.Fatalf("agent_session_id = %v, want codex-session", got)
	}
	if got := events[0]["payload"].(map[string]any)["codex_session_id"]; got != "codex-session" {
		t.Fatalf("codex_session_id = %v, want codex-session", got)
	}
	headers := events[0]["payload"].(map[string]any)["headers"].(map[string]any)
	if got := headers["Authorization"].([]any)[0]; got != "<redacted>" {
		t.Fatalf("Authorization header = %v, want redacted", got)
	}
}

// Nothing else hears it when a transcript lacks what a message of a socket said, or which side said it.
func TestHandlerRecordsWebSocketTranscriptMessages(t *testing.T) {
	t.Parallel()
	clientPayload := []byte(`{"encrypted_content":"client-ciphertext","prompt_cache_key":"cache-key"}`)
	upstreamPayload := []byte(`{"encrypted_content":"upstream-ciphertext"}`)
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Fatalf("upgrade: %v", err)
		}
		defer conn.Close()
		messageType, body, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read message: %v", err)
		}
		if messageType != websocket.TextMessage {
			t.Fatalf("message type = %d, want text", messageType)
		}
		if !bytes.Equal(body, clientPayload) {
			t.Fatalf("client payload = %q, want %q", body, clientPayload)
		}
		if err := conn.WriteMessage(websocket.TextMessage, upstreamPayload); err != nil {
			t.Fatalf("write message: %v", err)
		}
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	transcripts := transcript.NewRecorder(filepath.Join(t.TempDir(), "transcripts"))
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "a@example.com",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "a-token",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
		Transcripts:  transcripts,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	wsURL := "ws" + strings.TrimPrefix(subrouter.URL, "http") + "/v1/responses"
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"X-Codex-Window-ID": []string{"codex-ws:0"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, clientPayload); err != nil {
		t.Fatalf("write message: %v", err)
	}
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read message: %v", err)
	}

	events := readTranscriptEventsEventually(t, transcripts.PathForSession("codex", "codex-ws:0"), 3)
	assertTranscriptPayload(t, events, "websocket_message", "client_to_upstream", clientPayload)
	assertTranscriptPayload(t, events, "websocket_message", "upstream_to_client", upstreamPayload)
}

func TestHandlerStoresUserEmailAndStripsSubrouterHeaders(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Subrouter-Session"); got != "" {
			t.Fatalf("X-Subrouter-Session = %q, want empty", got)
		}
		if got := r.Header.Get("X-Subrouter-Agent"); got != "" {
			t.Fatalf("X-Subrouter-Agent = %q, want empty", got)
		}
		if got := r.Header.Get("X-Subrouter-User-Email"); got != "" {
			t.Fatalf("X-Subrouter-User-Email = %q, want empty", got)
		}
		if got := r.Header.Get("X-Subrouter-User"); got != "" {
			t.Fatalf("X-Subrouter-User = %q, want empty", got)
		}
		if got := r.Header.Get("X-User-Email"); got != "" {
			t.Fatalf("X-User-Email = %q, want empty", got)
		}
		if got := r.Header.Get("X-Trace-ID"); got != "trace-1" {
			t.Fatalf("X-Trace-ID = %q, want trace-1", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	transcripts := transcript.NewRecorder(filepath.Join(t.TempDir(), "transcripts"))
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "a@example.com",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "a-token",
		}},
		Sessions:     store,
		Transcripts:  transcripts,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	// A Claude model turn: a Claude request on any other path is a side
	// request (sideChannelRequest) and pins nothing.
	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "session-1")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-User-Email", "Alice <Alice@Example.COM>")
	req.Header.Set("X-Subrouter-User", "bob@example.com")
	req.Header.Set("X-User-Email", "carol@example.com")
	req.Header.Set("X-Trace-ID", "trace-1")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}

	assignments := store.All()
	if len(assignments) != 1 {
		t.Fatalf("len(assignments) = %d, want 1", len(assignments))
	}
	assignment := assignments[0]
	if assignment.AgentType != "claude" {
		t.Fatalf("AgentType = %q, want claude", assignment.AgentType)
	}
	if assignment.SessionID != "session-1" {
		t.Fatalf("SessionID = %q, want session-1", assignment.SessionID)
	}
	if assignment.AccountID != "a@example.com" {
		t.Fatalf("AccountID = %q, want a@example.com", assignment.AccountID)
	}
	if assignment.UserEmail != "alice@example.com" {
		t.Fatalf("UserEmail = %q, want alice@example.com", assignment.UserEmail)
	}
	events := readTranscriptEventsEventually(t, transcripts.PathForSession("claude", "session-1"), 1)
	encoded, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "alice@example.com") {
		t.Fatalf("transcript metadata exposed the full user email: %s", encoded)
	}
	if !strings.Contains(string(encoded), userEmailHash("alice@example.com")) {
		t.Fatalf("transcript metadata omitted the user hash: %s", encoded)
	}
}

func TestHandlerRoutesSparkModelUsingSparkQuota(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "normal-healthy@example.com", AuthMode: accounts.AuthModeOAuth, Token: "normal-token"},
			{ID: "spark-healthy@example.com", AuthMode: accounts.AuthModeOAuth, Token: "spark-token"},
		},
		Sessions: store,
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			selectacct.ScoreFromLimitWindowsAt("normal-healthy@example.com", 0, []selectacct.LimitWindow{
				{Name: "primary", UsedPercent: 1, LimitWindowSeconds: 5 * 60 * 60},
				{Name: "secondary", UsedPercent: 2, LimitWindowSeconds: 7 * 24 * 60 * 60},
				{Name: "GPT-5.3-Codex-Spark/primary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 100, LimitWindowSeconds: 5 * 60 * 60},
				{Name: "GPT-5.3-Codex-Spark/secondary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60},
			}, time.Now()),
			selectacct.ScoreFromLimitWindowsAt("spark-healthy@example.com", 0, []selectacct.LimitWindow{
				{Name: "primary", UsedPercent: 100, LimitWindowSeconds: 5 * 60 * 60},
				{Name: "secondary", UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60},
				{Name: "GPT-5.3-Codex-Spark/primary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 1, LimitWindowSeconds: 5 * 60 * 60},
				{Name: "GPT-5.3-Codex-Spark/secondary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 2, LimitWindowSeconds: 7 * 24 * 60 * 60},
			}, time.Now()),
		}),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "spark-session")
	req.Header.Set("X-Subrouter-Model", "GPT-5.3-Codex-Spark")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}
	if strings.Join(auths, "\x00") != "Bearer spark-token" {
		t.Fatalf("auths = %#v, want Spark account", auths)
	}
}

func TestHandlerKeepsActiveStickySessionWhenAssignedAccountBelowRetentionHeadroom(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()

		block := false
		if r.URL.Path == "/v1/responses" {
			firstOnce.Do(func() {
				block = true
				close(firstStarted)
			})
		}
		if block {
			<-releaseFirst
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "session-1", "low@example.com", ""); err != nil {
		t.Fatal(err)
	}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "low@example.com", Headroom: 0.90, ShortHeadroom: 0.90},
		{AccountID: "healthy@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
	}))
	active := NewActiveSessions()
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "low@example.com", AuthMode: accounts.AuthModeOAuth, Token: "low-token"},
			{ID: "healthy@example.com", AuthMode: accounts.AuthModeOAuth, Token: "healthy-token"},
		},
		Sessions:       store,
		ActiveSessions: active,
		SchedulerRef:   schedulerRef,
		MaxBodyBytes:   1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	firstReq, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	firstReq.Header.Set("X-Subrouter-Session", "session-1")
	firstErr := make(chan error, 1)
	go func() {
		response, err := http.DefaultClient.Do(firstReq)
		if err != nil {
			firstErr <- err
			return
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			firstErr <- err
			return
		}
		if response.StatusCode != http.StatusNoContent {
			firstErr <- fmt.Errorf("first status = %d, want 204", response.StatusCode)
			return
		}
		firstErr <- nil
	}()

	select {
	case <-firstStarted:
	case err := <-firstErr:
		t.Fatalf("first request finished before becoming active: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first request to become active")
	}

	// Degrade the assigned account mid-session. Stated as a burn rate -- 80% of
	// the 5h window gone with four hours left -- because a bare level no longer
	// makes an account unroutable, so the old 0.10 fixture would leave it
	// perfectly usable and this test would assert nothing.
	schedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "low@example.com", Headroom: 0.20, ShortHeadroom: 0.20,
			ShortWindowSeconds: 5 * 60 * 60, ShortResetAfterSeconds: 4 * 60 * 60},
		{AccountID: "healthy@example.com", Headroom: 0.90, ShortHeadroom: 0.90,
			ShortWindowSeconds: 5 * 60 * 60, ShortResetAfterSeconds: 4 * 60 * 60},
	}))

	secondReq, err := http.NewRequest(http.MethodGet, subrouter.URL+"/backend-api/codex/analytics-events/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	secondReq.Header.Set("X-Subrouter-Session", "session-1")
	secondResp, err := http.DefaultClient.Do(secondReq)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, secondResp.Body); err != nil {
		t.Fatal(err)
	}
	if err := secondResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if secondResp.StatusCode != http.StatusNoContent {
		t.Fatalf("second status = %d, want 204", secondResp.StatusCode)
	}

	close(releaseFirst)
	if err := <-firstErr; err != nil {
		t.Fatal(err)
	}

	compact := func(name string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses/compact", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Subrouter-Session", "session-1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("%s status = %d, want 204", name, resp.StatusCode)
		}
	}
	// The turn just ended, so the session is WARM: it keeps its below-floor
	// account (the owner's warm rule, PATCHES §21), where it used to move the
	// moment its in-flight count reached zero.
	compact("third")

	// Once it has gone cold -- no turn for a full idle bound -- nothing is
	// left to protect and the below-floor account sheds it. Wait for the
	// third turn's release (it stamps lastSeen after the response) first.
	key := session.ScopedSessionKey("codex", "session-1")
	deadline := time.Now().Add(2 * time.Second)
	for active.Active("codex", "session-1") {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the third turn to release")
		}
		time.Sleep(5 * time.Millisecond)
	}
	active.mu.Lock()
	active.lastSeen[key] = time.Now().Add(-(warmSessionIdleTTL() + time.Minute))
	active.mu.Unlock()
	compact("fourth")

	mu.Lock()
	got := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer low-token", "Bearer low-token", "Bearer low-token", "Bearer healthy-token"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("auths = %#v, want %#v", got, want)
	}
	assignment, ok := store.Get("codex", "session-1")
	if !ok {
		t.Fatal("missing session-1 assignment")
	}
	if assignment.AccountID != "healthy@example.com" {
		t.Fatalf("AccountID = %q, want healthy@example.com", assignment.AccountID)
	}
}

func TestHandlerReroutesActiveStickySessionWhenAssignedAccountExhausted(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()

		block := false
		if r.URL.Path == "/v1/responses" {
			firstOnce.Do(func() {
				block = true
				close(firstStarted)
			})
		}
		if block {
			<-releaseFirst
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "session-1", "empty@example.com", ""); err != nil {
		t.Fatal(err)
	}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "empty@example.com", Headroom: 0.90, ShortHeadroom: 0.90},
		{AccountID: "healthy@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
	}))
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "empty@example.com", AuthMode: accounts.AuthModeOAuth, Token: "empty-token"},
			{ID: "healthy@example.com", AuthMode: accounts.AuthModeOAuth, Token: "healthy-token"},
		},
		Sessions:     store,
		SchedulerRef: schedulerRef,
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	firstReq, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	firstReq.Header.Set("X-Subrouter-Session", "session-1")
	firstErr := make(chan error, 1)
	go func() {
		response, err := http.DefaultClient.Do(firstReq)
		if err != nil {
			firstErr <- err
			return
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			firstErr <- err
			return
		}
		if response.StatusCode != http.StatusNoContent {
			firstErr <- fmt.Errorf("first status = %d, want 204", response.StatusCode)
			return
		}
		firstErr <- nil
	}()

	select {
	case <-firstStarted:
	case err := <-firstErr:
		t.Fatalf("first request finished before becoming active: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first request to become active")
	}

	schedulerRef.MarkExhausted(accounts.ProviderCodex, "empty@example.com", "")

	// A model turn: only a turn moves the pin. A side request on the same key
	// (analytics-events) is served off the exhausted account too, but leaves
	// the pin for the next turn to move.
	secondReq, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	secondReq.Header.Set("X-Subrouter-Session", "session-1")
	secondResp, err := http.DefaultClient.Do(secondReq)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, secondResp.Body); err != nil {
		t.Fatal(err)
	}
	if err := secondResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if secondResp.StatusCode != http.StatusNoContent {
		t.Fatalf("second status = %d, want 204", secondResp.StatusCode)
	}

	close(releaseFirst)
	if err := <-firstErr; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	got := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer empty-token", "Bearer healthy-token"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("auths = %#v, want %#v", got, want)
	}
	assignment, ok := store.Get("codex", "session-1")
	if !ok {
		t.Fatal("missing session-1 assignment")
	}
	if assignment.AccountID != "healthy@example.com" {
		t.Fatalf("AccountID = %q, want healthy@example.com", assignment.AccountID)
	}
}

// On a scheduler that has never been scored, the request that notices still
// refreshes before selection: there is nothing to route on yet. Scores that
// exist but are stale refresh off the request path instead; see
// TestStaleUsageScoresRefreshOffTheRequestPath.
func TestHandlerRefreshesNeverScoredUsageScoresBeforeReusingStickySession(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "session-1", "empty@example.com", ""); err != nil {
		t.Fatal(err)
	}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "empty@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
		{AccountID: "healthy@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
	}))
	schedulerRef.SetUpdatedAt(time.Time{})
	refreshed := false
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "empty@example.com", AuthMode: accounts.AuthModeOAuth, Token: "empty-token"},
			{ID: "healthy@example.com", AuthMode: accounts.AuthModeOAuth, Token: "healthy-token"},
		},
		Sessions:      store,
		SchedulerRef:  schedulerRef,
		UsageScoreTTL: time.Minute,
		ScoreAccounts: func(_ context.Context, candidates []accounts.Account) ([]selectacct.Score, int) {
			refreshed = true
			if len(candidates) != 2 {
				t.Fatalf("candidates = %#v, want both OAuth accounts", candidates)
			}
			return []selectacct.Score{
				{AccountID: "empty@example.com", Headroom: 0, ShortHeadroom: 0},
				{AccountID: "healthy@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
			}, 2
		},
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "session-1")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}
	if !refreshed {
		t.Fatal("usage scores were not refreshed before account selection")
	}
	if strings.Join(auths, "\x00") != "Bearer healthy-token" {
		t.Fatalf("auths = %#v, want healthy account", auths)
	}
	assignment, ok := store.Get("codex", "session-1")
	if !ok {
		t.Fatal("missing session-1 assignment")
	}
	if assignment.AccountID != "healthy@example.com" {
		t.Fatalf("AccountID = %q, want healthy@example.com", assignment.AccountID)
	}
}

// For Codex no other test sees a plan that lacks one model rest its account for all of them.
func TestHandlerRetriesCodexModelCompatibilityErrorOnAlternateOAuthAccount(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		auths = append(auths, auth)
		if auth == "Bearer incompatible-token" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "session-1", "incompatible@example.com", ""); err != nil {
		t.Fatal(err)
	}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "incompatible@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
		{AccountID: "compatible@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
	}))
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "incompatible@example.com", AuthMode: accounts.AuthModeOAuth, Token: "incompatible-token"},
			{ID: "compatible@example.com", AuthMode: accounts.AuthModeOAuth, Token: "compatible-token"},
		},
		Sessions:     store,
		SchedulerRef: schedulerRef,
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{"model":"gpt-5.6-sol","input":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "session-1")
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}
	want := []string{"Bearer incompatible-token", "Bearer compatible-token"}
	if strings.Join(auths, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("auths = %#v, want %#v", auths, want)
	}
	assignment, ok := store.Get("codex", "session-1")
	if !ok {
		t.Fatal("missing session-1 assignment")
	}
	if assignment.AccountID != "compatible@example.com" {
		t.Fatalf("AccountID = %q, want compatible@example.com", assignment.AccountID)
	}
	_, modelMarked := schedulerRef.ExplicitBlockedUntilFor(accounts.ProviderCodex, "incompatible@example.com", "gpt-5.6-sol", time.Now())
	_, accountMarked := schedulerRef.ExhaustedUntilFor(accounts.ProviderCodex, "incompatible@example.com", "")
	if !modelMarked {
		t.Fatalf("missing model-scoped incompatibility mark (account_marked=%t)", accountMarked)
	}
	if accountMarked {
		t.Fatal("model incompatibility must not mark the whole account exhausted")
	}
}

func TestFailedCodexModelCompatibilityAlternateKeepsOriginalStickyAssignment(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		auth := request.Header.Get("Authorization")
		auths = append(auths, auth)
		if auth == "Bearer incompatible-token" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "session-1", "incompatible@example.com", ""); err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: mustParseURL(t, upstream.URL),
		Accounts: []accounts.Account{
			{ID: "incompatible@example.com", AuthMode: accounts.AuthModeOAuth, Token: "incompatible-token"},
			{ID: "compatible@example.com", AuthMode: accounts.AuthModeOAuth, Token: "compatible-token"},
		},
		Sessions: store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "incompatible@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
			{AccountID: "compatible@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
		})),
		MaxBodyBytes: 1024,
		// The 503 is a capacity failure, so the default capacity retry
		// (upstream #389) replays it; fast gaps keep the test quick.
		CodexOverloadFailover: &CodexOverloadFailoverConfig{sameAccountGap: func() time.Duration { return time.Millisecond }, stayRetryLimit: codexTestStayRetries},
	}.Handler()
	request := requestFromHere(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.6-sol","input":"hello"}`))
	request.Header.Set("X-Subrouter-Session", "session-1")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want failed alternate 503", response.Code)
	}
	// The capacity retries go to the account that answered, never back
	// through the incompatible one (upstream #389's targetID, on #371's
	// routedResponseAccount crediting).
	if len(auths) != 2+codexTestStayRetries || auths[0] != "Bearer incompatible-token" {
		t.Fatalf("auths = %#v, want incompatible then %d compatible attempts", auths, 1+codexTestStayRetries)
	}
	for _, auth := range auths[1:] {
		if auth != "Bearer compatible-token" {
			t.Fatalf("auths = %#v, want every retry on the compatible account", auths)
		}
	}
	assignment, ok := store.Get("codex", "session-1")
	if !ok || assignment.AccountID != "incompatible@example.com" {
		t.Fatalf("failed compatibility replay changed sticky assignment: %+v", assignment)
	}
}

func TestHandlerDoesNotRetryCodexModelCompatibilityErrorOnAPIKeyAccount(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}}`))
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "session-1", "incompatible@example.com", ""); err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "incompatible@example.com", AuthMode: accounts.AuthModeOAuth, Token: "incompatible-token"},
			{ID: "apikey:team-codex-1", AuthMode: accounts.AuthModeAPIKey, Token: "api-token"},
		},
		Sessions: store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "incompatible@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
			{AccountID: "apikey:team-codex-1", Headroom: 0.01, ShortHeadroom: 0.01},
		})),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{"model":"gpt-5.6-sol","input":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "session-1")
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.StatusCode)
	}
	want := []string{"Bearer incompatible-token"}
	if strings.Join(auths, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("auths = %#v, want %#v", auths, want)
	}
}

func TestHandlerDoesNotMarkCodexAccountWideWhenCompatibilityModelIsUnknown(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer incompatible-token" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "session-1", "incompatible@example.com", ""); err != nil {
		t.Fatal(err)
	}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "incompatible@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
		{AccountID: "compatible@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
	}))
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "incompatible@example.com", AuthMode: accounts.AuthModeOAuth, Token: "incompatible-token"},
			{ID: "compatible@example.com", AuthMode: accounts.AuthModeOAuth, Token: "compatible-token"},
		},
		Sessions:     store,
		SchedulerRef: schedulerRef,
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	requestBody := `{"input":"` + strings.Repeat("x", (8<<20)+1) + `","model":"gpt-5.6-sol"}`
	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "session-1")
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}
	if _, accountMarked := schedulerRef.ExhaustedUntilFor(accounts.ProviderCodex, "incompatible@example.com", ""); accountMarked {
		t.Fatal("unknown compatibility model must not mark the whole account exhausted")
	}
}

func TestCaptureResponseBodyMarksCodexModelCompatibility(t *testing.T) {
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("codex", "session-1", "incompatible@example.com", ""); err != nil {
		t.Fatal(err)
	}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "incompatible@example.com", Provider: accounts.ProviderCodex, Headroom: 0.8, ShortHeadroom: 0.8},
		{AccountID: "compatible@example.com", Provider: accounts.ProviderCodex, Headroom: 0.8, ShortHeadroom: 0.8},
	}))
	server := Server{
		Accounts: []accounts.Account{
			{ID: "incompatible@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "incompatible-token"},
			{ID: "compatible@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "compatible-token"},
		},
		Sessions: store, SchedulerRef: schedulerRef,
	}
	response := &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}}`)),
	}
	server.captureResponseBody(response, context.Background(), "codex", "session-1", "incompatible@example.com", "", "", "gpt-5.6-sol", "/v1/responses")
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}

	if _, modelMarked := schedulerRef.ExplicitBlockedUntilFor(accounts.ProviderCodex, "incompatible@example.com", "gpt-5.6-sol", time.Now()); !modelMarked {
		t.Fatal("passive compatibility inspection must mark the rejected model")
	}
	if _, accountMarked := schedulerRef.ExhaustedUntilFor(accounts.ProviderCodex, "incompatible@example.com", ""); accountMarked {
		t.Fatal("passive compatibility inspection must not mark the whole account")
	}
	assignment, ok := store.Get("codex", "session-1")
	if !ok || assignment.AccountID != "compatible@example.com" {
		t.Fatalf("passive compatibility inspection did not persist the next-request account: %+v", assignment)
	}
}

// When every OAuth account is scored exhausted, the router must still route
// optimistically and let the upstream decide, rather than refusing with a 503.
// Scores can be stale (cached usage behind a rate-limited upstream), and a hard
// refusal here caused real outages where healthy accounts looked exhausted.
func TestHandlerRoutesOptimisticallyWhenAllOAuthScoredExhausted(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "short-empty@example.com", AuthMode: accounts.AuthModeOAuth, Token: "short-empty-token"},
			{ID: "weekly-empty@example.com", AuthMode: accounts.AuthModeOAuth, Token: "weekly-empty-token"},
		},
		Sessions: store,
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "short-empty@example.com", Headroom: 0, ShortHeadroom: 0},
			{AccountID: "weekly-empty@example.com", Headroom: 0, ShortHeadroom: 1},
		}),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "session-1")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode == http.StatusServiceUnavailable {
		t.Fatal("router refused with 503 instead of routing optimistically on stale-exhausted scores")
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (forwarded upstream)", response.StatusCode)
	}
	if len(auths) != 1 {
		t.Fatalf("upstream auths = %#v, want exactly one forwarded request", auths)
	}
	if _, ok := store.Get("codex", "session-1"); !ok {
		t.Fatal("session should be assigned after optimistic routing")
	}
}

func TestHandlerUsesConstrainedOAuthInsteadOfExhaustedOAuth(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "short-empty@example.com", AuthMode: accounts.AuthModeOAuth, Token: "short-empty-token"},
			{ID: "near-threshold@example.com", AuthMode: accounts.AuthModeOAuth, Token: "near-threshold-token"},
		},
		Sessions: store,
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "short-empty@example.com", Headroom: 0.79, ShortHeadroom: 0},
			{AccountID: "near-threshold@example.com", Headroom: 0.39, ShortHeadroom: 0.39},
		}),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Session", "session-1")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", response.StatusCode)
	}
	if len(auths) != 1 || auths[0] != "Bearer near-threshold-token" {
		t.Fatalf("upstream auths = %#v, want constrained OAuth account", auths)
	}
	assignment, ok := store.Get("codex", "session-1")
	if !ok {
		t.Fatal("missing session assignment")
	}
	if assignment.AccountID != "near-threshold@example.com" {
		t.Fatalf("AccountID = %q, want near-threshold@example.com", assignment.AccountID)
	}
}

func TestHandlerScopesStickySessionsByAgentType(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "a@example.com", AuthMode: accounts.AuthModeOAuth, Token: "a-token"},
			{ID: "b@example.com", AuthMode: accounts.AuthModeOAuth, Token: "b-token"},
		},
		Sessions: store,
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "a@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
			{AccountID: "b@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
		}),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	// Each agent's model-turn path: anything else is a side request and pins
	// nothing (sideChannelRequest).
	for _, turn := range []struct{ agentType, path string }{
		{"codex", "/v1/responses"},
		{"claude", "/v1/messages"},
	} {
		req, err := http.NewRequest(http.MethodPost, subrouter.URL+turn.path, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Subrouter-Session", "same-session")
		req.Header.Set("X-Subrouter-Agent", turn.agentType)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatal(err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// Codex placement spreads across equally-scored accounts, so the exact
	// account each agent type landed on is not deterministic; the scoping
	// guarantee is that the two agent types hold independent assignments.
	if len(auths) != 2 {
		t.Fatalf("auths = %#v, want two proxied requests", auths)
	}
	if _, ok := store.Get("codex", "same-session"); !ok {
		t.Fatal("missing codex assignment")
	}
	if _, ok := store.Get("claude", "same-session"); !ok {
		t.Fatal("missing claude assignment")
	}
}

func readTranscriptEvents(t *testing.T, path string) []map[string]any {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	events := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	return events
}

func readTranscriptEventsEventually(t *testing.T, path string, wantAtLeast int) []map[string]any {
	t.Helper()
	// Transcript events are written server-side as the request/response bodies
	// stream and close, which races the client-side body close the caller does
	// before polling. The events also arrive incrementally, so returning the
	// instant len >= wantAtLeast could return before a still-pending event (e.g.
	// upstream_to_client) is written, producing the flaky "missing http_body
	// upstream_to_client transcript event". Wait until the count both reaches
	// wantAtLeast AND stops growing for a short grace window, so all pending
	// events are captured. 10s deadline absorbs CI load.
	deadline := time.Now().Add(10 * time.Second)
	const stableFor = 200 * time.Millisecond
	var lastEvents []map[string]any
	var stableSince time.Time
	for {
		body, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(body)), "\n")
			events := make([]map[string]any, 0, len(lines))
			parseOK := true
			for _, line := range lines {
				if strings.TrimSpace(line) == "" {
					continue
				}
				var event map[string]any
				if err := json.Unmarshal([]byte(line), &event); err != nil {
					parseOK = false
					break
				}
				events = append(events, event)
			}
			if parseOK {
				if len(events) != len(lastEvents) {
					stableSince = time.Time{} // count changed; reset the grace window
				} else if len(events) >= wantAtLeast {
					if stableSince.IsZero() {
						stableSince = time.Now()
					} else if time.Since(stableSince) >= stableFor {
						return events
					}
				}
				lastEvents = events
			}
		}
		if time.Now().After(deadline) {
			if len(lastEvents) >= wantAtLeast {
				return lastEvents
			}
			t.Fatalf("transcript %s did not reach %d events", path, wantAtLeast)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertTranscriptPayload(t *testing.T, events []map[string]any, eventType, direction string, want []byte) {
	t.Helper()
	for _, event := range events {
		if event["type"] != eventType {
			continue
		}
		payload := event["payload"].(map[string]any)
		if payload["direction"] != direction {
			continue
		}
		var got []byte
		if encoded, ok := payload["body_base64"].(string); ok {
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				t.Fatal(err)
			}
			got = decoded
		} else if streamID, ok := payload["stream_id"].(string); ok && payload["body_chunked"] == true {
			got = transcriptChunks(t, events, eventType+"_chunk", direction, streamID)
		} else {
			continue
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s %s payload = %q, want %q", eventType, direction, got, want)
		}
		return
	}
	t.Fatalf("missing %s %s transcript event", eventType, direction)
}

func transcriptChunks(t *testing.T, events []map[string]any, eventType, direction, streamID string) []byte {
	t.Helper()
	chunks := map[int][]byte{}
	var indexes []int
	for _, event := range events {
		if event["type"] != eventType {
			continue
		}
		payload := event["payload"].(map[string]any)
		if payload["direction"] != direction || payload["stream_id"] != streamID {
			continue
		}
		index := int(payload["chunk_index"].(float64))
		encoded := payload["body_base64"].(string)
		body, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := chunks[index]; !ok {
			indexes = append(indexes, index)
		}
		chunks[index] = body
	}
	sort.Ints(indexes)
	var body []byte
	for _, index := range indexes {
		body = append(body, chunks[index]...)
	}
	return body
}

func TestHandlerBalancesEquivalentNewSessionsByStoredCounts(t *testing.T) {
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "a@example.com", AuthMode: accounts.AuthModeOAuth, Token: "a-token"},
			{ID: "b@example.com", AuthMode: accounts.AuthModeOAuth, Token: "b-token"},
		},
		Sessions: store,
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "a@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
			{AccountID: "b@example.com", Headroom: 0.80, ShortHeadroom: 0.80},
		}),
		MaxBodyBytes: 1024,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)
	defer subrouter.Close()

	const sessions = 16
	for i := 0; i < sessions; i++ {
		req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Subrouter-Session", fmt.Sprintf("session-%d", i))
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatal(err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// Placement across equally-scored accounts is weighted-random, damped by
	// each account's stored session count, so 16 equivalent new sessions
	// landing entirely on one account is effectively impossible.
	seen := map[string]int{}
	for _, auth := range auths {
		seen[auth]++
	}
	if len(auths) != sessions || len(seen) != 2 {
		t.Fatalf("auths = %#v, want %d sessions balanced across both accounts", auths, sessions)
	}
}

// A socket that names its account never goes to another provider: not where nobody has that account, nor
// where the name is none.
func TestHandlerForcedCodexWebSocketSelectionErrorDoesNotOfferAzure(t *testing.T) {
	azure := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a socket with a named account reached Azure")
	}))
	defer azure.Close()
	azureURL := mustParseURL(t, azure.URL+"/openai/v1")
	at := "ws" + strings.TrimPrefix(newProxyTestServer(t, azureCodexFallbackServer(t, azureURL, azureURL, 0).Handler()).URL, "http") + "/backend-api/codex/responses"
	for _, c := range []struct {
		header, name string
		want         int // never Azure's 426
	}{
		{"X-Subrouter-Account-ID", "missing-account", http.StatusServiceUnavailable},
		{"X-Subrouter-Account-ID", strings.Repeat("a", 257), http.StatusBadRequest},
		{"X-Subrouter-Account", strings.Repeat("a", 257), http.StatusBadRequest},
	} {
		_, response, err := websocket.DefaultDialer.Dial(at, http.Header{"Session-Id": {"named"}, c.header: {c.name}})
		if err == nil || response == nil || response.StatusCode != c.want {
			t.Errorf("%s of %d letters: %v, %v, want %d", c.header, len(c.name), response, err, c.want)
		}
	}
}

// An in-stream server_is_overloaded is terminal for Codex ("Selected model is
// at capacity. Please try a different model."), so the relay must absorb the
// event, pin the session to the Azure fallback, close with 1012 so the client
// reconnects, refuse the reconnect's upgrade with 426 so the client switches
// to the HTTP transport, and then serve the HTTP turn from Azure.
func TestHandlerDivertsOverloadedCodexWebSocketToAzure(t *testing.T) {
	for name, failed := range map[string]string{
		"at capacity":  `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"capacity"}}}`,
		"unknown code": `{"type":"response.failed","response":{"error":{"code":"a_code_from_the_future","message":"novel failure"}}}`,
	} {
		t.Run(name, func(t *testing.T) { testSocketGoesToAzure(t, failed) })
	}
}

func testSocketGoesToAzure(t *testing.T, failed string) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upstream upgrade: %v", err)
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("upstream read: %v", err)
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(failed)); err != nil {
			t.Errorf("upstream write: %v", err)
		}
		// Hold the socket open so the proxy, not this handler, decides how the
		// client connection ends.
		_, _, _ = conn.ReadMessage()
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	var azureCalls atomic.Int32
	azureServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		azureCalls.Add(1)
		if r.URL.Path != "/openai/v1/responses" {
			t.Errorf("azure path = %q", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"id":"resp_azure_ws"}`)
	}))
	defer azureServer.Close()
	azureURL, err := url.Parse(azureServer.URL + "/openai/v1")
	if err != nil {
		t.Fatal(err)
	}

	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := Server{
		CodexUpstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "codex-account",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "oauth-token",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		AzureCodex: &AzureCodexConfig{
			Models: []string{"gpt-5.6*"},
			Endpoints: []AzureCodexEndpoint{{
				Name:    "test-azure",
				BaseURL: azureURL,
				APIKey:  "azure-key",
			}},
		},
	}
	proxy := newProxyTestServer(t, server.Handler())
	defer proxy.Close()

	wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + "/backend-api/codex/responses"
	header := http.Header{"Session-Id": []string{"ws-overload-session"}}
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	defer conn.Close()

	create := `{"type":"response.create","response":{"model":"gpt-5.6-sol"}}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(create)); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, body, err := conn.ReadMessage()
	if err == nil {
		t.Fatalf("client received %q, want the overloaded event absorbed and the socket closed", body)
	}
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseServiceRestart {
		t.Fatalf("close = %v, want 1012 so the client reconnects", err)
	}

	// The reconnect must be refused with 426: it is the one status Codex
	// answers by switching the session to the HTTP transport.
	_, retryResponse, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err == nil {
		t.Fatal("second upgrade succeeded, want 426")
	}
	if retryResponse == nil || retryResponse.StatusCode != http.StatusUpgradeRequired {
		status := 0
		if retryResponse != nil {
			status = retryResponse.StatusCode
		}
		t.Fatalf("second upgrade status = %d, want 426", status)
	}

	// The HTTP turn for the pinned session is served from Azure.
	request, err := http.NewRequest(http.MethodPost, proxy.URL+"/backend-api/codex/responses",
		strings.NewReader(`{"model":"gpt-5.6-sol","input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Session-Id", "ws-overload-session")
	httpResponse, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer httpResponse.Body.Close()
	responseBody, _ := io.ReadAll(httpResponse.Body)
	if httpResponse.StatusCode != http.StatusOK || !strings.Contains(string(responseBody), "resp_azure_ws") {
		t.Fatalf("http turn = %d %s, want the Azure response", httpResponse.StatusCode, responseBody)
	}
	if azureCalls.Load() != 1 {
		t.Fatalf("azure calls = %d, want 1", azureCalls.Load())
	}
}

// A caller-forced account is an exact provider/account contract. Even a
// provider-side websocket failure must stay visible to that caller rather
// than pinning the session to Azure behind its back.
func TestHandlerForcedCodexWebSocketServerErrorDoesNotDivertToAzure(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	var upgrades atomic.Int32
	failed := `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"capacity"}}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upstream upgrade: %v", err)
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("upstream read: %v", err)
			return
		}
		if upgrades.Add(1) == 1 {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(failed))
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed"}`))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	azure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("forced websocket request reached Azure")
		w.WriteHeader(http.StatusOK)
	}))
	defer azure.Close()
	azureURL, err := url.Parse(azure.URL + "/openai/v1")
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	sticky := newAzureCodexSticky()
	server := Server{
		CodexUpstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "codex-account",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "oauth-token",
		}},
		Sessions:           store,
		Scheduler:          selectacct.NewScheduler(nil),
		MaxBodyBytes:       1 << 20,
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		azureCodexSessions: sticky,
		AzureCodex: &AzureCodexConfig{
			Models: []string{"gpt-5.6*"},
			Endpoints: []AzureCodexEndpoint{{
				Name:    "test-azure",
				BaseURL: azureURL,
				APIKey:  "azure-key",
			}},
		},
	}
	proxy := newProxyTestServer(t, server.Handler())
	defer proxy.Close()

	wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + "/backend-api/codex/responses"
	header := http.Header{
		"Session-Id":             []string{"forced-ws-server-error"},
		"X-Subrouter-Account-ID": []string{"codex-account"},
	}
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","response":{"model":"gpt-5.6-sol"}}`)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, body, err := conn.ReadMessage()
	_ = conn.Close()
	if err != nil || string(body) != failed {
		t.Fatalf("forced websocket failure = %q, %v; want upstream failure forwarded", body, err)
	}
	if _, pinned := sticky.lookup(azureCodexSessionKeyFor("codex", "forced-ws-server-error")); pinned {
		t.Fatal("forced websocket server error pinned the session to Azure")
	}

	// A repeat forced upgrade must remain on the exact account, not be refused
	// with 426 due to an Azure pin created by the first server error.
	conn, response, err = websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("repeat forced upgrade: %v (status %d)", err, status)
	}
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","response":{"model":"gpt-5.6-sol"}}`)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, body, err := conn.ReadMessage(); err != nil || !strings.Contains(string(body), "response.completed") {
		t.Fatalf("repeat forced websocket response = %q, %v", body, err)
	}
}

// An overloaded event for a model the fallback does not serve is forwarded
// unchanged: absorbing it without an alternative would strand the turn.
// No other test sees a socket closed for an Azure that is not to serve the model.
func TestHandlerForwardsOverloadedEventWhenModelNotServed(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	failed := `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"}}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(failed))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	azureURL, err := url.Parse("https://unused.example.com/openai/v1")
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := Server{
		CodexUpstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "codex-account",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "oauth-token",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		AzureCodex: &AzureCodexConfig{
			Models: []string{"gpt-5.6*"},
			Endpoints: []AzureCodexEndpoint{{
				Name:    "test-azure",
				BaseURL: azureURL,
				APIKey:  "azure-key",
			}},
		},
	}
	proxy := newProxyTestServer(t, server.Handler())
	defer proxy.Close()

	wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + "/backend-api/codex/responses"
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Session-Id": []string{"ws-old-model"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	defer conn.Close()
	create := `{"type":"response.create","response":{"model":"gpt-5.2-codex"}}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(create)); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, body, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v, want the event forwarded unchanged", err)
	}
	if string(body) != failed {
		t.Fatalf("body = %q, want the upstream event verbatim", body)
	}
}

// A quota failure is account-scoped: the session must NOT pin to Azure, so the
// reconnect stays on the pool and can land on a healthy account.
func TestCodexWebSocketQuotaRerouteDoesNotPinToAzure(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	var upgrades atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		if upgrades.Load() == 1 {
			failed := `{"type":"response.failed","response":{"error":{"code":"usage_limit_reached"}}}`
			_ = conn.WriteMessage(websocket.TextMessage, []byte(failed))
			_, _, _ = conn.ReadMessage()
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed"}`))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	azureURL, err := url.Parse("https://unused.example.com/openai/v1")
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := Server{
		CodexUpstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "codex-a", AuthMode: accounts.AuthModeOAuth, Token: "token-a"},
			{ID: "codex-b", AuthMode: accounts.AuthModeOAuth, Token: "token-b"},
		},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		AzureCodex: &AzureCodexConfig{
			Endpoints: []AzureCodexEndpoint{{
				Name:    "test-azure",
				BaseURL: azureURL,
				APIKey:  "azure-key",
			}},
		},
	}
	proxy := newProxyTestServer(t, server.Handler())
	defer proxy.Close()

	wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + "/backend-api/codex/responses"
	header := http.Header{"Session-Id": []string{"ws-quota-reroute"}}
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, body, err := conn.ReadMessage(); err == nil {
		t.Fatalf("client received %q, want the quota event absorbed", body)
	}
	_ = conn.Close()

	// The reconnect must reach the pool again, not a 426, and completes on a
	// healthy account.
	retry, retryResponse, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		status := 0
		if retryResponse != nil {
			status = retryResponse.StatusCode
		}
		t.Fatalf("reconnect refused (status %d): %v; a quota failure must not pin the session", status, err)
	}
	defer retryResponse.Body.Close()
	defer retry.Close()
	if err := retry.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = retry.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, body, err := retry.ReadMessage()
	if err != nil {
		t.Fatalf("read after reconnect: %v", err)
	}
	if !strings.Contains(string(body), "response.completed") {
		t.Fatalf("body = %q, want the completed turn", body)
	}
}

// Once a websocket turn has forwarded visible output, a 1012 reroute would
// make Codex replay response.create on another account and duplicate the
// partial answer. The failure must pass through instead. Before any visible
// output (only an output_item.added), the reroute still applies.
//
// Upstream #373's test, adapted in one place: before any output the fork's
// quota filter (rotate, then close) closes 1013 where upstream's
// usage-limit case closes 1012, so quota/after_delta=false wants 1013. The
// after-output subtests are upstream's as written; the quota one pins that
// the fork's filter now honours the same rule.
func TestCodexWebSocketFailureAfterOutputPassesThrough(t *testing.T) {
	failures := map[string]string{
		"capacity": `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"Selected model is at capacity."}}}`,
		"quota":    `{"type":"response.failed","response":{"error":{"code":"usage_limit_reached","message":"quota"}}}`,
	}
	added := `{"type":"response.output_item.added","item":{"type":"message"}}`
	delta := `{"type":"response.output_text.delta","delta":"partial"}`
	for name, failed := range failures {
		for _, afterDelta := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/after_delta=%v", name, afterDelta), func(t *testing.T) {
				upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer conn.Close()
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
					messages := []string{added}
					if afterDelta {
						messages = append(messages, delta)
					}
					messages = append(messages, failed)
					for _, message := range messages {
						if err := conn.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
							return
						}
					}
					_, _, _ = conn.ReadMessage()
				}))
				defer upstream.Close()
				upstreamURL, _ := url.Parse(upstream.URL)
				server := codexEgressServer(t, upstreamURL, nil, 2)
				server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: true}
				proxy := newProxyTestServer(t, server.Handler())
				defer proxy.Close()

				wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + "/backend-api/codex/responses"
				conn, response, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Session-Id": []string{"ws-after-output-" + name}})
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				defer response.Body.Close()
				defer conn.Close()
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra"}`)); err != nil {
					t.Fatalf("write: %v", err)
				}
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				var received []string
				var readErr error
				for {
					_, body, err := conn.ReadMessage()
					if err != nil {
						readErr = err
						break
					}
					received = append(received, string(body))
					if string(body) == failed {
						break
					}
				}
				if afterDelta {
					if readErr != nil || len(received) != 3 || received[2] != failed {
						t.Fatalf("received %q, err %v; want the delta and then the failure passed through, no 1012", received, readErr)
					}
					return
				}
				wantClose := websocket.CloseServiceRestart
				if name == "quota" {
					wantClose = websocket.CloseTryAgainLater
				}
				var closeErr *websocket.CloseError
				if !errors.As(readErr, &closeErr) || closeErr.Code != wantClose {
					t.Fatalf("received %q, err %v; want close %d before any visible output", received, readErr, wantClose)
				}
			})
		}
	}
}

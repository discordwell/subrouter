package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

const (
	socketGuardAccount    = "solo@example.com"
	socketGuardProxyToken = "socket-guard-proxy-token"
)

// socketGuardRig is the private listener twice over one handler: socket, whose connections are marked as serve marks those
// of the Claude socket, and tcp, whose are not.
type socketGuardRig struct {
	server       Server
	socket, tcp  *httptest.Server
	logs         *syncBuffer
	upstreamHits atomic.Int64
}

type socketGuardOptions struct {
	upstream       http.HandlerFunc // stands in for Anthropic; nil answers 200 {}
	refuseLoopback bool             // the daemon has a proxy token, which the placeholder is not
	hold           *frontWait
}

func newSocketGuardRig(t *testing.T, opts socketGuardOptions) *socketGuardRig {
	t.Helper()
	rig := &socketGuardRig{logs: &syncBuffer{}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.upstreamHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if opts.upstream != nil {
			opts.upstream(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(upstream.Close)
	logger := slog.New(slog.NewTextHandler(rig.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rig.server = Server{
		ClaudeUpstream: mustURL(t, upstream.URL),
		Accounts:       []accounts.Account{{ID: socketGuardAccount, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-solo"}},
		Sessions:       newSessionStore(t),
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: socketGuardAccount, Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1, Fresh: true}})),
		MaxBodyBytes:        1 << 20,
		Logger:              logger,
		LocalProxyToken:     map[bool]string{true: socketGuardProxyToken}[opts.refuseLoopback],
		IdentityAccountID:   socketGuardAccount,
		IdentityPinRequired: true,
		ClaudeSocketGuard:   NewClaudeSocketGuard(logger),
		claudeCosts:         newClaudeCostStore(filepath.Join(t.TempDir(), "claude-cost-state.json")),
	}
	opts.hold.on(&rig.server)
	handler := rig.server.ClaudeSocketGuard.Handler(rig.server.Handler())
	rig.socket = httptest.NewUnstartedServer(handler)
	rig.socket.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context { return ClaudeSocketConnContext(ctx) }
	rig.socket.Start()
	t.Cleanup(rig.socket.Close)
	rig.tcp = httptest.NewServer(handler)
	t.Cleanup(rig.tcp.Close)
	return rig
}

type socketReply struct {
	status int
	header http.Header
	body   []byte
}

// claudeCode sends one request the way Claude Code 2.1.328 does on its socket. A POST carries a turn. bearer "" sends no
// Authorization, as the policy_limits call, and session "" no session header.
func claudeCode(t *testing.T, baseURL, method, path, bearer, sessionID string) socketReply {
	t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(`{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	}
	req, err := http.NewRequest(method, baseURL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", "claude-cli/2.1.328 (external, cli)")
	// What Bun's fetch offers; the proxy relays the upstream's encoding.
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	if sessionID != "" {
		req.Header.Set("X-Claude-Code-Session-Id", sessionID)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	// The raw body, as the proxy relays it: no transparent gunzip.
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return socketReply{status: resp.StatusCode, header: resp.Header, body: got}
}

// answerError writes an Anthropic error answer with the headers Anthropic
// sends with one.
func answerError(status int, errorType, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		body, _ := json.Marshal(map[string]any{
			"type":       "error",
			"error":      map[string]string{"type": errorType, "message": message},
			"request_id": "req_socketguard",
		})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req_socketguard")
		w.Header().Set("X-Should-Retry", "false")
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="anthropic"`)
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
}

// gzipped is answerError with the body gzip-encoded, as Anthropic answers a
// client that accepts it.
func gzipped(status int, errorType, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		body, _ := json.Marshal(map[string]any{
			"type":  "error",
			"error": map[string]string{"type": errorType, "message": message},
		})
		var packed bytes.Buffer
		zw := gzip.NewWriter(&packed)
		_, _ = zw.Write(body)
		_ = zw.Close()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(status)
		_, _ = w.Write(packed.Bytes())
	}
}

// Claude Code goes over to the login of the person at this machine when it reads a 401, or a 403 that says that a login was
// revoked: 39 such answers on 2026-11-19. On its socket it gets a 503 for both, of the daemon's own making or packed by a
// box, in no words that it takes for the same, and any other refusal as it is. A turn is not all that it asks for.
func TestNoRefusalOnTheSocketBringsOutThePersonsOwnLogin(t *testing.T) {
	const turn, revoked = "POST /v1/messages", "OAuth token has been revoked."
	stranger := newSocketGuardRig(t, socketGuardOptions{refuseLoopback: true}).server.Handler()
	for _, row := range []struct {
		name    string
		asks    string
		daemon  http.Handler
		refusal int
		kept    bool // from the socket
	}{
		{"the daemon does not know its caller", turn, stranger, 401, true},
		{"nor who asks what the organization allows", "GET /api/claude_code/policy_limits", stranger, 401, true},
		{"a login was revoked", turn, answerError(403, "permission_error", revoked), 403, true},
		{"the same, packed", turn, gzipped(403, "permission_error", revoked), 403, true},
		{"a model is not for this account", turn, answerError(403, "permission_error", "model: claude-opus-4-8 is not available to this organization"), 403, false},
		{"a page that is longer than any refusal", turn, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(403)
			_, _ = w.Write(bytes.Repeat([]byte("forbidden by a proxy in front of the API. "), 4096))
		}), 403, false},
	} {
		ask := func(ctx context.Context) *httptest.ResponseRecorder {
			method, path, _ := strings.Cut(row.asks, " ")
			request, client := requestFromHere(method, path, strings.NewReader(`{"model":"claude-sonnet-5"}`)).WithContext(ctx), httptest.NewRecorder()
			request.Header.Set("Authorization", "Bearer "+ClaudeSocketPlaceholderToken)
			guard := NewClaudeSocketGuard(slog.New(slog.DiscardHandler))
			guard.Handler(row.daemon).ServeHTTP(client, request)
			if counted := guard.Status().RefusalsAnswered503 == 1; counted != (client.Code == 503) {
				t.Errorf("%s: it was counted: %v", row.name, counted)
			}
			return client
		}
		elsewhere, socket := ask(t.Context()), ask(ClaudeSocketConnContext(t.Context()))
		if elsewhere.Code != row.refusal {
			t.Errorf("%s: calibration: %d %s", row.name, elsewhere.Code, elsewhere.Body)
		}
		said := strings.ToLower(fmt.Sprint(socket.Header(), socket.Body))
		switch {
		case !row.kept && (socket.Code != row.refusal || !maps.EqualFunc(socket.Header(), elsewhere.Header(), slices.Equal) || !bytes.Equal(socket.Body.Bytes(), elsewhere.Body.Bytes())):
			t.Errorf("%s: the socket has %d %.200s, and other clients %d %.200s", row.name, socket.Code, said, elsewhere.Code, elsewhere.Body)
		case row.kept && (socket.Code != 503 || !strings.Contains(said, `"api_error"`) || !strings.Contains(said, "application/json")):
			t.Errorf("%s: the socket has %d %s", row.name, socket.Code, said)
		}
		for _, word := range []string{"revoked", "oauth", "expired", "authentication_error", "permission_error", "x-should-retry", "www-authenticate", "gzip"} {
			if row.kept && strings.Contains(said, word) {
				t.Errorf("%s: the socket reads %q in %s", row.name, word, said)
			}
		}
	}
}

// What stands between the socket and its client passes each event on at once: here the provider goes on only when the
// client has read the first.
func TestTheSocketPassesAStreamOnAsItComes(t *testing.T) {
	read := make(chan bool)
	rig := newSocketGuardRig(t, socketGuardOptions{upstream: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\"}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"text\"}}\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-read:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}})
	client := http.Client{Timeout: 20 * time.Second}
	response, err := client.Post(rig.socket.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"claude-sonnet-5","stream":true,"messages":[]}`))
	if err != nil {
		t.Fatalf("nothing came while the provider was at it: %v", err)
	}
	defer response.Body.Close()
	stream := bufio.NewReader(response.Body)
	first, err := stream.ReadString('\n')
	close(read)
	if rest, _ := io.ReadAll(stream); err != nil || !strings.Contains(first, "message_start") || !strings.Contains(string(rest), "message_stop") {
		t.Errorf("first %q (%v), then %q", first, err, rest)
	}
}

// Whoever comes over the socket with a login of its own has very likely gone over to the person's. The health page counts
// its turns and chats, for this machine alone, and the log names the chat and never the login.
func TestAClientOfTheSocketWithALoginOfItsOwnIsCounted(t *testing.T) {
	const login = "sk-ant-oat01-SOCKETGUARDSECRET"
	rig := newSocketGuardRig(t, socketGuardOptions{})
	health := func(daemon http.Handler) (page struct {
		Guard *ClaudeSocketGuardStatus `json:"claude_socket_guard"`
	}) {
		client := httptest.NewRecorder()
		daemon.ServeHTTP(client, httptest.NewRequest("GET", "/_subrouter/health", nil))
		if err := json.Unmarshal(client.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	claudeCode(t, rig.socket.URL, "POST", "/v1/messages", ClaudeSocketPlaceholderToken, "a")
	claudeCode(t, rig.socket.URL, "GET", "/api/claude_code/policy_limits", "", "")
	claudeCode(t, rig.socket.URL, "GET", "/_subrouter/health", login, "")
	claudeCode(t, rig.tcp.URL, "POST", "/v1/messages", login, "b")
	if got := *health(rig.server.Handler()).Guard; got != (ClaudeSocketGuardStatus{}) {
		t.Errorf("before anybody did so: %+v", got)
	}
	for _, chat := range []string{"a", "a", "c"} {
		claudeCode(t, rig.socket.URL, "POST", "/v1/messages", login, chat)
	}
	if got := *health(rig.server.Handler()).Guard; got.AdoptionCanaryRequests != 3 || got.AdoptionCanarySessions != 2 {
		t.Errorf("after three turns of two chats: %+v", got)
	}
	if page := health(rig.server.PublicHandler()); page.Guard != nil {
		t.Errorf("the public page has it: %+v", page.Guard)
	}
	if logs := rig.logs.String(); !strings.Contains(logs, "session=c") || strings.Contains(logs, "SOCKETGUARDSECRET") {
		t.Errorf("the log says:\n%s", logs)
	}
}

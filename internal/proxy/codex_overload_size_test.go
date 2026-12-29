package proxy

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// When Codex has no room for the model, a chat goes to another account after its second refusal, but not a long one
// (docs/codex.md): its cache is worth the wait, so it is tried on its own account, for some time. That account is not held back for
// it, and no Azure, which costs money and has no cache of it either, comes before. A long chat also stays where others met no
// room, and a short one that comes back moves away from there. Whoever gets no room in the end reads why, and is to come back
// within a minute.
func TestALongCodexChatWaitsForRoomWhereItsCacheIs(t *testing.T) {
	const never = 1000
	for _, row := range []struct {
		name        string
		tokens      int
		packed      bool // by zstd, as Codex sends
		full        int  // so often its account has no room
		othersMet   bool // no room there
		everywhere  bool // no account has room
		azure, stay bool // there is an Azure; no chat may change its account for this
		asked       string
		room        bool
	}{
		{name: "a long one", tokens: 50_000, full: 4, asked: "00000", room: true},
		{name: "a long one, packed", tokens: 50_000, packed: true, full: 4, asked: "00000", room: true},
		{name: "a long one, for ever", tokens: 50_000, full: never, asked: strings.Repeat("0", 1+codexTestStayRetries)},
		{name: "a long one, and there is an Azure", tokens: 50_000, full: 1, azure: true, asked: "00", room: true},
		{name: "a long one, where others met none", tokens: 50_000, othersMet: true, asked: "0", room: true},
		{name: "a short one", tokens: 2_000, full: 4, asked: "001", room: true},
		{name: "a short one, and there is an Azure", tokens: 2_000, full: 1, azure: true, asked: "00", room: true},
		{name: "a short one, where others met none", tokens: 2_000, othersMet: true, asked: "1", room: true},
		{name: "a short one, and no account has room", tokens: 2_000, full: never, everywhere: true, asked: "001"},
		{name: "a short one that may not move", tokens: 2_000, full: never, stay: true, asked: strings.Repeat("0", 1+codexTestStayRetries)},
	} {
		t.Run(row.name, func(t *testing.T) {
			pool, seen := codexCapacityPool(t, func(token, _ string, index int) bool {
				return (row.everywhere || token == "oauth-token-0") && index < row.full
			})
			server := codexOverloadServer(t, pool, 2, !row.stay)
			if row.azure {
				_, azure := azureCodexTestServer(t, func(http.ResponseWriter, *http.Request) { t.Error("Azure is asked") })
				server = azureCodexFallbackServer(t, azure, pool, 2)
				server.AzureCodex.Endpoints[0].Deployments["gpt-6-astra"] = "here too"
			}
			server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: !row.stay}
			fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
			server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
			if _, err := server.Sessions.Put("codex", "chat", "codex-account-0", ""); err != nil {
				t.Fatal(err)
			}
			marks := func() int {
				return server.SchedulerRef.CapacityMarks(accounts.ProviderCodex, "gpt-6-astra", "")[selectacct.ScoreKey(accounts.ProviderCodex, "codex-account-0")]
			}
			for range map[bool]int{true: selectacct.CapacityStickyEvictFailures}[row.othersMet] {
				server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", time.Now().Add(time.Minute))
			}
			body := []byte(`{"model":"gpt-6-astra","session_id":"chat","input":[{"type":"message","role":"user","content":"` + strings.Repeat("abcd", row.tokens) + `"}]}`)
			if row.packed {
				encoder, _ := zstd.NewWriter(nil)
				body = encoder.EncodeAll(body, nil)
			}
			r, client := requestFromHere(http.MethodPost, "/responses", bytes.NewReader(body)), httptest.NewRecorder()
			r.Header.Set("Content-Type", "application/json")
			if row.packed {
				r.Header.Set("Content-Encoding", "zstd")
			}
			server.Handler().ServeHTTP(client, r)
			asked := strings.ReplaceAll(strings.Join(tokens(seen()), ""), "oauth-token-", "")
			served := strings.Contains(client.Body.String(), "served-from-oauth-token-"+row.asked[len(row.asked)-1:])
			if asked != row.asked || served != row.room {
				t.Fatalf("asked the accounts %s, want %s; the client gets %d %.200s", asked, row.asked, client.Code, client.Body)
			}
			home := "0" // where it stays, unless another account has answered
			if row.room {
				home = row.asked[len(row.asked)-1:]
			}
			if got := codexPinnedTo(t, server, "chat"); got != "codex-account-"+home {
				t.Errorf("the chat lives on %s, want account %s", got, home)
			}
			if row.tokens > 32_000 && marks() > 0 {
				t.Error("its account is held back for it")
			}
			if wait, _ := strconv.Atoi(client.Header().Get("Retry-After")); !row.room && (client.Header().Get(subrouterReasonHeader) != "model_capacity" || wait < 1 || wait > 60) {
				t.Errorf("the client reads %v", client.Header())
			}
		})
	}
}

// docs/codex.md promises a long chat the wait for room on its own account. On a socket it got the refusal at
// once (found by the review of 2026-12-28). A chained turn carries only its new input, so the size is learnt
// from the input tokens that the turn before reported. OpenAI forgets what a refused turn was chained to, so
// that one has to come whole on another socket.
func TestALongCodexChatOnASocketWaitsForRoom(t *testing.T) {
	const full = `{"type":"response.failed","response":{"id":"r%d","error":{"code":"server_is_overloaded","message":"Selected model is at capacity."}}}`
	const long = `{"type":"response.completed","response":{"id":"r%d","usage":{"input_tokens":200000,"output_tokens":5}}}`
	for name, c := range map[string]struct {
		turn string // the second one
		want string
		sent int
	}{
		"whole":   {`{"type":"response.create","model":"gpt-6-astra","input":[]}`, "response.completed", 4},
		"chained": {`{"type":"response.create","model":"gpt-6-astra","previous_response_id":"r1","input":[]}`, "close 1012", 2},
	} {
		t.Run(name, func(t *testing.T) {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			var sent atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				for _, answer := range []string{long, full, full, long} {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
					_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, answer, sent.Add(1)))
				}
				_, _, _ = conn.ReadMessage()
			}))
			defer upstream.Close()
			server := codexEgressServer(t, mustParseURL(t, upstream.URL), nil, 2)
			server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: true}
			fastCapacityGaps(server.CodexOverloadFailover, time.Millisecond)
			server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
			if _, err := server.Sessions.Put("codex", "long", "codex-account-0", ""); err != nil {
				t.Fatal(err)
			}
			conn := dialRegionWebSocket(t, newProxyTestServer(t, server.Handler()).URL, "long")
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			for turn, want := range []string{"response.completed", c.want} {
				if err := conn.WriteMessage(websocket.TextMessage, []byte([]string{`{"type":"response.create","model":"gpt-6-astra","input":[]}`, c.turn}[turn])); err != nil {
					t.Fatal(err)
				}
				if _, body, err := conn.ReadMessage(); !strings.Contains(fmt.Sprint(string(body), err), want) {
					t.Fatalf("turn %d got %q (%v), want %s", turn, body, err, want)
				}
			}
			chat, _ := server.Sessions.Get("codex", "long")
			marked := server.SchedulerRef.CapacityMarks(accounts.ProviderCodex, "gpt-6-astra", "")[selectacct.ScoreKey(accounts.ProviderCodex, "codex-account-0")] > 0
			if int(sent.Load()) != c.sent || chat.AccountID != "codex-account-0" || marked {
				t.Fatalf("sent %d times, want %d. The chat is on %s, marked %v", sent.Load(), c.sent, chat.AccountID, marked)
			}
		})
	}
}

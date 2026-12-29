//go:build !windows

package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// BenchmarkTurn is what one Claude turn with a small body costs the daemon:
// the real handler, a stub upstream, and a session store as a busy box holds
// it. Turns come at 10 a second, because work done on a clock costs each turn
// more when turns are few. One in ten starts a session.
//
//	go test ./internal/proxy -run '^$' -bench 'BenchmarkTurn' -benchtime 300x -benchmem
//
// cpu-ms/turn is the whole process's, so it holds the client and the stub too:
// "no proxy" is their share.
func BenchmarkTurn(b *testing.B) {
	b.Run("no proxy", func(b *testing.B) { benchmarkTurns(b, stubClaude(b).URL) })
	for _, stored := range []int{250, 2500} {
		b.Run(fmt.Sprintf("sessions=%d", stored), func(b *testing.B) {
			daemon := httptest.NewServer(turnCostServer(b, stored).Handler())
			b.Cleanup(daemon.Close)
			benchmarkTurns(b, daemon.URL)
		})
	}
}

// BenchmarkALongAnswerOnASocket is what an answer of 2,000 pieces costs the daemon that carries it on a
// Codex socket: the real handler between a client and a stub. "no proxy" is the share of those two.
//
//	go test ./internal/proxy -run '^$' -bench 'BenchmarkALongAnswerOnASocket' -benchtime 100x -benchmem
func BenchmarkALongAnswerOnASocket(b *testing.B) {
	const pieces = 2000
	answer := []string{`{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_1","type":"message","status":"in_progress","content":[],"role":"assistant"}}`}
	for i := range pieces {
		answer = append(answer, fmt.Sprintf(`{"type":"response.output_text.delta","sequence_number":%d,"item_id":"msg_68c2f1a07d5481a2b9","output_index":0,"content_index":0,"delta":" piece","logprobs":[],"obfuscation":"x7Kq2mPd9"}`, i+2))
	}
	whole := strings.Repeat(" piece", pieces)
	answer = append(answer,
		fmt.Sprintf(`{"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":%q}`, whole),
		fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.6-codex","status":"completed","output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":90000,"output_tokens":%d}}}`, whole, pieces))
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			for _, event := range answer {
				if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
					return
				}
			}
		}
	}))
	b.Cleanup(stub.Close)
	at, err := url.Parse(stub.URL)
	if err != nil {
		b.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(b.TempDir(), "sessions.json"))
	if err != nil {
		b.Fatal(err)
	}
	daemon := httptest.NewServer(Server{
		CodexUpstream: at, Sessions: store, MaxBodyBytes: 8 << 20, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Accounts:     []accounts.Account{{ID: "codex", AuthMode: accounts.AuthModeOAuth, Token: "tok"}},
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{AccountID: "codex", Headroom: 1, ShortHeadroom: 1}})),
		TokenUsage:   NewTokenUsageRecorder("", nil), CodexOverloadFailover: &CodexOverloadFailoverConfig{Enabled: true},
	}.Handler())
	b.Cleanup(daemon.Close)
	for name, url := range map[string]string{"no proxy": stub.URL, "daemon": daemon.URL} {
		b.Run(name, func(b *testing.B) {
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(url, "http")+"/v1/responses", http.Header{"X-Subrouter-Agent": {"codex"}, "X-Subrouter-Session": {"long"}})
			if err != nil {
				b.Fatal(err)
			}
			defer conn.Close()
			b.ReportAllocs()
			b.ResetTimer()
			before := processCPU(b)
			for range b.N {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.6-codex","input":[]}`)); err != nil {
					b.Fatal(err)
				}
				for got := 0; got < len(answer); got++ {
					if _, _, err := conn.ReadMessage(); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.ReportMetric(float64((processCPU(b)-before).Microseconds())/float64(b.N)/float64(len(answer)), "cpu-us/piece")
		})
	}
}

// A turn once copied and sorted the whole session list several times over to
// count each account's sessions, and wrote the whole session file for each
// answer: half of a box's processor time with 2,200 sessions (PATCHES §154).
func TestATurnCostsTheSameHoweverManySessionsAreStored(t *testing.T) {
	bytesPerTurn := func(stored int) uint64 {
		daemon := newProxyTestServer(t, turnCostServer(t, stored).Handler())
		const turns, live = 20, 5
		for i := range live {
			takeTurn(t, daemon.URL, turnCostSession(i))
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := range turns {
			takeTurn(t, daemon.URL, turnCostSession(i%live))
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / turns
	}
	few, many := bytesPerTurn(250), bytesPerTurn(2500)
	if many > few+few/2 {
		t.Fatalf("a turn allocates %d kB with 2,500 stored sessions and %d kB with 250; want the same", many>>10, few>>10)
	}
}

const (
	turnCostAccounts = 25
	// turnCostLive is how many stored sessions take turns, the same however
	// many are stored.
	turnCostLive = 250
)

func benchmarkTurns(b *testing.B, url string) {
	const every = 100 * time.Millisecond
	takeTurn(b, url, turnCostSession(1))
	b.ReportAllocs()
	b.ResetTimer()
	next, before := time.Now(), processCPU(b)
	for i := range b.N {
		time.Sleep(time.Until(next))
		next = next.Add(every)
		id := turnCostSession(i % turnCostLive)
		if i%10 == 0 {
			id = fmt.Sprintf("new-%d", i)
		}
		takeTurn(b, url, id)
	}
	b.ReportMetric(float64((processCPU(b)-before).Microseconds())/1000/float64(b.N), "cpu-ms/turn")
}

func takeTurn(t testing.TB, url, sessionID string) {
	t.Helper()
	body := `{"model":"claude-opus-4-8","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("word ", 400) + `"}]}`
	req, err := http.NewRequest(http.MethodPost, url+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", sessionID)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if answer, err := io.ReadAll(response.Body); err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(answer), "message_stop") {
		t.Fatalf("session %s: status %d, %v, %.300s", sessionID, response.StatusCode, err, answer)
	}
}

func processCPU(b *testing.B) time.Duration {
	b.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		b.Fatal(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

func turnCostSession(i int) string { return fmt.Sprintf("0b5f8a52-6a0c-4f0e-9d3c-%012d", i) }

func stubClaude(t testing.TB) *httptest.Server {
	t.Helper()
	const answer = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8","content":[],"usage":{"input_tokens":400,"output_tokens":1}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12}}

event: message_stop
data: {"type":"message_stop"}

`
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(stub.Close)
	return stub
}

// turnCostServer is a pool of Claude accounts with stored warm sessions, as
// `serve` sets one up for turns.
func turnCostServer(t testing.TB, stored int) Server {
	t.Helper()
	now := time.Now().UTC()
	pool := make([]accounts.Account, turnCostAccounts)
	scores := make([]selectacct.Score, turnCostAccounts)
	for i := range pool {
		id := fmt.Sprintf("account-%d@example.com", i)
		pool[i] = accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id}
		scores[i] = scoreFromUsageWindows(accounts.ProviderClaude, id, []accounts.UsageWindow{
			fiveHour(10, now.Add(2*time.Hour)), sevenDay(float64(10+i), now.Add(time.Duration(24+5*i)*time.Hour)),
		})
		scores[i].Fresh = true
	}
	path := filepath.Join(t.TempDir(), "sessions.json")
	assignments := map[string]session.Assignment{}
	for i := range stored {
		// Answered over a minute ago and used within ten, so that a turn saves
		// its answered time and no more, as nearly every one does on a box.
		at := now.Add(-time.Duration(120+i%300) * time.Second)
		id := turnCostSession(i)
		assignments[session.ScopedSessionKey("claude", id)] = session.Assignment{
			AgentType: "claude", SessionID: id, AccountID: pool[i%len(pool)].ID, MainModel: models.Main("claude-opus-4-8"),
			CreatedAt: at, UpdatedAt: at, AnsweredAt: at,
		}
	}
	body, err := json.MarshalIndent(assignments, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store.SaveBehind()
	return Server{
		ClaudeUpstream: mustURL(t, stubClaude(t).URL),
		Accounts:       pool,
		Sessions:       store,
		ActiveSessions: NewActiveSessions(),
		SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
		Lifecycle:      NewLifecycle(),
		Traffic:        NewTrafficStats(time.Now()),
		StreamDrops:    &StreamDropStats{},
		Transport:      NewOutboundTransport(),
		MaxBodyBytes:   1 << 20,
		Logger:         slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
}

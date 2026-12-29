package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// codexPinPool is a fake chatgpt.com Codex backend. refuse writes the answer
// for an attempt and returns true, or returns false to let the attempt
// complete; it sees the account token and how many attempts that token has
// had before this one (0-based). It records the token order.
func codexPinPool(t *testing.T, refuse func(w http.ResponseWriter, token string, index int) bool) (*url.URL, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	perToken := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		seen = append(seen, token)
		index := perToken[token]
		perToken[token]++
		mu.Unlock()
		if refuse(w, token, index) {
			return
		}
		codexEgressWriteCompleted(w, token)
	}))
	t.Cleanup(server.Close)
	return mustURL(t, server.URL), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func codexPinnedTo(t *testing.T, server Server, sessionID string) string {
	t.Helper()
	assignment, ok := server.Sessions.Get("codex", sessionID)
	if !ok {
		t.Fatalf("session %s has no assignment", sessionID)
	}
	return assignment.AccountID
}

func codexRefuses(status int, failure string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":`+failure+`}`)
	}
}

// codexStreams answers as chatgpt.com does, with a stream that no Content-Type names (upstream #450).
func codexStreams(events ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header()["Content-Type"] = nil // or Go's server guesses one
		_, _ = io.WriteString(w, `data: {"type":"response.created"}`+"\n\n")
		for _, event := range events {
			_, _ = io.WriteString(w, "data: "+event+"\n\n")
		}
	}
}

const codexNoRoom = `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"}}}`

var codexSays = map[string]func(http.ResponseWriter){
	"burst":      codexRefuses(http.StatusTooManyRequests, `{"type":"rate_limit_error","message":"Too many requests"}`),
	"limit":      codexRefuses(http.StatusTooManyRequests, `{"type":"usage_limit_reached","message":"quota"}`),
	"no model":   codexRefuses(http.StatusBadRequest, `{"type":"invalid_request_error","message":"The 'gpt-6-astra' model is not supported when using Codex with a ChatGPT account."}`),
	"no room":    codexStreams(codexNoRoom),
	"breaks off": codexStreams(`{"type":"response.output_text.delta","delta":"partial"}`, `{"type":"response.failed","response":{"error":{"code":"server_error"}}}`),
}

// Two layers take a Codex turn to another account: the lower one for a limit, a burst or a model that the plan lacks, the
// upper one when the model has no room, and that one tries again where the turn is by then. Neither sees what the other
// did, and each may move the chat. The owner's rule P8 (PATCHES §35): a chat leaves an account that cannot serve it, for
// the one that ended its turn whole, and for nothing less.
func TestWhereAChatLivesAfterTwoLayersMovedItsTurn(t *testing.T) {
	for _, row := range []struct {
		name     string
		says     [][]string // of each account, one after the other. Then it serves
		spent    bool       // the first account is, before the turn
		switches bool       // the upper layer may change the account, as it does unless told otherwise
		asked    string
		home     int
	}{
		{name: "a burst, then no room", says: [][]string{{"burst"}, {"no room"}}, asked: "011", home: 0},
		{name: "a burst, no room and a burst again", says: [][]string{{"burst"}, {"no room", "burst"}, {}}, asked: "0112", home: 0},
		{name: "a spent account, a burst and no room", says: [][]string{{}, {"burst"}, {"no room"}}, spent: true, asked: "122", home: 2},
		{name: "a limit, then no room", says: [][]string{{"limit"}, {"no room"}}, asked: "011", home: 1},
		{name: "no such model, then no room", says: [][]string{{"no model"}, {"no room"}}, asked: "011", home: 1},
		{name: "no room twice", says: [][]string{{"no room", "no room"}, {}}, switches: true, asked: "001", home: 1},
		{name: "a limit, and the answer breaks off", says: [][]string{{"limit"}, {"breaks off"}}, asked: "01", home: 0},
		{name: "a limit, and the answer breaks off, below a layer that switches", says: [][]string{{"limit"}, {"breaks off"}}, switches: true, asked: "01", home: 0},
		{name: "no such model, and the answer breaks off", says: [][]string{{"no model"}, {"breaks off"}}, asked: "01", home: 0},
		{name: "no room twice, and the answer breaks off", says: [][]string{{"no room", "no room"}, {"breaks off"}}, switches: true, asked: "001", home: 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			pool, seen := codexPinPool(t, func(w http.ResponseWriter, token string, index int) bool {
				says := row.says[token[len(token)-1]-'0']
				if index < len(says) {
					codexSays[says[index]](w)
				}
				return index < len(says)
			})
			server := codexEgressServer(t, pool, nil, len(row.says))
			server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: row.switches}
			fastCapacityGaps(server.CodexOverloadFailover, time.Millisecond)
			server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
			if row.spent {
				server.SchedulerRef.MarkExhausted(accounts.ProviderCodex, "codex-account-0", "")
			}
			if _, err := server.Sessions.Put("codex", "s", "codex-account-0", ""); err != nil {
				t.Fatal(err)
			}
			daemon := httptest.NewServer(server.Handler())
			defer daemon.Close()
			_, got := codexEgressPost(t, daemon.URL, "s")
			if asked := strings.ReplaceAll(strings.Join(seen(), ""), "oauth-token-", ""); asked != row.asked {
				t.Fatalf("asked the accounts %s, want %s; the client got %s", asked, row.asked, got)
			}
			if home := codexPinnedTo(t, server, "s"); home != fmt.Sprintf("codex-account-%d", row.home) {
				t.Errorf("the chat lives on %s now, want account %d", home, row.home)
			}
		})
	}
}

// OpenAI's page goes on saying that a seat has room when its workspace has no money left for it. Only the refusal tells, and
// only the layer that tries again reads it: each new chat was once placed there, met the refusal and moved, for days. The
// story what-lies-on-another-day-than-the-week plays it whole, at night.
func TestNewChatsStayAwayFromASeatWhoseWorkspaceIsSpent(t *testing.T) {
	for _, why := range []string{"workspace_owner_usage_limit_reached", "workspace_member_credits_depleted"} {
		pool, seen := codexPinPool(t, func(w http.ResponseWriter, token string, _ int) bool {
			if token == "oauth-token-0" {
				codexRefuses(http.StatusTooManyRequests, `{"type":"usage_limit_reached","rate_limit_reached_type":"`+why+`"}`)(w)
			}
			return token == "oauth-token-0"
		})
		page := func() selectacct.Scheduler {
			return selectacct.NewScheduler([]selectacct.Score{{AccountID: "codex-account-0", Provider: accounts.ProviderCodex, Headroom: 0.9, ShortHeadroom: 0.9, Fresh: true}})
		}
		server := codexEgressServer(t, pool, nil, 2)
		server.SchedulerRef = selectacct.NewSchedulerRef(page())
		if _, err := server.Sessions.Put("codex", "first", "codex-account-0", ""); err != nil {
			t.Fatal(err)
		}
		daemon := httptest.NewServer(server.Handler())
		defer daemon.Close()
		codexEgressPost(t, daemon.URL, "first")
		codexEgressPost(t, daemon.URL, "second")
		if got := strings.Join(seen(), " "); got != "oauth-token-0 oauth-token-1 oauth-token-1" {
			t.Errorf("%s: asked %s, want the seat once", why, got)
		}
		server.SchedulerRef.Set(page()) // it has been read again
		if !server.SchedulerRef.Get().Exhausted(accounts.ProviderCodex, "codex-account-0") {
			t.Errorf("%s: the page has put the seat back", why)
		}
	}
}

// Another region is asked over a way of its own, and there too the stream has no Content-Type. Without a look into it a
// region without room had "served", and the next one was never asked.
func TestCodexEgressTriesNextRegionOnUnlabelledStreamOverload(t *testing.T) {
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(codexEgressHeader) == "second" {
			codexStreams(`{"type":"response.completed","response":{"id":"from the second region"}}`)(w)
			return
		}
		codexStreams(codexNoRoom)(w)
	}))
	defer pool.Close()
	region := func(name string) *url.URL {
		passes := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.Out.Header.Set(codexEgressHeader, name) }}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header()["Content-Type"] = nil
			passes.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		return mustURL(t, server.URL)
	}
	daemon := httptest.NewServer(codexEgressServer(t, mustURL(t, pool.URL), []*url.URL{region("first"), region("second")}, 1).Handler())
	defer daemon.Close()
	// session-3 begins with the first region (TestCodexEgressTriesNextRegion).
	if status, got := codexEgressPost(t, daemon.URL, "session-3"); status != http.StatusOK || !strings.Contains(got, "from the second region") {
		t.Fatalf("%d %s", status, got)
	}
}

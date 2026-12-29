package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// stubRoundTripper answers every request with responses(req). Read calls once
// the requests have returned; concurrent callers may share one stub.
type stubRoundTripper struct {
	mu        sync.Mutex
	calls     int
	responses func(req *http.Request) *http.Response
}

func (s *stubRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.responses(req), nil
}

func claudeFailoverServer(t *testing.T) (Server, *session.Store) {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := Server{
		Accounts: []accounts.Account{
			{ID: "cooked@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-cooked"},
			{ID: "fresh@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-fresh"},
		},
		Sessions:     store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		ScoreAccounts: func(ctx context.Context, available []accounts.Account) ([]selectacct.Score, int) {
			scores := make([]selectacct.Score, 0, len(available))
			for _, account := range available {
				headroom := 1.0
				if account.ID == "cooked@example.com" {
					headroom = 0
				}
				scores = append(scores, selectacct.Score{AccountID: account.ID, Headroom: headroom, ShortHeadroom: headroom})
			}
			return scores, len(scores)
		},
	}
	return server.normalized(), store
}

const claudeSSEOverloadedEvent = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"

const claudeSSEMessageStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_sse\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\n" +
	"event: ping\ndata: {\"type\":\"ping\"}\n\n"

const claudeSSEContent = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"

const claudeSSETail = "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func claudeSSEResponse(body string) *http.Response {
	h := http.Header{}
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

// A login that cannot be renewed before a turn ends its account only when the renewal says that the login is no good, or when
// what is stored of it cannot be read. After a time that ran out, or a provider that fails, the account is well, and the chat
// stays with it: such a moment once held healthy accounts back.
func TestOnlyADeadLoginSendsATurnToTheNextAccount(t *testing.T) {
	for says, moves := range map[string]bool{
		"context deadline exceeded":                                                false,
		"Claude OAuth refresh failed: 503 Service Unavailable":                     false,
		`Claude OAuth refresh failed: 400 Bad Request: {"error": "invalid_grant"}`: true,
		"unreadable credential from keychain (bytes=132 offset=125 trailing_bytes=8 trailing_kind=binary-plist): invalid character 'b' after top-level value": true,
	} {
		server, store, _ := opusPoolServer(t, 1, 1)
		if _, err := store.Put("claude", "s", "one@example.com", ""); err != nil {
			t.Fatal(err)
		}
		server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
			if account.ID == "one@example.com" {
				return account, errors.New(says)
			}
			return account, nil
		}
		asked := ""
		server.Transport = bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			asked += strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
			return paidAnswer(200, "application/json", []byte(`{}`)), nil
		})
		client := httptest.NewRecorder()
		server.Handler().ServeHTTP(client, opusHandlerRequest(t, "s", `{"model":"claude-opus-5-5","messages":[]}`))
		chat, _ := store.Get("claude", "s")
		if (asked == "two") != moves || (client.Code == 200) != moves || (chat.AccountID == "two@example.com") != moves || server.SchedulerRef.Get().Exhausted(accounts.ProviderClaude, "one@example.com") != moves {
			t.Errorf("%s: %d from %q, and the chat lives on %s; want it to move: %v", says, client.Code, asked, chat.AccountID, moves)
		}
	}
}

// The daemon keeps back the start of a stream to see whether an overload follows, which it would send again unseen. When the
// model thinks for longer than that, the client has all of it, from the first byte on and in its order.
func TestAStreamThatThinksForLongLosesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, _, _ := opusPoolServer(t, 1, 1)
		server.Transport = bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
			answer := claudeSSEResponse("")
			out, in := io.Pipe()
			answer.Body = out
			go func() {
				for _, part := range []string{claudeSSEMessageStart, claudeSSEContent, claudeSSETail} {
					_, _ = io.WriteString(in, part)
					time.Sleep(time.Minute)
				}
				in.Close()
			}()
			return answer, nil
		})
		client := handles(server, opusHandlerRequest(t, "s", `{"model":"claude-opus-5-5","stream":true,"messages":[]}`))
		if got := client.Body.String(); got != claudeSSEMessageStart+claudeSSEContent+claudeSSETail {
			t.Errorf("%d %q", client.Code, got)
		}
	})
}

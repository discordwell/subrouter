package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/tailnet"
	"github.com/discordwell/subrouter/internal/tokencount"
)

func fixedClock(at time.Time) func() time.Time {
	return func() time.Time { return at }
}

// Thirty days are kept, and nothing is counted twice: not the rows that two
// daemons wrote for one hour, and not a turn that was saved before.
func TestTokenUsageRecorderPersistsAndPrunes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token-usage.jsonl")
	now := time.Date(2026, 9, 26, 10, 30, 0, 0, time.UTC)
	line := func(at time.Time, account string) string {
		body, _ := json.Marshal(TokenUsageRow{Hour: at.Truncate(time.Hour).Format(time.RFC3339), Provider: "codex", AccountID: account, Model: "gpt-5", Client: "a", Requests: 2, Usage: tokencount.Usage{InputTokens: 10}})
		return string(body) + "\n"
	}
	earlier := line(now.Add(-time.Hour), "acct-1")
	if err := os.WriteFile(path, []byte(line(now.AddDate(0, 0, -31), "old")+earlier+earlier+"not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := func() *TokenUsageRecorder {
		recorder := NewTokenUsageRecorder("", nil)
		recorder.path, recorder.now = path, fixedClock(now)
		return recorder
	}
	first := open()
	if err := first.compact(); err != nil {
		t.Fatal(err)
	}
	first.Record("codex", "acct-1", "gpt-5", "a", tokencount.Usage{InputTokens: 5, OutputTokens: 1}, true)
	for range 2 { // the second time there is nothing new
		if err := first.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := open().Rows(now.AddDate(0, 0, -40))
	if err != nil || len(rows) != 2 || rows[0].Requests != 4 || rows[0].InputTokens != 20 || rows[1].Requests != 1 || rows[1].InputTokens != 5 {
		t.Fatalf("rows = %+v (%v), want four turns of the hour before, one of this hour, and none of a month ago", rows, err)
	}
	if body, _ := os.ReadFile(path); strings.Contains(string(body), `"old"`) {
		t.Fatalf("the file still holds a row of 31 days ago:\n%s", body)
	}
}

type fakeTokenUsageWhoIs struct{ name string }

func (f fakeTokenUsageWhoIs) Lookup(context.Context, string) (tailnet.Identity, bool) {
	return tailnet.Identity{NodeName: f.name, LoginName: "someone@example.com"}, true
}

// Who a turn is counted for. PATCHES §166: every turn of a rented machine, which
// comes with an access token, was counted as unknown.
func TestTokenUsageClientPrecedence(t *testing.T) {
	const tailnet, public, loopback = "100.100.1.2:5555", "203.0.113.9:5555", "127.0.0.1:5555"
	recorder := NewTokenUsageRecorder("", fakeTokenUsageWhoIs{name: "leos-mbp.tail1234.ts.net."})
	sandbox := requestCaller{label: "sandbox", role: accesstoken.RoleMembership}
	for _, test := range []struct {
		name, remote, client, email string
		caller                      requestCaller
		want                        string
	}{
		{name: "access token", remote: public, caller: sandbox, want: "sandbox"},
		{name: "access token before the tailnet's name", remote: tailnet, caller: sandbox, want: "sandbox"},
		{name: "header before an access token", remote: public, client: "ci-runner_1.2", caller: sandbox, want: "ci-runner_1.2"},
		{name: "the shared token has no name", remote: public, caller: requestCaller{label: callerStaticProxy}, want: "unknown"},
		{name: "invalid header falls to the hash of the email", remote: loopback, client: "bad name!", email: "Alice@Example.com", want: "user:" + userEmailHash("alice@example.com")},
		{name: "overlong header", remote: loopback, client: strings.Repeat("a", 65), want: "unknown"},
		{name: "tailnet peer", remote: tailnet, want: "leos-mbp"},
		{name: "tailnet ipv6 peer", remote: "[fd7a:115c:a1e0::1]:5555", want: "leos-mbp"},
		{name: "public address", remote: public, want: "unknown"},
	} {
		r := withRequestCaller(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), test.caller)
		r.RemoteAddr = test.remote
		if test.client != "" {
			r.Header.Set(ClientNameHeader, test.client)
		}
		resolve, _ := recorder.tokenUsageClient(r, test.email)
		if got := resolve(); got != test.want {
			t.Errorf("%s: client = %q, want %q", test.name, got, test.want)
		}
	}
}

// README tells teams how to ask: how far back, and with by=client one row for each client over
// all hours. What is neither is refused.
func TestTokenUsageEndpointReadsItsQuestion(t *testing.T) {
	recorder, clock := newTestTokenUsageRecorder("")
	recorder.Record("codex", "acct-1", "gpt-5", "a", tokencount.Usage{InputTokens: 10}, true)
	clock.now = clock.now.Add(time.Hour)
	recorder.Record("codex", "acct-1", "gpt-5", "a", tokencount.Usage{InputTokens: 7}, true)
	recorder.Record("codex", "acct-1", "gpt-5", "b", tokencount.Usage{InputTokens: 99}, true)
	clock.now = clock.now.Add(30 * time.Hour)
	handler := Server{AdminToken: "admin-secret", TokenUsage: recorder}.Handler()
	for question, want := range map[string]struct {
		status int
		input  []int64
	}{"": {200, nil}, "since=48h": {200, []int64{10, 7, 99}}, "since=48h&by=client": {200, []int64{17, 99}}, "since=nope": {400, nil}, "by=hour": {400, nil}} {
		rec := roleRequest(handler, http.MethodGet, "/_subrouter/token-usage?"+question, tailnetRemote, bearer("admin-secret"))
		var answer struct{ Rows []TokenUsageRow }
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		var input []int64
		for _, row := range answer.Rows {
			input = append(input, row.InputTokens)
		}
		if rec.Code != want.status || !slices.Equal(input, want.input) {
			t.Errorf("%q answers %d with rows of %v tokens, want %+v", question, rec.Code, input, want)
		}
	}
}

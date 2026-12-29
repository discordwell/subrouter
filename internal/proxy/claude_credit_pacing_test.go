package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// keyServer is a daemon with a subscription of which so much is left and an API key,
// whose credit it writes down in file.
func keyServer(t *testing.T, file string, left float64) Server {
	t.Helper()
	return Server{
		Accounts: []accounts.Account{{ID: "plan", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-plan"},
			{ID: "claude:k", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "key"}},
		Sessions: newTestSessionStore(t),
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "plan", Provider: accounts.ProviderClaude, Fresh: true, Headroom: left, ShortHeadroom: left, WeeklyHeadroom: left},
			{AccountID: "claude:k", Provider: accounts.ProviderClaude, Headroom: 0.01, ShortHeadroom: 0.01, MissingModelSupport: selectacct.ModelSupportUnknown}})),
		MaxBodyBytes: 1 << 16,
		claudeCosts:  newClaudeCostStore(file),
	}
}

// keyCredit is `sr key-credit`, or `sr key-credit set` with what body says.
func keyCredit(server Server, body string) (int, ClaudeCreditStatus) {
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	answer := httptest.NewRecorder()
	server.handleClaudeKeyCredit(answer, loopbackAdminRequest(method, "/_subrouter/claude-key-credit", strings.NewReader(body)))
	var all map[string]ClaudeCreditStatus
	_ = json.Unmarshal(answer.Body.Bytes(), &all)
	return answer.Code, all["claude:k"]
}

func newClaudeChat(t *testing.T, server Server, name string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "https://subrouter.test/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6","max_tokens":8,"messages":[]}`))
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", name)
	account, _, _, err := server.accountForSessionProvider(accounts.ProviderClaude, "claude", name, req)
	if err != nil {
		return ""
	}
	return account.ID
}

// A subscription goes before an API key, whose credit counts by what somebody set. When
// Anthropic says that it is spent, no worker uses the key until its next month begins, but
// for one try a day, and then all of it is there again. Paid extra usage of the plan is
// never the way out (PATCHES §23).
func TestAKeyWhoseCreditIsSpentWaitsForItsNextMonth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "costs.json")
		ends := time.Now().UTC().Add(40 * time.Hour)
		if code, _ := keyCredit(keyServer(t, file, 0), `{"account_id":"claude:k","amount_usd":300,"spent_usd":150,"expires_at":"`+ends.Format(time.RFC3339)+`"}`); code != http.StatusOK {
			t.Fatalf("setting the credit answered %d", code)
		}
		if got := newClaudeChat(t, keyServer(t, file, 0.9), "with a plan"); got != "plan" {
			t.Errorf("with room on the plan a chat goes to %q", got)
		}
		for _, step := range []struct {
			after time.Duration
			spent bool // Anthropic says so now
			want  string
		}{{0, false, "claude:k"}, {0, true, ""}, {23 * time.Hour, false, ""}, {2 * time.Hour, false, "claude:k"}, {0, true, ""}, {14 * time.Hour, false, ""}, {2 * time.Hour, false, "claude:k"}} {
			time.Sleep(step.after)
			if step.spent {
				keyServer(t, file, 0).markClaudeCreditExhausted("claude:k")
			}
			if got := newClaudeChat(t, keyServer(t, file, 0), "chat"); got != step.want { // each time by another worker
				t.Errorf("%s before the month ends a chat goes to %q, want %q", time.Until(ends).Round(time.Hour), got, step.want)
			}
		}
		if _, credit := keyCredit(keyServer(t, file, 0), ""); credit.GrantUSD != 300 || credit.SpentUSD != 0 || !credit.ExpiresAt.After(ends) {
			t.Errorf("in the next month the credit reads %+v", credit)
		}
	})
}

// A file that nobody can read is not written over: it holds what somebody set.
func TestABrokenCreditFileIsLeftAsItIs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "costs.json")
	if err := os.WriteFile(file, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _ := keyCredit(keyServer(t, file, 0), `{"account_id":"claude:k","amount_usd":200}`)
	if text, err := os.ReadFile(file); err != nil || code != http.StatusInternalServerError || string(text) != "{not json" {
		t.Fatalf("setting a credit answered %d, and the file reads %q, %v", code, text, err)
	}
}

// The failover hands on an answer with only the account's name, and the credit of a key is
// charged all the same (#572). What it wrote to the cache for an hour costs more than what it
// wrote for five minutes, and counted the same until 2026-12-29.
func TestAnAnswerIsChargedToTheCreditOfItsKey(t *testing.T) {
	server := keyServer(t, filepath.Join(t.TempDir(), "costs.json"), 0)
	keyCredit(server, `{"account_id":"claude:k","amount_usd":200}`)
	response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"msg","type":"message","model":"claude-sonnet-4-6","usage":{"input_tokens":1000000,"output_tokens":100000,
		"cache_creation_input_tokens":300000,"cache_creation":{"ephemeral_5m_input_tokens":100000,"ephemeral_1h_input_tokens":200000}}}`))}
	req, _ := http.NewRequest(http.MethodPost, "https://subrouter.test/v1/messages", strings.NewReader(`{}`))
	server.wrapTokenUsageBody(response, req, tokenUsageRequest{requestModel: "claude-sonnet-4-6"},
		accounts.Account{ID: "claude:k", Provider: accounts.ProviderClaude, CredentialVersion: "v"})
	_, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	server.claudeCosts.loadedAt = time.Time{}
	if _, credit := keyCredit(server, ""); credit.SpentUSD < 6.07 || credit.SpentUSD > 6.08 || credit.BurnPerHour != 1.01 {
		t.Fatalf("spent $%v at $%v an hour, want $6.075: 3 new, 0.375 and 1.20 written, 1.50 answered, and a sixth of it an hour", credit.SpentUSD, credit.BurnPerHour)
	}
}

// `sr key-credit`, upstream's too, says how fast a key's credit goes and whether it will be spent before it expires. No chat goes to a
// key for that: keys come after every plan.
func TestAKeysCreditSaysItsPace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "costs.json")
		says := func(after time.Duration, usd float64) string {
			time.Sleep(after)
			server := keyServer(t, file, 0.9)
			if usd > 0 {
				server.claudeCosts.pending = map[string]float64{"claude:k": usd}
			}
			_, credit := keyCredit(server, "")
			if got := newClaudeChat(t, server, "chat"); got != "plan" {
				t.Errorf("a chat goes to %q while a plan has room", got)
			}
			return fmt.Sprintf("$%v an hour, %s", credit.BurnPerHour, credit.Pace)
		}
		const day = 24 * time.Hour
		if code, _ := keyCredit(keyServer(t, file, 0), `{"account_id":"claude:k","amount_usd":300,"expires_at":"`+time.Now().UTC().Add(30*day).Format(time.RFC3339)+`"}`); code != http.StatusOK {
			t.Fatalf("setting the credit answered %d", code)
		}
		for _, step := range []struct {
			after time.Duration
			usd   float64
			want  string
		}{{day, 0, "$0 an hour, on schedule"}, {5 * day, 0, "$0 an hour, behind"}, {0, 6, "$1 an hour, on pace"}, {6 * time.Hour, 0, "$0.37 an hour, behind"},
			{23 * day, 0, "$0 an hour, final 48h"}, {0, 300, "$50 an hour, metered out"}} {
			if got := says(step.after, step.usd); got != step.want {
				t.Errorf("%s on: %s, want %s", step.after, got, step.want)
			}
		}
	})
}

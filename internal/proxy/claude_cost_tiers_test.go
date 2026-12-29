package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

const (
	anthropicCreditBalanceBody        = `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits."},"request_id":"req_test"}`
	anthropicThirdPartyExtraUsageBody = `{"type":"error","error":{"type":"invalid_request_error","message":"Third-party apps now draw from your extra usage, not your plan limits. Turn on extra usage to keep going."},"request_id":"req_test"}`
)

func claudeCostTierRequest(t *testing.T, apiKey string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", apiKey)
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(`{}`)), nil }
	return req
}

// Two refusals of Anthropic are about money and come as a 400, which is else the client's own fault and goes to it as it is.
//
// A client that is not Claude Code is refused on every subscription in the same way. So no other one is asked and none is
// marked: Claude Code goes on there. A key that is paid by use takes the turn and the chat, and nothing else does, neither
// a subscription in a second try nor Opus. Without a key the client reads what to do, and does not try again.
//
// A key whose credit is spent says so in a 400, or as the first event of a stream. The turn goes on to the next key, and
// the spent one is left alone, or each new chat would begin there. When all are spent the client reads the pool's 503,
// which cr claude takes to Bedrock, and never Anthropic's bill.
func TestARefusalForMoneyGoesToAKeyThatPays(t *testing.T) {
	const wrong = `{"type":"error","error":{"type":"invalid_request_error","message":"messages: field required"}}`
	const slow = `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`
	for _, row := range []struct {
		name    string
		has     string   // the accounts: s1 and s2 are subscriptions, k1 and k2 keys, and z is spent for two hours
		answers []string // one after the other, and then all is well
		code    int      // of the answers that are a refusal
		status  int
		body    string
		asked   string
		then    string // who is asked for the chat's next turn
	}{
		{"another client, and no key", "s1 s2", []string{anthropicThirdPartyExtraUsageBody}, 400, 400, "isn't Claude Code", "s1", "s1"},
		{"another client, and a key", "s1 s2 k1", []string{anthropicThirdPartyExtraUsageBody}, 400, 200, "all is well", "s1 k1", "k1"},
		{"another client, and the key stumbles", "s1 s2 k1", []string{anthropicThirdPartyExtraUsageBody, "408"}, 400, 200, "all is well", "s1 k1 k1", "k1"},
		{"another client, and the key pauses", "s1 s2 k1", []string{anthropicThirdPartyExtraUsageBody, slow}, 400, 429, "slow down", "s1 k1", "s1"},
		{"its extra usage is used up", "s1 s2 k1", []string{`{"error":{"message":"Your extra usage limit is reached."}}`}, 400, 400, "limit is reached", "s1", "s2"},
		{"something else is wrong", "s1 s2 k1", []string{wrong}, 400, 400, wrong, "s1", "s1"},
		{"the credit is spent", "k1 k2", []string{anthropicCreditBalanceBody}, 400, 200, "all is well", "k1 k2", "k2"},
		{"it is spent, in other words", "k1 k2", []string{`{"error":{"message":"Insufficient credits"}}`}, 402, 200, "all is well", "k1 k2", "k2"},
		{"it is spent, without words", "k1 k2", []string{`{"type":"billing_error","message":"request denied"}`}, 403, 200, "all is well", "k1 k2", "k2"},
		{"it is spent, in a stream", "k1 k2", []string{"event: error\ndata: " + anthropicCreditBalanceBody + "\n\n"}, 200, 200, "all is well", "k1 k2", "k2"},
		{"the next key is spent a turn later", "k1 k2", []string{anthropicCreditBalanceBody, "well", anthropicCreditBalanceBody}, 400, 200, "all is well", "k1 k2", "k2"},
		{"all credit is spent, and the plan too", "k1 z", []string{anthropicCreditBalanceBody}, 400, 503, "no non-exhausted claude accounts", "k1", ""},
		{"all credit is spent", "k1", []string{anthropicCreditBalanceBody}, 400, 503, "no non-exhausted claude accounts", "k1", ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, store, logs := opusPoolServer(t, 1, 1)
				server.Accounts, server.ClientRetryAfterMax = nil, time.Minute
				for _, name := range strings.Fields(row.has) {
					mode := accounts.AuthModeOAuth
					if name[0] == 'k' {
						mode = accounts.AuthModeAPIKey
					}
					server.Accounts = append(server.Accounts, accounts.Account{ID: name, Provider: accounts.ProviderClaude, AuthMode: mode, Token: name})
				}
				server.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{scoreFromUsageWindows(accounts.ProviderClaude, "z", []accounts.UsageWindow{fiveHour(100, time.Now().Add(2*time.Hour))})}))
				server.ActiveSessions = NewActiveSessions() // one for both turns, as in a daemon
				if _, err := store.Put("claude", "s", server.Accounts[0].ID, ""); err != nil {
					t.Fatal(err)
				}
				var asked []string
				left := slices.Clone(row.answers)
				server.Transport = bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					key, login := r.Header.Get("X-Api-Key"), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					if asked = append(asked, key+login); strings.HasPrefix(key, "s") || strings.HasPrefix(login, "k") {
						t.Errorf("a key goes as a key and a login as a login: %v", r.Header)
					}
					if len(left) == 0 || left[0] == "well" {
						left = left[min(1, len(left)):]
						return paidAnswer(200, "application/json", []byte(`{"id":"all is well"}`)), nil
					}
					said, kind := left[0], "application/json"
					switch left = left[1:]; {
					case said == "408":
						return paidAnswer(408, kind, nil), nil
					case said == slow: // for longer than a turn waits for the same key
						response := paidAnswer(429, kind, []byte(said))
						response.Header.Set("Retry-After", "30")
						return response, nil
					case row.code == 200:
						kind = "text/event-stream"
					}
					return paidAnswer(row.code, kind, []byte(said)), nil
				})
				turn := func(model string) (*httptest.ResponseRecorder, string) {
					asked = nil
					client := handles(server, opusHandlerRequest(t, "s", `{"model":"`+model+`","messages":[]}`))
					return client, strings.Join(asked, " ")
				}
				client, first := turn(models.Fable)
				if client.Code != row.status || !strings.Contains(client.Body.String(), row.body) || first != row.asked {
					t.Errorf("%d %s from %q, want %d %s from %q\n%s", client.Code, client.Body, first, row.status, row.body, row.asked, logs)
				}
				if wait := client.Header().Get("Retry-After"); strings.HasSuffix(row.has, "z") && (wait != "60" || !strings.Contains(client.Body.String(), "retry after 7200s")) { // PATCHES §78
					t.Errorf("the client is to come back after %s seconds, and reads %s, want a minute, and that z needs two hours", wait, client.Body)
				}
				if again := client.Header().Get("X-Should-Retry"); (again == "false") != (row.body == "isn't Claude Code") {
					t.Errorf("X-Should-Retry: %q", again)
				}
				// Each chat that begins on a key finds its credit spent, and then no model is served there.
				spent := row.has[0] == 'k'
				if client, then := turn(map[bool]string{false: models.Fable, true: models.Opus}[spent]); then != row.then || strings.Contains(client.Body.String(), "credit balance") {
					t.Errorf("the next turn goes to %q, want %q, and the client reads %s\n%s", then, row.then, client.Body, logs)
				}
				page := server.withClaudeCostTiers([]AccountUsageStatus{{AccountStatus: AccountStatus{ID: "k1", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey}}})
				if held := !page[0].CreditsExhaustedUntil.IsZero(); held != spent {
					t.Errorf("the page says that the credit of k1 is spent: %v", held)
				}
			})
		})
	}
}

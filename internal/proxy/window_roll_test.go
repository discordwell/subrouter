package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// An account filled a window, the window rolled, and nobody has read the account since. It has room again: its chat stays, where its
// cache is, and new ones come. Codex says beside its windows that the limit is reached, and not until when, and that flag held an
// account as spent long after: chats moved away, and new ones went to accounts with next to nothing left. But where the flag may
// stand for something else than the window that rolled, the account stays out until it is read.
func TestAnAccountIsBackOnceTheWindowThatFilledItHasRolled(t *testing.T) {
	const fiveHours, week, month = 18000, 604800, 2592000
	const soon, later, past = "SOON", "LATER", "PAST"
	window := func(used string, length int, rolls string) string {
		return fmt.Sprintf(`{"used_percent":%s,"limit_window_seconds":%d,"reset_at":%s}`, used, length, rolls)
	}
	reached := func(primary, secondary string) string {
		return fmt.Sprintf(`{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":%s,"secondary_window":%s}}`, primary, secondary)
	}
	for name, c := range map[string]struct {
		says string // OpenAI's page. "" for an account of Claude's whose five hours were full
		back bool
	}{
		"Claude's five hours":            {"", true},
		"its five hours":                 {reached(window("100", fiveHours, soon), window("47", week, later)), true},
		"its only window, of 30 days":    {reached(window("100", month, soon), "null"), true},
		"its week too":                   {reached(window("100", fiveHours, soon), window("100", week, later)), false},
		"no window that is full":         {reached(window("60", fiveHours, soon), window("47", week, later)), false},
		"perhaps a week nobody can read": {reached(window("100", fiveHours, soon), window("null", week, later)), false},
		"not the window that had ended":  {reached(window("100", fiveHours, past), window("47", week, later)), false},
		"a spending cap":                 {`{"rate_limit":null,"spend_control":{"reached":true,"individual_limit":{"used_percent":100,"reset_at":SOON}}}`, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			rolls, far := time.Now().Add(time.Hour), time.Now().Add(72*time.Hour)
			provider, path, body, chat := accounts.ProviderClaude, "/v1/messages", `{"model":"claude-opus-5-6","messages":[]}`, "X-Claude-Code-Session-Id"
			windows := []accounts.UsageWindow{fiveHour(100, rolls), sevenDay(40, far)}
			if c.says != "" {
				provider, path, body, chat = accounts.ProviderCodex, "/v1/responses", `{"model":"gpt-5.6-codex","input":[]}`, "session_id"
				page := strings.NewReplacer(soon, fmt.Sprint(rolls.Unix()), later, fmt.Sprint(far.Unix()), past, fmt.Sprint(time.Now().Add(-time.Minute).Unix())).Replace(c.says)
				read, err := accounts.FetchCodexUsageDetails(t.Context(), &http.Client{Transport: spendControlRoundTripper(page)}, accounts.Account{AuthMode: accounts.AuthModeOAuth, Token: "t"})
				if err != nil {
					t.Fatal(name, err)
				}
				windows = read.Windows
			}
			score := func(id string, windows []accounts.UsageWindow) selectacct.Score {
				score := scoreFromUsageWindows(provider, id, windows)
				score.Provider, score.Fresh = provider, true
				return score
			}
			account := func(id string) accounts.Account {
				return accounts.Account{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: id}
			}
			served := ""
			at := mustURL(t, "http://provider.example")
			server := Server{Upstream: at, ClaudeUpstream: at, Accounts: []accounts.Account{account("filled"), account("nearly")}, Sessions: newSessionStore(t), MaxBodyBytes: 1 << 20,
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{score("filled", windows), score("nearly", []accounts.UsageWindow{fiveHour(94, far), sevenDay(47, far)})})),
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					served = bearerToken(r.Header.Get("Authorization"))
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})}
			if _, err := server.Sessions.Put(string(provider), "warm", "filled", ""); err != nil {
				t.Fatal(err)
			}
			turn := func(id string, back bool) {
				t.Helper()
				r := requestFromHere(http.MethodPost, path, strings.NewReader(body))
				r.Header.Set(chat, id)
				server.Handler().ServeHTTP(httptest.NewRecorder(), r)
				if want := map[bool]string{true: "filled", false: "nearly"}[back]; served != want {
					t.Errorf("%s: the turn of the chat %q goes to the account that is %s, want %s", name, id, served, want)
				}
			}
			turn("new before the roll", false)
			time.Sleep(time.Hour + time.Second)
			turn("warm", c.back)
			turn("new after the roll", c.back)
			time.Sleep(3 * time.Minute) // for longer than a test's front lives
		})
	}
}

package proxy

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/selectacct"
)

// retryAfterToken is what another program, cmux, reads out of an agent's error text to know when it may go on.
var retryAfterToken = regexp.MustCompile(`retry after (\d+)s`)

func usageWindow(name string, used float64, windowSeconds int64, resetAt time.Time) accounts.UsageWindow {
	return accounts.UsageWindow{Name: name, UsedPercent: used, LimitWindowSeconds: windowSeconds, ResetAt: resetAt, ResetAfterSeconds: int64(time.Until(resetAt).Seconds())}
}

func fiveHour(used float64, resetAt time.Time) accounts.UsageWindow {
	return usageWindow("5h", used, 5*60*60, resetAt)
}

func sevenDay(used float64, resetAt time.Time) accounts.UsageWindow {
	return usageWindow("7d", used, 7*24*60*60, resetAt)
}

// A turn that finds every account spent is told when the first of them has room again, which is when the last of that account's
// limits has rolled. The header and the text say the same, and neither says anything when nobody knows. In team mode the server's
// own word is all that comes through, and it goes into both as well.
func TestASpentPoolSaysWhenItHasRoomAgain(t *testing.T) {
	now := time.Now()
	in := func(hours float64) time.Time { return now.Add(time.Duration(hours * float64(time.Hour))) }
	type windows = []accounts.UsageWindow
	for name, c := range map[string]struct {
		accounts []windows
		refused  time.Time // until when an answer of the provider's holds the first
		free     time.Time
		words    string
	}{
		"the first of three":              {[]windows{{fiveHour(100, in(2)), sevenDay(40, in(72))}, {fiveHour(100, in(0.75)), sevenDay(50, in(72))}, {fiveHour(100, in(3)), sevenDay(10, in(96))}}, time.Time{}, in(0.75), "in 45m ("},
		"its week too":                    {[]windows{{fiveHour(100, in(1)), sevenDay(100, in(30))}}, time.Time{}, in(30), "in 1d6h ("},
		"refused for longer than it says": {[]windows{{fiveHour(100, in(0.2)), sevenDay(30, in(72))}}, in(1.5), in(1.5), "in 1h30m ("},
		"nobody knows":                    {[]windows{{fiveHour(100, time.Time{})}}, time.Time{}, time.Time{}, "accounts available\n"},
	} {
		server := Server{Sessions: newSessionStore(t), ClaudeUpstream: mustParseURL(t, "http://127.0.0.1:1"), MaxBodyBytes: 1 << 20}
		var scores []selectacct.Score
		for i, windows := range c.accounts {
			id := string(rune('a' + i))
			server.Accounts = append(server.Accounts, accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id})
			scores = append(scores, scoreFromUsageWindows(accounts.ProviderClaude, id, windows))
		}
		server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
		if !c.refused.IsZero() {
			server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderClaude, "a", "", c.refused)
		}
		turn := requestFromHere(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
		turn.Header = http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"s1"}}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, turn)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get(subrouterReasonHeader) != "pool_exhausted" || !strings.Contains(w.Body.String(), c.words) {
			t.Errorf("%s: %d %s %q, want a 503 with %q", name, w.Code, w.Header().Get(subrouterReasonHeader), w.Body, c.words)
		}
		saysWhen(t, name, w, c.free)
	}
	w := httptest.NewRecorder()
	Server{}.writeAccountSelectionUnavailable(w, httptest.NewRequest(http.MethodPost, "/v1/messages", nil), &broker.HTTPStatusError{StatusCode: http.StatusServiceUnavailable, RetryAfter: "1800"})
	saysWhen(t, "in team mode", w, in(0.5))
}

// saysWhen holds that the header and the text name one time, about free, and none when free is none.
func saysWhen(t *testing.T, name string, w *httptest.ResponseRecorder, free time.Time) {
	t.Helper()
	header, text := w.Header().Get("Retry-After"), retryAfterToken.FindStringSubmatch(w.Body.String())
	if free.IsZero() {
		if header != "" || text != nil {
			t.Errorf("%s: nobody knows when, and it says %q and %q", name, header, text)
		}
		return
	}
	wait, err := time.ParseDuration(header + "s")
	if err != nil || text == nil || text[1] != header || (wait-time.Until(free)).Abs() > 3*time.Second {
		t.Errorf("%s: the header says %q and the text %q, want both to say about %v", name, header, w.Body, time.Until(free))
	}
}

package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/selectacct"
)

// Whoever says how long a turn waits for room, in the settings or with the turn, gets the provider's refusal when that is over. Two
// others wait as well, the front and, for a short Codex turn, the other accounts: the front would bring a 503 again for its own
// eight minutes. A word from another machine counts only where the owner of this one lets it.
func TestATurnWaitsForRoomAsLongAsSomebodySaid(t *testing.T) {
	const claude, codex = "/v1/messages", "/v1/responses"
	restore := config.InForce()
	defer config.Enforce(*restore)
	for name, c := range map[string]struct {
		path    string
		status  int
		headers string
		from    string
		set     func(*config.Rules)
		waits   time.Duration // about so long, and it is tried in between
		tries   int           // at least
	}{
		"Claude, as sr claude says":        {path: claude, status: 529, headers: "X-Subrouter-Retry: interval=2s,max-wait=20m", waits: 20 * time.Minute, tries: 500},
		"a 503, which the front waits out": {path: claude, status: 503, headers: "X-Subrouter-Retry: max-wait=1m", waits: time.Minute, tries: 7},
		"the pause alone":                  {path: claude, status: 529, headers: "X-Subrouter-Retry: interval=30s", waits: 8 * time.Minute, tries: 15},
		"as config.json says":              {path: claude, status: 503, set: func(r *config.Rules) { r.OverloadWait.Duration = 30 * time.Second }, waits: 30 * time.Second, tries: 5},
		"nobody says anything":             {path: claude, status: 529, waits: 3 * time.Second, tries: 3},
		"another machine says it":          {path: claude, status: 529, headers: "X-Subrouter-Retry: max-wait=20m", from: "192.0.2.9:4711", waits: 3 * time.Second, tries: 3},
		"another one that may":             {path: claude, status: 529, headers: "X-Subrouter-Retry: max-wait=20m", from: "192.0.2.9:4711", set: func(r *config.Rules) { r.ClientsChooseWaits = "on" }, waits: 20 * time.Minute, tries: 50},
		"a pinned Claude chat":             {path: claude, status: 503, headers: "X-Subrouter-Retry: max-wait=1m\nX-Subrouter-Account-ID: one", waits: time.Minute, tries: 7},
		"a short Codex turn":               {path: codex, status: 503, headers: "X-Subrouter-Retry: interval=2s,max-wait=1m", waits: time.Minute, tries: 25},
		"a pinned Codex chat":              {path: codex, status: 503, headers: "X-Subrouter-Retry: interval=2s,max-wait=1m\nX-Subrouter-Account-ID: one", waits: time.Minute, tries: 25},
		"Codex, a try each second":         {path: codex, status: 503, headers: "X-Subrouter-Capacity-Retry: persist\nX-Subrouter-Capacity-Retry-Budget: 5m", waits: 5 * time.Minute, tries: 250},
	} {
		synctest.Test(t, func(t *testing.T) {
			rules := config.Default().Rules
			if c.set != nil {
				c.set(&rules)
			}
			config.Enforce(rules)
			provider, body := accounts.ProviderClaude, `{"model":"claude-opus-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
			if c.path == codex {
				provider, body = accounts.ProviderCodex, `{"model":"gpt-6","stream":true,"input":"hi"}`
			}
			tried := map[string]int{}
			var pool []accounts.Account
			var scores []selectacct.Score
			for _, id := range []string{"one", "two"} {
				pool = append(pool, accounts.Account{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id})
				scores = append(scores, selectacct.Score{AccountID: id, Provider: provider, Headroom: 1, ShortHeadroom: 1})
			}
			server := Server{ClaudeUpstream: mustURL(t, "https://api.anthropic.example"), CodexUpstream: mustURL(t, "https://chatgpt.example"), Accounts: pool, Sessions: newSessionStore(t),
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)), MaxBodyBytes: 1 << 20, LocalProxyToken: holdTestProxyToken, CodexOverloadFailover: &CodexOverloadFailoverConfig{Enabled: true},
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					tried[r.Header.Get("Authorization")]++
					refusal := httptest.NewRecorder()
					refusal.WriteHeader(c.status)
					return refusal.Result(), nil
				})}
			waitsFor(8 * time.Minute).on(&server)
			turn := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(body))
			turn.RemoteAddr = "127.0.0.1:4711"
			if c.from != "" {
				turn.RemoteAddr = c.from
			}
			for line := range strings.Lines("Authorization: Bearer " + holdTestProxyToken + "\nContent-Type: application/json\nX-Subrouter-Session: s\n" + c.headers) {
				if key, value, ok := strings.Cut(strings.TrimSpace(line), ": "); ok {
					turn.Header.Set(key, value)
				}
			}
			began, answer := time.Now(), httptest.NewRecorder()
			server.Handler().ServeHTTP(answer, turn)
			waited, tries := time.Since(began), 0
			for _, n := range tried {
				tries += n
			}
			if answer.Code != c.status || waited > c.waits+time.Second || waited < c.waits*9/10-2*time.Second || tries < c.tries || len(tried) != 1 {
				t.Errorf("%s: %d after %v and the tries %v, want %d after about %v and at least %d tries at one account", name, answer.Code, waited, tried, c.status, c.waits, c.tries)
			}
			time.Sleep(2 * time.Minute) // for the front to end
		})
	}
}

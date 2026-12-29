package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/providers"
)

// Claude Code sends some requests that name neither it nor a chat: a look whether the line is up, from Bun, and calls that only
// Anthropic's own headers tell from others. They went to ChatGPT, which answered with a web page. They belong to Claude, and
// what is about the account goes to Anthropic by the one login that the machine shows there, never to a box, which has another.
// A provider that the path names comes first, and no login of another one goes there.
func TestARequestOfClaudeCodeNeverGoesToCodex(t *testing.T) {
	var mu sync.Mutex
	asked := ""
	answers := func(who string) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if who == "box" && answeredHealth(w, r) {
				return
			}
			mu.Lock()
			asked += who + " " + r.Method + " " + r.URL.Path + " " + strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") + r.Header.Get("X-Subrouter-Agent") + "\n"
			mu.Unlock()
			_, _ = io.WriteString(w, `{}`)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	server := identityServer(t, mustURL(t, answers("claude")), "mid@example.com", true)
	server.CodexUpstream = mustURL(t, answers("codex"))
	server.ProviderUpstreams = providers.Set{"kimi": mustURL(t, answers("kimi"))}
	server.Accounts = append(server.Accounts, accounts.Account{ID: "codex", AuthMode: accounts.AuthModeOAuth, Token: "tok-codex"}) // an old record, which names no provider
	withBox := server
	withBox.PeerSet = boxes(boxOf(config.Box{Address: answers("box")}))
	for _, row := range []struct{ request, header, value, want string }{
		{"HEAD /api/hello", "User-Agent", "Bun/1.4.3", `^claude HEAD /api/hello tok-mid\n$`},
		{"GET /v1/models", "Anthropic-Version", "2023-06-01", `^(claude GET /v1/models tok-\w+|box GET /v1/models claude)\n$`},
		{"GET /v1/models", "Anthropic-Beta", "oauth-2025-04-20", `^(claude GET /v1/models tok-\w+|box GET /v1/models claude)\n$`},
		{"GET /backend-api/codex/models", "User-Agent", "codex-tui/0.162.1", `^(codex|box) .*\n$`},
		{"POST /kimi/v1/messages", "Anthropic-Version", "2023-06-01", `^(box POST /kimi/v1/messages .*\n)?$`}, // nobody here has a key
	} {
		for name, daemon := range map[string]Server{"alone": server, "with a box": withBox} {
			asked = ""
			method, path, _ := strings.Cut(row.request, " ")
			r := requestFromHere(method, path, nil)
			r.Header.Set(row.header, row.value)
			daemon.Handler().ServeHTTP(httptest.NewRecorder(), r)
			mu.Lock()
			if !regexp.MustCompile(row.want).MatchString(asked) {
				t.Errorf("%s, %s: %s went to %q, want %s", row.request, row.header, name, asked, row.want)
			}
			mu.Unlock()
		}
	}
}

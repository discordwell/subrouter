package proxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// internalHeaders are those in h that only a subrouter reads, or that a machine on the way adds. None may reach a provider
// (docs/design/promises.md). The net holds each request of its stories against that, and the tests of the ways that it does
// not go ask here: the paid key of Fable, Bedrock, and the other regions of Codex.
func internalHeaders(h http.Header) []string {
	var found []string
	for name := range h {
		if name = http.CanonicalHeaderKey(name); strings.HasPrefix(name, "X-Subrouter-") || slices.Contains([]string{"X-Pool-Hop", "X-Model", "X-User-Email", "X-Forwarded-For", "Forwarded", "X-Real-Ip"}, name) {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return found
}

// saysInternal puts onto a request what clients and other daemons say to subrouter, one header that no list names, and one of
// Claude Code's own, which has to arrive.
func saysInternal(h http.Header, model string) {
	h.Set("X-Model", model)
	for _, name := range []string{"X-Subrouter-Client", "X-Subrouter-Retry-Policy", "X-User-Email", "X-Claude-Code-Session-Id"} {
		h.Set(name, "said")
	}
}

// What stands behind --upstream is a provider like any other, unless SUBROUTER_FORWARD_SESSION_HEADERS says that it is another
// subrouter, which has to know the chat.
func TestOnlyAnotherSubrouterIsToldWhatSubrouterReads(t *testing.T) {
	for _, row := range []struct {
		upstream string
		chain    bool
	}{{"", false}, {"https://gateway.example.com", false}, {"https://another.example.com", true}} {
		var sent http.Header
		server := Server{ClaudeUpstream: mustURL(t, "https://api.example.com"), ForwardSessionHeaders: row.chain, Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil),
			Accounts: []accounts.Account{{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "a"}},
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				sent = r.Header.Clone()
				return paidAnswer(200, "application/json", []byte(`{}`)), nil
			})}
		if row.upstream != "" {
			server.Upstream = mustURL(t, row.upstream)
		}
		r, client := opusHandlerRequest(t, "s1", `{"model":"claude-opus-5-5","messages":[]}`), httptest.NewRecorder()
		saysInternal(r.Header, "claude-opus-5-5")
		r.Header.Set(remotePoolHopHeader, "1") // as if another daemon had sent it here
		server.Handler().ServeHTTP(client, r)
		told := internalHeaders(sent)
		if client.Code != http.StatusOK || sent.Get("X-Claude-Code-Session-Id") != "said" || (len(told) > 0) != row.chain || row.chain && (sent.Get("X-Subrouter-Agent") != "claude" || sent.Get("X-Subrouter-Session") != "s1") {
			t.Errorf("%+v: %d, and it is told %v in %v", row, client.Code, told, sent)
		}
	}
}

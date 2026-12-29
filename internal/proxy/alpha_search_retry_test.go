package proxy

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// breaksOnce is the way to a provider whose first connection breaks. It keeps what came, and how often its open connections were closed.
type breaksOnce struct {
	bodies []string
	closed int
}

func (b *breaksOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	if b.bodies = append(b.bodies, string(body)); len(b.bodies) == 1 {
		return nil, &net.OpError{Op: "write", Net: "tcp", Err: net.ErrClosed}
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
}

func (b *breaksOnce) CloseIdleConnections() { b.closed++ }

// A question is sent again after a broken connection, a web search of Codex too, which once came back as a 502 where a turn went on.
// What may have changed something is not. And the connections of all other chats stay open: closing them for each try took all the
// ports of a machine once, which broke more connections.
func TestABrokenConnectionCostsAQuestionNothing(t *testing.T) {
	for path, tries := range map[string]int{"/responses": 2, "/alpha/search": 2, "/alpha/search/save": 1, "/codex/analytics-events/events": 1} {
		way := &breaksOnce{}
		handler := Server{
			CodexUpstream: &url.URL{Scheme: "https", Host: "pool.invalid"},
			Accounts:      []accounts.Account{{ID: "codex-account", AuthMode: accounts.AuthModeOAuth, Token: "oauth-token"}},
			Sessions:      newSessionStore(t),
			Scheduler:     selectacct.NewScheduler(nil),
			MaxBodyBytes:  1 << 20,
			Transport:     way,
		}.Handler()
		const question = `{"query":"ephemeral port exhaustion"}`
		r, w := requestFromHere(http.MethodPost, path, strings.NewReader(question)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(w, r)
		if len(way.bodies) != tries || way.bodies[tries-1] != question || way.closed > 0 || (w.Code == http.StatusOK) != (tries > 1) {
			t.Errorf("%s: answered %d after %q, and all connections closed %d times; want %d tries", path, w.Code, way.bodies, way.closed, tries)
		}
	}
}

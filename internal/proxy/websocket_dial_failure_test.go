package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/gorilla/websocket"
)

// A websocket dial that the upstream rejects used to produce no log line at
// all, so a client reporting "Connection reset without closing handshake" left
// nothing behind to diagnose. The upstream's status and headers identify the
// rejecting layer without logging an arbitrary response body that could reflect
// request credentials.
func TestWebSocketDialFailureIsLoggedWithUpstreamDetail(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Server", "cloudflare")
		w.Header().Set("Cf-Mitigated", "challenge")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<html>reflected Authorization: Bearer secret-token</html>")
	}))
	defer upstream.Close()
	var logs syncBuffer
	proxy := httptest.NewServer(Server{
		CodexUpstream: mustParseURL(t, upstream.URL+"/backend-api/codex"),
		Accounts:      []accounts.Account{{ID: "codex-account", AuthMode: accounts.AuthModeOAuth, Token: "oauth-token"}},
		Sessions:      newSessionStore(t),
		Scheduler:     selectacct.NewScheduler(nil),
		MaxBodyBytes:  1024,
		Logger:        slog.New(slog.NewTextHandler(&logs, nil)),
	}.Handler())
	defer proxy.Close()
	if _, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(proxy.URL, "http")+"/v1/realtime?intent=quicksilver", nil); err == nil {
		t.Fatal("the refused socket opened")
	}
	got := logs.String()
	for _, want := range []string{"websocket upstream dial failed", "status=403", "cf_mitigated=challenge", "upstream_server=cloudflare"} {
		if !strings.Contains(got, want) {
			t.Errorf("log missing %q, which is what identifies the rejecting layer.\nlogs:\n%s", want, got)
		}
	}
	if strings.Contains(got, "secret-token") {
		t.Errorf("log contains a credential reflected in the upstream body.\nlogs:\n%s", got)
	}
}

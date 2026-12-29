package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

// The log is the one place that says which account served a socket (grep 'proxy request', ops/OPERATING.md), and why a
// provider refused one: a pool that worked left no line at all, and a refused socket none either. The refusal's page may
// say the token back that it got, so the log has its status and what names the layer that refused, and not the page.
func TestTheLogNamesWhoServedASocketAndWhoRefusedOne(t *testing.T) {
	var refuses atomic.Bool
	upgrader := websocket.Upgrader{}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuses.Load() {
			w.Header().Set("Cf-Mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<html>you sent "+r.Header.Get("Authorization")+"</html>")
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("ok"))
		_, _, _ = conn.ReadMessage()
	}))
	defer provider.Close()
	var logs syncBuffer
	server := shutdownDrainTestServer(t, mustURL(t, provider.URL), NewLifecycle())
	server.Accounts[0].Token = "secret-token"
	server.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	daemon := newProxyTestServer(t, server.Handler())

	conn := dialShutdownDrainSocket(t, daemon.URL, "s")
	defer conn.Close()
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); !regexp.MustCompile(`"proxy request".*account=a@example\.com.*transport=websocket`).MatchString(got) {
		t.Errorf("no line names the account of the socket:\n%s", got)
	}

	refuses.Store(true)
	if _, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(daemon.URL, "http")+"/v1/responses", nil); err == nil {
		t.Fatal("the refused socket opened")
	}
	if got := logs.String(); !regexp.MustCompile(`403.*challenge`).MatchString(got) || strings.Contains(got, "secret-token") {
		t.Errorf("no line names who refused the socket, or one holds the token:\n%s", got)
	}
}

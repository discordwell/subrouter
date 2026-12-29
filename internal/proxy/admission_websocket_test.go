package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A Codex socket stays open between its turns for as long as the agent runs, so it holds none of the places that an account has for
// turns. Upstream's #589 gave it one, and past the limit the next chat hung until another agent ended. Here an account has one place,
// and a second socket opens beside a first that says nothing.
func TestIdleCodexWebSocketHoldsNoAdmissionSlot(t *testing.T) {
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			defer conn.Close()
			_, _, _ = conn.ReadMessage()
		}
	}))
	defer upstream.Close()
	server := codexEgressServer(t, mustParseURL(t, upstream.URL), nil, 1)
	server.admission = testAdmissionControl(1, 1)
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()
	for _, chat := range []string{"first", "second"} {
		dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
		conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(proxy.URL, "http")+"/backend-api/codex/responses", http.Header{"Session-Id": {chat}})
		if err != nil {
			t.Fatalf("the %s socket: %v", chat, err)
		}
		defer conn.Close()
	}
}

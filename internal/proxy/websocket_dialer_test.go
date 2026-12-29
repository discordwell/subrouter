package proxy

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/websocket"
)

// A provider that offers HTTP/2 too gives a socket over HTTP/1.1 alone, and one that says nothing must not hold a turn for good.
func TestOutboundWebSocketDialerNegotiatesHTTP11(t *testing.T) {
	upgrader := websocket.Upgrader{}
	provider := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			conn.Close()
		}
	}))
	provider.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	provider.StartTLS()
	defer provider.Close()
	dialer := *outboundWebSocketDialer()
	dialer.TLSClientConfig = dialer.TLSClientConfig.Clone()
	dialer.TLSClientConfig.InsecureSkipVerify = true
	conn, _, err := dialer.Dial("wss"+provider.URL[len("https"):], nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := conn.NetConn().(*tls.Conn).ConnectionState().NegotiatedProtocol; got != "http/1.1" || dialer.HandshakeTimeout <= 0 {
		t.Errorf("the socket speaks %q, and its provider has %v to answer", got, dialer.HandshakeTimeout)
	}
}

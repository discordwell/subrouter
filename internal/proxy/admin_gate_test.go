package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
)

// loopbackAdminRequest builds a request whose peer is the daemon host itself,
// which is how the operator-facing admin endpoints are reached in the
// deployments these tests model. httptest.NewRequest's default RemoteAddr
// (192.0.2.1) is a REMOTE peer; with upstream's tokenless fallback that peer is
// admin only while no admin or import token is configured, so tests exercising
// admin endpoint logic still say which peer they mean.
//
// It also names the loopback Host the sr CLI sends. Loopback trust requires
// one since PATCHES §29 (a page that DNS-rebinds its own name to 127.0.0.1
// arrives from a loopback peer too), and httptest.NewRequest's default Host,
// example.com, is exactly that foreign name.
func loopbackAdminRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:31415"
	return req
}

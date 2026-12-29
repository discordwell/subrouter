package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/discordwell/subrouter/internal/tailnet"
)

// loopbackAdminRequest is a command as sr sends it on the daemon's own machine: from it, and to its address, which a page that
// took the address for its own name does not name.
func loopbackAdminRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:31415"
	return req
}

// proxyGateRequest is a turn from another machine, so that only the token decides.
func proxyGateRequest(token string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.RemoteAddr = "100.64.0.9:54321"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

// stubTailnetAuth is a tailscaled that lets everybody in, or nobody.
type stubTailnetAuth struct {
	identity tailnet.Identity
	allow    bool
}

func (s *stubTailnetAuth) Authorize(context.Context, string) (tailnet.Identity, bool) {
	return s.identity, s.allow
}

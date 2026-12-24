package proxy

import (
	"net/http"
	"net/http/httptest"
)

// Splitting SUBROUTER_PROXY_TOKEN from SUBROUTER_ADMIN_TOKEN is what lets a
// spend-only credential exist -- someone who should use the pool but never
// enumerate its accounts, drain it, or import into it.
//
// It only works because admin is a SUPERSET of proxy. A peer daemon sends one
// bearer for both surfaces (it reads /_subrouter/usage-status, which is
// requireAdmin, and forwards through the proxy gate), so if the admin token did
// not open the proxy, splitting would break the peer in one direction or the
// other -- and the scheduler going blind to peer capacity is the silent half.

func proxyGateRequest(token string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.RemoteAddr = "100.64.0.9:54321" // NOT loopback: the exemption must not decide this
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

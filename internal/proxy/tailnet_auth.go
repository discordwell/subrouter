package proxy

import (
	"context"
	"net/http"

	"github.com/discordwell/subrouter/internal/tailnet"
)

// TailnetAuthorizer resolves the tailnet principal behind a request. It is an
// interface so the proxy never depends on how identity is obtained, and so
// tests can assert the authorization rule without a running tailscaled.
type TailnetAuthorizer interface {
	Authorize(ctx context.Context, remoteAddr string) (tailnet.Identity, bool)
}

// authorizeTailnet reports the tailnet identity behind a request when the mode
// is enabled and the peer is allowed. A peer that is not on the tailnet, or is
// outside the configured allowlist, falls through to the token rules rather
// than being rejected here: enabling tailnet auth adds a way in, it does not
// remove the existing ones.
//
// An Authorizer with neither users nor tags would accept every peer the tailnet
// can route to, making each one an admin. Startup refuses that configuration;
// this refuses it again at the gate, so a construction path that skips the
// startup check fails closed instead of open.
func (s Server) authorizeTailnet(r *http.Request) (tailnet.Identity, bool) {
	if s.TailnetAuth == nil || r == nil || s.placeOfCaller(r) == perhapsRelayed { // a relay's identity says nothing of whom it brings
		return tailnet.Identity{}, false
	}
	if authorizer, ok := s.TailnetAuth.(*tailnet.Authorizer); ok &&
		(authorizer == nil || (len(authorizer.Users) == 0 && len(authorizer.Tags) == 0)) {
		return tailnet.Identity{}, false
	}
	return s.TailnetAuth.Authorize(r.Context(), r.RemoteAddr)
}

// AuthMode describes how this server authenticates non-loopback callers, for
// health output and startup logging.
func (s Server) AuthMode(r *http.Request) string {
	switch {
	case s.tenantAccountImportAuthorized:
		return "tenant"
	case s.TailnetAuth != nil:
		return "tailnet"
	case !s.administrationIsOpen(r):
		return "token"
	default:
		return "open"
	}
}

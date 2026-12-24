package proxy

import (
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// Where a caller stands. A token that is not configured must never read as "everybody": the shared tokens left the settings
// on 2026-12-23, and an empty one used to open the pool, or administration, to whoever reached the port. So whatever is
// granted without a token is granted to a place, and the place comes from the connection alone, never from a header.
//
//	place                          turns                        administration
//	this machine                   no token, unless one is set  yes, with the browser's Host and origin checked
//	the private address, from      a token                      an administrator's token; without one ever made, anybody
//	  another machine                                           (owner decision 8, 2026-09-24)
//	the public address, over the   a peer's or a client's token a named administrator's token
//	  tailnet
//	the public address, from the   a peer's or a client's token a named administrator's token, with public_admin
//	  internet
//
// testdata/callers.txt holds the whole table, by set of tokens, place and credential.

// here reports a caller on this machine: loopback, which the Claude socket's connections report too, or one of the daemon's
// own Unix sockets, on the private address. At the public address a relay on the machine looks the same, so nobody is here.
func (s Server) here(r *http.Request) bool {
	return !s.publicSurface && fromThisMachine(r)
}

// fromThisMachine is the address test alone. A Unix socket has no address.
func fromThisMachine(r *http.Request) bool {
	return r.RemoteAddr == "" || r.RemoteAddr == "@" || strings.HasPrefix(r.RemoteAddr, "/") || isLoopbackRemote(r.RemoteAddr)
}

// overTailnet reports a caller who came over Tailscale: both ends of the connection carry a Tailscale address, and this
// machine's Tailscale is up. The caller's address alone proves nothing, since 100.64.0.0/10 is any carrier's NAT space.
// While Tailscale is up it answers such an address through its own interface only. And a connection from this machine to its own
// Tailscale address has that address at both ends: that is a relay here, a tunnel or a web server, and says nothing of its caller.
func overTailnet(r *http.Request) bool {
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if local == nil || !thisHost.onTailnet() {
		return false
	}
	from, to := tailscaleAddress(r.RemoteAddr), tailscaleAddress(local.String())
	return from.IsValid() && to.IsValid() && from != to
}

// tailscaleAddress is the IP of a host and port that Tailscale gives out, else no address.
func tailscaleAddress(address string) netip.Addr {
	at, err := netip.ParseAddrPort(address)
	if ip := at.Addr().Unmap(); err == nil && (tailscaleIPv4.Contains(ip) || tailscaleIPv6.Contains(ip)) {
		return ip.WithZone("")
	}
	return netip.Addr{}
}

// needsNoToken reports a caller whose turns are served without one.
func (s Server) needsNoToken(r *http.Request) bool {
	switch {
	case s.publicSurface || strings.TrimSpace(s.LocalProxyToken) != "":
		return false
	case s.AllowUnauthenticatedProxy || s.tenantControlAuthorized:
		return true
	}
	if _, leased, err := s.resolveSessionLease(r); leased && err == nil {
		return true // the lease that an administrator gave a sandbox is its token
	}
	if !s.here(r) || s.MachineTokens == nil {
		return s.here(r)
	}
	asked, _ := s.MachineTokens()
	return !asked
}

// showsMachineToken reports whether a caller on this machine shows a token of the machine's own.
func (s Server) showsMachineToken(r *http.Request, bearer string) bool {
	if !s.here(r) || s.MachineTokens == nil {
		return false
	}
	_, good := s.MachineTokens()
	return slices.ContainsFunc(good, func(token string) bool { return bearerMatches(bearer, token) })
}

// administrationIsOpen reports a daemon that takes any caller of its private address as its administrator: one that never
// had an administrator's token, shared or named (owner decision 8, 2026-09-24). A revoked or expired one counts as had.
func (s Server) administrationIsOpen() bool {
	return strings.TrimSpace(s.AdminToken) == "" && strings.TrimSpace(s.AccountImportToken) == "" && !s.AccessTokens.EverHadAdmin()
}

// takesNamedAdmin reports whether a named administrator's token is a credential where r came in. public_admin decides about
// callers from the internet alone: over the tailnet the public port takes what the private address takes.
func (s Server) takesNamedAdmin(r *http.Request) bool {
	return !s.publicSurface || s.PublicAdmin || overTailnet(r)
}

// adminOverTailnet serves an admin route of the public address while public_admin is off: to a named administrator who came
// over the tailnet, and to everybody else as if the route were not there.
func (s Server) adminOverTailnet(admin http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.namedAdminToken(r); !ok {
			http.NotFound(w, r)
			return
		}
		admin.ServeHTTP(w, r)
	})
}

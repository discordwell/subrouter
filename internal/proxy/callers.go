package proxy

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
)

// Where a caller stands. A token that is not configured must never read as "everybody": the shared tokens left the settings
// on 2026-12-23, and an empty one used to open the pool, or administration, to whoever reached the port. So whatever is
// granted without a token is granted to a place, and the place comes from the connection. A header can only take it away.
//
//	place                          turns                        administration
//	this machine                   no token, unless one is set  yes, with the browser's Host and origin checked
//	  a web page on it             a token                      no
//	this machine, but maybe a      a token                      an administrator's token
//	  relay (mayBeRelayed)
//	the private address, from      a token                      an administrator's token; without one ever made, anybody
//	  another machine                                           (owner decision 8, 2026-09-24)
//	the public address, over the   a peer's or a client's token a named administrator's token
//	  tailnet
//	the public address, from the   a peer's or a client's token a named administrator's token, with public_admin
//	  internet
//
// testdata/callers.txt holds the whole table, by set of tokens, place and credential.

// place is where a caller stands.
type place int

const (
	elsewhere      place = iota // another machine, at the private address
	hereOverTCP                 // loopback, which the Claude socket's connections report too
	hereOnSocket                // any other Unix socket of the daemon: its turns are taken, and no command
	atControlSock               // root, or the daemon's own user
	atPublic                    // the public address, wherever from: a relay on this machine looks like the machine itself
	perhapsRelayed              // the private address, by what may be a relay for anybody (mayBeRelayed)
)

func (s Server) placeOfCaller(r *http.Request) place {
	switch {
	case s.publicSurface:
		return atPublic
	case s.control:
		return atControlSock
	case mayBeRelayed(r):
		return perhapsRelayed
	case isLoopbackRemote(r.RemoteAddr):
		return hereOverTCP
	case fromThisMachine(r):
		return hereOnSocket
	}
	return elsewhere
}

// requestCaller is who sent a request: their name, their role, where they stand, and what their credential is here.
type requestCaller struct {
	// label is an access token's name, or else one of the fixed words below, which no token can have for its name
	// (accesstoken.ValidateName).
	label string
	// role is that of a named token that is good, whether or not it is taken at that place.
	role  accesstoken.Role
	place place
	by    sharedToken
	// admin: the credential is an administrator's, at a place that takes one.
	admin bool
	// named is what the store of access tokens says of the credential, for the log of a refusal.
	named accesstoken.Result
}

const (
	callerStaticProxy = "static:proxy"
	callerStaticAdmin = "static:admin"
	callerThisMachine = "static:machine"
	callerOpen        = "open"
)

// sharedToken is which of the tokens without a name a credential is, on a server of tenants. The same secret may be several.
type sharedToken uint8

const (
	proxyToken sharedToken = 1 << iota
	adminToken
	importToken
)

// who says who shows the credential shown with r. Every gate asks it, and then says itself what that caller may do. A request can
// carry two credentials, one for its turn and one for a command (pageCaller), so the gate says which it goes by. who asks nobody
// else: a question to tailscaled or to another box is put by the gate that nothing else satisfies.
func (s Server) who(r *http.Request, shown string) requestCaller {
	c := requestCaller{label: callerOpen, place: s.placeOfCaller(r)}
	if shown == "" {
		return c
	}
	if bearerMatches(shown, strings.TrimSpace(s.AccountImportToken)) {
		c.by |= importToken
	}
	if bearerMatches(shown, strings.TrimSpace(s.AdminToken)) {
		c.by, c.label, c.admin = c.by|adminToken, callerStaticAdmin, true
	}
	if bearerMatches(shown, strings.TrimSpace(s.LocalProxyToken)) {
		c.by, c.label = c.by|proxyToken, callerStaticProxy
	}
	if c.by != 0 {
		return c
	}
	return s.withName(r, c, s.namedToken(shown))
}

// withName is c by what the store says of the token. The public address takes an administrator's over the tailnet, as the private
// one does, and from the internet with public_admin (PATCHES §43.1). A secret that several have was never taken there.
func (s Server) withName(r *http.Request, c requestCaller, named accesstoken.Result) requestCaller {
	if c.named = named; named.Verdict == accesstoken.VerdictValid {
		c.label, c.role = named.Token.Name, named.Token.Role
		c.admin = c.role == accesstoken.RoleAdmin && (c.place != atPublic || !named.Token.IsShared() && (s.PublicAdmin || overTailnet(r)))
	}
	return c
}

// pageCaller is who asks for a page or gives a command.
func (s Server) pageCaller(r *http.Request) requestCaller {
	return s.who(r, presentedCredential(r, adminTokenHeader))
}

// here reports a caller on this machine: loopback, which the Claude socket's connections report too, or one of the daemon's
// own Unix sockets, on the private address. At the public address a relay on the machine looks the same, so nobody is here.
func (s Server) here(r *http.Request) bool {
	at := s.placeOfCaller(r)
	return at == hereOverTCP || at == hereOnSocket
}

// loopbackPeer reports a caller who may give the commands that are for this machine alone.
func (s Server) loopbackPeer(r *http.Request) bool {
	at := s.placeOfCaller(r)
	return at == hereOverTCP || at == atControlSock
}

// mayBeRelayed reports a request that a web server or a tunnel may have brought from anybody: one that names another machine as
// the one it is for, and, on a machine that serves tenants, each connection that this machine makes to itself. A relay that
// says nothing looks like any program here, and tenants need a relay, for TLS. The Claude socket is a file of this user's own.
func mayBeRelayed(r *http.Request) bool {
	if claudeSocketRequest(r) {
		return false
	}
	return forAnotherMachine(r.Header) || servesTenants(r) && (isLoopbackRemote(r.RemoteAddr) || fromOwnAddress(r))
}

// forAnotherMachine reads what relays write down about whom they ask for.
func forAnotherMachine(header http.Header) bool {
	for _, name := range []string{"X-Forwarded-For", "X-Real-Ip"} {
		for _, from := range strings.Split(strings.Join(header.Values(name), ","), ",") {
			if from = strings.TrimSpace(from); from != "" && !isLoopbackRemote(from) {
				return true
			}
		}
	}
	return header.Get("Forwarded") != ""
}

// fromOwnAddress reports a connection from one of this machine's addresses to the same one.
func fromOwnAddress(r *http.Request) bool {
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if local == nil {
		return false
	}
	from, err := netip.ParseAddrPort(r.RemoteAddr)
	to, errTo := netip.ParseAddrPort(local.String())
	return err == nil && errTo == nil && from.Addr().Unmap() == to.Addr().Unmap()
}

type servesTenantsKey struct{}

// amongTenants marks a request to a machine that serves tenants (MultiTenant.Handler).
func amongTenants(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), servesTenantsKey{}, true))
}

func servesTenants(r *http.Request) bool {
	yes, _ := r.Context().Value(servesTenantsKey{}).(bool)
	return yes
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
	if ip := at.Addr().Unmap().WithZone(""); err == nil && config.TailscaleAddress(ip.String()) {
		return ip
	}
	return netip.Addr{}
}

// hostTailnet is whether a machine is on Tailscale. Each write of a turn asks, so the interfaces are looked at once a second.
type hostTailnet struct {
	interfaces func() ([]net.Addr, error)
	mu         sync.Mutex
	looked     time.Time
	on         bool
}

var thisHost = &hostTailnet{interfaces: net.InterfaceAddrs}

// onTailnet reports an address in fd7a:115c:a1e0::/48, which Tailscale alone gives out: 100.64.0.0/10 is that of other VPNs and
// of mobile networks too. A look that fails changes nothing, or it would cut the turns that run.
func (h *hostTailnet) onTailnet() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.looked.IsZero() || time.Since(h.looked) >= time.Second {
		if addresses, err := h.interfaces(); err == nil {
			h.on = slices.ContainsFunc(addresses, func(a net.Addr) bool {
				at, _ := a.(*net.IPNet)
				return at != nil && at.IP.To4() == nil && config.TailscaleAddress(at.IP.String())
			})
		}
		h.looked = time.Now()
	}
	return h.on
}

// needsNoToken reports a caller whose turns are served without one.
func (s Server) needsNoToken(r *http.Request) bool {
	switch {
	case s.publicSurface || strings.TrimSpace(s.LocalProxyToken) != "":
		return false
	case s.tenantControlAuthorized:
		return true
	}
	if _, leased, err := s.resolveSessionLease(r); leased && err == nil && !strings.HasPrefix(r.URL.Path, "/bedrock/") && !strings.HasPrefix(r.URL.Path, "/_subrouter/") {
		return true // the lease that an administrator gave a sandbox is its token, for turns on the account of the lease and nothing else
	}
	switch {
	case s.mayBeAWebPage(r):
		return false
	case s.AllowUnauthenticatedProxy:
		return true
	case !s.here(r) || s.MachineTokens == nil:
		return s.here(r)
	}
	asked, _ := s.MachineTokens()
	return !asked
}

// mayBeAWebPage reports a turn that a page in a browser may have sent, by what commands ask (adminRequestRejection): the browser's
// marks, and over loopback the Host. No browser opens the Claude socket.
func (s Server) mayBeAWebPage(r *http.Request) bool {
	return !adminBrowserSignalsAllowed(r) ||
		isLoopbackRemote(r.RemoteAddr) && !claudeSocketRequest(r) && !s.loopbackAdminHostAllowed(r.Host) && !hostOfNoPage(r)
}

// hostOfNoPage reports a Host that no page's author can own: an address, a name of this machine, one that a container has for it
// (host.docker.internal), or a provider's, which a local proxy or a bridged socket passes on. Whoever runs a network can answer for
// some of these, so none counts beside an Origin, and a browser puts one on every POST.
func hostOfNoPage(r *http.Request) bool {
	name := normalizedHostname(r.Host)
	if r.Header.Get("Origin") != "" {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil || strings.HasSuffix(name, ".localhost") || strings.HasSuffix(name, ".internal") ||
		slices.Contains([]string{"api.anthropic.com", "api.openai.com", "chatgpt.com"}, name) {
		return true
	}
	self, _ := os.Hostname()
	self = normalizedHostname(self)
	own, _, _ := strings.Cut(self, ".")
	label, domain, _ := strings.Cut(name, ".")
	return name == self || label == own && (domain == "" || domain == "local" || strings.HasSuffix(domain, ".ts.net"))
}

// refuseTurn answers a caller that has to show a token. A web page and, among tenants, a program on this machine get a 403 that says
// so, since Claude Code takes a 401 for the end of its own login. The public address tells nobody more than 401, and whoever shows
// a token that is no good hears that too: another machine's front goes on to the next box for that alone (relay.Refusal).
func (s Server) refuseTurn(w http.ResponseWriter, r *http.Request) {
	method := r.Header.Get("Access-Control-Request-Method")
	switch {
	case s.publicSurface, strings.HasPrefix(bearerToken(r.Header.Get("Authorization")), accesstoken.Prefix):
	case r.Method == http.MethodOptions && method != "":
		// A browser asks this before a page's request, and shows the page's token only with that.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", method)
		w.Header().Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
		w.WriteHeader(http.StatusNoContent)
		return
	case s.mayBeAWebPage(r):
		http.Error(w, "subrouter serves a web page, or a request for a host name that is not this machine's, only with a token: "+
			"make one with \"subrouter token mint <name> --role membership\" and send it as \"Authorization: Bearer <token>\"", http.StatusForbidden)
		return
	case servesTenants(r) && fromThisMachine(r) && !forAnotherMachine(r.Header):
		http.Error(w, "this subrouter serves tenants, so without a tenant's key it asks programs on its own machine for a token too: "+
			"give them one with \"sr config set token --from <file>\", and start them again", http.StatusForbidden)
		return
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

// showsMachineToken reports whether a caller on this machine shows a token of the machine's own, that of config.json. It opens
// turns and nothing else, so proxyCaller alone asks. It may be a named token too, and for a command that name counts. Among tenants
// it is what tells a program here from a relay.
func (s Server) showsMachineToken(r *http.Request, bearer string) bool {
	if s.publicSurface || !fromThisMachine(r) || s.MachineTokens == nil {
		return false
	}
	_, good := s.MachineTokens()
	return slices.ContainsFunc(good, func(token string) bool { return bearerMatches(bearer, token) })
}

// administrationIsOpen reports a daemon that takes any caller of its private address as its administrator: one that never
// had an administrator's token, shared or named (owner decision 8, 2026-09-24). A revoked or expired one counts as had.
// It is never open to what a relay brings, nor on a machine that serves tenants.
func (s Server) administrationIsOpen(r *http.Request) bool {
	return s.placeOfCaller(r) != perhapsRelayed && !servesTenants(r) && strings.TrimSpace(s.AdminToken) == "" && strings.TrimSpace(s.AccountImportToken) == "" && !s.AccessTokens.EverHadAdmin()
}

// adminOverTailnet serves an admin route of the public address while public_admin is off: to a named administrator who came
// over the tailnet, and to everybody else as if the route were not there.
func (s Server) adminOverTailnet(admin http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.pageCaller(r).admin {
			http.NotFound(w, r)
			return
		}
		admin.ServeHTTP(w, r)
	})
}

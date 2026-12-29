package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/proxy"
)

// bindAddrRequiresAdminToken reports whether listening on addr exposes the
// daemon beyond loopback. serve's proxy-token gate and install-daemon's
// admin-token gate read it; serve itself no longer refuses a tokenless admin
// surface (owner decision 8). An unparseable addr never binds, so it is left for net.Listen
// to report; an empty host (":31415") binds every interface; a hostname that
// is not "localhost" (e.g. tailnet MagicDNS) is treated as non-loopback
// because its resolution cannot be trusted at validation time.
func bindAddrRequiresAdminToken(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	if host == "" {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return true
	}
	return !ip.IsLoopback()
}

func validatePublicSubrouterURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("--public-url or SUBROUTER_PUBLIC_URL must be an origin such as https://sr.example.com")
	}
	host := strings.ToLower(parsed.Hostname())
	ip := net.ParseIP(host)
	loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	if parsed.Scheme != "https" &&
		!(parsed.Scheme == "http" && loopback) {
		return errors.New("--public-url or SUBROUTER_PUBLIC_URL must use HTTPS, except on loopback")
	}
	return nil
}

func normalizePublicSubrouterURL(raw string) (string, error) {
	normalized := strings.TrimSpace(raw)
	if err := validatePublicSubrouterURL(normalized); err != nil {
		return "", err
	}
	return strings.TrimSuffix(normalized, "/"), nil
}

// inheritedListenerNeedsToken reports whether an INHERITED listener is wide
// enough that serving the admin surface on it without a token is a mistake.
//
// A unix socket is genuinely local -- filesystem permissions are the gate -- so
// it needs nothing. Anything else is judged by its address, and an address that
// cannot be classified is treated as public: an unclassifiable listener is
// exactly the case the old guard failed open on.
func inheritedListenerNeedsToken(addr net.Addr) bool {
	if addr == nil {
		return true
	}
	if addr.Network() == "unix" || addr.Network() == "unixpacket" {
		return false
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return true
	}
	if ip.IsUnspecified() {
		return true
	}
	return !ip.IsLoopback()
}

// publicListenerRefusal is the public listener's own startup guard, extracted so
// it can be tested WITHOUT starting a daemon.
//
// That matters more than it looks: a test that drives serve() to check a refusal
// will, if the refusal ever regresses, proceed to start a real daemon and block
// until the harness timeout. Measured at 600s for exactly this check. A guard
// whose regression costs ten minutes of CI instead of a millisecond is a guard
// people learn to skip.
func publicListenerRefusal(publicAddr string, anyToken bool) error {
	if strings.TrimSpace(publicAddr) == "" {
		return nil
	}
	// The gate is closed there to a caller with no token, so without any token
	// nobody could use this address. The shared admin token is no substitute:
	// it is never valid there.
	if !anyToken {
		return fmt.Errorf(
			"refusing public_listen %s: no token is good here, so nobody could use it. Mint one for each caller (subrouter token mint)",
			publicAddr,
		)
	}
	return nil
}

// anyToken reports whether another machine can hold a token for turns here: the shared proxy token, or a row in the token
// file. An expired and a revoked row count. The daemon then starts, closed to whoever shows no token that is good, and does
// not end up in a restart loop on the day when the last one runs out.
func (w *worker) anyToken() bool {
	if strings.TrimSpace(w.localProxyToken) != "" {
		return true
	}
	counts, err := accesstoken.NewChecker(accesstoken.PathIn(filepath.Dir(*w.sessionPath)), nil).Summary()
	return err != nil || counts.Active+counts.Revoked+counts.Expired+counts.Unusable > 0
}

// readMachineSharing reads how many machines may share an account, and checks the public rate limit.
func (w *worker) readMachineSharing() error {
	// Validate the mode rather than coercing it: an unrecognised value would
	// otherwise land in a state that is neither off nor enforcing, so a typo in
	// --sharing-policy would quietly disable enforcement the operator asked for.
	sharingMode := proxy.MachinePolicyMode(strings.TrimSpace(*w.sharingPolicy))
	switch sharingMode {
	case proxy.MachinePolicyOff, proxy.MachinePolicyObserve, proxy.MachinePolicyEnforce:
	default:
		return fmt.Errorf("invalid --sharing-policy %q: want off, observe, or enforce", *w.sharingPolicy)
	}
	// Same trap, and it bites harder here: newRateLimiter normalizes anything it
	// does not recognise to OBSERVE, so `--public-rate-limit=enfroce` would leave
	// an internet-facing listener refusing nothing, with no error and a config
	// that reads as though it asked for enforcement.
	switch proxy.RateLimitMode(strings.TrimSpace(*w.publicRateLimit)) {
	case proxy.RateLimitOff, proxy.RateLimitObserve, proxy.RateLimitEnforce:
	default:
		return fmt.Errorf("invalid --public-rate-limit %q: want off, observe, or enforce", *w.publicRateLimit)
	}
	if sharingMode == proxy.MachinePolicyEnforce && !*w.multiTenant {
		slog.Warn("--sharing-policy enforce does nothing on a server without --multi-tenant", "do", "add --multi-tenant to the start of the daemon, if it lends logins to teams")
	}
	w.machinePolicy = proxy.NewMachinePolicy(filepath.Dir(*w.sessionPath), sharingMode, *w.multiTenant)
	return nil
}

// inheritedListenerGuard judges the address that is really served.
func (w *worker) inheritedListenerGuard() listenerGuard {
	// The same refusal the --addr proxy-token guard makes, applied to the
	// address actually being served. Under socket activation or the supervisor,
	// this is the only place the two can be compared. There is no admin-token
	// branch, for the reason the --addr guard has none (owner decision 8).
	anyToken := w.anyToken()
	return func(addr net.Addr) error {
		if !inheritedListenerNeedsToken(addr) {
			return nil
		}
		if !*w.allowUnauthenticatedProxy && !anyToken {
			return fmt.Errorf(
				"refusing to serve %s (inherited listener): no token is good here, so no other machine could use it. Mint one for each caller (subrouter token mint), serve a loopback address, or pass --allow-unauthenticated-proxy",
				addr)
		}
		return nil
	}
}

// orOnlyHere is a guard for an address that the service opened. A daemon that ends over it is started again for ever, and then
// nobody is served, so it serves this machine there and nobody else.
func (w *worker) orOnlyHere(guard listenerGuard) listenerGuard {
	return func(addr net.Addr) error {
		if err := guard(addr); err != nil {
			w.serveOnlyHere(err)
		}
		return nil
	}
}

// serveOnlyHere has the private address refuse other machines for as long as this worker runs.
func (w *worker) serveOnlyHere(why error) {
	w.onlyHere.Store(true)
	slog.Error("other machines are refused, and only this one is served", "do", "subrouter token mint <name> --role admin, then restart the daemon", "error", why)
}

// refusingOthers stands before the private address, where serveOnlyHere decides before the first request.
func (w *worker) refusingOthers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); w.onlyHere.Load() && err == nil && !isLoopbackServerHost(host) { // a Unix socket has none
			http.Error(rw, "this subrouter serves its own machine alone: no other has a token here", http.StatusForbidden)
			return
		}
		next.ServeHTTP(rw, r)
	})
}

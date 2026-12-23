package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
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

// tailnetAllowlistRefusal refuses --tailscale-auth with nobody named. Upstream
// reads an empty allowlist as "every tailnet peer", and an admitted peer gets
// the full admin surface (accounts, transcripts, account import, drain) --
// on our tailnet that is every device the ACLs admit plus anyone a node is
// shared with. Naming the people or tags is the only form this daemon accepts.
func tailnetAllowlistRefusal(users, tags []string) error {
	if len(users) == 0 && len(tags) == 0 {
		return errors.New("refusing --tailscale-auth with an empty allowlist: every tailnet peer would get the admin endpoints. Name who may connect with --tailscale-auth-users and/or --tailscale-auth-tags")
	}
	return nil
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
			"refusing --public-addr %s without a proxy token: nobody could use the pool there. Mint a token for each caller with `subrouter token mint`, or set SUBROUTER_PROXY_TOKEN (the admin token is not accepted here, and is never valid on the public listener)",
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
	// Bindings live beside the session store; an unparseable file starts empty
	// and permissive rather than refusing traffic.
	//
	// Gated on multi-tenant, because that is the only mode where a credential
	// leaves this daemon. A forwarding daemon calls the provider itself, so
	// every client shares one egress IP and per-client machine identity is
	// invisible upstream -- see NewMachinePolicy for what that cost.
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
				"refusing to serve %s (inherited listener) without a proxy token: every host that can reach it would be a stranger. Mint a token for each with `subrouter token mint`, set SUBROUTER_PROXY_TOKEN, serve a loopback address, or pass --allow-unauthenticated-proxy",
				addr)
		}
		return nil
	}
}

// warnWithoutImportToken says once that nobody can send this server an account.
func (w *worker) warnWithoutImportToken() {
	// A server with no import credential rejects every `sr add`, and no other
	// signal reports it: ordinary admin reads stay open, health stays green, and
	// the accounts already on disk keep serving traffic. Say it once at startup
	// so the gap is visible when it appears rather than when someone next needs
	// to onboard an account.
	if !*w.multiTenant && w.server.AccountImportState() == proxy.AccountImportDisabled {
		slog.Warn(
			"account import is disabled: no admin or account-import credential is configured, so this server rejects every sr add",
			// Not `sr server install`: it rewrites the unit or plist that this
			// fork's deploy scripts write, and those scripts set the token files.
			"fix", "set SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE and SUBROUTER_ADMIN_TOKEN_FILE",
		)
	}
}

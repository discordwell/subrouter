package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"strings"
	"sync"
)

// claudeUnixSocketEnv is Claude Code's Unix-socket transport selector, the
// half of the first-party recipe (PATCHES §30) that must live only in a
// launch's process environment.
const claudeUnixSocketEnv = "ANTHROPIC_UNIX_SOCKET"

// claudeSettingsUnixSocket is the socket a Claude Code settings env names, or
// "". An empty value is Claude Code's "unset" (measured, §30), so it names
// none. The doctor, the setup detector and the settings writer all ask this,
// so they cannot disagree about which files hold the key.
func claudeSettingsUnixSocket(env map[string]any) string {
	value, _ := env[claudeUnixSocketEnv].(string)
	return strings.TrimSpace(value)
}

// claudeSettingsTransportProbeKey makes the server transport policy judge a
// settings.json base URL. The policy judges only URLs that carry a credential,
// and every request Claude Code sends there carries one (ANTHROPIC_AUTH_TOKEN,
// or the account's own login) along with the conversation; the same reasoning
// forces it on profileless traffic (claudeProxyLaunch).
const claudeSettingsTransportProbeKey = "protected-claude-settings"

// claudeBaseURLTransport is the doctor's verdict on a settings.json
// ANTHROPIC_BASE_URL. shown is the URL as Claude Code reads it, redacted;
// hostPort is where a plain-http URL sends the conversation ("" when no host
// could be read); why says what was or could not be verified; and cleartextNow
// marks an unverified address that a launch made now could reach off the
// tailnet, in cleartext.
type claudeBaseURLTransport struct {
	status       string // "ok", "warn" or "fail"
	shown        string
	hostPort     string
	why          string
	cleartextNow bool
}

// claudeRecipeHost is the first-party recipe's host. Plain http to it fails
// before DNS or Tailscale is asked: whatever this machine resolves it to, it is
// never the pool, and no answer about a tailnet can make it one.
const claudeRecipeHost = "api.anthropic.com"

// errClaudeBaseURLResolvesToLoopback stops the policy from pinning, or dialing,
// a name that resolves to loopback (see judgeClaudeBaseURLTransport).
var errClaudeBaseURLResolvesToLoopback = errors.New("the name resolves to loopback")

// judgeClaudeBaseURLTransport applies to a Claude Code base URL the transport
// rule every proxy URL answers to per launch (sr_server_transport.go):
// HTTPS, loopback HTTP, or plain HTTP to a Tailscale node that `tailscale status
// --json` shows online. PATCHES §36.3 failed plain http to any non-loopback
// host, tailnet included; the owner ruled that too strict (§36.4). sr's own
// settings writer is stricter still: it never persists a plaintext tailnet URL
// (writeClaudeProxyEnvForServerWithResolvers), because a plain `claude` launch
// does not check it again, so an ok here holds only as of this run.
//
// The URL is read the way Claude Code's WHATWG parser reads it
// (claudeCodeBaseURL): http:host, http:/host, http:\\host and a bad path escape
// all reach host over plain HTTP there, where Go's parser finds no host.
//
// Plain http to the recipe's host, http://api.anthropic.com, always fails, and
// asks no one: in settings.json, where Claude Code honours the base URL but not
// the socket, the conversation went to api.anthropic.com:80 in cleartext and
// never reached the pool (measured 2026-09-28, §30). A loopback address or
// localhost, and the local daemon's own URL whatever SUBROUTER_LOCAL_BASE_URL
// makes it (setup writes that one), pass without asking DNS or Tailscale. A
// name that merely resolves to loopback fails, as it did under §36.3: the
// policy pins the address it resolved, but settings.json cannot pin, and
// Claude Code resolves the name again on every request.
//
// A tailnet address or MagicDNS name that cannot be verified right now warns
// rather than fails, and says why: Tailscale stopped or its CLI missing, a
// MagicDNS name that does not resolve while Tailscale cannot be checked, or a
// node Tailscale lists but shows offline. An address warns although it can
// leak: with Tailscale stopped, 100.64/10 is routed like any other address, in
// cleartext, and the line says so. Any other name that cannot be verified
// fails, since the policy can verify a name only as a node's MagicDNS name. A
// 100.64/10 address that no node of this tailnet owns fails while Tailscale
// answers: that range is also carrier-grade NAT space.
func judgeClaudeBaseURLTransport(ctx context.Context, base, localRoot string, lookup serverIPLookup, load tailscaleStatusLoader) claudeBaseURLTransport {
	judged, reread := claudeCodeBaseURL(base)
	scheme, _, hasScheme := strings.Cut(judged, ":")
	if !hasScheme || !strings.EqualFold(scheme, "http") {
		return claudeBaseURLTransport{status: "ok"}
	}
	verdict := claudeBaseURLTransport{shown: redactedServerURL(judged)}
	parsed, err := url.Parse(judged)
	if err != nil || parsed.Hostname() == "" {
		// The value itself is not printed: with no host read, redaction cannot
		// be trusted to find a password in it, and a url.Error quotes it whole.
		verdict.status, verdict.why = "fail", "it has no host"
		var parseErr *url.Error
		if errors.As(err, &parseErr) {
			verdict.why = parseErr.Err.Error()
		}
		return verdict
	}
	if reread {
		verdict.shown += " (as Claude Code's URL parser reads it)"
	}
	host := parsed.Hostname()
	if isLoopbackServerHost(host) || claudeBaseURLAddresses(judged, localRoot) {
		return claudeBaseURLTransport{status: "ok"}
	}
	verdict.hostPort = net.JoinHostPort(host, urlPort(judged))
	if strings.EqualFold(strings.TrimSuffix(host, "."), claudeRecipeHost) {
		verdict.status, verdict.why = "fail", "the first-party recipe's base URL, outside the pool"
		return verdict
	}

	// Keep what the policy was told, so the diagnosis below reads the same
	// answers instead of asking DNS and Tailscale a second time.
	var resolved []net.IPAddr
	var resolveErr error
	recordingLookup := func(ctx context.Context, name string) ([]net.IPAddr, error) {
		if lookup == nil {
			resolveErr = errors.New("no resolver")
			return nil, resolveErr
		}
		resolved, resolveErr = lookup(ctx, name)
		if resolveErr == nil && len(resolved) == 0 {
			resolveErr = errors.New("no addresses")
		}
		if resolveErr == nil && allLoopbackAddresses(resolved) {
			return nil, errClaudeBaseURLResolvesToLoopback
		}
		return resolved, resolveErr
	}
	load = onceTailscaleStatus(load)
	probe := srServerConfig{URL: judged, TenantKey: claudeSettingsTransportProbeKey}
	_, err = secureTenantServerURLWithResolvers(ctx, judged, probe, recordingLookup, load)

	ipLiteral := net.ParseIP(host) != nil
	magicDNS := tailscaleMagicDNSHost(host)
	var unverified tailscaleUnverifiedError
	switch {
	case parsed.User != nil:
		verdict.status, verdict.why = "fail", "a URL carrying a user name or password, which sr's transport rule refuses"
	case parsed.Fragment != "":
		verdict.status, verdict.why = "fail", "a URL with a #fragment, which sr's transport rule refuses"
	case resolveErr == nil && allLoopbackAddresses(resolved):
		verdict.status, verdict.why = "fail", fmt.Sprintf("a name that resolves to loopback here (%s), but only by what this machine answers now: "+
			"Claude Code resolves it again on every request, and sr passes a loopback address or localhost, not a name", joinIPAddrs(resolved))
	case err == nil:
		verdict.status, verdict.why = "ok", fmt.Sprintf("a Tailscale node verified online (tailscale status). That holds as of this run: "+
			"plain claude does not check again, so sr's own writer keeps settings.json on loopback and verifies the node on each '%s claude run'", programBase())
	case errors.As(err, &unverified):
		if !ipLiteral && !magicDNS {
			verdict.status, verdict.why = "fail", fmt.Sprintf("a name that resolves into Tailscale's range (%s) but is not a MagicDNS name (*.ts.net): "+
				"sr verifies a tailnet host only by its node's MagicDNS name or its address, so Tailscale could not pass it even when up; here %s",
				joinIPAddrs(resolved), tailscaleUnverifiedReason(unverified))
			break
		}
		verdict.status, verdict.why, verdict.cleartextNow = "warn", tailscaleUnverifiedReason(unverified), true
	case resolveErr != nil && magicDNS:
		if _, _, statusErr := loadOnlineTailscaleStatus(ctx, load); errors.As(statusErr, &unverified) {
			verdict.status, verdict.why = "warn", fmt.Sprintf("the MagicDNS name does not resolve (%v), and %s", resolveErr, tailscaleUnverifiedReason(unverified))
			break
		}
		verdict.status, verdict.why = "fail", fmt.Sprintf("a MagicDNS name that does not resolve while Tailscale is up here (%v): "+
			"no node of this tailnet has that name, or MagicDNS is off on this machine", resolveErr)
	case errors.Is(err, errPlaintextDestinationNotTailscaleNode):
		if tailscaleNodeListedOffline(ctx, parsed, resolved, load) {
			verdict.status, verdict.why = "warn", "Tailscale lists that node, but it is offline"
			break
		}
		if node, ok := tailscaleNodeOwningAddresses(ctx, resolved, load); ok && !ipLiteral {
			name := strings.TrimSuffix(strings.TrimSpace(node.DNSName), ".")
			verdict.status, verdict.why = "fail", fmt.Sprintf("an address of the node %s under another name; sr trusts a node only by its MagicDNS name, so use http://%s",
				name, net.JoinHostPort(name, urlPort(judged)))
			break
		}
		verdict.status, verdict.why = "fail", "an address in Tailscale's range that no node of this tailnet owns while Tailscale answers "+
			"(100.64.0.0/10 is also carrier-grade NAT space)"
	case resolveErr != nil:
		verdict.status, verdict.why = "fail", fmt.Sprintf("a name that does not resolve here (%v)", resolveErr)
	case len(resolved) > 0 && !ipLiteral:
		verdict.status, verdict.why = "fail", fmt.Sprintf("it resolves to %s, which is neither loopback nor a Tailscale address", joinIPAddrs(resolved))
	default:
		verdict.status, verdict.why = "fail", "neither loopback nor a Tailscale address"
	}
	return verdict
}

// claudeCodeBaseURL returns base as Claude Code's URL parser (WHATWG) reads
// its scheme and host, and whether that differs from how Go's parser reads it.
// Tabs and newlines are dropped anywhere and C0 controls and spaces trimmed at
// the ends, as WHATWG does. For http and https, a value Go reads no host from,
// or cannot parse, is re-read the WHATWG way: any slashes or backslashes after
// the scheme are skipped, and the host ends at the first slash, backslash, ?
// or #. Only scheme and authority are kept then, which is all the verdict
// needs, and so no path (a tenant key) is printed.
func claudeCodeBaseURL(base string) (string, bool) {
	cleaned := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, base)
	cleaned = strings.TrimFunc(cleaned, func(r rune) bool { return r <= ' ' })
	if parsed, err := url.Parse(cleaned); err == nil && parsed.Host != "" {
		return cleaned, false
	}
	scheme, rest, found := strings.Cut(cleaned, ":")
	if !found || (!strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https")) {
		return cleaned, false
	}
	rest = strings.TrimLeft(rest, `/\`)
	if end := strings.IndexAny(rest, `/\?#`); end >= 0 {
		rest = rest[:end]
	}
	return strings.ToLower(scheme) + "://" + rest, true
}

func allLoopbackAddresses(addresses []net.IPAddr) bool {
	for _, address := range addresses {
		if !address.IP.IsLoopback() {
			return false
		}
	}
	return len(addresses) > 0
}

func joinIPAddrs(addresses []net.IPAddr) string {
	parts := make([]string, 0, len(addresses))
	for _, address := range addresses {
		parts = append(parts, address.IP.String())
	}
	return strings.Join(parts, ", ")
}

// tailscaleUnverifiedReason says why Tailscale could not be checked. A CLI
// that ran and failed says why on stderr ("failed to connect to local
// tailscaled"), and its first line is the reason worth printing, not the bare
// exit status.
func tailscaleUnverifiedReason(err tailscaleUnverifiedError) string {
	if err.cause == nil {
		return "Tailscale could not be checked"
	}
	var exitErr *exec.ExitError
	if errors.As(err.cause, &exitErr) {
		if line := firstLine(string(exitErr.Stderr)); line != "" {
			return fmt.Sprintf("Tailscale could not be checked (%v: %s)", err.cause, line)
		}
	}
	return fmt.Sprintf("Tailscale could not be checked (%v)", err.cause)
}

// firstLine is text's first non-blank line, trimmed and cut to 200 bytes.
func firstLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if len(line) > 200 {
				line = line[:200]
			}
			return line
		}
	}
	return ""
}

// tailscaleMagicDNSHost reports a Tailscale MagicDNS name, which resolves only
// while Tailscale runs.
func tailscaleMagicDNSHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return strings.HasSuffix(host, ".ts.net") || strings.HasSuffix(host, ".beta.tailscale.net")
}

// tailscaleNodeListedOffline reports a destination the policy refused only
// because its node is offline: the same ownership test
// (tenantURLAddressesBelongToOnlineTailscaleNode), run as if every node Tailscale
// lists were online. A box that is rebooting is still this tailnet's node, and
// nothing reaches it in cleartext while it is down: this machine's Tailscale is
// up, so it routes the tailnet's range.
func tailscaleNodeListedOffline(ctx context.Context, parsed *url.URL, resolved []net.IPAddr, load tailscaleStatusLoader) bool {
	_, status, err := loadOnlineTailscaleStatus(ctx, load)
	if err != nil {
		return false
	}
	addresses := resolved
	if ip := net.ParseIP(parsed.Hostname()); ip != nil {
		addresses = []net.IPAddr{{IP: ip}}
	}
	if len(addresses) == 0 {
		return false
	}
	listed := tailscaleStatusDocument{Self: status.Self, Peer: make(map[string]tailscaleNodeStatus, len(status.Peer))}
	listed.Self.Online = true
	for key, node := range status.Peer {
		node.Online = true
		listed.Peer[key] = node
	}
	return tenantURLAddressesBelongToOnlineTailscaleNode(parsed, addresses, listed)
}

// tailscaleNodeOwningAddresses finds the node Tailscale lists, online or not,
// that owns every one of addresses, whatever name the URL gave them. The
// policy refuses such a URL (it trusts a node only by its MagicDNS name); this
// only names the node, so the line can say which name to use instead.
func tailscaleNodeOwningAddresses(ctx context.Context, addresses []net.IPAddr, load tailscaleStatusLoader) (tailscaleNodeStatus, bool) {
	_, status, err := loadOnlineTailscaleStatus(ctx, load)
	if err != nil || len(addresses) == 0 {
		return tailscaleNodeStatus{}, false
	}
	nodes := make([]tailscaleNodeStatus, 0, 1+len(status.Peer))
	nodes = append(nodes, status.Self)
	for _, node := range status.Peer {
		nodes = append(nodes, node)
	}
	for _, node := range nodes {
		if strings.TrimSpace(node.DNSName) == "" {
			continue
		}
		owns := true
		for _, address := range addresses {
			found := false
			for _, raw := range node.TailscaleIPs {
				if ip := net.ParseIP(strings.TrimSpace(raw)); ip != nil && ip.Equal(address.IP) {
					found = true
					break
				}
			}
			if !found {
				owns = false
				break
			}
		}
		if owns {
			return node, true
		}
	}
	return tailscaleNodeStatus{}, false
}

// onceTailscaleStatus runs load at most once, so the doctor's diagnosis costs
// no second `tailscale status`.
func onceTailscaleStatus(load tailscaleStatusLoader) tailscaleStatusLoader {
	if load == nil {
		return nil
	}
	var once sync.Once
	var data []byte
	var err error
	return func(ctx context.Context) ([]byte, error) {
		once.Do(func() { data, err = load(ctx) })
		return data, err
	}
}

// claudeSettingsDoctorCheck is `sr doctor`'s check that a Claude Code
// settings.json holds no part of the first-party socket recipe (PATCHES §36)
// and sends no conversation over plain HTTP that sr's transport rule refuses
// (§36.4). The recipe works only in a launch's process environment (`sr claude
// --unix-socket`, or an alias); written into settings.json, its base URL sends
// the conversation as cleartext HTTP to api.anthropic.com:80, outside the pool,
// and its socket key is ignored until a Claude Code honours it there. Nothing
// else would say so: plain `claude` runs, answers, and leaks.
//
// It always reports a line, naming the file it read, so a doctor that ran the
// check cannot be mistaken for one that predates it, and a CLAUDE_CONFIG_DIR
// pointing somewhere unexpected shows. A file that cannot be read or parsed is
// a warning that the check did not run, never a silent pass. The base URL is
// printed redacted (a gateway URL can carry a password or a tenant key), and
// the fix is spelled out by hand as well as by setup: setup cannot make it
// while its Claude item waits for an account (clientConfigBlockedReason), for
// one on a laptop whose every profile was moved to the box and whose daemon
// arms no peer.
func claudeSettingsDoctorCheck(ctx context.Context, path, localRoot string) doctorCheck {
	return claudeSettingsDoctorCheckWithResolvers(ctx, path, localRoot, net.DefaultResolver.LookupIPAddr, defaultTailscaleStatusLoader)
}

func claudeSettingsDoctorCheckWithResolvers(ctx context.Context, path, localRoot string, lookup serverIPLookup, load tailscaleStatusLoader) doctorCheck {
	const title = "Claude settings"
	file, err := readClaudeConfigFile(path)
	if err != nil {
		return doctorCheck{"warn", title, fmt.Sprintf("%v; the socket-recipe check did not run", err)}
	}
	if !file.exists {
		return doctorCheck{"ok", title, fmt.Sprintf("%s: absent, so no socket recipe", path)}
	}
	setupToo := fmt.Sprintf("by hand, or with '%s setup' once it offers the Claude Code item (not while that waits for a Claude account)", programBase())
	env, _ := file.value["env"].(map[string]any)
	base, _ := env["ANTHROPIC_BASE_URL"].(string)
	transport := judgeClaudeBaseURLTransport(ctx, base, localRoot, lookup, load)
	if transport.status == "fail" {
		what := fmt.Sprintf("ANTHROPIC_BASE_URL=%s: Claude Code sends every prompt as cleartext HTTP to %s: %s", transport.shown, transport.hostPort, transport.why)
		if transport.hostPort == "" {
			what = fmt.Sprintf("an http ANTHROPIC_BASE_URL that sr cannot read a host from (%s), but Claude Code's own URL parser may still find one "+
				"and send every prompt there over plain HTTP", transport.why)
		}
		return doctorCheck{"fail", title, fmt.Sprintf(
			"%s sets %s. sr allows plain HTTP only to loopback or a Tailscale node verified online. "+
				"The socket recipe belongs in the process env only ('%s claude --unix-socket'). "+
				"Fix: set ANTHROPIC_BASE_URL to %s and delete %s, %s",
			path, what, programBase(), localRoot, claudeUnixSocketEnv, setupToo)}
	}
	if claudeSettingsUnixSocket(env) != "" {
		return doctorCheck{"fail", title, fmt.Sprintf(
			"%s sets %s, which belongs in the process env only ('%s claude --unix-socket'): Claude Code ignores it here, "+
				"and beside an http://api.anthropic.com base URL the conversation goes out as cleartext. Fix: delete it, %s",
			path, claudeUnixSocketEnv, programBase(), setupToo)}
	}
	if transport.status == "warn" {
		risk := ""
		if transport.cleartextNow {
			risk = " While Tailscale is not running here, a claude launched with this file may send prompts in cleartext to that address " +
				"over whatever network routes it (100.64.0.0/10 is also carrier-grade NAT space)."
		}
		return doctorCheck{"warn", title, fmt.Sprintf(
			"%s: no socket recipe, but ANTHROPIC_BASE_URL=%s is plain HTTP to %s, which sr allows only to a Tailscale node verified online, "+
				"and this one could not be verified: %s.%s Run '%s doctor' again once Tailscale and that node are up; "+
				"if %s is not a node of your tailnet, set ANTHROPIC_BASE_URL to %s",
			path, transport.shown, transport.hostPort, transport.why, risk, programBase(), transport.hostPort, localRoot)}
	}
	if transport.why != "" {
		return doctorCheck{"ok", title, fmt.Sprintf("%s: no socket recipe; ANTHROPIC_BASE_URL=%s is plain HTTP to %s, %s",
			path, transport.shown, transport.hostPort, transport.why)}
	}
	return doctorCheck{"ok", title, fmt.Sprintf("%s: no socket recipe", path)}
}

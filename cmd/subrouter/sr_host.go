package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/buildversion"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/proxy"
)

// sr host has a machine that somebody reaches by ssh use the pool of this one, or of its boxes. attach puts the program there, with a
// token of its own that opens chats and nothing else, and subrouter relay, which takes each chat to its box. No login goes there. What
// attach does is noted in hosts.json before it is done, so the same command goes on after a line that broke, and detach undoes a half.

const (
	routeDirect = "direct" // the host reaches the boxes itself
	routeTunnel = "tunnel" // it goes through an ssh of this machine, and only while this one is awake
)

type attachedHost struct {
	Host   string      `json:"host"`            // as ssh calls it
	Route  string      `json:"route,omitempty"` // "" while it is attached halfway
	Port   int         `json:"port"`            // where agents there find the relay
	Boxes  []hostPlace `json:"boxes,omitempty"`
	Tried  []string    `json:"tried,omitempty"`  // the places that it reached then. Not each of them takes a token of another
	Tokens []hostToken `json:"tokens,omitempty"` // the one that it has is the last
	Gone   bool        `json:"gone,omitempty"`   // it did not answer when it was to be detached
}

// hostPlace is a daemon that a host can use: a box, or this machine.
type hostPlace struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Pin     string `json:"pin"`
	SSH     string `json:"ssh,omitempty"` // where its tokens are made, "" for this machine
}

type hostToken struct {
	Name string    `json:"name"`
	By   string    `json:"by,omitempty"`  // the box that made it, "" for this machine
	SSH  string    `json:"ssh,omitempty"` // and what ssh calls that
	Ends time.Time `json:"ends"`
}

type attachedHosts struct {
	Hosts []attachedHost `json:"hosts"`
	// Opened is the address with TLS that attach had this machine's daemon open for tunnels, "" where there was one or no need for it.
	Opened string `json:"opened,omitempty"`
}

func hostsFile() string { return filepath.Join(daemonFolder(), "hosts.json") }

func readHosts() (all attachedHosts, err error) {
	body, err := os.ReadFile(hostsFile())
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err == nil {
		err = json.Unmarshal(body, &all)
	}
	return all, err
}

func (all *attachedHosts) find(host string) (attachedHost, bool) {
	i := slices.IndexFunc(all.Hosts, func(h attachedHost) bool { return h.Host == host })
	if i < 0 {
		return attachedHost{Host: host}, false
	}
	return all.Hosts[i], true
}

// keep notes what is known of a host.
func (all *attachedHosts) keep(host attachedHost) error {
	all.forget(host.Host)
	all.Hosts = append(all.Hosts, host)
	return all.save()
}

func (all *attachedHosts) forget(host string) {
	all.Hosts = slices.DeleteFunc(all.Hosts, func(h attachedHost) bool { return h.Host == host })
}

func (all *attachedHosts) save() error {
	if len(all.Hosts) == 0 && all.Opened == "" {
		if err := os.Remove(hostsFile()); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	body, _ := json.MarshalIndent(all, "", "  ")
	return fsutil.WriteFileAtomic(hostsFile(), append(body, '\n'), 0o600)
}

// plainName is a host's name as a job and a token may have it.
func plainName(name string) string {
	return strings.Trim(regexp.MustCompile(`[^a-z0-9.-]+`).ReplaceAllString(strings.ToLower(name), "-"), "-.")
}

// overSSH runs a script on a host with sh, whatever the shell of its user is, once: the same command goes on by itself. in is what the
// script reads. A token goes there and nowhere else. said begins with sshIsIn once ssh is in: before that nothing was done there.
func overSSH(ctx context.Context, host, script string, in []byte) (said string, err error) {
	var out, told bytes.Buffer
	command := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=20", "-o", "ServerAliveInterval=10", "-o", "ControlPath=none",
		"-o", "PermitLocalCommand=yes", "-o", "LocalCommand=echo "+sshIsIn, "--", host, "sh -c "+shellQuote(script))
	command.Stdin, command.Stdout, command.Stderr = bytes.NewReader(in), &out, &told
	if err = command.Run(); err != nil {
		err = sshFailed{whySSHFailed(host, strings.TrimSpace(told.String()), strings.HasPrefix(out.String(), sshIsIn), err), err}
	}
	return out.String(), err
}

const sshIsIn = "ssh-is-in"

// sshFailed says what a person can do, and has the exit code of ssh below it.
type sshFailed struct {
	why  string
	left error
}

func (f sshFailed) Error() string { return f.why }
func (f sshFailed) Unwrap() error { return f.left }

// didNotAnswer is whether ssh itself failed.
func didNotAnswer(err error) bool {
	var left *exec.ExitError
	return errors.As(err, &left) && left.ExitCode() == 255
}

// sshRemoves is the command that Debian's ssh names for a key that is no longer the host's. Behind a jump it is not the host's own name.
var sshRemoves = regexp.MustCompile(`ssh-keygen .*-R .*`)

func whySSHFailed(host, told string, in bool, err error) string {
	switch {
	case !didNotAnswer(err):
		return fmt.Sprintf("on %s: %s", host, cmp.Or(told, err.Error()))
	case in:
		return fmt.Sprintf("the line to %s broke: %s", host, cmp.Or(lastLine(told), err.Error()))
	case strings.Contains(told, "HOST IDENTIFICATION HAS CHANGED"):
		return fmt.Sprintf("the key of %s is another one than this machine knows, so nothing was sent there. If you expected that, as after a new installation: %s, and then once by hand: ssh %[1]s",
			host, cmp.Or(sshRemoves.FindString(told), "ssh-keygen -R "+host))
	case strings.Contains(told, "Host key verification failed"):
		return fmt.Sprintf("this machine does not know the key of %s yet, so nothing was sent there. Look at it and take it once by hand: ssh %[1]s", host)
	case strings.Contains(told, "Permission denied"):
		return fmt.Sprintf("%s lets nobody in without a question (%s). `ssh %[1]s true` has to work by itself: with the right user, and with a key that has no passphrase or that ssh-agent holds", host, lastLine(told))
	}
	return fmt.Sprintf("%s does not answer over ssh: %s", host, cmp.Or(lastLine(told), err.Error()))
}

// hostPlacing begins each script on a host: h has all that attach puts there, but for three links in b and the file that starts the relay.
const hostPlacing = `h="$HOME/.local/share/subrouter-host"; b="$HOME/.local/bin"; unit="$HOME/.config/systemd/user/subrouter-host.service"
label=ai.manaflow.subrouter.relay; plist="$HOME/Library/LaunchAgents/$label.plist"
[ -n "${XDG_RUNTIME_DIR:-}" ] || export XDG_RUNTIME_DIR="/run/user/$(id -u)"
look() { curl -s -m 8 --noproxy '*' "$@"; } # past a proxy, as the relay goes
sshd() { ps -o comm= -o lstart= -p "$1" 2>/dev/null; } # "$h/tunnel" has the number of the one that has the port for a tunnel, and this
letgo() { if d=$(head -n 1 "$h/tunnel" 2>/dev/null) && [ "$(sshd "$d")" = "$(tail -n 1 "$h/tunnel")" ]; then kill "$d" || true; fi; rm -f "$h/tunnel"; }
alone() { nohup $(command -v setsid || true) "$h/run" >> "$h/log" 2>&1 < /dev/null & echo $! > "$h/pid"; } # a process that no closed line ends
ours() { p=$(cat "$h/pid" 2>/dev/null) && { tr '\0' ' ' < "/proc/$p/cmdline" || ps -p "$p" -o args=; } 2>/dev/null | grep -qF "$h/subrouter"; }
`

// said is the value of a line name=value that a script printed.
func said(out, name string) (values []string) {
	for line := range strings.Lines(out) {
		if value, is := strings.CutPrefix(strings.TrimSpace(line), name+"="); is {
			values = append(values, value)
		}
	}
	return values
}

func saidOnce(out, name string) string { return strings.Join(said(out, name), "") }

func (r srRunner) attachHost(ctx context.Context, args []string) error {
	flags := optionsOf("host attach")
	route := flags.String("route", "auto", "")
	version := flags.String("version", "auto", "")
	port := flags.Int("port", 0, "") // the one that it has, or 31415
	var urls []string
	flags.Func("url", "", func(address string) error { urls = append(urls, address); return nil })
	host, err := parseFlagsOneName(flags, args, r.usageError("host attach"))
	if err != nil {
		return err
	}
	switch {
	case strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\n'\"`$;&|<>\\"):
		return fmt.Errorf("%q is no ssh destination", host)
	case *port < 0 || *port > 65534:
		return errors.New("--port is a number from 1 to 65534")
	case *route == "team":
		return fmt.Errorf("no login goes to a host, and none of a team's. To have that machine sign in itself, type there: sr login, and then sr setup --storage hosted. To have it use this one: %s host attach %s", r.programOrSubrouter(), host)
	case !slices.Contains([]string{"auto", routeDirect, routeTunnel}, *route):
		return errors.New("--route is auto, direct or tunnel")
	}
	reachable, through, err := r.hostPlaces(ctx, urls)
	if err != nil {
		return err
	}
	all, err := readHosts()
	if err != nil {
		return err
	}
	h, known := all.find(host)
	*port = cmp.Or(*port, h.Port, 31415)
	tunnel := hostTunnel(host, "", "")
	if !known && tunnel.installed() { // upstream's sr had it hold the port there
		if err := tunnel.stop(); err != nil {
			return err
		}
	}
	addresses, tried := []string{}, []string{}
	for _, p := range reachable {
		addresses, tried = append(addresses, p.Address), append(tried, p.Name+" at "+p.Address)
	}
	there, err := overSSH(ctx, host, hostPlacing+fmt.Sprintf(hostLook, *port, quoted(addresses...)), nil)
	if err != nil {
		return err
	}
	if ours := saidOnce(there, "ours") != ""; !ours {
		if h.Route = ""; saidOnce(there, "port") != "" { // and a token that was there may be gone with the rest
			return fmt.Errorf("something on %s has 127.0.0.1:%d already. Stop it, or name another port: --port 31500", host, *port)
		}
	}
	places := slices.DeleteFunc(slices.Clone(reachable), func(p hostPlace) bool { return !slices.Contains(said(there, "reaches"), p.Address) })
	next := attachedHost{Host: host, Route: routeDirect, Port: *port, Tokens: slices.Clone(h.Tokens)}
	if *route == routeTunnel || len(places) == 0 {
		if *route == routeDirect {
			return fmt.Errorf("%s does not reach %s. With an address that it does reach: --url https://<address>:<port>", host, cmp.Or(strings.Join(tried, ", nor "), "this machine, whose daemon has no address for others"))
		}
		next.Route, places = routeTunnel, []hostPlace{through}
	}
	for _, p := range places {
		next.Tried = append(next.Tried, p.Name)
	}

	build, called, err := r.hostBuild(ctx, *version, saidOnce(there, "system"))
	if err != nil {
		return err
	}
	if saidOnce(there, "build") != called {
		fmt.Fprintf(r.out, "Putting Subrouter on %s (%s)\n", host, called)
		script, file, err := build.arrives()
		if err != nil {
			return err
		}
		h.Port, h.Gone = *port, false
		if err := all.keep(h); err != nil {
			return err
		}
		if _, err := overSSH(ctx, host, script+"\n"+hostPlacing+fmt.Sprintf(hostProgram, shellQuote(called)), file); err != nil {
			return r.goesOn(err, host)
		}
	}

	secret, minted, err := r.hostToken(ctx, places, h, &next, func() error { // it is noted before it is made
		half := next
		half.Route = ""
		return all.keep(half)
	})
	if err != nil {
		if slices.Equal(next.Tokens, h.Tokens) { // none was made, so all is as it was
			err = errors.Join(err, all.keep(h))
		}
		return r.goesOn(err, host)
	}
	if next.Route == routeTunnel {
		target, pin, err := r.tunnelEnd(ctx, &all, minted)
		if err != nil {
			return r.goesOn(err, host)
		}
		end := "127.0.0.1:" + saidOnce(there, "free")
		if h.Route == routeTunnel && len(h.Boxes) == 1 && tunnel.runs() { // it has the port that this one had
			end = strings.TrimPrefix(h.Boxes[0].Address, "https://")
		}
		tunnel = hostTunnel(host, target, end)
		if err := tunnel.start(); err != nil {
			return r.goesOn(fmt.Errorf("the tunnel does not start: %w", err), host)
		}
		next.Boxes = []hostPlace{{Name: minted.Name, Address: "https://" + end, Pin: pin}}
	} else if err := tunnel.stop(); err != nil {
		return err
	} else if secret == "" {
		next.Boxes = h.Boxes
	} else {
		next.Boxes = slices.DeleteFunc(places, func(p hostPlace) bool { return p != minted && !takesToken(ctx, p, secret) })
	}
	var words []string
	for _, b := range next.Boxes {
		words = append(words, "--box", b.Address+"#"+b.Pin)
	}
	out, err := overSSH(ctx, host, hostPlacing+fmt.Sprintf(hostRelay, *port, quoted(words...)), []byte(secret))
	if err != nil {
		return r.goesOn(err, host)
	}
	if up, silent := relaySays(saidOnce(out, "health")); !up {
		err := fmt.Errorf("the relay on %s runs, and reaches nobody: %s", host, cmp.Or(silent, "it does not say why"))
		if next.Route == routeTunnel {
			last := cmp.Or(tunnel.lastWords(), "nothing")
			if err = fmt.Errorf("%w. The tunnel says: %s (%s)", err, last, tunnel.says()); strings.Contains(last, "Permission denied") {
				err = fmt.Errorf("%w. It runs by itself, without your ssh-agent, so it needs a key that has no passphrase", err)
			}
		}
		return r.goesOn(err, host)
	}
	last := next.token()
	next.Tokens = slices.DeleteFunc(next.Tokens, func(t hostToken) bool { // one of a box that it had before
		if t == last {
			return false
		}
		err := r.revokeHostToken(ctx, t)
		if err != nil {
			fmt.Fprintf(r.errOut, "A token of before may still be good: %v\n", err)
		}
		return err == nil
	})
	if err := all.keep(next); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "%s now uses %s. Its token is good until %s, and the same command makes a new one before that\n", host, next.goesTo(), last.Ends.Local().Format("Jan 2"))
	for _, note := range said(out, "note") {
		fmt.Fprintln(r.out, note)
	}
	sr := saidOnce(out, "sr")
	if *port != 31415 {
		sr = fmt.Sprintf("env SUBROUTER_LOCAL_BASE_URL=http://127.0.0.1:%d/v1 %s", *port, sr)
	}
	fmt.Fprintf(r.out, "Try it: ssh -t %s '%s claude'\n", host, sr)
	return nil
}

func hostname() string {
	name, _ := os.Hostname()
	name, _, _ = strings.Cut(name, ".")
	return name
}

// quoted is words as a shell takes them.
func quoted(words ...string) string {
	var all []string
	for _, word := range words {
		all = append(all, shellQuote(word))
	}
	return strings.Join(all, " ")
}

func (r srRunner) goesOn(err error, host string) error {
	return fmt.Errorf("%w\nThe same command again goes on from here, and %s host detach %s undoes what there is", err, r.programOrSubrouter(), host)
}

func (h attachedHost) token() (t hostToken) {
	if len(h.Tokens) > 0 {
		t = h.Tokens[len(h.Tokens)-1]
	}
	return t
}

func (h attachedHost) goesTo() string {
	var names []string
	for _, b := range h.Boxes {
		names = append(names, b.Name)
	}
	switch to := strings.Join(names, " and "); h.Route {
	case routeDirect:
		return to + " directly"
	case routeTunnel:
		return to + " through a tunnel of this one, which is down while this one sleeps"
	}
	return "nothing yet: it was attached halfway"
}

// hostPlaces are the daemons that a host may reach itself, those that --url names first and then the boxes, and the one to which a tunnel
// leads: this machine where it has accounts, else its first box.
func (r srRunner) hostPlaces(ctx context.Context, urls []string) (reachable []hostPlace, through hostPlace, err error) {
	settings, _, broken, err := config.Load(daemonFolder())
	if err = errors.Join(err, broken); err != nil {
		return nil, through, err
	}
	if settings.WorksOn != "" {
		return nil, through, fmt.Errorf("you work on %s with a tenant's key, and no copy of that goes to a host. On that machine itself: sr server add %[1]s --url <url> --tenant-key -", settings.WorksOn)
	}
	page, _, err := fetchSettings(r, ctx, false)
	if errors.Is(err, fs.ErrPermission) {
		return nil, through, fmt.Errorf("only root and the daemon's own user may do this: sudo %s host attach (%w)", r.programOrSubrouter(), err)
	}
	for _, box := range settings.Boxes {
		if strings.HasPrefix(box.Address, "https://") && box.Pin != "" { // a relay knows a box by its certificate
			reachable = append(reachable, hostPlace{Name: box.Name, Address: box.Address, Pin: box.Pin, SSH: cmp.Or(box.SSH, box.Name)})
		}
	}
	known := slices.Clone(reachable)
	if len(known) > 0 {
		through = known[0]
	}
	if err == nil && page.Accounts != nil && *page.Accounts > 0 {
		through = hostPlace{Name: thisMachine}
		if identity, err := proxy.LoadBoxIdentity(ownFolder()); err == nil && settings.PublicListen != "" {
			through.Pin = identity.Fingerprint
			at, _, _ := net.SplitHostPort(settings.PublicListen)
			if ip := net.ParseIP(at); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
				own := through
				own.Address = "https://" + settings.PublicListen
				reachable = append(reachable, own)
			}
			known = append(known, through)
		}
	}
	if through.Name == "" {
		return nil, through, fmt.Errorf("there is no pool to share: no daemon with an account answers on this machine, and it knows no box by an https address and its pin (%s box). Where the accounts are a team's at cmux.com, type on that machine itself: sr login, and then sr setup --storage hosted", r.programOrSubrouter())
	}
	for _, address := range slices.Backward(urls) {
		at, err := url.Parse(strings.TrimSpace(address))
		if err != nil || at.Scheme != "https" || at.Host == "" {
			return nil, through, fmt.Errorf("--url %s: a relay goes to https://<address>:<port> alone, and knows it by its certificate", redactedURL(address))
		}
		if len(known) == 0 {
			return nil, through, fmt.Errorf("--url %s: this machine's daemon has no address with TLS yet. To give it one: %s config set public_listen 0.0.0.0:31416", at.Host, r.programOrSubrouter())
		}
		named, err := whoseAddress(ctx, "https://"+at.Host, known)
		if err != nil {
			return nil, through, err
		}
		reachable = slices.Insert(slices.DeleteFunc(reachable, func(p hostPlace) bool { return p.Pin == named.Pin }), 0, named)
	}
	return reachable, through, nil
}

// whoseAddress is the one of the known daemons that has this address too, by its certificate. Nothing is told to whoever answers. Where
// this machine does not reach it, it is that of the only one that there is.
func whoseAddress(ctx context.Context, address string, known []hostPlace) (named hostPlace, err error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	i := slices.IndexFunc(known, func(p hostPlace) bool { return p.Address == address })
	dialer := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}
	if host := strings.TrimPrefix(address, "https://"); i < 0 {
		if _, _, err := net.SplitHostPort(host); err != nil {
			host = net.JoinHostPort(host, "443")
		}
		conn, err := dialer.DialContext(ctx, "tcp", host)
		if err == nil {
			defer conn.Close()
			pin := proxy.CertificateFingerprint(conn.(*tls.Conn).ConnectionState().PeerCertificates[0].Raw)
			i = slices.IndexFunc(known, func(p hostPlace) bool { return p.Pin == pin })
		} else if len(known) == 1 {
			i = 0
		}
	}
	if i < 0 {
		return named, fmt.Errorf("--url %s is no address of this machine's daemon or of a box that it knows, by the certificate there", address)
	}
	named = known[i]
	named.Address = address
	return named, nil
}

// ownFolder is where this machine's daemon has its certificate and its tokens.
func ownFolder() string { return filepath.Dir(placesIn(daemonFolder()).sessions()) }

func ownTokens() accesstoken.Store {
	return accesstoken.Store{Path: accesstoken.PathIn(ownFolder())}
}

// hostBuild is the build for a host, and the name by which it is known there again. auto is the one that runs here: as GitHub keeps it, else
// this file where the host is a machine of the same kind, else the newest release.
func (r srRunner) hostBuild(ctx context.Context, version, system string) (b wantedBuild, called string, err error) {
	own, auto := buildversion.Get(), version == "auto"
	switch {
	case auto && releaseName.MatchString(own.Version):
		version = own.Version
	case auto && commitName.MatchString(own.Commit) && !own.Modified:
		version = own.Commit
	}
	alike := slices.ContainsFunc(systems, func(s struct{ said, name string }) bool {
		return s.said == system && s.name == runtime.GOOS+"_"+runtime.GOARCH
	})
	if isKept(version) {
		if b.kept, err = findBuild(ctx, version, r.out); err == nil {
			return b, b.kept.name, nil
		} else if !auto {
			return b, "", err
		}
	}
	if version == "latest" || auto && !alike {
		if version, err = newestRelease(ctx); err == nil {
			b.kept, err = findBuild(ctx, version, r.out)
		}
		if err != nil {
			return b, "", err
		}
		return b, b.kept.name, nil
	}
	if b.from = version; auto {
		if b.from, err = os.Executable(); err != nil {
			return b, "", err
		}
	}
	body, err := os.ReadFile(b.from)
	if err != nil {
		return b, "", fmt.Errorf("--version is auto, latest, main, a release, a commit of main that GitHub built, or a file: %w", err)
	}
	return b, fmt.Sprintf("%x", sha256.Sum256(body))[:12], nil
}

// hostLook says what is there: the machine, the build that attach put there, whether its relay or somebody else has the port, the next one
// that nobody has, for a tunnel, and which of the addresses it reaches. They are told nothing.
const hostLook = `echo "system=$(uname -s) $(uname -m)"; echo "build=$(cat "$h/build" 2>/dev/null)"
command -v curl >/dev/null || { echo "curl is not there, and this needs it" >&2; exit 1; }
is=0; s=$(look http://127.0.0.1:%[1]d/_subrouter/health) || is=$? # 7 is that nobody is there. Somebody may take a call and say nothing
if [ "$is" != 7 ]; then echo port=1; case "$s" in *'"relay":true'*) [ ! -s "$h/token" ] || echo ours=1;; esac; fi
f=%[1]d; is=; while [ "$is" != 7 ] && [ $f -lt 65535 ]; do f=$((f+1)); is=0; look -m 2 -o /dev/null "http://127.0.0.1:$f/" || is=$?; done; echo "free=$f"
for a in %[2]s; do ! look -k -o /dev/null "$a/_subrouter/health" || echo "reaches=$a"; done`

// hostProgram puts the build that arrived in $d in its place. Upstream's sr left its own there, which this one follows. A name that
// somebody else's program has stays that one's.
const hostProgram = `mkdir -p "$h" "$b"; chmod 700 "$h"
chmod 755 "$d/subrouter"
case $(uname) in Darwin) /usr/bin/codesign -f -s - -i subrouter "$d/subrouter" 2>/dev/null;; esac
"$d/subrouter" relay --help 2>&1 | grep -q -- -token-file || { echo "that build does not run there, or has no relay" >&2; exit 1; }
cp "$d/subrouter" "$h/subrouter.new"; mv -f "$h/subrouter.new" "$h/subrouter"; : > "$h/restart"; printf '%%s\n' %s > "$h/build"
was="$HOME/.local/share/subrouter/host-version"; [ ! -e "$was" ] || rm -f "$b/subrouter" "$b/sr" "$b/cx" "$was"
ln -sf "$h/subrouter" "$h/sr"
for n in subrouter sr cx; do [ -e "$b/$n" ] || ln -sf "$h/subrouter" "$b/$n"; done`

// hostRelay takes a token from standard input, where one comes, and has the relay run with it from now on: under a systemd that keeps it
// when nobody is logged in, or under launchd, or else as a process that no closed line ends. One that runs with all of this already goes
// on, and takes a new token by itself. One that has to make way lets go of the port at once, and ends when its last turn has.
const hostRelay = `set -eu; umask 077; new=; keeps=; refused=; port=%[1]d; me=$(id -un)
cat > "$h/token.new"; if [ -s "$h/token.new" ]; then mv -f "$h/token.new" "$h/token"; "$h/subrouter" relay --help 2>&1 | grep -q "counts at once" || new=1; else rm -f "$h/token.new"; fi
[ -s "$h/token" ] || { echo "it has no token" >&2; exit 1; }
{ echo '#!/bin/sh'; echo "h='$h'"; cat <<'END'
exec env SUBROUTER_STATE_DIR="$h" "$h/subrouter" relay --listen 127.0.0.1:%[1]d --token-file "$h/token" %[2]s
END
} > "$h/run.new"; cmp -s "$h/run.new" "$h/run" || new=1; chmod 700 "$h/run.new"; mv -f "$h/run.new" "$h/run"
[ ! -e "$h/restart" ] || new=1
says() { look -m 3 "http://127.0.0.1:$port/_subrouter/health" || true; }
free() { is=0; look -m 3 -o /dev/null "http://127.0.0.1:$port/" || is=$?; [ $is = 7 ]; }
case "$(says)" in *'"relay":true'*) ;; *) new=1;; esac
lingers() { [ "$(loginctl show-user "$me" -p Linger --value 2>/dev/null)" = yes ]; }
if [ "$(uname)" != Darwin ] && systemctl --user show-environment >/dev/null 2>&1; then
  if lingers; then keeps=1
  elif { loginctl enable-linger || sudo -n loginctl enable-linger "$me"; } 2>/dev/null && lingers; then
    keeps=1; : > "$h/lingers"; echo "note=The services of its user go on there after a logout now. To end that, there: loginctl disable-linger"
  else refused=1; fi
fi
[ -z "$keeps" ] || [ ! -e "$h/pid" ] || new=1 # it may be a service now
if [ -n "$new" ]; then
  by=; if ours; then kill "$p" || true; fi; rm -f "$h/pid"
  if [ "$(uname)" = Darwin ]; then
    mkdir -p "${plist%%/*}"
    cat > "$plist" <<END
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>$label</string><key>ProgramArguments</key><array><string>$h/run</string></array>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/><key>StandardErrorPath</key><string>$h/log</string></dict></plist>
END
    launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
    ! launchctl bootstrap "gui/$(id -u)" "$plist" 2>/dev/null || by=launchd
  elif [ -n "$keeps" ]; then
    mkdir -p "${unit%%/*}"
    printf '[Unit]\nDescription=Subrouter relay, put here by sr host attach\nStartLimitIntervalSec=0\n\n[Service]\nExecStart="%%s"\nRestart=always\nRestartSec=5\nKillMode=process\nTimeoutStopSec=300ms\nSendSIGKILL=no\n\n[Install]\nWantedBy=default.target\n' "$h/run" > "$unit"
    systemctl --user daemon-reload; systemctl --user enable subrouter-host 2>/dev/null; systemctl --user restart subrouter-host; by=systemd
  fi
  if [ -z "$by" ]; then
    i=0; until free || [ $i -ge 50 ]; do i=$((i+1)); sleep 0.1; done
    alone
  fi
  rm -f "$h/restart"
fi
[ ! -e "$h/pid" ] || echo "note=After a restart of that machine its relay runs again once somebody types sr claude or sr codex there"
[ -z "$refused" ] || echo "note=To have it run at once, there: sudo loginctl enable-linger $me. Then the same command here once more"
last=$(($(date +%%s)+30)); while s=$(says); case "$s" in *'"ok":true'*) false;; esac && [ $(date +%%s) -lt $last ]; do sleep 1; done
case "$s" in *'"relay":true'*) ;; *) echo "the relay does not answer there:" >&2; { [ ! -s "$h/log" ] || tail -n 5 "$h/log"; journalctl --user -u subrouter-host -n 5 --no-pager -o cat 2>/dev/null; } >&2 || true; exit 1;; esac
echo "health=$s"
if [ "$(readlink "$b/sr" 2>/dev/null)" = "$h/subrouter" ]; then echo 'sr=~/.local/bin/sr'; else echo 'sr=~/.local/share/subrouter-host/sr'; fi`

// hostRemoval undoes both on the host. That its user may have services while nobody is logged in stays, since others may live by that now.
const hostRemoval = `if [ -e "$unit" ]; then systemctl --user disable --now subrouter-host 2>/dev/null || true; rm -f "$unit"; { systemctl --user daemon-reload; systemctl --user reset-failed subrouter-host; } 2>/dev/null || true; fi
if [ -e "$plist" ]; then launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true; rm -f "$plist"; fi
! ours || kill "$p" || true; letgo
for n in subrouter sr cx; do [ "$(readlink "$b/$n" 2>/dev/null)" != "$h/subrouter" ] || rm -f "$b/$n"; done
[ ! -e "$h/lingers" ] || echo "note=The services of its user still go on there after a logout, which attach had switched on. To end that, there: loginctl disable-linger"
rm -rf "$h"`

// startAttachedRelay starts the relay of a machine that sr host attach has given one, on that machine itself: after a restart there may be
// nobody else who does. attached is false on any other machine.
func startAttachedRelay() (attached bool, err error) {
	err = exec.Command("/bin/sh", "-c", hostPlacing+`[ -e "$h/run" ] || exit 9; [ -e "$unit" ] && systemctl --user restart subrouter-host 2>/dev/null || alone`).Run()
	left := new(exec.ExitError)
	return err == nil || errors.As(err, &left) && left.ExitCode() != 9, err
}

// relaySays reads the page of a relay's health.
func relaySays(page string) (up bool, silent string) {
	var health struct {
		OK    bool `json:"ok"`
		Boxes []struct {
			Box    string `json:"box"`
			Silent string `json:"silent"`
		} `json:"boxes"`
	}
	if json.Unmarshal([]byte(page), &health) != nil {
		return false, "no relay answers"
	}
	var words []string
	for _, box := range health.Boxes {
		if box.Silent != "" {
			words = append(words, box.Box+": "+box.Silent)
		}
	}
	return health.OK, strings.Join(words, ", ")
}

// boxTokens is a shell where t runs subrouter token for a box's own daemon. It is made there and not over HTTP, where no daemon gives one out.
const boxTokens = `p=$(command -v subrouter) || p="$HOME/.local/bin/subrouter"; [ -x "$p" ] || p="$HOME/bin/subrouter"; sudo=; s=
if [ -e /etc/default/subrouter ]; then
  [ "$(id -u)" = 0 ] || sudo="sudo -n"
  s=$($sudo sed -n 's/^SUBROUTER_SESSIONS=//p' /etc/default/subrouter | tail -n 1 | tr -d '"')
fi
t() { v=$1; shift; $sudo "$p" token "$v" "$@" ${s:+--sessions "$s"}; }
`

var mintedToken = regexp.MustCompile(`srk_[0-9a-f]{64}`)

// hostToken is a new token from the first of the places that gives one, or "" where the host has one from there that is good for a while
// yet, so that an agent at work there notices nothing. next has it as its last, and note keeps that before the token is made. A host that
// has a good one goes on with it until the new one is there, so the two have different names. What a half left is made anew.
func (r srRunner) hostToken(ctx context.Context, places []hostPlace, h attachedHost, next *attachedHost, note func() error) (secret string, by hostPlace, err error) {
	had := h.token()
	kept := slices.Clone(h.Tokens)
	if h.Route == "" && len(kept) > 0 {
		kept = kept[:len(kept)-1]
	}
	name := "host-" + plainName(h.Host) + "." + plainName(cmp.Or(hostname(), "sr"))
	name = strings.TrimRight(name[:min(len(name), 61)], "-.")
	if slices.ContainsFunc(kept, func(t hostToken) bool { return t.Name == name }) {
		name += "-2"
	}
	var why []error
	for _, p := range places {
		t := hostToken{Name: name, SSH: p.SSH, Ends: time.Now().Add(defaultTokenExpiry).UTC().Truncate(time.Second)}
		if p.SSH != "" {
			t.By = p.Name
		}
		keep := h.Route == next.Route && had.By == t.By && time.Until(had.Ends) > accesstoken.ExpiryWarning &&
			!slices.ContainsFunc(next.Tried, func(name string) bool { return !slices.Contains(h.Tried, name) })
		if keep {
			t.Name, t.Ends = had.Name, had.Ends
		}
		before := next.Tokens
		next.Tokens = append(slices.DeleteFunc(slices.Clone(before), func(o hostToken) bool { return o.Name == t.Name && o.By == t.By }), t)
		if err := note(); err != nil {
			return "", p, err
		}
		if p.SSH == "" {
			if secret, err = mintHere(t.Name, keep); err != nil {
				next.Tokens = before
			}
		} else {
			var out string
			out, err = overSSH(ctx, p.SSH, boxTokens+fmt.Sprintf(`if %t && t list | grep -q "^%[2]s  *membership  *active "; then echo kept; exit 0; fi
t revoke %[2]s >/dev/null 2>&1 || true; t mint %[2]s --role membership --expires %.0[3]fh`, keep, t.Name, defaultTokenExpiry.Hours()), nil)
			if left := new(exec.ExitError); err != nil && (!strings.HasPrefix(out, sshIsIn) || errors.As(err, &left) && left.ExitCode() > 0 && left.ExitCode() < 255) {
				next.Tokens = before // else one may have been made there
			}
			if secret = mintedToken.FindString(out); err == nil && secret == "" && !strings.HasSuffix(out, "\nkept\n") {
				err = fmt.Errorf("%s gave none", p.Name)
			}
		}
		if err == nil {
			return secret, p, nil
		}
		why = append(why, err)
	}
	return "", hostPlace{}, fmt.Errorf("no token was made: %w", errors.Join(why...))
}

func mintHere(name string, keep bool) (secret string, err error) {
	store := ownTokens()
	known, err := store.List()
	if err != nil {
		return "", err
	}
	if active := func(t accesstoken.Token) bool {
		return t.Name == name && t.StateAt(time.Now()) == accesstoken.StateActive
	}; slices.ContainsFunc(known, active) {
		if keep {
			return "", nil
		}
		if _, err := store.Revoke(name); err != nil {
			return "", err
		}
	}
	secret, _, err = store.Mint(name, accesstoken.RoleMembership, time.Now().Add(defaultTokenExpiry))
	return secret, err
}

func (r srRunner) revokeHostToken(ctx context.Context, t hostToken) error {
	if t.SSH != "" {
		_, err := overSSH(ctx, t.SSH, boxTokens+fmt.Sprintf(`said=$(t revoke %s 2>&1) || case "$said" in *"no unrevoked token"*) ;; *) echo "$said" >&2; exit 1;; esac`, t.Name), nil)
		return err
	}
	known, err := ownTokens().List()
	if err == nil && slices.ContainsFunc(known, func(k accesstoken.Token) bool { return k.Name == t.Name && !k.Revoked }) {
		_, err = ownTokens().Revoke(t.Name)
	}
	return err
}

// takesToken is whether a box lets that token in, by a page that a token for chats may not read (403) and a stranger may not either (401).
// Boxes that share their clients know one that another has just made.
func takesToken(ctx context.Context, p hostPlace, token string) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Address+usageStatusRoute, nil)
	if err != nil {
		return false
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := (&http.Transport{TLSClientConfig: proxy.PinnedTLSConfig(p.Pin), DisableKeepAlives: true}).RoundTrip(request)
	if err != nil {
		return false
	}
	_ = response.Body.Close()
	return response.StatusCode == http.StatusForbidden
}

// tunnelRuns has an address of a host lead to one here: ssh, host, from:to, and two scripts for the host. An sshd whose line has gone
// silent, as when a laptop woke up in another network, keeps the port for a quarter of an hour. So tunnelHolds notes it there, and the
// next tunnel ends it first.
const tunnelRuns = `o="-o ControlPath=none -o BatchMode=yes -o ConnectTimeout=20 -o ServerAliveInterval=15 -o ServerAliveCountMax=3"
"$1" $o -- "$2" "$4"; exec "$1" $o -o ExitOnForwardFailure=yes -R "$3" -- "$2" "$5"`

const tunnelHolds = `d=$PPID; until case "$(sshd "$d")" in *sshd*) { echo "$d"; sshd "$d"; } > "$h/tunnel";; *) [ "${d:-1}" -le 1 ];; esac; do d=$(ps -o ppid= -p "$d" | tr -d " "); done
[ "${d:-1}" -gt 1 ] || d=$PPID; while kill -0 "$d" 2>/dev/null; do sleep 15; done`

// hostTunnel is the job that has an address of the host lead to target, for as long as this machine is awake. Its name is upstream's.
func hostTunnel(host, target, from string) job {
	s, err := personsService()
	if err != nil {
		return job{}
	}
	if linux, is := s.(*systemd); is && os.Geteuid() == 0 {
		s = serversService(linux.name)
	}
	ssh, _ := exec.LookPath("ssh")
	j := job{of: s, name: "host." + plainName(host), about: "Subrouter's tunnel to " + host, words: []string{"/bin/sh", "-c", tunnelRuns, "tunnel",
		cmp.Or(ssh, "/usr/bin/ssh"), host, from + ":" + target, "sh -c " + shellQuote(hostPlacing+"letgo"), "sh -c " + shellQuote(hostPlacing+tunnelHolds)}}
	if mac, is := s.(*launchd); is {
		j.log = filepath.Join(mac.home, "Library", "Logs", j.called()+".log")
	}
	return j
}

// tunnelEnd is where a tunnel leads: to the address with TLS of a box or of this machine, where a caller shows a token. The private address
// of this machine would take whoever comes through the tunnel for somebody who sits here. A daemon without such an address gets one on
// loopback, by a new worker that cuts nobody.
func (r srRunner) tunnelEnd(ctx context.Context, all *attachedHosts, p hostPlace) (target, pin string, err error) {
	if p.SSH != "" {
		at, err := url.Parse(p.Address)
		if err != nil {
			return "", "", err
		}
		return net.JoinHostPort(at.Hostname(), cmp.Or(at.Port(), "443")), p.Pin, nil
	}
	settings, _, _, err := config.Load(daemonFolder())
	if err != nil {
		return "", "", err
	}
	if settings.PublicListen == "" {
		free, err := net.Listen("tcp", "127.0.0.1:31416")
		if err != nil {
			free, err = net.Listen("tcp", "127.0.0.1:0")
		}
		if err != nil {
			return "", "", err
		}
		settings.PublicListen = free.Addr().String()
		_ = free.Close()
		all.Opened = settings.PublicListen
		if err := errors.Join(all.save(), r.openPublic(ctx, settings.PublicListen)); err != nil {
			return "", "", err
		}
		fmt.Fprintf(r.out, "This machine's daemon has opened %s for the tunnel. It takes nobody there without a token\n", settings.PublicListen)
	}
	host, port, err := net.SplitHostPort(settings.PublicListen)
	if err != nil {
		return "", "", err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	identity, err := proxy.LoadBoxIdentity(ownFolder())
	if err != nil {
		return "", "", fmt.Errorf("this machine's daemon has not opened %s: %w", settings.PublicListen, err)
	}
	return net.JoinHostPort(host, port), identity.Fingerprint, nil
}

// openPublic changes the address with TLS of this machine, "" for none, and has a new worker go by it.
func (r srRunner) openPublic(ctx context.Context, address string) error {
	folder := daemonFolder()
	if err := changeSettings("public_listen", func(settings *config.Settings) error {
		before := *settings
		settings.PublicListen = address
		return reachable(folder, before, *settings)
	}); err != nil {
		return err
	}
	page, _, err := fetchSettings(r, ctx, false)
	if err != nil {
		return r.noDaemonPage(err)
	}
	if page.Supervisor == "" {
		return fmt.Errorf("public_listen is %s now. %s", cmp.Or(address, "empty"), nextWorker(page, r.programOrSubrouter()))
	}
	return askSupervisor(ctx, page.Supervisor, http.MethodPost, "upgrade", nil, nil)
}

func (r srRunner) detachHost(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return r.usageError("host detach")
	}
	all, err := readHosts()
	if err != nil {
		return err
	}
	h, known := all.find(args[0])
	tunnel := hostTunnel(h.Host, "", "")
	if !known && !tunnel.installed() {
		fmt.Fprintf(r.out, "%s is not attached\n", h.Host)
		return nil
	}
	// The tokens first: whatever stays there then opens nothing.
	var left []error
	h.Tokens = slices.DeleteFunc(h.Tokens, func(t hostToken) bool {
		err := r.revokeHostToken(ctx, t)
		if err != nil {
			left = append(left, fmt.Errorf("its token %s is still good at %s until %s: %w", t.Name, cmp.Or(t.By, thisMachine), t.Ends.Local().Format("Jan 2"), err))
		}
		return err == nil
	})
	if err := tunnel.stop(); err != nil {
		left = append(left, fmt.Errorf("the tunnel: %w", err))
	}
	all.forget(h.Host)
	there, err := overSSH(ctx, h.Host, hostPlacing+hostRemoval, nil)
	if err != nil && h.Gone && didNotAnswer(err) {
		fmt.Fprintf(r.out, "%s does not answer this time either, and is forgotten. What lies there opens nothing: ~/.local/share/subrouter-host, and the job that starts it\n", h.Host)
	} else if err != nil {
		h.Gone = didNotAnswer(err)
		left = append(left, fmt.Errorf("the relay and the program are still there: %w", err))
	}
	if through := func(h attachedHost) bool { return h.Route != routeDirect }; all.Opened != "" && !slices.ContainsFunc(all.Hosts, through) {
		if err := r.closeOpened(ctx, all.Opened); err != nil {
			left = append(left, fmt.Errorf("%s stays open here: %w", all.Opened, err))
		} else {
			all.Opened = ""
		}
	}
	if len(left) > 0 {
		again := "The same command again goes on"
		if h.Gone {
			again += ", or forgets the machine if it does not answer then either"
		}
		return errors.Join(fmt.Errorf("%s is detached in part. %s:\n%w", h.Host, again, errors.Join(left...)), all.keep(h))
	}
	fmt.Fprintf(r.out, "Detached %s\n", h.Host)
	for _, note := range said(there, "note") {
		fmt.Fprintln(r.out, note)
	}
	return all.save()
}

// closeOpened takes back what attach had opened here for tunnels, unless somebody has set another address since.
func (r srRunner) closeOpened(ctx context.Context, address string) error {
	settings, _, _, err := config.Load(daemonFolder())
	if err != nil || settings.PublicListen != address {
		return err
	}
	return r.openPublic(ctx, "")
}

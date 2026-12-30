//go:build !windows

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// pretendSSH is an ssh to machines that are folders here. Beside it lie HOST.env, the environment of a login there, HOST.says, what ssh
// itself says of one that it does not get into, and HOST.breaks: at which call from now on the line breaks, and whether before or after
// the command there was carried out, or that ssh is killed then. asked has each command line.
func pretendSSH(args []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	folder, dash := filepath.Dir(self), slices.Index(args, "--")
	asked, err := os.OpenFile(filepath.Join(folder, "asked"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil || dash < 0 {
		return fmt.Errorf("ssh %q: %v", args, err)
	}
	_, _ = fmt.Fprintf(asked, "%q\n", args)
	host := args[dash+1]
	if i := slices.Index(args, "-R"); i >= 0 {
		return pretendTunnel(args[i+1])
	}
	environment, err := os.ReadFile(filepath.Join(folder, host+".env"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "ssh: Could not resolve hostname", host)
		os.Exit(255)
	}
	if says, err := os.ReadFile(filepath.Join(folder, host+".says")); err == nil {
		_, _ = os.Stderr.Write(says)
		os.Exit(255)
	}
	left, when := 0, ""
	if said, err := os.ReadFile(filepath.Join(folder, host+".breaks")); err == nil {
		_, _ = fmt.Sscan(string(said), &left, &when)
		_ = os.WriteFile(filepath.Join(folder, host+".breaks"), fmt.Appendln(nil, left-1, when), 0o600)
	}
	if left == 1 && when == "before" {
		os.Exit(255)
	}
	if i := slices.IndexFunc(args[:dash], func(arg string) bool { return strings.HasPrefix(arg, "LocalCommand=") }); i >= 0 {
		in := exec.Command("/bin/sh", "-c", strings.TrimPrefix(args[i], "LocalCommand="))
		in.Stdout = os.Stdout
		_ = in.Run()
	}
	command := exec.Command("/bin/sh", "-c", args[dash+2])
	command.Env, command.Dir = strings.Split(strings.TrimSpace(string(environment)), "\n"), filepath.Dir(folder)
	command.Stdin, command.Stderr, command.SysProcAttr = os.Stdin, os.Stderr, &syscall.SysProcAttr{Setpgid: true}
	out, err := command.Output()
	_ = syscall.Kill(-command.Process.Pid, syscall.SIGHUP) // what the line takes with it
	if left == 1 {
		if when == "killed" {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		os.Exit(255)
	}
	_, _ = os.Stdout.Write(out)
	if failed := new(exec.ExitError); errors.As(err, &failed) {
		os.Exit(failed.ExitCode())
	}
	return err
}

// pretendTunnel is ssh -N -R from:to, between two machines that have one loopback here.
func pretendTunnel(ways string) error {
	parts := strings.SplitN(ways, ":", 3)
	from, err := net.Listen("tcp", parts[0]+":"+parts[1])
	if err != nil {
		return err
	}
	for {
		came, err := from.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer came.Close()
			goes, err := net.Dial("tcp", parts[2])
			if err != nil {
				return
			}
			defer goes.Close()
			go func() { _, _ = io.Copy(goes, came); _ = goes.(*net.TCPConn).CloseWrite() }()
			_, _ = io.Copy(came, goes)
		}()
	}
}

// hosting is somebody's machine with one box, and a machine that it reaches by ssh and that has nothing of ours, and no systemd.
type hosting struct {
	*testing.T
	folder, port string
	tokens       accesstoken.Store // of the box
	box          func(name string, shares bool) string
}

func newHosting(t *testing.T) *hosting {
	t.Helper()
	folder := claudeSocketTestDir(t)
	m := &hosting{T: t, folder: folder}
	bin := filepath.Join(folder, "bin")
	boxes, host := filepath.Join(folder, "box"), filepath.Join(folder, "host")
	putFile(t, config.PathIn(filepath.Join(boxes, ".subrouter")), "{}")
	m.tokens = accesstoken.Store{Path: accesstoken.PathIn(filepath.Join(boxes, ".subrouter"))}
	for _, one := range []string{bin, host, filepath.Join(boxes, ".local", "bin")} {
		if err := os.MkdirAll(one, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	buildOf(t, filepath.Join(boxes, ".local", "bin", "subrouter"), "v9.9.1", "", "")
	buildOf(t, filepath.Join(bin, "ssh"), "v9.9.1", "ssh", "")
	buildOf(t, filepath.Join(folder, "build"), "v9.9.1", "", "")
	none := filepath.Join(folder, "none") // no systemd takes a job on this host
	for _, name := range []string{"systemctl", "launchctl", "loginctl"} {
		putFile(t, filepath.Join(none, name), "#!/bin/sh\nexit 1\n")
		if err := os.Chmod(filepath.Join(none, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, home := range map[string]string{"box": boxes, "me@host": host} {
		putFile(t, filepath.Join(bin, name+".env"), "HOME="+home+"\nPATH="+none+":/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin\nTMPDIR="+folder)
	}
	// box is the record of one, whose daemon is there as far as attach and a relay ask it: it goes by the tokens that the real command makes
	// for the box of that name, and one that shares no clients by none.
	m.box = func(name string, shares bool) string {
		identity, err := proxy.LoadOrCreateBoxIdentity(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		box := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == usageStatusRoute {
				good := shares && m.good(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
				w.WriteHeader(map[bool]int{true: http.StatusForbidden, false: http.StatusUnauthorized}[good])
			}
		}))
		box.TLS = &tls.Config{Certificates: []tls.Certificate{identity.Certificate}}
		box.StartTLS()
		t.Cleanup(box.Close)
		return fmt.Sprintf(`{"name":%q,"address":%q,"pin":%q,"token":"srk_x"}`, name, box.URL, identity.Fingerprint)
	}
	configMachine(t, `{"boxes":[`+m.box("box", true)+`]}`)
	page := fetchSettings
	t.Cleanup(func() { fetchSettings = page })
	fetchSettings = func(srRunner, context.Context, bool) (proxy.SettingsReport, bool, error) {
		return proxy.SettingsReport{}, false, errors.New("no daemon runs here")
	}
	_, m.port, _ = net.SplitHostPort(reserveSupervisorAddress(t))
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Cleanup(func() { // no process of a test stays, and its context has ended by now
		if _, process := m.relay(); process != "" {
			if pid, err := strconv.Atoi(process); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return m
}

func (m *hosting) good(secret string) bool {
	known, _ := m.tokens.List()
	return slices.ContainsFunc(known, func(t accesstoken.Token) bool {
		return t.Hash == accesstoken.HashSecret(secret) && t.StateAt(time.Now()) == accesstoken.StateActive && t.Role == accesstoken.RoleMembership
	})
}

func (m *hosting) sr(words ...string) (string, error) {
	var out bytes.Buffer
	r := srRunner{program: "sr", in: strings.NewReader(""), out: &out, errOut: &out}
	err := r.run(m.Context(), append([]string{"host"}, words...))
	return out.String(), err
}

func (m *hosting) attach() (string, error) {
	return m.sr("attach", "me@host", "--port", m.port, "--version", filepath.Join(m.folder, "build"))
}

func (m *hosting) breaks(host string, call int, when string) {
	putFile(m.T, filepath.Join(m.folder, "bin", host+".breaks"), fmt.Sprintln(call, when))
}

// relay is the secret that the host has, and the process of its relay, both "" where there is none.
func (m *hosting) relay() (secret, process string) {
	at := filepath.Join(m.folder, "host", ".local", "share", "subrouter-host")
	body, _ := os.ReadFile(filepath.Join(at, "token"))
	pid, _ := os.ReadFile(filepath.Join(at, "pid"))
	return strings.TrimSpace(string(body)), strings.TrimSpace(string(pid))
}

func (m *hosting) uses(when string) {
	m.Helper()
	secret, process := m.relay()
	known, _ := m.tokens.List()
	active := slices.DeleteFunc(known, func(t accesstoken.Token) bool { return t.StateAt(time.Now()) != accesstoken.StateActive })
	if !m.good(secret) || len(active) != 1 || !serverHealthy(m.Context(), http.DefaultClient, "http://127.0.0.1:"+m.port) {
		m.Errorf("%s: the token of the host is good: %t, %d are active at the box, and its relay is %q", when, m.good(secret), len(active), process)
	}
}

// nothingLeft is that of attach nothing is there any more: no file, no process, no token, no record.
func (m *hosting) nothingLeft(when string) {
	m.Helper()
	var files []string
	_ = filepath.WalkDir(filepath.Join(m.folder, "host"), func(path string, entry os.DirEntry, _ error) error {
		if entry != nil && !entry.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	known, _ := m.tokens.List()
	still := slices.ContainsFunc(known, func(t accesstoken.Token) bool { return !t.Revoked })
	eventually(m.T, "the relay is gone "+when, func() bool { return !serverHealthy(m.Context(), http.DefaultClient, "http://127.0.0.1:"+m.port) })
	if all, err := readHosts(); len(files) > 0 || still || len(all.Hosts) > 0 || err != nil {
		m.Errorf("%s there are still %q, a good token: %t, and here %+v (%v)", when, files, still, all, err)
	}
}

// attach over a line that breaks at each of its calls, before and after the command there was carried out: the same command goes on and
// ends with one good token and a relay that has it, and detach clears away what a half had left. A host that has it all notices nothing
// of the same command once more. No token stands in a command line, in what is printed or in the record here.
func TestAHostIsAttachedOverALineThatBreaks(t *testing.T) {
	m := newHosting(t)
	if said, err := m.attach(); err != nil || !strings.Contains(said, "me@host now uses box directly") {
		t.Fatalf("%v\n%s", err, said)
	}
	m.uses("at once")
	secret, process := m.relay()
	said, err := m.attach()
	if again, same := m.relay(); err != nil || again != secret || same != process || strings.Contains(said, "Putting") {
		t.Errorf("the same command once more (%v) changes the token: %t, the relay: %t\n%s", err, again != secret, same != process, said)
	}
	if said, err := m.sr("status"); err != nil || !strings.Contains(said, "me@host: box directly\n  sr:      v9.9.1\n  pool:    ok\n  token:   host-me-host.") {
		t.Errorf("%v\n%s", err, said)
	}
	secrets := []string{secret}
	if said, err := m.sr("detach", "me@host"); err != nil || said != "Detached me@host\n" {
		t.Errorf("%v\n%s", err, said)
	}
	m.nothingLeft("after detach")
	if m.good(secret) {
		t.Error("the token of a host that was detached is still good")
	}
	type broken struct {
		host, when string
		call       int
	}
	cases := []broken{{"box", "after", 1}, {"box", "killed", 1}, {"me@host", "after", 3}, {"me@host", "before", 3}, {"box", "before", 1}, {"me@host", "before", 1}, {"me@host", "after", 1}, {"me@host", "before", 2}, {"me@host", "after", 2}}
	if testing.Short() {
		cases = cases[:1]
	}
	for _, c := range cases {
		when := fmt.Sprintf("the line to %s broke %s call %d", c.host, c.when, c.call)
		m.breaks(c.host, c.call, c.when)
		if said, err := m.attach(); err == nil {
			t.Errorf("%s, and attach ends well\n%s", when, said)
		}
		half, _ := m.relay()
		if said, err := m.sr("detach", "me@host"); err != nil {
			t.Errorf("%s, and detach: %v\n%s", when, err, said)
		}
		m.nothingLeft(when + ", and after detach")
		m.breaks(c.host, c.call, c.when)
		_, _ = m.attach()
		if said, err := m.attach(); err != nil {
			t.Errorf("%s, and the same command again: %v\n%s", when, err, said)
		}
		m.uses(when + ", and it was given again")
		whole, _ := m.relay()
		secrets = append(secrets, half, whole)
		if said, err := m.sr("detach", "me@host"); err != nil {
			t.Errorf("%v\n%s", err, said)
		}
	}
	m.nothingLeft("in the end")
	asked, _ := os.ReadFile(filepath.Join(m.folder, "bin", "asked"))
	for _, secret := range secrets {
		if secret != "" && (bytes.Contains(asked, []byte(secret)) || strings.Contains(said, secret)) {
			t.Error("a token stands in a command line of ssh, or on the screen")
		}
	}
	if regexp.MustCompile(`srk_[0-9a-f]{20}`).Match(asked) {
		t.Error("something like a token stands in a command line of ssh")
	}
}

// The token is made anew before it ends: the relay goes on without a break, takes the new one by itself, and only then is the old one
// ended (on 2026-12-30 a host answered no turn for as long as one was running).
func TestAHostNoticesNothingOfANewToken(t *testing.T) {
	m := newHosting(t)
	if said, err := m.attach(); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	before, process := m.relay()
	all, err := readHosts()
	if err != nil {
		t.Fatal(err)
	}
	all.Hosts[0].Tokens[0].Ends = time.Now().Add(5 * 24 * time.Hour)
	if err := all.save(); err != nil {
		t.Fatal(err)
	}
	m.breaks("me@host", 2, "before") // while the new one is on its way
	if said, err := m.attach(); err == nil || !m.good(before) {
		t.Errorf("the line broke (%v), and the token that the host has is good: %t\n%s", err, m.good(before), said)
	}
	if said, err := m.attach(); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	m.uses("with a new token")
	if after, same := m.relay(); after == before || same != process {
		t.Errorf("the token is another one: %t. The relay was %s and is %s", after != before, process, same)
	}
	eventually(t, "the relay shows the new token", func() bool {
		log, _ := os.ReadFile(filepath.Join(m.folder, "host", ".local", "share", "subrouter-host", "log"))
		return strings.Contains(string(log), "has a new one")
	})
	if said, err := m.sr("detach", "me@host"); err != nil {
		t.Errorf("%v\n%s", err, said)
	}
	m.nothingLeft("after detach")
}

// After a restart of a machine where nobody starts the relay, sr claude does, and does not send its owner to sr setup.
func TestSRClaudeStartsTheRelayOfAnAttachedMachine(t *testing.T) {
	m := newHosting(t)
	if said, err := m.attach(); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	_, process := m.relay()
	pid, _ := strconv.Atoi(process)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the relay is gone", func() bool { return !serverHealthy(m.Context(), http.DefaultClient, "http://127.0.0.1:"+m.port) })
	t.Setenv("HOME", filepath.Join(m.folder, "host"))
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:"+m.port)
	writeRecordingClaudeCLI(t)
	var said bytes.Buffer
	if err := (srRunner{program: "sr", in: strings.NewReader(""), out: &said, errOut: &said}).claude(t.Context(), []string{"-p", "hi"}); err != nil {
		t.Errorf("%v\n%s", err, &said)
	}
	m.uses("after sr claude")
}

// What a person meets who did something wrong, each heard on 2026-12-30: one line says what it is and what to do, and nothing is left
// behind or promised.
func TestAttachSaysWhatIsWrong(t *testing.T) {
	m := newHosting(t)
	silent, err := net.Listen("tcp", "127.0.0.1:"+m.port) // takes each call, and says nothing
	if err != nil {
		t.Fatal(err)
	}
	said, err := m.attach()
	_ = silent.Close()
	if err == nil || !strings.Contains(err.Error(), "me@host has 127.0.0.1:"+m.port+" already") {
		t.Errorf("another program has the port: %v\n%s", err, said)
	}
	m.nothingLeft("where another program has the port")
	const changed = "@@@@@@@@@@@@@@@@\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\n@@@@@@@@@@@@@@@@\nOffending ED25519 key in /home/me/.ssh/known_hosts:8\n" +
		"  remove with:\n  ssh-keygen -f '/home/me/.ssh/known_hosts' -R 'host'\nHost key for host has changed and you have requested strict checking.\nHost key verification failed.\n"
	for says, want := range map[string]string{
		changed:                           "the key of me@host is another one than this machine knows, so nothing was sent there. If you expected that, as after a new installation: ssh-keygen -f '/home/me/.ssh/known_hosts' -R 'host', and then once by hand: ssh me@host",
		"Host key verification failed.\n": "does not know the key of me@host yet, so nothing was sent there",
		"me@host: Permission denied (publickey).\n": "me@host lets nobody in without a question",
		"ssh: Could not resolve hostname host\n":    "me@host does not answer over ssh: ssh: Could not resolve hostname host",
	} {
		putFile(t, filepath.Join(m.folder, "bin", "me@host.says"), says)
		if said, err := m.attach(); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(said+err.Error(), "@@@") || strings.Contains(err.Error(), "\n") {
			t.Errorf("ssh says %q, and attach %v\n%s", says, err, said)
		}
	}
	_ = os.Remove(filepath.Join(m.folder, "bin", "me@host.says"))
	putFile(t, filepath.Join(m.folder, "bin", "box.says"), "Connection timed out\n")
	if said, err := m.attach(); err == nil || !strings.Contains(err.Error(), "no token was made") {
		t.Errorf("no box gives a token: %v\n%s", err, said)
	}
	if said, err := m.sr("status"); err != nil || !strings.Contains(said, "token:   it has none") {
		t.Errorf("no token was made: %v\n%s", err, said)
	}
	if said, err := m.sr("detach", "me@host"); err != nil {
		t.Errorf("%v\n%s", err, said)
	}
	m.nothingLeft("in the end")
}

// A host that is gone for good is not kept for ever, and its token ends at once. A box that cannot be asked to end one keeps the record,
// since the token is still good.
func TestAHostThatDoesNotAnswerIsDetached(t *testing.T) {
	m := newHosting(t)
	if said, err := m.attach(); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	secret, _ := m.relay()
	away := func(host string, is bool) {
		t.Helper()
		file := filepath.Join(m.folder, "bin", host+".env")
		if err := os.Rename(file+map[bool]string{false: ".away"}[is], file+map[bool]string{true: ".away"}[is]); err != nil {
			t.Fatal(err)
		}
	}
	away("box", true)
	if said, err := m.sr("detach", "me@host"); err == nil || !strings.Contains(err.Error(), "still good at box") {
		t.Errorf("the box could not be asked, and detach says %v\n%s", err, said)
	}
	away("box", false)
	away("me@host", true)
	if !m.good(secret) {
		t.Fatal("this shows nothing: the token has ended")
	}
	if said, err := m.sr("detach", "me@host"); err != nil && strings.Contains(err.Error(), "still good") || m.good(secret) {
		t.Errorf("its token is good: %t, and detach says %v\n%s", m.good(secret), err, said)
	}
	if said, err := m.sr("status"); err != nil || strings.Contains(said, "me@host:") && !strings.Contains(said, "does not answer") {
		t.Errorf("%v\n%s", err, said)
	}
	_, _ = m.sr("detach", "me@host")
	if all, _ := readHosts(); len(all.Hosts) > 0 {
		t.Errorf("a host that is gone for good stays in the list: %+v", all)
	}
}

// A relay shows one token to all of its boxes, so it goes only to those that take it: the one that made it, and those that share their
// clients with that one.
func TestAHostGoesToTheBoxesThatTakeItsToken(t *testing.T) {
	m := newHosting(t)
	putFile(t, config.PathIn(os.Getenv("SUBROUTER_STATE_DIR")), `{"boxes":[`+strings.Join([]string{m.box("box", true), m.box("shares", true), m.box("alone", false)}, ",")+`]}`)
	if said, err := m.attach(); err != nil || !strings.Contains(said, "now uses box and shares directly") {
		t.Errorf("%v\n%s", err, said)
	}
	secret, _ := m.relay()
	if _, err := m.attach(); err != nil {
		t.Error(err)
	}
	if same, _ := m.relay(); same != secret {
		t.Error("the same command makes a new token each time, since one box takes none")
	}
	// Another address of the second box, which its certificate tells. It goes first, and in the place of the one that is known here.
	settings, _, _ := config.Read(os.Getenv("SUBROUTER_STATE_DIR"))
	other := strings.Replace(settings.Boxes[1].Address, "127.0.0.1", "localhost", 1)
	places, _, err := srRunner{}.hostPlaces(t.Context(), []string{other})
	if err != nil || len(places) != 3 || places[0].Name != "shares" || places[0].Address != other {
		t.Errorf("--url %s is taken for %+v (%v)", other, places, err)
	}
}

// In cmux each workspace on an attached host has a pill that says how its pool stands, as with upstream's sr, and none once nobody looks.
func TestCmuxSaysHowAHostStands(t *testing.T) {
	m := newHosting(t)
	if said, err := m.attach(); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	cmux, asked := filepath.Join(m.folder, "bin", "cmux"), filepath.Join(m.folder, "cmux-asked")
	putFile(t, cmux, `#!/bin/sh
case "$1 $2" in
"list-windows --json") echo '[{"index":0,"id":"w1"},{"index":1,"id":"w2"}]';;
"workspace list") case "$*" in *w1) echo '{"workspaces":[{"id":"here","remote":{"destination":"HOST"}},{"id":"mine"}]}';; *) echo '[{"id":"other","remote":{"destination":"me@elsewhere"}}]';; esac;;
*) echo "$*" >> '`+asked+`'; sleep 0.5;; # so that the watch ends while a pill is being set
esac
`)
	if err := os.Chmod(cmux, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CMUX_WORKSPACE_ID", "mine")
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- (srRunner{program: "sr", out: io.Discard, errOut: io.Discard}).hostWatch(ctx, nil) }()
	says := func() string { body, _ := os.ReadFile(asked); return string(body) }
	eventually(t, "cmux hears of the host", func() bool { return says() != "" })
	stop()
	if err := <-ended; err != nil || says() != "set-status sr-pool box ✓ --workspace here --window w1 --color #34C759\nclear-status sr-pool --workspace here --window w1\n" {
		t.Errorf("%v, and cmux was told\n%s", err, says())
	}
}

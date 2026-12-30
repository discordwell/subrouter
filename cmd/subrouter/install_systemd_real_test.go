//go:build linux

package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
)

// newcomer is somebody's Linux machine: a home folder, the program beside it, and a systemd of their own that nobody else uses.
type newcomer struct {
	home, program, listen string
	env                   []string
}

// newNewcomer skips the test where this user may start no systemd.
func newNewcomer(t *testing.T) newcomer {
	t.Helper()
	folder, err := os.MkdirTemp("", "sd") // the path of a socket has to be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(folder) })
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	free.Close()
	n := newcomer{home: filepath.Join(folder, "home"), listen: free.Addr().String()}
	run := filepath.Join(folder, "run")
	for _, dir := range []string{n.home, run} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	putFile(t, config.PathIn(filepath.Join(n.home, ".subrouter")), `{"listen":"`+n.listen+`"}`)
	// The one thing that differs from a person's machine: this home is in /tmp, of which the service would have a folder of its own.
	putFile(t, userSystemdUnitPath(n.home)+".d/test.conf", "[Service]\nPrivateTmp=false\nReadWritePaths=/tmp\n")
	n.program = buildOf(t, filepath.Join(folder, "subrouter"), "v9.9.1", "", "")
	// loginctl would change the account of whoever runs this.
	putFile(t, filepath.Join(folder, "bin", "loginctl"), "#!/bin/sh\necho \"$*\" >> '"+filepath.Join(folder, "asked-loginctl")+"'\n")
	if err := os.Chmod(filepath.Join(folder, "bin", "loginctl"), 0o755); err != nil {
		t.Fatal(err)
	}
	n.env = []string{"HOME=" + n.home, "XDG_RUNTIME_DIR=" + run, "PATH=" + filepath.Join(folder, "bin") + ":" + os.Getenv("PATH"),
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1"} // no provider is asked
	unit := "subrouter-test-" + filepath.Base(folder)
	begin := append([]string{"--user", "--quiet", "--collect", "--unit", unit, "-p", "Delegate=yes", "-p", "Type=notify", "-p", "NotifyAccess=all",
		"/usr/bin/env", "-i"}, append(n.env, "/bin/sh", "-c", `exec env NOTIFY_SOCKET="$0" /lib/systemd/systemd --user --unit=basic.target`, "${NOTIFY_SOCKET}")...)
	if said, err := exec.Command("systemd-run", begin...).CombinedOutput(); err != nil {
		t.Skipf("this user may start no systemd: %v %s", err, said)
	}
	t.Cleanup(func() { _ = exec.Command("systemctl", "--user", "stop", unit).Run() })
	return n
}

func (n newcomer) run(program string, words ...string) (string, error) {
	command := exec.Command(program, words...)
	command.Env, command.Dir = n.env, n.home
	said, err := command.CombinedOutput()
	return string(said), err
}

// setUp has the machine serve with an account of a provider that answers everybody.
func (n newcomer) setUp(t *testing.T) {
	t.Helper()
	if err := (agentclaude.Store{Dir: filepath.Join(n.home, ".subrouter", "codex")}).ImportProfileCredential("harbor", agentclaude.CredentialInfo{AccessToken: "access-harbor", RefreshToken: "refresh-harbor",
		ExpiresAt: time.Now().Add(20 * 24 * time.Hour).UnixMilli(), Scopes: []string{"user:inference"}, SubscriptionType: "max"}); err != nil {
		t.Fatal(err)
	}
	putFile(t, userSystemdUnitPath(n.home), "[Service]\nExecStart=/x serve --claude-upstream "+friendlyProvider(t).URL+" --fetch-usage=false\n[Install]\nWantedBy=default.target\n")
	if said, err := n.run(n.program, "setup", "--yes", "--no-config"); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
}

// 2026-12-29, found in the review: a new Linux machine had a service that systemd could not start, since its file named one that
// setup no longer wrote, and running setup again changed nothing.
func TestSystemdStartsWhatSetupInstalls(t *testing.T) {
	for name, before := range map[string]string{
		"a new machine":                    "",
		"a service file that cannot start": "[Service]\nExecStart=/bin/true --cloud-config /nowhere/cloud.json\nBindReadOnlyPaths=\"/nowhere/cloud.json\"\nRestart=on-failure\n[Install]\nWantedBy=default.target\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newNewcomer(t)
			if before != "" {
				putFile(t, userSystemdUnitPath(n.home), before)
			}
			began := time.Now()
			said, err := n.run(n.program, "setup", "--yes", "--no-config")
			if err != nil || !serverHealthy(t.Context(), http.DefaultClient, "http://"+n.listen) {
				state, _ := n.run("systemctl", "--user", "show", defaultSystemdServiceName, "-p", "ActiveState,Result,ExecMainStatus,NRestarts")
				t.Errorf("after %s: %v\n%s\n%s", time.Since(began).Round(time.Second), err, said, state)
			}
			if asked, _ := os.ReadFile(filepath.Join(filepath.Dir(n.home), "asked-loginctl")); string(asked) != "enable-linger\n" {
				t.Errorf("the daemon ends with the last login of its person: loginctl was asked %q", asked)
			}
		})
	}
}

// --no-install puts nothing in place: it starts the daemon that is there, and where there is none it says so and changes nothing.
func TestSetupWithNoInstallStartsWhatIsThere(t *testing.T) {
	n := newNewcomer(t)
	if said, err := n.run(n.program, "setup", "--yes", "--no-config", "--no-install"); err == nil || !strings.Contains(said, "Nothing was changed") {
		t.Errorf("with nothing installed: %v\n%s", err, said)
	}
	if _, err := os.Stat(userSystemdUnitPath(n.home)); err == nil {
		t.Error("a service was installed")
	}
	if said, err := n.run(n.program, "setup", "--yes", "--no-config"); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	installed := filepath.Join(n.home, ".local", "bin", "subrouter")
	before, _ := os.Stat(installed)
	if said, err := n.run("systemctl", "--user", "stop", defaultSystemdServiceName); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	newer := buildOf(t, n.program+"-newer", "v9.9.2", "", "")
	said, err := n.run(newer, "setup", "--yes", "--no-config", "--no-install")
	if after, _ := os.Stat(installed); err != nil || !serverHealthy(t.Context(), http.DefaultClient, "http://"+n.listen) || !os.SameFile(before, after) {
		t.Errorf("the daemon that is installed does not run, or another one was put in its place: %v\n%s", err, said)
	}
}

// serverMachine is a Linux machine on which somebody is root: its /etc, /var and /usr/local are the test's own, and what would change
// more than files is written down.
type serverMachine struct {
	folder string
	env    []string
}

// newServerMachine skips the test where nobody gets a machine of their own.
func newServerMachine(t *testing.T) serverMachine {
	t.Helper()
	folder, err := os.MkdirTemp("/tmp", "server")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(folder) })
	for _, name := range []string{"systemctl", "getent", "id", "groupadd", "useradd", "chown"} {
		path := filepath.Join(folder, "bin", name)
		putFile(t, path, "#!/bin/sh\necho \""+name+" $*\" >> '"+folder+"/asked'\n")
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"etc", "var", "usr"} {
		if err := os.Mkdir(filepath.Join(folder, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if said, err := exec.Command("unshare", "-rm", "mount", "--bind", filepath.Join(folder, "etc"), "/etc").CombinedOutput(); err != nil {
		t.Skipf("this machine gives nobody a machine of their own: %v %s", err, said)
	}
	buildOf(t, filepath.Join(folder, "sr"), "v9.9.1", "", "")
	return serverMachine{folder: folder}
}

// root types sr there, and gets what it said and what the machine was asked for meanwhile.
func (s serverMachine) root(words ...string) (said string, asked []string, err error) {
	_ = os.Remove(filepath.Join(s.folder, "asked"))
	command := exec.Command("unshare", append([]string{"-rm", "/bin/sh", "-c",
		`mount --bind "$0/etc" /etc && mount --bind "$0/var" /var && mount --bind "$0/usr" /usr/local && PATH="$0/bin" exec "$0/sr" "$@"`, s.folder}, words...)...)
	command.Env, command.Dir = append([]string{"HOME=/root", "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}, s.env...), "/"
	out, err := command.CombinedOutput()
	calls, _ := os.ReadFile(filepath.Join(s.folder, "asked"))
	return string(out), strings.Split(strings.TrimSpace(string(calls)), "\n"), err
}

// 2026-12-29, found in the review: an install with another word for serve closed the socket too, and each turn that came while the old
// answers ended was reset. They wait in an open one. Another address is opened by a new start of the socket and by nothing else, and
// only while no daemon has it.
func TestAServersInstallClosesItsSocketForAnotherAddressAlone(t *testing.T) {
	t.Parallel()
	server := newServerMachine(t)
	if said, _, err := server.root("install-systemd"); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	for _, c := range []struct{ words, asks []string }{
		{[]string{"--extra-args", "--fetch-usage=false"}, []string{"systemctl restart subrouter"}},
		{nil, []string{"systemctl restart subrouter"}},
		{[]string{"--addr", "127.0.0.1:4000"}, []string{"systemctl stop subrouter", "systemctl restart subrouter.socket", "systemctl restart subrouter"}},
	} {
		said, asked, err := server.root(append([]string{"install-systemd"}, c.words...)...)
		asked = slices.DeleteFunc(asked, func(call string) bool {
			return !strings.HasPrefix(call, "systemctl stop ") && !strings.HasPrefix(call, "systemctl restart ")
		})
		if err != nil || !slices.Equal(asked, c.asks) {
			t.Errorf("install-systemd %q (%v) asked for\n%q, want\n%q\n%s", c.words, err, asked, c.asks, said)
		}
	}
}

// 2026-12-29, found in the review: sr setup wrote the service anew without the lines that its person had added, such as the proxy of their
// firm, and said nothing. What an older build wrote there goes all the same: one of its lines kept the service from starting.
func TestSetupKeepsWhatAPersonAddedToTheirService(t *testing.T) {
	t.Parallel()
	s := newStranger(t)
	for _, name := range []string{"systemctl", "loginctl"} {
		if err := os.WriteFile(filepath.Join(s.bin, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.daemon(t, "")
	const path = ".config/systemd/user/subrouter.service"
	theirs := []string{"After=vpn.service", "Environment=HTTPS_PROXY=http://proxy.example:3128", `Environment="SUBROUTER_IDENTITY_ACCOUNT=me" "NOTE=a b"`, "# a slow disk", "RestartSec=30", "ReadWritePaths=/srv/said", "LimitNOFILE=9999"}
	s.put(t, path, strings.ReplaceAll(`[Unit]
Description=Subrouter local credential proxy
After=network-online.target
After=vpn.service
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
Type=simple
Environment="HOME=HERE"
Environment=HTTPS_PROXY=http://proxy.example:3128
Environment="SUBROUTER_IDENTITY_ACCOUNT=me" "NOTE=a b"
ExecStart="HERE/.local/bin/subrouter" serve --addr 127.0.0.1:31415 --cloud-config "HERE/.config/subrouter/cloud.json" --sr-switch-interval 0 \
  --shutdown-timeout 3m
# a slow disk
RestartSec=30
ReadWritePaths="HERE/.subrouter" "HERE/.config/subrouter" "-HERE/.codex-accounts"
ReadWritePaths=/srv/said
BindReadOnlyPaths="HERE/.config/subrouter/cloud.json"
LimitNOFILE=9999

[Install]
WantedBy=default.target
`, "HERE", s.home))
	setup := func() string {
		t.Helper()
		if said, err := s.sr("setup", "--yes", "--no-config"); err != nil {
			t.Fatalf("%v\n%s", err, said)
		}
		return s.file(path)
	}
	unit := setup()
	for _, line := range append(theirs, "Restart=on-failure") {
		if !strings.Contains(unit, "\n"+line+"\n") {
			t.Errorf("setup drops %s", line)
		}
	}
	for _, old := range []string{"StartLimitBurst", "BindReadOnlyPaths", "--addr", ".config/subrouter\""} {
		if strings.Contains(unit, old) {
			t.Errorf("setup leaves %s of the build before", old)
		}
	}
	// systemd takes the last one that it reads.
	if !strings.Contains(unit, "--shutdown-timeout 3m") || strings.LastIndex(unit, "RestartSec=30") < strings.LastIndex(unit, "RestartSec=3\n") {
		t.Error("what a person changed does not count")
	}
	if t.Failed() {
		t.Log(unit)
	}
	unit = strings.Replace(unit, "Type=simple\n", "Type=simple\nNice=5\n", 1)
	s.put(t, path, unit)
	if now := setup(); now != unit {
		t.Errorf("a file that has all of ours, and a line of a person, becomes\n%s", now)
	}
}

// 2026-12-29, found in the review: beside a server's service setup had somebody sign in to a folder where its daemon never looks, and
// said so after three minutes, as an answer that did not come in time. doctor counted those logins.
func TestSetupBesideAServersServiceNamesTheCommandForIt(t *testing.T) {
	ownHome(t)
	isolateCloudConfig(t)
	useTempSystemdEtc(t)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/usage-status") {
			_, _ = io.WriteString(w, `[{"id":"codex-owner-1","provider":"codex"}]`)
		} else if !strings.HasSuffix(r.URL.Path, "/health") {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon.URL+"/v1")
	putFile(t, serverUnitPath(defaultSystemdServiceName, "service"), "[Service]\nUser=router\n")
	putFile(t, serverUnitPath(defaultSystemdServiceName, "socket"), "[Socket]\nListenStream="+strings.TrimPrefix(daemon.URL, "http://")+"\n")
	clients := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(clients, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", clients+":/usr/bin:/bin")
	plantLocalClaudeProfile(t, "work") // which the server never sees
	var out bytes.Buffer
	r := srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: &out, errOut: &out}
	if err := r.setup(t.Context(), []string{"--plan"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"subrouter.service", systemdServiceHome, "Claude Code stays as it is", "sudo -H -u router ", "/sr claude addr", "have Codex answer"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("setup does not say %q:\n%s", want, &out)
		}
	}
	out.Reset()
	if _ = runDoctor(t.Context(), accounts.DefaultCodexStore(), &out); !strings.Contains(out.String(), "1 for Codex") || strings.Contains(out.String(), "for Claude Code") {
		t.Errorf("doctor counts other logins than those of the daemon:\n%s", &out)
	}
}

// 2026-12-29, found in the review: a slip in --extra-args was installed with "Started", and the journal alone said that a guard or an
// address was not there. What a build before knew stands in the file of a server that is brought up to date, and stops nothing.
func TestAServersInstallRefusesASlipInWhatServeIsTold(t *testing.T) {
	t.Parallel()
	server := newServerMachine(t)
	said, _, err := server.root("install-systemd", "--extra-args", "--public-adr 0.0.0.0:31416 --fetch-usage=false --shutdown-timeout s3cret")
	if err == nil || !strings.Contains(said, "--public-adr") || !strings.Contains(said, "--shutdown-timeout") || strings.Contains(said, "s3cret") || strings.Contains(said, "--fetch-usage") {
		t.Errorf("%v: %s", err, said)
	}
	if left, _ := filepath.Glob(filepath.Join(server.folder, "[euv]*", "*")); len(left) > 0 {
		t.Errorf("it was refused, and left %v", left)
	}
	defaults := filepath.Join(server.folder, "etc", "default", "subrouter")
	putFile(t, defaults, "SUBROUTER_EXTRA_ARGS=\"--of-a-build-before 1\"\n")
	if said, _, err = server.root("install-systemd", "--extra-args", "--of-a-build-before 1 --fetch-usage=false"); err != nil || !strings.Contains(said, "warning: ") || !strings.Contains(said, "--of-a-build-before") {
		t.Errorf("an install over a build before: %v\n%s", err, said)
	}
}

// Who runs two Subrouters on one server names the second (install-systemd --service). It shares no file, address or folder with the first,
// a second install finds what the first one of that name was told, and taking it away leaves the other, and the clients of the other.
func TestTwoServicesOnOneServerLeaveEachOtherAlone(t *testing.T) {
	t.Parallel()
	server := newServerMachine(t)
	server.env = []string{"HOME=/var/me"}
	first := func() (all string) {
		for _, file := range []string{"etc/default/subrouter", "etc/systemd/system/subrouter.service", "etc/systemd/system/subrouter.socket", "var/lib/subrouter/config.json", "var/me/.claude/settings.json"} {
			body, err := os.ReadFile(filepath.Join(server.folder, file))
			if err != nil {
				t.Error(err)
			}
			all += string(body)
		}
		return all
	}
	seconds := func() []string {
		left, _ := filepath.Glob(filepath.Join(server.folder, "etc", "*", "second*"))
		units, _ := filepath.Glob(filepath.Join(server.folder, "etc", "systemd", "system", "second*"))
		folders, _ := filepath.Glob(filepath.Join(server.folder, "var", "lib", "second*"))
		return slices.Concat(left, units, folders)
	}
	root := func(works bool, words ...string) (string, []string) {
		t.Helper()
		said, asked, err := server.root(words...)
		if (err == nil) != works {
			t.Errorf("sr %q: %v\n%s", words, err, said)
		}
		return said, asked
	}
	root(true, "install-systemd")
	putFile(t, filepath.Join(server.folder, "var/me/.claude/settings.json"), `{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:31415","ANTHROPIC_CUSTOM_HEADERS":"`+claudeAgentHeader+`"}}`)
	before := first()

	if said, _ := root(false, "install-systemd", "--service", "second"); !strings.Contains(said, "--addr") || len(seconds()) > 0 {
		t.Errorf("two services at one address: %s\nleft: %v", said, seconds())
	}
	if said, _ := root(false, "install-systemd", "--service", "second", "--addr", "127.0.0.1:31500", "--home", "/var/lib/subrouter"); !strings.Contains(said, "--home") || len(seconds()) > 0 {
		t.Errorf("two services in one folder: %s\nleft: %v", said, seconds())
	}
	_, asked := root(true, "install-systemd", "--service", "second", "--addr", "127.0.0.1:31500", "--user", "router", "--group", "staff", "--install-path", "/var/opt/subrouter")
	for _, call := range asked {
		if strings.HasPrefix(call, "systemctl ") && call != "systemctl daemon-reload" && !strings.Contains(call, " second") || strings.Contains(call, "/var/lib/subrouter") {
			t.Errorf("the install of the second asks for %q", call)
		}
	}
	if !slices.Contains(asked, "useradd --system --gid staff --home-dir /var/lib/second --create-home --shell /usr/sbin/nologin router") && !slices.Contains(asked, "id -u router") {
		t.Errorf("nobody looks for its user: %q", asked)
	}
	unit := filepath.Join(server.folder, "etc/systemd/system/second.service")
	was, _ := os.ReadFile(unit)
	for _, line := range []string{"User=router", "Group=staff", "Sockets=second.socket", "WorkingDirectory=/var/lib/second", "ExecStart=/var/opt/subrouter supervise --control-socket /var/lib/second/supervisor.sock"} {
		if !strings.Contains(string(was), "\n"+line) {
			t.Errorf("the unit of the second has no %s:\n%s", line, was)
		}
	}
	root(true, "install-systemd", "--service", "second", "--sr-switch-interval", "5m")
	if now, _ := os.ReadFile(unit); string(now) != string(was) {
		t.Errorf("a second install of it makes the unit\n%s", now)
	}
	if settings, _, err := config.Read(filepath.Join(server.folder, "var/lib/second")); err != nil || settings.Listen != "127.0.0.1:31500" {
		t.Errorf("its config.json has it listen at %q (%v)", settings.Listen, err)
	}

	putFile(t, filepath.Join(server.folder, "etc/systemd/system/other.service"), "[Unit]\nDescription=Another program\n")
	for _, words := range [][]string{{"install-systemd", "--service", "other", "--addr", "127.0.0.1:31600"}, {"cleanup", "--service", "other", "--purge", "--yes"}} {
		root(false, words...)
	}
	if said, _ := root(true, "cleanup"); !strings.Contains(said, "remove subrouter.service") || !strings.Contains(said, "cleanup --service second") {
		t.Errorf("sr cleanup beside a second service says\n%s", said)
	}
	for _, kind := range []string{"service", "timer"} { // of its sr update --auto
		putFile(t, filepath.Join(server.folder, "etc/systemd/system/second-update."+kind), "")
	}
	_, asked = root(true, "cleanup", "--service", "second", "--yes")
	if left := seconds(); len(left) != 2 || !slices.Contains(asked, "systemctl disable --now second-update.timer") || !slices.Contains(asked, "systemctl stop second.socket second") { // what it was told, and its folder
		t.Errorf("of the second there is %v, and systemd was asked %q", left, asked)
	}
	root(true, "cleanup", "--service", "second", "--purge", "--yes")
	if left := seconds(); len(left) > 0 {
		t.Errorf("after --purge there is still %v", left)
	}
	if now := first(); now != before {
		t.Errorf("the first was\n%s\nand is\n%s", before, now)
	}
}

// 2026-12-29, found in the review: over the environment file of a build before, with no state folder yet, config.json belonged to root,
// and the daemon that could not read it was started again for ever.
func TestAServersFirstConfigBelongsToItsService(t *testing.T) {
	t.Parallel()
	server := newServerMachine(t)
	putFile(t, filepath.Join(server.folder, "etc", "default", "subrouter"), "SUBROUTER_IDENTITY_ACCOUNT=me\n")
	said, asked, err := server.root("install-systemd")
	if err != nil || !slices.Contains(asked, "chown -h subrouter:subrouter /var/lib/subrouter/config.json") {
		t.Errorf("%v\n%s\nthe machine was asked for\n%s", err, said, strings.Join(asked, "\n"))
	}
}

// A server that has run Subrouter since before it had its name goes on with its accounts and its words, as upstream promises. A service of
// somebody else that is called gateway is left alone, unless the option names it: an install ended each one of that name.
func TestAServersInstallTakesOverTheServiceFromBefore(t *testing.T) {
	for _, tc := range []struct {
		option       string
		ours, theirs bool // whether the service makes way: Subrouter's old one, and a stranger's
	}{{"--force-shims", true, false}, {"--replace-legacy", true, true}, {"--replace-legacy=false", false, false}} {
		t.Run(tc.option, func(t *testing.T) {
			t.Parallel()
			s := newServerMachine(t)
			if err := os.Symlink("/usr/bin/cp", filepath.Join(s.folder, "bin", "cp")); err != nil {
				t.Fatal(err)
			}
			putFile(t, filepath.Join(s.folder, "etc/default/switchboard"), "SWITCHBOARD_EXTRA_ARGS=\"--fetch-usage=false\"\n")
			putFile(t, filepath.Join(s.folder, "var/lib/switchboard/sessions.json"), "its chats")
			putFile(t, filepath.Join(s.folder, "etc/default/gateway"), "GATEWAY_PORT=80\n")
			said, asked, err := s.root("install-systemd", tc.option, "--install-aliases=false", "--cx-switch-interval", "7m")
			if err != nil {
				t.Fatalf("%v\n%s", err, said)
			}
			for name, ends := range map[string]bool{"switchboard": tc.ours, "gateway": tc.theirs} {
				if slices.Contains(asked, "systemctl disable --now "+name) != ends {
					t.Errorf("%s ends: %v, want %v. systemd was asked %q", name, !ends, ends, asked)
				}
			}
			chats, _ := os.ReadFile(filepath.Join(s.folder, "var/lib/subrouter/sessions.json"))
			settings, _ := os.ReadFile(filepath.Join(s.folder, "etc/default/subrouter"))
			if (string(chats) == "its chats") != tc.ours || strings.Contains(string(settings), "--fetch-usage=false") != tc.ours || !strings.Contains(string(settings), "INTERVAL=7m\n") {
				t.Errorf("it goes on with the chats %q and\n%s", chats, settings)
			}
			if names, _ := filepath.Glob(filepath.Join(s.folder, "usr/bin/*")); len(names) != 1 {
				t.Errorf("sr and cx were not wanted, and there is %v", names)
			}
		})
	}
}

// sr update --auto from the first word to the last, with the systemd of a person: a release comes by the timer's own run and cuts no turn,
// one that is no good is taken back and stays away, the next one comes, and off leaves nothing behind.
func TestEachReleaseComesByItself(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: real updates through a real systemd")
	}
	t.Parallel()
	n, files := newNewcomer(t), t.TempDir()
	var newest atomic.Value
	var mu sync.Mutex
	asked := map[string]int{}
	times := func(what string) int { mu.Lock(); defer mu.Unlock(); return asked[what] }
	newest.Store("v9.9.2")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release, name := filepath.Base(filepath.Dir(r.URL.Path)), filepath.Base(r.URL.Path)
		mu.Lock()
		asked[strings.TrimPrefix(release+" ", "/ ")+name]++
		mu.Unlock()
		if name == "latest" {
			http.Redirect(w, r, "/tag/"+newest.Load().(string), http.StatusFound)
		} else if release != "tag" {
			http.ServeFile(w, r, filepath.Join(files, release, name))
		}
	}))
	t.Cleanup(hub.Close)
	for version, fault := range map[string]string{"9.9.2": "", "9.9.3": "dead", "9.9.4": ""} {
		name := "subrouter_" + version + "_linux_" + runtime.GOARCH
		putFile(t, filepath.Join(files, "v"+version, "SHA256SUMS"), "")
		program, err := os.ReadFile(buildOf(t, filepath.Join(files, "v"+version, name), "v"+version, fault, hub.URL+"/"))
		if err != nil {
			t.Fatal(err)
		}
		putFile(t, filepath.Join(files, "v"+version, "SHA256SUMS"), fmt.Sprintf("%x  %s\n", sha256.Sum256(program), name))
	}
	buildOf(t, n.program, "v9.9.1", "", hub.URL+"/")
	state := filepath.Join(n.home, ".subrouter")
	putFile(t, filepath.Join(state, "daemon-has-a-version"), "")
	n.setUp(t)
	sr := filepath.Join(n.home, ".local", "bin", "sr")
	says := func(good bool, pattern string, words ...string) {
		t.Helper()
		said, err := n.run(sr, words...)
		if (err == nil) != good || !regexp.MustCompile("(?s)"+pattern).MatchString(said) {
			log, _ := n.run("journalctl", "--user", "-u", "subrouter-update", "-n", "40", "--no-pager")
			t.Fatalf("sr %s: %v\n%s\nwant %q\n%s", strings.Join(words, " "), err, said, pattern, log)
		}
	}
	serves := func(version string) {
		t.Helper()
		said, _ := n.run(sr, "update", "--check")
		if !strings.Contains(said, "\ninstalled  "+version+"\nrunning    "+version+"\n") {
			t.Fatalf("not %s serves:\n%s", version, said)
		}
	}
	m := &updatedMachine{address: n.listen}
	m.agent(t)
	if times("latest") != 0 {
		t.Error("nobody has turned it on, and GitHub was asked")
	}
	says(true, "From now on each release comes by itself.*v9.9.2 serves now", "update", "--auto")
	says(true, "looked for already", "update", "--auto")
	serves("v9.9.2")
	// aDayLater has the timer's own unit run, as systemd does it every hour.
	aDayLater := func() (ran error) {
		t.Helper()
		file := filepath.Join(state, autoFile)
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		putFile(t, file, regexp.MustCompile(`"next": "[^"]*"`).ReplaceAllString(string(body), `"next": "2026-01-01T00:00:00Z"`))
		_, ran = n.run("systemctl", "--user", "start", "subrouter-update.service")
		return ran
	}
	newest.Store("v9.9.3")
	if aDayLater() == nil {
		t.Error("a release that is no good, and systemd hears nothing of it")
	}
	serves("v9.9.2")
	says(true, "v9.9.3 did not come by itself, and is not tried again: ", "status")
	fetched := times("v9.9.3 subrouter_9.9.3_linux_" + runtime.GOARCH)
	if err := aDayLater(); err != nil || fetched != 1 || times("v9.9.3 subrouter_9.9.3_linux_"+runtime.GOARCH) != 1 {
		t.Errorf("the one that was no good is tried again: %v, and it was fetched %d times", err, fetched)
	}
	newest.Store("v9.9.4")
	if err := aDayLater(); err != nil {
		t.Errorf("the next release: %v", err)
	}
	serves("v9.9.4")
	says(true, "by itself  on, ", "update", "--check")
	if said, _ := n.run(sr, "status"); strings.Contains(said, "v9.9.3") {
		t.Errorf("all is well, and sr status says\n%s", said)
	}
	says(true, "No release comes by itself any more", "update", "--auto", "off")
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(userSystemdUnitPath(n.home)), "*update*"))
	if timers, _ := n.run("systemctl", "--user", "list-timers", "--all"); len(left) > 0 || strings.Contains(timers, "subrouter-update") {
		t.Errorf("off leaves %v\n%s", left, timers)
	}
	says(true, "available  v9.9.4\nup to date\n$", "update", "--check")
}

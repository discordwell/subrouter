package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
)

// recordingRunner writes down what the service manager is asked for, and fails what it is told to.
type recordingRunner struct {
	calls []string
	fail  map[string]error
}

func (r *recordingRunner) Run(name string, args ...string) error {
	call := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, call)
	for part, err := range r.fail {
		if strings.Contains(call, part) {
			return err
		}
	}
	return nil
}

func (r *recordingRunner) sawContaining(part string) bool {
	return slices.ContainsFunc(r.calls, func(call string) bool { return strings.Contains(call, part) })
}

// useTempSystemdEtc gives the installer an /etc of the test's own.
func useTempSystemdEtc(t *testing.T) string {
	t.Helper()
	etc, home := systemdEtcDir, systemdServiceHome
	systemdEtcDir, systemdServiceHome = t.TempDir(), t.TempDir()
	t.Cleanup(func() { systemdEtcDir, systemdServiceHome = etc, home })
	return systemdEtcDir
}

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// aMac is a person's launchd service in a home of its own, under a label that no job of this machine has.
func aMac(t *testing.T) *launchd {
	t.Helper()
	t.Setenv("SUBROUTER_CLOUD_CONFIG", "")
	return &launchd{label: "test.subrouter.install", home: t.TempDir(), runner: &recordingRunner{}}
}

// Some settings of before December 2026 have no place in config.json, such as a box at plain http, and an install says so when it is done.
// A deploy to a laptop has to know it first: it asks a dry run and reads these words (laptop-deploy-lib.sh, not_moved).
func TestADryRunSaysWhatAnInstallWouldLeave(t *testing.T) {
	mac := aMac(t)
	state := filepath.Join(mac.home, ".subrouter")
	putFile(t, filepath.Join(state, serversFile), `{"servers":[{"name":"office","url":"http://192.168.1.9:31415"}]}`)
	dry := func() string {
		var said strings.Builder
		if err := install(mac, installation{start: true, dryRun: true, out: io.Discard, errOut: &said}); err != nil {
			t.Fatal(err)
		}
		return said.String()
	}
	if said := dry(); !strings.HasPrefix(said, "To do: codex/servers.json: ") || !strings.Contains(said, "sr box add") || config.Exists(state) {
		t.Errorf("a dry run says %q, and config.json is there: %v", said, config.Exists(state))
	}
	putFile(t, config.PathIn(state), "{}")
	if said := dry(); said != "" {
		t.Errorf("with a config.json a dry run says %q", said)
	}
}

func quietly(how installation) installation {
	how.out, how.errOut = io.Discard, io.Discard
	return how
}

func bodyOf(t *testing.T, s service) string {
	t.Helper()
	files, err := s.files()
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, file := range files {
		all.WriteString(file.body)
	}
	return all.String()
}

// A second install goes on with what somebody added to the service by hand: on 2026-09-28 one dropped seven settings, and the daemon came
// back healthy without them. A setting that config.json has now stays too, and the address, or the build before runs without them when
// somebody goes back. What serve does not know any more goes.
func TestAnInstallKeepsWhatWasAddedByHand(t *testing.T) {
	useTempSystemdEtc(t)
	const words = "--openai-compatible one=https://a.example --openai-compatible two=https://b.example --fetch-usage=false --bedrock-gateway-token s3cret-word --transcripts /srv/said --addr 127.0.0.1:4000 --hold-max-bytes 64MiB"
	mac := aMac(t)
	putFile(t, mac.plist(), `<?xml version="1.0"?><plist version="1.0"><dict><key>ProgramArguments</key><array><string>/x/subrouter</string><string>serve</string><string>`+
		strings.ReplaceAll(words, " ", "</string><string>")+`</string></array><key>EnvironmentVariables</key><dict><key>HOME</key><string>/x</string><key>CODEX_HOME</key><string>/a &amp; b</string>`+
		`<key>SUBROUTER_REMOTE_POOL_TOKEN_NOTE</key><string>s3cret</string><key>SUBROUTER_IDENTITY_ACCOUNT</key><string>me</string></dict></dict></plist>`)
	person := &systemd{name: defaultSystemdServiceName, home: t.TempDir(), runner: &recordingRunner{}}
	putFile(t, person.unit(), "[Service]\nEnvironment=\"SUBROUTER_IDENTITY_ACCOUNT=me\"\nExecStart=\"/x y/subrouter\" serve "+words+" --sr-switch-interval 0\n")
	for name, s := range map[string]service{"a Mac": mac, "a person's Linux": person} {
		body := bodyOf(t, s)
		for _, want := range []string{"one=https://a.example", "two=https://b.example", "--fetch-usage=false", "/srv/said", "SUBROUTER_IDENTITY_ACCOUNT", "--addr", "127.0.0.1:4000"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s loses %s:\n%s", name, want, body)
			}
		}
		for _, gone := range []string{"64MiB", "--sr-switch-interval"} {
			if strings.Contains(body, gone) {
				t.Errorf("%s goes on with %s:\n%s", name, gone, body)
			}
		}
		if !isAsInstalledAfter(t, s) {
			t.Errorf("%s: a second install would write another file", name)
		}
	}
	if body := bodyOf(t, mac); !strings.Contains(body, "<string>/a &amp; b</string>") {
		t.Errorf("the plist loses its CODEX_HOME:\n%s", body)
	}
	// A server of tenants goes on reading its shared tokens there, and no other place has them.
	tenants := aMac(t)
	putFile(t, tenants.plist(), `<?xml version="1.0"?><plist version="1.0"><dict><key>ProgramArguments</key><array><string>/x/subrouter</string><string>serve</string><string>--multi-tenant</string><string>--admin-token</string><string>s3cret-admin</string></array>`+
		`<key>EnvironmentVariables</key><dict><key>SUBROUTER_PROXY_TOKEN</key><string>s3cret-proxy</string></dict></dict></plist>`)
	if body := bodyOf(t, tenants); !strings.Contains(body, "s3cret-admin") || !strings.Contains(body, "s3cret-proxy") {
		t.Errorf("a server of tenants loses its tokens:\n%s", body)
	}
	var out, errOut bytes.Buffer
	if err := install(mac, installation{start: true, dryRun: true, out: &out, errOut: &errOut}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "SUBROUTER_REMOTE_POOL_TOKEN_NOTE") || strings.Contains(out.String()+errOut.String(), "s3cret") {
		t.Errorf("a dry run says a value that may be a secret, or not what stays:\n%s\n%s", &out, &errOut)
	}
}

func isAsInstalledAfter(t *testing.T, s service) bool {
	t.Helper()
	files, err := s.files()
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		putFile(t, file.path, file.body)
	}
	return isAsInstalled(s)
}

// What an install refuses, it refuses before it writes: a plist that it cannot read, one whose daemon would end at its start, and a
// shell from which launchd could stop the old daemon and not start the new one (PATCHES §47).
func TestAnInstallThatIsRefusedWritesNothing(t *testing.T) {
	const azure = `<plist version="1.0"><dict><key>EnvironmentVariables</key><dict><key>SUBROUTER_TRANSCRIPT_AZURE_URL</key><string>https://a.blob.core.windows.net/c</string></dict></dict></plist>`
	for name, c := range map[string]struct {
		plist, manager string
		says           string
	}{
		"a binary plist":                     {plist: "bplist00", manager: "Aqua", says: "plutil"},
		"transcripts to Azure and no folder": {plist: azure, manager: "Aqua", says: "--transcripts"},
		"from ssh":                           {plist: "", manager: "Background", says: "launchd was not asked"},
	} {
		t.Run(name, func(t *testing.T) {
			asked := launchctlManagerName
			launchctlManagerName = func() (string, int, error) { return c.manager, 0, nil }
			t.Cleanup(func() { launchctlManagerName = asked })
			mac := aMac(t)
			if c.plist != "" {
				putFile(t, mac.plist(), c.plist)
			}
			if err := install(mac, quietly(installation{start: true})); err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("%v, want a refusal that says %s", err, c.says)
			}
			if body, _ := os.ReadFile(mac.plist()); string(body) != c.plist {
				t.Errorf("the plist is now %q", body)
			}
			if _, err := os.Stat(mac.program()); err == nil {
				t.Error("the program is there")
			}
			if calls := mac.runner.(*recordingRunner).calls; len(calls) > 0 {
				t.Errorf("launchd was asked %q", calls)
			}
		})
	}
	if err := install(aMac(t), quietly(installation{})); err != nil { // the same without a start is none of launchd's business
		t.Error(err)
	}
}

// The files of a service can hold a token, so nobody else reads them, however they were before. A plist that is a link into somebody's own
// folder of settings stays one, also when nothing is there yet.
func TestTheFilesOfAServiceKeepTheirPlace(t *testing.T) {
	for _, there := range []bool{true, false} {
		mac := aMac(t)
		target := filepath.Join(mac.home, "dotfiles", "subrouter.plist")
		if err := errors.Join(os.MkdirAll(filepath.Dir(mac.plist()), 0o755), os.MkdirAll(filepath.Dir(target), 0o755), os.Symlink("../../dotfiles/subrouter.plist", mac.plist())); err != nil {
			t.Fatal(err)
		}
		if there {
			writeTestFile(t, target, `<plist version="1.0"><dict></dict></plist>`)
		}
		if err := install(mac, quietly(installation{})); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(target)
		if link, linkErr := os.Readlink(mac.plist()); err != nil || linkErr != nil || link == "" || info.Mode().Perm() != 0o600 {
			t.Errorf("there before %t: the link is %q (%v), and its file %v (%v)", there, link, linkErr, info, err)
		}
	}
}

// An sr or cx that is another tool's is never deleted: setup goes on without that name and says so, and the command for the service alone
// refuses. One of an older Subrouter is replaced, whatever it leads to.
func TestAnInstallLeavesAnotherToolsNamesAlone(t *testing.T) {
	const theirs = "#!/bin/sh\necho theirs\n"
	mac := aMac(t)
	sr, cx := filepath.Join(mac.home, "bin", "sr"), filepath.Join(mac.home, "bin", "cx")
	putFile(t, sr, theirs)
	if err := os.Symlink("/gone/subrouter", cx); err != nil {
		t.Fatal(err)
	}
	if err := install(mac, quietly(installation{})); err == nil || !strings.Contains(err.Error(), "--force-shims") {
		t.Errorf("over another tool's sr: %v", err)
	}
	var out bytes.Buffer
	if err := install(mac, installation{warnOfNames: true, out: &out, errOut: &out}); err != nil || !strings.Contains(out.String(), sr) {
		t.Errorf("setup over another tool's sr: %v\n%s", err, &out)
	}
	if body, _ := os.ReadFile(sr); string(body) != theirs {
		t.Errorf("the other tool's sr is now %q", body)
	}
	if target, err := os.Readlink(cx); target != mac.program() {
		t.Errorf("cx leads to %q (%v)", target, err)
	}
	if err := install(mac, quietly(installation{overNames: true})); err != nil {
		t.Error(err)
	}
	if target, err := os.Readlink(sr); target != mac.program() {
		t.Errorf("with --force-shims sr leads to %q (%v)", target, err)
	}
	if own, err := os.Executable(); err != nil || !isSubrouterBinary(own) { // this test has the module's name in it
		t.Error("the constant that tells a Subrouter from another tool has another module's name")
	}
}

// Upstream's options for whoever has a machine of another shape: the program, its two names, its log, its folder and its PATH go where
// they are told, and the next install without a word about them leaves all that where it is.
func TestAPersonsInstallGoesWhereItIsTold(t *testing.T) {
	useTempSystemdEtc(t)
	linux := personsSystemd(t.TempDir())
	linux.runner = &recordingRunner{}
	for name, s := range map[string]service{"a Mac": aMac(t), "a person's Linux": linux} {
		at := t.TempDir()
		program, sr := filepath.Join(at, "opt", "subrouter"), filepath.Join(at, "names", "sr")
		line := []string{"--start=false", "--install-path", program, "--sr-shim-path", sr, "--install-cx-shim=false", "--cx-switch-interval", "7m"}
		want := []string{program, "--sr-switch-interval", "7m0s"}
		if _, mac := s.(*launchd); mac {
			line = append(line, "--log-dir", filepath.Join(at, "logs"), "--working-directory", at, "--path", "/a/bin:/b/bin")
			want = append(want, filepath.Join(at, "logs", "subrouter.err.log"), "<string>"+at+"</string>", "<string>/a/bin:/b/bin</string>")
		}
		if err := installPersons(s, line); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		switch s := s.(type) { // the next command knows only what is on the disk
		case *launchd:
			*s = launchd{label: s.label, home: s.home, runner: s.runner}
		case *systemd:
			*s = systemd{name: s.name, home: s.home, state: s.state, runner: s.runner}
		}
		body := bodyOf(t, s)
		for _, word := range want {
			if !strings.Contains(body, word) {
				t.Errorf("%s: the next install goes on without %s:\n%s", name, word, body)
			}
		}
		if target, err := os.Readlink(sr); target != program || !sameFile(sr, program) {
			t.Errorf("%s: sr leads to %q (%v), want %s", name, target, err, program)
		}
		if _, err := os.Lstat(filepath.Join(namesFolder(s), "cx")); err == nil {
			t.Errorf("%s: cx is there, which nobody wanted", name)
		}
	}
}

// A server's install without a word about them keeps the address, the interval, the sessions and what somebody added: a box that only a
// tailnet reaches once became one that everybody reaches. An address for others needs an administrator's token first.
func TestAServersInstallKeepsWhatItWasTold(t *testing.T) {
	useTempSystemdEtc(t)
	putFile(t, systemdDefaultPath(defaultSystemdServiceName), "SUBROUTER_ADDR=127.0.0.1:4000\nSUBROUTER_SESSIONS=/srv/s.json\nSUBROUTER_SR_SWITCH_INTERVAL=0\nSUBROUTER_EXTRA_ARGS=\"--public-addr 0.0.0.0:31416 --x a\\\\b\"\n\n# by hand\nCODEX_HOME=/srv/codex\nA_TOKEN=\"s3 \\\"cret\"\n")
	if err := os.Chmod(systemdDefaultPath(defaultSystemdServiceName), 0o640); err != nil {
		t.Fatal(err)
	}
	s, _, err := parseInstallSystemd(nil)
	if err != nil {
		t.Fatal(err)
	}
	files, err := s.files()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SUBROUTER_ADDR=127.0.0.1:4000\n", "SUBROUTER_SESSIONS=/srv/s.json\n", "SUBROUTER_SR_SWITCH_INTERVAL=0\n", `SUBROUTER_EXTRA_ARGS="--public-addr 0.0.0.0:31416 --x a\\b"`, "# by hand\nCODEX_HOME=/srv/codex\n", `A_TOKEN="s3 \"cret"`} {
		if !strings.Contains(files[0].body, want) {
			t.Errorf("the environment file loses %q:\n%s", want, files[0].body)
		}
	}
	if files[0].mode != 0o600 {
		t.Errorf("a file with a token in it is written with mode %o", files[0].mode)
	}
	if !strings.Contains(files[2].body, "ListenStream=127.0.0.1:4000\nFreeBind=true\n") { // PATCHES §37: after a reboot the address comes after the socket
		t.Errorf("the socket's unit:\n%s", files[2].body)
	}
	for _, line := range []string{"StartLimitIntervalSec=0", "KillMode=mixed", "MemorySwapMax=0"} { // the last: the owner, 2026-12-23, no chat goes into a swap file
		if !strings.Contains(files[1].body, "\n"+line+"\n") {
			t.Errorf("the unit has no %s", line)
		}
	}
	if s, _, _ := parseInstallSystemd([]string{"--extra-args", "", "--sr-switch-interval", "10m"}); s.server.extra != "" || s.server.interval != "10m" {
		t.Errorf("a word that is given does not count: %+v", s.server)
	}

	wide, _, _ := parseInstallSystemd([]string{"--addr", "100.64.0.1:31415"})
	if err := wide.listen(true); err == nil || !strings.Contains(err.Error(), "token mint") {
		t.Errorf("an address that others reach, and nobody has a token: %v", err)
	}
	if _, _, err := (accesstoken.Store{Path: accesstoken.PathIn(wide.home)}).Mint("me", accesstoken.RoleAdmin, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := wide.listen(false); err != nil {
		t.Fatal(err)
	}
	if settings, _, _, _ := config.Load(wide.home); settings.Listen != "100.64.0.1:31415" {
		t.Errorf("config.json has the daemon listen at %s", settings.Listen)
	}
	if again, _, _ := parseInstallSystemd(nil); again.server.addr != "100.64.0.1:31415" {
		t.Errorf("the next install takes the address %s", again.server.addr)
	}
}

// A server's socket is a unit of its own, and starts the service again for whoever comes while it is up. A person's service has none.
func TestAServersSocketGoesWithItsService(t *testing.T) {
	useTempSystemdEtc(t)
	runner := &recordingRunner{}
	server := serversService(defaultSystemdServiceName)
	server.runner = runner
	for _, kind := range []string{"service", "socket"} {
		putFile(t, serverUnitPath(defaultSystemdServiceName, kind), "[Unit]\n")
	}
	asked := func(does func() error, want ...string) {
		t.Helper()
		runner.calls = nil
		if err := does(); err != nil || !slices.Equal(runner.calls, want) {
			t.Errorf("%v: systemd was asked\n%q, want\n%q", err, runner.calls, want)
		}
	}
	asked(server.stop, "systemctl stop subrouter.socket subrouter")
	asked(server.remove, "systemctl disable --now subrouter.socket subrouter", "systemctl daemon-reload")
	if left, _ := filepath.Glob(filepath.Join(systemdEtcDir, "systemd", "system", "*")); len(left) > 0 {
		t.Errorf("left: %v", left)
	}
	person := &systemd{name: defaultSystemdServiceName, home: t.TempDir(), runner: runner}
	asked(person.stop, "systemctl --user stop subrouter")
	if words := strings.Join(server.logs(t.Context()).Args, " "); strings.Contains(words, "--user") { // whose journal it is
		t.Errorf("the log of a server is asked for by %s", words)
	}
}

func TestAPersonsServiceIsNotPutBesideAServers(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd")
	}
	useTempSystemdEtc(t)
	putFile(t, serverUnitPath(defaultSystemdServiceName, "socket"), "[Socket]\n")
	person := &systemd{name: defaultSystemdServiceName, home: t.TempDir(), runner: &recordingRunner{}}
	if err := person.refusal(); err == nil || !strings.Contains(err.Error(), "systemctl disable --now") {
		t.Errorf("two daemons at one address: %v", err)
	}
}

// What a unit quotes is read back from it as it was.
func TestAUnitsWordsAreReadAsTheyWereWritten(t *testing.T) {
	words := []string{"HOME=/home/Alice % \"Ops\"\\station", "a\tb", "", "plain"}
	var line []string
	for _, word := range words {
		line = append(line, systemdQuote(word))
	}
	if got := systemdWords(strings.Join(line, " ")); !slices.Equal(got, words) {
		t.Errorf("%q was read as %q", words, got)
	}
	cloud := `/home/Alice % "Ops"/team's cloud.json`
	t.Setenv("SUBROUTER_CLOUD_CONFIG", cloud)
	person := &systemd{name: defaultSystemdServiceName, home: words[0][len("HOME="):], runner: &recordingRunner{}}
	_, start, _ := strings.Cut(bodyOf(t, person), "\nExecStart=")
	start, _, _ = strings.Cut(start, "\n")
	if got := systemdWords(start); got[0] != person.program() || !slices.Contains(got, cloud) {
		t.Errorf("a home and a file with such names become %q", got)
	}
}

// 2026-12-29, found in the review: launchd holds a job until its answers have ended, and a load before that fails, so that nobody served
// after `sr daemon restart` until somebody started it. The new one is loaded once the old one is gone, and nothing is killed.
func TestARestartWaitsForTheOldDaemon(t *testing.T) {
	fake := newFakeLaunchd(t)
	fake.loadAndRun(t, true)
	writeTestFile(t, filepath.Join(fake.state, "slow"), "")
	mac := aMac(t)
	mac.runner = commandRunner{}
	if err := mac.restart(); err != nil || !fake.running() || fake.instance(t) != 2 {
		t.Errorf("%v, a daemon runs: %t, starts so far: %d\n%s", err, fake.running(), fake.instance(t), fake.calls(t))
	}
	if strings.Contains(fake.calls(t), "-k") {
		t.Errorf("a daemon was killed:\n%s", fake.calls(t))
	}
}

// sr update --auto on a Mac, where nobody can try launchd on GitHub's Linux: a job of its own beside the daemon's, loaded once, which finds
// the folder of that daemon, and gone after off. What runs already is left alone, since it may be the one that asks.
func TestTheJobOfAMacStandsBesideItsDaemon(t *testing.T) {
	mac := aMac(t)
	putFile(t, mac.plist(), bodyOf(t, mac))
	daemon, runner := bodyOf(t, mac), mac.runner.(*recordingRunner)
	auto := autoOf(mac)
	runner.fail = map[string]error{"launchctl print": errors.New("no such job")}
	if err := auto.start(); err != nil || !runner.sawContaining("launchctl bootstrap "+mac.domain()+" "+launchAgentPath(mac.home, auto.called())) {
		t.Errorf("%v, and launchd was asked %q", err, runner.calls)
	}
	words, env, err := readPlist(launchAgentPath(mac.home, auto.called()))
	if err != nil || !slices.Equal(words, []string{mac.program(), "update", "--auto"}) || env["SUBROUTER_STATE_DIR"] != mac.places().stateDir {
		t.Errorf("the job runs %q with %q (%v)", words, env, err)
	}
	runner.fail, runner.calls = nil, nil
	if err := auto.start(); err != nil || len(runner.calls) != 1 {
		t.Errorf("a second start: %v, and launchd was asked %q", err, runner.calls)
	}
	if err := auto.stop(); err != nil || auto.installed() || bodyOf(t, mac) != daemon || !mac.installed() {
		t.Errorf("after off (%v) the job is there: %t, and the daemon: %t", err, auto.installed(), mac.installed())
	}
}

// The task of a person on Windows runs the program that an install put there, and never at an address that others reach.
func TestAWindowsTaskRunsWhatWasInstalled(t *testing.T) {
	stateDir := settingsHome(t)
	t.Setenv("USERNAME", "lc")
	runner := &recordingRunner{fail: map[string]error{"/End": errors.New("it does not run")}}
	task := &windowsTask{folder: t.TempDir(), runner: runner}
	if err := install(task, quietly(installation{start: true})); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(task.program()); err != nil || info.Size() == 0 {
		t.Errorf("the program of the task: %v (%v)", info, err)
	}
	var verbs []string
	for _, call := range runner.calls {
		verbs = append(verbs, strings.Join(strings.Fields(call)[:2], " "))
	}
	if want := []string{"schtasks /End", "icacls " + stateDir, "icacls " + stateDir, "schtasks /Create", "schtasks /Run"}; !slices.Equal(verbs, want) {
		t.Errorf("Windows was asked\n%q, want\n%q", runner.calls, want)
	}
	body, err := os.ReadFile(filepath.Join(task.folder, "tasks", "daemon.xml"))
	if err != nil || !bytes.HasPrefix(body, []byte{0xFF, 0xFE, '<', 0}) || !bytes.Contains(body, encodeUTF16LEWithBOM("serve --addr 127.0.0.1:31415")[2:]) {
		t.Errorf("schtasks reads UTF-16 alone, and the task is %.80q (%v)", body, err)
	}
	putFile(t, config.PathIn(stateDir), `{"listen":"0.0.0.0:31415"}`)
	if _, err := task.files(); err == nil {
		t.Error("the task has the logins of a person at an address that everybody reaches")
	}
}

func TestAChangeIsDoneWhenTheDaemonAnswers(t *testing.T) {
	var out bytes.Buffer
	if err := changeService(&fakeController{present: true}, "restart", func() bool { return out.Len() == 0 }, &out); err != nil || !strings.HasPrefix(out.String(), "restarted") {
		t.Errorf("%v: %s", err, &out)
	}
	out.Reset()
	if err := changeService(&fakeController{present: true}, "restart", func() bool { return false }, &out); err == nil || out.Len() > 0 {
		t.Errorf("nobody answers, and it says %q (%v)", &out, err)
	}
}

// No test may hand the stop-marker code the live job's label (ops/PATCHES.md
// §81): its marker is the one the live watchdog reads. The check runs before
// the marker's path is made, so nothing is written.
func init() {
	watchdogStopMarkerHook = func(label string) {
		if label == defaultDaemonLabel {
			panic("a test handed the watchdog's stop marker the live job's label " + label + "; give it a test.subrouter. label")
		}
	}
}

// The watchdog loads a job that is gone (ops/PATCHES.md §81), and must not do so while a restart has taken it out: it is told, in the form
// that subrouter-watchdog.sh reads, and told no more once the restart has ended, well or not.
func TestARestartIsAnnouncedToTheWatchdog(t *testing.T) {
	for _, loads := range []bool{true, false} {
		mac := aMac(t)
		runner := &markerAtEachCall{marker: filepath.Join(mac.home, ".subrouter", "watchdog-stop."+mac.label), fail: map[string]error{"print": errors.New("gone")}}
		if mac.runner = runner; !loads {
			runner.fail["bootstrap"] = errors.New("Bootstrap failed: 5")
		}
		if err := mac.restart(); (err == nil) != loads {
			t.Fatalf("it loads %t: %v", loads, err)
		}
		for _, call := range runner.seen {
			verb, body, _ := strings.Cut(call, ": ")
			lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
			if len(lines) != 3 || lines[0] != "label="+mac.label || !strings.HasPrefix(lines[2], "by=") {
				t.Fatalf("at %s the marker was %q", verb, body)
			}
			if until, err := strconv.ParseInt(strings.TrimPrefix(lines[1], "until="), 10, 64); err != nil || until < time.Now().Unix()+60 || until > time.Now().Unix()+86400 {
				t.Fatalf("at %s the marker held %q", verb, lines[1])
			}
		}
		if _, err := os.Stat(runner.marker); !os.IsNotExist(err) {
			t.Errorf("it loads %t: the marker is still there", loads)
		}
	}
}

// markerAtEachCall is the marker as the watchdog would find it at each call of launchctl.
type markerAtEachCall struct {
	marker string
	seen   []string
	fail   map[string]error
}

func (r *markerAtEachCall) Run(_ string, args ...string) error {
	body, err := os.ReadFile(r.marker)
	if err != nil {
		body = []byte("none")
	}
	r.seen = append(r.seen, args[0]+": "+string(body))
	return r.fail[args[0]]
}

// fakeLaunchd installs a `launchctl` on PATH that keeps a tiny launchd model in
// a scratch directory: whether the agent is loaded, and which daemon INSTANCE is
// running (a counter bumped every time a process is started). The controller
// under test uses the real commandRunner, so this drives the exact exec path
// `sr up` takes on a Mac. The instance counter is what a user feels: if it
// moves while a session is open, that session's daemon was killed under it.
type fakeLaunchd struct {
	state string
}

const fakeLaunchctlScript = `#!/bin/sh
[ "$1" = "__probe__" ] && exit 0
state="$FAKE_LAUNCHD_STATE"
echo "launchctl $*" >> "$state/calls"
start_instance() {
  n=0
  [ -f "$state/instance" ] && n=$(cat "$state/instance")
  echo $((n + 1)) > "$state/instance"
  : > "$state/running"
}
case "$1" in
  bootstrap)
    if [ -e "$state/loaded" ]; then
      echo "Bootstrap failed: 5: Input/output error" >&2
      exit 5
    fi
    : > "$state/loaded"
    start_instance
    ;;
  print)
    [ -e "$state/loaded" ] || { echo "Could not find service" >&2; exit 113; }
    ;;
  kickstart)
    [ -e "$state/loaded" ] || { echo "Could not find service" >&2; exit 113; }
    if [ "$2" = "-k" ]; then
      start_instance
    elif [ ! -e "$state/running" ]; then
      start_instance
    fi
    ;;
  bootout)
    rm -f "$state/running"
    if [ -e "$state/slow" ]; then (sleep 0.7; rm -f "$state/loaded") > /dev/null 2>&1 & else rm -f "$state/loaded"; fi
    ;;
esac
exit 0
`

func newFakeLaunchd(t *testing.T) fakeLaunchd {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the launchctl fake is a POSIX shell script")
	}
	bin := t.TempDir()
	state := t.TempDir()
	path := filepath.Join(bin, "launchctl")
	if err := os.WriteFile(path, []byte(fakeLaunchctlScript), 0o755); err != nil {
		t.Fatal(err)
	}
	// Exec it once before the code under test does. Exec'ing a file right
	// after writing it races any fork, anywhere in this test binary, that
	// happened while the write fd was open: the child holds the fd until its
	// own exec, and ours fails with ETXTBSY (golang/go#22315). Once one exec
	// succeeds no writer remains and none can appear, so the run under test
	// is deterministic. Only ETXTBSY is retried; anything else is a real error.
	for attempt := 0; ; attempt++ {
		err := exec.Command(path, "__probe__").Run()
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.ETXTBSY) || attempt >= 100 {
			t.Fatalf("fake launchctl is not runnable: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_LAUNCHD_STATE", state)
	return fakeLaunchd{state: state}
}

// loadAndRun puts the model in "agent loaded, daemon instance 1 running".
func (f fakeLaunchd) loadAndRun(t *testing.T, running bool) {
	t.Helper()
	writeTestFile(t, filepath.Join(f.state, "loaded"), "")
	writeTestFile(t, filepath.Join(f.state, "instance"), "1\n")
	if running {
		writeTestFile(t, filepath.Join(f.state, "running"), "")
	}
}

func (f fakeLaunchd) instance(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.state, "instance"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (f fakeLaunchd) running() bool {
	_, err := os.Stat(filepath.Join(f.state, "running"))
	return err == nil
}

func (f fakeLaunchd) calls(t *testing.T) string {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(f.state, "calls"))
	return string(raw)
}

// The live laptop bug, end to end through `sr up` and
// the real commandRunner. The launcher's autostart reaches the same start()
// whenever a 1.5 s health probe misses -- a busy or draining daemon, not only a
// dead one -- so the old `kickstart -k` fallback killed a healthy daemon and
// every live `sr claude` / `sr codex` session on it.
func TestSrUpLeavesARunningLaunchdDaemonAndItsSessionsAlone(t *testing.T) {
	home := t.TempDir()
	controller := &launchd{label: defaultDaemonLabel, home: home, runner: commandRunner{}}
	if err := os.MkdirAll(filepath.Dir(controller.plist()), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, controller.plist(), "<plist/>\n")

	cases := []struct {
		name         string
		loaded       bool
		running      bool
		wantInstance int
	}{
		// The case that bit: loaded and serving. It must be the same process after.
		{name: "loaded and running", loaded: true, running: true, wantInstance: 1},
		// Guards the fix from over-correcting: a loaded agent whose process is
		// gone still has to be started by `sr up`.
		{name: "loaded but stopped", loaded: true, running: false, wantInstance: 2},
		{name: "not loaded", loaded: false, running: false, wantInstance: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeLaunchd(t)
			if tc.loaded {
				fake.loadAndRun(t, tc.running)
			}
			var out bytes.Buffer
			err := changeService(controller, "up", fake.running, &out)
			if err != nil {
				t.Fatalf("sr up: %v\nlaunchctl calls:\n%s", err, fake.calls(t))
			}
			if !fake.running() {
				t.Fatalf("sr up left no daemon running\nlaunchctl calls:\n%s", fake.calls(t))
			}
			if got := fake.instance(t); got != tc.wantInstance {
				t.Fatalf("daemon instance = %d, want %d: sr up replaced the daemon process, killing every live session on it\nlaunchctl calls:\n%s",
					got, tc.wantInstance, fake.calls(t))
			}
		})
	}
}

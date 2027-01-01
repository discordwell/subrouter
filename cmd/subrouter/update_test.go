//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// buildMark is changed in a copy of this test's binary (buildOf), which is then a build of the program: "SRBUILD", its version,
// what is wrong with it, and where its releases are.
var buildMark = "SRBUILD|                                                                                "

// runBuild is main of such a copy.
func runBuild() bool {
	words := strings.Split(strings.TrimSpace(buildMark), "|")
	if len(words) < 4 {
		return false
	}
	version, fault := words[1], words[2]
	releases, fetchSettings, fetchLocalDaemonUsage, fetchChatLine = words[3], srRunner.daemonSettings, srRunner.localDaemonUsageStatuses, srRunner.chatLine
	if _, err := os.Stat(filepath.Join(storepath.StateDir(), "daemon-has-a-version")); err == nil { // where else each copy of this binary says devel
		fetchSettings = func(r srRunner, ctx context.Context, ways bool) (proxy.SettingsReport, bool, error) {
			page, there, err := r.daemonSettings(ctx, ways)
			page.Version = cmp.Or(versionOf(ctx, fmt.Sprintf("/proc/%d/exe", page.PID)), page.Version)
			return page, there, err
		}
	}
	quietDownload, buildAsked, retiredIdle = 3*time.Second, 100*time.Millisecond, time.Second
	sshPatience, sshPause = 8*time.Second, 200*time.Millisecond
	askedFor, askRest = time.Second, 200*time.Millisecond
	trialEnough, trialLeast, trialMost, trialEvery, trialSilence = 20, 0, 2*time.Second, 100*time.Millisecond, time.Second
	tenMinutes := trialWatch
	trialWatch = func() time.Duration { // which are over at once, but when the test says that they are not
		if _, err := os.Stat(filepath.Join(storepath.StateDir(), "on-trial")); err == nil {
			return tenMinutes()
		}
		return 0
	}
	args, err := os.Args[1:], error(nil)
	usagePageBudget = 2 * time.Second
	lock := filepath.Join(storepath.StateDir(), "one-lock")
	if args[0] == "serve" { // every worker needs it for a moment, as that of sessions.json
		if held, err := fsutil.LockFile(context.Background(), lock); err == nil {
			_ = held.Close()
		}
	}
	switch {
	case fault == "ssh":
		err = pretendSSH(args)
	case args[0] == "version":
		fmt.Printf("subrouter %s (commit 0123, built today, go)\n", version)
	case args[0] == "supervise" && fault == "0.2.0":
		err = errors.New("flag provided but not defined: -check")
	case args[0] == "supervise" && fault == "noflag":
		err = errors.New("flag provided but not defined: -worker-stop-grace")
	case args[0] == "supervise" && os.Getenv("SUBROUTER_TEST_SUPERVISOR_BEFORE") != "":
		err = superviseAsBefore(args[1:])
	case args[0] == "supervise":
		anHour := heldFor
		heldFor = func() time.Duration { // which is over when the test says so
			if _, err := os.Stat(filepath.Join(storepath.StateDir(), "an-hour-later")); err == nil {
				return 0
			}
			return anHour()
		}
		if err = superviseBadly(fault, args[1:]); err == nil {
			err = supervise(args[1:])
		}
	case args[0] != "serve":
		err = runForProgram("sr", args)
	case fault == "dead" || fileID(filepath.Join(storepath.StateDir(), "none-starts")) != "":
		err = errors.New("this build is broken")
	case fault == "slow":
		time.Sleep(3 * time.Second)
		err = serve(args[1:])
	case fault == "late":
		time.Sleep(3 * time.Second)
		err = errors.New("this build is broken")
	case fault == "dies":
		time.AfterFunc(6*time.Second, func() { os.Exit(7) })
		err = serve(args[1:])
	case fault == "mute", fault == "locks":
		time.AfterFunc(1500*time.Millisecond, func() {
			if fault == "locks" {
				_, _ = fsutil.LockFile(context.Background(), lock)
			}
			_ = syscall.Kill(os.Getpid(), syscall.SIGSTOP)
		})
		err = serve(args[1:])
	case fault == "" || strings.HasPrefix(fault, "sup-"):
		err = serve(args[1:])
	default:
		err = serveBadly(fault)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(max(1, commandExit(io.Discard, "", err)))
	}
	return true
}

// superviseBadly is what is wrong with a build as a supervisor, although it is good as a worker and says that it could be both.
func superviseBadly(fault string, args []string) error {
	text, check := os.Getenv(handoverEnv), slices.Contains(args, "--check")
	switch {
	case fault == "sup-refuses" && check && text != "":
		return errors.New("no socket came over")
	case fault == "sup-unaware": // of what a supervisor leaves the next one, as any from before 2026-12-27
		_ = os.Unsetenv(handoverEnv)
	case fault == "sup-dies" && !check:
		if text == "" {
			startAsWanted(args)
		}
		return errors.New("this build is broken")
	case fault == "sup-late" && !check && text != "":
		fmt.Println("a new build begins")
		time.Sleep(2 * time.Second)
	case fault == "sup-kills" && !check && text != "":
		var given handover
		_ = json.Unmarshal([]byte(text), &given)
		return syscall.Kill(given.Worker.PID, syscall.SIGKILL)
	}
	return nil
}

// serveBadly is a build that comes up and is no good. What it says of itself stands here word for word: a build reads it of others,
// older and newer. Its name goes into the file "answered" beside config.json when it answers anybody but its supervisor.
func serveBadly(fault string) error {
	settings, _, _, _ := config.Load(storepath.StateDir())
	said := map[string]string{
		"fewer":  `"accounts":3`,
		"fewer-": `"accounts":3`, // from before 2026-12-27: it says so on control.sock and not on its line
		"open":   `"accounts":5`,
		"silent": `"accounts":5`,
		"untold": `"accounts":5,"untold":"flag provided but not defined: -worker-stop-grace"`,
	}[fault]
	var counted atomic.Int64
	var logins atomic.Value
	if fault == "refuses" || fault == "loses" || fault == "bars" || fault == "unready" {
		before, _, _ := (srRunner{}).daemonSettings(context.Background(), false)
		for tries := 0; fault == "loses" && len(before.Logins) == 0 && tries < 100; tries++ { // two workers may change places just now
			time.Sleep(20 * time.Millisecond)
			before, _, _ = (srRunner{}).daemonSettings(context.Background(), false)
		}
		logins.Store(before.Logins) // null where nobody answers, as for the first worker, and then nobody misses any
	}
	handed, err := handedSockets()
	if err != nil {
		return err
	}
	control, program := os.Getenv(supervisorSocketEnv), ""
	if handed == nil {
		supervisor, err := supervisorOf(parentArgs)
		if err != nil {
			return err
		}
		control, program = supervisor.ControlSocket, supervisor.WorkerBin
	}
	page := fmt.Sprintf(`{"settings":{"public_listen":%q},"supervisor":%q`, settings.PublicListen, control)
	if fault != "old" { // a good one, from before sr update
		page += fmt.Sprintf(`,"program":%q,"pid":%d,"version":"devel",%s`, program, os.Getpid(), cmp.Or(said, `"accounts":5`))
	}
	whole := func() string {
		if names, judged := logins.Load().([]string); judged {
			has, _ := json.Marshal(names)
			callers := []byte("[]")
			if turns := counted.Load(); turns > 0 {
				how := map[string]string{"refuses": "refused", "bars": "barred", "unready": "served"}[fault]
				hash := func(of string) string { sum := sha256.Sum256([]byte(of)); return fmt.Sprintf("%x", sum[:8]) }
				login := hash("Bearer x\n\n") // that of claudeTurnBy, who names no chat, as every build tells its callers apart
				callers = fmt.Appendf(nil, `[{"id":%q,"login":%q,"path":%q,"last":%q,"in_a_row":%d,"turns":{%[4]q:%[5]d},"seen":"2026-12-29T00:00:00Z"}]`,
					hash(login+"\n127.0.0.1\n"+claudeTurns), login, claudeTurns, how, turns)
			}
			return fmt.Sprintf(`%s,"logins":%s,"callers":%s}`, page, has, callers)
		}
		return page + "}"
	}
	line, err := inheritedListenerFromEnv()
	if err != nil {
		return err
	}
	leaving := make(chan struct{})
	bad := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-leaving: // it is broken, and leaves as every build does
			w.Header().Set("Connection", "close")
		default:
		}
		if r.TLS != nil && fault != "open" {
			w.WriteHeader(http.StatusUnauthorized)
		} else if r.URL.Path == claudeTurns {
			if status := map[string]int{"refuses": http.StatusServiceUnavailable, "bars": http.StatusUnauthorized, "unready": http.StatusOK}[fault]; status != 0 {
				counted.Add(1)
				w.WriteHeader(status)
			}
		}
		_, _ = io.WriteString(w, whole())
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if file, err := os.OpenFile(filepath.Join(storepath.StateDir(), "answered"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			_, _ = io.WriteString(file, fault+"\n")
			_ = file.Close()
		}
		bad(w, r)
	})
	outside := func(public net.Listener) {
		if fault == "silent" {
			_ = public.Close()
			return
		}
		server := httptest.NewUnstartedServer(handler)
		server.Listener = public
		server.StartTLS()
	}
	commands := func() {
		// The real serve too has the path only up to two seconds after it is ready, and until then the one before it answers there.
		time.AfterFunc(time.Second, func() {
			keepControlSock(filepath.Join(canonicalDir(storepath.StateDir()), controlSockName), func() error { return nil }, handler, leaving, slog.Default())
		})
	}
	if handed == nil {
		public, err := inheritedListenerNamed(publicListenerFDEnv)
		if err != nil {
			return err
		}
		outside(public)
	}
	loses := func() {
		if names, _ := logins.Load().([]string); fault == "loses" && len(names) > 0 {
			time.AfterFunc(300*time.Millisecond, func() { logins.Store(names[1:]) })
		}
	}
	if handed == nil || fault == "fewer-" {
		commands()
		loses()
	}
	told := make(chan os.Signal, 1)
	signal.Notify(told, retireSignal)
	go func() {
		<-told
		close(leaving)
		if handed != nil {
			for _, listener := range handed {
				_ = listener.Close()
			}
			time.Sleep(time.Second)
			os.Exit(0)
		}
	}()
	began := time.Now()
	return http.Serve(line, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case fault == "unready" && r.URL.Path == "/_subrouter/ready" && time.Since(began) < 4*time.Second:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path != servePath || r.Method == http.MethodGet && fault != "fewer-":
			bad(w, r)
		case r.Method == http.MethodGet:
			http.NotFound(w, r)
		default:
			if public := handed[handedPublic]; public != nil {
				outside(public)
			}
			go func() { _ = http.Serve(handed[handedPrivate], handler) }()
			commands()
			loses()
			w.WriteHeader(http.StatusNoContent)
		}
	}))
}

// buildOf makes a build at path.
func buildOf(t *testing.T, path, version, fault, releases string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	mark := fmt.Sprintf("%-*s", len(buildMark), strings.Join([]string{"SRBUILD", version, fault, releases}, "|"))
	if len(mark) > len(buildMark) || !bytes.Contains(program, []byte(buildMark)) {
		t.Fatalf("this binary cannot be made a build with the mark %q", mark)
	}
	// A process that a test beside this one forks meanwhile has the file open for writing too, and Linux starts no such program.
	syscall.ForkLock.RLock()
	err = os.WriteFile(path, bytes.ReplaceAll(program, []byte(buildMark), []byte(mark)), 0o755)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		runCommand(t, "/usr/bin/codesign", "-f", "-s", "-", "-i", "subrouter", path)
	}
	return path
}

// slowProvider answers a turn that asks for a long one until the test ends it, one with a bad login 401, and any other at once.
func slowProvider(t *testing.T) (url string, end func()) {
	t.Helper()
	ended := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte("a long one")) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n")
			_ = http.NewResponseController(w).Flush()
			select {
			case <-ended:
				_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				return
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, sync.OnceFunc(func() { close(ended) })
}

func claudeTurnAt(address, text string) (*http.Response, error) {
	return claudeTurnBy(http.DefaultClient, address, text)
}

func claudeTurnBy(client *http.Client, address, text string) (*http.Response, error) {
	request, err := http.NewRequest(http.MethodPost, "http://"+address+claudeTurns, strings.NewReader(`{"model":"claude-opus-4-6","max_tokens":1,"messages":[{"role":"user","content":"`+text+`"}]}`))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer x")
	return client.Do(request)
}

func arrivesWhole(t *testing.T, long *http.Response, when string) {
	t.Helper()
	defer long.Body.Close()
	if whole, err := io.ReadAll(long.Body); err != nil || !strings.Contains(string(whole), "message_stop") {
		t.Errorf("the long answer broke %s: %v %.200q", when, err, whole)
	}
}

// updatedMachine is a machine whose daemon runs a build under a supervisor.
type updatedMachine struct {
	supervisedChild
	program, folder, home, address, claude, releases string
	start                                            func() (stopped bool)
}

// machineOf says what is special about one.
type machineOf struct {
	provider, releases string
	fault              string // of the build v9.9.1 that it runs
	ready              string // how long its supervisor waits for a worker; 30s
	supervisor         string // the name of the file beside the program that its supervisor is started from; the program
	real, holds        string // a real program that it runs in place of a made-up one, and one that is its supervisor
	env, args          []string
}

// updatable starts a machine whose daemon runs the build v9.9.1.
func updatable(t *testing.T, of machineOf) *updatedMachine {
	t.Helper()
	home, folder := startFilesHome(t), claudeSocketTestDir(t)
	private, public := reserveSupervisorAddress(t), reserveSupervisorAddress(t)
	claude := filepath.Join(folder, "claude.sock")
	putFile(t, config.PathIn(filepath.Join(home, "state")), fmt.Sprintf(`{"listen":%q,"public_listen":%q,"claude_socket":%q}`, private, public, claude))
	if os.Geteuid() == 0 {
		runCommand(t, "chown", "65534:65534", folder)
	}
	if err := errors.Join(os.Chmod(folder, 0o755), os.Mkdir(filepath.Join(folder, "bin"), 0o755)); err != nil {
		t.Fatal(err)
	}
	m := &updatedMachine{folder: folder, home: home, address: private, claude: claude, releases: of.releases}
	m.program = buildOf(t, filepath.Join(folder, "bin", "subrouter"), "v9.9.1", of.fault, of.releases)
	if of.real != "" {
		runCommand(t, "cp", of.real, m.program)
	}
	supervisor := cmp.Or(of.holds, m.program)
	if of.supervisor != "" {
		supervisor = buildOf(t, filepath.Join(folder, "bin", of.supervisor), "v9.9.1", of.fault, of.releases)
	}
	m.start = func() (stopped bool) {
		t.Helper()
		m.supervisedChild, stopped = superviseWith(t, cmp.Or(of.ready, "30s"), supervisor, m.program, home, of.provider, private, of.env, append([]string{"--public-addr", public}, of.args...)...)
		return stopped
	}
	if m.start() {
		t.Fatalf("the machine does not start:\n%s", m.output.String())
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the daemon said:\n%s", m.output.String())
		}
	})
	return m
}

// build is a file with a build, which has a fault or none.
func (m *updatedMachine) build(t *testing.T, version, fault string) string {
	t.Helper()
	path := filepath.Join(m.folder, version+fault)
	if _, err := os.Stat(path); err == nil {
		return path
	}
	return buildOf(t, path, version, fault, m.releases)
}

// put gives a build the name of the program, or of the build before, by hand: nobody is told.
func (m *updatedMachine) put(t *testing.T, build, name string) {
	t.Helper()
	runCommand(t, "cp", build, name+".by-hand")
	if err := os.Rename(name+".by-hand", name); err != nil {
		t.Fatal(err)
	}
}

func (m *updatedMachine) command(args ...string) *exec.Cmd {
	// With the umask of a careful root, whose daemon is another user.
	command := exec.Command("/bin/sh", append([]string{"-c", `umask 077; exec "$0" "$@"`, m.program}, args...)...)
	command.Env = append(slices.Clone(m.cmd.Env), "SUBROUTER_LOCAL_BASE_URL=") // what keeps the other tests from this machine's daemon
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return command
}

func (m *updatedMachine) serving(t *testing.T) int {
	t.Helper()
	return getSupervisorStatus(t, m.control).Worker.PID
}

// says is what a command told its caller, and whether it went well.
func (m *updatedMachine) says(t *testing.T, said string, err error, good bool, pattern string) {
	t.Helper()
	if said = strings.TrimSpace(said); (err == nil) != good || !regexp.MustCompile("(?s)^"+pattern+"$").MatchString(said) {
		t.Fatalf("it said %q (%v), want %q", said, err, pattern)
	}
}

// good and refused are an update as a person gives it. changed is whether another worker serves afterwards.
func (m *updatedMachine) good(t *testing.T, pattern string, args ...string) (changed bool) {
	t.Helper()
	return m.update(t, true, pattern, args...)
}

func (m *updatedMachine) refused(t *testing.T, pattern string, args ...string) (changed bool) {
	t.Helper()
	return m.update(t, false, pattern, args...)
}

func (m *updatedMachine) update(t *testing.T, good bool, pattern string, args ...string) bool {
	t.Helper()
	before := m.serving(t)
	said, err := m.command(append([]string{"update"}, args...)...).CombinedOutput()
	m.says(t, string(said), err, good, pattern)
	return m.serving(t) != before
}

// has is each file beside the program, with the version that it is.
func (m *updatedMachine) has(t *testing.T, builds string) {
	t.Helper()
	var all []string
	names, _ := filepath.Glob(m.program + "*")
	for _, name := range names {
		all = append(all, filepath.Base(name)+" "+versionOf(t.Context(), name))
	}
	if got := strings.Join(all, ", "); got != builds {
		t.Fatalf("beside the program are %s; want %s", got, builds)
	}
	if info, err := os.Stat(m.program); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("the program is %v (%v), and the daemon's own user may not start it", info, err)
	}
}

// until waits for something to be so of the machine's supervisor.
func (m *updatedMachine) until(t *testing.T, what string, so func(supervisorControlStatus) bool) (status supervisorControlStatus) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		status, err := fetchSupervisorStatus(m.control)
		if err == nil && so(status) {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("not %s: %+v, %v", what, status, err)
		}
	}
}

// statusSays waits until sr status prints a line. A worker that was just started takes commands a moment later.
func (m *updatedMachine) statusSays(t *testing.T, pattern string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		status, err := m.command("status").CombinedOutput()
		if err == nil && regexp.MustCompile("(?m)^"+pattern+"$").Match(status) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sr status does not say it: %v %s", err, status)
		}
	}
}

// kill ends the worker that serves, and returns once another one does.
func (m *updatedMachine) kill(t *testing.T) (status supervisorControlStatus) {
	t.Helper()
	pid := m.serving(t)
	_ = syscall.Kill(pid, syscall.SIGKILL)
	return m.until(t, "served by another worker", func(now supervisorControlStatus) bool { return now.Worker.PID != pid })
}

// begin starts a command and returns once a worker process is there that was not before.
func (m *updatedMachine) begin(t *testing.T, command *exec.Cmd) {
	t.Helper()
	workers := func() []string {
		found, _ := exec.Command("pgrep", "-f", m.program+`(\.new)? serve`).Output()
		return strings.Fields(string(found))
	}
	before := workers()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); !slices.ContainsFunc(workers(), func(pid string) bool { return !slices.Contains(before, pid) }); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no worker of the new build was started")
		}
	}
}

// serves has one turn answered, before half a minute is over.
func (m *updatedMachine) serves(t *testing.T, when string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		answer, err := claudeTurnBy(client, m.address, "hi")
		if err == nil {
			_ = answer.Body.Close()
			if answer.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) || m.exitedBy(0) {
			t.Fatalf("%s nobody serves: %v %v", when, answer, err)
		}
	}
}

// long is an answer that takes its time, on a connection that was used before, as an agent's is.
func (m *updatedMachine) long(t *testing.T) *http.Response {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{}}
	first, err := claudeTurnBy(client, m.address, "hi")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, first.Body)
	_ = first.Body.Close()
	long, err := claudeTurnBy(client, m.address, "a long one")
	if err != nil || long.StatusCode != http.StatusOK {
		t.Fatalf("the long answer does not begin: %v %v", long, err)
	}
	return long
}

// agent works on the machine all the while, and none of its turns may fail.
func (m *updatedMachine) agent(t *testing.T) (rest func()) {
	t.Helper()
	return m.agentBy(t, &http.Client{Transport: &http.Transport{}})
}

func (m *updatedMachine) agentBy(t *testing.T, client *http.Client) (rest func()) {
	t.Helper()
	done, ended, turns := make(chan struct{}), make(chan struct{}), 0
	var failed []string
	go func() {
		defer close(ended)
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			response, err := claudeTurnBy(client, m.address, "hi")
			if err == nil {
				_, err = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
			if turns++; err != nil || response.StatusCode != http.StatusOK {
				failed = append(failed, fmt.Sprint(response, err))
			}
		}
	}()
	rest = sync.OnceFunc(func() {
		close(done)
		<-ended
		if len(failed) > 0 || turns < 20 {
			t.Errorf("%d of %d turns beside the updates failed: %.900s", len(failed), turns, strings.Join(failed, "\n"))
		}
	})
	t.Cleanup(rest)
	return rest
}

// The one command that updates a machine: builds that are no good, a shell that dies, the same again, back, forth, and two at once.
// An agent works on all the while and none of its turns fails, and one long answer arrives whole. The supervisor and each good
// build are the real ones.
func TestUpdate(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: a dozen real updates one after the other")
	}
	t.Parallel()
	provider, end := slowProvider(t)
	m := updatable(t, machineOf{provider: provider})
	long := m.long(t)
	m.agent(t)
	const still = "nothing changed, devel still serves: "

	text := filepath.Join(m.folder, "text")
	putFile(t, text, "nothing that runs")
	const fewer = "it has 3 accounts, and the one before had 5"
	if m.refused(t, "that build does not run on this machine", text) ||
		m.refused(t, "no build from before is kept here", "previous") ||
		m.refused(t, still+"worker exited before readiness: exit status 1", m.build(t, "v9.9.2", "dead")) ||
		m.refused(t, still+"it could not be the supervisor of this machine: exit status 1: flag provided but not defined: -worker-stop-grace", m.build(t, "v9.9.2", "noflag")) ||
		m.refused(t, still+"it is from before a build could take over while another one serves. "+backByHand(), m.build(t, "v0.2.0", "0.2.0")) ||
		m.refused(t, still+fewer, m.build(t, "v9.9.2", "fewer")) {
		t.Fatal("another worker serves after a build that never served")
	}
	if heard, err := os.ReadFile(filepath.Join(m.home, "state", "answered")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a build with fewer accounts answered somebody: %s %v", heard, err)
	}
	for fault, why := range map[string]string{
		"open":   "it lists the accounts at the public address for anybody, with no token",
		"silent": "it does not answer at the public address",
		"fewer-": fewer,
	} {
		m.refused(t, still+why, m.build(t, "v9.9.2", fault))
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) { // the worker takes commands a moment later
			said, err := m.command("config").CombinedOutput()
			if err == nil && strings.Contains(string(said), m.address) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("after %s the daemon does not answer as before: %s %v", fault, said, err)
			}
		}
	}
	m.has(t, "subrouter v9.9.1")

	// The terminal closes just as the new worker starts, and somebody presses Ctrl-C.
	var said bytes.Buffer
	update := m.command("update", m.build(t, "v9.9.2", ""))
	update.Stdout, update.Stderr = &said, &said
	m.begin(t, update)
	for _, sent := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM} {
		_ = syscall.Kill(-update.Process.Pid, sent)
	}
	err := update.Wait()
	m.says(t, said.String(), err, true, "v9.9.2 serves now, with 5 accounts. Before: devel. .* Back to v9.9.1: sr update previous")
	m.has(t, "subrouter v9.9.2, subrouter.previous v9.9.1")

	// The line was lost, so the same is typed again.
	if m.good(t, "v9.9.2 serves already. Nothing changed", m.build(t, "v9.9.2", "")) {
		t.Fatal("the same build again changed the worker")
	}
	m.has(t, "subrouter v9.9.2, subrouter.previous v9.9.1")

	m.good(t, "v9.9.1 serves now, .*", "previous")
	m.has(t, "subrouter v9.9.1, subrouter.previous v9.9.2")
	m.good(t, "v9.9.2 serves now, .*", "previous")
	m.has(t, "subrouter v9.9.2, subrouter.previous v9.9.1")

	// The line broke, and the same is typed again while the first still runs.
	slow := m.command("update", m.build(t, "v9.9.3", "slow"))
	m.begin(t, slow)
	m.good(t, "Another update is running. This one waits for its end\nv9.9.3 serves already. Nothing changed", m.build(t, "v9.9.3", "slow"))
	if err := slow.Wait(); err != nil {
		t.Fatalf("the first of two updates: %v", err)
	}
	m.has(t, "subrouter v9.9.3, subrouter.previous v9.9.2")

	// The build before does not come up any more. It stays where it is.
	m.put(t, m.build(t, "v9.9.2", "dead"), m.program+".previous")
	m.refused(t, still+"worker exited before readiness: exit status 1", "previous")
	m.has(t, "subrouter v9.9.3, subrouter.previous v9.9.2")

	end()
	arrivesWhole(t, long, "beside the updates")
}

// A build that comes up well and then fails its clients: it turns them away, a login works no more with it, or its worker ends minutes
// later, when nobody looks any more. The one before serves again within seconds, by itself, and no connection is refused and no long
// answer cut. The command says why, and so does sr status until the next build is good.
func TestABuildThatFailsItsClientsIsTakenBack(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: several real updates")
	}
	t.Parallel()
	provider, end := slowProvider(t)
	for supervisor, env := range map[string][]string{"by the supervisor": nil, "by sr update, under a supervisor from before": {supervisorBefore}} {
		t.Run(supervisor, func(t *testing.T) {
			t.Parallel()
			m := updatable(t, machineOf{provider: provider, env: env})
			long := m.long(t)
			for _, bad := range [][2]string{ // in this order: a build that leaves still answers sr for a moment
				{"refuses", `it does not serve its clients: it fails 1 of 1 callers who had been served \(it answered 0 turns, refused \d+ itself\)`},
				{"bars", `it does not serve its clients: it fails 1 of 1 callers who had been served \(it answered 0 turns, turned \d+ away at the door\)`},
				{"loses", `it has no working login any more for codex copper@example.com .*`},
			} {
				fault, why := bad[0], bad[1]
				rest := m.turns(t)
				m.refused(t, `(v9.9.2 serves now, .*\n)?nothing changed, devel still serves: `+why, m.build(t, "v9.9.2", fault))
				if turned := rest(); turned > 200 || (turned > 0) != (fault != "loses") {
					t.Errorf("while a build that %s was tried %d turns were refused", fault, turned)
				}
				m.has(t, "subrouter v9.9.1")
				if env == nil {
					m.statusSays(t, `v9\.9\.2 was refused at \d\d:\d\d \(`+why+`\), so the build before serves\. When it is mended: sr update`)
				}
			}
			rest := m.agent(t)
			m.good(t, `v9.9.3 serves now, .*\nIn its first \d+ seconds it answered \d+ turns and failed none itself\. Back to v9.9.1: sr update previous`, m.build(t, "v9.9.3", ""))
			if now := getSupervisorStatus(t, m.control); len(now.Says) > 0 {
				t.Errorf("after a good update it still says %q", now.Says)
			}
			rest() // a worker that dies cuts what it is answering
			if env == nil {
				m.refused(t, `v9.9.4 serves now, .*nothing changed, devel still serves: it does not serve its clients: it does not answer the supervisor`, m.build(t, "v9.9.4", "mute"))
				m.has(t, "subrouter v9.9.3, subrouter.previous v9.9.1")
				m.onTrial(t)
				m.good(t, "v9.9.4 serves now, .*", m.build(t, "v9.9.4", "dies"))
				m.has(t, "subrouter v9.9.4, subrouter.previous v9.9.3")
				m.until(t, "back at the build before", func(now supervisorControlStatus) bool { return now.Worker.File == fileID(m.program+".previous") })
				m.statusSays(t, `v9\.9\.4 was refused at \d\d:\d\d \(after \d+s its worker ended: exit status 7\), so the build before serves\. When it is mended: sr update`)
			}
			end()
			arrivesWhole(t, long, "beside builds that were taken back")
		})
	}
}

// moodyProvider serves turns by HTTP and, for Codex, on a socket. It calls "nonsense" wrong, and while it is in a mood it says that
// to all, or nothing at all.
func moodyProvider(t *testing.T) (url string, mood *atomic.Int64) {
	t.Helper()
	mood = new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			socket, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer socket.Close()
			for answer := 0; err == nil; answer++ {
				if _, _, err = socket.ReadMessage(); err == nil {
					err = socket.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"type":"response.completed","response":{"id":"r%d","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, answer))
				}
			}
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch says := int(mood.Load()); {
		case bytes.Contains(body, []byte("nonsense")):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"nonsense"}}`)
		case says < 0:
			<-r.Context().Done()
		case says > 0:
			w.WriteHeader(says)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"moody"}}`)
		default:
			_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
		}
	}))
	t.Cleanup(server.CloseClientConnections)
	return server.URL, mood
}

// A good build stays, whatever strangers, a client that has lost its way, a provider and a person do in its ten minutes. On 2026-12-29
// 24 requests with no token at a quiet box's public address took one back, and so did one client that looped on a 400, a silent
// provider and an empty pool. The turns on a Codex socket count as well, and are all that this machine has at first.
func TestAGoodBuildIsNotTakenBackForWhatOthersDo(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it waits for a provider that is silent in real time")
	}
	t.Parallel()
	provider, mood := moodyProvider(t)
	m := updatable(t, machineOf{provider: provider})
	over := m.onTrial(t)
	settings, _, _, err := config.Load(filepath.Join(m.home, "state"))
	if err != nil {
		t.Fatal(err)
	}
	var working sync.WaitGroup
	done := make(chan struct{})
	rest := sync.OnceFunc(func() { close(done); working.Wait() })
	t.Cleanup(rest)
	ended := func(pause time.Duration) bool {
		select {
		case <-done:
			return true
		case <-time.After(pause):
			return false
		}
	}
	working.Go(func() { // Codex, which opens its socket again when it is told to
		for !ended(0) {
			socket, _, err := websocket.DefaultDialer.Dial("ws://"+m.address+"/backend-api/codex/responses", http.Header{"Authorization": {"Bearer x"}, "Session-Id": {"codex-1"}})
			for err == nil && !ended(20*time.Millisecond) {
				if err = socket.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.2-codex","input":[]}`)); err == nil {
					_, _, err = socket.ReadMessage()
				}
			}
			if socket != nil {
				_ = socket.Close()
			}
		}
	})
	ask := func(clients int, says int64) {
		mood.Store(says)
		defer mood.Store(0)
		var asked sync.WaitGroup
		for range clients {
			asked.Go(func() {
				if response, err := claudeTurnBy(&http.Client{Timeout: proxy.LateAfter + 2*time.Second}, m.address, "hi"); err == nil {
					_ = response.Body.Close()
				}
			})
		}
		asked.Wait()
	}
	time.Sleep(time.Second)
	m.good(t, `v9.9.2 serves now, .*\nIn its first \d+ seconds it answered \d\d+ turns and failed none itself\. Back to .*`, m.build(t, "v9.9.2", ""))
	over()
	m.supervisedBy(t, m.program)
	m.onTrial(t)
	ask(6, 0)
	time.Sleep(time.Second)
	before := m.serving(t)
	changed := func() bool { // all of them come when the new build serves
		for !ended(20 * time.Millisecond) {
			if now, err := fetchSupervisorStatus(m.control); err == nil && now.Worker.PID != before {
				return true
			}
		}
		return false
	}
	working.Go(func() {
		for changed() && !ended(20*time.Millisecond) {
			if response, err := claudeTurnBy(http.DefaultClient, m.address, "nonsense"); err == nil {
				_ = response.Body.Close()
			}
		}
	})
	scanner := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	for _, token := range []string{"", "Bearer guessed"} {
		working.Go(func() {
			for changed() && !ended(20*time.Millisecond) {
				request, _ := http.NewRequest(http.MethodPost, "https://"+settings.PublicListen+claudeTurns, strings.NewReader("{}"))
				if token != "" {
					request.Header.Set("Authorization", token)
				}
				if response, err := scanner.Do(request); err == nil {
					_ = response.Body.Close()
				}
			}
		})
	}
	m.good(t, `v9.9.3 serves now, .*\nIn its first \d+ seconds it answered \d+ turns and failed none itself; besides, \d+ (was|were) refused as a wrong request.*`, m.build(t, "v9.9.3", ""))
	time.Sleep(4 * time.Second)
	good := func(when string) {
		t.Helper()
		if now := getSupervisorStatus(t, m.control); now.Worker.File != fileID(m.program) || versionOf(t.Context(), m.program) != "v9.9.3" || len(now.Says) > 0 {
			t.Fatalf("a good build was taken back %s: %+v", when, now)
		}
	}
	good("while strangers and a lost client ask")
	ask(1, 0)
	ask(12, -1)
	good("when the provider was silent")
	ask(12, http.StatusTooManyRequests)
	if said, err := m.command("claude", "remove", "harbor").CombinedOutput(); err != nil {
		t.Fatalf("a person takes an account away: %v %s", err, said)
	}
	time.Sleep(4 * time.Second)
	good("when a person took an account away")
}

// Whatever became of the build before, a machine has a daemon, and the build before serves as soon as it starts again. Until 2026-12-29
// one exit of a good worker in its ten minutes ended the supervisor there, and each start of the service after it: the program was
// refused, and the build before did not start.
func TestAMachineIsNeverWithoutADaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: several real updates")
	}
	t.Parallel()
	for name, spoil := range map[string]func(t *testing.T, m *updatedMachine, before string){
		"it is broken": func(t *testing.T, m *updatedMachine, before string) {
			m.put(t, m.build(t, "v9.9.1", "dead"), before)
		},
		"it is gone": func(t *testing.T, _ *updatedMachine, before string) {
			if err := os.Remove(before); err != nil {
				t.Fatal(err)
			}
		},
		"it is cut short": func(t *testing.T, _ *updatedMachine, before string) {
			runCommand(t, "/bin/sh", "-c", `head -c 3000000 "$0" > "$0.cut" && chmod 755 "$0.cut" && mv "$0.cut" "$0"`, before)
		},
		"config.json ends in the middle": func(t *testing.T, m *updatedMachine, _ string) { // its last good copy counts
			putFile(t, config.PathIn(filepath.Join(m.home, "state")), `{"listen":`)
		},
		"nothing starts for a while": func(t *testing.T, m *updatedMachine, _ string) {
			putFile(t, filepath.Join(m.home, "state", "none-starts"), "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := updatable(t, machineOf{provider: friendlyProvider(t).URL})
			before, nothing := m.program+".previous", filepath.Join(m.home, "state", "none-starts")
			file := config.PathIn(filepath.Join(m.home, "state"))
			settings, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			m.onTrial(t)
			m.good(t, "v9.9.2 serves now, .*", m.build(t, "v9.9.2", ""))
			spoil(t, m, before)
			pid := m.serving(t)
			_ = syscall.Kill(pid, syscall.SIGKILL)
			if fileID(nothing) != "" {
				m.until(t, "saying that nobody serves", func(now supervisorControlStatus) bool {
					return slices.ContainsFunc(now.Says, func(line string) bool { return strings.HasPrefix(line, "Nobody serves") })
				})
				if said, err := m.command("status").CombinedOutput(); err == nil || !strings.Contains(string(said), "Nobody serves, and the supervisor tries again and again: ") {
					t.Errorf("sr status keeps back why nobody serves: %v %s", err, said)
				}
				_ = os.Remove(nothing)
			}
			m.until(t, "served by another worker", func(now supervisorControlStatus) bool { return now.Worker.PID != pid })
			m.serves(t, "after one exit")
			putFile(t, file, string(settings))

			for range 5 { // more often than a build may be started in ten minutes
				_ = m.cmd.Process.Kill()
				<-m.exited
				if m.start() {
					t.Fatalf("the service does not start again:\n%s", m.output.String())
				}
				m.serves(t, "after a restart")
			}
			if strings.HasSuffix(name, "broken") || strings.HasSuffix(name, "short") {
				m.statusSays(t, `v9\.9\.2 was refused at .*, and serves all the same: subrouter\.previous does not start .*`)
				m.put(t, m.build(t, "v9.9.1", ""), before)
				m.until(t, "back at the build before", func(now supervisorControlStatus) bool { return now.Worker.File == fileID(before) })
				m.statusSays(t, `v9\.9\.2 was refused at .*, so the build before serves\. .*`)
			}
			m.good(t, "v9.9.3 serves now, .*", m.build(t, "v9.9.3", ""))
			m.serves(t, "in the end")
			m.until(t, "at the good build, with nothing to say", func(now supervisorControlStatus) bool {
				return now.Worker.File == fileID(m.program) && len(now.Says) == 0
			})
		})
	}
}

// onTrial has the ten minutes of a new build go on, and with them the supervisor in its build, until the test says that they are over.
func (m *updatedMachine) onTrial(t *testing.T) (over func()) {
	t.Helper()
	goesOn := filepath.Join(m.home, "state", "on-trial")
	putFile(t, goesOn, "")
	return func() { _ = os.Remove(goesOn) }
}

// turns works on the machine as an agent does and counts how often it is turned away. A connection that fails is no such answer.
func (m *updatedMachine) turns(t *testing.T) (rest func() (refused int)) {
	t.Helper()
	done, ended, refused := make(chan struct{}), make(chan struct{}), 0
	go func() {
		defer close(ended)
		for client := (&http.Client{Transport: &http.Transport{}}); ; time.Sleep(20 * time.Millisecond) {
			select {
			case <-done:
				return
			default:
			}
			response, err := claudeTurnBy(client, m.address, "hi")
			if err != nil {
				t.Errorf("a connection was refused: %v", err)
				continue
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK {
				refused++
			}
		}
	}()
	rest = sync.OnceValue(func() int { close(done); <-ended; return refused })
	t.Cleanup(func() { rest() })
	return rest
}

// The same under a supervisor from before 2026-12-27, which starts what has the program's name and nothing else.
func TestUpdateUnderASupervisorFromBefore(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: several real updates")
	}
	t.Parallel()
	provider, end := slowProvider(t)
	m := updatable(t, machineOf{provider: provider, env: []string{supervisorBefore}})
	long, rest := m.long(t), m.agent(t)
	const still = "nothing changed, devel still serves: "
	for fault, why := range map[string]string{
		"dead":   "worker exited before readiness: exit status 1",
		"fewer":  "it has 3 accounts, and the one before had 5",
		"open":   "it lists the accounts at the public address for anybody, with no token",
		"silent": "it does not answer at the public address",
		"untold": "it could not be the supervisor of this machine: flag provided but not defined: -worker-stop-grace",
		"old":    "it is from before sr update, and does not say how many accounts it has",
	} {
		m.refused(t, still+why, m.build(t, "v9.9.2", fault))
	}
	m.has(t, "subrouter v9.9.1")
	m.good(t, "v9.9.2 serves now, with 5 accounts. Before: devel. .* Back to v9.9.1: sr update previous", m.build(t, "v9.9.2", ""))
	m.has(t, "subrouter v9.9.2, subrouter.previous v9.9.1")
	m.good(t, "v9.9.3 serves now, .*", m.build(t, "v9.9.3", ""))
	m.has(t, "subrouter v9.9.3, subrouter.previous v9.9.2")

	// A shell that is killed: the build that it was about to bring never comes up, and the next update knows which one ran.
	killed := m.command("update", m.build(t, "v9.9.4", "late"))
	m.begin(t, killed)
	_ = syscall.Kill(-killed.Process.Pid, syscall.SIGKILL)
	_ = killed.Wait()
	m.good(t, "v9.9.5 serves now, .*", m.build(t, "v9.9.5", ""))
	m.has(t, "subrouter v9.9.5, subrouter.previous v9.9.3")
	end()
	arrivesWhole(t, long, "beside the updates")
	rest()

	// The first update that a machine gets this way comes after a build that knows nothing of it, and goes back to that.
	m.put(t, m.build(t, "v9.9.0", "old"), m.program+".previous")
	m.good(t, "v9.9.0 serves now. Before: devel. .*\nIt is too old to say what its clients get. Back to v9.9.5: sr update previous", "previous")
	m.has(t, "subrouter v9.9.0, subrouter.previous v9.9.5")
	update := exec.Command(m.program+".previous", "update", "previous")
	update.Env = m.command().Env
	again, err := update.CombinedOutput()
	m.says(t, string(again), err, false, "this machine's daemon is of a build that cannot be updated so. .*sr setup.*")
}

// A supervisor from before 2026-12-27 judges no build and stays what it is, so sr update says that nobody goes on looking, and sr status
// what brings it to the build that serves. Here it was started from a file of its own, as activate-laptop-supervisor.sh does on a Mac,
// where a login alone would bring the old one again: doing what the line says is enough.
func TestASupervisorFromBeforeIsNamed(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: a real update")
	}
	t.Parallel()
	environment := []string{supervisorBefore}
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL, env: environment, supervisor: "holds-the-sockets"})
	own := filepath.Join(filepath.Dir(m.program), "holds-the-sockets")
	const alone = `(In its first \d+ seconds|Since \d\d:\d\d|Since it began) it was asked for nothing\. So nothing shows yet that it serves\. Its supervisor is of an older build, which judges none, so nobody goes on looking, and a bad build stays until somebody goes back`
	m.good(t, `v9.9.2 serves now, [^\n]*\nBack to v9.9.1: sr update previous\n`+alone, m.build(t, "v9.9.2", ""))
	m.good(t, `v9.9.2 serves already\. Nothing changed\n`+alone, m.build(t, "v9.9.2", ""))
	m.serves(t, "after the update")
	m.good(t, `v9.9.2 serves already\. Nothing changed`, m.build(t, "v9.9.2", ""))

	// It works, so sr status is silent about it, and sr doctor and --json name it (the owner, 2026-12-29).
	replace := fmt.Sprintf("cp %s %[2]s.new && mv %[2]s.new %[2]s", m.program, own)
	says := func(is bool, words string, command ...string) {
		t.Helper()
		if said, _ := m.command(command...).CombinedOutput(); strings.Contains(string(said), words) != is {
			t.Errorf("%q in sr %s: %v, want %v\n%s", words, strings.Join(command, " "), !is, is, said)
		}
	}
	says(false, "One part of subrouter", "status")
	says(true, "is from Nov 22. It works, and is renewed when it next starts: first `"+replace+"`, and then ", "doctor")
	says(true, `"needs_renewal": false`, "status", "--json")
	says(true, `"version": "v0.1.168-0.20261122223258-24c12612c893"`, "status", "--json")
	runCommand(t, "/bin/sh", "-c", replace)
	says(false, "and then", "doctor")

	environment[0] = "NOW=1" // from here on its file is another build
	_ = m.cmd.Process.Signal(syscall.SIGTERM)
	<-m.exited
	if m.start() {
		t.Fatalf("the service does not start again:\n%s", m.output.String())
	}
	m.supervisedBy(t, m.program)
	says(false, "One part of subrouter", "doctor")
}

// What a killed update, a hand or a double failure left is known to the next one: which build serves, which one is the program, and
// which one to go back to. (PATCHES section 69.2: a build that never came up stood in the program's place.)
func TestUpdateAfterOneThatWasLeftHalfway(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: a dozen real updates one after the other")
	}
	t.Parallel()
	provider, _ := slowProvider(t)
	m := updatable(t, machineOf{provider: provider})
	m.agent(t)
	kill := func(build string) {
		t.Helper()
		killed := m.command("update", build)
		m.begin(t, killed)
		_ = syscall.Kill(-killed.Process.Pid, syscall.SIGKILL)
		_ = killed.Wait()
	}

	kill(m.build(t, "v9.9.2", "late")) // and it never comes up
	m.good(t, "v9.9.3 serves now, .*", m.build(t, "v9.9.3", ""))
	m.has(t, "subrouter v9.9.3, subrouter.previous v9.9.1")

	before := m.serving(t)
	kill(m.build(t, "v9.9.4", "slow")) // and it comes to serve with nobody there to look
	for deadline := time.Now().Add(30 * time.Second); m.serving(t) == before; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the build of the killed update never served")
		}
	}
	m.good(t, "v9.9.1 serves now, .*", "previous") // whether v9.9.3 ever served, nobody knows once v9.9.4 does
	m.has(t, "subrouter v9.9.1, subrouter.previous v9.9.4")

	// Somebody copied a build over the program and told nobody. It stays there, and the worker that runs goes on.
	m.put(t, m.build(t, "v9.9.5", ""), m.program)
	if m.refused(t, "nothing changed, devel still serves: worker exited before readiness: exit status 1", m.build(t, "v9.9.2", "dead")) {
		t.Fatal("another worker serves after a build that cannot run")
	}
	m.has(t, "subrouter v9.9.5, subrouter.previous v9.9.4")
	if !m.good(t, "v9.9.5 serves now, .*", m.program) {
		t.Fatal("the program's file was another build than the one that serves, and nothing came of it")
	}
	m.has(t, "subrouter v9.9.5, subrouter.previous v9.9.4")

	// That one never comes up, and the next update is no good either: there is nothing to go back to, and it says so. The
	// new one serves then, so its file stays, and the next update gives it the name.
	m.put(t, m.build(t, "v9.9.6", "dead"), m.program)
	m.refused(t, `the new build is no good \(it does not answer at the public address\), and going back to devel failed too: worker exited before readiness: exit status 1. To try that again: sr update `+regexp.QuoteMeta(m.program), m.build(t, "v9.9.2", "silent"))
	m.has(t, "subrouter v9.9.6, subrouter.new v9.9.2, subrouter.previous v9.9.4")
	m.good(t, "v9.9.4 serves now, with 5 accounts. .*", "previous")
	m.has(t, "subrouter v9.9.4, subrouter.previous v9.9.2")

	// Somebody laid the program aside and put another in its place.
	if err := os.Rename(m.program, filepath.Join(m.folder, "aside")); err != nil {
		t.Fatal(err)
	}
	m.put(t, m.build(t, "v9.9.7", ""), m.program)
	m.good(t, "v9.9.8 serves now, .*", m.build(t, "v9.9.8", ""))
	m.has(t, "subrouter v9.9.8, subrouter.previous v9.9.2")
}

// The owner, 2026-12-29, about the way back: it has to work, "I don't think we agreed that we shouldn't need it". On that day `sr update
// previous` would have gone back by two builds on two boxes, twice. Whoever types it means the build that ran a minute ago, also where
// nobody had asked that one for anything yet.
func TestPreviousIsTheBuildThatRanBefore(t *testing.T) {
	t.Parallel()
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL})
	before := "v9.9.1"
	for _, next := range []string{"v9.9.2", "v9.9.3", "v9.9.4"} {
		m.good(t, next+` serves now, .*\nBack to `+before+`: sr update previous\n.*`, m.build(t, next, ""))
		m.good(t, before+" serves now, .*", "previous")
		m.good(t, next+" serves now, .*", "previous")
		if got := versionOf(t.Context(), m.program+".previous"); got != before {
			t.Fatalf("after %s the build before is %s, want %s", next, got, before)
		}
		before = next
	}

	// The words of upstream's sr.
	rollback := func(good bool, pattern string, args ...string) {
		t.Helper()
		said, err := m.command(append([]string{"rollback"}, args...)...).CombinedOutput()
		m.says(t, string(said), err, good, pattern)
	}
	rollback(true, "v9.9.3@[0-9a-f]{12}", "--list")
	rollback(false, "the build before is v9.9.3@[0-9a-f]{12} here, and not v9.9.1. Nothing changed", "--to", "v9.9.1")
	rollback(true, "v9.9.3 serves now, .*", "--to", "9.9.3", "--yes")
}

// A build that served for an hour is started again however often it dies. A program that keeps dying before its hour is
// over makes way for it by itself, as a worker and as the supervisor, and is not started again: not by the next exit, and not by the
// next start of the service. (step-14-must-read.md: a worker that starts and dies again and again never brought in anything else.)
func TestABuildThatKeepsDyingMakesWay(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: fifteen real starts")
	}
	t.Parallel()
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL})
	previous := m.program + ".previous"
	anHourLater := func() {
		t.Helper()
		m.serves(t, "before the hour") // until then the build is on trial
		said := filepath.Join(m.home, "state", "an-hour-later")
		putFile(t, said, "")
		m.until(t, "held", func(status supervisorControlStatus) bool {
			return status.Held == fileID(m.program) && status.Worker.File == status.Held
		})
		if err := os.Remove(said); err != nil {
			t.Fatal(err)
		}
	}
	anHourLater()
	m.good(t, "v9.9.2 serves now, .*\nBack to v9.9.1: .*", m.build(t, "v9.9.2", ""))
	m.good(t, "v9.9.3 serves now, .*\nBack to v9.9.2: .*", m.build(t, "v9.9.3", ""))
	m.has(t, "subrouter v9.9.3, subrouter.previous v9.9.2, subrouter.proven v9.9.1")
	anHourLater()
	for range 4 { // it served for its hour, so it is started again each time
		if now := m.kill(t); now.Worker.File != fileID(m.program) || len(now.Says) > 0 {
			t.Fatalf("a good build made way: %+v", now)
		}
	}
	m.good(t, "v9.9.4 serves now, .*\nBack to v9.9.3: .*", m.build(t, "v9.9.4", ""))
	m.has(t, "subrouter v9.9.4, subrouter.previous v9.9.3")
	m.serves(t, "on trial")
	m.supervisedBy(t, m.program)

	wayTo := func(now supervisorControlStatus, why string) {
		t.Helper()
		said := `v9\.9\.[45] was refused at \d\d:\d\d \(` + why + `\), so the build before serves\. When it is mended: sr update`
		if now.Worker.File != fileID(previous) || len(now.Says) != 1 || !regexp.MustCompile("^"+said+"$").MatchString(now.Says[0]) {
			t.Fatalf("the build before does not serve: %+v, want %s", now, fileID(previous))
		}
		m.statusSays(t, said)
	}
	for range 2 {
		if now := m.kill(t); now.Worker.File != fileID(m.program) {
			t.Fatalf("a build made way too early: %+v", now)
		}
	}
	wayTo(m.kill(t), "its worker ended three times in ten minutes")
	m.supervisedBy(t, previous) // which goes back as well
	wayTo(m.kill(t), "its worker ended three times in ten minutes")
	m.has(t, "subrouter v9.9.4, subrouter.previous v9.9.3")
	wayTo(m.kill(t), "its worker ended three times in ten minutes")
	if now := m.kill(t); now.Worker.File != fileID(m.program) { // that one ends as often, so the program gets another try
		t.Fatalf("the two builds do not take turns: %+v", now)
	}

	// The mended one gets the program's name, and the one that served is still there to go back to.
	m.good(t, "v9.9.5 serves now, .*\nBack to v9.9.3: .*", m.build(t, "v9.9.5", ""))
	m.has(t, "subrouter v9.9.5, subrouter.previous v9.9.3")
	m.serves(t, "on trial")
	m.until(t, "with nothing to say after a good update", func(now supervisorControlStatus) bool { return len(now.Says) == 0 })
	again := func(end syscall.Signal) supervisorControlStatus {
		t.Helper()
		_ = m.cmd.Process.Signal(end)
		<-m.exited
		for deadline := time.Now().Add(20 * time.Second); tcpAnswers(m.address); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the worker of a supervisor that is gone still has the address")
			}
		}
		if m.start() {
			t.Fatalf("the service does not start again:\n%s", m.output.String())
		}
		return getSupervisorStatus(t, m.control)
	}
	for range 4 { // stops that somebody asked for say nothing about a build
		if now := again(syscall.SIGTERM); now.Worker.File != fileID(m.program) || len(now.Says) > 0 {
			t.Fatalf("a clean restart brought the build before: %+v", now)
		}
	}
	if now := again(syscall.SIGKILL); now.Worker.File != fileID(m.program) {
		t.Fatalf("a build made way too early: %+v", now)
	}
	wayTo(again(syscall.SIGKILL), "it was started three times in ten minutes")
	if its, err := executableIdentityForProcess(m.cmd.Process.Pid); err != nil || its.Value != identityOfFile(previous) {
		t.Fatalf("the supervisor is not of the build before: %+v %v", its, err)
	}
	wayTo(again(syscall.SIGTERM), "it was started three times in ten minutes")
}

// A machine whose Codex logins are all dead is never ready, and is updated all the same (PATCHES section 151.3), also while an
// answer of the old worker goes on.
func TestUpdateOfADaemonThatIsNeverReady(t *testing.T) {
	t.Parallel()
	provider, end := slowProvider(t)
	m := updatable(t, machineOf{provider: provider, ready: "2s", args: []string{"--fetch-usage=true"}})
	long := m.long(t)
	m.good(t, "v9.9.2 serves now, with 5 accounts. .*", m.build(t, "v9.9.2", ""))
	m.has(t, "subrouter v9.9.2, subrouter.previous v9.9.1")
	end()
	arrivesWhole(t, long, "beside the update")
}

// A build that turns its clients away lets go of the sockets as soon as the build before answers, and not only once that is ready.
// They wait for that one then, and are not refused any longer.
func TestABuildThatRefusesLetsGoAtOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it waits for a worker that is ready late")
	}
	t.Parallel()
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL, fault: "unready"})
	m.serves(t, "before a bad update")
	rest := m.turns(t)
	m.refused(t, "(?s).*it does not serve its clients: .*", m.build(t, "v9.9.2", "refuses"))
	if turned := rest(); turned == 0 || turned > 100 { // in the four seconds until the build before is ready there would be 200
		t.Errorf("%d turns were refused until the build before served", turned)
	}
}

// A build that falls silent may hold a lock that each other worker waits for. The build before does not come up beside it then, and
// serves once the silent one is gone.
func TestASilentBuildKeepsNoLock(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it waits for a worker that does not come up")
	}
	t.Parallel()
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL, ready: "2s"})
	m.refused(t, "(?s).*it does not answer the supervisor.*", m.build(t, "v9.9.2", "locks"))
	m.serves(t, "after a silent build")
}

// A build of which nothing shows whether it serves is not good because a minute is over, and not because the same command is given
// again or the service is started anew. It is judged by the first who come, against whom the last build that was judged had served. On
// 2026-12-29 106 of 113 turns were refused by a build that was called good at the second try.
func TestABuildThatNobodyHasJudgedStaysOnTrial(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: several real updates")
	}
	t.Parallel()
	const bad, unknown = `it does not serve its clients: it fails 1 of 1 callers who had been served \(it answered 0 turns, refused \d+ itself\)`, "\n" + `(In its first \d+ seconds|Since \d\d:\d\d) it was asked for nothing\. So nothing shows yet that it serves\. Its supervisor goes on looking, and takes it back if it is no good\. Until somebody was served, .(sudo )?sr doctor. on the same machine says that nothing shows yet`
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL})
	m.onTrial(t)
	m.serves(t, "at first")
	m.good(t, `v9.9.2 serves now, [^\n]*\nBack to v9.9.1: sr update previous`+unknown, m.build(t, "v9.9.2", "refuses"))
	// sr doctor says that nobody has come yet, and sr status is silent, since nothing is wrong (the owner, 2026-12-29).
	m.until(t, "silent", func(now supervisorControlStatus) bool { return len(now.Says) == 0 })
	if said, _ := m.command("doctor").CombinedOutput(); !strings.Contains(string(said), "it was asked for nothing. So nothing shows yet that it serves, and its trial goes on") {
		t.Errorf("sr doctor does not say that nobody has come yet:\n%s", said)
	}
	m.good(t, `v9.9.2 serves already\. Nothing changed`+unknown, m.build(t, "v9.9.2", "refuses"))
	m.good(t, `v9.9.3 serves now, [^\n]*\nBack to v9.9.2: sr update previous`+unknown, m.build(t, "v9.9.3", "refuses")) // against whom v9.9.1 had served
	_ = m.cmd.Process.Signal(syscall.SIGTERM)
	<-m.exited
	if m.start() {
		t.Fatalf("the service does not start again:\n%s", m.output.String())
	}
	// The one before it is as bad, and nobody had asked that either. So the last one that was through its trial serves.
	m.has(t, "subrouter v9.9.3, subrouter.previous v9.9.2, subrouter.proven v9.9.1")
	rest := m.turns(t)
	m.until(t, "back at a good build", func(now supervisorControlStatus) bool { return now.Worker.File == fileID(m.program+".proven") })
	rest()
	m.statusSays(t, `v9\.9\.2 was refused at \d\d:\d\d \(`+bad+`\), so the build before serves\. .*`)

	// The worker that serves now has served hardly anybody, and the same build comes again.
	rest = m.turns(t)
	m.refused(t, `(v9.9.3 serves now, .*\n)?nothing changed, devel still serves: `+bad, m.build(t, "v9.9.3", "refuses"))
	rest()
}

// Somebody applies a setting in the first minute of a new build, and it stays the new build. Somebody starts the service anew, and the
// command says so, where it said that the worker had ended.
func TestAnUpdateAndAPersonBesideIt(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: several real updates")
	}
	t.Parallel()
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL})
	during := func(version string, person func()) (said string, err error) {
		t.Helper()
		before, out := getSupervisorStatus(t, m.control).Worker.File, bytes.Buffer{}
		update := m.command("update", m.build(t, version, ""))
		update.Stdout, update.Stderr = &out, &out
		if err := update.Start(); err != nil {
			t.Fatal(err)
		}
		m.until(t, "served by the new build", func(now supervisorControlStatus) bool { return now.Worker.File != before })
		person()
		err = update.Wait()
		return out.String(), err
	}
	said, err := during("v9.9.2", func() {
		if response, err := m.control.Post("http://supervisor/_subrouter/upgrade", "", nil); err != nil || response.StatusCode != http.StatusOK {
			t.Errorf("a setting is not applied: %v %v", response, err)
		}
	})
	m.says(t, said, err, true, "(?s)v9.9.2 serves now, .*\nBack to v9.9.1: sr update previous\n.*")
	m.has(t, "subrouter v9.9.2, subrouter.previous v9.9.1")
	if now := getSupervisorStatus(t, m.control); now.Worker.File != fileID(m.program) {
		t.Errorf("another build serves: %+v", now)
	}
	said, err = during("v9.9.3", func() {
		control := func() string { return m.cmd.Args[slices.Index(m.cmd.Args, "--control-socket")+1] }
		was := control()
		_ = m.cmd.Process.Signal(syscall.SIGTERM)
		<-m.exited
		if m.start() {
			t.Errorf("the service does not start again:\n%s", m.output.String())
		}
		if err := os.Symlink(control(), was); err != nil { // a real service has one path for it
			t.Error(err)
		}
	})
	m.says(t, said, err, false, "(?s)(v9.9.3 serves now, .*\n)?nothing changed, devel still serves: the service was started anew meanwhile, with the build before. The same command again tries this one once more")
	m.has(t, "subrouter v9.9.2, subrouter.previous v9.9.1")
}

// What was wrong before is no reason to refuse a build, and no excuse for another wrong: here nobody answers at the public address.
func TestUpdateOfAMachineWithASilentPublicAddress(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it waits for an address that never answers")
	}
	t.Parallel()
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL, fault: "silent"})
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) { // its control.sock comes a moment later
		if said, err := m.command("config").CombinedOutput(); err == nil && !strings.Contains(string(said), "No daemon answers") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon does not answer")
		}
	}
	m.refused(t, "nothing changed, devel still serves: it lists the accounts at the public address for anybody, with no token", m.build(t, "v9.9.2", "open"))
	m.has(t, "subrouter v9.9.1")
	m.good(t, "v9.9.2 serves now, with 5 accounts. .*", m.build(t, "v9.9.2", ""))
	m.has(t, "subrouter v9.9.2, subrouter.previous v9.9.1")
}

// The supervisor of the Mac gives a worker two minutes, and takes one that is not ready then where the one before is not ready either.
// Whoever gives up on it sooner calls a build refused that comes to serve a moment later. And its answer may be lost, with its socket
// for some seconds: then what it runs says how it went (PATCHES section 69.2).
func TestUpdateWaitsForTheSupervisor(t *testing.T) {
	self, err := executableIdentityForProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	dial := dialSupervisor
	t.Cleanup(func() { dialSupervisor = dial })
	for name, lost := range map[string]bool{"its answer comes late": false, "its answer is lost": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				listener, serves, away := make(pipes), 0, time.Now()
				server := &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						time.Sleep(4 * time.Minute) // behind another change
						if serves = os.Getpid(); lost {
							away = time.Now().Add(3 * time.Second)
							panic(http.ErrAbortHandler)
						}
					}
					_, _ = fmt.Fprintf(w, `{"active_worker":{"pid":%d}}`, serves)
				})}
				go func() { _ = server.Serve(listener) }()
				dialSupervisor = func(context.Context, string) (net.Conn, error) {
					if time.Now().Before(away) {
						return nil, syscall.ECONNREFUSED
					}
					mine, supervisors := net.Pipe()
					listener <- supervisors
					return mine, nil
				}
				if err := (update{}).start(t.Context(), "", self.Value); err != nil {
					t.Errorf("the supervisor changed its worker, and sr update says %v", err)
				}
				_ = server.Close()
			})
		})
	}
}

// The releases: 9.9.5 is the newest and comes slowly, 9.9.6 came with other checksums, nothing comes of 9.9.7, and 9.9.8 is none.
func TestUpdateToARelease(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: several real updates")
	}
	t.Parallel()
	files, asked := t.TempDir(), make(chan struct{}, 10)
	const newest = "fedcba9876543210fedcba9876543210fedcba98"
	const broken = "badbadbadbad0123badbadbadbad0123badbadba"
	var landed atomic.Bool
	var heads atomic.Value // main, main-red and main-tested
	heads.Store([3]string{newest, broken, strings.Repeat("0123456789ab", 4)[:40]})
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release, name := filepath.Base(filepath.Dir(r.URL.Path)), filepath.Base(r.URL.Path)
		file, err := os.ReadFile(filepath.Join(files, release, name))
		switch {
		case name == "latest":
			http.Redirect(w, r, "/tag/v9.9.5", http.StatusFound)
		case release == "tag":
		case name == "refs" && r.URL.RawQuery == "service=git-upload-pack": // as GitHub writes it
			now := heads.Load().([3]string)
			_, _ = fmt.Fprintf(w, "001e# service=git-upload-pack\n00000159%s HEAD\x00multi_ack\n003d%[1]s refs/heads/main\n0041%s refs/heads/main-red\n0044%s refs/heads/main-tested\n004a%s refs/tags/build-0123456789ab\n0000", now[0], now[1], now[2], strings.Repeat("0123456789ab", 4)[:40])
		case release == "build-"+newest[:12] && !landed.Load():
			http.NotFound(w, r)
		case release == "v9.9.7" && name != "SHA256SUMS":
			w.(http.Flusher).Flush()
			asked <- struct{}{}
			<-r.Context().Done()
		case err != nil:
			http.NotFound(w, r)
		case release == "v9.9.5" && name != "SHA256SUMS": // longer than a silence may last, and never silent for that long
			for part := range slices.Chunk(file, len(file)/3+1) {
				_, _ = w.Write(part)
				w.(http.Flusher).Flush()
				time.Sleep(1500 * time.Millisecond)
			}
		default:
			_, _ = w.Write(file)
		}
	}))
	t.Cleanup(hub.Close)
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL, releases: hub.URL + "/"})
	for folder, version := range map[string]string{"v9.9.5": "9.9.5", "v9.9.6": "9.9.6", "v9.9.7": "9.9.7", "build-0123456789ab": "9.9.9", "build-" + newest[:12]: "9.9.10"} {
		called := version
		if strings.HasPrefix(folder, "build-") {
			called = "devel"
		}
		folder, name := filepath.Join(files, folder), fmt.Sprintf("subrouter_%s_%s_%s", called, runtime.GOOS, runtime.GOARCH)
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		program, err := os.ReadFile(buildOf(t, filepath.Join(folder, name), "v"+version, "", hub.URL+"/"))
		if err != nil {
			t.Fatal(err)
		}
		sum := fmt.Sprintf("%x", sha256.Sum256(program))
		if version == "9.9.6" {
			sum = strings.Repeat("0", len(sum))
		}
		putFile(t, filepath.Join(folder, "SHA256SUMS"), sum+"  "+name+"\n")
	}

	// For a build from source each release may be a step back, so it has to be named.
	m.good(t, "Nothing newer: devel serves, and the newest release is v9.9.5. To run that one all the same: sr update v9.9.5")
	m.refused(t, "subrouter_9.9.6_.* is not the file that its SHA256SUMS names", "v9.9.6")
	m.refused(t, ".*v9.9.8/SHA256SUMS: 404 Not Found", "v9.9.8")
	m.has(t, "subrouter v9.9.1")

	// While a release does not come a file goes in all the same, and the download gives up by itself.
	var said bytes.Buffer
	waits := m.command("update", "v9.9.7")
	waits.Stdout, waits.Stderr = &said, &said
	if err := waits.Start(); err != nil {
		t.Fatal(err)
	}
	<-asked
	m.good(t, "v9.9.2 serves now, .*", m.build(t, "v9.9.2", ""))
	err := waits.Wait()
	m.says(t, said.String(), err, false, ".*: no byte came for 3s")
	m.has(t, "subrouter v9.9.2, subrouter.previous v9.9.1")

	// The words of upstream's sr.
	m.good(t, "install    .*/subrouter\ninstalled  v9.9.2\nrunning    devel.*\navailable  v9.9.5\nupdate available. To run it: sr update v9.9.5", "--check")
	m.good(t, "v9.9.5 serves now, .*", "--version", "9.9.5", "--yes")
	m.has(t, "subrouter v9.9.5, subrouter.previous v9.9.2, subrouter.proven v9.9.1")

	// A commit of main, by any part of its name. The newest has just landed, and GitHub is still testing and building it.
	m.good(t, "v9.9.9 serves now, .*", "0123456789")
	time.AfterFunc(2*time.Second, func() { heads.Store([3]string{newest, broken, newest}) })
	time.AfterFunc(4*time.Second, func() { landed.Store(true) })
	m.good(t, "The tests of fedcba987654, the newest commit, have not ended yet. This waits for them\n"+
		"The build of fedcba987654 is not there yet \\(.*404 Not Found\\). This waits for it\nv9.9.10 serves now, .*", "main")
	// The next one breaks the tests. Nobody watches what main puts on every machine, so that is not it.
	heads.Store([3]string{broken, broken, newest})
	m.good(t, "The tests of badbadbadbad, the newest commit, are red. So this takes fedcba987654, the newest whose tests are green\nv9.9.10 serves already. Nothing changed\n[^\n]* it was asked for nothing. So nothing shows yet that it serves. Its supervisor goes on looking, .*", "main")
	m.refused(t, "GitHub has no build of abcdef0. .*", "abcdef0")
	m.has(t, "subrouter v9.9.10, subrouter.previous v9.9.9, subrouter.proven v9.9.1")
}

// otherMachines puts an ssh in the PATH that runs what it is given here, each machine in a folder of its own, and the commands that
// tell machines apart. SYSTEM is what a machine is.
func otherMachines(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	for name, script := range map[string]string{
		"ssh":   `while [ "$1" != -- ]; do shift 2 || exit 9; done; export HOST="$2"; case "$2" in broken) head -c 20 | sh -c "$3";; gone) head -c 20 | { sleep 0.2; sh -c "$3"; } 2>&1 | true; exit 1;; lost) [ -e "$BIN/again" ] || { : > "$BIN/again"; exit 255; }; exec sh -c "$3";; *) exec sh -c "$3";; esac`,
		"sudo":  `echo as root; exec "$@"`,
		"uname": `case "$*" in -s) echo "${SYSTEM% *}";; -m) echo "${SYSTEM#* }";; *) echo "${SYSTEM% *}";; esac`,
		"id":    `echo 501`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("BIN", bin)
	t.Setenv("SYSTEM", "Linux x86_64")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	pause := sshPause
	t.Cleanup(func() { sshPause = pause })
	sshPause = 0
}

// otherBuild is one that says what it was told, and whether what it was told of is itself. It fails on the machine that FAILS names.
const otherBuild = "#!/bin/sh\ncmp -s \"$0\" \"$2\" && echo \"$1\" itself\n[ \"$HOST\" != \"$FAILS\" ] || { echo \"${SAYS:-nothing changed}\" >&2; exit 1; }\n"

// Over ssh the build runs its own update on the other machine, as root on a server and as the person on a Mac. One that arrives cut
// short is not run. A line that breaks is tried again.
func TestUpdateOn(t *testing.T) {
	otherMachines(t)
	build := filepath.Join(t.TempDir(), "build")
	putFile(t, build, otherBuild)
	t.Setenv("FAILS", "bad")
	t.Setenv("TMPDIR", t.TempDir())
	for _, c := range []struct{ system, host, want string }{
		{"Linux x86_64", "me@box", "as root\nupdate itself\n"},
		{"Darwin arm64", "laptop", "update itself\n"},
		{"Linux x86_64", "bad", "as root\nupdate itself\nnothing changed\n on bad: exit status 1"},
		{"Linux x86_64", "broken", "the build arrived cut short\n on broken: exit status 1"},
		{"Linux x86_64", "gone", " on gone: exit status 1"}, // the line, while the build is on its way
		{"Darwin arm64", "lost", "the line to it broke, and it is asked again\nupdate itself\n"},
	} {
		t.Setenv("SYSTEM", c.system)
		var out bytes.Buffer
		err := srRunner{out: &out, errOut: &out}.update(t.Context(), []string{"--on", c.host, build})
		if got := out.String(); got != c.want && (err == nil || got+" "+err.Error() != c.want) {
			t.Errorf("%+v: %q, %v", c, got, err)
		}
	}
	if left, _ := os.ReadDir(os.Getenv("TMPDIR")); len(left) > 0 {
		t.Errorf("%d folders of builds are left on the machines", len(left))
	}
	if err := (srRunner{}).update(t.Context(), []string{"--on", "-oProxyCommand=x", build}); err == nil {
		t.Error("an option for ssh passes for a machine")
	}
}

// One command for all machines: the first box alone, then a few, then the others with this machine. Each box fetches the build by
// itself, and takes no other one than the sums name that this machine read. Where one fails nobody is asked after it, and the
// command says which build runs where. Given again it goes on.
func TestUpdateEverywhere(t *testing.T) {
	otherMachines(t)
	sums, served := fmt.Sprintf("%x  subrouter_9.9.5_linux_amd64\n", sha256.Sum256([]byte(otherBuild))), otherBuild
	var dropped sync.Map // the line breaks the first time that a page is asked for (2026-12-30), here and on a box
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, again := dropped.LoadOrStore(r.Method+r.URL.Path, true); !again {
			panic(http.ErrAbortHandler)
		}
		switch filepath.Base(r.URL.Path) {
		case "SHA256SUMS":
			_, _ = io.WriteString(w, sums)
		case "subrouter_9.9.5_linux_amd64":
			_, _ = io.WriteString(w, served)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	is, page := releases, fetchSettings
	t.Cleanup(func() { releases, fetchSettings = is, page })
	releases = hub.URL + "/"
	five, boxes := 5, "abcdefg"
	fetchSettings = func(srRunner, context.Context, bool) (proxy.SettingsReport, bool, error) {
		return proxy.SettingsReport{Accounts: &five}, true, nil
	}
	var entries []string
	for i, name := range boxes {
		entries = append(entries, fmt.Sprintf(`{"name":"%c","address":"https://203.0.113.%d:31416","pin":%q,"token":"srk_x"%s}`, name, i+1, testPin, map[bool]string{true: `,"ssh":"me@b"`}[name == 'b']))
	}
	configMachine(t, `{"boxes":[`+strings.Join(entries, ",")+`]}`)
	everywhere := func(fails string) (asked string, err error) {
		t.Helper()
		t.Setenv("FAILS", fails)
		var out bytes.Buffer
		err = srRunner{out: &out, errOut: &out}.update(t.Context(), []string{"--everywhere", "--yes", "v9.9.5"})
		for _, box := range boxes {
			if strings.Contains(out.String(), string(box)+": update itself\n") {
				asked += string(box)
			}
		}
		if fails != "" && !strings.Contains(out.String(), "\ng") {
			t.Errorf("it does not say what runs on each machine: %s", out.String())
		}
		if !strings.Contains(out.String(), "this machine stayed as it is, since it can't: this daemon runs without a supervisor") {
			t.Errorf("it does not say who did not go: %s", out.String())
		}
		return asked, err
	}
	// This machine has no supervisor in a test, so it is always one that can't.
	for fails, want := range map[string]string{"a": "a", "c": "abcd", "g": "abcdefg", "": "abcdefg"} {
		asked, err := everywhere(fails)
		if asked != want || (err == nil) != (fails == "") || err != nil && !strings.Contains(err.Error(), fmt.Sprintf("%d of 7 machines were not asked", 7-len(want))) {
			t.Errorf("%q fails: asked %s, want %s: %v", fails, asked, want, err)
		}
	}
	// A build that is no good is not to be tried once more, and the machines that have it need a way back.
	t.Setenv("SAYS", "nothing changed, v9.9.1"+stillServes+errRefuses.Error())
	for fails, back := range map[string]bool{"a": false, "c": true} {
		if _, err := everywhere(fails); err == nil || strings.Contains(err.Error(), "same command") || strings.Contains(err.Error(), "--everywhere previous") != back {
			t.Errorf("%q says that the build is no good, and the advice is: %v", fails, err)
		}
	}
	served = otherBuild + "# and something more\n"
	if asked, err := everywhere(""); asked != "" || err == nil {
		t.Errorf("a box ran a build that the sums do not name: %s %v", asked, err)
	}
	if err := (srRunner{}).update(t.Context(), []string{"--everywhere", "./x"}); err == nil || !strings.Contains(err.Error(), "each machine can fetch") {
		t.Errorf("a file of this machine for all others: %v", err)
	}
}

// threeMachines run v9.9.2, and v9.9.1 is the build before.
func threeMachines(t *testing.T, releases string) map[string]*updatedMachine {
	t.Helper()
	machines, provider := map[string]*updatedMachine{}, friendlyProvider(t).URL
	var starting sync.WaitGroup
	var mu sync.Mutex
	for _, name := range []string{"one", "two", "here"} {
		starting.Go(func() {
			m := updatable(t, machineOf{provider: provider, releases: releases})
			m.good(t, "v9.9.2 serves now, .*", m.build(t, "v9.9.2", ""))
			mu.Lock()
			machines[name] = m
			mu.Unlock()
		})
	}
	starting.Wait()
	if t.Failed() || len(machines) < 3 {
		t.FailNow()
	}
	return machines
}

// asFleet makes boxes of the machines one and two, which the one called here reaches by an ssh of its own, and gives what `sr update
// --everywhere previous` says there. bin is the folder of that ssh, where a file ONE.breaks or ONE.silent has a line break.
func asFleet(t *testing.T, bin string, machines map[string]*updatedMachine) (previous func(good bool) string) {
	t.Helper()
	for name, m := range machines {
		var environment strings.Builder
		for _, one := range m.command().Env {
			if key, value, _ := strings.Cut(one, "="); key != "PATH" && regexp.MustCompile(`^\w+$`).MatchString(key) {
				fmt.Fprintf(&environment, "export %s='%s'\n", key, strings.ReplaceAll(value, "'", `'\''`))
			}
		}
		fmt.Fprintf(&environment, "export PATH='%s:%s:%s'\n", bin, filepath.Dir(m.program), os.Getenv("PATH"))
		putFile(t, filepath.Join(bin, name+".env"), environment.String())
	}
	// ssh to a machine whose line is to break brings the command there to its end, and says nothing of it.
	ssh := `#!/bin/sh
while [ "$1" != -- ]; do shift 2; done
at='` + bin + `'; host=$2; . "$at/$host.env"
[ "$(command -v sudo)" = "$at/sudo" ] || { echo "that would be the real sudo" >&2; exit 9; }
[ ! -e "$at/$host.silent" ] || exit 255
case "$3" in *"update previous "*) if [ -e "$at/$host.breaks" ]; then rm "$at/$host.breaks"; sh -c "$3" >/dev/null 2>&1; exit 255; fi;; esac
exec sh -c "$3"
`
	for name, script := range map[string]string{"ssh": ssh, "sudo": "#!/bin/sh\nexec \"$@\"\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	here := machines["here"]
	file := config.PathIn(filepath.Join(here.home, "state"))
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	var boxes []map[string]string
	for i, name := range []string{"one", "two"} {
		boxes = append(boxes, map[string]string{"name": name, "address": fmt.Sprintf("https://127.0.0.1:%d", i+1), "pin": testPin, "token": "srk_x"})
	}
	settings["boxes"] = boxes
	raw, _ = json.Marshal(settings)
	putFile(t, file, string(raw))
	return func(good bool) string {
		t.Helper()
		command := here.command("update", "--everywhere", "previous")
		command.Env = append(command.Env, "PATH="+bin+":"+os.Getenv("PATH"))
		said, err := command.CombinedOutput()
		if (err == nil) != good {
			t.Fatalf("it ended with %v: %s", err, said)
		}
		return string(said)
	}
}

// previous is one build on every machine, and stays that one when it is asked for again: by the same command after a line broke, and by
// the person after it was cut off. On 2026-12-29 the first box went forward again to the build that it was leaving, and the command
// said that all was well.
func TestPreviousNeverGoesForward(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: a dozen real updates on three machines")
	}
	t.Parallel()
	bin := t.TempDir()
	var keeps atomic.Bool // GitHub has v9.9.2
	kept := filepath.Join(bin, "kept")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := os.ReadFile(kept)
		switch name := fmt.Sprintf("subrouter_9.9.2_%s_%s", runtime.GOOS, runtime.GOARCH); {
		case err != nil || !keeps.Load():
			http.NotFound(w, r)
		case r.URL.Path == "/download/v9.9.2/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(body), name)
		case r.URL.Path == "/download/v9.9.2/"+name:
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(hub.Close)
	buildOf(t, kept, "v9.9.2", "", hub.URL+"/")
	machines := threeMachines(t, hub.URL+"/")
	previous := asFleet(t, bin, machines)
	all := func(builds string, names ...string) {
		t.Helper()
		for _, name := range names {
			machines[name].has(t, builds)
		}
	}
	const back, forth = "subrouter v9.9.1, subrouter.previous v9.9.2", "subrouter v9.9.2, subrouter.previous v9.9.1"
	// Where nobody has asked the build for anything the command says so, once for each such machine and after all else.
	unjudged := func(said string, names ...string) {
		t.Helper()
		var lines strings.Builder
		for _, name := range names {
			lines.WriteString(name + `: [^\n]* it was asked for nothing\. So nothing shows yet that it serves\. Its supervisor goes on looking, [^\n]*\n`)
		}
		if strings.Count(said, nothingShows) != len(names) || !regexp.MustCompile(`(?s)^[^\n]*\n.*\n`+lines.String()+`$`).MatchString(said) {
			t.Errorf("nobody has judged the build on %q, and the command ends with: %s", names, said)
		}
	}

	putFile(t, filepath.Join(bin, "one.breaks"), "")
	said := previous(true)
	all(back, "one", "two", "here")
	unjudged(said, "one", "two", "this machine")

	// Now all are to go to v9.9.2 again, and the second box is not there at first. So nobody goes.
	putFile(t, filepath.Join(bin, "two.silent"), "")
	if said = previous(false); !strings.Contains(said, "\nCan't reach two\n") || !strings.Contains(said, "Roll back the others all the same: sr update --everywhere --yes previous v9.9.2@") {
		t.Errorf("it does not say whom it can't reach, and how to go on: %s", said)
	}
	all(back, "one", "two", "here")
	if err := os.Remove(filepath.Join(bin, "two.silent")); err != nil {
		t.Fatal(err)
	}
	previous(true)
	all(forth, "one", "two", "here")
	rest := machines["two"].agent(t)
	said = previous(true) // that one had ended, so this is another
	all(back, "one", "two", "here")
	rest()
	unjudged(said, "one", "this machine")

	// The second box has another build beside its program than the one that all are to go to, as two boxes had that day.
	other := buildOf(t, filepath.Join(machines["two"].folder, "other"), "v9.9.0", "", hub.URL+"/")
	machines["two"].put(t, other, machines["two"].program+".previous")
	keeps.Store(false)
	if said = previous(false); !strings.Contains(said, "two can't: it has no v9.9.2, and could not fetch it") {
		t.Errorf("it does not say who lacks the build: %s", said)
	}
	all(back, "one", "here")
	all("subrouter v9.9.1, subrouter.previous v9.9.0", "two")
	keeps.Store(true)
	previous(true)
	all(forth, "one", "two", "here")
}

// Where it cannot be done, the person reads why and what to do instead.
func TestUpdateSaysWhyItCannot(t *testing.T) {
	was, five := fetchSettings, 5
	t.Cleanup(func() { fetchSettings = was })
	for want, page := range map[string]proxy.SettingsReport{
		"sudo sr install-systemd":      {},
		"runs without a supervisor":    {Accounts: &five},
		"flag provided but not define": {Accounts: &five, Untold: "flag provided but not defined: -x"},
	} {
		fetchSettings = func(srRunner, context.Context, bool) (proxy.SettingsReport, bool, error) { return page, true, nil }
		if err := (srRunner{}).update(t.Context(), []string{"./x"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q, want %q", err, want)
		}
	}
	for _, args := range [][]string{{"--force"}, {"./x", "./y"}, {"on", "box", "./x"}, {"--on", "box"}, {"--everywhere", "main", "x"}, {"--check", "./x"}, {"--check", "--everywhere"}, {"--version"}, {"--everywhere", "previous", "v0.4.0"}} {
		if err := (srRunner{}).update(t.Context(), args); err == nil || !strings.HasPrefix(err.Error(), "usage: subrouter update ") {
			t.Errorf("sr update %q: %v, want how it is used", args, err)
		}
	}
	fetchSettings = func(srRunner, context.Context, bool) (proxy.SettingsReport, bool, error) {
		return proxy.SettingsReport{}, false, os.ErrPermission
	}
	if err := (srRunner{program: "sr"}).update(t.Context(), []string{"./x"}); err == nil || !strings.Contains(err.Error(), "sudo sr update ./x") {
		t.Errorf("somebody who is not root reads %q", err)
	}
}

func TestNewer(t *testing.T) {
	for pair, want := range map[string]bool{
		"v0.4.1 0.4.0": true, "v0.10.0 v0.9.9": true, "v1.0.0 0.99.99": true, "v0.4.0 0.4.0": false, "v0.4.0 v0.4.1": false,
		"v0.4.0 devel+0123": false, "releases 0.4.0": false,
		"v0.3.0 0.3.0-rc.1": true, "v0.3.1 0.3.0-rc.1": true, "v0.3.0 v0.4.0-rc.1": false, "v0.4.0-rc.1 v0.3.0": false,
	} {
		if release, than, _ := strings.Cut(pair, " "); newer(release, than) != want {
			t.Errorf("newer(%s) = %t", pair, !want)
		}
	}
}

// GitHub as sr update --auto meets it: which release is the newest, and what was asked of it. It has no file, so an update that begins ends
// there.
type askedHub struct {
	newest string
	away   bool
	asked  []string
}

func (h *askedHub) RoundTrip(r *http.Request) (*http.Response, error) {
	name := filepath.Base(r.URL.Path)
	if name != h.newest { // where the first question is sent on to
		h.asked = append(h.asked, name)
	}
	answer := &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Header: http.Header{}, Body: http.NoBody, Request: r}
	switch {
	case h.away:
		return nil, errors.New("no network")
	case name == "latest":
		answer.StatusCode = http.StatusFound
		answer.Header.Set("Location", "https://hub.example/tag/"+h.newest)
	case name == h.newest:
		answer.StatusCode = http.StatusOK
	}
	return answer, nil
}

// autoMachine is one whose daemon and supervisor say what a test wants, as the job of sr update --auto finds it. serves is the version, and
// status more of supervisor-status.
func autoMachine(t *testing.T, hub *askedHub, serves string, status map[string]any) (types func(*testing.T) string) {
	t.Helper()
	folder, transport, page, dial := configMachine(t, `{}`).stateDir, http.DefaultClient.Transport, fetchSettings, dialSupervisor
	t.Cleanup(func() { http.DefaultClient.Transport, fetchSettings, dialSupervisor = transport, page, dial })
	http.DefaultClient.Transport = hub
	program, five := filepath.Join(folder, "subrouter"), 5
	putFile(t, program, "")
	fetchSettings = func(srRunner, context.Context, bool) (proxy.SettingsReport, bool, error) {
		return proxy.SettingsReport{Supervisor: "sup.sock", Version: serves, Accounts: &five, PID: os.Getpid(), Program: program}, true, nil
	}
	says := map[string]any{"starts": program, "pid": 1, "active_worker": map[string]any{"pid": os.Getpid(), "file": "it"}}
	maps.Copy(says, status)
	dialSupervisor = func(context.Context, string) (net.Conn, error) {
		mine, supervisors := net.Pipe()
		go func() {
			defer supervisors.Close()
			if _, err := http.ReadRequest(bufio.NewReader(supervisors)); err == nil {
				body, _ := json.Marshal(says)
				_, _ = fmt.Fprintf(supervisors, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			}
		}()
		return mine, nil
	}
	t.Setenv(autoTyped, "1")
	return func(t *testing.T) string {
		t.Helper()
		var said bytes.Buffer
		if err := (srRunner{program: "sr", out: &said, errOut: &said}).update(t.Context(), []string{"--auto"}); err != nil {
			fmt.Fprintf(&said, "%v", err)
		}
		return said.String()
	}
}

// What comes by itself is a release, newer than what serves, that nobody has seen fail here and nobody went back from, and it comes while no
// other build is on trial or on its way. GitHub is not even asked at the wrong moment.
func TestNoReleaseComesByItselfThatShouldNot(t *testing.T) {
	refused := []refusedBuild{{}, {File: "x", Version: "v9.9.2", Why: "it does not serve"}}
	for name, c := range map[string]struct {
		serves, newest string
		status         map[string]any
		before         func(t *testing.T, folder string)
		asks, says     string
	}{
		"a newer one":              {serves: "v9.9.1", asks: "latest SHA256SUMS", says: "404"},
		"the one that serves":      {serves: "9.9.2", asks: "latest", says: "Nothing newer"},
		"an older one":             {serves: "v9.10.0", asks: "latest", says: "Nothing newer"},
		"over a commit of main":    {serves: "devel+0123456789ab", asks: "latest", says: "none comes in its place by itself"},
		"a trial release":          {serves: "v9.9.1", newest: "v9.9.2-rc.1", asks: "latest", says: "Nothing newer"},
		"one is on trial":          {serves: "v9.9.1", status: map[string]any{"unproven": []string{"it"}}, says: "still on trial"},
		"on trial, an older judge": {serves: "v9.9.1", status: map[string]any{"trial": trialReport{Says: "it was asked for nothing"}}, says: "still on trial"},
		"it was taken back":        {serves: "v9.9.1", status: map[string]any{"refused": refused}, asks: "latest", says: "it does not serve"},
		"it failed here once": {serves: "v9.9.1", asks: "latest", says: "it lost an account", before: func(t *testing.T, folder string) {
			putFile(t, filepath.Join(folder, autoFile), `{"failed":{"v9.9.2":"it lost an account"}}`)
		}},
		"somebody went back from it": {serves: "v9.9.1", asks: "latest", says: "went back from it", before: func(t *testing.T, folder string) {
			putFile(t, filepath.Join(folder, "subrouter.previous"), "#!/bin/sh\necho 'subrouter v9.9.2 (commit 0123, built today, go)'\n")
			if err := os.Chmod(filepath.Join(folder, "subrouter.previous"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		"upstream's variable": {serves: "v9.9.1", before: func(t *testing.T, _ string) { t.Setenv("SUBROUTER_NO_AUTO_UPDATE", "1") }},
	} {
		t.Run(name, func(t *testing.T) {
			hub := &askedHub{newest: cmp.Or(c.newest, "v9.9.2")}
			types := autoMachine(t, hub, c.serves, c.status)
			if c.before != nil {
				c.before(t, os.Getenv("SUBROUTER_STATE_DIR"))
			}
			said := types(t)
			if asked := strings.Join(hub.asked, " "); asked != c.asks || !strings.Contains(said, c.says) || c.says == "" && said != "" {
				t.Errorf("GitHub was asked for %q, want %q, and it says %q, want %q", asked, c.asks, said, c.says)
			}
		})
	}
}

// The job runs every hour, and GitHub hears of this machine once a day, as with upstream's sr. Without a network it is asked again sooner,
// and sr status speaks of that only once it lasts: a laptop is often without one.
func TestGitHubIsAskedOnceADay(t *testing.T) {
	hub := &askedHub{newest: "v9.9.1"}
	types := autoMachine(t, hub, "v9.9.1", nil)
	useTempSystemdEtc(t)
	person := personsSystemd(os.Getenv("HOME"))
	if runtime.GOOS == "linux" { // where it is on, for sr status
		putFile(t, person.unit(), "[Service]\nEnvironment=SUBROUTER_STATE_DIR="+os.Getenv("SUBROUTER_STATE_DIR")+"\n")
		putFile(t, filepath.Join(filepath.Dir(person.unit()), "subrouter-update.timer"), "")
	}
	synctest.Test(t, func(t *testing.T) {
		days := func(n int) (asked int) {
			hub.asked = nil
			for range n * 24 {
				next := time.Now().Add(time.Hour)
				types(t)
				time.Sleep(time.Until(next))
			}
			return len(hub.asked)
		}
		says := func() string {
			page, _, _ := fetchSettings(srRunner{}, t.Context(), false)
			return strings.Join(autoHere().wrong(page, supervisorStatus{}, "sr"), "\n")
		}
		if asked := days(3); asked != 3 || says() != "" {
			t.Errorf("in three days it asked %d times, and sr status says %q", asked, says())
		}
		hub.away = true
		if asked := days(1) / (1 + len(triedAgainAfter)); asked < 2 || asked > 5 || says() != "" { // each time it asks again at once
			t.Errorf("a day without a network: it asked %d times, and sr status says %q", asked, says())
		}
		if days(2); runtime.GOOS == "linux" && !strings.Contains(says(), "no network") {
			t.Errorf("after three days without a network sr status says %q", says())
		}
		hub.away = false
		if days(1); says() != "" {
			t.Errorf("the network is back, and sr status says %q", says())
		}
	})
}

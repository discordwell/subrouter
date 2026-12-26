//go:build !windows

package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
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
	releases, fetchSettings = words[3], srRunner.daemonSettings
	args, err := os.Args[1:], error(nil)
	switch {
	case args[0] == "version":
		fmt.Printf("subrouter %s (commit 0123, built today, go)\n", version)
	case args[0] == "supervise":
		err = supervise(args[1:])
	case args[0] != "serve":
		err = runForProgram("sr", args)
	case fault == "dead":
		err = errors.New("this build is broken")
	case fault == "slow":
		time.Sleep(3 * time.Second)
		err = serve(args[1:])
	case fault == "late":
		time.Sleep(3 * time.Second)
		err = errors.New("this build is broken")
	case fault == "":
		err = serve(args[1:])
	default:
		err = serveBadly(fault)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return true
}

// serveBadly is a build that comes up and is no good. What it says of itself stands here word for word: a build reads it of others,
// older and newer.
func serveBadly(fault string) error {
	settings, _, _, _ := config.Load(storepath.StateDir())
	said := map[string]string{
		"fewer":  `"accounts":3`,
		"open":   `"accounts":5`,
		"silent": `"accounts":5`,
		"untold": `"accounts":5,"untold":"flag provided but not defined: -worker-stop-grace"`,
	}[fault]
	page := fmt.Sprintf(`{"settings":{"public_listen":%q},"pid":%d,%s}`, settings.PublicListen, os.Getpid(), said)
	line, err := inheritedListenerFromEnv()
	if err != nil {
		return err
	}
	public, err := inheritedListenerNamed(publicListenerFDEnv)
	if err != nil {
		return err
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && fault != "open" {
			w.WriteHeader(http.StatusUnauthorized)
		}
		_, _ = io.WriteString(w, page)
	})
	if fault == "silent" {
		_ = public.Close()
	} else {
		outside := httptest.NewUnstartedServer(handler)
		outside.Listener = public
		outside.StartTLS()
	}
	keepControlSock(filepath.Join(canonicalDir(storepath.StateDir()), controlSockName), func() error { return nil }, handler, nil, slog.Default())
	return http.Serve(line, handler)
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
	if err := os.WriteFile(path, bytes.ReplaceAll(program, []byte(buildMark), []byte(mark)), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		runCommand(t, "/usr/bin/codesign", "-f", "-s", "-", "-i", "subrouter", path)
	}
	return path
}

// updatedMachine is a machine whose daemon runs a build under a supervisor, with agents at work on it.
type updatedMachine struct {
	supervisedChild
	program string
}

func (m updatedMachine) command(args ...string) *exec.Cmd {
	command := exec.Command(m.program, args...)
	command.Env = append(slices.Clone(m.cmd.Env), "SUBROUTER_LOCAL_BASE_URL=") // what keeps the other tests from this machine's daemon
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return command
}

// sr is a command as a person gives it.
func (m updatedMachine) sr(args ...string) (string, error) {
	said, err := m.command(args...).CombinedOutput()
	return strings.TrimSpace(string(said)), err
}

func (m updatedMachine) serving(t *testing.T) int {
	t.Helper()
	return getSupervisorStatus(t, m.control).Worker.PID
}

// builds is each file beside the program, with the version that it is.
func (m updatedMachine) builds(t *testing.T) string {
	t.Helper()
	var all []string
	names, err := filepath.Glob(m.program + "*")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		all = append(all, filepath.Base(name)+" "+versionOf(t.Context(), name))
	}
	return strings.Join(all, ", ")
}

// begin starts a command and returns once a worker process is there that was not before.
func (m updatedMachine) begin(t *testing.T, command *exec.Cmd) {
	t.Helper()
	workers := func() []string {
		found, _ := exec.Command("pgrep", "-f", m.program+" serve").Output()
		return strings.Fields(string(found))
	}
	before := workers()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); !slices.ContainsFunc(workers(), func(pid string) bool { return !slices.Contains(before, pid) }); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no worker of the new build was started:\n%s", m.output.String())
		}
	}
}

// The one command that updates a machine, and what a person can meet in it: builds that are no good, a shell that dies, two
// updates at once, one that is killed. An agent works on all the while and none of its turns fails, and one long answer arrives
// whole. The supervisor and each good build are the real ones.
func TestUpdate(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a dozen workers")
	}
	end := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); bytes.Contains(body, []byte("a long one")) {
			w.Header().Set("Content-Type", "text/event-stream")
			for {
				_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n")
				_ = http.NewResponseController(w).Flush()
				select {
				case <-end:
					_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
					return
				case <-r.Context().Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(provider.Close)

	// The releases: 9.9.5 is the newest, 9.9.6 came with the wrong checksums, and nothing comes of 9.9.7.
	stillness := make(chan struct{})
	var asked atomic.Int64
	releaseFiles := t.TempDir()
	hub := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		switch {
		case name == "latest":
			http.Redirect(w, r, "/tag/v9.9.5", http.StatusFound)
		case strings.Contains(r.URL.Path, "9.9.7") && name != "SHA256SUMS":
			asked.Add(1)
			w.(http.Flusher).Flush()
			select {
			case <-stillness:
			case <-r.Context().Done():
			}
		case r.URL.Path != "/tag/v9.9.5" && !strings.Contains(r.URL.Path, "9.9.7"):
			http.ServeFile(w, r, filepath.Join(releaseFiles, filepath.Base(filepath.Dir(r.URL.Path)), name))
		}
	}))
	hub.Start()
	t.Cleanup(func() { close(stillness); hub.Close() })
	from := hub.URL + "/"

	home, folder := startFilesHome(t), claudeSocketTestDir(t)
	private, public := reserveSupervisorAddress(t), reserveSupervisorAddress(t)
	putFile(t, config.PathIn(filepath.Join(home, "state")), fmt.Sprintf(`{"listen":%q,"public_listen":%q}`, private, public))
	if err := os.Chmod(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(folder, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := updatedMachine{program: buildOf(t, filepath.Join(folder, "bin", "subrouter"), "v9.9.1", "", from)}
	var stopped bool
	if m.supervisedChild, stopped = superviseIn(t, m.program, home, provider.URL, private, nil, "--public-addr", public); stopped {
		t.Fatalf("the machine does not start:\n%s", m.output.String())
	}
	build := func(version, fault string) string {
		return buildOf(t, filepath.Join(folder, version+fault), version, fault, from)
	}

	// The agents.
	turn := func(text string) (*http.Response, error) {
		request, err := http.NewRequest(http.MethodPost, "http://"+private+claudeTurns, strings.NewReader(`{"model":"claude-opus-4-6","max_tokens":1,"messages":[{"role":"user","content":"`+text+`"}]}`))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer x")
		return http.DefaultClient.Do(request)
	}
	long, err := turn("a long one")
	if err != nil || long.StatusCode != http.StatusOK {
		t.Fatalf("the long answer does not begin: %v %v\n%s", long, err, m.output.String())
	}
	defer long.Body.Close()
	var turns atomic.Int64
	var failed []string
	done, agents := make(chan struct{}), sync.WaitGroup{}
	agents.Go(func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			response, err := turn("hi")
			if err == nil {
				_, err = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
			if turns.Add(1); err != nil || response.StatusCode != http.StatusOK {
				failed = append(failed, fmt.Sprint(response, err))
			}
		}
	})
	defer func() {
		close(done)
		agents.Wait()
		if len(failed) > 0 || turns.Load() < 100 {
			t.Errorf("%d of %d turns beside the updates failed: %.900s", len(failed), turns.Load(), strings.Join(failed, "\n"))
		}
		if t.Failed() {
			t.Logf("the daemon said:\n%s", m.output.String())
		}
	}()

	is := func(want, builds string) {
		t.Helper()
		if got := m.builds(t); got != builds {
			t.Fatalf("after %s the program's folder has %s; want %s", want, got, builds)
		}
	}
	says := func(said string, err error, good bool, pattern string) {
		t.Helper()
		if (err == nil) != good || !regexp.MustCompile("^"+pattern+"$").MatchString(said) {
			t.Fatalf("it said %q (%v), want %q\n%s", said, err, pattern, m.output.String())
		}
	}

	bad := filepath.Join(folder, "text")
	putFile(t, bad, "nothing that runs")
	first := m.serving(t)
	for _, c := range []struct{ build, why string }{
		{bad, "that build does not run on this machine"},
		{build("v9.9.2", "dead"), "nothing changed, devel still serves: worker exited before readiness: exit status 1"},
	} {
		said, err := m.sr("update", c.build)
		says(said, err, false, c.why)
		if m.serving(t) != first {
			t.Fatalf("%s: another worker serves", said)
		}
		is(said, "subrouter v9.9.1")
	}
	for fault, why := range map[string]string{
		"fewer":  "it has 3 accounts, and the one before had 5",
		"open":   "it lists the accounts at the public address for anybody, with no token",
		"silent": "it does not answer at the public address",
		"untold": "it could not be the supervisor of this machine: flag provided but not defined: -worker-stop-grace",
	} {
		said, err := m.sr("update", build("v9.9.2", fault))
		says(said, err, false, "nothing changed, devel still serves: "+why)
		is(said, "subrouter v9.9.1")
		if said, err := m.sr("config"); err != nil || !strings.Contains(said, private) {
			t.Fatalf("after %s the daemon does not answer as before: %s %v", fault, said, err)
		}
	}

	// The terminal closes just as the new worker starts, and somebody presses Ctrl-C.
	var said bytes.Buffer
	update := m.command("update", build("v9.9.2", ""))
	update.Stdout, update.Stderr = &said, &said
	m.begin(t, update)
	for _, sent := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM} {
		_ = syscall.Kill(-update.Process.Pid, sent)
	}
	err = update.Wait()
	says(strings.TrimSpace(said.String()), err, true, "v9.9.2 serves now, with 5 accounts. Before: devel. Back to devel: sr update previous")
	is("an update", "subrouter v9.9.2, subrouter.previous v9.9.1")

	// The line was lost, so the same is typed again.
	second := m.serving(t)
	again, err := m.sr("update", filepath.Join(folder, "v9.9.2"))
	says(again, err, true, "v9.9.2 serves already. Nothing changed")
	if is(again, "subrouter v9.9.2, subrouter.previous v9.9.1"); m.serving(t) != second {
		t.Fatal("the same build again changed the worker")
	}

	for _, files := range []string{"subrouter v9.9.1, subrouter.previous v9.9.2", "subrouter v9.9.2, subrouter.previous v9.9.1"} {
		back, err := m.sr("update", "previous")
		says(back, err, true, files[len("subrouter "):strings.Index(files, ",")]+" serves now, .*")
		is(back, files)
	}

	// While a release does not come, a file goes in all the same. While that does, another update changes nothing.
	waits := m.command("update", "v9.9.7")
	if err := waits.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); asked.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nobody asked for the release")
		}
	}
	slow := m.command("update", build("v9.9.3", "slow"))
	m.begin(t, slow)
	other, err := m.sr("update", "previous")
	says(other, err, false, "another update is running")
	if err := slow.Wait(); err != nil {
		t.Fatalf("the first of two updates: %v\n%s", err, m.output.String())
	}
	is("two at once", "subrouter v9.9.3, subrouter.previous v9.9.2")
	_ = waits.Process.Kill()
	_ = waits.Wait()

	// PATCHES section 69.2: an update that was killed left a build that never came up in the program's place. The next one knows it,
	// and the build that served is the one to go back to.
	killed := m.command("update", build("v9.9.4", "late"))
	m.begin(t, killed)
	_ = killed.Process.Kill()
	_ = killed.Wait()

	// The releases. For a build from source each may be a step back, so it has to be named.
	for _, version := range []string{"9.9.5", "9.9.6"} {
		if err := os.Mkdir(filepath.Join(releaseFiles, "v"+version), 0o755); err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("subrouter_%s_%s_%s", version, runtime.GOOS, runtime.GOARCH)
		sum := identityOfBytes(t, buildOf(t, filepath.Join(releaseFiles, "v"+version, name), "v"+version, "", from))
		if version == "9.9.6" {
			sum = strings.Repeat("0", len(sum))
		}
		putFile(t, filepath.Join(releaseFiles, "v"+version, "SHA256SUMS"), sum+"  "+name+"\n")
	}
	newest, err := m.sr("update")
	says(newest, err, true, "Nothing newer: devel serves, and the newest release is v9.9.5. To run that one all the same: sr update v9.9.5")
	wrong, err := m.sr("update", "v9.9.6")
	says(wrong, err, false, "subrouter_9.9.6_.* is not the file that the release's SHA256SUMS names")
	named, err := m.sr("update", "9.9.5")
	says(named, err, true, "v9.9.5 serves now, .*")
	is(named, "subrouter v9.9.5, subrouter.previous v9.9.3")

	close(end)
	if whole, err := io.ReadAll(long.Body); err != nil || !strings.Contains(string(whole), "message_stop") {
		t.Errorf("the long answer broke: %v %.200q", err, whole)
	}
}

func identityOfBytes(t *testing.T, path string) string {
	t.Helper()
	program, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(program))
}

func TestNewer(t *testing.T) {
	for pair, want := range map[string]bool{
		"v0.4.1 0.4.0": true, "v0.10.0 v0.9.9": true, "v1.0.0 0.99.99": true, "v0.4.0 0.4.0": false, "v0.4.0 v0.4.1": false,
		"v0.4.0 devel+0123": false, "releases 0.4.0": false,
	} {
		if release, than, _ := strings.Cut(pair, " "); newer(release, than) != want {
			t.Errorf("newer(%s) = %t", pair, !want)
		}
	}
}

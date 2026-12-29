//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// drainSocketTestServer is the proxy.Server serve builds, as far as the drain
// socket sees it: a lifecycle, and every admin credential configured, so a
// pass cannot be explained by a tokenless fallback.
func drainSocketTestServer(logs io.Writer) proxy.Server {
	if logs == nil {
		logs = io.Discard
	}
	return proxy.Server{
		Lifecycle:          proxy.NewLifecycle(),
		AdminToken:         "admin-secret",
		AccountImportToken: "import-secret",
		LocalProxyToken:    "proxy-secret",
		Logger:             slog.New(slog.NewTextHandler(logs, nil)),
	}
}

// drainSocketRequest is one request of a script that deploys.
func drainSocketRequest(socket, method, path string) (int, string, error) {
	request, err := http.NewRequest(method, "http://drain-socket"+path, nil)
	if err != nil {
		return 0, "", err
	}
	response, err := unixHTTPClient(socket).Do(request)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return response.StatusCode, string(body), err
}

// serveDrainAt serves the drain socket as a daemon with this environment does, and ends it with the test.
func serveDrainAt(t *testing.T, env map[string]string) (sock *drainSocket, logged string) {
	t.Helper()
	var logs bytes.Buffer
	if sock = startDrainSocket(func(key string) string { return env[key] }, drainSocketTestServer(nil).DrainSocketHandler(nil), slog.New(slog.NewTextHandler(&logs, nil))); sock != nil {
		t.Cleanup(sock.close)
	}
	return sock, logs.String()
}

// Where serve puts the socket, for the scripts that deploy: in the state folder, or where somebody says, or nowhere. It takes the
// place of one that a killed daemon left there, and never of one that answers, whoever's it is. A path that does not fit is refused
// before anything on the disk changes. The refusal is an error where somebody made a mistake, and quiet where it was a choice.
func TestWhereTheDrainSocketIs(t *testing.T) {
	const theirs, first = "somebody else's", "of the first daemon"
	for name, test := range map[string]struct {
		set    map[string]string
		before string // what is at the path: "dead", theirs or first
		serves bool
		says   string
	}{
		"the state folder":                {nil, "", true, ""},
		"another folder":                  {map[string]string{drainSocketEnv: "elsewhere.sock"}, "", true, ""},
		"none, by choice":                 {map[string]string{drainSocketEnv: "OFF"}, "", false, ""},
		"none, under a supervisor":        {map[string]string{inheritedListenerFDEnv: "3"}, "", false, ""},
		"a path that is not absolute":     {map[string]string{drainSocketEnv: "./drain.sock"}, "", false, "must be an absolute path"},
		"a path that is too long":         {map[string]string{drainSocketEnv: strings.Repeat("d", maxUnixSocketPath)}, "", false, "byte limit"},
		"one of a daemon that was killed": {nil, "dead", true, ""},
		"one of another program":          {nil, theirs, false, "level="},
		"one of another daemon":           {nil, first, false, "level="},
	} {
		t.Run(name, func(t *testing.T) {
			state := claudeSocketTestDir(t)
			t.Setenv("SUBROUTER_STATE_DIR", state)
			path := filepath.Join(state, "drain.sock") // the scripts know it by this name
			if set := test.set[drainSocketEnv]; set != "" && set != "OFF" && !strings.HasPrefix(set, ".") {
				path = filepath.Join(state, set)
				test.set[drainSocketEnv] = path
			}
			switch test.before {
			case "dead", theirs:
				left, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
				if err = errors.Join(err, os.Chmod(path, 0o600)); err != nil {
					t.Fatal(err)
				}
				if left.SetUnlinkOnClose(false); test.before == theirs {
					go func() { _ = http.Serve(left, http.NotFoundHandler()) }()
					defer left.Close()
				} else {
					_ = left.Close()
				}
			case first:
				if sock, _ := serveDrainAt(t, nil); sock == nil {
					t.Fatal("the first daemon has none")
				}
			}
			before, _ := os.ReadDir(state)
			sock, logged := serveDrainAt(t, test.set)
			if (sock != nil) != test.serves || !strings.Contains(logged, test.says) || test.says == "" && strings.Contains(logged, "level=ERROR") {
				t.Fatalf("it serves: %t, and says\n%s", sock != nil, logged)
			}
			code, _, err := drainSocketRequest(path, http.MethodGet, "/_subrouter/drain-status")
			if ours := err == nil && code == http.StatusOK; ours != (test.serves || test.before == first) || test.before == theirs && code != http.StatusNotFound {
				t.Errorf("at the path %d answers, %v", code, err)
			}
			if after, _ := os.ReadDir(state); !test.serves && test.before == "" && len(after) != len(before) {
				t.Errorf("a refused start left %v", after)
			}
		})
	}
}

// Whoever may open the socket may stop the daemon, so the kernel says who calls, before a byte is read: root and the daemon's own
// user are let in, and nobody else.
func TestTheDrainSocketLetsNobodyElseIn(t *testing.T) {
	server, callers := drainSocketTestServer(nil), make(chan unixPeer, 8)
	socket := filepath.Join(claudeSocketTestDir(t), drainSocketName)
	listener, err := openPrivateDrainSocketListener(socket, func(peer unixPeer) bool { callers <- peer; return false }, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &http.Server{Handler: server.DrainSocketHandler(nil), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() { _ = httpServer.Close() })
	if code, body, err := drainSocketRequest(socket, http.MethodPost, "/_subrouter/drain"); err == nil || server.Lifecycle.Draining() {
		t.Fatalf("somebody who is refused gets %d %s, and drains the daemon: %t", code, body, server.Lifecycle.Draining())
	}
	if caller := <-callers; (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && (caller.UID != os.Getuid() || caller.PID != os.Getpid()) {
		t.Errorf("the caller is %+v", caller)
	}
	if other := os.Geteuid() + 12345; !daemonsOwn(unixPeer{UID: 0}) || !daemonsOwn(unixPeer{UID: os.Geteuid()}) || daemonsOwn(unixPeer{UID: other}) {
		t.Error("root or the daemon's user is refused, or somebody else is not")
	}
}

// A script that deploys goes on asking while the daemon waits for its last answers. It hears that the daemon stops, and no resume
// makes one that leaves look ready again.
func TestTheDrainSocketAnswersWhileTheDaemonStops(t *testing.T) {
	server := drainSocketTestServer(nil)
	socket := filepath.Join(claudeSocketTestDir(t), drainSocketName)
	sock := serveDrainSocket(socket, server.DrainSocketHandler(drainSocketCaller), slog.New(slog.DiscardHandler))
	if sock == nil {
		t.Fatal("no drain socket")
	}
	t.Cleanup(sock.close)
	started, release := make(chan struct{}), make(chan struct{})
	private, address, privateErr := startDrainTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(started); <-release }))
	go func() {
		if response, err := http.Get("http://" + address); err == nil {
			_ = response.Body.Close()
		}
	}()
	<-started
	signals := make(chan os.Signal, 1)
	served := serveUntilSignalForTest(private, nil, server.Lifecycle, 30*time.Second, privateErr, signals)
	signals <- syscall.SIGTERM
	eventually(t, "drain-status says that the daemon stops", func() bool {
		var status struct{ Draining, Shutting_down bool }
		_, said, err := drainSocketRequest(socket, http.MethodGet, "/_subrouter/drain-status")
		return err == nil && json.Unmarshal([]byte(said), &status) == nil && status.Draining && status.Shutting_down
	})
	if code, _, err := drainSocketRequest(socket, http.MethodPost, "/_subrouter/resume"); err != nil || code != http.StatusConflict || !server.Lifecycle.Draining() {
		t.Errorf("a resume then is answered %d (%v), and the daemon is draining: %t", code, err, server.Lifecycle.Draining())
	}
	close(release)
	if err := <-served; err != nil {
		t.Error(err)
	}
}

// drainCommandMachine is a box as its service sets it up, with a daemon that answers on control.sock, and a shell on it.
func drainCommandMachine(t *testing.T, handler http.Handler, logger *slog.Logger) (sock *controlSock, run func(args ...string) (string, error)) {
	t.Helper()
	home, etc, state := claudeSocketTestDir(t), t.TempDir(), claudeSocketTestDir(t)
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_STATE_DIR", "")
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "")
	etcBefore, serviceBefore := systemdEtcDir, systemdServiceHome
	systemdEtcDir, systemdServiceHome = etc, t.TempDir()
	t.Cleanup(func() { systemdEtcDir, systemdServiceHome = etcBefore, serviceBefore })
	putFile(t, filepath.Join(etc, "default", "subrouter"), "SUBROUTER_ADDR=100.64.0.1:31415\nSUBROUTER_STATE_DIR="+state+"\n")
	sock = keepControlSock(filepath.Join(state, controlSockName), func() error { return nil }, handler, nil, logger)
	t.Cleanup(sock.closeOnce())
	for deadline := time.Now().Add(20 * time.Second); !unixAnswers(sock.path); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no control.sock")
		}
	}
	return sock, func(args ...string) (string, error) {
		var out bytes.Buffer
		if len(args) > 1 { // drainCommand writes to the process's own output
			err := (srRunner{program: "sr", out: &out, errOut: &out}).run(t.Context(), args)
			return out.String(), err
		}
		err := drainCommand("sr", args[0], &out, &out)
		return out.String(), err
	}
}

// PATCHES section 38.1: somebody in a shell on the machine drains, reads and resumes the daemon with no token, though that has every
// credential set up, and the log names who it was. On a box they are root, who has no ~/.subrouter, and anybody else is told so.
func TestDrainCommand(t *testing.T) {
	var logs lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	server := drainSocketTestServer(&logs)
	sock, run := drainCommandMachine(t, server.ControlHandler(), logger)
	// The operator's own folder, which `sudo -u subrouter` keeps in HOME and may not look into, is not in the way.
	own := filepath.Join(os.Getenv("HOME"), ".subrouter")
	if err := os.Mkdir(own, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(own, 0o700) })

	if out, err := run("drain", "--help"); err != nil || !strings.Contains(out, "usage") || server.Lifecycle.Draining() {
		t.Fatalf("drain --help = %v (draining=%v)\n%s", err, server.Lifecycle.Draining(), out)
	}
	if out, err := run("drain", "tomorrow"); err == nil || server.Lifecycle.Draining() {
		t.Fatalf("drain with a word that it does not know = %v (draining=%v)\n%s", err, server.Lifecycle.Draining(), out)
	}
	if out, err := run("drain"); err != nil || !server.Lifecycle.Draining() || !strings.Contains(out, "new sessions get 503") {
		t.Fatalf("drain = %v (draining=%v)\n%s", err, server.Lifecycle.Draining(), out)
	}
	who := "uid=" + strconv.Itoa(os.Getuid())
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		who += " pid=" + strconv.Itoa(os.Getpid())
	}
	if said := logs.String(); !strings.Contains(said, "subrouter lifecycle control") || !strings.Contains(said, who) {
		t.Fatalf("the drain was not logged with its caller (%s):\n%s", who, said)
	}
	var status map[string]any
	if out, err := run("drain-status"); err != nil || json.Unmarshal([]byte(out), &status) != nil || status["draining"] != true || status["active_websocket_turns"] == nil {
		t.Fatalf("drain-status = %v\n%s", err, out)
	}
	if out, err := run("resume"); err != nil || server.Lifecycle.Draining() {
		t.Fatalf("resume = %v (draining=%v)\n%s", err, server.Lifecycle.Draining(), out)
	}
	for _, program := range []string{"subrouter", "sr"} {
		if err := runForProgram(program, []string{"drain-status"}); err != nil {
			t.Fatalf("%s drain-status: %v", program, err)
		}
	}
	server.Lifecycle.BeginShutdown()
	if out, err := run("resume"); err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("a resume as the daemon stops = %v\n%s", err, out)
	}

	if err := os.Chmod(own, 0o700); err != nil {
		t.Fatal(err)
	}
	// Nor is what a killed daemon left there.
	dead, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(own, controlSockName), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	dead.SetUnlinkOnClose(false)
	_ = dead.Close()
	if out, err := run("drain-status"); err != nil {
		t.Fatalf("drain-status beside the socket of a daemon that was killed = %v\n%s", err, out)
	}
	if os.Geteuid() != 0 {
		for _, closed := range []string{filepath.Dir(sock.path), sock.path} {
			if err := os.Chmod(closed, 0); err != nil {
				t.Fatal(err)
			}
			_, err := run("drain")
			if err := os.Chmod(closed, 0o700); err != nil {
				t.Fatal(err)
			}
			if err == nil || !strings.Contains(err.Error(), "sudo sr drain") {
				t.Fatalf("drain by somebody whom %s is closed to = %v, want a hint to use sudo", closed, err)
			}
		}
	}
}

// `sudo subrouter drain-status` is root, and what answers there may be a listener of the service's user. Nothing that it sends
// reaches root's terminal raw, and a link that this user put at the path leads nowhere.
func TestDrainCommandNeverPrintsTheAnswerRaw(t *testing.T) {
	// OSC 52 writes the terminal's clipboard; CSI (0x9b) and BEL follow.
	const hostile = "\x1b]52;c;aGVsbG8=\x07\u009b2J"
	sock, run := drainCommandMachine(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_subrouter/drain-status":
			_, _ = io.WriteString(w, `{"draining": true, "note": "`+"\u009b"+`31m", "\u001b": 1}`)
		case "/_subrouter/resume":
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, "no"+hostile)
		default:
			_, _ = io.WriteString(w, "draining"+hostile)
		}
	}), slog.New(slog.DiscardHandler))
	raw := func(s string) bool { return strings.ContainsAny(s, "\x1b\x07\u009b") }
	if out, err := run("drain-status"); err != nil || raw(out) || !strings.Contains(out, `"draining": true`) {
		t.Errorf("drain-status = %v %q", err, out)
	}
	for _, verb := range []string{"drain", "resume"} {
		if out, err := run(verb); err == nil || raw(out) || raw(err.Error()) {
			t.Errorf("%s = %v, printed %q", verb, err, out)
		}
	}
	elsewhere := sock.path + ".elsewhere"
	if err := errors.Join(os.Rename(sock.path, elsewhere), os.Symlink(elsewhere, sock.path)); err != nil {
		t.Fatal(err)
	}
	if out, err := run("drain-status"); err == nil {
		t.Errorf("drain-status went through a link: %s", out)
	}
}

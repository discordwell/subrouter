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
	"sync"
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

// Where serve puts the socket: <state dir>/drain.sock by default, anywhere
// absolute with SUBROUTER_DRAIN_SOCKET, nowhere with =off or in a supervised
// worker.
func TestDrainSocketPathDefaultsToTheStateDir(t *testing.T) {
	state := claudeSocketTestDir(t)
	t.Setenv("SUBROUTER_STATE_DIR", state)
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}

	for name, tc := range map[string]struct {
		values map[string]string
		// Off and a supervised worker are choices, and quiet; a relative path
		// is a mistake, and says so.
		logged string
	}{
		"off":               {values: map[string]string{drainSocketEnv: "OFF"}},
		"supervised worker": {values: map[string]string{inheritedListenerFDEnv: "3"}},
		"relative path":     {values: map[string]string{drainSocketEnv: "drain.sock"}, logged: "must be an absolute path"},
	} {
		var logs bytes.Buffer
		if sock := startDrainSocket(env(tc.values), drainSocketTestServer(nil).DrainSocketHandler(nil), slog.New(slog.NewTextHandler(&logs, nil))); sock != nil {
			sock.close()
			t.Fatalf("%s: drain socket served at %s, want none", name, sock.path)
		}
		if tc.logged == "" && strings.Contains(logs.String(), "level=ERROR") {
			t.Fatalf("%s: logged an error:\n%s", name, logs.String())
		}
		if tc.logged != "" && !strings.Contains(logs.String(), tc.logged) {
			t.Fatalf("%s: log lacks %q:\n%s", name, tc.logged, logs.String())
		}
	}
	if entries, _ := os.ReadDir(state); len(entries) != 0 {
		t.Fatalf("state dir holds %v after the refused starts, want nothing", entries)
	}

	sock := startDrainSocket(env(nil), drainSocketTestServer(nil).DrainSocketHandler(nil), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if sock == nil || sock.path != filepath.Join(state, drainSocketName) {
		t.Fatalf("default drain socket = %+v, want %s", sock, filepath.Join(state, drainSocketName))
	}
	sock.close()

	moved := filepath.Join(claudeSocketTestDir(t), "elsewhere.sock")
	sock = startDrainSocket(env(map[string]string{drainSocketEnv: moved}), drainSocketTestServer(nil).DrainSocketHandler(nil), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if sock == nil || sock.path != moved {
		t.Fatalf("SUBROUTER_DRAIN_SOCKET=%s served %+v", moved, sock)
	}
	sock.close()
}

// The kernel-reported peer is checked before a byte is read: a peer the check
// refuses gets its connection closed and changes nothing. The real check
// admits root and this user, and reads this process's own uid and pid.
//
// Watched red: with peerListener.Accept returning every connection
// unchecked, the refused client drains the daemon.
func TestDrainSocketRefusesAPeerTheCredentialCheckRejects(t *testing.T) {
	// The listener's Accept runs on the server's goroutine.
	var seenMu sync.Mutex
	var seen []unixPeer
	server := drainSocketTestServer(nil)
	socket := filepath.Join(claudeSocketTestDir(t), drainSocketName)
	listener, err := openPrivateDrainSocketListener(socket, func(peer unixPeer) bool {
		seenMu.Lock()
		defer seenMu.Unlock()
		seen = append(seen, peer)
		return false
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &http.Server{Handler: server.DrainSocketHandler(nil), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	if code, body, err := drainSocketRequest(socket, http.MethodPost, "/_subrouter/drain"); err == nil {
		t.Fatalf("a refused peer got HTTP %d %s, want the connection closed", code, body)
	}
	if server.Lifecycle.Draining() {
		t.Fatal("a refused peer drained the daemon")
	}
	switch runtime.GOOS {
	case "linux", "darwin":
		seenMu.Lock()
		first := append([]unixPeer(nil), seen...)
		seenMu.Unlock()
		if len(first) == 0 || first[0].UID != os.Getuid() || first[0].PID != os.Getpid() {
			t.Fatalf("peer credentials = %+v, want uid %d pid %d", first, os.Getuid(), os.Getpid())
		}
	}

	if !daemonsOwn(unixPeer{UID: 0}) || !daemonsOwn(unixPeer{UID: os.Geteuid()}) {
		t.Fatal("root or the daemon's own user refused")
	}
	if os.Geteuid() != 12345 && daemonsOwn(unixPeer{UID: 12345}) {
		t.Fatal("another user admitted")
	}
}

// The Claude socket's rules (PATCHES §30, and its later path-length fix) hold for
// the drain socket: a dead socket left by a SIGKILL is replaced; a live one is
// never unlinked, whether a foreign process or another daemon holds it; a path
// too long to bind is refused before anything on disk is touched.
func TestDrainSocketKeepsTheClaudeSocketsStaleAndLeaseRules(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := drainSocketTestServer(nil).DrainSocketHandler(nil)
	answers := func(socket string) bool {
		_, _, err := drainSocketRequest(socket, http.MethodGet, "/_subrouter/drain-status")
		return err == nil
	}

	t.Run("a dead socket is replaced", func(t *testing.T) {
		socket := filepath.Join(claudeSocketTestDir(t), drainSocketName)
		dead, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		dead.SetUnlinkOnClose(false)
		_ = os.Chmod(socket, 0o600)
		_ = dead.Close()
		sock := serveDrainSocket(socket, handler, logger)
		if sock == nil || !answers(socket) {
			t.Fatal("a dead socket at the path was not replaced")
		}
		sock.close()
	})
	t.Run("a live foreign listener is left serving", func(t *testing.T) {
		socket := filepath.Join(claudeSocketTestDir(t), drainSocketName)
		foreign, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(socket, 0o600)
		defer foreign.Close()
		go func() {
			for {
				conn, err := foreign.Accept()
				if err != nil {
					return
				}
				_ = conn.Close()
			}
		}()
		if sock := serveDrainSocket(socket, handler, logger); sock != nil {
			sock.close()
			t.Fatal("served over a live foreign socket")
		}
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatalf("the foreign listener lost its path: %v", err)
		}
		_ = conn.Close()
	})
	t.Run("a second daemon does not take a live drain socket", func(t *testing.T) {
		socket := filepath.Join(claudeSocketTestDir(t), drainSocketName)
		first := serveDrainSocket(socket, handler, logger)
		if first == nil {
			t.Fatal("first drain socket not served")
		}
		defer first.close()
		if second := serveDrainSocket(socket, handler, logger); second != nil {
			second.close()
			t.Fatal("a second drain socket was served at a live one's path")
		}
		if !answers(socket) {
			t.Fatal("the first drain socket stopped answering when a second tried its path")
		}
	})
	t.Run("a path too long is refused before anything is touched", func(t *testing.T) {
		dir := claudeSocketTestDir(t)
		limit := maxUnixSocketPath - len(".bind")
		socket := filepath.Join(dir, strings.Repeat("d", limit+1-len(dir)-1))
		var logged bytes.Buffer
		if sock := serveDrainSocket(socket, handler, slog.New(slog.NewTextHandler(&logged, nil))); sock != nil {
			sock.close()
			t.Fatalf("served a %d-byte path, over the %d-byte limit", len(socket), limit)
		}
		if !strings.Contains(logged.String(), "byte limit") {
			t.Fatalf("the refusal does not name the limit:\n%s", logged.String())
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("the refused path left %v on disk", entries)
		}
	})
}

// The drain socket outlives the listeners: during the SIGTERM drain it still
// answers drain-status, which says shutting_down, and refuses a resume that
// would make a leaving process look ready.
//
// Watched red: with shutdownOnSignal back to lifecycle.Drain(), drain-status
// never says shutting_down and the resume is accepted.
func TestDrainSocketAnswersThroughTheSIGTERMDrain(t *testing.T) {
	server := drainSocketTestServer(nil)
	socket := filepath.Join(claudeSocketTestDir(t), drainSocketName)
	sock := serveDrainSocket(socket, server.DrainSocketHandler(drainSocketCaller), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if sock == nil {
		t.Fatal("drain socket not served")
	}
	t.Cleanup(sock.close)

	started := make(chan struct{})
	release := make(chan struct{})
	private, privateAddr, privateErr := startDrainTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-release
	}))
	go func() {
		if response, err := (&http.Client{Timeout: 30 * time.Second}).Get("http://" + privateAddr); err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
	}()
	<-started
	sigCh := make(chan os.Signal, 1)
	served := serveUntilSignalForTest(private, nil, server.Lifecycle, 30*time.Second, privateErr, sigCh)
	sigCh <- syscall.SIGTERM

	var status map[string]any
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, said, err := drainSocketRequest(socket, http.MethodGet, "/_subrouter/drain-status")
		if err != nil {
			t.Fatalf("drain-status during the SIGTERM drain: %v", err)
		}
		status = nil
		_ = json.Unmarshal([]byte(said), &status)
		if status["shutting_down"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("drain-status during the SIGTERM drain = %v, want shutting_down", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status["draining"] != true {
		t.Fatalf("drain-status during the SIGTERM drain = %v, want draining", status)
	}
	if code, _, err := drainSocketRequest(socket, http.MethodPost, "/_subrouter/resume"); err != nil || code != http.StatusConflict || !server.Lifecycle.Draining() {
		t.Fatalf("resume during the SIGTERM drain = %d %v (draining=%v), want HTTP 409 and still draining", code, err, server.Lifecycle.Draining())
	}
	close(release)
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not return after the stream finished")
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

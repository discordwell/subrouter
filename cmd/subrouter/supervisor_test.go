package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/testenv"
)

func privateSocketTempRoot(t *testing.T) string {
	t.Helper()
	if info, err := os.Stat("/private/tmp"); err == nil && info.IsDir() {
		return "/private/tmp"
	}
	return os.TempDir()
}

// TestMain lets the test binary double as a minimal supervised worker so
// startWorkerGeneration can be exercised end to end without a real build, as
// the stand-in serve of the daemon-log tests (runDaemonLogChild), as main()
// itself in an ended login session (runMainChild), as a `subrouter standby`
// process (runStandbyChild, standby_test.go), and as a real serve
// (runServeChild, self_start_serve_test.go). For the tests themselves it
// first clears the exported store overrides, so a test's own HOME decides
// where every store lives (test_env_isolation_test.go).
func TestMain(m *testing.M) {
	testenv.StayHere() // the daemons below are this program too
	if runBuild() {
		return
	}
	if spec := os.Getenv("SUBROUTER_TEST_STANDBY_CHILD"); spec != "" {
		runStandbyChild(spec)
		return
	}
	if len(os.Args) > 1 && (os.Getenv(serveWorkerEnv) != "" || os.Getenv("SUBROUTER_TEST_SUPERVISE") != "") {
		runHandoverChild(os.Args[1], os.Args[2:])
		return
	}
	if os.Getenv("SUBROUTER_TEST_FAKE_WORKER") == "1" {
		runFakeWorker()
		return
	}
	if os.Getenv("SUBROUTER_TEST_DAEMON_LOG_CHILD") == "1" {
		runDaemonLogChild()
		return
	}
	if argv := os.Getenv("SUBROUTER_TEST_MAIN_CHILD"); argv != "" {
		runMainChild(argv)
		return
	}
	if args := os.Getenv("SUBROUTER_TEST_SERVE_CHILD"); args != "" {
		runServeChild(args)
		return
	}
	// A developer shell inside Claude Code (or an sr launch) selects its own
	// Claude config directory, which the default Claude store now honors.
	// Tests that need one set it themselves. (testenv.IsolateHome below
	// unsets CLAUDE_CONFIG_DIR too, with the other store overrides.)
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	os.Unsetenv("CLAUDE_CODE_REMOTE_MEMORY_DIR")
	// Launch-config tests compare exact header sets; the client name is
	// host-specific, so it is off unless a test sets it.
	srClientName = func() string { return "" }
	srClientVersion = func() string { return "" }
	removeHome := testenv.IsolateHome()
	isolatedHome = os.Getenv("HOME")
	code := m.Run()
	removeHome()
	os.Exit(code)
}

const serveWorkerEnv = "SUBROUTER_TEST_SERVE_WORKER"

// runHandoverChild runs the binary's own supervise and, as the worker it
// starts, the real serve or the fake one.
func runHandoverChild(verb string, args []string) {
	if idle, err := time.ParseDuration(os.Getenv("SUBROUTER_TEST_RETIRED_IDLE")); err == nil {
		retiredIdle = idle
	}
	if slow, err := time.ParseDuration(os.Getenv("SUBROUTER_TEST_SLOW_SIGNALS")); err == nil {
		ask := askForSignals
		askForSignals = func() (chan os.Signal, func()) {
			time.Sleep(slow)
			return ask()
		}
	}
	var err error
	switch {
	case verb == "supervise" && os.Getenv("SUBROUTER_TEST_SUPERVISOR_BEFORE") != "":
		err = superviseAsBefore(args)
	case verb == "supervise":
		err = supervise(args)
	case os.Getenv(serveWorkerEnv) != "":
		err = serve(args)
	default:
		runFakeWorker()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, verb+":", err)
		os.Exit(1)
	}
}

// runFakeWorker is a worker as its supervisor sees it: it says how many accounts it has, accepts on the sockets that it was handed
// once it is chosen, and lets go of them and ends when it is told to leave.
func runFakeWorker() {
	self := &worker{chosen: make(chan struct{})}
	go self.leaveWithoutSupervisor()
	claudeSock := newClaudeSocket("", os.Getenv)
	handed, err := handedSockets()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake worker:", err)
		os.Exit(1)
	}
	listener, err := inheritedListenerFromEnv()
	if err != nil || listener == nil {
		fmt.Fprintln(os.Stderr, "fake worker: no inherited listener:", err)
		os.Exit(1)
	}
	if os.Getenv("SUBROUTER_TEST_FAKE_WORKER_HANG") == "1" {
		// Alive, holding the inherited listener, never serving. A bare
		// select{} would panic on deadlock and exit, which is a different
		// failure than the one under test.
		time.Sleep(time.Hour)
		return
	}
	// The lock of sessions.json: a worker has it for as long as it runs, and none starts without it. The real serve waits for it.
	if path := os.Getenv("SUBROUTER_TEST_FAKE_WORKER_LOCK"); path != "" {
		lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err == nil {
			err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake worker: the lock is taken:", err)
			os.Exit(1)
		}
		defer lock.Close()
	}
	mux := http.NewServeMux()
	retired := make(chan struct{})
	var retiredOnce sync.Once
	mux.HandleFunc("/_subrouter/ready", func(w http.ResponseWriter, _ *http.Request) {
		if os.Getenv("SUBROUTER_TEST_FAKE_WORKER_NEVER_READY") == "1" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/_subrouter/test-launch", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"args": os.Args[1:],
			"env":  os.Getenv("SUBROUTER_TEST_LAUNCH_ENV"),
		})
	})
	mux.HandleFunc("/_subrouter/test-private-data-router", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, os.Getenv("SUBROUTER_PRIVATE_DATA_ROUTER"))
	})
	pid := strconv.Itoa(os.Getpid())
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Fake-Worker-Pid", pid)
		_, _ = w.Write([]byte("fake-worker"))
	})
	mux.HandleFunc("/refuse", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Fake-Worker-Pid", pid)
		http.Error(w, `{"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked"}}`, http.StatusUnauthorized)
	})
	mux.HandleFunc("/_subrouter/test-claude-socket-guard", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(claudeSock.socketGuard().Status())
	})
	mux.HandleFunc("/_subrouter/test-peer", func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("X-Fake-Worker-Pid", pid)
		_, _ = io.WriteString(w, request.RemoteAddr)
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("X-Fake-Worker-Pid", pid)
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		for {
			if _, err := os.Stat(request.URL.Query().Get("gate")); err == nil {
				break
			}
			select {
			case <-request.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		_, _ = io.WriteString(w, "second\n")
	})
	mux.HandleFunc("/hold", func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("X-Fake-Worker-Pid", pid)
		_, _ = io.Copy(io.Discard, request.Body)
		<-retired
		_, _ = io.WriteString(w, "released")
	})
	// While the file SUBROUTER_TEST_FAKE_WORKER_HANG_FILE names holds this
	// worker's pid, no handler answers: the worker is alive, accepts
	// connections and says nothing. A stream already being sent goes on. The
	// pid keeps the silence off the worker that replaces this one, which
	// starts with the same environment.
	handler := http.Handler(mux)
	if hangFile := os.Getenv("SUBROUTER_TEST_FAKE_WORKER_HANG_FILE"); hangFile != "" {
		handler = http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			for {
				silenced, _ := os.ReadFile(hangFile)
				if strings.TrimSpace(string(silenced)) != pid {
					break
				}
				select {
				case <-request.Context().Done():
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
			mux.ServeHTTP(w, request)
		})
	}
	var answers sync.WaitGroup // under way, but for those to its supervisor
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, line := r.Context().Value(http.LocalAddrContextKey).(*net.UnixAddr); !line {
			answers.Add(1)
			defer answers.Done()
		}
		handler.ServeHTTP(w, r)
	})}
	claudeSock.startGuarded(server, nil)
	mux.HandleFunc("GET "+servePath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"accounts":%s}`, cmp.Or(os.Getenv("SUBROUTER_TEST_FAKE_WORKER_ACCOUNTS"), "1"))
	})
	mux.HandleFunc("POST "+servePath, func(w http.ResponseWriter, _ *http.Request) {
		close(self.chosen)
		for name, listener := range handed {
			if name == handedClaude {
				listener = loopbackTCPListener{Listener: listener, addr: listener.Addr()}
			}
			go func() { _ = server.Serve(listener) }()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM, retireSignal)
	go func() {
		for sig := range signals {
			retiredOnce.Do(func() { close(retired) })
			if sig == syscall.SIGTERM {
				_ = server.Shutdown(context.Background())
				os.Exit(0)
			}
			for _, listener := range handed {
				_ = listener.Close()
			}
			server.SetKeepAlivesEnabled(false)
			go func() {
				time.Sleep(50 * time.Millisecond)
				answers.Wait()
				time.Sleep(50 * time.Millisecond) // the last bytes go out after their handler has returned
				os.Exit(0)
			}()
		}
	}()
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "fake worker:", err)
		os.Exit(1)
	}
	select {}
}

func TestParseSupervisorConfigSeparatesWorkerArguments(t *testing.T) {
	config, err := parseSupervisorConfig([]string{
		"--addr", "0.0.0.0:31415",
		"--control-socket", "/var/run/subrouter-test.sock",
		"--worker-bin", "/usr/local/bin/subrouter",
		"--",
		"serve", "--sr-switch-interval", "10m", "--bedrock",
	})
	if err != nil {
		t.Fatal(err)
	}
	if config.Addr != "0.0.0.0:31415" || config.WorkerBin != "/usr/local/bin/subrouter" {
		t.Fatalf("unexpected config: %+v", config)
	}
	if config.ControlSocket != "/var/run/subrouter-test.sock" {
		t.Fatalf("control socket = %q", config.ControlSocket)
	}
	want := []string{"--sr-switch-interval", "10m", "--bedrock"}
	if fmt.Sprint(config.WorkerArgs) != fmt.Sprint(want) {
		t.Fatalf("worker args = %v, want %v", config.WorkerArgs, want)
	}
}

func TestParseSupervisorConfigIncludesBoundedWorkerStopGrace(t *testing.T) {
	config, err := parseSupervisorConfig([]string{
		"--control-socket", "/var/run/subrouter-test.sock",
		"--worker-bin", "/usr/local/bin/subrouter",
		"--worker-stop-grace", "125ms",
	})
	if err != nil {
		t.Fatal(err)
	}
	field := reflect.ValueOf(config).FieldByName("WorkerStopGrace")
	if !field.IsValid() {
		t.Fatal("supervisor config has no bounded worker stop grace")
	}
	if got := time.Duration(field.Int()); got != 125*time.Millisecond {
		t.Fatalf("worker stop grace = %s, want 125ms", got)
	}
}

func TestPrepareControlSocketRefusesRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sock")
	if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareControlSocket(path); err == nil {
		t.Fatal("expected regular control-socket path to be rejected")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "keep" {
		t.Fatalf("regular file was modified: %q", body)
	}
}

func TestOpenPrivateLocalDataListenerPermissionsAndStaleSafety(t *testing.T) {
	directory, err := os.MkdirTemp(privateSocketTempRoot(t), "sr-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "data.sock")
	listener, err := openPrivateServedSocket(socket, "local data socket")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode = %v, want mode-0600 socket", info.Mode())
	}
	_ = listener.Close()
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o666); err != nil {
		t.Fatal(err)
	}
	_ = stale.Close()
	if _, err := openPrivateServedSocket(socket, "local data socket"); err == nil || !strings.Contains(err.Error(), "refuse unsafe stale socket") {
		t.Fatalf("unsafe stale socket open = %v", err)
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("unsafe stale socket was removed: %v", err)
	}
}

func TestPrivateLocalDataListenerLifetimeLockRejectsSecondOwner(t *testing.T) {
	directory, err := os.MkdirTemp(privateSocketTempRoot(t), "sr-lock-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	socket := filepath.Join(directory, "data.sock")
	first, err := openPrivateServedSocket(socket, "local data socket")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	before, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openPrivateServedSocket(socket, "local data socket"); err == nil || !strings.Contains(err.Error(), "already owned") {
		t.Fatalf("second opener = %v", err)
	}
	after, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("second opener replaced the live socket")
	}
}

func TestPrivateLocalDataListenerDoesNotUnlinkSuccessor(t *testing.T) {
	directory, err := os.MkdirTemp(privateSocketTempRoot(t), "sr-successor-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	socket := filepath.Join(directory, "data.sock")
	first, err := openPrivateServedSocket(socket, "local data socket")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(socket, socket+".old"); err != nil {
		t.Fatal(err)
	}
	successor, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	successor.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Lstat(socket)
	_ = first.Close()
	after, err := os.Lstat(socket)
	if err != nil {
		t.Fatalf("successor unlinked: %v", err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("successor identity changed")
	}
	_ = successor.Close()
}

func TestLocalDataSocketLeasePinsParentDuringStaleRecovery(t *testing.T) {
	root, err := os.MkdirTemp(privateSocketTempRoot(t), "sr-parent-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	parent := filepath.Join(root, "private")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(parent, "data.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = stale.Close()
	lease, err := acquireLocalDataSocketLease(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	oldParent := parent + ".old"
	if err := os.Rename(parent, oldParent); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	successor, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	successor.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o600); err != nil {
		t.Fatal(err)
	}
	defer successor.Close()
	if err := lease.removeStaleSocket(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(oldParent, "data.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pinned stale socket remains: %v", err)
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("replacement-parent socket was touched: %v", err)
	}
}

func TestOpenPrivateLocalDataListenerRejectsSymlinkPath(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "data.sock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := openPrivateServedSocket(link, "local data socket"); err == nil {
		t.Fatal("symlink local-data socket path was accepted")
	}
	body, err := os.ReadFile(target)
	if err != nil || string(body) != "keep" {
		t.Fatalf("symlink target changed: body=%q err=%v", body, err)
	}
}

// Where no worker comes up any more the supervisor ends, and whatever runs it starts it again.
func TestASupervisorEndsWhenNoWorkerComesUp(t *testing.T) {
	config := testSupervisorConfig(t, claudeSocketTestDir(t))
	program := filepath.Join(filepath.Dir(config.ControlSocket), "program")
	if err := os.Symlink(os.Args[0], program); err != nil {
		t.Fatal(err)
	}
	config.WorkerBin = program
	ts := startTestSupervisor(t, config)
	if err := os.Remove(program); err != nil {
		t.Fatal(err)
	}
	_ = syscall.Kill(getSupervisorStatus(t, unixHTTPClient(config.ControlSocket)).Worker.PID, syscall.SIGKILL)
	if err := ts.waitExit(t, 30*time.Second, "with no program to start"); err == nil || !strings.Contains(err.Error(), "active worker recovery failed") {
		t.Fatalf("the supervisor ended with %v", err)
	}
}

func TestValidateSupervisorConfigRejectsRelativeControlSocket(t *testing.T) {
	config := supervisorConfig{
		Addr:          "0.0.0.0:31415",
		ControlSocket: "subrouter.sock",
		WorkerBin:     "/usr/local/bin/subrouter",
		ReadyTimeout:  time.Second,
	}
	if err := validateSupervisorConfig(config); err == nil {
		t.Fatal("expected relative control socket to be rejected")
	}
}

func TestValidateSupervisorConfigRejectsWorkerAddress(t *testing.T) {
	config := supervisorConfig{
		Addr:          "0.0.0.0:31415",
		ControlSocket: "/var/run/subrouter-test.sock",
		WorkerBin:     "/usr/local/bin/subrouter",
		ReadyTimeout:  time.Second,
		WorkerArgs:    []string{"--addr", "127.0.0.1:1"},
	}
	if err := validateSupervisorConfig(config); err == nil {
		t.Fatal("expected worker --addr to be rejected")
	}
}

func TestInheritedListenerFromEnv(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpListener := listener.(*net.TCPListener)
	file, err := tcpListener.File()
	if err != nil {
		t.Fatal(err)
	}
	_ = listener.Close()
	t.Setenv(inheritedListenerFDEnv, fmt.Sprint(file.Fd()))

	inherited, err := inheritedListenerFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer inherited.Close()
	if inherited == nil {
		t.Fatal("expected inherited listener")
	}
	accepted := make(chan struct{})
	go func() {
		connection, acceptErr := inherited.Accept()
		if acceptErr == nil {
			_ = connection.Close()
			close(accepted)
		}
	}()
	connection, err := net.Dial("tcp", inherited.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprint(connection, "PROXY TCP4 192.0.2.10 198.51.100.20 43210 31415\r\n")
	_ = connection.Close()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("inherited listener did not accept a connection")
	}
	_ = file.Close()
	if value := os.Getenv(inheritedListenerFDEnv); value != "" {
		t.Fatalf("%s was not cleared", inheritedListenerFDEnv)
	}
}

// reservedAddresses are those that a test of this run has already. Two workers
// may serve one address (setReusePort), so of two tests with the same one
// neither would be refused it, and each would hear the other's worker.
var reservedAddresses sync.Map

// reserveSupervisorAddress returns a loopback address that nothing listens
// on, for a supervisor that binds it later, after its first worker has
// started. The port is below the ones the kernel gives to a socket that asks
// for any port (32768 and up on Linux, 49152 and up on macOS), so a test of
// another package, running at the same time, cannot be given it in between.
func reserveSupervisorAddress(t *testing.T) string {
	t.Helper()
	const lowest, ports = 20000, 10000
	for range 100 {
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(lowest+rand.IntN(ports)))
		listener, err := net.Listen("tcp", address)
		if err != nil {
			continue
		}
		if err := listener.Close(); err != nil {
			t.Fatal(err)
		}
		if _, taken := reservedAddresses.LoadOrStore(address, true); taken {
			continue
		}
		return address
	}
	t.Fatalf("found no free loopback port from %d to %d", lowest, lowest+ports-1)
	return ""
}

func unixHTTPClient(socket string) *http.Client {
	return &http.Client{
		Timeout: time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
	}
}

type supervisorControlStatus struct {
	Accepting    bool                      `json:"accepting"`
	Workers      int                       `json:"workers"`
	Starts       string                    `json:"starts"`
	Held         string                    `json:"held"`
	Says         []string                  `json:"says"`
	Worker       activeWorkerProcessStatus `json:"active_worker"`
	Version      string                    `json:"version"`
	ClaudeSocket string                    `json:"claude_socket"`

	ClaudeSocketRebinds int `json:"claude_socket_rebinds"`

	ClaudeSocketYield     *claudeSocketYieldView `json:"claude_socket_yield"`
	ClaudeSocketExitGuard exitGuardView          `json:"claude_socket_exit_guard"`

	WorkerProbe workerProbeView `json:"worker_probe"`
}

func waitForSupervisorStatus(t *testing.T, client *http.Client, runDone <-chan error) supervisorControlStatus {
	t.Helper()
	// A supervisor that ended is reported at once, so the limit is only for
	// one that is slow to start on a busy machine.
	deadline := time.Now().Add(supervisorStatusReadLimit)
	for time.Now().Before(deadline) {
		select {
		case err := <-runDone:
			t.Fatalf("supervisor exited before control became ready: %v", err)
		default:
		}
		status, err := fetchSupervisorStatus(client)
		if err == nil {
			return status
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("supervisor control socket did not become ready in %s", supervisorStatusReadLimit)
	return supervisorControlStatus{}
}

func getSupervisorStatus(t *testing.T, client *http.Client) supervisorControlStatus {
	t.Helper()
	// A busy machine can take longer than the client's limit to answer, and a
	// slow answer is not a failed one: only a read that keeps timing out fails.
	// Nor is one that meets the supervisor as it changes its build.
	deadline := time.Now().Add(supervisorStatusReadLimit)
	for {
		status, err := fetchSupervisorStatus(client)
		if err == nil {
			return status
		}
		if slow := new(url.Error); !errors.As(err, &slow) || time.Now().After(deadline) {
			t.Fatalf("supervisor status: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const supervisorStatusReadLimit = 30 * time.Second

func fetchSupervisorStatus(client *http.Client) (supervisorControlStatus, error) {
	response, err := client.Get("http://supervisor/_subrouter/supervisor-status")
	if err != nil {
		return supervisorControlStatus{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return supervisorControlStatus{}, fmt.Errorf("status = %d", response.StatusCode)
	}
	var status supervisorControlStatus
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		return supervisorControlStatus{}, err
	}
	return status, nil
}

func waitForSupervisorListenerClosed(t *testing.T, address string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		connection, err := net.DialTimeout("tcp", address, 20*time.Millisecond)
		if err != nil {
			return
		}
		_ = connection.Close()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("retired supervisor listener still accepted new connections")
}

func TestTerminateWorkerKillsAfterGracePeriod(t *testing.T) {
	if os.Getenv("SUBROUTER_TEST_IGNORE_TERM") == "1" {
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("ready")
		for {
			time.Sleep(time.Hour)
		}
	}

	command := exec.Command(os.Args[0], "-test.run=TestTerminateWorkerKillsAfterGracePeriod")
	command.Env = append(os.Environ(), "SUBROUTER_TEST_IGNORE_TERM=1")
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
		}
	})
	worker := &workerGeneration{command: command, done: make(chan struct{})}
	go func() { worker.setWaitError(command.Wait()) }()
	if !bufio.NewScanner(stdout).Scan() {
		t.Fatal("worker helper did not become ready")
	}

	terminateWorker(worker, 10*time.Millisecond)
	if command.ProcessState == nil || command.ProcessState.Success() {
		t.Fatalf("worker was not killed after grace period: %v", command.ProcessState)
	}
}

// A worker that serves traffic but never reports ready must not keep the
// public listener closed. Refusing the initial generation is what turned one
// provider's unusable credentials into a total outage on 2026-09-04: the
// supervisor exited before binding and launchd restart-looped it.
func TestTheFirstWorkerServesWhenReadinessNeverArrives(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_NEVER_READY", "1")
	config := testSupervisorConfig(t, claudeSocketTestDir(t))
	config.ReadyTimeout = 300 * time.Millisecond
	startTestSupervisor(t, config)
	if pid, err := answeringWorkerPID(config.Addr); err != nil || pid == 0 {
		t.Fatalf("an unready worker does not serve: %d, %v", pid, err)
	}
}

// A box whose Codex logins are all dead is never ready, and still takes a new
// build. One whose worker is ready keeps it.
func TestAnUnreadyReplacementIsTakenOnlyForAnUnreadyWorker(t *testing.T) {
	for name, incumbentReady := range map[string]bool{"a ready worker stays": true, "an unready one goes": false} {
		t.Run(name, func(t *testing.T) {
			if !incumbentReady {
				t.Setenv("SUBROUTER_TEST_FAKE_WORKER_NEVER_READY", "1")
			}
			config := testSupervisorConfig(t, claudeSocketTestDir(t))
			config.ReadyTimeout = time.Second
			ts := startTestSupervisor(t, config)
			before := ts.activeWorker()
			t.Setenv("SUBROUTER_TEST_FAKE_WORKER_NEVER_READY", "1")
			err := ts.upgradeWith(nil)
			if replaced := ts.activeWorker() != before; replaced == incumbentReady || (err == nil) == incumbentReady {
				t.Fatalf("replaced = %v, err = %v", replaced, err)
			}
		})
	}
}

// A first worker that exits, or that never answers on its line, serves
// nobody. The supervisor ends then, and does not hold an address that nobody
// answers at.
func TestASupervisorEndsWhenItsFirstWorkerServesNobody(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER", "1")
	for name, want := range map[string]string{"exits": "worker exited before readiness", "never answers": "worker readiness timed out"} {
		t.Run(name, func(t *testing.T) {
			config := testSupervisorConfig(t, claudeSocketTestDir(t))
			config.ReadyTimeout = 300 * time.Millisecond
			if t.Setenv("SUBROUTER_TEST_FAKE_WORKER_HANG", "1"); name == "exits" {
				config.ReadyTimeout, config.WorkerBin = 10*time.Second, filepath.Join(t.TempDir(), "exits")
				if err := os.WriteFile(config.WorkerBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			s, err := newSupervisor(config, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.run(make(chan os.Signal)); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("the supervisor ended with %v, want %q", err, want)
			}
			if tcpAnswers(config.Addr) {
				t.Error("its address is still open")
			}
		})
	}
}

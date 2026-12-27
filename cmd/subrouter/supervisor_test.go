package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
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

	"github.com/discordwell/subrouter/internal/front"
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

func runFakeWorker() {
	claudeSock := newClaudeSocket("", os.Getenv)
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
	server := &http.Server{Handler: handler}
	claudeSock.startGuarded(server, nil)
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM)
	if retireSignal != nil {
		signal.Notify(signals, retireSignal)
	}
	go func() {
		for sig := range signals {
			retiredOnce.Do(func() { close(retired) })
			if sig == syscall.SIGTERM {
				_ = server.Shutdown(context.Background())
				os.Exit(0)
			}
			server.SetKeepAlivesEnabled(false)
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

func TestMonitorWorkerReportsFatalWhenRecoveryFails(t *testing.T) {
	router, err := front.NewRouter(front.Backend{ID: "failed", Address: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	worker := &workerGeneration{
		id:      "failed",
		command: &exec.Cmd{Process: &os.Process{Pid: 12345}},
		done:    done,
		err:     errors.New("worker exited"),
	}
	s := &supervisor{
		config: supervisorConfig{
			WorkerBin:    filepath.Join(t.TempDir(), "missing-subrouter"),
			ReadyTimeout: time.Second,
		},
		router:  router,
		fatal:   make(chan error, 1),
		workers: map[string]*workerGeneration{"failed": worker},
	}

	s.monitorWorker(worker)
	select {
	case fatalErr := <-s.fatal:
		if !strings.Contains(fatalErr.Error(), "active worker recovery failed") {
			t.Fatalf("fatal error = %v", fatalErr)
		}
	default:
		t.Fatal("failed active-worker recovery was not reported as fatal")
	}
}

func TestUpgradeRejectedAfterShutdownBegins(t *testing.T) {
	s := &supervisor{stopping: true}
	err := s.upgradeLocked()
	if err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("upgrade error = %v, want shutdown rejection", err)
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
	Active       front.Backend             `json:"active"`
	Backends     []front.BackendStatus     `json:"backends"`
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
	deadline := time.Now().Add(supervisorStatusReadLimit)
	for {
		status, err := fetchSupervisorStatus(client)
		if err == nil {
			return status
		}
		var slow net.Error
		if !errors.As(err, &slow) || !slow.Timeout() || time.Now().After(deadline) {
			t.Fatalf("supervisor status: %v", err)
		}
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

// Regression: the supervisor closes its copy of the worker's unix listener
// after the fork. That close must not unlink the socket path, because the
// supervisor keeps dialing that path for readiness checks and client routing.
func TestStartWorkerGenerationKeepsSocketPathDialable(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER", "1")
	config := supervisorConfig{
		WorkerBin:    os.Args[0],
		ReadyTimeout: 10 * time.Second,
	}
	generation, err := startWorkerGeneration(config, generationInitial)
	if err != nil {
		t.Fatalf("startWorkerGeneration: %v", err)
	}
	t.Cleanup(func() { terminateWorker(generation, time.Second) })

	info, err := os.Lstat(generation.address)
	if err != nil {
		t.Fatalf("worker socket path was unlinked: %v", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("worker socket path is not a socket: %v", info.Mode())
	}

	connection, err := net.DialTimeout(generation.network, generation.address, time.Second)
	if err != nil {
		t.Fatalf("dial worker socket: %v", err)
	}
	defer connection.Close()
	if err := front.WriteProxyProtocolHeader(connection, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(connection, "GET /_subrouter/ready HTTP/1.0\r\nHost: worker\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = connection.SetReadDeadline(time.Now().Add(2 * time.Second))
	status, err := bufio.NewReader(connection).ReadString('\n')
	if err != nil {
		t.Fatalf("read worker response: %v", err)
	}
	if !strings.Contains(status, "200") {
		t.Fatalf("worker ready status = %q", status)
	}
}

func TestRetiredWorkerPreservesPinnedConnectionUntilClientCloses(t *testing.T) {
	backendA := startSupervisorLineBackend(t, "a")
	backendB := startSupervisorLineBackend(t, "b")
	router, err := front.NewRouter(front.Backend{ID: "a", Address: backendA})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = router.Serve(listener) }()

	connection, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	assertSupervisorLineReply(t, connection, "before", "a:before")
	if err := router.Switch(front.Backend{ID: "b", Address: backendB}); err != nil {
		t.Fatal(err)
	}
	s := &supervisor{
		config:  supervisorConfig{DrainTimeout: 20 * time.Millisecond, WorkerStopGrace: 20 * time.Millisecond},
		router:  router,
		workers: map[string]*workerGeneration{},
	}
	done := make(chan struct{})
	go func() {
		s.reapWhenIdle("a")
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("retired backend was reaped while its client remained connected")
	case <-time.After(60 * time.Millisecond):
	}
	assertSupervisorLineReply(t, connection, "after", "a:after")
	if !supervisorBackendPresent(router.Status(), "a") {
		t.Fatal("retired backend disappeared while its client remained connected")
	}
	_ = connection.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("retired backend was not reaped after its last client closed")
	}
	if supervisorBackendPresent(router.Status(), "a") {
		t.Fatal("drained backend remained in router status")
	}
}

func startSupervisorLineBackend(t *testing.T, name string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer connection.Close()
				scanner := bufio.NewScanner(connection)
				if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "PROXY ") {
					return
				}
				for scanner.Scan() {
					_, _ = fmt.Fprintf(connection, "%s:%s\n", name, scanner.Text())
				}
			}()
		}
	}()
	return listener.Addr().String()
}

func assertSupervisorLineReply(t *testing.T, connection net.Conn, request, want string) {
	t.Helper()
	_ = connection.SetDeadline(time.Now().Add(time.Second))
	if _, err := fmt.Fprintf(connection, "%s\n", request); err != nil {
		t.Fatal(err)
	}
	got, err := bufio.NewReader(connection).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(got) != want {
		t.Fatalf("reply = %q, want %q", strings.TrimSpace(got), want)
	}
}

func supervisorBackendPresent(statuses []front.BackendStatus, id string) bool {
	for _, status := range statuses {
		if status.ID == id {
			return true
		}
	}
	return false
}

// A worker that serves traffic but never reports ready must not keep the
// public listener closed. Refusing the initial generation is what turned one
// provider's unusable credentials into a total outage on 2026-09-04: the
// supervisor exited before binding and launchd restart-looped it.
func TestInitialWorkerGenerationServesWhenReadinessNeverArrives(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER", "1")
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_NEVER_READY", "1")
	config := supervisorConfig{WorkerBin: os.Args[0], ReadyTimeout: 300 * time.Millisecond}

	generation, err := startWorkerGeneration(config, generationInitial)
	if err != nil {
		t.Fatalf("initial generation must start without readiness: %v", err)
	}
	t.Cleanup(func() { terminateWorker(generation, time.Second) })

	connection, err := net.DialTimeout(generation.network, generation.address, time.Second)
	if err != nil {
		t.Fatalf("dial unready worker: %v", err)
	}
	defer connection.Close()
	if err := front.WriteProxyProtocolHeader(connection, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(connection, "GET / HTTP/1.0\r\nHost: worker\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = connection.SetReadDeadline(time.Now().Add(2 * time.Second))
	body, err := io.ReadAll(connection)
	if err != nil {
		t.Fatalf("read from unready worker: %v", err)
	}
	if !strings.Contains(string(body), "fake-worker") {
		t.Fatalf("unready worker did not serve proxy traffic: %q", body)
	}
}

// A replacement generation is free to refuse: the current worker keeps serving.
func TestReplacementWorkerGenerationStillRequiresReadiness(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER", "1")
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_NEVER_READY", "1")
	config := supervisorConfig{WorkerBin: os.Args[0], ReadyTimeout: 300 * time.Millisecond}

	generation, err := startWorkerGeneration(config, generationReplacement)
	if err == nil {
		terminateWorker(generation, time.Second)
		t.Fatal("a replacement worker that never becomes ready must be rejected")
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
			config.ReadyTimeout = 2 * time.Second
			ts := startTestSupervisor(t, config)
			before := ts.router.Active().ID
			t.Setenv("SUBROUTER_TEST_FAKE_WORKER_NEVER_READY", "1")
			err := ts.upgrade()
			if replaced := ts.router.Active().ID != before; replaced == incumbentReady || (err == nil) == incumbentReady {
				t.Fatalf("replaced = %v, err = %v", replaced, err)
			}
		})
	}
}

// An initial worker that exits has nothing to serve, so the error stays fatal
// instead of leaving the supervisor routing to a dead socket.
func TestInitialWorkerGenerationStillFailsWhenWorkerExits(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER", "1")
	binary := filepath.Join(t.TempDir(), "exiting-worker")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := supervisorConfig{WorkerBin: binary, ReadyTimeout: 300 * time.Millisecond}

	generation, err := startWorkerGeneration(config, generationInitial)
	if err == nil {
		terminateWorker(generation, time.Second)
		t.Fatal("a worker that exited must not be treated as serving")
	}
}

// A worker that never answers on its socket is not serving anything, so the
// initial generation must stay fatal: binding in front of it would turn
// connection refused into 502s and hide a hard failure.
func TestInitialWorkerGenerationStillFailsWhenWorkerNeverAnswers(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER", "1")
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_HANG", "1")
	config := supervisorConfig{WorkerBin: os.Args[0], ReadyTimeout: 300 * time.Millisecond}

	generation, err := startWorkerGeneration(config, generationInitial)
	if err == nil {
		terminateWorker(generation, time.Second)
		t.Fatal("a worker that never answers must not be served in front of")
	}
	// The worker must still have been alive: this has to be the never-answered
	// decision, not the already-exited one.
	if strings.Contains(err.Error(), "worker exited before readiness") {
		t.Fatalf("worker died instead of hanging, so the test proved nothing: %v", err)
	}
}

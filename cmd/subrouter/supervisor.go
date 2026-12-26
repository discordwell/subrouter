package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/buildversion"
	settings "github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/front"
	"github.com/discordwell/subrouter/internal/storepath"
)

const inheritedListenerFDEnv = "SUBROUTER_LISTEN_FD"

type supervisorConfig struct {
	Addr            string
	ControlSocket   string
	WorkerBin       string
	WorkerConfig    string
	ReadyTimeout    time.Duration
	DrainTimeout    time.Duration
	WorkerStopGrace time.Duration
	// A WorkerProbeInterval of 0 turns the probe of the active worker off.
	WorkerProbeInterval time.Duration
	WorkerProbeTimeout  time.Duration
	WorkerProbeMisses   int
	// ClaudeSocketYieldExits is the number of active-worker exits within 10
	// minutes at which the supervisor lets go of the Claude socket. 0 turns
	// that off.
	ClaudeSocketYieldExits int
	WorkerArgs             []string
	// WorkerEnv is the environment of the workers, or nil for the
	// supervisor's own. A reload sets both (workerLaunch).
	WorkerEnv []string
	// incumbentReady reports whether the worker a replacement replaces is
	// ready; nil is yes. An unready replacement that answers is no worse than
	// an unready incumbent: a box whose Codex logins are all dead is never
	// ready, and could not be upgraded otherwise.
	incumbentReady func() bool
	// Reload makes this process ask the supervisor on ControlSocket for a new
	// worker, and supervise nothing itself.
	Reload bool
	// Check makes it read these flags and config.json, and supervise nothing:
	// whether this build could be the supervisor that has them.
	Check bool
}

type workerGeneration struct {
	id        string
	network   string
	address   string
	doors     map[string]string
	socketDir string
	command   *exec.Cmd
	identity  processExecutableIdentity
	done      chan struct{}

	mu  sync.Mutex
	err error
}

func (g *workerGeneration) setWaitError(err error) {
	g.mu.Lock()
	g.err = err
	g.mu.Unlock()
	if g.socketDir != "" {
		_ = os.RemoveAll(g.socketDir)
	}
	close(g.done)
}

func (g *workerGeneration) backend() front.Backend {
	return front.Backend{ID: g.id, Network: g.network, Address: g.address, Doors: g.doors}
}

func (g *workerGeneration) waitError() error {
	<-g.done
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

type supervisor struct {
	config       supervisorConfig
	publicAddr   string
	router       *front.Router
	fatal        chan error
	claudeSocket *claudeSocket

	upgradeMu   sync.Mutex
	lifecycleMu sync.RWMutex
	stopping    bool
	workersMu   sync.Mutex
	workers     map[string]*workerGeneration

	clock supervisorClock
	probe workerProbe
}

func supervise(args []string) error {
	config, err := parseSupervisorConfig(args)
	if err != nil {
		return err
	}
	if err := validateSupervisorConfig(config); err != nil {
		return err
	}
	if config.Reload {
		return reloadSupervisor(config, os.Stdout)
	}
	if config.Check {
		_, _, _, err := settings.Load(storepath.StateDir())
		return err
	}
	initial, err := startWorkerGeneration(config, generationInitial)
	if err != nil {
		return err
	}
	s, err := newSupervisor(config, initial)
	if err != nil {
		_ = initial.command.Process.Signal(syscall.SIGTERM)
		return err
	}
	go s.monitorWorker(initial)
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	return s.run(signals)
}

func newSupervisor(config supervisorConfig, initial *workerGeneration) (*supervisor, error) {
	router, err := front.NewRouter(initial.backend())
	if err != nil {
		return nil, err
	}
	launchArgs, _, err := resolveWorkerLaunch(config)
	if err != nil {
		// startWorkerGeneration has said so, and started the worker on these.
		launchArgs = config.WorkerArgs
	}
	s := &supervisor{
		config:       config,
		publicAddr:   publicAddrOf(launchArgs),
		router:       router,
		fatal:        make(chan error, 1),
		claudeSocket: newClaudeSocket("", os.Getenv),
		workers:      map[string]*workerGeneration{initial.id: initial},
	}
	if s.claudeSocket != nil {
		s.claudeSocket.clock = s.now
		s.claudeSocket.yieldExits = config.ClaudeSocketYieldExits
	}
	return s, nil
}

func parseSupervisorConfig(args []string) (supervisorConfig, error) {
	flags := flag.NewFlagSet("supervise", flag.ContinueOnError)
	config := supervisorConfig{}
	flags.StringVar(&config.Addr, "addr", "127.0.0.1:31415", "stable client listen address")
	flags.StringVar(&config.ControlSocket, "control-socket", "/var/run/subrouter-supervisor.sock", "permissioned supervisor control socket")
	flags.StringVar(&config.WorkerBin, "worker-bin", "", "replaceable subrouter worker binary")
	flags.StringVar(&config.WorkerConfig, "worker-config", "", "absolute JSON file with worker args and env, re-read for every worker generation")
	flags.Func("local-data-socket", "no longer read", func(string) error { return nil })
	flags.DurationVar(&config.ReadyTimeout, "ready-timeout", 30*time.Second, "maximum time for a new worker to become ready")
	flags.DurationVar(&config.DrainTimeout, "drain-timeout", 10*time.Minute, "interval for reporting retired worker connections that remain pinned")
	flags.DurationVar(&config.WorkerStopGrace, "worker-stop-grace", 2*time.Minute, "maximum time for a retired worker to exit after SIGTERM; it waits for a login that it renews (accounts.Exchange)")
	// The defaults are here and not in a plist, so a supervisor started from
	// a plist written before the probe existed still probes.
	flags.DurationVar(&config.WorkerProbeInterval, "worker-probe-interval", 15*time.Second, "how often the active worker's readiness route is asked whether the worker still answers; 0 turns the probe off")
	flags.DurationVar(&config.WorkerProbeTimeout, "worker-probe-timeout", 10*time.Second, "how long one probe of the active worker waits for an answer")
	flags.IntVar(&config.WorkerProbeMisses, "worker-probe-misses", 3, "unanswered probes in a row after which the active worker is replaced")
	flags.IntVar(&config.ClaudeSocketYieldExits, "claude-socket-yield-exits", 3, "exits of the active worker within 10 minutes at which the supervisor lets go of the Claude socket, so that a process standing by on its lock serves it; 0 turns this off")
	flags.BoolVar(&config.Reload, "reload", false, "ask the supervisor on --control-socket for a new worker with this command's serve flags and environment, and exit when that worker serves")
	flags.BoolVar(&config.Check, "check", false, "read these flags and config.json, start nothing, and exit")
	if err := flags.Parse(args); err != nil {
		return supervisorConfig{}, err
	}
	config.WorkerArgs = flags.Args()
	if len(config.WorkerArgs) > 0 && config.WorkerArgs[0] == "serve" {
		config.WorkerArgs = config.WorkerArgs[1:]
	}
	return config, nil
}

func validateSupervisorConfig(config supervisorConfig) error {
	if strings.TrimSpace(config.Addr) == "" {
		return errors.New("addr is required")
	}
	if !filepath.IsAbs(config.ControlSocket) {
		return fmt.Errorf("control-socket must be an absolute path, got %q", config.ControlSocket)
	}
	if strings.TrimSpace(config.WorkerBin) == "" {
		return errors.New("worker-bin is required")
	}
	if config.ReadyTimeout <= 0 {
		return errors.New("ready-timeout must be positive")
	}
	if config.DrainTimeout <= 0 {
		return errors.New("drain-timeout must be positive")
	}
	if config.WorkerStopGrace <= 0 {
		return errors.New("worker-stop-grace must be positive")
	}
	if config.WorkerConfig != "" && !filepath.IsAbs(config.WorkerConfig) {
		return fmt.Errorf("worker-config must be an absolute path, got %q", config.WorkerConfig)
	}
	if config.WorkerProbeInterval < 0 {
		return errors.New("worker-probe-interval must not be negative; 0 turns the probe off")
	}
	if config.WorkerProbeInterval > 0 && (config.WorkerProbeTimeout <= 0 || config.WorkerProbeMisses < 1) {
		return errors.New("worker-probe-timeout must be positive and worker-probe-misses at least 1")
	}
	if config.ClaudeSocketYieldExits < 0 {
		return errors.New("claude-socket-yield-exits must not be negative; 0 turns the yield for worker exits off")
	}
	return validateWorkerArgs(config.WorkerArgs)
}

func validateWorkerArgs(args []string) error {
	for i, arg := range args {
		if arg == "--addr" || strings.HasPrefix(arg, "--addr=") {
			return fmt.Errorf("worker argument %d sets --addr; the supervisor owns worker addresses", i+1)
		}
		// PATCHES section 29: every worker generation would bind the same path,
		// and the retiring one would unlink it under its successor.
		if arg == "--unix-socket" || strings.HasPrefix(arg, "--unix-socket=") {
			return fmt.Errorf("worker argument %d sets --unix-socket; supervised workers do not serve the Claude socket", i+1)
		}
	}
	return nil
}

// workerConfigFile holds the worker's flags and environment outside the
// LaunchDaemon plist. The supervisor re-reads it for every generation, so a
// flag or environment change is a hot upgrade behind the bound listener. A
// plist change needs a launchd bootout and bootstrap, which closes the public
// port for about a minute; that took the team router down on 2026-09-22.
type workerConfigFile struct {
	Args *[]string         `json:"args"`
	Env  map[string]string `json:"env"`
}

// supervisorOwnedWorkerEnv lists variables the supervisor sets itself. A
// config file that overrode them would break listener inheritance.
var supervisorOwnedWorkerEnv = map[string]bool{
	inheritedListenerFDEnv: true,
	publicListenerFDEnv:    true,
	drainListenerFDEnv:     true,
}

// systemdListenerEnv tells a process of the sockets systemd passed it. They
// are the supervisor's, and no worker's.
var systemdListenerEnv = map[string]bool{"LISTEN_PID": true, "LISTEN_FDS": true, "LISTEN_FDNAMES": true}

// resolveWorkerLaunch returns the args and extra env for the next worker. A
// missing or unset config file keeps the argv worker args.
func resolveWorkerLaunch(config supervisorConfig) ([]string, map[string]string, error) {
	if config.WorkerConfig == "" {
		return config.WorkerArgs, nil, nil
	}
	data, err := os.ReadFile(config.WorkerConfig)
	if errors.Is(err, os.ErrNotExist) {
		return config.WorkerArgs, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read worker config: %w", err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var file workerConfigFile
	if err := decoder.Decode(&file); err != nil {
		return nil, nil, fmt.Errorf("parse worker config %s: %w", config.WorkerConfig, err)
	}
	if file.Args == nil {
		return nil, nil, fmt.Errorf("worker config %s has no \"args\" list", config.WorkerConfig)
	}
	args := append([]string(nil), (*file.Args)...)
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	if err := validateWorkerArgs(args); err != nil {
		return nil, nil, fmt.Errorf("worker config %s: %w", config.WorkerConfig, err)
	}
	for key := range file.Env {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return nil, nil, fmt.Errorf("worker config %s: invalid env name %q", config.WorkerConfig, key)
		}
		if supervisorOwnedWorkerEnv[key] {
			return nil, nil, fmt.Errorf("worker config %s: env %s is owned by the supervisor", config.WorkerConfig, key)
		}
		if strings.ContainsRune(file.Env[key], 0) {
			return nil, nil, fmt.Errorf("worker config %s: env %s contains NUL", config.WorkerConfig, key)
		}
	}
	return args, file.Env, nil
}

// workerEnvironment overlays the config file env on the supervisor's env.
func workerEnvironment(base []string, overrides map[string]string) []string {
	env := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if _, replaced := overrides[key]; replaced || systemdListenerEnv[key] {
			continue
		}
		env = append(env, entry)
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+overrides[key])
	}
	return env
}

// generationRole says what is lost when a new worker never reports ready.
//
// A replacement generation costs nothing to refuse: the current worker keeps
// serving behind the bound listener, so a candidate that cannot become ready
// is simply discarded. The initial generation is the opposite. Refusing it
// means `supervise` returns before it binds the public port, launchd restarts
// the job, and clients get connection refused for as long as the worker stays
// unready. On 2026-09-04 that turned one provider's unusable credentials into
// a total outage of a proxy whose other providers were fine, twice.
//
// Readiness is a routing preference, not a serving capability: the worker's
// mux answers proxy traffic as soon as it listens, and the scheduler already
// falls back to stale scores with per-request 401/429 failover. So at cold
// start the supervisor serves with an unready worker and says so, loudly.
type generationRole uint8

const (
	generationInitial generationRole = iota
	generationReplacement
)

func startWorkerGeneration(config supervisorConfig, role generationRole) (*workerGeneration, error) {
	launchArgs, launchEnv, err := resolveWorkerLaunch(config)
	if err != nil {
		if role == generationReplacement {
			// The current worker keeps serving; the operator fixes the file.
			return nil, err
		}
		slog.Error("worker config is unusable; starting the initial worker with the argv worker args so the public port still binds",
			"worker_config", config.WorkerConfig, "error", err)
		launchArgs, launchEnv = config.WorkerArgs, nil
	}
	socketDir, err := os.MkdirTemp("", "subrouter-worker-")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socketDir, 0o700); err != nil {
		_ = os.RemoveAll(socketDir)
		return nil, err
	}
	discard := func(files []*os.File) {
		for _, file := range files {
			_ = file.Close()
		}
		_ = os.RemoveAll(socketDir)
	}
	address, file, err := openWorkerSocket(socketDir, "worker")
	if err != nil {
		_ = os.RemoveAll(socketDir)
		return nil, err
	}
	files := []*os.File{file}
	// An inherited file is descriptor 3 plus its place in ExtraFiles.
	environment := []string{inheritedListenerFDEnv + "=3"}
	doors := map[string]string{}
	for _, door := range workerDoors(launchArgs) {
		doorAddress, doorFile, err := openWorkerSocket(socketDir, door.name)
		if err != nil {
			discard(files)
			return nil, err
		}
		doors[door.name] = doorAddress
		environment = append(environment, fmt.Sprintf("%s=%d", door.fdEnv, 3+len(files)))
		files = append(files, doorFile)
	}
	workerArgs := append([]string{"serve", "--addr", address}, launchArgs...)
	command := exec.Command(config.WorkerBin, workerArgs...)
	command.ExtraFiles = files
	base := config.WorkerEnv
	if base == nil {
		base = os.Environ()
	}
	command.Env = append(workerEnvironment(base, launchEnv), environment...)
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		discard(files)
		return nil, err
	}
	identity, err := executableIdentityForProcess(command.Process.Pid)
	if err != nil {
		_ = command.Process.Kill()
		_, _ = command.Process.Wait()
		discard(files)
		return nil, fmt.Errorf("capture worker process identity: %w", err)
	}
	for _, file := range files {
		_ = file.Close()
	}

	generation := &workerGeneration{
		id:        fmt.Sprintf("%d-%d", time.Now().UTC().UnixNano(), command.Process.Pid),
		network:   "unix",
		address:   address,
		doors:     doors,
		socketDir: socketDir,
		command:   command,
		identity:  identity,
		done:      make(chan struct{}),
	}
	go func() { generation.setWaitError(command.Wait()) }()
	answered, err := waitForWorkerReady(generation, config.ReadyTimeout)
	if err != nil {
		// A worker that never answered is not serving anything, so binding in
		// front of it would only turn connection refused into 502s while
		// hiding a hard failure. Only an unready-but-answering worker is worth
		// serving with.
		refuse := role == generationReplacement && (config.incumbentReady == nil || config.incumbentReady())
		if refuse || workerAlreadyExited(generation) || !answered {
			terminateWorker(generation, time.Second)
			return nil, err
		}
		slog.Error("worker answers on its socket but does not report ready; serving with it, since nothing that serves is readier",
			"generation", generation.id, "pid", command.Process.Pid, "timeout", config.ReadyTimeout, "error", err)
		go reportDelayedWorkerReadiness(generation, config.ReadyTimeout)
		return generation, nil
	}
	slog.Info("subrouter worker ready", "generation", generation.id, "pid", command.Process.Pid, "addr", address)
	return generation, nil
}

// workerAlreadyExited reports whether the worker process is gone. A worker
// that died has nothing to serve, so an unready-but-serving generation is not
// an option and the error stays fatal.
func workerAlreadyExited(generation *workerGeneration) bool {
	select {
	case <-generation.done:
		return true
	default:
		return false
	}
}

// reportDelayedWorkerReadiness records when a worker that missed its readiness
// deadline catches up, so an operator reading the log can tell a slow start
// from a permanently unready one.
func reportDelayedWorkerReadiness(generation *workerGeneration, timeout time.Duration) {
	deadline := 10 * timeout
	if deadline < time.Minute {
		deadline = time.Minute
	}
	if _, err := waitForWorkerReady(generation, deadline); err != nil {
		if !workerAlreadyExited(generation) {
			slog.Error("worker is serving but still not ready", "generation", generation.id, "waited", deadline, "error", err)
		}
		return
	}
	slog.Info("worker reported ready after serving unready", "generation", generation.id)
}

func terminateWorker(worker *workerGeneration, gracePeriod time.Duration) {
	_ = worker.command.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(gracePeriod)
	defer timer.Stop()
	select {
	case <-worker.done:
		return
	case <-timer.C:
	}
	_ = worker.command.Process.Kill()
	<-worker.done
}

// waitForWorkerReady reports whether the worker ever answered the readiness
// endpoint at all, separately from whether it reported ready. A worker that
// answers 503 is listening and can serve proxy traffic; one that never answers
// is not serving anything, and the two deserve different decisions.
func waitForWorkerReady(generation *workerGeneration, timeout time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	transport := workerTransport(generation)
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: time.Second, Transport: transport}
	readyURL := "http://subrouter-worker/_subrouter/ready"
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	answered := false
	for {
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, readyURL, nil)
		response, err := client.Do(request)
		if err == nil {
			answered = true
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return true, nil
			}
			lastErr = fmt.Errorf("ready check returned status %d", response.StatusCode)
		} else {
			lastErr = err
		}
		select {
		case <-generation.done:
			return answered, fmt.Errorf("worker exited before readiness: %w", generation.waitError())
		case <-ctx.Done():
			if lastErr != nil {
				return answered, fmt.Errorf("worker readiness timed out after %s: last error: %w", timeout, lastErr)
			}
			return answered, fmt.Errorf("worker readiness timed out after %s", timeout)
		case <-ticker.C:
		}
	}
}

// workerTransport talks HTTP to one generation's private socket, directly
// rather than through the router, with the PROXY header the worker expects.
func workerTransport(generation *workerGeneration) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, generation.network, generation.address)
			if err != nil {
				return nil, err
			}
			if err := front.WriteProxyProtocolHeader(connection, nil, nil); err != nil {
				_ = connection.Close()
				return nil, err
			}
			return connection, nil
		},
	}
}

// readyStatus asks one generation's /_subrouter/ready on its private socket
// and returns the status it answered with. An error means it did not answer
// within timeout.
func readyStatus(worker *workerGeneration, timeout time.Duration) (int, error) {
	transport := workerTransport(worker)
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: timeout, Transport: transport}
	response, err := client.Get("http://subrouter-worker/_subrouter/ready")
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	return response.StatusCode, nil
}

func (s *supervisor) run(signals <-chan os.Signal) error {
	listener, err := openPrivateAddr(s.config.Addr)
	if err != nil {
		s.stopAllWorkers()
		return err
	}
	doors, err := openStableDoors(s.publicAddr)
	if err != nil {
		_ = listener.Close()
		s.stopAllWorkers()
		return err
	}
	defer doors.close()
	if err := prepareControlSocket(s.config.ControlSocket); err != nil {
		_ = listener.Close()
		s.stopAllWorkers()
		return err
	}
	controlListener, err := net.Listen("unix", s.config.ControlSocket)
	if err != nil {
		_ = listener.Close()
		s.stopAllWorkers()
		return err
	}
	if err := os.Chmod(s.config.ControlSocket, 0o600); err != nil {
		_ = listener.Close()
		_ = controlListener.Close()
		_ = os.Remove(s.config.ControlSocket)
		s.stopAllWorkers()
		return err
	}
	defer os.Remove(s.config.ControlSocket)
	controlServer := &http.Server{Handler: s.controlHandler(), ReadHeaderTimeout: 5 * time.Second}
	routerErrCh := make(chan error, 1)
	controlErrCh := make(chan error, 1)
	go func() { routerErrCh <- s.router.Serve(listener) }()
	s.claudeSocket.start(s.router.Serve, slog.Default())
	defer s.claudeSocket.close()
	doors.serve(s.router, func(err error) {
		select {
		case s.fatal <- err:
		default:
		}
	})
	go func() { controlErrCh <- controlServer.Serve(controlListener) }()
	probeCtx, stopProbe := context.WithCancel(context.Background())
	defer stopProbe()
	go s.runWorkerProbe(probeCtx)

	slog.Info("subrouter supervisor listening", "addr", s.config.Addr, "control_socket", s.config.ControlSocket, "worker", s.router.Active().ID)

	for {
		select {
		case err := <-s.fatal:
			_ = listener.Close()
			s.claudeSocket.close()
			doors.close()
			_ = controlServer.Close()
			s.beginShutdown()
			<-routerErrCh
			s.stopAllWorkers()
			return err
		case err := <-routerErrCh:
			if !errors.Is(err, net.ErrClosed) {
				_ = controlServer.Close()
				s.stopAllWorkers()
				return err
			}
		case err := <-controlErrCh:
			if !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
				_ = listener.Close()
				<-routerErrCh
				s.stopAllWorkers()
				return err
			}
		case sig := <-signals:
			if sig == syscall.SIGHUP {
				go func() {
					if err := s.upgrade(); err != nil {
						slog.Error("subrouter worker upgrade failed", "error", err)
					}
				}()
				continue
			}
			_ = listener.Close()
			s.claudeSocket.close()
			doors.close()
			_ = controlServer.Close()
			s.beginShutdown()
			// Join the accept loop before checking connection counts. Accept and
			// acquireActive are synchronous, so no connection can appear afterward.
			<-routerErrCh
			// SIGTERM and not the retire signal: nobody takes over here, so a
			// worker must not wait for the idle connections of clients.
			s.stopAllWorkers()
			drainCtx, cancel := context.WithTimeout(context.Background(), s.config.DrainTimeout)
			if err := s.router.WaitAllIdle(drainCtx); err != nil {
				slog.Warn("subrouter supervisor drain timed out", "timeout", s.config.DrainTimeout, "error", err)
			}
			cancel()
			// Waited for, because whatever runs this process kills what it
			// leaves behind, and a worker writes its last usage as it exits.
			s.terminateAllWorkers()
			return nil
		}
	}
}

func (s *supervisor) beginShutdown() {
	s.upgradeMu.Lock()
	s.lifecycleMu.Lock()
	s.stopping = true
	s.lifecycleMu.Unlock()
	s.upgradeMu.Unlock()
}

func (s *supervisor) accepting() bool {
	s.lifecycleMu.RLock()
	defer s.lifecycleMu.RUnlock()
	return !s.stopping
}

func prepareControlSocket(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("control-socket path exists and is not a socket: %s", path)
	}
	return os.Remove(path)
}

func (s *supervisor) upgrade() error { return s.upgradeWith(nil) }

// upgradeWith is upgrade with what the new worker, and every one after it,
// runs with; nil keeps what the last one had. A launch whose worker does not
// come up is forgotten.
func (s *supervisor) upgradeWith(launch *workerLaunch) error {
	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()
	previousArgs, previousEnv := s.config.WorkerArgs, s.config.WorkerEnv
	if launch != nil {
		s.config.WorkerArgs, s.config.WorkerEnv = launch.Args, launch.Env
		if address := publicAddrOf(launch.Args); address != s.publicAddr {
			slog.Warn("the public listener keeps its address until the supervisor restarts", "listening", s.publicAddr, "asked", address)
		}
	}
	err := s.upgradeLocked()
	if err != nil {
		s.config.WorkerArgs, s.config.WorkerEnv = previousArgs, previousEnv
	}
	return err
}

func (s *supervisor) upgradeLocked() error {
	if !s.accepting() {
		return errors.New("supervisor is shutting down")
	}
	config := s.config
	config.incumbentReady = s.activeWorkerReady
	next, err := startWorkerGeneration(config, generationReplacement)
	if err != nil {
		return err
	}
	s.workersMu.Lock()
	s.workers[next.id] = next
	s.workersMu.Unlock()
	go s.monitorWorker(next)
	previous := s.router.Active()
	if err := s.router.Switch(next.backend()); err != nil {
		_ = next.command.Process.Signal(syscall.SIGTERM)
		return err
	}
	slog.Info("subrouter worker switched", "from", previous.ID, "to", next.id)
	go s.reapWhenIdle(previous.ID)
	return nil
}

func (s *supervisor) activeWorkerReady() bool {
	id := s.router.Active().ID
	s.workersMu.Lock()
	active := s.workers[id]
	s.workersMu.Unlock()
	if active == nil || workerAlreadyExited(active) {
		return false
	}
	status, err := readyStatus(active, 2*time.Second)
	return err == nil && status == http.StatusOK
}

func (s *supervisor) monitorWorker(worker *workerGeneration) {
	err := worker.waitError()
	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()
	if !s.accepting() {
		return
	}
	if s.router.Active().ID != worker.id {
		return
	}
	slog.Error("active subrouter worker exited", "generation", worker.id, "pid", worker.command.Process.Pid, "error", err)
	// Before the replacement starts: a process standing by for the socket
	// serves it sooner than a new worker reports ready. PATCHES section 77.3.
	s.claudeSocket.workerFailed()
	if replaceErr := s.upgradeLocked(); replaceErr != nil {
		slog.Error("subrouter worker recovery failed", "generation", worker.id, "error", replaceErr)
		select {
		case s.fatal <- fmt.Errorf("active worker recovery failed: %w", replaceErr):
		default:
		}
	}
}

func (s *supervisor) reapWhenIdle(id string) {
	// Tell the retired worker to stop reusing connections before waiting on it.
	// A client holding a keep-alive connection pins an obsolete generation
	// indefinitely: a worker from four
	// hours and two upgrades ago was still serving 64 connections, which meant
	// deployed fixes never took effect for those clients. SIGUSR1 makes the
	// worker answer with "Connection: close", so each client finishes its
	// current request and reconnects onto the current generation. Nothing in
	// flight is interrupted.
	s.workersMu.Lock()
	retiring := s.workers[id]
	s.workersMu.Unlock()
	if retireSignal != nil && retiring != nil && retiring.command != nil && retiring.command.Process != nil {
		if err := retiring.command.Process.Signal(retireSignal); err != nil {
			slog.Warn("subrouter worker retire signal failed", "generation", id, "error", err)
		}
	}

	for {
		drainCtx, cancel := context.WithTimeout(context.Background(), s.config.DrainTimeout)
		err := s.router.ForgetWhenIdleContext(drainCtx, id)
		cancel()
		if err == nil {
			break
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			slog.Warn("subrouter retired backend could not be forgotten", "generation", id, "error", err)
			return
		}
		slog.Warn("subrouter retired worker still draining",
			"generation", id,
			"stale_after", s.config.DrainTimeout,
			"connections", backendConnectionCount(s.router.Status(), id))
	}
	s.workersMu.Lock()
	worker := s.workers[id]
	s.workersMu.Unlock()
	if worker != nil {
		slog.Info("subrouter worker drained", "generation", id, "pid", worker.command.Process.Pid)
		terminateWorker(worker, s.config.WorkerStopGrace)
		if err := worker.waitError(); err != nil {
			slog.Warn("subrouter worker exited after drain", "generation", id, "error", err)
		}
	}
	s.workersMu.Lock()
	delete(s.workers, id)
	s.workersMu.Unlock()
}

func backendConnectionCount(statuses []front.BackendStatus, id string) int {
	for _, status := range statuses {
		if status.ID == id {
			return status.Connections
		}
	}
	return 0
}

func (s *supervisor) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_subrouter/supervisor-status", func(w http.ResponseWriter, _ *http.Request) {
		status := map[string]any{
			"accepting":     s.accepting(),
			"active":        s.router.Active(),
			"backends":      s.router.Status(),
			"active_worker": s.activeWorkerProcessStatus(),
			"version":       buildversion.Version(),
			"worker_probe":  s.workerProbeStatus(),
		}
		if s.claudeSocket != nil {
			s.claudeSocket.describe(status)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	})
	mux.HandleFunc("POST /_subrouter/upgrade", func(w http.ResponseWriter, r *http.Request) {
		launch, err := s.workerLaunchFrom(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.upgradeWith(launch); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"active": s.router.Active()})
	})
	s.registerClaudeSocketHandlers(mux)
	return mux
}

type activeWorkerProcessStatus struct {
	ID                 string `json:"id"`
	PID                int    `json:"pid"`
	ProcessStart       string `json:"process_start_identity"`
	IdentityKind       string `json:"identity_kind"`
	ExecutableIdentity string `json:"executable_identity"`
}

func (s *supervisor) activeWorkerProcessStatus() activeWorkerProcessStatus {
	active := s.router.Active()
	s.workersMu.Lock()
	worker := s.workers[active.ID]
	s.workersMu.Unlock()
	if worker == nil || worker.command == nil || worker.command.Process == nil {
		return activeWorkerProcessStatus{ID: active.ID}
	}
	identity, err := executableIdentityForProcess(worker.command.Process.Pid)
	if err != nil || identity != worker.identity {
		return activeWorkerProcessStatus{ID: active.ID, PID: worker.command.Process.Pid}
	}
	return activeWorkerProcessStatus{
		ID:                 active.ID,
		PID:                worker.command.Process.Pid,
		ProcessStart:       identity.StartIdentity,
		IdentityKind:       identity.Kind,
		ExecutableIdentity: identity.Value,
	}
}

func (s *supervisor) terminateAllWorkers() {
	s.workersMu.Lock()
	workers := make([]*workerGeneration, 0, len(s.workers))
	for _, worker := range s.workers {
		workers = append(workers, worker)
	}
	s.workersMu.Unlock()
	var stopped sync.WaitGroup
	for _, worker := range workers {
		stopped.Go(func() { terminateWorker(worker, s.config.WorkerStopGrace) })
	}
	stopped.Wait()
}

func (s *supervisor) stopAllWorkers() {
	s.workersMu.Lock()
	workers := make([]*workerGeneration, 0, len(s.workers))
	for _, worker := range s.workers {
		workers = append(workers, worker)
	}
	s.workersMu.Unlock()
	for _, worker := range workers {
		_ = worker.command.Process.Signal(syscall.SIGTERM)
	}
}

func inheritedListenerFromEnv() (net.Listener, error) {
	return inheritedListenerNamed(inheritedListenerFDEnv)
}

// inheritedListenerNamed is the listener the supervisor passed under a
// variable, or nil when it passed none.
func inheritedListenerNamed(variable string) (net.Listener, error) {
	raw := strings.TrimSpace(os.Getenv(variable))
	if raw == "" {
		return nil, nil
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("invalid %s %q", variable, raw)
	}
	_ = os.Unsetenv(variable)
	file := os.NewFile(uintptr(fd), "subrouter-supervisor-listener")
	if file == nil {
		return nil, fmt.Errorf("listener fd %d is unavailable", fd)
	}
	listener, err := net.FileListener(file)
	closeErr := file.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		_ = listener.Close()
		return nil, closeErr
	}
	if os.Getenv(handedSocketsEnv) != "" { // this is the supervisor's own line then
		return listener, nil
	}
	return front.NewProxyProtocolListener(listener), nil
}

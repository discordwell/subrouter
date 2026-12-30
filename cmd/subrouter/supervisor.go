//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/buildversion"
	settings "github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/storepath"
)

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
	// answers hears that the new worker answers on its line; nil is nobody.
	answers func()
	// Reload makes this process ask the supervisor on ControlSocket for a new
	// worker, and supervise nothing itself.
	Reload bool
	// Check makes it read these flags and config.json, and supervise nothing:
	// whether this build could be the supervisor that has them.
	Check bool
	// flags are its own, for a build that could be the next one.
	flags []string
	// file is what it was started from, for a worker that asks who started it (supervisorOf).
	file string
}

type workerGeneration struct {
	id        string
	address   string // its own line, a private socket in socketDir
	socketDir string
	command   *exec.Cmd
	identity  processExecutableIdentity
	file      string // what it was started from (fileID), whatever that is called now
	done      chan struct{}
	turnsAway bool // it serves nobody, so it leaves once the next one answers
	letGo     bool // it was told to leave, and no other serves yet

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

func (g *workerGeneration) waitError() error {
	<-g.done
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

type supervisor struct {
	config       supervisorConfig
	claudeSocket *claudeSocket
	fatal        chan error
	control      *http.Server

	running context.Context // over at the first word to stop, before any lock is asked for
	stop    context.CancelFunc

	// upgradeMu is held by whatever changes the worker, and guards what follows.
	upgradeMu sync.Mutex
	sockets   []heldSocket // what every worker accepts on
	unopened  []string     // what config.json names and this machine doesn't have, in words
	owed      bool         // the worker that serves lacks one of the sockets
	since     time.Time    // when the worker that serves began
	known     builds
	trial     *onTrial // the build that came last
	instead   string   // why the build that should serve does not, while another one does
	young     int      // workers in a row that ended within steadyAfter
	told      atomic.Pointer[told]

	// The change of this process's own build (supervisor_renew.go). upgradeMu guards these three.
	startedFrom string // the file of this build (fileID)
	stays       string // why it did not go on in the one that serves
	staysOutOf  string // that one
	change      chan handover
	changed     chan error

	workersMu sync.Mutex
	active    *workerGeneration            // the one that was told to serve
	workers   map[string]*workerGeneration // it, and those that leave

	clock supervisorClock
	probe workerProbe
}

func supervise(args []string) error {
	given, err := takeOver()
	if err != nil {
		return err
	}
	if given == nil {
		startAsWanted(args)
	}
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
		if given != nil {
			fmt.Println(tookOver(len(given.Sockets)))
		}
		_, _, _, err := settings.Load(storepath.StateDir())
		return err
	}
	if given == nil { // the addresses are read from the file here, and not first by the worker
		words, env := slices.Clone(args), environment()
		if more, workers, err := resolveWorkerLaunch(config); err == nil && config.WorkerConfig != "" { // else the first worker's start says it
			words = append(words, more...)
			maps.Copy(env, workers)
		}
		flags := flagsIn(words)
		oldPlaces{flags: flags, env: env, stateDir: storepath.StateDir(), cloudConfig: flags["cloud-config"]}.beginSaying()
	}
	// Asked for before the first address is open, as in a worker (askForSignals).
	signals := make(chan os.Signal, 2)
	hear(signals)
	defer signal.Stop(signals)
	s, err := newSupervisor(config, given)
	if err != nil {
		return err
	}
	return s.run(signals)
}

// hear has the signals that a supervisor knows go to its loop.
func hear(signals chan<- os.Signal) {
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

// newSupervisor opens the addresses, or takes what the build before left it in this process.
func newSupervisor(config supervisorConfig, given *handover) (*supervisor, error) {
	named, _, _, err := settings.Load(storepath.StateDir())
	if err != nil && given == nil {
		return nil, err
	}
	if given != nil { // the socket that it holds, whatever the file names by now
		for _, one := range given.Sockets {
			if one.Name == handedClaude {
				named.ClaudeSocket = claudeSocketOf(one.Address)
			}
		}
	}
	self, _ := os.Executable()
	s := &supervisor{
		config:       config,
		known:        readBuilds(),
		startedFrom:  fileID(self),
		fatal:        make(chan error, 1),
		change:       make(chan handover),
		changed:      make(chan error),
		claudeSocket: newClaudeSocket(named.ClaudeSocket, os.Getenv),
		workers:      map[string]*workerGeneration{},
	}
	s.running, s.stop = context.WithCancel(context.Background())
	if s.claudeSocket != nil {
		s.claudeSocket.clock = s.now
		s.claudeSocket.yieldExits = config.ClaudeSocketYieldExits
		s.claudeSocket.open = func(path string) (leasedListener, error) { return leaseClaudeSocket(path, ownClaudeSocket(path), nil) }
	}
	if given != nil {
		s.adopt(given)
		return s, nil
	}
	if s.sockets, _, s.unopened, err = openAddresses(nil); err != nil {
		return nil, err
	}
	// Without the private address there may be another supervisor here, and the public one would be shared with it.
	if !slices.ContainsFunc(s.sockets, func(held heldSocket) bool { return held.name == handedPrivate }) {
		return nil, errors.New(strings.Join(s.unopened, "; "))
	}
	if s.claudeSocket != nil {
		if held, err := openClaudeSocket(s.claudeSocket.path); err == nil { // else the keeper says why, and TCP is served
			s.sockets = append(s.sockets, held)
		}
	}
	return s, nil
}

func (s *supervisor) activeWorker() *workerGeneration {
	s.workersMu.Lock()
	defer s.workersMu.Unlock()
	return s.active
}

// take makes a worker the one that serves, and returns the one before it.
func (s *supervisor) take(next *workerGeneration) (before *workerGeneration) {
	s.workersMu.Lock()
	before, s.active, s.workers[next.id] = s.active, next, next
	s.workersMu.Unlock()
	s.since = s.now()
	go s.monitorWorker(next)
	return before
}

func (s *supervisor) forget(worker *workerGeneration) {
	s.workersMu.Lock()
	defer s.workersMu.Unlock()
	delete(s.workers, worker.id)
}

func parseSupervisorConfig(args []string) (supervisorConfig, error) {
	flags := flag.NewFlagSet("supervise", flag.ContinueOnError)
	config := supervisorConfig{}
	flags.StringVar(&config.Addr, "addr", "127.0.0.1:31415", "no longer read: config.json names the addresses")
	flags.StringVar(&config.ControlSocket, "control-socket", "/var/run/subrouter-supervisor.sock", "permissioned supervisor control socket")
	flags.StringVar(&config.WorkerBin, "worker-bin", "", "replaceable subrouter worker binary")
	flags.StringVar(&config.WorkerConfig, "worker-config", "", "absolute JSON file with worker args and env, re-read for every worker generation")
	for _, name := range []string{"local-data-socket", "release-state", "upgrade-inhibit-file"} { // upstream's; the log says what became of each
		flags.String(name, "", "no longer read")
	}
	// What these ask for changes what comes in at the address, so a supervisor that went on without would serve nobody.
	flags.BoolFunc("expect-proxy-protocol", "gone", func(string) error {
		return errors.New("subrouter front is gone, and nothing else writes that line before a connection. Take the word out, and have the supervisor listen where the front did")
	})
	for _, name := range []string{"takeover-listener-pid", "takeover-listener-fd"} {
		flags.Func(name, "gone", func(string) error {
			return errors.New("no address is taken out of a running process any more. Stop that one, and start this without the word")
		})
	}
	flags.DurationVar(&config.ReadyTimeout, "ready-timeout", 30*time.Second, "maximum time for a new worker to become ready")
	flags.DurationVar(&config.DrainTimeout, "drain-timeout", 10*time.Minute, "how long the workers may finish their answers when the supervisor stops")
	flags.DurationVar(&config.WorkerStopGrace, "worker-stop-grace", 2*time.Minute, "how long they may take beyond that; a worker waits for a login that it renews (accounts.Exchange)")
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
	if config.flags = args[:len(args)-flags.NArg()]; len(config.flags) > 0 && config.flags[len(config.flags)-1] == "--" {
		config.flags = config.flags[:len(config.flags)-1]
	}
	if len(config.WorkerArgs) > 0 && config.WorkerArgs[0] == "serve" {
		config.WorkerArgs = config.WorkerArgs[1:]
	}
	return config, nil
}

// arguments are those of this process, with the worker's as they are by now.
func (c supervisorConfig) arguments() []string {
	return slices.Concat(c.flags, []string{"--"}, c.WorkerArgs)
}

// environment is what the workers get, but for what the supervisor adds.
func (c supervisorConfig) environment() []string {
	if c.WorkerEnv != nil {
		return c.WorkerEnv
	}
	return os.Environ()
}

func validateSupervisorConfig(config supervisorConfig) error {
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
	handedSocketsEnv:       true,
	supervisorSocketEnv:    true,
	supervisorPIDEnv:       true,
	publicListenerFDEnv:    true, // these two are of the supervisors before this one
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

// startWorkerGeneration returns the worker with the error where that still runs, and the caller has to end it.
func startWorkerGeneration(ctx context.Context, config supervisorConfig, role generationRole, sockets []heldSocket) (*workerGeneration, error) {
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
	if err != nil { // a full disk is no reason for a machine to have no worker
		inMemory, none := os.MkdirTemp("/dev/shm", "subrouter-worker-")
		if none != nil {
			return nil, err
		}
		socketDir = inMemory
	}
	if err := os.Chmod(socketDir, 0o700); err != nil {
		_ = os.RemoveAll(socketDir)
		return nil, err
	}
	address, line, err := openWorkerSocket(socketDir, "worker")
	if err != nil {
		_ = os.RemoveAll(socketDir)
		return nil, err
	}
	defer line.Close()
	// An inherited file is descriptor 3 plus its place in ExtraFiles.
	files, names := []*os.File{line}, []string{}
	for _, held := range sockets {
		files, names = append(files, held.file), append(names, held.name)
	}
	environment := []string{inheritedListenerFDEnv + "=3", handedSocketsEnv + "=" + strings.Join(names, ","),
		supervisorSocketEnv + "=" + config.ControlSocket, supervisorPIDEnv + "=" + strconv.Itoa(os.Getpid())}
	workerArgs := append([]string{"serve", "--addr", address}, launchArgs...)
	command := exec.Command(config.WorkerBin, workerArgs...)
	command.ExtraFiles = files
	command.Env = append(workerEnvironment(config.environment(), launchEnv), environment...)
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	file := fileID(config.WorkerBin)
	if err := command.Start(); err != nil {
		_ = os.RemoveAll(socketDir)
		return nil, err
	}
	identity, err := executableIdentityForProcess(command.Process.Pid)
	if err != nil {
		_ = command.Process.Kill()
		ended, _ := command.Process.Wait()
		_ = os.RemoveAll(socketDir)
		if ended != nil && ended.Exited() { // by itself, before anybody could look at it
			return nil, fmt.Errorf("worker exited before readiness: %s", ended)
		}
		return nil, fmt.Errorf("capture worker process identity: %w", err)
	}

	generation := &workerGeneration{
		id:        fmt.Sprintf("%d-%d", time.Now().UTC().UnixNano(), command.Process.Pid),
		address:   address,
		socketDir: socketDir,
		command:   command,
		identity:  identity,
		file:      file,
		done:      make(chan struct{}),
	}
	go func() { generation.setWaitError(command.Wait()) }()
	unready := config.ReadyTimeout
	if role == generationInitial { // nobody serves meanwhile, and it is taken in any case
		unready = min(unready, firstUnready)
	}
	answered, err := waitForWorkerReady(ctx, generation, config.ReadyTimeout, unready, config.answers)
	if err != nil {
		// A worker that never answered is not serving anything, so binding in
		// front of it would only turn connection refused into 502s while
		// hiding a hard failure. Only an unready-but-answering worker is worth
		// serving with.
		refuse := ctx.Err() != nil || role == generationReplacement && (config.incumbentReady == nil || config.incumbentReady())
		if role == generationReplacement && refuse && answered && !workerAlreadyExited(generation) {
			return generation, err // it works, and may be renewing a login, so whoever asked for it lets it end that
		}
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

// firstUnready is how long a first worker that answers may go on to be not ready. sr setup waits 15 seconds for the whole.
const firstUnready = 5 * time.Second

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
	if _, err := waitForWorkerReady(context.Background(), generation, deadline, deadline, nil); err != nil {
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
// is not serving anything, and the two deserve different decisions. The wait
// ends after timeout, or when the worker has answered for as long as unready
// and still is not ready. answers hears of its first answer.
func waitForWorkerReady(running context.Context, generation *workerGeneration, timeout, unready time.Duration, answers func()) (bool, error) {
	ctx, cancel := context.WithTimeout(running, timeout)
	defer cancel()
	transport := workerTransport(generation)
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: time.Second, Transport: transport}
	readyURL := "http://subrouter-worker/_subrouter/ready"
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	var since time.Time
	answered := false
	for {
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, readyURL, nil)
		response, err := client.Do(request)
		if err == nil {
			if !answered {
				if answered, since = true, time.Now(); answers != nil {
					answers()
				}
			}
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return true, nil
			}
			if lastErr = fmt.Errorf("ready check returned status %d", response.StatusCode); time.Since(since) > unready {
				return true, lastErr
			}
		} else {
			lastErr = err
		}
		select {
		case <-generation.done:
			return answered, fmt.Errorf("worker exited before readiness: %w", generation.waitError())
		case <-ctx.Done():
			if running.Err() != nil {
				return answered, errStopping
			}
			if lastErr != nil {
				return answered, fmt.Errorf("worker readiness timed out after %s: last error: %w", timeout, lastErr)
			}
			return answered, fmt.Errorf("worker readiness timed out after %s", timeout)
		case <-ticker.C:
		}
	}
}

// workerTransport talks HTTP to one generation on its own line.
func workerTransport(generation *workerGeneration) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", generation.address)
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

var errStopping = errors.New("supervisor is shutting down")

func (s *supervisor) run(signals chan os.Signal) error {
	s.upgradeMu.Lock()
	go func() {
		defer s.unlock()
		if err := s.begin(); err != nil {
			s.fail(err)
			s.stop()
		}
	}()
	for {
		var ended error
		select {
		case ended = <-s.fatal:
		case given := <-s.change:
			s.changed <- s.goOnInNewBuild(given, signals)
			continue
		case sig := <-signals:
			if sig == syscall.SIGHUP {
				go func() {
					if err := s.upgradeWith(nil); err != nil {
						slog.Error("subrouter worker upgrade failed", "error", err)
					}
				}()
				continue
			}
		}
		s.stop()
		s.upgradeMu.Lock() // whoever has it sees the stop and lets go
		// The sockets close first, here and in each worker, so nobody is let in and never answered. The workers are waited for,
		// because whatever runs this process kills what it leaves behind, and a worker writes its last usage as it exits.
		s.claudeSocket.close()
		for _, held := range s.sockets {
			held.close()
		}
		if s.control != nil {
			_ = s.control.Close()
			_ = os.Remove(s.config.ControlSocket)
		}
		if ended == nil {
			s.known.Starts = nil
			s.known.write()
		}
		s.unlock()
		s.terminateAllWorkers()
		return ended
	}
}

// begin starts the first worker. Only when that serves does the supervisor take commands, which is how a deploy knows that the
// service is up, and give the Claude socket its path, which a process standing by has until then. Where no build that is kept here
// starts it ends, and the service manager starts it again.
func (s *supervisor) begin() error {
	if s.activeWorker() == nil { // else the build before left its own
		wanted := s.wanted()
		first, err := s.startFirst(wanted)
		if err != nil && s.accepting() {
			for _, other := range s.others(wanted) {
				var none error
				if first, none = s.startFirst(other); none == nil {
					break
				}
			}
		}
		if !s.accepting() {
			return nil
		} else if first == nil {
			return err
		}
		s.take(first)
		s.tryAgain()
		if err != nil {
			s.missing(wanted, err)
			s.bringLater(first, firstRest)
		}
	}
	s.known.Control = s.config.ControlSocket
	s.known.write()
	if err := prepareControlSocket(s.config.ControlSocket); err != nil {
		return err
	}
	control, err := net.Listen("unix", s.config.ControlSocket)
	if err != nil {
		return err
	}
	// Before anybody can ask what became of it, as a process standing by does.
	s.claudeSocket.start(func(name net.Listener) error { _, err := name.Accept(); return err }, slog.Default())
	s.tell()
	s.control = &http.Server{Handler: s.controlHandler(), ReadHeaderTimeout: 5 * time.Second}
	if err := os.Chmod(s.config.ControlSocket, 0o600); err != nil {
		return errors.Join(err, control.Close())
	}
	go func() {
		if err := s.control.Serve(control); !errors.Is(err, http.ErrServerClosed) {
			s.fail(fmt.Errorf("control socket: %w", err))
		}
	}()
	go s.runWorkerProbe(s.running)
	slog.Info("subrouter supervisor holds its sockets", "sockets", len(s.sockets), "control_socket", s.config.ControlSocket, "worker", s.activeWorker().id)
	return nil
}

func (s *supervisor) startFirst(program string) (*workerGeneration, error) {
	config := s.config
	config.WorkerBin = program
	first, err := startWorkerGeneration(s.running, config, generationInitial, s.sockets)
	if err != nil {
		return nil, err
	}
	if err := s.serveWith(first); err != nil {
		terminateWorker(first, time.Second)
		return nil, err
	}
	return first, nil
}

func (s *supervisor) fail(err error) {
	select {
	case s.fatal <- err:
	default:
	}
}

func (s *supervisor) accepting() bool { return s.running.Err() == nil }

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

// upgradeWith puts a new worker in the place of the one that serves. launch is what it runs with; nil keeps what the last one had.
// Its arguments and environment are those of every worker after it too, unless it does not come up. A build that is named is for
// this one worker, and gets the program's name from whoever asked. One on trial stays when somebody applies a setting meanwhile.
func (s *supervisor) upgradeWith(launch *workerLaunch) error {
	s.upgradeMu.Lock()
	defer s.unlock()
	if !s.accepting() {
		return errStopping
	}
	previousArgs, previousEnv := s.config.WorkerArgs, s.config.WorkerEnv
	start := s.wanted()
	switch {
	case launch != nil && launch.Start != "":
		start = launch.Start
		if said, err := s.check(start, nil); strings.Contains(said, "not defined: -check") {
			return errors.New("it is from before a build could take over while another one serves. " + backByHand())
		} else if err != nil {
			return fmt.Errorf("it could not be the supervisor of this machine: %w: %s", err, said)
		}
	case launch != nil && !launch.Back:
		s.config.WorkerArgs, s.config.WorkerEnv = launch.Args, launch.Env
	}
	before := s.activeWorker()
	named := launch != nil && launch.Start != ""
	if path := before.command.Path; !named && (launch == nil || !launch.Back) && s.trying() && fileID(path) == before.file {
		start = path // it has the program's name only once sr update has seen it serve
	}
	said, _ := s.pageOf(before, 2*time.Second)
	s.measure(before, said)
	if err := s.changeWorker(start, true); err != nil {
		s.config.WorkerArgs, s.config.WorkerEnv = previousArgs, previousEnv
		return err
	}
	if s.young = 0; named || s.activeWorker().file != before.file { // what the build before did is no fault of this one
		s.known.Exits, s.known.Starts = nil, nil
	}
	if named {
		if s.known.TakenBack = (refusedBuild{}); s.known.Refused.File == s.activeWorker().file { // a person wants it all the same
			s.known.Refused = refusedBuild{}
		}
		s.try(said)
	}
	s.known.write()
	return nil
}

// checkLimit is how long a build has to say whether it could be the supervisor.
const checkLimit = 20 * time.Second

// check asks a build whether it could be this supervisor: with these flags, this user and this environment, and with copies of the
// sockets if it is to take them over now.
func (s *supervisor) check(program string, files []*os.File, environment ...string) (said string, err error) {
	ctx, cancel := context.WithTimeout(s.running, checkLimit)
	defer cancel()
	command := exec.CommandContext(ctx, program, append([]string{"supervise", "--check"}, s.config.arguments()...)...)
	command.Env, command.ExtraFiles = append(workerEnvironment(s.config.environment(), nil), environment...), files
	command.WaitDelay = time.Second
	out, err := command.CombinedOutput()
	return string(bytes.TrimSpace(out)), err
}

// backByHand is how a person goes back to a release that sr update cannot start.
func backByHand() string {
	starts := "sr daemon restart"
	if runtime.GOOS == "darwin" && runtime.GOARCH == "amd64" { // release 0.2.0 serves there only without a supervisor (executableIdentityForProcess)
		starts = "subrouter install-daemon"
	}
	if service, err := thisService(); err == nil && asServer(service) != nil { // its supervisor opens no other address than its own unit says
		starts = "sudo subrouter install-systemd"
	}
	return "To go back to it: install.sh with SUBROUTER_VERSION=<its version>, which puts it in the place of this one, and then " + starts
}

// changeWorker puts a worker of the build at start in the place of the one that serves. asked is somebody who waits for the answer. An
// address that can't be opened refuses the whole then, since he can correct config.json, and so does a build that has lost accounts.
// Where a worker ended by itself anything is better than nobody.
func (s *supervisor) changeWorker(start string, asked bool) error {
	if !s.accepting() {
		return errStopping
	}
	config := s.config
	config.WorkerBin, config.incumbentReady = start, s.activeWorkerReady
	sockets, dropped, unopened, err := openAddresses(s.sockets)
	if err != nil { // config.json is no good and has no good copy, so no worker would start either
		return err
	}
	if s.unopened = unopened; len(unopened) > 0 {
		if asked {
			s.closeNew(sockets)
			return errors.New(strings.Join(unopened, "; "))
		}
		slog.Error("an address of config.json can't be opened, and what was open stays open", "do", "correct it, or let the machine have it", "error", strings.Join(unopened, "; "))
	}
	role := generationReplacement
	if before := s.activeWorker(); !asked && (before.turnsAway || before.gone()) {
		role = generationInitial
		config.answers = func() {
			if before.turnsAway && !before.gone() {
				_ = before.command.Process.Signal(retireSignal)
				before.letGo = true
			}
		}
	}
	next, err := startWorkerGeneration(s.running, config, role, sockets)
	if next == nil {
		s.closeNew(sockets)
		return err
	}
	if err == nil && asked {
		err = s.look(next)
	}
	if err == nil {
		err = s.serveWith(next)
	}
	if err != nil {
		s.closeNew(sockets)
		s.workersMu.Lock()
		s.workers[next.id] = next
		s.workersMu.Unlock()
		go func() { // not waited for: it may be renewing a login
			terminateWorker(next, s.config.WorkerStopGrace)
			s.forget(next)
		}()
		return err
	}
	s.sockets, s.owed, s.instead = sockets, false, ""
	before := s.take(next)
	if !asked {
		s.tryAgain()
	}
	_ = before.command.Process.Signal(retireSignal)
	slog.Info("subrouter worker switched", "from", before.id, "to", next.id)
	go s.sayGoodbye(before)
	for _, held := range dropped {
		held.close()
	}
	return nil
}

func (s *supervisor) activeWorkerReady() bool {
	active := s.activeWorker()
	if workerAlreadyExited(active) {
		return false
	}
	status, err := readyStatus(active, 2*time.Second)
	return err == nil && status == http.StatusOK
}

// gone is whether nobody accepts for it any more.
func (g *workerGeneration) gone() bool { return g.letGo || workerAlreadyExited(g) }

// How long the supervisor waits before it tries again to have the wanted build serve: firstRest, then twice as long each time, up to
// longestRest where nobody serves meanwhile, and up to an hour where another build does. A worker that served for steadyAfter did come
// up, and the next one is not kept waiting. Variables for tests.
var firstRest, longestRest, steadyAfter = time.Second, 30 * time.Second, 10 * time.Second

func (s *supervisor) monitorWorker(worker *workerGeneration) {
	err := worker.waitError()
	s.upgradeMu.Lock()
	defer s.unlock()
	if !s.accepting() || s.activeWorker() != worker || worker.letGo { // whoever told it to leave brings the next one
		return
	}
	slog.Error("active subrouter worker exited", "generation", worker.id, "pid", worker.command.Process.Pid, "error", err)
	ended := "it ended with no error"
	if err != nil {
		ended = err.Error()
	}
	if s.young++; s.now().Sub(s.since) > steadyAfter {
		s.young = 0
	}
	if program := s.afterFailure("its worker ended: " + ended); s.young < 4 {
		s.bring(program, firstRest)
	} else {
		s.instead = "each worker ends within seconds, the last because " + ended
		s.bringLater(worker, firstRest) // it did come up, so no longer than that is nobody there
	}
}

// wanted is the build that should serve (builds.wanted). Where that was refused and none from before has a name here, it is another
// one that starts, if there is one.
func (s *supervisor) wanted() string {
	program := s.known.wanted(s.config.WorkerBin)
	if file := fileID(program); file != "" && file == s.known.Refused.File {
		if others := s.others(program); len(others) > 0 && !s.known.refused(fileID(others[0])) {
			return others[0]
		}
	}
	return program
}

// others are the builds here that can serve where first does not, the best first: the program, the one before, the one that this
// process runs, whose file may be gone, and what an update left halfway. One that was refused comes last, and is better than none.
func (s *supervisor) others(first string) (paths []string) {
	program, own := s.config.WorkerBin, "/proc/self/exe" // on Linux
	if s.activeWorker() == nil {
		own = "" // the service manager has just started it from one of the others
	}
	seen, refused := []string{"", fileID(first)}, []string(nil)
	for _, path := range []string{program, previousOf(program), provenOf(program), own, program + ".new", program + ".back"} {
		file := fileID(path)
		switch {
		case slices.Contains(seen, file):
			continue
		case s.known.refused(file):
			refused = append(refused, path)
		default:
			paths = append(paths, path)
		}
		seen = append(seen, file)
	}
	return append(paths, refused...)
}

// bring has a build serve, the one that is wanted. Where it does not start and nobody is served, the next best serves in its place, and
// after a rest the wanted one is tried again, until it serves or somebody brings another build. So the supervisor never ends for want
// of a worker. upgradeMu is held.
func (s *supervisor) bring(program string, rest time.Duration) {
	before := s.activeWorker()
	if fileID(program) == before.file && !before.gone() && !before.turnsAway {
		s.instead = "" // it was given the program's name meanwhile
		return
	}
	err := s.changeWorker(program, false)
	if err == nil || !s.accepting() {
		return
	}
	others := s.others(program)
	if s.instead != "" && before.turnsAway && !before.gone() { // for the second time
		if _, silent := readyStatus(before, 2*time.Second); silent != nil { // it may hold a lock that each other one waits for
			before.letGo = true
			_ = before.command.Process.Kill()
			others = append([]string{program}, others...)
		}
	}
	for _, other := range others {
		if now := s.activeWorker(); !now.gone() && (!now.turnsAway || s.known.refused(fileID(other))) {
			break // that one is better than any that is left
		}
		if none := s.changeWorker(other, false); none != nil {
			slog.Error("another build does not start either", "do", "nothing, or see the next line", "file", other, "error", none)
		}
	}
	s.missing(program, err)
	s.bringLater(s.activeWorker(), rest)
}

// missing says that the build which should serve does not start.
func (s *supervisor) missing(program string, why error) {
	s.instead = fmt.Sprintf("%s does not start (%v)", filepath.Base(program), why)
	if s.activeWorker().gone() {
		slog.Error("no build that is kept here starts, so nobody serves; they are tried again and again", "do", "put a build that runs in the place of "+s.config.WorkerBin, "file", program, "error", why)
		return
	}
	slog.Error("the build that should serve does not start, and another one serves in its place; it is tried again", "do", "sr update <a build that runs>", "file", program, "error", why)
}

// bringLater tries again after a rest, unless somebody has changed the worker by then.
func (s *supervisor) bringLater(serves *workerGeneration, rest time.Duration) {
	if serves.gone() {
		rest = min(rest, longestRest)
	}
	go func() {
		select {
		case <-s.running.Done():
			return
		case <-time.After(rest):
		}
		s.upgradeMu.Lock()
		defer s.unlock()
		if s.accepting() && s.activeWorker() == serves {
			s.bring(s.wanted(), min(2*rest, time.Hour))
		}
	}()
}

// afterFailure is what to start in the place of a worker that exited or fell silent, and how says which. A build on trial makes way
// for the one before at once, and later, at the third time in ten minutes, a program that never held. If the one before ends as often,
// the program is back, unless it turned its clients away. Else a process standing by for the Claude socket has it then, since it serves
// sooner than a new worker reports ready. PATCHES section 77.3.
func (s *supervisor) afterFailure(how string) string {
	program := s.config.WorkerBin
	if s.trying() {
		if before := s.refuse(fmt.Errorf("after %s %s", time.Since(s.trial.began).Round(time.Second), how)); before != "" {
			return before
		}
	}
	before := s.wanted()
	s.known.Exits = lately(s.known.Exits, s.now())
	if len(s.known.Exits) > 2 && s.known.wanted(program) != program && !s.known.Refused.TurnsAway {
		slog.Error("the build before ends as well, three times in ten minutes, so the one that was refused serves again", "do", "sr update <a build that serves>", "refused", s.known.Refused.Version, "why", s.known.Refused.Why)
		s.known.Refused, s.known.Exits = refusedBuild{}, nil
	}
	s.known.write()
	s.known.failing(program, s.known.Exits, "its worker ended three times in ten minutes")
	wanted := s.wanted()
	if wanted == before {
		s.claudeSocket.workerFailed()
	}
	return wanted
}

func (s *supervisor) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_subrouter/supervisor-status", func(w http.ResponseWriter, _ *http.Request) {
		status := map[string]any{
			"accepting":     s.accepting(),
			"starts":        s.config.WorkerBin, // whichever build runs; a supervisor that does not say it can start no other file
			"held":          s.told.Load().known.Held,
			"failed":        s.told.Load().known.Failed,
			"unproven":      s.told.Load().known.Unproven,
			"says":          s.told.Load().says(s.config.WorkerBin),
			"active_worker": s.activeWorkerProcessStatus(),
			"workers":       s.countWorkers(),
			"version":       buildversion.Version(),
			"worker_probe":  s.workerProbeStatus(),
			"trial":         s.told.Load().trial,
			"refused":       []refusedBuild{s.told.Load().known.Refused, s.told.Load().known.TakenBack},
			"pid":           os.Getpid(),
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
		_ = json.NewEncoder(w).Encode(map[string]any{"active_worker": s.activeWorkerProcessStatus()})
	})
	s.claudeSocket.registerHandlers(mux)
	return mux
}

type activeWorkerProcessStatus struct {
	ID                 string `json:"id"`
	PID                int    `json:"pid"`
	ProcessStart       string `json:"process_start_identity"`
	IdentityKind       string `json:"identity_kind"`
	ExecutableIdentity string `json:"executable_identity"`
	File               string `json:"file"` // fileID
}

func (s *supervisor) activeWorkerProcessStatus() activeWorkerProcessStatus {
	worker := s.activeWorker()
	status := activeWorkerProcessStatus{ID: worker.id, PID: worker.command.Process.Pid, File: worker.file}
	if identity, err := executableIdentityForProcess(status.PID); err == nil && identity == worker.identity {
		status.ProcessStart, status.IdentityKind, status.ExecutableIdentity = identity.StartIdentity, identity.Kind, identity.Value
	}
	return status
}

// countWorkers is the one that serves and those that leave.
func (s *supervisor) countWorkers() int {
	s.workersMu.Lock()
	defer s.workersMu.Unlock()
	return len(s.workers)
}

func (s *supervisor) terminateAllWorkers() {
	s.workersMu.Lock()
	workers := slices.Collect(maps.Values(s.workers))
	s.workersMu.Unlock()
	var stopped sync.WaitGroup
	for _, worker := range workers {
		stopped.Go(func() { terminateWorker(worker, s.config.DrainTimeout+s.config.WorkerStopGrace) })
	}
	stopped.Wait()
}

//go:build !windows

package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"
)

// PATCHES section 77.2. These tests drive a real supervisor with real workers and silence a worker the way a hang does: it stays
// alive, takes connections and stops answering. All but the first hand the ticks of the probe to the test, so each round is one call.
// A silent worker costs each probe its whole timeout.
const (
	probeTestPatience = 60 * time.Second
	probeTestTimeout  = 500 * time.Millisecond
)

// workerProbeView is a part of supervisor-status, which other programs read.
type workerProbeView struct {
	Misses          int    `json:"misses"`
	ReplaceError    string `json:"replace_error"`
	LastReplacement *struct {
		At   time.Time `json:"at"`
		From string    `json:"from"`
		To   string    `json:"to"`
	} `json:"last_replacement"`
}

type probeTestWait struct {
	length time.Duration
	end    chan time.Time
}

// probeTestClock is the supervisor's clock with its waits in the test's hands. The probe arms one wait at a time, and the next only
// once the round that the last one started is over.
type probeTestClock struct {
	mu    sync.Mutex
	now   time.Time
	armed chan probeTestWait
}

func (c *probeTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *probeTestClock) After(length time.Duration) <-chan time.Time {
	wait := probeTestWait{length: length, end: make(chan time.Time, 1)}
	c.armed <- wait
	return wait.end
}

func (c *probeTestClock) advance(by time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(by)
	return c.now
}

func (c *probeTestClock) nextWait(t *testing.T) probeTestWait {
	t.Helper()
	select {
	case wait := <-c.armed:
		return wait
	case <-time.After(probeTestPatience):
		t.Fatal("the supervisor armed no probe tick")
		return probeTestWait{}
	}
}

type probedSupervisor struct {
	*testSupervisor
	config   supervisorConfig
	control  *http.Client
	hangFile string
	clock    *probeTestClock
	wait     probeTestWait
}

func probeTestConfig(t *testing.T) (supervisorConfig, string) {
	t.Helper()
	dir := claudeSocketTestDir(t)
	hangFile := filepath.Join(dir, "silent-worker")
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_HANG_FILE", hangFile)
	config := testSupervisorConfig(t, dir)
	usual, err := parseSupervisorConfig(nil) // what a supervisor has whose service file says nothing of a probe and of the Claude socket
	if err != nil {
		t.Fatal(err)
	}
	config.WorkerProbeInterval, config.WorkerProbeMisses, config.ClaudeSocketYieldExits = usual.WorkerProbeInterval, usual.WorkerProbeMisses, usual.ClaudeSocketYieldExits
	config.WorkerProbeTimeout = probeTestTimeout
	return config, hangFile
}

// startProbedSupervisor runs a supervisor whose probe ticks only when the test calls round.
func startProbedSupervisor(t *testing.T, adjust func(*supervisorConfig)) *probedSupervisor {
	t.Helper()
	config, hangFile := probeTestConfig(t)
	if adjust != nil {
		adjust(&config)
	}
	clock := &probeTestClock{now: time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC), armed: make(chan probeTestWait, 4)}
	p := &probedSupervisor{
		testSupervisor: startTestSupervisorWith(t, config, func(s *supervisor) { s.clock = clock }),
		config:         config,
		control:        unixHTTPClient(config.ControlSocket),
		hangFile:       hangFile,
		clock:          clock,
	}
	p.wait = clock.nextWait(t)
	return p
}

// round lets the armed tick arrive, late by the given time, and returns supervisor-status once the round that it started is over.
func (p *probedSupervisor) round(t *testing.T, late time.Duration) supervisorControlStatus {
	t.Helper()
	p.wait.end <- p.clock.advance(p.wait.length + late)
	p.wait = p.clock.nextWait(t)
	return getSupervisorStatus(t, p.control)
}

func silenceWorker(t *testing.T, hangFile string, pid int) {
	t.Helper()
	putFile(t, hangFile, strconv.Itoa(pid))
}

// silenceActiveWorker makes the active worker stop answering and returns supervisor-status from just before.
func (p *probedSupervisor) silenceActiveWorker(t *testing.T) supervisorControlStatus {
	t.Helper()
	status := getSupervisorStatus(t, p.control)
	silenceWorker(t, p.hangFile, status.Worker.PID)
	return status
}

func requireReplaced(t *testing.T, status, silent supervisorControlStatus, when string) {
	t.Helper()
	last := status.WorkerProbe.LastReplacement
	if status.Worker.PID == silent.Worker.PID || last == nil || last.From != silent.Worker.ID || last.To != status.Worker.ID || last.At.IsZero() {
		t.Fatalf("%s the silent worker %+v is not replaced: %+v", when, silent.Worker, status)
	}
}

func answeringWorkerPID(address string) (int, error) {
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	response, err := client.Get("http://" + address + "/")
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return strconv.Atoi(response.Header.Get("X-Fake-Worker-Pid"))
}

func processIsGone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// It happened on 2026-12-15: a worker that lives and answers nobody. With the long client wait each session sends its turn to it again
// every ten minutes with no end. Another one takes its place, and what the silent one still sends is left to finish, as in an update.
func TestASilentWorkerIsReplaced(t *testing.T) {
	config, hangFile := probeTestConfig(t)
	config.WorkerProbeInterval = 100 * time.Millisecond
	startTestSupervisor(t, config)
	control := unixHTTPClient(config.ControlSocket)
	_, end := openStream(t, &http.Client{}, "http://"+config.Addr)
	silent := getSupervisorStatus(t, control)
	silenceWorker(t, hangFile, silent.Worker.PID)
	eventually(t, "another worker answers", func() bool {
		pid, err := answeringWorkerPID(config.Addr)
		return err == nil && pid != silent.Worker.PID
	})
	requireReplaced(t, getSupervisorStatus(t, control), silent, "when another one answers")
	end("in a silent worker")
	eventually(t, "the silent worker is gone", func() bool {
		return getSupervisorStatus(t, control).Workers == 1 && processIsGone(silent.Worker.PID)
	})
}

// Somebody types kill, or a machine short of memory asks for it back: a worker that ends well leaves nobody serving, as a crash does.
func TestAWorkerThatEndsWellIsReplaced(t *testing.T) {
	config := testSupervisorConfig(t, claudeSocketTestDir(t))
	startTestSupervisor(t, config)
	next := endActiveWorker(t, unixHTTPClient(config.ControlSocket), syscall.SIGTERM)
	if pid, err := answeringWorkerPID(config.Addr); err != nil || pid != next.Worker.PID {
		t.Fatalf("%d answers, %v; want %d", pid, err, next.Worker.PID)
	}
}

// A stopped process hears no signal that asks. The next one takes its place all the same, and it is ended.
func TestAStoppedWorkerIsReplacedAndEnded(t *testing.T) {
	was := hungLeaver
	hungLeaver = 2 * time.Second // or the supervisor looks at the one that leaves every ten seconds
	t.Cleanup(func() { hungLeaver = was })
	p := startProbedSupervisor(t, func(config *supervisorConfig) { config.WorkerProbeMisses = 1 })
	stopped := getSupervisorStatus(t, p.control)
	if err := syscall.Kill(stopped.Worker.PID, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	worker := p.activeWorker() // asked on its own line, since a connection to the port would stay with it
	eventually(t, "the worker is stopped", func() bool { _, err := readyStatus(worker, probeTestTimeout); return err != nil })
	requireReplaced(t, p.round(t, 0), stopped, "after its miss")
	eventually(t, "the stopped worker is gone", func() bool { return processIsGone(stopped.Worker.PID) })
}

// Readiness is a preference of the routing: a first worker may answer 503 for as long as it runs, and serves every request.
func TestAWorkerThatAnswersUnreadyStays(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_NEVER_READY", "1")
	p := startProbedSupervisor(t, func(config *supervisorConfig) {
		config.ReadyTimeout, config.WorkerProbeMisses = 300*time.Millisecond, 1
	})
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_NEVER_READY", "") // the next one would be ready, so only the probe's own rule keeps this one
	unready := getSupervisorStatus(t, p.control)
	if now := p.round(t, 0); now.Worker.PID != unready.Worker.PID || now.WorkerProbe.Misses != 0 {
		t.Fatalf("a worker that answers 503 counts as silent: %+v", now)
	}
}

// Misses are evidence about one worker, in a row. An answer in between ends the row, and so does an update. So does a tick that comes
// late, since a Mac that sleeps stops every process on it. That a hung worker takes the whole time of each probe is no such sleep, or
// none were ever replaced.
func TestWhatCountsAsSilence(t *testing.T) {
	p := startProbedSupervisor(t, func(config *supervisorConfig) { config.WorkerProbeMisses = 3 })
	misses := func(want int, late time.Duration, when string) {
		t.Helper()
		p.wait.end <- p.clock.advance(p.wait.length + late)
		time.Sleep(probeTestTimeout / 4) // the probe is under way
		p.clock.advance(workerProbeLateTick + time.Second)
		p.wait = p.clock.nextWait(t)
		if now := getSupervisorStatus(t, p.control); now.WorkerProbe.Misses != want || now.WorkerProbe.LastReplacement != nil {
			t.Fatalf("%s it is %+v, want %d misses", when, now.WorkerProbe, want)
		}
	}
	answers := func() {
		t.Helper()
		if err := os.Remove(p.hangFile); err != nil {
			t.Fatal(err)
		}
	}
	p.silenceActiveWorker(t)
	misses(1, 0, "at the first silence")
	answers()
	misses(0, 0, "after an answer")
	p.silenceActiveWorker(t)
	misses(1, 0, "at the first silence after the answer")
	misses(1, time.Hour, "after a sleep of an hour")
	misses(2, 0, "at the second silence since")
	answers()
	upgradeSupervisor(t, p.control)
	p.silenceActiveWorker(t)
	misses(1, 0, "at the first silence of the next worker")
}

// A probe runs beside an update, which may change the worker while the old one is asked. The verdict on that one is none on the next.
func TestAnUpdateDuringTheProbeOfASilentWorker(t *testing.T) {
	p := startProbedSupervisor(t, func(config *supervisorConfig) { config.WorkerProbeMisses, config.WorkerProbeTimeout = 1, 4*time.Second })
	p.silenceActiveWorker(t)
	p.wait.end <- p.clock.advance(p.wait.length)
	time.Sleep(300 * time.Millisecond) // the probe is under way
	deployed := upgradeSupervisor(t, p.control)
	p.wait = p.clock.nextWait(t)
	if now := getSupervisorStatus(t, p.control); now.Worker.ID != deployed || now.WorkerProbe.Misses != 0 {
		t.Fatalf("the probe of the worker before replaced %s: %+v", deployed, now)
	}
}

// A real bug, found on 2026-12-24 by stopping a serve that held the lock of sessions.json: each next worker waited for the lock and
// was given up, and the silent one stayed for good. One failed try costs it nothing. After the second it is killed.
func TestASilentWorkerThatHoldsALockIsReplaced(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_LOCK", filepath.Join(t.TempDir(), "sessions.json.lock"))
	p := startProbedSupervisor(t, func(config *supervisorConfig) { config.ReadyTimeout, config.WorkerProbeMisses = 2*time.Second, 1 })
	silent := p.silenceActiveWorker(t)
	if refused := p.round(t, 0); refused.Worker.PID != silent.Worker.PID || refused.WorkerProbe.ReplaceError == "" {
		t.Fatalf("after a try that fails: %+v", refused)
	}
	time.Sleep(300 * time.Millisecond)
	if processIsGone(silent.Worker.PID) {
		t.Fatal("the silent worker was killed after one failed try, with every answer that it still sends")
	}
	p.round(t, 0)
	eventually(t, "another worker serves", func() bool {
		pid, err := answeringWorkerPID(p.config.Addr)
		return err == nil && pid != silent.Worker.PID && processIsGone(silent.Worker.PID)
	})
	select {
	case <-p.exited:
		t.Fatalf("the supervisor ended: %v", p.err)
	default:
	}
}

// docs/upgrades.md: 0 turns the probe off, and the yield for workers that fail. It is not what a supervisor has that was told nothing.
func TestWhatIsTurnedOffStaysOff(t *testing.T) {
	t.Setenv(claudeSocketEnv, filepath.Join(claudeSocketTestDir(t), "claude.sock"))
	config, _ := probeTestConfig(t)
	off, err := parseSupervisorConfig([]string{"--worker-probe-interval", "0", "--claude-socket-yield-exits", "0"})
	if err != nil {
		t.Fatal(err)
	}
	config.WorkerProbeInterval, config.ClaudeSocketYieldExits = off.WorkerProbeInterval, off.ClaudeSocketYieldExits
	clock := &probeTestClock{now: time.Now(), armed: make(chan probeTestWait, 4)}
	startTestSupervisorWith(t, config, func(s *supervisor) { s.clock = clock })
	control := unixHTTPClient(config.ControlSocket)
	for range 4 { // one more than it takes by default
		requireServing(t, killActiveWorker(t, control), "after an exit that is not counted")
	}
	select {
	case wait := <-clock.armed:
		t.Errorf("the worker is asked every %s", wait.length)
	case <-time.After(300 * time.Millisecond):
	}
}

// A build is one to go back to after an hour without a break, and each worker that ends begins that hour anew.
func TestAnHourWithoutABreakMakesABuildGood(t *testing.T) {
	p := startProbedSupervisor(t, nil)
	p.round(t, 50*time.Minute)
	killActiveWorker(t, p.control)
	if now := p.round(t, 20*time.Minute); now.Held != "" {
		t.Fatal("a build whose worker ended after 50 minutes counts as good 20 minutes later")
	}
	if now := p.round(t, 41*time.Minute); now.Held == "" || now.Held != now.Worker.File {
		t.Fatalf("after an hour the good build is %q, want %q", now.Held, now.Worker.File)
	}
}

//go:build !windows

package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	settings "github.com/discordwell/subrouter/internal/config"
)

// A config.json that names an address which this machine does not have: whoever asks for a change is told, and what serves goes on.
// A worker that exits is replaced all the same, and when the address can be opened the workers get it by themselves.
func TestAnAddressThatCannotBeOpenedTakesNothingWithIt(t *testing.T) {
	p := startProbedSupervisor(t, func(config *supervisorConfig) { config.ReadyTimeout = 3 * time.Second })
	public := reserveSupervisorAddress(t)
	names := func(public string) {
		putFile(t, settings.PathIn(os.Getenv("SUBROUTER_STATE_DIR")), fmt.Sprintf(`{"listen":%q,"public_listen":%q}`, p.config.Addr, public))
	}
	names("192.0.2.7:4443")
	before := getSupervisorStatus(t, p.control)
	if err := p.upgradeWith(nil); err == nil || !strings.Contains(err.Error(), "the public address 192.0.2.7:4443 can't be opened") {
		t.Fatalf("a change to an address that this machine does not have: %v", err)
	}
	if pid, err := answeringWorkerPID(p.config.Addr); err != nil || pid != before.Worker.PID {
		t.Fatalf("after it %d serves, %v; want %d as before", pid, err, before.Worker.PID)
	}
	after := killActiveWorker(t, p.control)
	if len(after.Says) != 1 || !strings.Contains(after.Says[0], "192.0.2.7:4443 can't be opened") {
		t.Errorf("the supervisor says %q", after.Says)
	}
	if pid, err := answeringWorkerPID(p.config.Addr); err != nil || pid != after.Worker.PID {
		t.Fatalf("after an exit %d serves, %v; want %d", pid, err, after.Worker.PID)
	}

	names(public)
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_HANG", "1") // the first worker that is to have it does not come up
	if now := p.round(t, 0); now.Worker.PID != after.Worker.PID {
		t.Fatal("a worker that never answers was taken")
	}
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_HANG", "")
	if now := p.round(t, 0); len(now.Says) > 0 {
		t.Errorf("with the address there the supervisor says %q", now.Says)
	}
	if pid, err := answeringWorkerPID(public); err != nil || pid != getSupervisorStatus(t, p.control).Worker.PID {
		t.Fatalf("the public address is answered by %d, %v", pid, err)
	}
	// And one that is named no more is closed.
	names("")
	if err := p.upgradeWith(nil); err != nil {
		t.Fatal(err)
	}
	waitForSupervisorListenerClosed(t, public)
}

// Without the private address there may be another supervisor on this machine, and with the public one alone the two would share its
// clients.
func TestASupervisorDoesNotStartWithoutItsPrivateAddress(t *testing.T) {
	config := testSupervisorConfig(t, claudeSocketTestDir(t))
	other, err := net.Listen("tcp", config.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := newSupervisor(config, nil); err == nil || !strings.Contains(err.Error(), config.Addr) {
		t.Fatalf("a supervisor beside another one: %v", err)
	}
}

// os/exec makes a file block that knows that it does not, and every worker has the same socket: an old one then waits in accept
// where it should have let go. (Seen in a run on 2026-12-24.)
func TestTheSharedSocketsNeverBlock(t *testing.T) {
	t.Setenv(claudeSocketEnv, filepath.Join(claudeSocketTestDir(t), "claude.sock"))
	ts := startTestSupervisor(t, testSupervisorConfig(t, claudeSocketTestDir(t)))
	if err := ts.upgradeWith(nil); err != nil {
		t.Fatal(err)
	}
	if len(ts.sockets) != 2 {
		t.Fatalf("the supervisor holds %d sockets", len(ts.sockets))
	}
	for _, held := range ts.sockets {
		if flags, err := unix.FcntlInt(held.file.Fd(), unix.F_GETFL, 0); err != nil || flags&unix.O_NONBLOCK == 0 {
			t.Errorf("the %s socket blocks (%x, %v)", held.name, flags, err)
		}
	}
}

// Somebody moves the folder of the Claude socket away and makes a new one: the path, the name that the supervisor has for the socket and
// the lock are gone with it. The workers get a new socket there, by one new worker and not by one at each look, and nothing stays in
// the old folder, whose lock would guard a socket that no client can reach.
func TestTheClaudeSocketComesBackInANewFolder(t *testing.T) {
	looksOften(t)
	folder := filepath.Join(claudeSocketTestDir(t), "served")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	socket, moved := filepath.Join(folder, "claude.sock"), folder+"-moved"
	t.Setenv(claudeSocketEnv, socket)
	p := startProbedSupervisor(t, nil)
	waitForWorkerThroughClaudeSocket(t, socket, p.control)
	before := getSupervisorStatus(t, p.control)
	if err := errors.Join(os.Rename(folder, moved), os.Mkdir(folder, 0o700)); err != nil {
		t.Fatal(err)
	}
	next := p.round(t, 0)
	if next.Worker.PID == before.Worker.PID {
		t.Fatal("no new worker was given the new socket")
	}
	waitForWorkerThroughClaudeSocket(t, socket, p.control)
	if again := p.round(t, 0); again.Worker.PID != next.Worker.PID {
		t.Fatal("a new worker comes with each look")
	}
	if _, err := os.Lstat(filepath.Join(moved, "claude.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket in the old folder is left behind: %v", err)
	}
	requireClaudeSocketLockFree(t, filepath.Join(moved, "claude.sock"), "in the old folder")
}

// Somebody copies an old build over the program and reloads. It cannot take the sockets, so the worker that serves goes on, and none is
// told to leave before the next one has them. The refused one gets its time to end: killed while it renews a login, it loses that login.
func TestAWorkerThatCannotTakeTheSocketsCostsNothing(t *testing.T) {
	config := testSupervisorConfig(t, claudeSocketTestDir(t))
	config.WorkerStopGrace = time.Minute
	ts := startTestSupervisor(t, config)
	serves, renewed := ts.activeWorker().command.Process.Pid, filepath.Join(t.TempDir(), "renewed")
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_REFUSES", "1")
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_RENEWS", renewed)
	if err := ts.upgradeWith(nil); err == nil {
		t.Fatal("a build that cannot take the sockets was taken")
	}
	waitForWorkers(t, config, 1) // the refused one is gone
	if _, err := os.Stat(renewed); err != nil {
		t.Errorf("the refused worker was killed while it renewed a login: %v", err)
	}
	if pid, err := answeringWorkerPID(config.Addr); err != nil || pid != serves {
		t.Errorf("%d answers, %v; want %d, which served all the while", pid, err, serves)
	}
}

// A stop has an end also while a build is asked whether it could be the supervisor and never says it, and while a worker is tried
// that never answers.
func TestAStopDoesNotWaitForAWorkerThatIsTried(t *testing.T) {
	hangs := filepath.Join(t.TempDir(), "hangs")
	if err := os.WriteFile(hangs, []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, launch := range map[string]*workerLaunch{"a check": {Start: hangs}, "a worker": nil} {
		t.Run(name, func(t *testing.T) {
			config := testSupervisorConfig(t, claudeSocketTestDir(t))
			config.ReadyTimeout = time.Minute
			ts := startTestSupervisor(t, config)
			t.Setenv("SUBROUTER_TEST_FAKE_WORKER_HANG", "1")
			tried := make(chan error, 1)
			go func() { tried <- ts.upgradeWith(launch) }()
			time.Sleep(300 * time.Millisecond)
			ts.signals <- syscall.SIGTERM
			if err := ts.waitExit(t, 10*time.Second, "after a stop"); err != nil {
				t.Errorf("the supervisor ended with %v", err)
			}
			if err := <-tried; err == nil {
				t.Error("the change of worker went well")
			}
		})
	}
}

// PATCHES section 38: a stop lets nobody in, lets the answers under way end, also those of a worker that an update replaced a moment
// before, and leaves no worker behind: whatever runs the supervisor kills what is left when it ends. A process that stands by for the
// Claude socket has it at once, and not after the last answer (section 79).
func TestAStopRefusesNewClientsAtOnce(t *testing.T) {
	dir := claudeSocketTestDir(t)
	socket := filepath.Join(dir, "claude.sock")
	t.Setenv(claudeSocketEnv, socket)
	config := testSupervisorConfig(t, dir)
	config.WorkerStopGrace = 100 * time.Millisecond // which comes on top of --drain-timeout
	ts := startTestSupervisor(t, config)
	replaced, endReplaced := openStream(t, streamingUnixClient(socket), "http://api.anthropic.com")
	if err := ts.upgradeWith(nil); err != nil {
		t.Fatal(err)
	}
	pid, end := openStream(t, streamingUnixClient(socket), "http://api.anthropic.com")
	ts.signals <- syscall.SIGTERM
	waitForSupervisorListenerClosed(t, ts.config.Addr)
	standByForClaudeSocketLock(t, socket).waitForLock(t, "at a stop, with an answer under way")
	time.Sleep(3 * config.WorkerStopGrace)
	end("at a stop")
	select {
	case <-ts.exited:
		t.Fatal("the supervisor did not wait for the answer of the worker before")
	case <-time.After(300 * time.Millisecond):
	}
	endReplaced("in the worker before, at a stop")
	if err := ts.waitExit(t, 10*time.Second, "after its last answer"); err != nil || !processIsGone(pid) || !processIsGone(replaced) {
		t.Errorf("the supervisor ended with %v, its workers are gone: %v, %v", err, processIsGone(pid), processIsGone(replaced))
	}
}

// What was found in the worker on 2026-12-27 (TestToldAtOnce) holds for its supervisor too: a reload in its first moment ended it, and
// a stop left its first worker behind. Here that worker is slow, and the supervisor is told as soon as its address is open.
func TestASupervisorToldAtOnce(t *testing.T) {
	for _, told := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM} {
		t.Run(told.String(), func(t *testing.T) {
			dir := claudeSocketTestDir(t)
			config := testSupervisorConfig(t, dir)
			slow := filepath.Join(dir, "slow")
			if err := os.WriteFile(slow, []byte("#!/bin/sh\nsleep 1\nexec '"+os.Args[0]+"' \"$@\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			output, exited := &lockedBuffer{}, make(chan struct{})
			command := exec.Command(os.Args[0], "supervise", "--control-socket", config.ControlSocket, "--worker-bin", slow, "--worker-stop-grace", "1s", "--drain-timeout", "1s")
			command.Env = append(os.Environ(), "SUBROUTER_TEST_SUPERVISE=1")
			command.Stdout, command.Stderr = output, output
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			go func() {
				_ = command.Wait()
				close(exited)
			}()
			t.Cleanup(func() {
				_ = command.Process.Kill()
				<-exited
			})
			for deadline := time.Now().Add(30 * time.Second); !tcpAnswers(config.Addr); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the address is never open:\n%s", output)
				}
			}
			_ = command.Process.Signal(told)
			ended := func() bool {
				select {
				case <-exited:
					return true
				default:
					return false
				}
			}
			if told == syscall.SIGTERM {
				if eventually(t, "the supervisor stops", ended); !command.ProcessState.Success() {
					t.Fatalf("the supervisor ended with %s:\n%s", command.ProcessState, output)
				}
				return
			}
			eventually(t, "a worker serves after the reload", func() bool {
				if ended() {
					t.Fatalf("a reload ended the supervisor, %s:\n%s", command.ProcessState, output)
				}
				pid, err := answeringWorkerPID(config.Addr)
				return err == nil && pid > 0
			})
		})
	}
}

// A worker that comes and is never ready may be renewing a login. The provider has ended the old one by then, so whoever kills it there
// has a person sign in anew. It had one second, where a refused one that was ready had --worker-stop-grace (2026-12-29).
func TestAWorkerThatIsNeverReadyEndsItsRenewal(t *testing.T) {
	dir := claudeSocketTestDir(t)
	config := testSupervisorConfig(t, dir)
	config.WorkerStopGrace, config.ReadyTimeout = time.Minute, time.Second
	ts := startTestSupervisor(t, config)
	renewed := filepath.Join(dir, "renewed")
	next := workerLaunch{Args: config.WorkerArgs, Env: append(os.Environ(), "SUBROUTER_TEST_FAKE_WORKER_NEVER_READY=1", "SUBROUTER_TEST_FAKE_WORKER_RENEWS="+renewed)}
	if err := ts.upgradeWith(&next); err == nil {
		t.Fatal("a worker that is never ready took the place of one that is")
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(renewed); err == nil {
			return
		} else if time.Now().After(deadline) {
			t.Fatal("it was killed before the login was written down")
		}
	}
}

// Nobody waits for a worker that leaves, so one that hangs with an answer open is ended in the end, and not before.
func TestALeaverThatFallsSilentIsEnded(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it waits for a silent worker in real time")
	}
	was := hungLeaver
	hungLeaver = 4 * time.Second
	t.Cleanup(func() { hungLeaver = was })
	dir := claudeSocketTestDir(t)
	hangFile := filepath.Join(dir, "silent-worker")
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER_HANG_FILE", hangFile)
	config := testSupervisorConfig(t, dir)
	config.WorkerStopGrace = time.Minute
	ts := startTestSupervisor(t, config)
	old, _ := openStream(t, &http.Client{}, "http://"+config.Addr)
	if err := ts.upgradeWith(nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(hungLeaver + 2*time.Second)
	if processIsGone(old) {
		t.Fatal("a worker that answers its supervisor was ended with an answer open")
	}
	silenceWorker(t, hangFile, old)
	time.Sleep(hungLeaver / 2) // one look at it, or two, go unanswered
	silenceWorker(t, hangFile, 0)
	time.Sleep(hungLeaver / 2)
	if processIsGone(old) {
		t.Fatal("a worker that was silent for a moment was ended with an answer open")
	}
	silenceWorker(t, hangFile, old)
	eventually(t, "a worker that hangs is ended", func() bool { return processIsGone(old) })
}

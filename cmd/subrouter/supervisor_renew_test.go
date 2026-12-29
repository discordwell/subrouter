//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// supervisedBy waits until the machine's supervisor, still the same process, runs the build at path.
func (m *updatedMachine) supervisedBy(t *testing.T, path string) supervisorControlStatus {
	t.Helper()
	want := identityOfFile(path)
	return m.until(t, "supervised by "+filepath.Base(path), func(supervisorControlStatus) bool {
		its, err := executableIdentityForProcess(m.cmd.Process.Pid)
		return err == nil && its.Value == want
	})
}

// After an update the process that holds the sockets goes on in the new build by itself, and back again. Agents work all the while by
// each way in, the long answer of the worker before arrives whole, and the lock of the Claude socket, which a process stands by for, is
// free at no moment.
func TestTheSupervisorGoesOnInTheNewBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: several real updates")
	}
	t.Parallel()
	provider, end := slowProvider(t)
	m := updatable(t, machineOf{provider: provider})
	long, rest := m.long(t), []func(){m.agent(t), m.agentBy(t, streamingUnixClient(m.claude))}
	released := watchClaudeSocketLock(t, m.claude)
	first := m.program + ".previous"

	reload := exec.Command(m.program, append(append([]string{"supervise", "--reload"}, m.cmd.Args[2:]...), "--shutdown-timeout", "9m")...)
	reload.Env = m.cmd.Env
	if said, err := reload.CombinedOutput(); err != nil {
		t.Fatalf("a reload: %v %s", err, said)
	}
	m.good(t, "v9.9.2 serves now, .*", m.build(t, "v9.9.2", ""))
	time.Sleep(4 * time.Second) // some looks at it
	if its, err := executableIdentityForProcess(m.cmd.Process.Pid); err != nil || its.Value != identityOfFile(first) {
		t.Fatalf("the supervisor changed its build while the old worker had an answer to finish (%v)", err)
	}
	end()
	arrivesWhole(t, long, "beside the update")
	before := m.supervisedBy(t, m.program)
	if len(before.Says) > 0 || before.ClaudeSocket != claudeSocketServing {
		t.Errorf("after the change of build: %+v", before)
	}
	m.good(t, "v9.9.1 serves now, .*", "previous")
	m.supervisedBy(t, m.program)
	m.has(t, "subrouter v9.9.1, subrouter.previous v9.9.2")
	for _, rests := range rest {
		rests()
	}
	if released() {
		t.Error("another process could have had the lock of the Claude socket")
	}

	// It minds its worker and the socket's path as before, and it stops as before.
	now := m.kill(t)
	if now.Worker.File != fileID(m.program) {
		t.Errorf("after an exit %+v", now)
	}
	if line, err := exec.Command("ps", "-ww", "-o", "command=", "-p", strconv.Itoa(now.Worker.PID)).Output(); err != nil || !strings.Contains(string(line), "--shutdown-timeout 9m") {
		t.Errorf("what the last reload gave the workers is forgotten: %v %s", err, line)
	}
	if err := os.Remove(m.claude); err != nil {
		t.Fatal(err)
	}
	waitForSocketAnswer(t, m.claude)
	_ = m.cmd.Process.Signal(syscall.SIGTERM)
	<-m.exited
	if !m.cmd.ProcessState.Success() || tcpAnswers(m.address) {
		t.Errorf("a stop ends with %s", m.cmd.ProcessState)
	}
	if _, err := os.Lstat(m.claude); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the Claude socket is left behind: %v", err)
	}
}

func waitForSocketAnswer(t *testing.T, socket string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !unixAnswers(socket); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("nobody answers at %s", socket)
		}
	}
}

// A build that serves well and is no supervisor. One that says so itself, or that is from before supervisors changed their build, never
// becomes it: the old one stays, asks it once, and says why. Nor is it ever one to go back to, since the next start would need it as both.
func TestABuildThatIsNoSupervisor(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: several real updates")
	}
	t.Parallel()
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL})
	m.agent(t)
	first, tried := m.program+".previous", 0
	for fault, why := range map[string]string{"sup-refuses": "exit status 1: no socket came over", "sup-unaware": "it knows no handover"} {
		m.good(t, "v9.9.2 serves now, .*", m.build(t, "v9.9.2", fault))
		stays := "The part that holds the sockets is still devel, since the new build does not take them over (" + why + "). " + startsAnew()
		m.until(t, "told why it stays", func(now supervisorControlStatus) bool { return len(now.Says) == 1 && now.Says[0] == stays })
		m.statusSays(t, regexp.QuoteMeta(stays))
		putFile(t, filepath.Join(m.home, "state", "an-hour-later"), "")
		time.Sleep(3 * time.Second)
		if tried++; strings.Count(m.output.String(), "stays in its build") != tried {
			t.Errorf("a build that does not take the sockets over is asked again:\n%s", m.output.String())
		}
		if now := m.supervisedBy(t, first); now.Held == now.Worker.File {
			t.Error("a build that was never the supervisor counts as one that was good for an hour")
		}
	}
	m.good(t, "v9.9.3 serves now, .*", m.build(t, "v9.9.3", ""))
	if now := m.supervisedBy(t, m.program); len(now.Says) > 0 {
		t.Errorf("after a good one it says %q", now.Says)
	}
}

// One that only shows it when it is the supervisor takes the service along, and at its third start there the build before runs.
func TestABuildThatDiesAsTheSupervisorMakesWay(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: several real updates")
	}
	t.Parallel()
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL})
	over := m.onTrial(t)
	m.good(t, "v9.9.2 serves now, .*", m.build(t, "v9.9.2", "sup-dies"))
	m.serves(t, "on trial")
	over()
	select {
	case <-m.exited:
	case <-time.After(time.Minute):
		t.Fatal("the supervisor never went on in the new build")
	}
	starts := 0
	for stopped := true; stopped; starts++ { // as the service manager does
		if starts == 5 {
			t.Fatalf("the build before never serves:\n%s", m.output.String())
		}
		stopped = m.start()
	}
	now := getSupervisorStatus(t, m.control)
	if starts != 3 || now.Worker.File != fileID(m.program+".previous") || len(now.Says) != 1 || !strings.Contains(now.Says[0], "v9.9.2 was refused") {
		t.Errorf("after %d starts %+v", starts, now)
	}
	m.supervisedBy(t, m.program+".previous")
	time.Sleep(3 * time.Second) // it stays there
	m.supervisedBy(t, m.program+".previous")
	if m.exitedBy(0) {
		t.Error("the supervisor ended again")
	}
}

func (m *updatedMachine) exitedBy(limit time.Duration) bool {
	select {
	case <-m.exited:
		return true
	case <-time.After(limit):
		return false
	}
}

// A worker that ends just as its supervisor changes its build is replaced like any other.
func TestAWorkerEndsAtTheChangeOfBuild(t *testing.T) {
	t.Parallel()
	m := updatable(t, machineOf{provider: friendlyProvider(t).URL})
	over := m.onTrial(t)
	m.good(t, "v9.9.2 serves now, .*", m.build(t, "v9.9.2", "sup-kills"))
	m.serves(t, "on trial")
	before := m.serving(t)
	over()
	m.supervisedBy(t, m.program)
	now := m.until(t, "served by another worker", func(now supervisorControlStatus) bool { return now.Worker.PID != before && tcpAnswers(m.address) })
	if now.WorkerProbe.LastReplacement != nil {
		t.Error("nobody heard that it ended, and it took the probe to find that out")
	}
	if m.exitedBy(0) {
		t.Error("the supervisor ended")
	}
}

// What a supervisor is told at the very moment when it changes its build: a reload does not end it, and a stop is not lost, nor is it
// when it came a moment before.
func TestASupervisorToldAtTheChangeOfItsBuild(t *testing.T) {
	t.Parallel()
	for _, told := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM} {
		t.Run(told.String(), func(t *testing.T) {
			t.Parallel()
			m := updatable(t, machineOf{provider: friendlyProvider(t).URL})
			m.good(t, "v9.9.2 serves now, .*", m.build(t, "v9.9.2", "sup-late"))
			m.serves(t, "on trial")
			for deadline := time.Now().Add(time.Minute); !strings.Contains(m.output.String(), "a new build begins"); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the supervisor never went on in the new build")
				}
			}
			_ = m.cmd.Process.Signal(told)
			if told == syscall.SIGHUP {
				m.supervisedBy(t, m.program)
				if m.exitedBy(0) {
					t.Fatal("a reload ended the supervisor")
				}
				return
			}
			if !m.exitedBy(20 * time.Second) {
				t.Fatal("the stop was lost")
			}
			for deadline := time.Now().Add(20 * time.Second); tcpAnswers(m.address); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("its worker stays behind with the address")
				}
			}
		})
	}
}

func TestAStopThatCameBeforeTheChangeOfBuild(t *testing.T) {
	ts := startTestSupervisor(t, testSupervisorConfig(t, claudeSocketTestDir(t)))
	signals := make(chan os.Signal, 2)
	signals <- syscall.SIGTERM
	ts.upgradeMu.Lock()
	given, _ := ts.leaves()
	ts.upgradeMu.Unlock()
	if err := ts.goOnInNewBuild(given, signals); !errors.Is(err, errStopping) || len(signals) != 1 {
		t.Fatalf("a stop that was there already: %v, and %d are left to be heard", err, len(signals))
	}
	// Where nothing came of the change, all is as it was: signals are heard, and a child that ends says how.
	if err := exec.Command("true").Run(); err != nil {
		t.Errorf("a program that ends well: %v", err)
	}
	<-signals
	_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
	select {
	case <-signals:
	case <-time.After(10 * time.Second):
		t.Error("the supervisor hears no signal any more")
	}
	signal.Stop(signals)
}

// sr status speaks of an old supervisor only when it has to be renewed: being old is no reason (the owner, 2026-12-29).
func TestOnlyASupervisorThatIsTooOldIsNamed(t *testing.T) {
	serves := proxy.SettingsReport{Callers: []proxy.Caller{}}
	for version, renew := range map[string]bool{
		"v0.1.168-0.20261122223258-24c12612c893": false, "v0.1.150-0.20261103101010-0123456789ab": true, "devel+0ddba11": false,
	} {
		old := supervisorStatus{Version: version}.old(serves)
		if old == nil || old.NeedsRenewal != renew || strings.Contains(old.Note, "has to be renewed") != renew || strings.Contains(old.Note, version) {
			t.Errorf("%s: %+v, want it to need renewal: %v", version, old, renew)
		}
	}
	if old := (supervisorStatus{Version: "v0.1.150-0.20261103101010-0123456789ab", Starts: "/a/program"}).old(serves); old != nil {
		t.Errorf("one that changes its build by itself is called old: %+v", old)
	}
}

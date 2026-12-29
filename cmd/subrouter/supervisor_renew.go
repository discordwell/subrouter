//go:build !windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/discordwell/subrouter/internal/buildversion"
)

// handoverEnv carries a handover from one build of the supervisor to the next, and to the check before that.
const handoverEnv = "SUBROUTER_HANDOVER"

// handover is what one build of the supervisor leaves the next, which takes its place in the same process. So the worker stays its
// child, and no service manager sees anything.
type handover struct {
	Sockets []handedOver `json:"sockets"`
	Lock    int          `json:"lock"` // the open lock of the Claude socket, so nobody else can have it in between; 0 for none
	Worker  struct {
		ID, Line, Folder, File string
		PID                    int
	} `json:"worker"`
}

type handedOver struct {
	Name, Address string
	FD            int
}

// takeOver reads what the build before left, or nil. The check runs it too, on copies: what it can't take, no supervisor takes.
func takeOver() (*handover, error) {
	text := os.Getenv(handoverEnv)
	_ = os.Unsetenv(handoverEnv)
	if text == "" {
		return nil, nil
	}
	given := new(handover)
	if err := json.Unmarshal([]byte(text), given); err != nil {
		return nil, err
	}
	for _, one := range given.Sockets {
		if _, err := unix.Getsockname(one.FD); err != nil {
			return nil, fmt.Errorf("the %s socket did not come over: %w", one.Name, err)
		}
	}
	given.inherit(false)
	return given, nil
}

// inherit says whether the next program of this process has the descriptors.
func (h handover) inherit(yes bool) {
	flag := unix.FD_CLOEXEC
	if yes {
		flag = 0
	}
	for _, one := range h.Sockets {
		_, _ = unix.FcntlInt(uintptr(one.FD), unix.F_SETFD, flag)
	}
	if h.Lock > 0 {
		_, _ = unix.FcntlInt(uintptr(h.Lock), unix.F_SETFD, flag)
	}
}

// tookOver is the check's answer. A build from before the handover ends its check well too, and would open the addresses anew.
func tookOver(sockets int) string { return fmt.Sprintf("took over %d sockets", sockets) }

// adopt makes the supervisor out of a handover.
func (s *supervisor) adopt(given *handover) {
	for _, one := range given.Sockets {
		s.sockets = append(s.sockets, heldSocket{one.Name, one.Address, os.NewFile(uintptr(one.FD), one.Name)})
	}
	process, _ := os.FindProcess(given.Worker.PID)
	worker := &workerGeneration{id: given.Worker.ID, address: given.Worker.Line, socketDir: given.Worker.Folder, file: given.Worker.File,
		command: &exec.Cmd{Process: process}, done: make(chan struct{})}
	worker.identity, _ = executableIdentityForProcess(given.Worker.PID)
	go func() { // one that is gone by now is found so here, and replaced like any that exits
		state, err := process.Wait()
		if err == nil && !state.Success() {
			err = &exec.ExitError{ProcessState: state}
		}
		worker.setWaitError(err)
	}()
	s.take(worker)
	if given.Lock > 0 && s.claudeSocket != nil {
		lock := os.NewFile(uintptr(given.Lock), s.claudeSocket.path+".lock")
		s.claudeSocket.open = func(path string) (leasedListener, error) {
			handed := lock
			lock = nil
			return leaseClaudeSocket(path, ownClaudeSocket(path), handed)
		}
	}
}

// renew looks at each tick of the probe whether this process still runs the build that serves. It goes on in that one once no old
// worker is left and its trial is over, since until then the build that is known to work judges it. sr update needs no word for it,
// and one that was killed halfway leaves the old build under the program's name.
func (s *supervisor) renew() {
	if !s.upgradeMu.TryLock() {
		return
	}
	defer s.unlock()
	target := s.known.wanted(s.config.WorkerBin)
	file, worker := fileID(target), s.activeWorker()
	if file == s.startedFrom || file != s.staysOutOf {
		s.stays, s.staysOutOf = "", ""
	}
	if !s.accepting() || worker.file != file || workerAlreadyExited(worker) || file == s.startedFrom || file == s.staysOutOf || s.countWorkers() > 1 || s.trying() || s.known.refused(file) {
		return
	}
	err := s.checkHandover(target)
	if err == nil {
		given, _ := s.leaves()
		select {
		case s.change <- given: // the loop that reads the signals does it, or a stop could be lost
			err = <-s.changed // it went on in this build
		case <-s.running.Done():
		}
	}
	if s.accepting() && !errors.Is(err, errStopping) {
		s.stays, s.staysOutOf = fmt.Sprintf("The part that holds the sockets is still %s, since the new build does not take them over (%v). %s", buildversion.Version(), err, startsAnew()), file
		s.known.fails(file, "it does not take the sockets over") // and the next start of the service would need it as both
		s.known.write()
		slog.Error("this supervisor stays in its build", "do", "nothing, or restart the service when nobody works", "error", err)
	}
}

// leaves is what the next build gets, by the descriptors of this process, and their files in the same order.
func (s *supervisor) leaves() (given handover, files []*os.File) {
	worker := s.activeWorker()
	given.Worker.ID, given.Worker.Line, given.Worker.Folder, given.Worker.File, given.Worker.PID = worker.id, worker.address, worker.socketDir, worker.file, worker.command.Process.Pid
	for _, held := range s.sockets {
		given.Sockets, files = append(given.Sockets, handedOver{held.name, held.address, int(held.file.Fd())}), append(files, held.file)
	}
	if lock := s.claudeSocket.lock(); lock != nil {
		given.Lock, files = int(lock.Fd()), append(files, lock)
	}
	return given, files
}

// checkHandover has a build take over copies of all that, and say how many sockets it has then.
func (s *supervisor) checkHandover(program string) error {
	given, files := s.leaves()
	for i := range given.Sockets {
		given.Sockets[i].FD = 3 + i
	}
	if given.Lock > 0 {
		given.Lock = 3 + len(given.Sockets)
	}
	text, _ := json.Marshal(given)
	said, err := s.check(program, files, handoverEnv+"="+string(text))
	if err != nil {
		return fmt.Errorf("%w: %s", err, said)
	}
	if !strings.Contains(said, tookOver(len(given.Sockets))) {
		return errors.New("it knows no handover")
	}
	return nil
}

// goOnInNewBuild puts the next build into the place of this one, in the same process, or returns why it did not. It runs in the loop
// that reads the signals. After signal.Stop each stop that came before is in the channel, and one that comes later ends the process, as
// it would have.
func (s *supervisor) goOnInNewBuild(given handover, signals chan os.Signal) error {
	// A reload that comes now is no reason to die. And on macOS a child that exits during the exec kills this process, unless nobody asks
	// for that signal.
	signal.Ignore(syscall.SIGHUP, syscall.SIGCHLD)
	signal.Stop(signals)
	defer func() {
		// Go gives an ignored signal its handler back at Notify and not at Reset, and without that no exit of a child has a result.
		hear(signals)
		children := make(chan os.Signal, 1)
		signal.Notify(children, syscall.SIGCHLD)
		signal.Stop(children)
	}()
	if len(signals) > 0 { // it is heard first, and the change comes at the next tick
		return errStopping
	}
	program := s.known.wanted(s.config.WorkerBin)
	slog.Info("subrouter supervisor goes on in the new build", "worker", given.Worker.ID)
	text, _ := json.Marshal(given)
	given.inherit(true)
	defer given.inherit(false)
	return syscall.Exec(program, append([]string{os.Args[0], "supervise"}, s.config.arguments()...), append(workerEnvironment(s.config.environment(), nil), handoverEnv+"="+string(text)))
}

// lock is the descriptor of the Claude socket's lock, or nil when this process does not hold it.
func (c *claudeSocket) lock() *os.File {
	if keeper := c.kept(); keeper != nil {
		if held, ok := keeper.current().(*ownedLocalDataListener); ok {
			return held.lease.file
		}
	}
	return nil
}

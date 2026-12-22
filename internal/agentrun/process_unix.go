//go:build !windows

package agentrun

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

// takeLock opens path and takes its lock. It waits a second for a reader, or
// for a supervisor on its way out. The lock belongs to the open file: it passes
// to a process that inherits the file, and is held until the last copy closes.
func takeLock(path string) (file *os.File, err error) {
	for range time.Second / pollEvery {
		if file, err = flock(path, syscall.LOCK_EX); err != errHeld {
			break
		}
		time.Sleep(pollEvery)
	}
	return file, err
}

// held reports whether a supervisor holds the lock at path.
func held(path string) bool {
	file, err := flock(path, syscall.LOCK_SH)
	if err != nil {
		return true
	}
	file.Close()
	return false
}

func flock(path string, how int) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), how|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, errHeld
	}
	return file, nil
}

// inheritedLock is the lock a step was started with. The CLI must not inherit
// it in turn, or it would keep the turn running after its supervisor.
func inheritedLock() *os.File {
	syscall.CloseOnExec(3)
	return os.NewFile(3, "lock")
}

func inOwnSession(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// killSession stops the process and its group: asked first, then forced.
func killSession(process *os.Process, exited <-chan struct{}) {
	_ = syscall.Kill(-process.Pid, syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(killGrace):
	}
	_ = syscall.Kill(-process.Pid, syscall.SIGKILL)
	<-exited
}

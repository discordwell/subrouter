package agentrun

import (
	"errors"
	"os"
	"os/exec"
)

// Supervision rests on file locks that a child inherits and on process
// groups, so a run cannot be started here.
var errNotHere = errors.New("sr agent needs macOS or Linux")

func takeLock(string) (*os.File, error)            { return nil, errNotHere }
func held(string) bool                             { return false }
func inheritedLock() *os.File                      { return nil }
func inOwnSession(*exec.Cmd)                       {}
func killSession(p *os.Process, _ <-chan struct{}) { _ = p.Kill() }

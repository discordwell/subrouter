//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Linux writes the name of a process as it is into /proc/<pid>/stat, before the start time, by which a supervisor knows its worker
// from another process with the same number later. A name may hold what ends it there.
func TestExecutableIdentityForProcessHandlesParenthesisSpaceInComm(t *testing.T) {
	const name = "sr) worker"
	shell, err := os.ReadFile("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(program, shell, 0o700); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(program, "-c", "read line")
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = child.Wait() }()
	head, fields := fmt.Sprintf("%d (%s) ", child.Process.Pid, name), []string{}
	for deadline := time.Now().Add(15 * time.Second); len(fields) < 20; time.Sleep(time.Millisecond) {
		stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", child.Process.Pid))
		if after, named := strings.CutPrefix(string(stat), head); named {
			fields = strings.Fields(after)
		} else if time.Now().After(deadline) {
			t.Fatalf("fixture: the process is not called %q: %s", name, stat)
		}
	}
	if identity, err := executableIdentityForProcess(child.Process.Pid); err != nil || identity.StartIdentity != "linux:"+fields[19] {
		t.Fatalf("it began at %q, %v; want %s", identity.StartIdentity, err, fields[19])
	}
}

package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/discordwell/subrouter/internal/proxy"
)

// captureStdout runs fn with os.Stdout redirected and returns what it printed.
//
// The command's contract IS its stdout -- bootstrap reads it through a command
// substitution -- so asserting on the printed bytes is asserting the thing that
// can actually break. A test that called LoadBoxIdentity directly would pass
// while the command printed a label, a prefix, or nothing at all.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	// The pipe is read while fn prints: fn blocks once the pipe is full.
	type capture struct {
		out []byte
		err error
	}
	captured := make(chan capture, 1)
	go func() {
		out, err := io.ReadAll(read)
		captured <- capture{out, err}
	}()
	saved := os.Stdout
	os.Stdout = write
	runErr := fn()
	os.Stdout = saved
	if err := write.Close(); err != nil {
		t.Fatalf("close write end: %v", err)
	}
	got := <-captured
	if got.err != nil {
		t.Fatalf("read captured output: %v", got.err)
	}
	return string(got.out), runErr
}

// The bootstrap of a box takes the output as it is, and a laptop takes only this pin from the box. The command mostly runs as root: a key
// that it made would be root's, and the daemon would not start with it.
func TestFingerprintCommandNeverCreatesAnIdentity(t *testing.T) {
	stateDir := t.TempDir()
	fingerprint := func() (string, error) {
		return captureStdout(t, func() error {
			return fingerprintCommand([]string{"--sessions", filepath.Join(stateDir, "sessions.json")})
		})
	}
	out, err := fingerprint()
	if left, _ := os.ReadDir(stateDir); err == nil || out != "" || len(left) != 0 {
		t.Fatalf("on a box without a key: %q, %v, and it left %v", out, err, left)
	}
	served, err := proxy.LoadOrCreateBoxIdentity(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := fingerprint(); err != nil || out != served.Fingerprint+"\n" {
		t.Errorf("it prints %q, %v, and the box serves %q", out, err, served.Fingerprint)
	}
}

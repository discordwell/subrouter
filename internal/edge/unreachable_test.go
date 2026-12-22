//go:build edge

package edge

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// TestNothingRealCanBeReached tries what a fault in the program could do to this computer, from where the program runs.
// Each try must fail for the reason that the system refuses it, and not because there is nothing there.
func TestNothingRealCanBeReached(t *testing.T) {
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, os.ErrPermission) {
			t.Errorf("%s was not refused: %v", what, err)
		}
	}
	dial := func(address string) error {
		c, err := net.DialTimeout("tcp", address, 2*time.Second)
		if err == nil {
			c.Close()
		}
		return err
	}
	if runtime.GOOS != "darwin" { // a network of its own, or none
		if err := dial("192.0.2.1:443"); !errors.Is(err, syscall.ENETUNREACH) {
			t.Errorf("there is a way out of here: %v", err)
		}
		t.Skip("the files of this computer are fenced off on macOS only: there the run takes place where its owner's logins are")
	}
	refused("a provider's address", dial("192.0.2.1:443"))
	refused("the daemon that serves this Mac", dial("127.0.0.1:31415"))
	home := os.Getenv("EDGE_REAL_HOME")
	if home == "" {
		t.Fatal("outside the fence the home folder could not be read either, so nothing is proved")
	}
	_, err := os.ReadDir(home)
	refused("reading the real home", err)
	for _, store := range []string{".claude", ".codex", ".subrouter", ".config/subrouter", "Library/Keychains", "Library/LaunchAgents"} {
		_, err := os.ReadDir(filepath.Join(home, store))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		refused("reading "+store, err)
		err = os.WriteFile(filepath.Join(home, store, "edge-was-here"), nil, 0o600)
		refused("writing into "+store, err)
	}
	for _, tool := range []string{"/usr/bin/security", "/bin/launchctl", "/usr/bin/open", "/bin/sh"} {
		refused("running "+tool, exec.Command(tool, "help").Run())
	}
	if err := syscall.Kill(os.Getppid(), 0); !errors.Is(err, syscall.EPERM) {
		t.Errorf("a signal to another process was not refused: %v", err)
	}
}

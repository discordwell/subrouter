package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The installer once put its links over a person's own `sr` without a word. install-daemon has always refused that.
func TestTheInstallerLeavesAPersonsOwnProgramAlone(t *testing.T) {
	requireDeployScriptTools(t, "sh", "curl")
	requireChecksumTool(t)
	assetDir := t.TempDir()
	asset := fmt.Sprintf("subrouter_0.1.52_%s_%s", runtime.GOOS, releaseArchForTest(runtime.GOARCH))
	body := []byte("the program github.com/discordwell/subrouter/cmd/subrouter\n")
	writeExecutableTestFile(t, filepath.Join(assetDir, asset), string(body))
	writeExecutableTestFile(t, filepath.Join(assetDir, "SHA256SUMS"), fmt.Sprintf("%x  %s\n", sha256.Sum256(body), asset))

	const mine = "#!/bin/sh\necho mine\n"
	for _, test := range []struct {
		name  string
		start func(sr string) // what is there before
		kept  bool
	}{
		{"nothing", func(string) {}, false},
		{"a program", func(sr string) { writeExecutableTestFile(t, sr, mine) }, true},
		{"a link to a program", func(sr string) {
			writeExecutableTestFile(t, sr+"-real", mine)
			if err := os.Symlink(sr+"-real", sr); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"the link of an install before", func(sr string) {
			if err := os.Symlink("/gone/bin/subrouter", sr); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a copy of Subrouter", func(sr string) { writeExecutableTestFile(t, sr, string(body)) }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			installDir := t.TempDir()
			sr := filepath.Join(installDir, "sr")
			test.start(sr)
			command := exec.Command(mustLookPath(t, "sh"), filepath.Join("..", "..", "install.sh"))
			command.Env = append(os.Environ(), "SUBROUTER_VERSION=0.1.52", "SUBROUTER_INSTALL_DIR="+installDir,
				"SUBROUTER_INSTALL_ALIASES=1", "SUBROUTER_DOWNLOAD_BASE=file://"+assetDir)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("install.sh failed: %v\n%s", err, output)
			}
			want := string(body)
			if test.kept {
				want = mine
			}
			for path, want := range map[string]string{sr: want, filepath.Join(installDir, "cx"): string(body), filepath.Join(installDir, "subrouter"): string(body)} {
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Errorf("%s holds %q (%v), want %q\n%s", filepath.Base(path), got, err, want, output)
				}
			}
			if strings.Contains(string(output), "sr alone") != test.kept {
				t.Errorf("the installer said:\n%s", output)
			}
		})
	}
}

func releaseArchForTest(goarch string) string {
	switch goarch {
	case "arm":
		return "armv7"
	default:
		return goarch
	}
}

func writeExecutableTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func requireDeployScriptTools(t *testing.T, names ...string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX deployment scripts are not runnable on Windows")
	}
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is required for this deployment-script test", name)
		}
	}
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("look up %s: %v", name, err)
	}
	return path
}

func requireChecksumTool(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sha256sum"); err == nil {
		return
	}
	if _, err := exec.LookPath("shasum"); err == nil {
		return
	}
	t.Skip("sha256sum or shasum is required for this installer test")
}

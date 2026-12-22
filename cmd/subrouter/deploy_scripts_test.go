package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestInstallScriptRecordsTheResolvedReleaseVersion(t *testing.T) {
	requireDeployScriptTools(t, "sh", "curl")
	requireChecksumTool(t)
	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	assetDir := t.TempDir()
	asset := fmt.Sprintf("subrouter_0.1.52_%s_%s", runtime.GOOS, releaseArchForTest(runtime.GOARCH))
	if runtime.GOOS == "windows" {
		asset += ".exe"
	}
	body := []byte("verified release bytes\n")
	if err := os.WriteFile(filepath.Join(assetDir, asset), body, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if err := os.WriteFile(
		filepath.Join(assetDir, "SHA256SUMS"),
		[]byte(fmt.Sprintf("%x  %s\n", sum, asset)),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	installDir := filepath.Join(t.TempDir(), "bin")
	versionFile := filepath.Join(t.TempDir(), "subrouter-version")
	command := exec.Command(mustLookPath(t, "sh"), filepath.Join(repoRoot, "install.sh"))
	command.Env = append(os.Environ(),
		"SUBROUTER_VERSION=0.1.52",
		"SUBROUTER_INSTALL_DIR="+installDir,
		"SUBROUTER_INSTALL_ALIASES=0",
		"SUBROUTER_DOWNLOAD_BASE=file://"+assetDir,
		"SUBROUTER_VERSION_FILE="+versionFile,
	)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("install.sh failed: %v\n%s", err, output)
	}
	got, err := os.ReadFile(versionFile)
	if err != nil {
		t.Fatalf("read installed version: %v", err)
	}
	if string(got) != "v0.1.52\n" {
		t.Fatalf("installed version = %q, want v0.1.52", got)
	}
}

func TestInstallScriptDoesNotReplaceBinaryWhenVersionMarkerCannotBeStaged(t *testing.T) {
	requireDeployScriptTools(t, "sh", "curl")
	requireChecksumTool(t)
	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	assetDir := t.TempDir()
	asset := fmt.Sprintf("subrouter_0.1.52_%s_%s", runtime.GOOS, releaseArchForTest(runtime.GOARCH))
	body := []byte("new verified release bytes\n")
	if err := os.WriteFile(filepath.Join(assetDir, asset), body, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if err := os.WriteFile(filepath.Join(assetDir, "SHA256SUMS"), []byte(fmt.Sprintf("%x  %s\n", sum, asset)), 0o644); err != nil {
		t.Fatal(err)
	}

	installDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	installedPath := filepath.Join(installDir, "subrouter")
	previous := []byte("previous working binary\n")
	if err := os.WriteFile(installedPath, previous, 0o755); err != nil {
		t.Fatal(err)
	}
	blockedParent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blockedParent, []byte("block mkdir\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	command := exec.Command(mustLookPath(t, "sh"), filepath.Join(repoRoot, "install.sh"))
	command.Env = append(os.Environ(),
		"SUBROUTER_VERSION=0.1.52",
		"SUBROUTER_INSTALL_DIR="+installDir,
		"SUBROUTER_INSTALL_ALIASES=0",
		"SUBROUTER_DOWNLOAD_BASE=file://"+assetDir,
		"SUBROUTER_VERSION_FILE="+filepath.Join(blockedParent, "subrouter-version"),
	)
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("install.sh unexpectedly succeeded:\n%s", output)
	}
	got, err := os.ReadFile(installedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(previous) {
		t.Fatalf("failed install replaced binary with %q, want previous bytes", got)
	}

	markerDirectory := t.TempDir()
	command = exec.Command(mustLookPath(t, "sh"), filepath.Join(repoRoot, "install.sh"))
	command.Env = append(os.Environ(),
		"SUBROUTER_VERSION=0.1.52",
		"SUBROUTER_INSTALL_DIR="+installDir,
		"SUBROUTER_INSTALL_ALIASES=0",
		"SUBROUTER_DOWNLOAD_BASE=file://"+assetDir,
		"SUBROUTER_VERSION_FILE="+markerDirectory,
	)
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("install.sh accepted a directory as its version marker:\n%s", output)
	}
	got, err = os.ReadFile(installedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(previous) {
		t.Fatalf("directory marker install replaced binary with %q, want previous bytes", got)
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

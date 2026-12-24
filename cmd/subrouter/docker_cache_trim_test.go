package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The Docker test runner shares one Go build cache volume between runs, and
// Go deletes only entries unused for five days. deploy/docker/trim-go-cache.sh
// keeps it near a limit (ops/PATCHES.md §85). These tests run the script on
// folders shaped like a Go build cache, and run test.sh and sr-local-ci through
// a stand-in for docker, so none of them starts Docker.

const (
	trimDay      = "1440"
	notUsedFor   = 48 * time.Hour
	usedRecently = 3 * time.Hour
	// Go updates an entry's time only once it is an hour old, so an entry
	// whose time is 24.5 hours old may have been used 23.5 hours ago.
	maybeUsedToday = 24*time.Hour + 30*time.Minute
)

type cacheFile struct {
	path string
	size int
	age  time.Duration
}

func writeCacheFiles(t *testing.T, root string, files ...cacheFile) {
	t.Helper()
	for _, f := range files {
		path := filepath.Join(root, f.path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, f.size), 0o644); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-f.age)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
}

func cacheFilesLeft(t *testing.T, root string, files ...cacheFile) (left, gone []string) {
	t.Helper()
	for _, f := range files {
		if _, err := os.Lstat(filepath.Join(root, f.path)); err == nil {
			left = append(left, f.path)
		} else if errors.Is(err, os.ErrNotExist) {
			gone = append(gone, f.path)
		} else {
			t.Fatal(err)
		}
	}
	return left, gone
}

func requireCacheTrimTools(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the cache trim is a POSIX shell script")
	}
	for _, name := range []string{"sh", "find", "du", "awk", "cut"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is required for the cache trim", name)
		}
	}
}

type scriptRun struct {
	stdout, stderr string
	rc             int
}

func runScript(t *testing.T, env []string, name string, args ...string) scriptRun {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	run := scriptRun{stdout: stdout.String(), stderr: stderr.String()}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		run.rc = exit.ExitCode()
	case err != nil:
		t.Fatal(err)
	}
	return run
}

func trimScript() string {
	return filepath.Join("..", "..", "deploy", "docker", "trim-go-cache.sh")
}

func runCacheTrim(t *testing.T, dir, limitKiB, ageMinutes string) scriptRun {
	t.Helper()
	return runScript(t, nil, "sh", trimScript(), dir, limitKiB, ageMinutes)
}

func TestGoCacheTrimDeletesOnlyEntriesUnusedForADayOverItsLimit(t *testing.T) {
	requireCacheTrimTools(t)
	old := []cacheFile{
		{path: "go-build/0a/0a11-a", size: 4096, age: notUsedFor},
		{path: "go-build/0a/0a22-d", size: 1 << 20, age: notUsedFor},
	}
	kept := []cacheFile{
		{path: "go-build/README", size: 218, age: notUsedFor},
		{path: "go-build/trim.txt", size: 10, age: notUsedFor},
		{path: "go-build/ff/ff33-d", size: 1 << 20},
		{path: "go-build/3c/3c44-a", size: 4096, age: usedRecently},
		{path: "go-build/5e/5e45-d", size: 4096, age: maybeUsedToday},
		{path: "go-build/0a/0a55-notes", size: 100, age: notUsedFor},
		{path: "go-build/0a/deeper/0a66-d", size: 100, age: notUsedFor},
		{path: "go-build/fuzz/pkg/0a77-d", size: 100, age: notUsedFor},
		// Beside the cache, as the module volume is: never its business.
		{path: "mod/cache/download/0a/0a88-d", size: 100, age: notUsedFor},
		{path: "elsewhere/0b99-d", size: 100, age: notUsedFor},
	}
	for limitKiB, goes := range map[string]bool{"1": true, "1048576": false, "0": false} { // 0 turns it off
		root := t.TempDir()
		writeCacheFiles(t, root, append(append([]cacheFile{}, old...), kept...)...)
		// A folder link in the cache is not followed.
		if err := os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(root, "go-build", "0b")); err != nil {
			t.Fatal(err)
		}
		if run := runCacheTrim(t, filepath.Join(root, "go-build"), limitKiB, trimDay); run.rc != 0 || run.stderr != "" || (run.stdout != "") != goes {
			t.Fatalf("a limit of %s KiB: exit %d, stdout %q, stderr %q", limitKiB, run.rc, run.stdout, run.stderr)
		}
		if left, _ := cacheFilesLeft(t, root, old...); goes && len(left) != 0 || !goes && len(left) != len(old) {
			t.Fatalf("a limit of %s KiB leaves %v of the entries unused for two days", limitKiB, left)
		}
		if _, gone := cacheFilesLeft(t, root, kept...); len(gone) != 0 {
			t.Fatalf("a limit of %s KiB: the trim deleted what it must keep: %v", limitKiB, gone)
		}
	}
}

// fakeDocker puts deploy/docker/testdata/fake-docker.sh first on PATH as
// docker, and returns the env for it and the folder it keeps volumes in.
func fakeDocker(t *testing.T) (env []string, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fake, err := filepath.Abs(filepath.Join("..", "..", "deploy", "docker", "testdata", "fake-docker.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fake, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	return []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_DOCKER_DIR=" + dir,
	}, dir
}

// Both scripts that test in Docker trim their build cache before the tests, and
// a trim that fails stops nothing.
func TestDockerScriptsTrimTheirBuildCacheBeforeTheTests(t *testing.T) {
	requireCacheTrimTools(t)
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, script := range []struct {
		cache, modules string // its volumes
		tests          string // its call of docker for the tests
		command        func(dir string) []string
	}{
		{"subrouter-test-gobuild", "subrouter-test-gomod", "go test ./internal/proxy -run TestX", func(string) []string {
			return []string{"sh", filepath.Join(repo, "deploy", "docker", "test.sh"), "./internal/proxy", "-run", "TestX"}
		}},
		{"sr-local-ci-gocache/go-build", "sr-local-ci-gomod", "--in-container", func(dir string) []string {
			checkout := filepath.Join(dir, "checkout")
			if err := errors.Join(os.MkdirAll(filepath.Join(checkout, "cmd", "subrouter"), 0o755),
				os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module example.com/checkout\n\ngo 1.26.0\n"), 0o644)); err != nil {
				t.Fatal(err)
			}
			return []string{"bash", filepath.Join(repo, "ops", "bin", "sr-local-ci"), "--docker", "-C", checkout, "--out", filepath.Join(dir, "out")}
		}},
	} {
		for _, trimRC := range []string{"", "1"} {
			env, dir := fakeDocker(t)
			volumes := filepath.Join(dir, "volumes")
			old := cacheFile{path: script.cache + "/0a/0a11-d", size: 1 << 20, age: notUsedFor}
			kept := []cacheFile{{path: script.cache + "/ff/ff22-a", size: 4096, age: usedRecently}, {path: script.modules + "/0a/0a33-d", size: 1 << 20, age: notUsedFor}}
			writeCacheFiles(t, volumes, append(kept, old)...)
			command := script.command(dir)
			// 0.0001 GB is about 105 KB, under the one old entry.
			run := runScript(t, append(env, "SUBROUTER_TEST_CACHE_LIMIT_GB=0.0001", "FAKE_DOCKER_TRIM_RC="+trimRC), command[0], command[1:]...)
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			trim, tests := strings.Index(string(calls), "trim-go-cache.sh"), strings.Index(string(calls), script.tests)
			if run.rc != 0 || trim < 0 || tests < trim {
				t.Errorf("%s: exit %d, stderr %q; want the trim, then the tests, and docker was called with\n%s", command[1], run.rc, run.stderr, calls)
			}
			if left, _ := cacheFilesLeft(t, volumes, old); (len(left) == 0) != (trimRC == "") {
				t.Errorf("%s: a trim that ends with %q leaves %v of the old entries", command[1], trimRC, left)
			}
			if _, gone := cacheFilesLeft(t, volumes, kept...); len(gone) != 0 {
				t.Errorf("%s: the trim deleted %v", command[1], gone)
			}
		}
	}
}

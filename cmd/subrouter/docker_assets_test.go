package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/config"
)

func TestDockerfileBuildsAHealthCheckedNonRootRuntime(t *testing.T) {
	body := readRepositoryFile(t, "Dockerfile")
	for _, want := range []string{
		"AS build",
		"gcr.io/distroless/static-debian12:nonroot",
		"USER 65532:65532",
		"HEALTHCHECK",
		`["/usr/local/bin/subrouter", "probe"`,
		`ENTRYPOINT ["/usr/local/bin/subrouter"]`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("Dockerfile missing %q", want)
		}
	}
}

func TestDockerfileTestStageIsolatesEveryAgentConfigSurface(t *testing.T) {
	body := readRepositoryFile(t, "Dockerfile")
	for _, want := range []string{
		"FROM golang:1.26-bookworm AS test",
		"HOME=/home/agent",
		"CLAUDE_CONFIG_DIR=/home/agent/.claude",
		"CODEX_HOME=/home/agent/.codex",
		"SUBROUTER_STATE_DIR=/home/agent/.subrouter",
		"SUBROUTER_CLOUD_CONFIG=/home/agent/.config/subrouter/cloud.json",
		"SUBROUTER_DOCKER_TEST_HARNESS=1",
		// Without it the board page tests skip in the harness when node is gone.
		"SUBROUTER_TEST_REQUIRE_NODE=1",
		// The bare-image entrypoint must clear the same three HOME-derived
		// overrides test.sh clears, or the two entry points disagree and a
		// direct `docker run` buries the real baseline under spurious reds.
		`CMD ["env", "-u", "SUBROUTER_STATE_DIR", "-u", "SUBROUTER_CLOUD_CONFIG", "-u", "CODEX_HOME", "go", "test", "./..."]`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("Dockerfile test stage missing %q", want)
		}
	}
	// The default build target is the final stage, so the hardened distroless
	// runtime must stay last; the test stage may never become the default.
	lastFrom := ""
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "FROM ") {
			lastFrom = strings.TrimSpace(line)
		}
	}
	if !strings.Contains(lastFrom, "gcr.io/distroless/static-debian12:nonroot") {
		t.Fatalf("final Dockerfile stage = %q, want the distroless runtime", lastFrom)
	}
}

func TestDockerTestScriptRunsHermeticallyWithoutHostMounts(t *testing.T) {
	body := readRepositoryFile(t, filepath.Join("deploy", "docker", "test.sh"))
	for _, want := range []string{
		"set -eu",
		"docker build --target test",
		`:/src:ro"`,
		"gomod_volume=subrouter-test-gomod",
		"gobuild_volume=subrouter-test-gobuild",
		`:/go/pkg/mod"`,
		`:/root/.cache/go-build"`,
		"--network none",
		"--init",
		"SUBROUTER_TEST_NETWORK",
		"--self-check",
		"TestDockerHarnessCanaryResolvesEveryConfigSurfaceUnderTheAgentHome",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("deploy/docker/test.sh missing %q", want)
		}
	}
	// The whole point of the harness is that no host agent config can be
	// reached: the repository is the only bind mount, and it is read-only.
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "-v ") {
			continue
		}
		mount := strings.TrimSuffix(strings.TrimPrefix(trimmed, "-v "), " \\")
		switch {
		case strings.Contains(mount, ":/src:ro"),
			strings.HasPrefix(mount, `"${gomod_volume}`),
			strings.HasPrefix(mount, `"${gobuild_volume}`):
		default:
			t.Fatalf("test.sh mounts an unexpected volume %q; host paths must never be mounted", mount)
		}
		if strings.Contains(mount, "HOME") || strings.Contains(mount, "~") {
			t.Fatalf("test.sh mount %q references the host home", mount)
		}
	}
}

func TestDockerComposeDefinesHardenedLocalAndTeamModes(t *testing.T) {
	body := readRepositoryFile(t, filepath.Join("deploy", "docker", "compose.yaml"))
	for _, want := range []string{
		"subrouter-local:",
		"subrouter-team:",
		`profiles: ["local"]`,
		`profiles: ["team"]`,
		"read_only: true",
		"cap_drop:",
		"- ALL",
		"no-new-privileges:true",
		"pids_limit: 256",
		"mem_limit: 256m",
		"SUBROUTER_CLOUD_CONFIG: /run/secrets/team_cloud_config",
		`--cloud-base-url`,
		`${SUBROUTER_CLOUD_BASE_URL:-https://cmux.com}`,
		`--cloud-credential-source`,
		`team`,
		"${SUBROUTER_BIND_IP:-127.0.0.1}",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("compose.yaml missing %q", want)
		}
	}
}

// The daemon in a container reads config.json as everywhere: its address there, and a heap below the container's 256 MiB.
func TestDockerStateBeginsWithAConfigJSONThatServeTakes(t *testing.T) {
	want := config.Default()
	want.Listen, want.Memory = "0.0.0.0:31415", 192<<20
	read := func(name, text string) {
		t.Helper()
		stateDir := t.TempDir()
		putFile(t, config.PathIn(stateDir), text)
		if settings, problems, err := config.Read(stateDir); err != nil || len(problems) > 0 || !reflect.DeepEqual(settings, want) {
			t.Errorf("%s: %+v, %v, %v", name, settings, problems, err)
		}
	}
	_, line, _ := strings.Cut(readRepositoryFile(t, "Dockerfile"), "printf '")
	line, _, _ = strings.Cut(line, `\n' > /out/state/config.json`)
	read("the image", line)

	requireDockerScriptTools(t)
	secrets := filepath.Join(t.TempDir(), "secrets")
	initialize := func() ([]byte, error) {
		command := exec.Command("sh", filepath.Join("..", "..", "deploy", "docker", "init-state.sh"))
		command.Env = append(os.Environ(), "SUBROUTER_DOCKER_SECRET_DIR="+secrets)
		return command.CombinedOutput()
	}
	if said, err := initialize(); err != nil {
		t.Fatalf("init-state.sh: %v\n%s", err, said)
	}
	state := filepath.Join(filepath.Dir(secrets), "state")
	for _, profile := range []string{"local", "team"} {
		path := filepath.Join(state, profile, "config.json")
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		read(profile, string(text))
		for path, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700, secrets: 0o700} {
			if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != mode {
				t.Errorf("%s: %v, %v; want %o", path, info.Mode(), err, mode)
			}
		}
	}
	// Again, it leaves what a person set, and it follows no link.
	putFile(t, filepath.Join(state, "local", "config.json"), `{"turns":7}`)
	if said, err := initialize(); err != nil {
		t.Fatalf("a second init-state.sh: %v\n%s", err, said)
	}
	if text, _ := os.ReadFile(filepath.Join(state, "local", "config.json")); string(text) != `{"turns":7}` {
		t.Errorf("a second init-state.sh wrote %s", text)
	}
	if err := os.RemoveAll(secrets); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), secrets); err != nil {
		t.Fatal(err)
	}
	if said, err := initialize(); err == nil {
		t.Errorf("init-state.sh follows a link:\n%s", said)
	}
}

func TestProbeChecksHealthWithoutCredentials(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_subrouter/health" {
			t.Fatalf("path = %q, want health endpoint", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer healthy.Close()
	if err := run([]string{"probe", "--url", healthy.URL}); err != nil {
		t.Fatalf("healthy probe failed: %v", err)
	}

	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()
	if err := run([]string{"probe", "--url", unhealthy.URL}); err == nil {
		t.Fatal("unhealthy probe succeeded")
	}
}

func TestServeReadsControlTokensFromSecretFiles(t *testing.T) {
	for _, envName := range []string{
		"SUBROUTER_PROXY_TOKEN_FILE",
		"SUBROUTER_ADMIN_TOKEN_FILE",
		"SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE",
	} {
		t.Run(envName, func(t *testing.T) {
			resetOpenAICompatibleProviders(t)
			tempDir := t.TempDir()
			t.Setenv(envName, filepath.Join(tempDir, "missing-secret"))
			t.Setenv("SUBROUTER_STATE_DIR", tempDir)
			t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(tempDir, "cloud.json"))
			err := serve([]string{
				"--multi-tenant",
				"--fetch-usage=false",
				"--sr-switch-interval=0",
			})
			if err == nil || !strings.Contains(err.Error(), envName) {
				t.Fatalf("serve error = %v, want missing %s secret error", err, envName)
			}
		})
	}
}

func requireDockerScriptTools(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX deployment scripts are not runnable on Windows")
	}
	for _, name := range []string{"sh"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is required for this deployment-script test", name)
		}
	}
}

func readRepositoryFile(t *testing.T, relativePath string) string {
	t.Helper()
	path := filepath.Join("..", "..", relativePath)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

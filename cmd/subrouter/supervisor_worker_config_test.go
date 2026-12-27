package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type workerLaunchReport struct {
	Args []string `json:"args"`
	Env  string   `json:"env"`
}

// readWorkerLaunch asks the worker that serves how it was started. args are without what the supervisor puts first.
func readWorkerLaunch(t *testing.T, config supervisorConfig) (args []string, env string) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	response, err := client.Get("http://" + config.Addr + "/_subrouter/test-launch")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var report workerLaunchReport
	if err := json.NewDecoder(response.Body).Decode(&report); err != nil {
		t.Fatal(err)
	}
	if len(report.Args) < 3 || report.Args[0] != "serve" || report.Args[1] != "--addr" {
		t.Fatalf("the worker was started with %q", report.Args)
	}
	return report.Args[3:], report.Env
}

func writeWorkerConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Every generation re-reads the worker config, so a flag or env change reaches
// the next worker through a hot upgrade instead of a LaunchDaemon restart. A
// bad config must leave the serving worker in place.
func TestWorkerConfigIsReadForEveryGeneration(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_LAUNCH_ENV", "from-supervisor")
	config := testSupervisorConfig(t, claudeSocketTestDir(t))
	config.WorkerConfig, config.WorkerArgs = filepath.Join(t.TempDir(), "worker-config.json"), []string{"--argv-flag"}
	ts := startTestSupervisor(t, config)
	if args, env := readWorkerLaunch(t, config); !slices.Equal(args, []string{"--argv-flag"}) || env != "from-supervisor" {
		t.Fatalf("without the file the worker has %q and %q, want argv args and inherited env", args, env)
	}

	writeWorkerConfig(t, config.WorkerConfig, `{"args":["serve","--bedrock","--region","us-east-1"],"env":{"SUBROUTER_TEST_LAUNCH_ENV":"from-file"}}`)
	if err := ts.upgradeWith(nil); err != nil {
		t.Fatal(err)
	}
	waitForWorkers(t, config, 1)
	if args, env := readWorkerLaunch(t, config); !slices.Equal(args, []string{"--bedrock", "--region", "us-east-1"}) || env != "from-file" {
		t.Fatalf("with the file the worker has %q and %q", args, env)
	}

	before := ts.activeWorker()
	for name, body := range map[string]string{
		"syntax":        `{"args":[`,
		"missing args":  `{"env":{}}`,
		"unknown field": `{"args":[],"argz":[]}`,
		"worker addr":   `{"args":["--addr","127.0.0.1:1"]}`,
		"owned env":     `{"args":[],"env":{"SUBROUTER_SOCKETS":"private"}}`,
	} {
		writeWorkerConfig(t, config.WorkerConfig, body)
		if err := ts.upgradeWith(nil); err == nil || !strings.Contains(err.Error(), "worker config") || ts.activeWorker() != before {
			t.Errorf("%s: an upgrade with an invalid config = %v", name, err)
		}
	}
}

// systemd reloads with the arguments and the environment of the moment. Those of a worker that did not come up are forgotten, and the
// next one has what the last good one had.
func TestARefusedReloadLeavesNothingBehind(t *testing.T) {
	t.Setenv("SUBROUTER_TEST_LAUNCH_ENV", "before")
	config := testSupervisorConfig(t, claudeSocketTestDir(t))
	config.WorkerArgs = []string{"--before"}
	ts := startTestSupervisor(t, config)
	with := func(accounts, word string) *workerLaunch {
		return &workerLaunch{Args: []string{"--" + word}, Env: append(os.Environ(), "SUBROUTER_TEST_FAKE_WORKER_ACCOUNTS="+accounts, "SUBROUTER_TEST_LAUNCH_ENV="+word)}
	}
	next := func(want string) {
		t.Helper()
		if err := ts.upgradeWith(nil); err != nil {
			t.Fatal(err)
		}
		waitForWorkers(t, config, 1)
		if args, env := readWorkerLaunch(t, config); !slices.Equal(args, []string{"--" + want}) || env != want {
			t.Errorf("the next worker started with %q and %q, want %s", args, env, want)
		}
	}
	if err := ts.upgradeWith(with("0", "refused")); err == nil {
		t.Fatal("a worker without accounts was taken")
	}
	next("before")
	if err := ts.upgradeWith(with("1", "after")); err != nil {
		t.Fatal(err)
	}
	next("after")
}

// The first worker must never leave the port closed over a bad config file,
// so it falls back to the argv worker args.
func TestTheFirstWorkerFallsBackToArgvOnInvalidWorkerConfig(t *testing.T) {
	config := testSupervisorConfig(t, claudeSocketTestDir(t))
	config.WorkerConfig, config.WorkerArgs = filepath.Join(t.TempDir(), "worker-config.json"), []string{"--argv-flag"}
	writeWorkerConfig(t, config.WorkerConfig, `not json`)
	startTestSupervisor(t, config)
	if args, _ := readWorkerLaunch(t, config); !slices.Equal(args, []string{"--argv-flag"}) {
		t.Fatalf("fallback args = %q", args)
	}
}

func TestParseSupervisorConfigRequiresAbsoluteWorkerConfig(t *testing.T) {
	config, err := parseSupervisorConfig([]string{
		"--addr", "127.0.0.1:31415", "--control-socket", "/tmp/sup.sock",
		"--worker-bin", "/usr/local/bin/subrouter", "--worker-config", "relative.json",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateSupervisorConfig(config); err == nil || !strings.Contains(err.Error(), "worker-config must be an absolute path") {
		t.Fatalf("relative worker config validation = %v", err)
	}
}

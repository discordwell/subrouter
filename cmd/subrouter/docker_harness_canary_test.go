package main

import (
	"os"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/storepath"
)

// TestDockerHarnessCanaryResolvesEveryConfigSurfaceUnderTheAgentHome is the
// in-container isolation proof for the Docker test harness: every path that the
// runtime derives for an agent config surface lies under the throwaway home. It
// only runs when SUBROUTER_DOCKER_TEST_HARNESS=1, which the Dockerfile test
// stage bakes in; on a developer host it skips, because exercising real home
// resolution there is exactly what the harness exists to prevent.
// deploy/docker/test.sh --self-check runs this test by name with -v and fails
// when it reports anything other than PASS, so a silent skip inside the harness
// cannot hide.
func TestDockerHarnessCanaryResolvesEveryConfigSurfaceUnderTheAgentHome(t *testing.T) {
	if os.Getenv("SUBROUTER_DOCKER_TEST_HARNESS") != "1" {
		t.Skip("canary only runs inside the Docker test harness")
	}
	const agentHome = "/home/agent"
	// TestMain gives the process an empty HOME of its own (testenv.IsolateHome),
	// so check the one the container started it with. It clears the overrides of
	// the store folders too, so these are the fallbacks to HOME.
	if realHomeAtStartup != agentHome {
		t.Fatalf("HOME at startup = %q, want %q", realHomeAtStartup, agentHome)
	}
	t.Setenv("HOME", realHomeAtStartup)
	for name, find := range map[string]func() (string, error){
		"os.UserHomeDir()":           os.UserHomeDir,
		"storepath.StateDir()":       func() (string, error) { return storepath.StateDir(), nil },
		"broker.DefaultConfigPath()": broker.DefaultConfigPath,
		"defaultClaudeConfigDir()":   defaultClaudeConfigDir,
	} {
		if path, err := find(); err != nil || !strings.HasPrefix(path+"/", agentHome+"/") {
			t.Errorf("%s = %q (%v), want a path under %s", name, path, err, agentHome)
		}
	}
}

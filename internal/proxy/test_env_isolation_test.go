package proxy

import (
	"os"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/internal/testenv"
)

// Some tests here set HOME and then write the active Codex auth, which an
// exported CODEX_HOME would take instead (testenv.HomeOverrides). Others set no
// HOME and build an AccountRef, which lists the Claude store under it.
func TestMain(m *testing.M) {
	leaveOutTheOldWay()
	removeHome := testenv.IsolateHome()
	code := m.Run()
	removeHome()
	os.Exit(code)
}

func TestNoDevelopersHomeReachesATest(t *testing.T) {
	testenv.CheckHomeIsolated(t, func() (map[string]string, error) {
		return map[string]string{
			"storepath.StateDir()":            storepath.StateDir(),
			"accounts.DefaultCodexAuthPath()": accounts.DefaultCodexAuthPath(),
			"agentclaude.DefaultStore().Dir":  agentclaude.DefaultStore().Dir,
		}, nil
	})
}

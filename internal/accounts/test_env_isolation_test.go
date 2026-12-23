package accounts

import (
	"os"
	"testing"

	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/internal/testenv"
)

// Tests here set HOME and then write the active Codex auth, which an exported
// CODEX_HOME would take instead (testenv.HomeOverrides).
func TestMain(m *testing.M) {
	removeHome := testenv.IsolateHome()
	code := m.Run()
	removeHome()
	os.Exit(code)
}

func TestNoDevelopersHomeReachesATest(t *testing.T) {
	testenv.CheckHomeIsolated(t, func() (map[string]string, error) {
		return map[string]string{
			"storepath.StateDir()":   storepath.StateDir(),
			"DefaultCodexAuthPath()": DefaultCodexAuthPath(),
		}, nil
	})
}

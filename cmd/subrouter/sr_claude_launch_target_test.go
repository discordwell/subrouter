package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/agents/claude"
)

// launchTargetEnv points localBaseURL at a test daemon and clears the pin, so a
// test observes the launch decision rather than the developer's environment.
func launchTargetEnv(t *testing.T, local string) {
	t.Helper()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local)
	t.Setenv("SUBROUTER_DISABLE_FALLBACK", "")
}

func noopStarter() daemonStarter { return func() error { return nil } }

// deadServerURL is an address nothing listens on, standing in for an
// unreachable host.
func deadServerURL(t *testing.T) string {
	t.Helper()
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := dead.URL
	dead.Close()
	return url
}

// Upstream narrowed claudeLaunchesAgent to bare and `proxy` (f39439a). That
// merges without a conflict and sends `sr claude --flag` and `sr claude <name>`
// straight to a local profile, past the local daemon -- no PATCHES 15 spill,
// no PATCHES 16 peer fall-through. This drives srRunner.claude itself, because
// claudeLaunchTargetTo's own tests stay green through that revert.
func TestSRClaudeFlagAndProfileLaunchesGoThroughTheLocalPool(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "flag", args: []string{"--model", "opus"}},
		{name: "profile", args: []string{"work", "-p", "hi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(home, "state"))
			// Keyless, so cloudModeConfig resolves Local storage (PATCHES 17
			// C6) and no box is ever consulted.
			t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(home, "missing-cloud.json"))
			resetRemoteGateCache()
			t.Cleanup(resetRemoteGateCache)
			local := healthServer(t, http.StatusOK)
			launchTargetEnv(t, local.URL)
			if _, err := claude.DefaultStore().CreateProfile("work"); err != nil {
				t.Fatal(err)
			}

			binDir := filepath.Join(home, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			settingsCopy := filepath.Join(home, "launch-settings.json")
			script := "#!/bin/sh\nprevious=\nfor arg in \"$@\"; do\n  if [ \"$previous\" = --settings ]; then cat \"$arg\" > " +
				shellQuote(settingsCopy) + "; fi\n  previous=$arg\ndone\n"
			if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			runner := srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
			if err := runner.claude(context.Background(), tc.args); err != nil {
				t.Fatalf("sr claude %v: %v", tc.args, err)
			}
			body, err := os.ReadFile(settingsCopy)
			if err != nil {
				t.Fatalf("Claude was not launched with pool settings: %v", err)
			}
			var settings struct {
				Env map[string]string `json:"env"`
			}
			if err := json.Unmarshal(body, &settings); err != nil {
				t.Fatal(err)
			}
			if !sameEndpoint(settings.Env["ANTHROPIC_BASE_URL"], local.URL) {
				t.Fatalf("sr claude %v launched against %q, want the local daemon %q",
					tc.args, settings.Env["ANTHROPIC_BASE_URL"], local.URL)
			}
			if settings.Env["ANTHROPIC_CUSTOM_HEADERS"] != "X-Subrouter-Agent: claude" {
				t.Fatalf("pool launch lost the agent marker: %+v", settings.Env)
			}
		})
	}
}

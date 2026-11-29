package main

import (
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/proxy"
)

// PATCHES §115's kill switch reads exactly like §90's.
func TestSubagentOwnPlacementFromEnvironment(t *testing.T) {
	const name = "SUBROUTER_SUBAGENT_OWN_PLACEMENT"
	for _, c := range []struct {
		raw  []string
		want bool
	}{
		{[]string{"", "  ", "1", "true", "YES", "on"}, true},
		{[]string{"0", "false", "No", "OFF"}, false},
	} {
		for _, raw := range c.raw {
			t.Setenv(name, raw)
			if got, err := subagentOwnPlacementEnabled(); err != nil || got != c.want {
				t.Fatalf("%s=%q: got %v err %v, want %v", name, raw, got, err, c.want)
			}
		}
	}
	for _, raw := range []string{"2", "maybe", "disabled"} {
		t.Setenv(name, raw)
		if _, err := subagentOwnPlacementEnabled(); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s=%q accepted (err %v)", name, raw, err)
		}
	}
}

// serve sets §115's switch for the process, says once at startup when it is
// off and not at all when it is on, and refuses to start on a value it cannot
// read.
func TestServeSetsTheSubagentOwnPlacement(t *testing.T) {
	prev := proxy.SubagentOwnPlacement()
	t.Cleanup(func() { proxy.SetSubagentOwnPlacement(prev) })
	clearControlSecretEnv(t)
	dir := t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", dir)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", dir)
	args := []string{"--addr", "127.0.0.1:0", "--fetch-usage=false", "--sr-switch-interval=0"}
	const logLine = "subagent own placement disabled by SUBROUTER_SUBAGENT_OWN_PLACEMENT"

	for _, env := range []string{"", "0"} {
		t.Setenv("SUBROUTER_SUBAGENT_OWN_PLACEMENT", env)
		want := env == ""
		// The opposite of what serve should set, so a serve that never sets
		// the switch is red here.
		proxy.SetSubagentOwnPlacement(!want)
		log := captureDefaultLog(t)
		if err := serveMustReturn(t, args); err == nil || !strings.Contains(err.Error(), "cmux.com config") {
			t.Fatalf("env %q: serve returned %v, want the deliberate cloud-config failure", env, err)
		}
		if got := proxy.SubagentOwnPlacement(); got != want {
			t.Fatalf("env %q: serve left the subagent own placement %v, want %v", env, got, want)
		}
		wantLines := 0
		if !want {
			wantLines = 1
		}
		if got := strings.Count(log.String(), logLine); got != wantLines ||
			(!want && !strings.Contains(log.String(), "unset SUBROUTER_SUBAGENT_OWN_PLACEMENT and restart")) {
			t.Fatalf("env %q: startup logged %q %d times, want %d with the re-enable hint:\n%s", env, logLine, got, wantLines, log)
		}
	}

	t.Setenv("SUBROUTER_SUBAGENT_OWN_PLACEMENT", "disabled")
	if err := serveMustReturn(t, args); err == nil || !strings.Contains(err.Error(), "SUBROUTER_SUBAGENT_OWN_PLACEMENT") {
		t.Fatalf("serve with SUBROUTER_SUBAGENT_OWN_PLACEMENT=disabled returned %v, want a refusal naming it", err)
	}
}

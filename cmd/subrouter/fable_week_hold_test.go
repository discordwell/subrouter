package main

import (
	"strings"
	"testing"

	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §118's kill switch reads exactly like §115's.
func TestFableWeekHoldFromEnvironment(t *testing.T) {
	const name = "SUBROUTER_FABLE_WEEK_HOLD"
	for _, c := range []struct {
		raw  []string
		want bool
	}{
		{[]string{"", "  ", "1", "true", "YES", "on"}, true},
		{[]string{"0", "false", "No", "OFF"}, false},
	} {
		for _, raw := range c.raw {
			t.Setenv(name, raw)
			if got, err := fableWeekHoldEnabled(); err != nil || got != c.want {
				t.Fatalf("%s=%q: got %v err %v, want %v", name, raw, got, err, c.want)
			}
		}
	}
	for _, raw := range []string{"2", "maybe", "disabled"} {
		t.Setenv(name, raw)
		if _, err := fableWeekHoldEnabled(); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s=%q accepted (err %v)", name, raw, err)
		}
	}
}

// serve sets §118's switch for the process, says once at startup when it is
// off and not at all when it is on, and refuses to start on a value it cannot
// read.
func TestServeSetsTheFableWeekHold(t *testing.T) {
	prev := selectacct.FableWeekHoldOn()
	t.Cleanup(func() { selectacct.SetFableWeekHold(prev) })
	clearControlSecretEnv(t)
	dir := t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", dir)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", dir)
	args := []string{"--addr", "127.0.0.1:0", "--fetch-usage=false", "--sr-switch-interval=0"}
	const logLine = "fable week hold disabled by SUBROUTER_FABLE_WEEK_HOLD"

	for _, env := range []string{"", "0"} {
		t.Setenv("SUBROUTER_FABLE_WEEK_HOLD", env)
		want := env == ""
		// The opposite of what serve should set, so a serve that never sets
		// the switch is red here.
		selectacct.SetFableWeekHold(!want)
		log := captureDefaultLog(t)
		if err := serveMustReturn(t, args); err == nil || !strings.Contains(err.Error(), "cmux.com config") {
			t.Fatalf("env %q: serve returned %v, want the deliberate cloud-config failure", env, err)
		}
		if got := selectacct.FableWeekHoldOn(); got != want {
			t.Fatalf("env %q: serve left the Fable week hold %v, want %v", env, got, want)
		}
		wantLines := 0
		if !want {
			wantLines = 1
		}
		if got := strings.Count(log.String(), logLine); got != wantLines ||
			(!want && !strings.Contains(log.String(), "unset SUBROUTER_FABLE_WEEK_HOLD and restart")) {
			t.Fatalf("env %q: startup logged %q %d times, want %d with the re-enable hint:\n%s", env, logLine, got, wantLines, log)
		}
	}

	t.Setenv("SUBROUTER_FABLE_WEEK_HOLD", "disabled")
	if err := serveMustReturn(t, args); err == nil || !strings.Contains(err.Error(), "SUBROUTER_FABLE_WEEK_HOLD") {
		t.Fatalf("serve with SUBROUTER_FABLE_WEEK_HOLD=disabled returned %v, want a refusal naming it", err)
	}
}

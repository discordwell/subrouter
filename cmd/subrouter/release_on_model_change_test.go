package main

import (
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/proxy"
)

// PATCHES §114's switch reads like §86's: unset is on, only an explicit
// 0/false/no/off turns it off, and any other value stops the daemon.
func TestReleaseOnModelChangeFromEnvironment(t *testing.T) {
	const name = "SUBROUTER_RELEASE_ON_MODEL_CHANGE"
	for _, c := range []struct {
		raw  []string
		want bool
	}{
		{[]string{"", "  ", "1", "true", "YES", "on"}, true},
		{[]string{"0", "false", "No", "OFF"}, false},
	} {
		for _, raw := range c.raw {
			t.Setenv(name, raw)
			if got, err := releaseOnModelChangeEnabled(); err != nil || got != c.want {
				t.Fatalf("%s=%q: got %v err %v, want %v", name, raw, got, err, c.want)
			}
		}
	}
	for _, raw := range []string{"2", "maybe", "disabled"} {
		t.Setenv(name, raw)
		if _, err := releaseOnModelChangeEnabled(); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s=%q accepted (err %v)", name, raw, err)
		}
	}
}

// serve sets the switch for the process, says so once at startup when it is
// off, and refuses to start on a value it cannot read.
func TestServeSetsTheReleaseOnModelChange(t *testing.T) {
	const name = "SUBROUTER_RELEASE_ON_MODEL_CHANGE"
	prev := proxy.ReleaseOnModelChange()
	t.Cleanup(func() { proxy.SetReleaseOnModelChange(prev) })
	clearControlSecretEnv(t)
	dir := t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", dir)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", dir)
	args := []string{"--addr", "127.0.0.1:0", "--fetch-usage=false", "--sr-switch-interval=0"}
	const logLine = "release on main model change disabled by " + name

	for _, env := range []string{"", "0"} {
		t.Setenv(name, env)
		want := env == ""
		// The opposite of what serve should set, so a serve that never sets
		// the switch is red here.
		proxy.SetReleaseOnModelChange(!want)
		log := captureDefaultLog(t)
		if err := serveMustReturn(t, args); err == nil || !strings.Contains(err.Error(), "cmux.com config") {
			t.Fatalf("env %q: serve returned %v, want the deliberate cloud-config failure", env, err)
		}
		if got := proxy.ReleaseOnModelChange(); got != want {
			t.Fatalf("env %q: serve left the release %v, want %v", env, got, want)
		}
		wantLines := map[bool]int{false: 1}[want]
		if got := strings.Count(log.String(), logLine); got != wantLines ||
			(!want && !strings.Contains(log.String(), "unset "+name+" and restart")) {
			t.Fatalf("env %q: startup logged %q %d times, want %d with the re-enable hint:\n%s", env, logLine, got, wantLines, log)
		}
	}

	t.Setenv(name, "disabled")
	if err := serveMustReturn(t, args); err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("serve with %s=disabled returned %v, want a refusal naming it", name, err)
	}
}

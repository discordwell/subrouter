package main

import (
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/proxy"
)

// serveUntilTheCloudConfig runs serve up to a config path that is a folder, and returns what it logged. Everything that serve
// sets for the process is set by then.
func serveUntilTheCloudConfig(t *testing.T, args ...string) string {
	t.Helper()
	clearControlSecretEnv(t)
	dir := t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", dir)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", dir)
	log := captureDefaultLog(t)
	err := serveMustReturn(t, append([]string{"--addr", "127.0.0.1:0", "--fetch-usage=false", "--sr-switch-interval=0"}, args...))
	if err == nil || !strings.Contains(err.Error(), "cmux.com config") {
		t.Fatalf("serve returned %v, want the deliberate cloud-config failure", err)
	}
	return log.String()
}

// Three rules are off until serve turns them on, whatever an older setting says.
func TestServeTurnsOnTheRulesThatHadASwitch(t *testing.T) {
	budget, loading, worth := proxy.BudgetRouting(), proxy.ResetLoading(), proxy.AutoResetWorth()
	t.Cleanup(func() {
		proxy.SetBudgetRouting(budget)
		proxy.SetResetLoading(loading)
		proxy.SetAutoResetWorth(worth)
	})
	proxy.SetBudgetRouting(false)
	proxy.SetResetLoading(false)
	proxy.SetAutoResetWorth(false)
	t.Setenv("SUBROUTER_BUDGET_ROUTING", "0")
	serveUntilTheCloudConfig(t)
	if !proxy.BudgetRouting() || !proxy.ResetLoading() || !proxy.AutoResetWorth() {
		t.Fatalf("budget %v, loading %v, worth %v; want all three on", proxy.BudgetRouting(), proxy.ResetLoading(), proxy.AutoResetWorth())
	}
}

// A setting from before must not stop the daemon: serve names it and starts.
func TestServeStartsOnSettingsThatItNoLongerReads(t *testing.T) {
	t.Setenv("SUBROUTER_HOLD_DEADLINE", "not a duration")
	t.Setenv("SUBROUTER_FABLE_CHOICES", "900")
	log := serveUntilTheCloudConfig(t, "--hold-max-bytes", "64MiB", "--reset-credit-autospend=spend", "--allow-unauthenticated-admin")
	for _, name := range []string{"SUBROUTER_HOLD_DEADLINE", "SUBROUTER_FABLE_CHOICES", "--hold-max-bytes", "--reset-credit-autospend", "--allow-unauthenticated-admin"} {
		if !strings.Contains(log, name) {
			t.Errorf("the start does not name %s:\n%s", name, log)
		}
	}
	for _, value := range []string{"not a duration", "900", "64MiB"} {
		if strings.Contains(log, value) {
			t.Errorf("the start prints the value %q of a setting", value)
		}
	}
	if log := serveUntilTheCloudConfig(t); !strings.Contains(log, "SUBROUTER_HOLD_DEADLINE") || strings.Contains(log, "--hold-max-bytes") {
		t.Errorf("without the flags the start says:\n%s", log)
	}
}

// PATCHES §93.1: SUBROUTER_AUTO_RESET unset or shadow is shadow, 0 is off, 1 is real, and serve refuses any other value. The
// owner's under-1-percent condition is on in each.
func TestServeSetsTheAutoReset(t *testing.T) {
	mode, nearEmpty := proxy.AutoReset()
	t.Cleanup(func() { proxy.SetAutoReset(mode, nearEmpty) })
	for raw, want := range map[string]proxy.AutoResetMode{
		"": proxy.AutoResetShadow, "shadow": proxy.AutoResetShadow, "0": proxy.AutoResetOff, "1": proxy.AutoResetReal,
	} {
		t.Setenv("SUBROUTER_AUTO_RESET", raw)
		proxy.SetAutoReset(proxy.AutoResetMode(-1), false)
		serveUntilTheCloudConfig(t)
		if got, nearEmpty := proxy.AutoReset(); got != want || !nearEmpty {
			t.Errorf("SUBROUTER_AUTO_RESET=%q: mode %v, condition %v; want %v with the condition on", raw, got, nearEmpty, want)
		}
	}
	for _, raw := range []string{"2", "true", "on", "off", "Shadow", "real"} {
		t.Setenv("SUBROUTER_AUTO_RESET", raw)
		if _, err := (&worker{}).oldForTest(t); err == nil || !strings.Contains(err.Error(), "SUBROUTER_AUTO_RESET") {
			t.Errorf("SUBROUTER_AUTO_RESET=%q accepted (err %v)", raw, err)
		}
	}
}

// PATCHES §90: unset is on, 0/false/no/off is off, and serve refuses any other value.
func TestServeSetsTheSelfStartWeek(t *testing.T) {
	on := proxy.SelfStartWeek()
	t.Cleanup(func() { proxy.SetSelfStartWeek(on) })
	for raw, want := range map[string]bool{"": true, "1": true, "YES": true, "0": false, "No": false, "OFF": false} {
		t.Setenv("SUBROUTER_SELF_START_WEEK", raw)
		proxy.SetSelfStartWeek(!want)
		serveUntilTheCloudConfig(t)
		if got := proxy.SelfStartWeek(); got != want {
			t.Errorf("SUBROUTER_SELF_START_WEEK=%q: %v, want %v", raw, got, want)
		}
	}
	for _, raw := range []string{"2", "maybe", "disabled"} {
		t.Setenv("SUBROUTER_SELF_START_WEEK", raw)
		if _, err := (&worker{}).oldForTest(t); err == nil || !strings.Contains(err.Error(), "SUBROUTER_SELF_START_WEEK") {
			t.Errorf("SUBROUTER_SELF_START_WEEK=%q accepted (err %v)", raw, err)
		}
	}
}

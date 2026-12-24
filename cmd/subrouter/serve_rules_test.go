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
	err := serveMustReturn(t, append([]string{"--fetch-usage=false", "--sr-switch-interval=0"}, args...))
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

// A machine whose config.json says nothing of it claims no reset, only notes what it would claim (PATCHES §93.1), under the owner's
// under-1-percent condition too, and starts no Codex week (§90).
func TestServeClaimsAndStartsNothingUnasked(t *testing.T) {
	restoreRules(t)
	proxy.SetAutoReset(proxy.AutoResetReal, false)
	proxy.SetSelfStartWeek(true)
	serveUntilTheCloudConfig(t)
	if mode, nearEmpty := proxy.AutoReset(); mode != proxy.AutoResetShadow || !nearEmpty || proxy.SelfStartWeek() {
		t.Errorf("mode %v, condition %v, weeks %v", mode, nearEmpty, proxy.SelfStartWeek())
	}
}

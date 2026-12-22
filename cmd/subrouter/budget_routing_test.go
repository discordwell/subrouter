package main

import (
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/proxy"
)

// serve ranks new sessions on budget unless it is told not to, says so once
// when it is, and refuses to start on a value it cannot read.
func TestServeRanksOnBudgetByDefault(t *testing.T) {
	const name = "SUBROUTER_BUDGET_ROUTING"
	prev := proxy.BudgetRouting()
	t.Cleanup(func() { proxy.SetBudgetRouting(prev) })
	clearControlSecretEnv(t)
	dir := t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", dir)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", dir)
	args := []string{"--addr", "127.0.0.1:0", "--fetch-usage=false", "--sr-switch-interval=0"}
	for env, want := range map[string]bool{"": true, "1": true, "on": true, "0": false, "off": false} {
		t.Setenv(name, env)
		proxy.SetBudgetRouting(!want)
		log := captureDefaultLog(t)
		if err := serveMustReturn(t, args); err == nil || !strings.Contains(err.Error(), "cmux.com config") {
			t.Fatalf("%s=%q: serve returned %v, want the deliberate cloud-config failure", name, env, err)
		}
		if got := proxy.BudgetRouting(); got != want {
			t.Errorf("%s=%q: ranking on budget is %v, want %v", name, env, got, want)
		}
		if got := strings.Contains(log.String(), "unset "+name+" and restart"); got == want {
			t.Errorf("%s=%q: says how to turn it back on: %v", name, env, got)
		}
	}
	t.Setenv(name, "maybe")
	if err := serveMustReturn(t, args); err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("serve with %s=maybe returned %v, want a refusal naming it", name, err)
	}
}

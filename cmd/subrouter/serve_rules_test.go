package main

import (
	"strings"
	"testing"
	"time"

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

// The rule on what a claim is worth is off until serve turns it on.
func TestServeTurnsOnTheRuleThatHadASwitch(t *testing.T) {
	worth := proxy.AutoResetWorth()
	t.Cleanup(func() { proxy.SetAutoResetWorth(worth) })
	proxy.SetAutoResetWorth(false)
	serveUntilTheCloudConfig(t)
	if !proxy.AutoResetWorth() {
		t.Fatal("a claim is not weighed")
	}
}

// A service file names the flags of the build that wrote it. What this one does not know must neither stop the daemon nor hide the
// flags behind it, and its value is not said.
func TestServeStartsOnFlagsThatItDoesNotKnow(t *testing.T) {
	clearControlSecretEnv(t)
	log := captureDefaultLog(t)
	w := &worker{}
	if err := w.readFlags(strings.Fields("--hold-max-bytes 64MiB --no-such-flag=spend --allow-unauthenticated-admin --fetch-usage false --shutdown-timeout 7s")); err != nil {
		t.Fatal(err)
	}
	if *w.shutdownTimeout != 7*time.Second {
		t.Error("the last flag does not count")
	}
	said := strings.Join(w.notKnown(), " ")
	for _, name := range []string{"--hold-max-bytes", "--no-such-flag", "--allow-unauthenticated-admin", "behind --fetch-usage"} {
		if !strings.Contains(said, name) {
			t.Errorf("the start does not name %s: %s", name, said)
		}
	}
	if strings.Contains(said+log.String(), "64MiB") {
		t.Errorf("the start prints a value: %s", said)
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
	// Upstream's flag asks for it too, and in its other two ways not.
	for value, want := range map[string]proxy.AutoResetMode{"off": proxy.AutoResetShadow, "warn": proxy.AutoResetShadow, "spend": proxy.AutoResetReal} {
		log := serveUntilTheCloudConfig(t, "--reset-credit-autospend", value)
		if mode, _ := proxy.AutoReset(); mode != want || strings.Contains(log, "autospend") {
			t.Errorf("--reset-credit-autospend %s: mode %v, want %v, and the start says\n%s", value, mode, want, log)
		}
	}
}

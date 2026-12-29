package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
)

// fakeController records lifecycle calls without touching launchd or systemd.
type fakeController struct {
	service
	present    bool
	stopped    bool
	removed    bool
	stopErr    error
	restartErr error
	removeEr   error
}

func (c *fakeController) start() error    { return nil }
func (c *fakeController) stop() error     { c.stopped = true; return c.stopErr }
func (c *fakeController) restart() error  { return c.restartErr }
func (c *fakeController) installed() bool { return c.present }
func (c *fakeController) remove() error   { c.removed = true; return c.removeEr }
func (c *fakeController) describe() string {
	return "fake.daemon"
}

func emptyStore(t *testing.T) accounts.CodexStore {
	t.Helper()
	return accounts.CodexStore{Dir: t.TempDir()}
}

// isolateCloudConfig keeps a test that runs `sr doctor` off this host's cloud
// config. It also keeps it off what the doctor's Claude settings check reads
// (isolateDoctorClaudeSettings), since every caller runs the doctor or its
// neighbours.
func isolateCloudConfig(t *testing.T) {
	t.Helper()
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(t.TempDir(), "cloud.json"))
	isolateDoctorClaudeSettings(t)
}

// isolateDoctorClaudeSettings points the doctor's Claude settings check at an
// empty config dir and a Tailscale CLI that does not exist. Without it a bare
// `go test` reads this host's ~/.claude/settings.json and, for a tailnet URL
// in it, asks this host's DNS and runs its `tailscale status --json` (§36.4).
func isolateDoctorClaudeSettings(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(tailscaleBinaryEnv, filepath.Join(t.TempDir(), "no-tailscale"))
}

func TestCleanupWithoutYesOnlyPrintsPlan(t *testing.T) {
	controller := &fakeController{present: true}
	var out bytes.Buffer
	if err := runCleanupWith(controller, false, emptyStore(t), false, false, &out); err != nil {
		t.Fatal(err)
	}
	if controller.removed || controller.stopped {
		t.Fatal("cleanup acted without --yes")
	}
	if !strings.Contains(out.String(), "--yes") {
		t.Fatalf("plan should tell the user how to proceed, got %q", out.String())
	}
	if err := runCleanupWith(controller, false, emptyStore(t), true, false, &out); err != nil || !controller.stopped || !controller.removed {
		t.Fatalf("with --yes: %v, stopped=%v removed=%v", err, controller.stopped, controller.removed)
	}
}

// One login of any provider is a pool, and a machine with none can serve nobody (2026-12-29: doctor failed for ever on one with Claude
// logins alone).
func TestDoctorPassesWithOneLoginOfWhateverProvider(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T){
		"nothing":      func(*testing.T) {},
		"a Claude one": func(t *testing.T) { plantLocalClaudeProfile(t, "work") },
		"another key": func(t *testing.T) {
			if _, _, err := accounts.DefaultCodexStore().AddProviderAPIKey(accounts.ProviderOpenRouter, "work", "sk-or-made-up-0123456789"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ownHome(t)
			isolateCloudConfig(t)
			t.Setenv("SUBROUTER_LOCAL_BASE_URL", healthServer(t, http.StatusOK).URL+"/v1")
			plant(t)
			var out bytes.Buffer
			if err := runDoctorWith(t.Context(), &fakeController{present: true}, nil, accounts.DefaultCodexStore(), &out); (err != nil) != (name == "nothing") {
				t.Errorf("doctor ends with %v:\n%s", err, &out)
			}
		})
	}
}

func TestCleanupPreservesCredentialsUnlessPurge(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateRoot := t.TempDir()
	store := accounts.CodexStore{
		Dir: filepath.Join(stateRoot, "codex", "accounts"),
	}
	cloudConfigPath := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", cloudConfigPath)
	if err := os.WriteFile(
		cloudConfigPath,
		[]byte(`{"version":1,"baseUrl":"https://cmux.com"}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(home, ".subrouter", "config.json"), `{"token":"own-token","boxes":[{"name":"one","address":"https://203.0.113.5:31416","token":"srk_turns","admin_token":"srk_admin"}]}`)
	if err := config.KeepGood(filepath.Join(home, ".subrouter")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (accesstoken.Store{Path: accesstoken.PathIn(filepath.Join(home, ".subrouter"))}).Mint("me", accesstoken.RoleAdmin, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(store.StoreDir(), "accounts.json")
	if err := os.MkdirAll(store.StoreDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyMarker := filepath.Join(home, ".codex-accounts", "accounts", "legacy.json")
	if err := os.MkdirAll(filepath.Dir(legacyMarker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyMarker, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, login := range []string{"grok/oauth.json", "kimi/work/credentials.json", "qwen-console/a.json"} {
		putFile(t, filepath.Join(home, ".subrouter", login), "{}")
	}

	var out bytes.Buffer
	if err := runCleanupWith(&fakeController{present: true}, false, store, true, false, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("credentials removed without --purge: %v", err)
	}
	if _, err := os.Stat(legacyMarker); err != nil {
		t.Fatalf("legacy credentials removed without --purge: %v", err)
	}
	if settings, _, err := config.Read(filepath.Join(home, ".subrouter")); err != nil || settings.Token == "" {
		t.Fatalf("the settings are gone without --purge: %v", err)
	}
	out.Reset()

	if err := runCleanupWith(&fakeController{present: true}, false, store, true, true, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("--purge should have deleted the store, stat err = %v", err)
	}
	if _, err := os.Stat(cloudConfigPath); !os.IsNotExist(err) {
		t.Fatalf("--purge should have deleted the cloud session, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex-accounts")); !os.IsNotExist(err) {
		t.Fatalf("--purge should have deleted legacy credentials, stat err = %v", err)
	}
	// Nothing of it stays on a machine that somebody gives away, a login of whatever provider least of all, and what the boxes gave it is
	// good there until they revoke it.
	if left, err := os.ReadDir(filepath.Join(home, ".subrouter")); !os.IsNotExist(err) {
		t.Errorf("--purge leaves %v (%v)", left, err)
	}
	if said := out.String(); !strings.Contains(said, "one") || !strings.Contains(said, "token revoke") || strings.Contains(said, "srk_") {
		t.Errorf("--purge does not say that the tokens of the box stay good there:\n%s", said)
	}
}

func TestCleanupPurgeWarnsWhenLegacySessionCannotBeRevoked(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)
	if err := broker.SaveConfig(configPath, broker.Config{
		BaseURL: "https://cmux.com", AccessToken: "access",
		RefreshToken: "refresh", TeamID: "team-a",
		CredentialSource: broker.CredentialSourceTeam,
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runCleanupWith(
		&fakeController{},
		false,
		accounts.CodexStore{Dir: filepath.Join(home, "state", "accounts")},
		true,
		true,
		&out,
	); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "legacy session cannot be revoked") {
		t.Fatalf("missing legacy revocation warning:\n%s", out.String())
	}
}

func TestDoctorFailsProviderEgressWhenLocalDaemonIsDown(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)
	if err := broker.SaveConfig(configPath, broker.Config{
		CredentialSource: broker.CredentialSourceLocal,
	}); err != nil {
		t.Fatal(err)
	}
	isolateDoctorClaudeSettings(t)
	dead := healthServer(t, http.StatusServiceUnavailable)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", dead.URL+"/v1")

	var out bytes.Buffer
	_ = runDoctorWith(
		context.Background(),
		&fakeController{present: true},
		nil,
		emptyStore(t),
		&out,
	)
	if !strings.Contains(out.String(), "FAIL  provider egress") {
		t.Fatalf(
			"provider egress did not fail with the local daemon:\n%s",
			out.String(),
		)
	}
}

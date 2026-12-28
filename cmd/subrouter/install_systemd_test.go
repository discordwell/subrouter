package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	configfile "github.com/discordwell/subrouter/internal/config"
)

func TestSystemdUnitUsesServerDefaults(t *testing.T) {
	config := systemdConfig{
		ServiceName:      defaultSystemdServiceName,
		User:             "subrouter",
		Group:            "subrouter",
		Home:             "/var/lib/subrouter",
		Addr:             "0.0.0.0:31415",
		InstallPath:      "/usr/local/bin/subrouter",
		SessionsPath:     "/var/lib/subrouter/sessions.json",
		SRSwitchInterval: "10m",
	}
	unit, err := systemdUnit(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Requires=subrouter.socket",
		"After=network-online.target subrouter.socket",
		"Sockets=subrouter.socket",
		"User=subrouter",
		"Group=subrouter",
		"WorkingDirectory=/var/lib/subrouter",
		"Environment=HOME=/var/lib/subrouter",
		"EnvironmentFile=-/etc/default/subrouter",
		"ExecStart=/usr/local/bin/subrouter supervise --control-socket /var/lib/subrouter/supervisor.sock",
		"$SUBROUTER_TRANSCRIPT_ARGS",
		"--sr-switch-interval ${SUBROUTER_SR_SWITCH_INTERVAL}",
		"TimeoutStopSec=10min",
		"StartLimitIntervalSec=0", // or five failed starts in a minute leave the machine without a daemon
		"KillMode=mixed",
		"MemorySwapMax=0", // people's chats are in its memory (the owner, 2026-12-23: in no file)
		"ReadWritePaths=/var/lib/subrouter /var/log/subrouter",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit)
		}
	}
}

func TestSystemdSocketUsesConfiguredAddress(t *testing.T) {
	config := systemdConfig{
		ServiceName: defaultSystemdServiceName,
		Addr:        "0.0.0.0:31415",
	}
	socketUnit, err := systemdSocket(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ListenStream=0.0.0.0:31415",
		"NoDelay=true",
		"Service=subrouter.service",
		"WantedBy=sockets.target",
	} {
		if !strings.Contains(socketUnit, want) {
			t.Fatalf("socket unit missing %q:\n%s", want, socketUnit)
		}
	}
}

// The box binds its tailnet address, which does not exist when sockets.target
// starts at boot. Without FreeBind the bind fails with EADDRNOTAVAIL, the
// socket and the service that Requires= it both fail, and systemd never
// retries: a rebooted box stays down. Ordering the socket After=tailscaled is
// an ordering cycle with the socket's default dependencies, so it must not be
// the fix. PATCHES section 37.
func TestSystemdSocketBindsTheTailnetAddressBeforeItExists(t *testing.T) {
	socketUnit, err := systemdSocket(systemdConfig{ServiceName: defaultSystemdServiceName, Addr: "100.64.0.1:31415"})
	if err != nil {
		t.Fatal(err)
	}
	section := socketUnit[strings.Index(socketUnit, "[Socket]"):]
	section = section[:strings.Index(section, "[Install]")]
	if !strings.Contains(section, "\nFreeBind=true\n") {
		t.Fatalf("socket unit binds without FreeBind, so it fails at boot before tailscale0 has its address:\n%s", socketUnit)
	}
	if strings.Contains(socketUnit, "tailscaled") {
		t.Fatalf("socket unit orders itself on tailscaled, a cycle with sockets.target:\n%s", socketUnit)
	}
}

func TestSystemdDefaultsEscapesExtraArgs(t *testing.T) {
	config := systemdConfig{
		Addr:             "0.0.0.0:31415",
		Home:             "/var/lib/subrouter",
		SessionsPath:     "/var/lib/subrouter/sessions.json",
		TranscriptsDir:   "/var/lib/subrouter/transcripts",
		SRSwitchInterval: "10m",
		ExtraArgs:        "--transcript-gcs-uri=gs://bucket/prefix --fetch-usage=false",
	}
	defaults := systemdDefaults(config)
	if !strings.Contains(defaults, "SUBROUTER_STATE_DIR=/var/lib/subrouter") {
		t.Fatalf("defaults missing state dir:\n%s", defaults)
	}
	if !strings.Contains(defaults, "SUBROUTER_SR_SWITCH_INTERVAL=10m") {
		t.Fatalf("defaults missing sr switch interval:\n%s", defaults)
	}
	if !strings.Contains(defaults, `SUBROUTER_TRANSCRIPT_ARGS="--transcripts=/var/lib/subrouter/transcripts"`) {
		t.Fatalf("defaults missing transcript args:\n%s", defaults)
	}
	if !strings.Contains(defaults, `SUBROUTER_EXTRA_ARGS="--transcript-gcs-uri=gs://bucket/prefix --fetch-usage=false"`) {
		t.Fatalf("defaults did not quote extra args:\n%s", defaults)
	}
}

func TestSystemdDefaultsRoundTripQuotedEnvironmentValues(t *testing.T) {
	config := systemdConfig{
		Addr:             "0.0.0.0:31415",
		Home:             "/var/lib/subrouter",
		SessionsPath:     "/var/lib/subrouter/sessions.json",
		SRSwitchInterval: "10m",
		ExtraArgs:        `--label="quoted value" --path=C:\\subrouter`,
	}
	path := filepath.Join(t.TempDir(), "subrouter")
	if err := os.WriteFile(path, []byte(systemdDefaults(config)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readDefaultValue(path, "SUBROUTER_EXTRA_ARGS"); got != config.ExtraArgs {
		t.Fatalf("extra args = %q, want %q", got, config.ExtraArgs)
	}
}

func TestWriteSystemdDefaultsFileTightensExistingPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subrouter")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(path, []byte("SUBROUTER_ADMIN_TOKEN=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("defaults mode = %o, want 600", got)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "SUBROUTER_ADMIN_TOKEN=secret\n" {
		t.Fatalf("defaults body = %q", body)
	}
}

func TestSystemdDefaultsDisableTranscriptsByDefault(t *testing.T) {
	config := systemdConfig{
		Addr:             "0.0.0.0:31415",
		Home:             "/var/lib/subrouter",
		SessionsPath:     "/var/lib/subrouter/sessions.json",
		SRSwitchInterval: "10m",
	}
	defaults := systemdDefaults(config)
	if !strings.Contains(defaults, "SUBROUTER_TRANSCRIPTS=\n") {
		t.Fatalf("defaults should leave transcript dir empty:\n%s", defaults)
	}
	if !strings.Contains(defaults, `SUBROUTER_TRANSCRIPT_ARGS=""`) {
		t.Fatalf("defaults should leave transcript args empty:\n%s", defaults)
	}
}

func TestApplyExistingSystemdDefaultsPreservesTranscriptsDir(t *testing.T) {
	// Reproduces the crash-loop: a re-install with no --transcripts flag must
	// not drop SUBROUTER_TRANSCRIPTS while keeping --transcript-gcs-uri in
	// SUBROUTER_EXTRA_ARGS, since serve rejects that combination at startup.
	path := filepath.Join(t.TempDir(), "subrouter")
	existing := strings.Join([]string{
		"SUBROUTER_ADDR=0.0.0.0:31415",
		"SUBROUTER_TRANSCRIPTS=/var/lib/subrouter/transcripts",
		`SUBROUTER_TRANSCRIPT_ARGS="--transcripts=/var/lib/subrouter/transcripts"`,
		`SUBROUTER_EXTRA_ARGS="--transcript-gcs-uri=gs://bucket/prefix --transcript-gcs-sync-interval=5m"`,
		"",
	}, "\n")
	if err := os.WriteFile(path, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	config := systemdConfig{
		Addr:             "0.0.0.0:31415",
		Home:             "/var/lib/subrouter",
		SessionsPath:     "/var/lib/subrouter/sessions.json",
		SRSwitchInterval: "10m",
	}
	applyExistingSystemdDefaults(&config, path)

	if config.TranscriptsDir != "/var/lib/subrouter/transcripts" {
		t.Fatalf("transcripts dir = %q, want preserved /var/lib/subrouter/transcripts", config.TranscriptsDir)
	}
	if !strings.Contains(config.ExtraArgs, "--transcript-gcs-uri=gs://bucket/prefix") {
		t.Fatalf("extra args = %q, want preserved gcs uri", config.ExtraArgs)
	}

	defaults := systemdDefaults(config)
	if !strings.Contains(defaults, `SUBROUTER_TRANSCRIPT_ARGS="--transcripts=/var/lib/subrouter/transcripts"`) {
		t.Fatalf("regenerated defaults dropped transcripts, would crash-loop:\n%s", defaults)
	}
}

func TestReadDefaultValueUnquotesEnvFileValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subrouter")
	if err := os.WriteFile(path, []byte("SUBROUTER_EXTRA_ARGS=\"--transcript-gcs-uri=gs://bucket/prefix --fetch-usage=false\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := readDefaultValue(path, "SUBROUTER_EXTRA_ARGS")
	want := "--transcript-gcs-uri=gs://bucket/prefix --fetch-usage=false"
	if got != want {
		t.Fatalf("extra args = %q, want %q", got, want)
	}
}

func TestUserSystemdRefusesExistingSystemService(t *testing.T) {
	dir := t.TempDir()
	unitPath := filepath.Join(dir, "subrouter.service")
	socketPath := filepath.Join(dir, "subrouter.socket")
	if err := refuseSystemSystemdConflict(unitPath, socketPath); err != nil {
		t.Fatalf("missing system service reported a conflict: %v", err)
	}
	if err := os.WriteFile(socketPath, []byte("[Socket]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := refuseSystemSystemdConflict(unitPath, socketPath)
	if err == nil ||
		!strings.Contains(err.Error(), "system-wide") ||
		!strings.Contains(err.Error(), "systemctl disable --now") {
		t.Fatalf("conflict error = %v", err)
	}
}

// Clearing extra args must be possible, or a public listener cannot be removed.
//
// `--extra-args ""` and omitting the flag are the same empty string, so without
// tracking which one happened the preservation path restores the old value. The
// operator is then told the listener was removed while it keeps serving --- a
// failure whose direction is "still exposed".
func TestExplicitlyEmptyExtraArgsClearsAPublicListener(t *testing.T) {
	dir := t.TempDir()
	defaultPath := filepath.Join(dir, "subrouter")
	stored := "SUBROUTER_EXTRA_ARGS=--public-addr 0.0.0.0:31416\n"
	if err := os.WriteFile(defaultPath, []byte(stored), 0o600); err != nil {
		t.Fatalf("seed defaults: %v", err)
	}

	cleared := systemdConfig{ExtraArgs: "", ExtraArgsExplicit: true, ReplaceLegacy: false}
	applyExistingSystemdDefaults(&cleared, defaultPath)
	if cleared.ExtraArgs != "" {
		t.Fatalf("extra args = %q after an explicit clear, want empty: the public listener "+
			"would keep running while the operator is told it was removed", cleared.ExtraArgs)
	}

	// Omitting the flag must still preserve, which is what makes a binary-only
	// upgrade safe.
	preserved := systemdConfig{ExtraArgs: "", ExtraArgsExplicit: false, ReplaceLegacy: false}
	applyExistingSystemdDefaults(&preserved, defaultPath)
	if !strings.Contains(preserved.ExtraArgs, "--public-addr") {
		t.Fatalf("extra args = %q when the flag was omitted, want the stored value preserved",
			preserved.ExtraArgs)
	}
}

// The address that systemd opens is also what config.json says. A first file is not begun where settings stand elsewhere, and an
// address that others reach needs a token first, or each of them would be the administrator.
func TestInstallSystemdHasConfigJSONSayTheAddress(t *testing.T) {
	previous := systemdEtcDir
	t.Cleanup(func() { systemdEtcDir = previous })
	install := func(home, defaults string, args ...string) (string, error) {
		t.Helper()
		systemdEtcDir = t.TempDir()
		putFile(t, filepath.Join(systemdEtcDir, "default", "subrouter"), defaults)
		config, err := parseInstallSystemdArgs(append([]string{"--home", home}, args...))
		if err != nil {
			t.Fatal(err)
		}
		if err := systemdListen(config, true); err != nil {
			return config.Addr, err
		}
		return config.Addr, systemdListen(config, false)
	}
	listens := func(home string) string {
		settings, _, _, err := configfile.Load(home)
		if err != nil {
			t.Fatal(err)
		}
		return settings.Listen
	}
	home := t.TempDir()
	if addr, err := install(home, ""); err != nil || addr != "127.0.0.1:31415" || !configfile.Exists(home) {
		t.Fatalf("a new machine: %s, %v", addr, err)
	}
	if _, err := install(home, "", "--addr", "100.64.0.1:31415"); err == nil || !strings.Contains(err.Error(), "token mint") || listens(home) != "127.0.0.1:31415" {
		t.Fatalf("an address that others reach, without a token: %v", err)
	}
	if _, _, err := (accesstoken.Store{Path: accesstoken.PathIn(home)}).Mint("me", accesstoken.RoleAdmin, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := install(home, "", "--addr", "100.64.0.1:31415"); err != nil || listens(home) != "100.64.0.1:31415" {
		t.Fatalf("with one: %v, and the file says %s", err, listens(home))
	}
	if addr, err := install(home, "SUBROUTER_ADDR=127.0.0.1:31415\n"); err != nil || addr != "100.64.0.1:31415" || listens(home) != addr {
		t.Fatalf("again without --addr: %s, %v", addr, err)
	}
	for _, defaults := range []string{"SUBROUTER_ADMIN_TOKEN=\"shared\"\n", "SUBROUTER_AUTO_RESET=1\n"} {
		old := t.TempDir()
		if _, err := install(old, defaults); err == nil || !strings.Contains(err.Error(), "sr config import") || strings.Contains(err.Error(), "shared") || configfile.Exists(old) {
			t.Errorf("over %q: %v", defaults, err)
		}
	}
}

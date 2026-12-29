package main

import (
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"
	"time"

	configfile "github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/storepath"
)

const defaultSystemdServiceName = "subrouter"

type systemdConfig struct {
	ServiceName string
	User        string
	Group       string
	Home        string
	Addr        string
	// AddrGiven: --addr was on the command line, so it is also what config.json shall say.
	AddrGiven        bool
	InstallPath      string
	SessionsPath     string
	TranscriptsDir   string
	SRSwitchInterval string
	ExtraArgs        string
	// ExtraArgsExplicit distinguishes `--extra-args ""` from omitting the flag.
	// Without it the two are identical and the preservation path restores the
	// previous value, so there is NO WAY to clear extra args: an operator removing
	// a public listener is told it happened while the listener keeps running.
	// Failing silently in the direction of "still exposed" is the one direction
	// this must not fail.
	ExtraArgsExplicit bool
	Start             bool
	DryRun            bool
	InstallAliases    bool
	ForceShims        bool
	ReplaceLegacy     bool
}

func installSystemd(args []string) error {
	config, err := parseInstallSystemdArgs(args)
	if err != nil {
		return err
	}
	if runtime.GOOS != "linux" && !config.DryRun {
		return errors.New("install-systemd is Linux-only")
	}
	return installSystemdWithConfig(config, commandRunner{})
}

// parseInstallSystemdArgs parses install-systemd flags and backfills every value
// the operator did not pass from the existing EnvironmentFile. It is split from
// installSystemd so a test can prove what a reinstall would write
// without being root or touching the host's /etc.
func parseInstallSystemdArgs(args []string) (systemdConfig, error) {
	config := systemdConfig{}
	flags := flag.NewFlagSet("install-systemd", flag.ContinueOnError)
	flags.StringVar(&config.ServiceName, "service", defaultSystemdServiceName, "systemd service name")
	flags.StringVar(&config.User, "user", "subrouter", "system user")
	flags.StringVar(&config.Group, "group", "subrouter", "system group")
	flags.StringVar(&config.Home, "home", "/var/lib/subrouter", "service home directory")
	flags.StringVar(&config.Addr, "addr", configfile.DefaultListen, "the address that systemd opens, written to config.json as listen; one that other machines reach needs an administrator's token first (subrouter token mint)")
	flags.StringVar(&config.InstallPath, "install-path", "/usr/local/bin/subrouter", "subrouter binary install path")
	flags.StringVar(&config.SessionsPath, "sessions", "/var/lib/subrouter/sessions.json", "session assignment store")
	flags.StringVar(&config.TranscriptsDir, "transcripts", "", "transcript directory; empty preserves the existing SUBROUTER_TRANSCRIPTS, then disables transcript recording if unset")
	flags.StringVar(&config.SRSwitchInterval, "sr-switch-interval", "10m", "sr auto-switch interval; 0 disables")
	flags.StringVar(&config.SRSwitchInterval, "cx-switch-interval", "10m", "compatibility alias for --sr-switch-interval")
	flags.StringVar(&config.ExtraArgs, "extra-args", "", "extra arguments appended to subrouter serve")
	flags.BoolVar(&config.Start, "start", true, "enable and restart the systemd service")
	flags.BoolVar(&config.DryRun, "dry-run", false, "print the systemd unit without writing files")
	flags.BoolVar(&config.InstallAliases, "install-aliases", true, "install sr and cx symlinks to the subrouter binary")
	flags.BoolVar(&config.ForceShims, "force-shims", false, "replace an existing sr or cx even when it is not a subrouter binary")
	flags.BoolVar(&config.ReplaceLegacy, "replace-legacy", true, "stop legacy switchboard/gateway services and migrate their state")
	if err := flags.Parse(args); err != nil {
		return config, err
	}
	// flag.Visit reports only flags actually present on the command line, which
	// is the sole way to tell an explicit value -- including an explicit empty
	// one, or one equal to the flag's default -- from an absent one.
	explicit := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	config.ExtraArgsExplicit, config.AddrGiven = explicit["extra-args"], explicit["addr"]
	applyExistingSystemdDefaults(&config, systemdDefaultPath(config))
	applyExistingSystemdServeDefaults(&config, systemdDefaultPath(config), explicit)
	return config, nil
}

func installSystemdWithConfig(config systemdConfig, runner commandRunner) error {
	if err := validateSystemdConfig(config); err != nil {
		return err
	}
	if err := systemdListen(config, true); err != nil {
		return err
	}
	unit, err := systemdUnit(config)
	if err != nil {
		return err
	}
	socketUnit, err := systemdSocket(config)
	if err != nil {
		return err
	}
	defaults := systemdDefaults(config)
	if config.DryRun {
		fmt.Print(unit)
		fmt.Print("\n")
		fmt.Print(socketUnit)
		return nil
	}
	if systemdInstallerEUID() != 0 {
		return errors.New("install-systemd must run as root; use sudo")
	}
	// Read the EnvironmentFile being replaced before anything is installed, as
	// install-daemon reads its plist: a file this cannot read stops the install
	// with the binary, the aliases and the legacy services untouched, rather
	// than after them.
	previousDefaults, err := readSystemdEnvironmentFile(config)
	if err != nil {
		return err
	}

	if config.ReplaceLegacy {
		stopLegacySystemdServices(runner)
	}
	if err := ensureSystemUser(config, runner); err != nil {
		return err
	}
	for _, dir := range []string{
		config.Home,
		filepath.Join(config.Home, ".codex"),
		filepath.Dir(config.SessionsPath),
		"/var/log/subrouter",
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	if strings.TrimSpace(config.TranscriptsDir) != "" {
		if err := os.MkdirAll(config.TranscriptsDir, 0o750); err != nil {
			return err
		}
	}
	if config.ReplaceLegacy {
		migrateLegacySystemdState(config, runner)
	}
	if err := os.MkdirAll(filepath.Join(config.Home, "codex", "accounts"), 0o750); err != nil {
		return err
	}
	if err := installCurrentExecutable(config.InstallPath); err != nil {
		return err
	}
	if config.InstallAliases {
		for _, alias := range []string{"sr", "cx"} {
			if err := installBinaryAliasWith(config.InstallPath, filepath.Join(filepath.Dir(config.InstallPath), alias), config.ForceShims); err != nil {
				return err
			}
		}
	}
	chownPaths := []string{
		config.Home,
		filepath.Join(config.Home, ".codex"),
		filepath.Join(config.Home, "codex"),
		filepath.Join(config.Home, "codex", "accounts"),
		filepath.Dir(config.SessionsPath),
		"/var/log/subrouter",
	}
	if strings.TrimSpace(config.TranscriptsDir) != "" {
		chownPaths = append(chownPaths, config.TranscriptsDir)
	}
	if err := applySystemdUnits(config, defaults, previousDefaults, unit, socketUnit, chownPaths, runner); err != nil {
		return err
	}

	fmt.Printf("Installed %s\n", config.InstallPath)
	if config.InstallAliases {
		fmt.Printf("Installed aliases in %s\n", filepath.Dir(config.InstallPath))
	}
	fmt.Printf("Installed %s\n", systemdUnitPath(config))
	fmt.Printf("Installed %s\n", systemdSocketPath(config))
	if config.Start {
		fmt.Printf("Started %s\n", config.ServiceName)
	}
	return nil
}

// systemdInstallerEUID is os.Geteuid. Tests replace it to reach the steps
// after the root check without being root; production never changes it.
var systemdInstallerEUID = os.Geteuid

// readSystemdEnvironmentFile returns the EnvironmentFile this install replaces,
// or "" when there is none. The render only writes the keys it has flags for,
// so everything else is carried over from this (keepSystemdEnvironment). A
// file that is there but cannot be read fails the install rather than being
// overwritten without its hand-added keys.
func readSystemdEnvironmentFile(config systemdConfig) (string, error) {
	path := systemdDefaultPath(config)
	body, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w; rewriting it would drop every key install-systemd does not write", path, err)
	}
	return string(body), nil
}

// applySystemdUnits writes the EnvironmentFile, the rendered defaults plus what
// keepSystemdEnvironment carries over from previousDefaults, and the unit
// files, hands the state directories to the service user, and (with Start)
// enables and restarts the units. It takes a taskRunner so a test can record
// the systemctl sequence.
func applySystemdUnits(config systemdConfig, defaults, previousDefaults, unit, socketUnit string, chownPaths []string, runner taskRunner) error {
	defaultPath := systemdDefaultPath(config)
	defaults, kept := keepSystemdEnvironment(defaults, previousDefaults)
	defaultMode := os.FileMode(0o644)
	for _, line := range kept {
		if strings.HasSuffix(systemdEnvironmentKey(line), "_TOKEN") {
			defaultMode = 0o600
		}
	}
	defaultMode = noWiderThanExisting(defaultMode, defaultPath)
	if err := writeFileAtomic(defaultPath, []byte(defaults), defaultMode); err != nil {
		return err
	}
	if err := writeFileAtomic(systemdUnitPath(config), []byte(unit), 0o644); err != nil {
		return err
	}
	// systemd owns the listener (ListenStream) and hands it to the service, so
	// an ACTIVE socket keeps its old address until the socket unit itself
	// restarts; restarting only the service reuses the old fd. A reinstall that
	// moved the bind -- a changed tailnet IP, a new port -- reported success and
	// kept listening on the old address. Remember whether this install changes
	// the socket unit so only then is the listener dropped and rebound; an
	// unrelated reinstall keeps it, and with it the connection queue that makes
	// a service restart invisible to clients.
	previousSocket, readErr := os.ReadFile(systemdSocketPath(config))
	socketChanged := readErr != nil || string(previousSocket) != socketUnit
	if err := writeFileAtomic(systemdSocketPath(config), []byte(socketUnit), 0o644); err != nil {
		return err
	}
	if err := runner.Run("chown", append([]string{config.User + ":" + config.Group}, chownPaths...)...); err != nil {
		return err
	}
	if err := systemdListen(config, false); err != nil {
		return err
	}
	if err := runner.Run("systemctl", "daemon-reload"); err != nil {
		return err
	}
	if config.Start {
		if err := runner.Run("systemctl", "enable", config.ServiceName+".socket", config.ServiceName); err != nil {
			return err
		}
		if socketChanged {
			// Stop the service first so it releases the inherited listener,
			// then rebind the socket on the new address.
			if err := runner.Run("systemctl", "stop", config.ServiceName); err != nil {
				return err
			}
			if err := runner.Run("systemctl", "restart", config.ServiceName+".socket"); err != nil {
				return err
			}
		}
		if err := runner.Run("systemctl", "restart", config.ServiceName); err != nil {
			return err
		}
	}
	return nil
}

func writeFileAtomic(path string, body []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if _, err := file.Write(body); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return err
	}
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}

// systemdListen has config.json say the address that systemd opens, or with check only looks whether it can: a first one is not
// begun without what stands elsewhere, and others do not reach a daemon that has no administrator's token.
func systemdListen(config systemdConfig, check bool) error {
	if !check {
		if err := systemdPlaces(config).beginTelling(os.Stderr); err != nil {
			return err
		}
	}
	settings, _, _, err := configfile.Load(config.Home)
	if err != nil {
		return err
	}
	if configfile.Exists(config.Home) && (!config.AddrGiven || settings.Listen == config.Addr) {
		return nil
	}
	before := settings
	settings.Listen = config.Addr
	if err := reachable(config.Home, before, settings); err != nil || check {
		return err
	}
	return configfile.Change(config.Home, "listen", func(settings *configfile.Settings) error {
		settings.Listen = config.Addr
		return nil
	})
}

// systemdPlaces are those of the daemon that systemd starts. It has its flags in the environment file too.
func systemdPlaces(service systemdConfig) oldPlaces {
	unit := oldPlaces{env: map[string]string{}, stateDir: service.Home, cloudConfig: filepath.Join(service.Home, ".config", "subrouter", "cloud.json")}
	body, _ := os.ReadFile(systemdDefaultPath(service))
	for line := range strings.Lines(string(body)) {
		if key := systemdEnvironmentKey(line); key != "" {
			unit.env[key] = readDefaultValue(systemdDefaultPath(service), key)
		}
	}
	unit.flags = flagsIn(strings.Fields(cmp.Or(service.ExtraArgs, unit.env["SUBROUTER_EXTRA_ARGS"])))
	return unit
}

func validateSystemdConfig(config systemdConfig) error {
	if strings.TrimSpace(config.ServiceName) == "" {
		return errors.New("service is required")
	}
	if strings.ContainsAny(config.ServiceName, `/\`) {
		return errors.New("service must be a systemd unit basename")
	}
	if strings.TrimSpace(config.User) == "" || strings.TrimSpace(config.Group) == "" {
		return errors.New("user and group are required")
	}
	if strings.TrimSpace(config.Home) == "" {
		return errors.New("home is required")
	}
	if strings.TrimSpace(config.Addr) == "" {
		return errors.New("addr is required")
	}
	if _, _, err := net.SplitHostPort(config.Addr); err != nil {
		return fmt.Errorf("addr must include host and port: %w", err)
	}
	if strings.TrimSpace(config.InstallPath) == "" {
		return errors.New("install-path is required")
	}
	if strings.TrimSpace(config.SessionsPath) == "" {
		return errors.New("sessions is required")
	}
	if strings.TrimSpace(config.SRSwitchInterval) == "" {
		return errors.New("sr-switch-interval is required")
	}
	if _, err := time.ParseDuration(config.SRSwitchInterval); err != nil {
		return fmt.Errorf("sr-switch-interval must be a Go duration such as 10m: %w", err)
	}
	for name, value := range map[string]string{
		"addr":               config.Addr,
		"home":               config.Home,
		"sessions":           config.SessionsPath,
		"transcripts":        config.TranscriptsDir,
		"sr-switch-interval": config.SRSwitchInterval,
		"extra-args":         config.ExtraArgs,
	} {
		if strings.ContainsAny(value, "\r\n\x00") {
			return fmt.Errorf("%s contains a newline or NUL byte", name)
		}
	}
	return nil
}

func ensureSystemUser(config systemdConfig, runner commandRunner) error {
	if err := runner.Run("getent", "group", config.Group); err != nil {
		if err := runner.Run("groupadd", "--system", config.Group); err != nil {
			return err
		}
	}
	if err := runner.Run("id", "-u", config.User); err == nil {
		return nil
	}
	return runner.Run("useradd", "--system", "--gid", config.Group, "--home-dir", config.Home, "--create-home", "--shell", "/usr/sbin/nologin", config.User)
}

// applyExistingSystemdDefaults backfills config values from an existing
// EnvironmentFile so re-running install-systemd without re-passing every flag
// preserves the prior configuration. SUBROUTER_TRANSCRIPTS must be preserved
// alongside SUBROUTER_EXTRA_ARGS: dropping the transcript dir while keeping a
// --transcript-gcs-uri in extra args yields a config that serve rejects at
// startup, which crash-loops the service behind socket activation.
func applyExistingSystemdDefaults(config *systemdConfig, defaultPath string) {
	if config.ExtraArgs == "" && !config.ExtraArgsExplicit {
		config.ExtraArgs = readDefaultValue(defaultPath, "SUBROUTER_EXTRA_ARGS")
		if config.ExtraArgs == "" && config.ReplaceLegacy {
			config.ExtraArgs = readLegacySystemdExtraArgs()
		}
	}
	if config.TranscriptsDir == "" {
		config.TranscriptsDir = readDefaultValue(defaultPath, "SUBROUTER_TRANSCRIPTS")
	}
}

// applyExistingSystemdServeDefaults backfills the listen address, sr switch
// interval and session store from an existing EnvironmentFile unless the
// operator passed the flag. applyExistingSystemdDefaults cannot do these: its
// fields default to "", so "empty" means "not passed", while these flags have
// NON-empty defaults (0.0.0.0:31415, 10m, /var/lib/subrouter/sessions.json)
// and the value alone cannot tell "not passed" from "passed the default".
//
// Without this, any rerun that omitted --addr -- a credential rotation, a
// binary upgrade, a release's installer -- rewrote SUBROUTER_ADDR to 0.0.0.0:31415.
// A box deliberately bound to its tailnet IP silently became a listener on every
// interface, and a disabled sweep (interval 0) silently came back at 10m.
// The box's bootstrap script always passes --addr, so the fleet box is not
// exposed today; every hand-run install-systemd was.
func applyExistingSystemdServeDefaults(config *systemdConfig, defaultPath string, explicit map[string]bool) {
	if !explicit["addr"] {
		if value := readDefaultValue(defaultPath, "SUBROUTER_ADDR"); value != "" {
			config.Addr = value
		}
		if settings, _, _, err := configfile.Load(config.Home); err == nil && configfile.Exists(config.Home) {
			config.Addr = settings.Listen
		}
	}
	if !explicit["sr-switch-interval"] && !explicit["cx-switch-interval"] {
		if value := readDefaultValue(defaultPath, "SUBROUTER_SR_SWITCH_INTERVAL"); value != "" {
			config.SRSwitchInterval = value
		}
	}
	if !explicit["sessions"] {
		if value := readDefaultValue(defaultPath, "SUBROUTER_SESSIONS"); value != "" {
			config.SessionsPath = value
		}
	}
}

func readLegacySystemdExtraArgs() string {
	for _, legacy := range []struct {
		path string
		key  string
	}{
		{"/etc/default/switchboard", "SWITCHBOARD_EXTRA_ARGS"},
		{"/etc/default/gateway", "GATEWAY_EXTRA_ARGS"},
	} {
		if value := readDefaultValue(legacy.path, legacy.key); value != "" {
			return value
		}
	}
	return ""
}

func readDefaultValue(path, keyName string) string {
	body, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(body), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != keyName {
			continue
		}
		return parseSystemdEnvironmentValue(strings.TrimSpace(value))
	}
	return ""
}

// keepSystemdEnvironment appends to a rendered EnvironmentFile every line of
// the previous file that sets a key the render does not, and returns the
// merged file with the lines it kept.
//
// install-systemd rewrites the file wholesale, and until this it deleted every
// key it has no flag for: a hand-set CODEX_HOME, SUBROUTER_RESERVED_ACCOUNTS,
// identity in config.json, a *_TOKEN_FILE. The flags it does have are
// already backfilled from the file (applyExistingSystemdDefaults); this is the
// rest. PATCHES section 37.
//
// Kept lines go in as the file spelled them, comments included, after the
// rendered keys; blank lines are dropped.
func keepSystemdEnvironment(rendered, previous string) (string, []string) {
	owned := map[string]bool{}
	for _, line := range strings.Split(rendered, "\n") {
		key := systemdEnvironmentKey(line)
		if key != "" {
			owned[key] = true
		}
	}
	var kept []string
	for _, line := range strings.Split(previous, "\n") {
		if strings.TrimSpace(line) == "" || owned[systemdEnvironmentKey(line)] {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return rendered, nil
	}
	if !strings.HasSuffix(rendered, "\n") {
		rendered += "\n"
	}
	return rendered + strings.Join(kept, "\n") + "\n", kept
}

// systemdEnvironmentKey is the key a line assigns, read as readDefaultValue
// reads it, or "" for a comment, a blank line or a line with no assignment.
func systemdEnvironmentKey(line string) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
		return ""
	}
	key, _, ok := strings.Cut(trimmed, "=")
	if !ok {
		return ""
	}
	return strings.TrimSpace(key)
}

// EnvironmentFile double-quoted values use shell-like escaping only for a
// small set of characters. Keep the writer and reader paired so a reinstall
// preserves credentials containing quotes or backslashes byte for byte.
func quoteSystemdEnvironmentValue(value string) string {
	var quoted strings.Builder
	quoted.Grow(len(value) + 2)
	quoted.WriteByte('"')
	for _, char := range value {
		if char == '\\' || char == '"' {
			quoted.WriteByte('\\')
		}
		quoted.WriteRune(char)
	}
	quoted.WriteByte('"')
	return quoted.String()
}

func parseSystemdEnvironmentValue(value string) string {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return value
	}
	value = value[1 : len(value)-1]
	var unquoted strings.Builder
	unquoted.Grow(len(value))
	for index := 0; index < len(value); index++ {
		if value[index] == '\\' && index+1 < len(value) {
			next := value[index+1]
			if next == '\\' || next == '"' {
				unquoted.WriteByte(next)
				index++
				continue
			}
		}
		unquoted.WriteByte(value[index])
	}
	return unquoted.String()
}

func stopLegacySystemdServices(runner commandRunner) {
	for _, service := range []string{"switchboard", "gateway"} {
		_ = runner.Run("systemctl", "disable", "--now", service)
	}
}

func migrateLegacySystemdState(config systemdConfig, runner commandRunner) {
	for _, legacyHome := range []string{"/var/lib/switchboard", "/var/lib/gateway"} {
		if legacyHome == config.Home {
			continue
		}
		if info, err := os.Stat(legacyHome); err != nil || !info.IsDir() {
			continue
		}
		_ = runner.Run("cp", "-a", "-n", legacyHome+"/.", config.Home+"/")
	}
	_ = storepath.MigrateCodexDir(filepath.Join(config.Home, "codex"), filepath.Join(config.Home, ".codex-accounts"))
}

// systemdEtcDir is the root of the system configuration tree. Tests point it at
// a temporary directory so installer and lifecycle behavior can be exercised
// without reading or writing the host's /etc. Production never changes it.
var systemdEtcDir = "/etc"

func systemdDefaultPath(config systemdConfig) string {
	return filepath.Join(systemdEtcDir, "default", config.ServiceName)
}

func systemdUnitPath(config systemdConfig) string {
	return filepath.Join(systemdEtcDir, "systemd", "system", config.ServiceName+".service")
}

func systemdSocketPath(config systemdConfig) string {
	return filepath.Join(systemdEtcDir, "systemd", "system", config.ServiceName+".socket")
}

func systemdDefaults(config systemdConfig) string {
	transcriptArgs := ""
	if strings.TrimSpace(config.TranscriptsDir) != "" {
		transcriptArgs = "--transcripts=" + strings.TrimSpace(config.TranscriptsDir)
	}
	return fmt.Sprintf(`SUBROUTER_ADDR=%s
SUBROUTER_STATE_DIR=%s
SUBROUTER_SESSIONS=%s
SUBROUTER_TRANSCRIPTS=%s
SUBROUTER_TRANSCRIPT_ARGS=%s
SUBROUTER_SR_SWITCH_INTERVAL=%s
SUBROUTER_EXTRA_ARGS=%s
`, config.Addr, config.Home, config.SessionsPath, config.TranscriptsDir,
		quoteSystemdEnvironmentValue(transcriptArgs), config.SRSwitchInterval,
		quoteSystemdEnvironmentValue(config.ExtraArgs))
}

func systemdUnit(config systemdConfig) (string, error) {
	data := struct {
		ServiceName string
		SocketName  string
		User        string
		Group       string
		Home        string
		InstallPath string
		DefaultPath string
	}{
		ServiceName: config.ServiceName,
		SocketName:  config.ServiceName + ".socket",
		User:        config.User,
		Group:       config.Group,
		Home:        config.Home,
		InstallPath: config.InstallPath,
		DefaultPath: systemdDefaultPath(config),
	}
	var out bytes.Buffer
	if err := systemdTemplate.Execute(&out, data); err != nil {
		return "", err
	}
	return out.String(), nil
}

func systemdSocket(config systemdConfig) (string, error) {
	data := struct {
		ServiceName string
		Addr        string
	}{
		ServiceName: config.ServiceName + ".service",
		Addr:        config.Addr,
	}
	var out bytes.Buffer
	if err := systemdSocketTemplate.Execute(&out, data); err != nil {
		return "", err
	}
	return out.String(), nil
}

var systemdTemplate = template.Must(template.New("systemd").Parse(`[Unit]
Description=Subrouter AI agent router
Wants=network-online.target
Requires={{.SocketName}}
After=network-online.target {{.SocketName}}
StartLimitIntervalSec=0

[Service]
Type=simple
Sockets={{.SocketName}}
User={{.User}}
Group={{.Group}}
WorkingDirectory={{.Home}}
Environment=HOME={{.Home}}
EnvironmentFile=-{{.DefaultPath}}
ExecStart={{.InstallPath}} supervise --control-socket {{.Home}}/supervisor.sock --worker-bin {{.InstallPath}} --drain-timeout 7m -- --sessions ${SUBROUTER_SESSIONS} $SUBROUTER_TRANSCRIPT_ARGS --sr-switch-interval ${SUBROUTER_SR_SWITCH_INTERVAL} $SUBROUTER_EXTRA_ARGS
ExecReload={{.InstallPath}} supervise --reload --control-socket {{.Home}}/supervisor.sock --worker-bin {{.InstallPath}} -- --sessions ${SUBROUTER_SESSIONS} $SUBROUTER_TRANSCRIPT_ARGS --sr-switch-interval ${SUBROUTER_SR_SWITCH_INTERVAL} $SUBROUTER_EXTRA_ARGS
Restart=on-failure
RestartSec=3
TimeoutStopSec=10min
KillMode=mixed
OOMPolicy=continue
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
ProtectHome=true
MemorySwapMax=0
ReadWritePaths={{.Home}} /var/log/subrouter

[Install]
WantedBy=multi-user.target
`))

// systemdSocketTemplate sets FreeBind because the box binds its tailnet
// address, and at boot that address does not exist yet. Socket units start
// with sockets.target, early in boot and long before tailscaled has brought up
// tailscale0, so a plain bind of 100.x.y.z fails with EADDRNOTAVAIL: the
// socket unit fails, the service (Requires= the socket) fails with it, and a
// rebooted box stays down until someone restarts both by hand. systemd does
// not retry a failed socket. FreeBind (IP_FREEBIND) lets the bind succeed
// before the address exists; packets are delivered once tailscale0 carries
// it. For a wildcard or loopback bind it changes nothing. PATCHES section 37.
//
// Not After=tailscaled.service: a socket unit's default dependencies order it
// Before=sockets.target, which basic.target and so tailscaled.service come
// after. The ordering is a cycle, and systemd breaks a cycle by dropping a
// job, possibly the socket. That fix needs DefaultDependencies=no as well, and
// even then tailscaled having started does not mean tailscale0 has its
// address yet; FreeBind does not depend on when it arrives.
var systemdSocketTemplate = template.Must(template.New("systemd-socket").Parse(`[Unit]
Description=Subrouter AI agent router socket

[Socket]
ListenStream={{.Addr}}
FreeBind=true
NoDelay=true
Service={{.ServiceName}}

[Install]
WantedBy=sockets.target
`))

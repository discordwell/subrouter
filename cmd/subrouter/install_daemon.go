package main

import (
	"bytes"
	"cmp"
	"debug/buildinfo"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/template"
	"time"
)

const defaultDaemonLabel = "ai.manaflow.subrouter"

type daemonConfig struct {
	Label                string
	InstallPath          string
	TranscriptsDir       string
	LogDir               string
	WorkingDirectory     string
	SRSwitchInterval     string
	Path                 string
	InstallSRAlias       bool
	SRAliasPath          string
	InstallLegacyCXAlias bool
	LegacyCXAliasPath    string
	ForceShims           bool
	// ForeignShimWarn, when set, turns an sr or cx that belongs to another
	// tool into a warning written here, and the install carries on without
	// that alias; unset, the install refuses (upstream's rule, and still the
	// rule for an explicit `install-daemon`). Only sr setup sets it. See
	// installDaemonForSetup for why setup must not fail on a foreign alias.
	ForeignShimWarn io.Writer
	// KeepEnvironment is the existing plist's EnvironmentVariables that this
	// install does not write itself, carried into the new plist as the file
	// spelled them. installDaemonWithConfig fills it from the plist on disk;
	// see launchAgentKeptEnvironment.
	KeepEnvironment []launchAgentEnvEntry
	Start           bool
	DryRun          bool
}

func installDaemon(args []string) error {
	return installDaemonReporting(args, nil)
}

// installDaemonForSetup is `install-daemon` with its defaults, as macOS
// `sr setup` runs it, except that an sr or cx belonging to another tool is
// left in place with a warning instead of failing the install.
//
// Upstream's alias-safety change (#380) made every installer refuse to
// replace a foreign sr/cx, which is right -- the old installer deleted
// whatever sat at ~/bin/sr and ~/bin/cx -- but it made macOS setup refuse
// too, and setup is this fork's quickstart path (the quickstart script runs
// `setup --storage local --no-config`). On this fork ~/bin/sr is quite
// likely NOT the binary: a status wrapper script is installed there on
// purpose. Refusing would stop a fresh machine short of a
// daemon over an alias it does not need -- setup works through the subrouter
// binary itself -- and deleting it is the bug being fixed. So setup keeps
// going, the way upstream's Linux user-systemd setup already did, and says
// which alias it skipped.
func installDaemonForSetup(out io.Writer) error {
	return installDaemonReporting(nil, out)
}

// defaultLaunchAgent is the plist that setup would write over the one that is there.
func defaultLaunchAgent(home string) (string, error) {
	existing, err := existingLaunchAgentEnvironment(launchAgentPath(home, defaultDaemonLabel))
	if err != nil {
		return "", err
	}
	program := filepath.Join(home, "bin", "subrouter")
	return launchAgentPlist(daemonConfig{Label: defaultDaemonLabel, InstallPath: program, LogDir: filepath.Join(home, "Library", "Logs"), WorkingDirectory: home,
		SRSwitchInterval: "10m", Path: defaultDaemonPath(program), KeepEnvironment: launchAgentKeptEnvironment(existing)}, home)
}

func installDaemonReporting(args []string, foreignShimWarn io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	defaultInstallPath := filepath.Join(home, "bin", "subrouter")
	flags := flag.NewFlagSet("install-daemon", flag.ContinueOnError)
	config := daemonConfig{}
	flags.StringVar(&config.Label, "label", defaultDaemonLabel, "launchd label")
	flags.StringVar(&config.InstallPath, "install-path", defaultInstallPath, "subrouter binary install path")
	flags.StringVar(&config.TranscriptsDir, "transcripts", "", "local transcript directory; empty disables transcript recording")
	flags.StringVar(&config.LogDir, "log-dir", filepath.Join(home, "Library", "Logs"), "daemon log directory")
	flags.StringVar(&config.WorkingDirectory, "working-directory", home, "daemon working directory")
	flags.StringVar(&config.SRSwitchInterval, "sr-switch-interval", "10m", "sr auto-switch interval; 0 disables")
	flags.StringVar(&config.SRSwitchInterval, "cx-switch-interval", "10m", "compatibility alias for --sr-switch-interval")
	flags.StringVar(&config.Path, "path", defaultDaemonPath(defaultInstallPath), "PATH for the daemon")
	flags.BoolVar(&config.InstallSRAlias, "install-sr-shim", true, "install sr as a symlink to the subrouter binary")
	flags.StringVar(&config.SRAliasPath, "sr-shim-path", filepath.Join(home, "bin", "sr"), "sr symlink path")
	flags.BoolVar(&config.InstallLegacyCXAlias, "install-cx-shim", true, "install cx as a compatibility symlink to the subrouter binary")
	flags.StringVar(&config.LegacyCXAliasPath, "cx-shim-path", filepath.Join(home, "bin", "cx"), "cx compatibility symlink path")
	flags.BoolVar(&config.ForceShims, "force-shims", false, "replace an existing sr or cx even when it is not a subrouter binary")
	flags.BoolVar(&config.Start, "start", true, "load and restart the LaunchAgent after installation")
	flags.BoolVar(&config.DryRun, "dry-run", false, "print the LaunchAgent plist without writing files")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if runtime.GOOS != "darwin" && !config.DryRun {
		return errors.New("install-daemon is currently macOS-only; use systemd or another supervisor on this OS")
	}
	config.ForeignShimWarn = foreignShimWarn
	return installDaemonWithConfig(config, home, commandRunner{})
}

func installDaemonWithConfig(config daemonConfig, home string, runner commandRunner) error {
	if err := validateDaemonConfig(config); err != nil {
		return err
	}
	// Before the binary or the plist is written, not only in
	// restartLaunchAgent: an install that wrote both and then could not load
	// them would leave the old daemon serving beside a plist that says
	// otherwise (PATCHES §47). Not for a dry run, which asks launchd nothing:
	// it runs where there is no launchctl at all (`install-daemon` accepts
	// --dry-run on every OS) and from ssh, to show a plist.
	if config.Start && !config.DryRun {
		if err := requireAquaLaunchd(); err != nil {
			return err
		}
	}
	// Read the plist being replaced before anything is installed, so a plist
	// this cannot read stops the install with nothing changed rather than
	// losing its environment half way through.
	plistPath := launchAgentPath(home, config.Label)
	existing, err := existingLaunchAgentEnvironment(plistPath)
	if err != nil {
		return err
	}
	config.KeepEnvironment = launchAgentKeptEnvironment(existing)
	// A dry run refuses as the install would: it shows what installing does.
	if err := launchAgentKeptEnvironmentRefusal(config.KeepEnvironment, config, home, plistPath); err != nil {
		return err
	}
	if config.DryRun {
		// The printed plist is the template alone. The kept entries are named
		// but not printed: they are what a hand-added secret (the remote pool
		// token) lives in, and a dry run is exactly what an agent pastes into a
		// transcript.
		dryRun := config
		dryRun.KeepEnvironment = nil
		plist, err := launchAgentPlist(dryRun, home)
		if err != nil {
			return err
		}
		fmt.Print(plist)
		if len(config.KeepEnvironment) > 0 {
			fmt.Fprintf(os.Stderr, "dry run: installing would also keep %s from %s (values not shown)\n",
				strings.Join(launchAgentEnvKeys(config.KeepEnvironment), ", "), plistPath)
		}
		return nil
	}
	plist, err := launchAgentPlist(config, home)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(config.InstallPath), 0o755); err != nil {
		return err
	}
	if strings.TrimSpace(config.TranscriptsDir) != "" {
		if err := os.MkdirAll(config.TranscriptsDir, 0o700); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(config.LogDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(home, "Library", "LaunchAgents"), 0o755); err != nil {
		return err
	}
	if err := launchAgentPlaces(home, plistPath).beginTelling(os.Stderr); err != nil {
		return err
	}
	if err := installCurrentExecutable(config.InstallPath); err != nil {
		return err
	}
	srAliased, cxAliased := false, false
	if config.InstallSRAlias {
		if srAliased, err = installDaemonAlias(config, config.SRAliasPath); err != nil {
			return err
		}
	}
	if config.InstallLegacyCXAlias {
		if cxAliased, err = installDaemonAlias(config, config.LegacyCXAliasPath); err != nil {
			return err
		}
	}

	// Written through a rename, so the mode below is the mode on disk: an
	// in-place os.WriteFile keeps whatever mode the old file had, so the 0600
	// an inline token needs never reached a plist that already existed. A
	// plist symlinked from elsewhere is replaced at its target, as the
	// in-place write did, rather than turned into a regular file.
	writePath := symlinkTarget(plistPath)
	if err := writeFileAtomic(writePath, []byte(plist), launchAgentFileMode(config, writePath)); err != nil {
		return err
	}
	if config.Start {
		if err := restartLaunchAgent(home, plistPath, config.Label, runner); err != nil {
			return err
		}
	}

	fmt.Printf("Installed %s\n", config.InstallPath)
	if srAliased {
		fmt.Printf("Installed %s -> %s\n", config.SRAliasPath, config.InstallPath)
	}
	if cxAliased {
		fmt.Printf("Installed %s -> %s\n", config.LegacyCXAliasPath, config.InstallPath)
	}
	fmt.Printf("Installed %s\n", plistPath)
	if len(config.KeepEnvironment) > 0 {
		fmt.Printf("Kept %s from the previous plist\n", strings.Join(launchAgentEnvKeys(config.KeepEnvironment), ", "))
	}
	if config.Start {
		fmt.Printf("Started %s\n", config.Label)
	}
	return nil
}

// launchAgentMode keeps a plist with a token in it from the machine's other users: a kept entry named *_TOKEN is one, which
// somebody wrote there before config.json had the tokens.
func launchAgentMode(config daemonConfig) os.FileMode {
	for _, entry := range config.KeepEnvironment {
		if strings.HasSuffix(entry.Key, "_TOKEN") {
			return 0o600
		}
	}
	return 0o644
}

// launchAgentFileMode is launchAgentMode, never wider for other users than the
// plist it replaces: the quickstart script chmods the plist 0600 when it adds
// the peer token, and a reinstall must not undo that.
func launchAgentFileMode(config daemonConfig, path string) os.FileMode {
	return noWiderThanExisting(launchAgentMode(config), path)
}

// noWiderThanExisting drops any group or other permission bit the file at path
// does not already grant. An installer that now carries hand-added entries
// forward must not hand them to more local users than the file it replaces
// did. A missing file leaves mode as it is.
func noWiderThanExisting(mode os.FileMode, path string) os.FileMode {
	if info, err := os.Stat(path); err == nil {
		mode = mode&^0o077 | mode&info.Mode().Perm()&0o077
	}
	return mode
}

// launchAgentEnvEntry is one EnvironmentVariables entry of an existing
// LaunchAgent plist: its key, and its value element exactly as the file
// spells it (`<string>1</string>`), so carrying it over cannot re-encode it.
type launchAgentEnvEntry struct {
	Key   string
	Value string
}

// launchAgentKeptEnvironment is the part of an existing plist's
// EnvironmentVariables that install-daemon does not own and must carry into
// the plist it writes: all but HOME and PATH, which are the template's.
//
// The plist is re-rendered from a template on every install-daemon, and so on
// every macOS `sr setup`. Before this, every key the template does not write
// was deleted, and those are exactly the ones an operator adds by hand
// because no flag exists for them. PATCHES section 37.
func launchAgentKeptEnvironment(existing []launchAgentEnvEntry) (kept []launchAgentEnvEntry) {
	for _, entry := range existing {
		if entry.Key != "HOME" && entry.Key != "PATH" {
			kept = append(kept, entry)
		}
	}
	return kept
}

// launchAgentKeptEnvironmentRefusal refuses an install that would leave serve
// without a start: under KeepAlive that is not one failure but a restart loop,
// and `sr setup` reports only a health timeout.
// SUBROUTER_TRANSCRIPT_AZURE_URL needs --transcripts.
//
// The refusal leaves the old plist, and the daemon it runs, untouched.
func launchAgentKeptEnvironmentRefusal(kept []launchAgentEnvEntry, config daemonConfig, home, plistPath string) error {
	env := map[string]string{}
	for _, entry := range kept {
		env[entry.Key], _ = launchAgentEnvString(entry)
	}
	if strings.TrimSpace(env["SUBROUTER_TRANSCRIPT_AZURE_URL"]) != "" && strings.TrimSpace(config.TranscriptsDir) == "" {
		return fmt.Errorf(
			"SUBROUTER_TRANSCRIPT_AZURE_URL in %s sets an Azure transcript destination, and serve refuses one without --transcripts, which this install does not pass. Pass --transcripts, or remove the key, then re-run. Installing it as it is would leave the daemon restarting under KeepAlive",
			plistPath)
	}
	return nil
}

// launchAgentPlaces are those of the daemon that a plist starts, by itself or through a supervisor with its worker-config.json.
func launchAgentPlaces(home, plistPath string) oldPlaces {
	agent := oldPlaces{env: map[string]string{}}
	agent.cloudConfig, _ = daemonCloudConfigPath(home)
	entries, err := existingLaunchAgentEnvironment(plistPath)
	if err != nil {
		agent.unread = filepath.Base(plistPath)
	}
	for _, entry := range entries {
		agent.env[entry.Key], _ = launchAgentEnvString(entry)
	}
	var plist struct {
		Words []string `xml:"dict>array>string"` // of all lists, and only the command line has flags
	}
	if body, err := os.ReadFile(plistPath); err == nil {
		_ = xml.Unmarshal(body, &plist)
	}
	if path := flagsIn(plist.Words)["worker-config"]; path != "" {
		words, env, err := resolveWorkerLaunch(supervisorConfig{WorkerConfig: path})
		if err != nil {
			agent.unread = filepath.Base(path)
		}
		plist.Words = append(plist.Words, words...)
		maps.Copy(agent.env, env)
	}
	agent.flags = flagsIn(plist.Words)
	agent.stateDir = cmp.Or(agent.env["SUBROUTER_STATE_DIR"], filepath.Join(home, ".subrouter"))
	return agent
}

// ownLaunchAgentPlaces are those of this user's daemon.
func ownLaunchAgentPlaces() oldPlaces {
	home, _ := os.UserHomeDir()
	return launchAgentPlaces(home, launchAgentPath(home, defaultDaemonLabel))
}

// launchAgentEnvString decodes an entry's value element. launchd requires a
// <string>; ok is false for anything else.
func launchAgentEnvString(entry launchAgentEnvEntry) (string, bool) {
	var element struct {
		XMLName xml.Name
		Text    string `xml:",chardata"`
	}
	if err := xml.Unmarshal([]byte(entry.Value), &element); err != nil || element.XMLName.Local != "string" {
		return "", false
	}
	return element.Text, true
}

// symlinkTarget is the file a write to path should land in: path itself, or
// the file its symlinks lead to, followed one link at a time so a link whose
// target does not exist yet is still written through rather than replaced.
func symlinkTarget(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	for range 40 {
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			return path
		}
		target, err := os.Readlink(path)
		if err != nil {
			return path
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		path = target
	}
	return path
}

func launchAgentEnvKeys(entries []launchAgentEnvEntry) []string {
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, entry.Key)
	}
	return keys
}

// existingLaunchAgentEnvironment reads the EnvironmentVariables of the plist
// at path. A missing plist is a first install and has none. A plist that is
// there but cannot be read fails the install: writing over it would delete
// exactly the entries this exists to keep.
func existingLaunchAgentEnvironment(path string) ([]launchAgentEnvEntry, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := launchAgentEnvironment(body)
	if err != nil {
		return nil, fmt.Errorf(
			"read EnvironmentVariables from %s: %w; installing over it would drop them. Convert it with 'plutil -convert xml1 %s', or move it aside to install a fresh one",
			path, err, path,
		)
	}
	return entries, nil
}

// launchAgentEnvironment returns the root dictionary's EnvironmentVariables
// entries in file order. It reads XML plists only, which is what this
// installer and the quickstart script (plistlib) both write.
func launchAgentEnvironment(body []byte) ([]launchAgentEnvEntry, error) {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	if err := enterPlistRootDict(decoder); err != nil {
		return nil, err
	}
	key, haveKey := "", false
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("root dictionary: %w", err)
		}
		switch element := token.(type) {
		case xml.StartElement:
			if element.Name.Local == "key" && !haveKey {
				if err := decoder.DecodeElement(&key, &element); err != nil {
					return nil, err
				}
				haveKey = true
				continue
			}
			if !haveKey {
				return nil, fmt.Errorf("root dictionary has a <%s> with no key", element.Name.Local)
			}
			haveKey = false
			if key != "EnvironmentVariables" {
				if err := decoder.Skip(); err != nil {
					return nil, err
				}
				continue
			}
			if element.Name.Local != "dict" {
				return nil, fmt.Errorf("EnvironmentVariables is a <%s>, not a <dict>", element.Name.Local)
			}
			return launchAgentEnvDict(decoder, body)
		case xml.EndElement:
			return nil, nil
		}
	}
}

// enterPlistRootDict advances the decoder past <plist><dict>.
func enterPlistRootDict(decoder *xml.Decoder) error {
	for _, want := range []string{"plist", "dict"} {
		for {
			token, err := decoder.Token()
			if err != nil {
				return fmt.Errorf("not an XML property list: %w", err)
			}
			if element, ok := token.(xml.StartElement); ok {
				if element.Name.Local != want {
					return fmt.Errorf("not an XML property list: found <%s> where <%s> belongs", element.Name.Local, want)
				}
				break
			}
		}
	}
	return nil
}

// launchAgentEnvDict reads one <dict> the decoder has just entered, keeping
// each value element's raw bytes.
func launchAgentEnvDict(decoder *xml.Decoder, body []byte) ([]launchAgentEnvEntry, error) {
	var entries []launchAgentEnvEntry
	key, haveKey := "", false
	for {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("EnvironmentVariables: %w", err)
		}
		switch element := token.(type) {
		case xml.StartElement:
			if element.Name.Local == "key" {
				if haveKey {
					return nil, fmt.Errorf("EnvironmentVariables key %q has no value", key)
				}
				if err := decoder.DecodeElement(&key, &element); err != nil {
					return nil, err
				}
				haveKey = true
				continue
			}
			if !haveKey {
				return nil, fmt.Errorf("EnvironmentVariables has a <%s> with no key", element.Name.Local)
			}
			if err := decoder.Skip(); err != nil {
				return nil, err
			}
			entries = append(entries, launchAgentEnvEntry{Key: key, Value: string(body[start:decoder.InputOffset()])})
			haveKey = false
		case xml.EndElement:
			if haveKey {
				return nil, fmt.Errorf("EnvironmentVariables key %q has no value", key)
			}
			return entries, nil
		}
	}
}

func validateDaemonConfig(config daemonConfig) error {
	if strings.TrimSpace(config.Label) == "" {
		return errors.New("label is required")
	}
	if strings.TrimSpace(config.InstallPath) == "" {
		return errors.New("install-path is required")
	}
	if config.InstallSRAlias && strings.TrimSpace(config.SRAliasPath) == "" {
		return errors.New("sr-shim-path is required")
	}
	if config.InstallLegacyCXAlias && strings.TrimSpace(config.LegacyCXAliasPath) == "" {
		return errors.New("cx-shim-path is required")
	}
	if strings.TrimSpace(config.LogDir) == "" {
		return errors.New("log-dir is required")
	}
	if strings.TrimSpace(config.WorkingDirectory) == "" {
		return errors.New("working-directory is required")
	}
	if strings.TrimSpace(config.SRSwitchInterval) == "" {
		return errors.New("sr-switch-interval is required")
	}
	if _, err := time.ParseDuration(config.SRSwitchInterval); err != nil {
		return fmt.Errorf("sr-switch-interval must be a Go duration such as 10m: %w", err)
	}
	return nil
}

// installDaemonAlias installs one LaunchAgent alias and reports whether it now
// points at the binary. A foreign alias fails the install unless
// config.ForeignShimWarn is set (sr setup), in which case it is left alone
// and named in a warning.
func installDaemonAlias(config daemonConfig, aliasPath string) (bool, error) {
	err := installBinaryAliasWith(config.InstallPath, aliasPath, config.ForceShims)
	if errors.Is(err, errForeignAlias) && config.ForeignShimWarn != nil {
		fmt.Fprintf(config.ForeignShimWarn, "warning: left %s alone (%v); move it aside and rerun setup, or run install-daemon --force-shims, to install the %s alias\n", aliasPath, errForeignAlias, filepath.Base(aliasPath))
		return false, nil
	}
	return err == nil, err
}

// errForeignAlias reports an existing sr/cx at the alias path that is not
// Subrouter's, which an install refuses to delete without --force-shims.
var errForeignAlias = errors.New("not a subrouter binary or a symlink to one")

// subrouterMainPackage is this binary's main package. A Subrouter built before
// PATCHES 106 renamed the module, upstream's releases among them, carries
// preRenameMainPackage, and its sr and cx are still Subrouter's to replace.
const (
	subrouterMainPackage = "github.com/discordwell/subrouter/cmd/subrouter"
	preRenameMainPackage = "github.com/manaflow-ai/subrouter/cmd/subrouter"
)

// installBinaryAlias points shimPath at subrouterPath, replacing only an
// existing alias that is already Subrouter's.
func installBinaryAlias(subrouterPath, shimPath string) error {
	return installBinaryAliasWith(subrouterPath, shimPath, false)
}

// installBinaryAliasWith is installBinaryAlias; force also replaces a file or
// symlink that belongs to another tool. The new link is created beside the
// alias and renamed over it, so a failure never leaves the path empty.
func installBinaryAliasWith(subrouterPath, shimPath string, force bool) error {
	if err := os.MkdirAll(filepath.Dir(shimPath), 0o755); err != nil {
		return err
	}
	subrouterPath, err := filepath.Abs(subrouterPath)
	if err != nil {
		return err
	}
	shimPath, err = filepath.Abs(shimPath)
	if err != nil {
		return err
	}
	if sameFile(subrouterPath, shimPath) {
		return nil
	}
	if !force {
		ours, err := isSubrouterAlias(shimPath)
		if err != nil {
			return err
		}
		if !ours {
			return fmt.Errorf("refusing to replace %s: %w; move it aside or rerun with --force-shims", shimPath, errForeignAlias)
		}
	}
	if info, err := os.Lstat(shimPath); err == nil && info.IsDir() {
		return fmt.Errorf("refusing to replace %s: it is a directory", shimPath)
	}
	tmp := fmt.Sprintf("%s.tmp-%d", shimPath, os.Getpid())
	_ = os.Remove(tmp)
	if err := os.Symlink(subrouterPath, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, shimPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// isSubrouterAlias reports whether path is absent or already Subrouter's: a
// symlink whose target is named subrouter (including a dangling link left by
// an older install path) or resolves to a Subrouter binary, or a regular file
// that is a Subrouter binary.
func isSubrouterAlias(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return false, err
		}
		if filepath.Base(target) == "subrouter" {
			return true, nil
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return false, nil
		}
		return isSubrouterBinary(resolved), nil
	case info.Mode().IsRegular():
		return isSubrouterBinary(path), nil
	default:
		return false, nil
	}
}

func isSubrouterBinary(path string) bool {
	info, err := buildinfo.ReadFile(path)
	return err == nil && isSubrouterMainPackage(info.Path)
}

func isSubrouterMainPackage(path string) bool {
	return path == subrouterMainPackage || path == preRenameMainPackage
}

func installCurrentExecutable(destination string) error {
	source, err := os.Executable()
	if err != nil {
		return err
	}
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	destination, err = filepath.Abs(destination)
	if err != nil {
		return err
	}
	if sameFile(source, destination) {
		return nil
	}

	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()

	tmp := destination + ".tmp"
	output, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, destination)
}

func sameFile(left, right string) bool {
	leftInfo, leftErr := os.Stat(left)
	rightInfo, rightErr := os.Stat(right)
	if leftErr != nil || rightErr != nil {
		return false
	}
	return os.SameFile(leftInfo, rightInfo)
}

// restartLaunchAgent boots the agent out and back in. It asks launchd for
// nothing unless this shell is in the GUI login (requireAquaLaunchd, PATCHES
// §47): the bootout below lands from a background session that the bootstrap
// is then refused in, and its error used to be thrown away.
func restartLaunchAgent(home, plistPath, label string, runner taskRunner) error {
	if err := requireAquaLaunchd(); err != nil {
		return err
	}
	uid := strconv.Itoa(os.Getuid())
	domain := "gui/" + uid
	service := domain + "/" + label
	// The watchdog job (ops/PATCHES.md §81) loads an unloaded job within about
	// 5 s; between this bootout and bootstrap it would win the race and fail
	// the bootstrap. The stop is announced for that gap only: withdrawn however
	// the bootstrap ends, so a failed restart is still the watchdog's to repair.
	announceWatchdogStop(home, label, 5*time.Minute)
	defer withdrawWatchdogStop(home, label)
	_ = runner.Run("launchctl", "bootout", domain, plistPath)
	if err := runner.Run("launchctl", "bootstrap", domain, plistPath); err != nil {
		return err
	}
	return runner.Run("launchctl", "kickstart", "-k", service)
}

// watchdogStopMarkerHook sees the label of every stop marker announced or
// withdrawn. The tests fail through it on the live job's label.
var watchdogStopMarkerHook = func(label string) {}

// watchdogStopMarker is the stop marker the watchdog job reads for label: the
// file subrouter-watchdog.sh `hold` writes, always under ~/.subrouter.
func watchdogStopMarker(home, label string) string {
	watchdogStopMarkerHook(label)
	return filepath.Join(home, ".subrouter", "watchdog-stop."+label)
}

// announceWatchdogStop tells the watchdog job to leave label unloaded for
// hold. It is best effort: without it the watchdog may load the job early,
// which is what happened before there was a marker.
func announceWatchdogStop(home, label string, hold time.Duration) {
	path := watchdogStopMarker(home, label)
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	body := fmt.Sprintf("label=%s\nuntil=%d\nby=%s (pid %d)\n",
		label, time.Now().Add(hold).Unix(), programBase(), os.Getpid())
	_ = writeFileAtomic(path, []byte(body), 0o644)
}

func withdrawWatchdogStop(home, label string) {
	_ = os.Remove(watchdogStopMarker(home, label))
}

type commandRunner struct{}

// Run executes a command and includes its combined output in failures.
func (commandRunner) Run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

// Output runs a command and returns its standard output with a contextual error.
func (commandRunner) Output(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	output, err := cmd.Output()
	if err != nil {
		return output, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return output, nil
}

func launchAgentPath(home, label string) string {
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func defaultDaemonPath(installPath string) string {
	return strings.Join([]string{
		filepath.Dir(installPath),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	}, ":")
}

func daemonCloudConfigPath(home string) (string, error) {
	path := strings.TrimSpace(os.Getenv("SUBROUTER_CLOUD_CONFIG"))
	if path == "" {
		path = filepath.Join(home, ".config", "subrouter", "cloud.json")
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve cloud config path: %w", err)
	}
	return absolute, nil
}

func launchAgentPlist(config daemonConfig, home string) (string, error) {
	cloudConfigPath, err := daemonCloudConfigPath(home)
	if err != nil {
		return "", err
	}
	data := struct {
		Label            string
		Home             string
		Path             string
		InstallPath      string
		TranscriptsDir   string
		HasTranscripts   bool
		SRSwitchInterval string
		LogPath          string
		ErrorLogPath     string
		WorkingDirectory string
		CloudConfigPath  string
		ControlSocket    string
		Kept             []launchAgentEnvEntry
	}{
		Label:            escapeXMLString(config.Label),
		Home:             escapeXMLString(home),
		Path:             escapeXMLString(config.Path),
		InstallPath:      escapeXMLString(config.InstallPath),
		TranscriptsDir:   escapeXMLString(config.TranscriptsDir),
		HasTranscripts:   strings.TrimSpace(config.TranscriptsDir) != "",
		SRSwitchInterval: escapeXMLString(config.SRSwitchInterval),
		LogPath:          escapeXMLString(filepath.Join(config.LogDir, "subrouter.log")),
		ErrorLogPath:     escapeXMLString(filepath.Join(config.LogDir, "subrouter.err.log")),
		WorkingDirectory: escapeXMLString(config.WorkingDirectory),
		CloudConfigPath:  escapeXMLString(cloudConfigPath),
	}
	stateDir := filepath.Join(home, ".subrouter")
	// Keys are re-escaped; values are the file's own bytes and go in as they are.
	for _, entry := range config.KeepEnvironment {
		data.Kept = append(data.Kept, launchAgentEnvEntry{Key: escapeXMLString(entry.Key), Value: entry.Value})
		if value, ok := launchAgentEnvString(entry); ok && value != "" && entry.Key == "SUBROUTER_STATE_DIR" {
			stateDir = value
		}
	}
	data.ControlSocket = escapeXMLString(filepath.Join(stateDir, "supervisor.sock"))

	var out bytes.Buffer
	if err := launchAgentTemplate.Execute(&out, data); err != nil {
		return "", err
	}
	return out.String(), nil
}

func escapeXMLString(value string) string {
	var out bytes.Buffer
	_ = xml.EscapeText(&out, []byte(value))
	return out.String()
}

var launchAgentTemplate = template.Must(template.New("launch-agent").Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>EnvironmentVariables</key>
	<dict>
		<key>HOME</key>
		<string>{{.Home}}</string>
		<key>PATH</key>
		<string>{{.Path}}</string>
		{{range .Kept}}<key>{{.Key}}</key>
		{{.Value}}
		{{end}}</dict>
	<key>KeepAlive</key>
	<true/>
	<key>Label</key>
	<string>{{.Label}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{.InstallPath}}</string>
		<string>supervise</string>
		<string>--control-socket</string>
		<string>{{.ControlSocket}}</string>
		<string>--worker-bin</string>
		<string>{{.InstallPath}}</string>
		<string>--</string>
		<string>--cloud-config</string>
		<string>{{.CloudConfigPath}}</string>
		{{if .HasTranscripts}}<string>--transcripts</string>
		<string>{{.TranscriptsDir}}</string>
		{{end}}<string>--sr-switch-interval</string>
		<string>{{.SRSwitchInterval}}</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>StandardErrorPath</key>
	<string>{{.ErrorLogPath}}</string>
	<key>StandardOutPath</key>
	<string>{{.LogPath}}</string>
	<key>WorkingDirectory</key>
	<string>{{.WorkingDirectory}}</string>
</dict>
</plist>
`))

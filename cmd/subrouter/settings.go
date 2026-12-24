package main

import (
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"runtime"
	"slices"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// serveSettings is what the owner of this machine decided, and where it stood.
type serveSettings struct {
	settings config.Settings
	// fromFile: config.json is in force, and none of the places from before counts.
	fromFile bool
	old      oldSettings
	oldFixed oldSettings // what of it flags and variables say
	// openedBefore are the two addresses that the service file opens. Until the supervisor reads config.json itself, they are
	// served beside those that the file names. Under a supervisor listen is its address, or "" when that cannot be told.
	openedBefore     struct{ listen, public string }
	supervised       bool
	supervisorSocket string // where it takes commands
	untold           string // why the supervisor's address cannot be told
}

// readSettings reads config.json, or on a machine without it the places from before (settings_old.go). Everything after it
// goes by w.settings, and by the flags that it fills.
func (w *worker) readSettings() error {
	stateDir := storepath.StateDir()
	old, err := w.oldSettings()
	w.old, w.settings = old, old.Settings
	if w.fromFile = config.Exists(stateDir); !w.fromFile {
		for _, problem := range old.problems {
			slog.Error(problem)
		}
		return err
	}
	settings, problems, broken, err := config.Load(stateDir)
	if err != nil {
		return fmt.Errorf("%w. Correct it, or move it and its good copy away: without both the settings from before count", err)
	}
	w.settings = settings
	if broken != nil {
		slog.Error("config.json cannot be used; the last good copy of it counts", "error", broken)
	} else if err := config.KeepGood(stateDir); err != nil {
		slog.Warn("no copy of config.json is kept for a day on which it cannot be used", "error", err)
	}
	for _, problem := range problems {
		slog.Warn("config.json: " + problem)
	}
	for _, disagreement := range old.disagreements(settings) {
		slog.Warn("a setting from before config.json does not count any more", "it", disagreement)
	}
	if shared := old.stands["shared tokens"]; shared != "" {
		slog.Info("a shared token opens nothing beside config.json; each caller has a token of its own (subrouter token list)", "from", shared)
	}
	*w.addr, *w.publicAddr, *w.claudeSocketFlag = settings.Listen, settings.PublicListen, settings.ClaudeSocket
	level, _ := daemonLogLevel(settings.LogLevel)
	slog.SetLogLoggerLevel(level)
	proxy.SetMemoryLimit(memoryLimit(settings.Memory))
	return nil
}

// memoryLimit is Go's limit for this process: the setting, else 60% of a Linux machine's memory. A Mac gets none.
func memoryLimit(set config.Size) int64 {
	if set > 0 {
		return int64(set)
	}
	if total := machineMemory(); runtime.GOOS == "linux" && total > 0 {
		return total / 10 * 6
	}
	return math.MaxInt64
}

// machineMemory is this machine's memory in bytes, 0 where it is not known.
func machineMemory() int64 {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	var total int64 // in kB, on the first line
	if _, err := fmt.Sscanf(string(raw), "MemTotal: %d", &total); err != nil {
		return 0
	}
	return total << 10
}

// settingsFile is config.json where it is in force, else the file from before.
func (w *worker) settingsFile(before string) string {
	if w.fromFile {
		return config.PathIn(storepath.StateDir())
	}
	return before
}

func (w *worker) keptShares() map[string]float64 {
	kept := map[string]float64{}
	for name, account := range w.settings.Accounts {
		if account.Keep > 0 {
			kept[name] = account.Keep
		}
	}
	return kept
}

func (w *worker) pinnedOnly() (names []string) {
	for _, name := range slices.Sorted(maps.Keys(w.settings.Accounts)) {
		if w.settings.Accounts[name].PinnedOnly {
			names = append(names, name)
		}
	}
	return names
}

// settingsReport is what `sr config`, `sr status`, `sr doctor` and the health body say about the settings, as they stand now:
// the file may have changed since this worker read it. No token is in it.
func (w *worker) settingsReport() proxy.SettingsReport {
	report := proxy.SettingsReport{File: w.fromFile, Settings: w.settings.Masked(), Supervisor: w.supervisorSocket, Untold: w.untold}
	stateDir := storepath.StateDir()
	if !w.fromFile {
		report.Before = maps.Clone(w.old.stands)
		if config.Exists(stateDir) {
			report.Waiting = []string{config.FileName}
		}
		return report
	}
	report.Disagree = w.old.disagreements(w.settings)
	now, problems, broken, err := config.Now(stateDir)
	if err != nil {
		report.Broken = err.Error()
		return report
	}
	if report.Problems = problems; broken != nil {
		report.Broken = broken.Error()
	}
	// The boxes and the turns count at once, and all else with the next worker.
	runs := w.settings
	runs.Boxes, runs.Turns = now.Boxes, now.Turns
	if runs.Token != "" && now.Token == "" { // so does this: whoever is here is served without one
		runs.Token, report.TokenGone = "", true
	} else if _, good := w.machineTokens(); len(good) > 1 {
		report.OldTokenGood = true
	}
	runs.Accounts, now.Accounts = withTurnsOf(runs.Accounts, now.Accounts), withTurnsOf(now.Accounts, now.Accounts)
	report.Waiting = config.Differ(runs, now)
	report.Settings = runs.Masked()
	return report
}

// boxes are the machines that this one knows, as they stand now.
func (w *worker) boxes() []config.Box {
	if !w.fromFile {
		return w.settings.Boxes
	}
	settings, _, _, _ := config.Now(storepath.StateDir())
	return settings.Boxes
}

// withTurnsOf is accounts with the turns that now gives each of them, and without those of which nothing is said.
func withTurnsOf(accounts, now map[string]config.Account) map[string]config.Account {
	with := map[string]config.Account{}
	for name, account := range accounts {
		account.Turns = 0
		with[name] = account
	}
	for name, account := range now {
		if runs := with[name]; account.Turns > 0 {
			runs.Turns = account.Turns
			with[name] = runs
		}
	}
	maps.DeleteFunc(with, func(_ string, account config.Account) bool { return account == config.Account{} })
	return with
}

// clientToken is what this machine's own programs show their daemon, when the file says so.
func clientToken() (token string, fromFile bool) {
	stateDir := storepath.StateDir()
	if !config.Exists(stateDir) {
		return "", false
	}
	settings, _, _, _ := config.Load(stateDir)
	return string(settings.Token), true
}

// machineTokens is what a caller on this machine shows, when the file sets a token: what it says now, which sr gives a new agent,
// and each that it named since this worker started, which the agents since then were given. None is asked while the file names
// none, since sr has none to give then, nor when it named none at the start.
func (w *worker) machineTokens() (asked bool, good []string) {
	if !w.fromFile {
		return false, nil // cloud.json's is the proxy token there
	}
	now, since := config.Tokens(storepath.StateDir())
	for _, token := range append([]config.Secret{w.settings.Token}, since...) {
		if token != "" && !slices.Contains(good, string(token)) {
			good = append(good, string(token))
		}
	}
	return now != "" && w.settings.Token != "", good
}

// claudeSocketEnv is the environment for the Claude socket. A supervisor from before config.json opens the socket that its own
// environment names, whatever the file says, and what comes in there needs the guard. Else the file alone counts.
func (w *worker) claudeSocketEnv(name string) string {
	if w.fromFile && name == claudeSocketEnv && !w.supervised {
		return ""
	}
	return os.Getenv(name)
}

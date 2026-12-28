package main

import (
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/buildversion"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// serveSettings is what the owner of this machine decided.
type serveSettings struct {
	settings config.Settings
	// opened are the two addresses that the service file opens. Until the supervisor reads config.json itself, they are served
	// beside those that the file names. Under a supervisor listen is its address, or "" when that cannot be told.
	opened           struct{ listen, public string }
	publicHanded     bool // the supervisor has opened.public open and hands over what comes there
	supervised       bool
	handed           map[string]net.Listener // the sockets of a supervisor that only holds them (serve_handed.go)
	supervisorSocket string                  // where it takes commands
	program          string                  // the file that it starts, where it cannot be asked for that
	untold           string                  // why the supervisor's address cannot be told
}

// readSettings reads config.json, which holds every setting of this machine. Everything after it goes by w.settings, and by the
// addresses that it fills.
func (w *worker) readSettings() error {
	stateDir := storepath.StateDir()
	w.opened.listen, w.opened.public = *w.addr, strings.TrimSpace(*w.publicAddr)
	var err error
	if w.handed, err = handedSockets(); err != nil {
		return err
	}
	if w.supervised = strings.TrimSpace(os.Getenv(inheritedListenerFDEnv)) != ""; w.handed != nil {
		w.supervisorSocket = os.Getenv(supervisorSocketEnv)
	} else if w.supervised {
		supervisor, err := supervisorOf(parentArgs)
		if err != nil {
			w.untold = err.Error()
			slog.Error("the address that the supervisor opens cannot be told", "error", err)
		}
		w.opened.listen, w.supervisorSocket, w.program = supervisor.Addr, supervisor.ControlSocket, supervisor.WorkerBin
	}
	w.publicHanded = os.Getenv(publicListenerFDEnv) != ""
	old := w.ownPlaces(stateDir)
	if err := old.notWithLess(); err != nil {
		return err
	}
	settings, problems, broken, err := config.Load(stateDir)
	if err != nil {
		return fmt.Errorf("%w. Correct it. To begin anew, remove both", err)
	}
	w.settings = settings
	if w.handed != nil { // its supervisor opened what this file says
		w.opened.listen, w.opened.public = settings.Listen, settings.PublicListen
	}
	moved := slices.DeleteFunc(old.say(), func(place string) bool { // an installer writes the same address into both
		return place == "--addr" && w.opened.listen == settings.Listen || place == "--public-addr" && (w.publicHanded || w.opened.public == settings.PublicListen)
	})
	if len(moved) > 0 {
		slog.Info("these do not count: config.json has every setting of this machine", "not read", strings.Join(moved, " "))
	}
	if broken != nil {
		slog.Error("config.json cannot be used; the last good copy of it counts", "error", broken)
	} else if err := config.KeepGood(stateDir); err != nil && config.Exists(stateDir) {
		slog.Warn("no copy of config.json is kept for a day on which it cannot be used", "error", err)
	}
	for _, problem := range append(problems, w.besideTheFile(settings)...) {
		slog.Warn("config.json: " + problem)
	}
	if len(settings.Boxes) > 0 {
		slog.Info("this machine uses its boxes, with a remote.key or without one; `sr box remove <name>` takes one off", "boxes", strings.Join(boxNames(settings.Boxes), " "))
	}
	*w.addr, *w.publicAddr = settings.Listen, settings.PublicListen
	if *w.publicAddr == "" && w.publicHanded {
		*w.publicAddr = w.opened.public
	}
	level, _ := daemonLogLevel(settings.LogLevel)
	slog.SetLogLoggerLevel(level)
	debug.SetMemoryLimit(memoryLimit(settings.Memory))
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
	report := proxy.SettingsReport{Settings: w.settings.Masked(), Supervisor: w.supervisorSocket, Untold: w.untold, Program: w.program, PID: os.Getpid(), Version: buildversion.Version()}
	stateDir := storepath.StateDir()
	now, problems, broken, err := config.Now(stateDir)
	if err != nil {
		report.Broken = err.Error()
		return report
	}
	if report.Problems = append(slices.Clone(problems), w.besideTheFile(now)...); broken != nil {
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

func boxNames(boxes []config.Box) (names []string) {
	for _, box := range boxes {
		names = append(names, box.Name)
	}
	return names
}

// boxes are the machines that this one knows, as they stand now.
func (w *worker) boxes() []config.Box {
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

// clientToken is what this machine's own programs show their daemon, "" when none is asked.
func clientToken() string {
	settings, _, _, _ := config.Load(storepath.StateDir())
	return string(settings.Token)
}

// clientTokenFor is clientToken for this machine's own daemon, and "" for any other address.
func clientTokenFor(targetBaseURL string) string {
	if !loopbackEndpoint(targetBaseURL) || !sameEndpoint(targetBaseURL, localBaseURL()) {
		return ""
	}
	return clientToken()
}

// machineTokens is what a caller on this machine shows, when the file sets a token: what it says now, which sr gives a new agent,
// and each that it named since this worker started, which the agents since then were given. None is asked while the file names
// none, since sr has none to give then, nor when it named none at the start.
func (w *worker) machineTokens() (asked bool, good []string) {
	now, since := config.Tokens(storepath.StateDir())
	for _, token := range append([]config.Secret{w.settings.Token}, since...) {
		if token != "" && !slices.Contains(good, string(token)) {
			good = append(good, string(token))
		}
	}
	return now != "" && w.settings.Token != "", good
}

// claudeSocketEnv is the environment for the Claude socket. A supervisor from before config.json opens the socket that its own
// environment names, whatever the file says, and what comes in there needs the guard. So does a socket that this worker was handed,
// whatever the file says by now. Else the file alone counts.
func (w *worker) claudeSocketEnv(name string) string {
	if claude := w.handed[handedClaude]; name == claudeSocketEnv && claude != nil {
		return claude.Addr().String()
	}
	if name == claudeSocketEnv && (!w.supervised || w.handed != nil) {
		return ""
	}
	return os.Getenv(name)
}

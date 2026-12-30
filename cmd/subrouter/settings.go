package main

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/buildversion"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// serveSettings is what the owner of this machine decided.
type serveSettings struct {
	settings config.Settings // as they stood when this worker started
	// inForce is what this worker goes by now. A change of the file gets there by takeSettings alone, and to everybody who holds a
	// value by apply.
	inForce atomic.Pointer[config.Settings]
	taking  sync.Mutex
	file    config.Settings // what takeSettings read last
	said    []string        // what it found wrong there, and what waits there for the next worker
	waits   string
	// opened are the two addresses that the service file opens. Until the supervisor reads config.json itself, they are served
	// beside those that the file names. Under a supervisor listen is its address, or "" when that cannot be told.
	opened           struct{ listen, public string }
	publicHanded     bool // the supervisor has opened.public open and hands over what comes there
	supervised       bool
	handed           map[string]net.Listener // the sockets of a supervisor that only holds them (serve_handed.go)
	supervisorSocket string                  // where it takes commands
	program          string                  // the file that it starts, where it cannot be asked for that
	supervisorFile   string                  // and the one that it was started from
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
		w.opened.listen, w.supervisorSocket, w.program, w.supervisorFile = supervisor.Addr, supervisor.ControlSocket, supervisor.WorkerBin, supervisor.file
	}
	w.publicHanded = os.Getenv(publicListenerFDEnv) != ""
	old := w.ownPlaces(stateDir)
	begun := old.beginSaying()
	settings, problems, broken, err := config.Load(stateDir)
	if err != nil {
		return fmt.Errorf("%w. Correct it. To begin anew, remove both", err)
	}
	w.settings, w.said = settings, problems
	if w.handed != nil { // its supervisor opened what this file says
		w.opened.listen, w.opened.public = settings.Listen, settings.PublicListen
	}
	moved := slices.DeleteFunc(slices.Sorted(maps.Keys(old.say())), func(place string) bool { // an installer writes the same address into both
		return place == "--addr" && w.opened.listen == settings.Listen || place == "--public-addr" && (w.publicHanded || w.opened.public == settings.PublicListen)
	})
	if len(moved) > 0 && !begun { // else it has just said what became of them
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
	w.apply(settings)
	return nil
}

// apply has this worker go by settings. serve calls it as soon as it has read the file, again once there is a server, and after
// each change of the file (takeSettings).
func (w *worker) apply(settings config.Settings) {
	config.Enforce(settings.Rules)
	level, _ := daemonLogLevel(settings.LogLevel)
	daemonLevel.Set(level)
	proxy.SetAutoReset(w.claimsResets(settings))
	proxy.SetSelfStartWeek(settings.StartCodexWeeks)
	w.server.Lifecycle.LimitMemory(memoryLimit(settings.Memory))
	w.server.PeerSet.Take(settings)
	turns, pinnedOnly := map[string]int{}, []string{}
	for name, account := range settings.Accounts {
		if account.Turns > 0 {
			turns[name] = account.Turns
		}
		if account.PinnedOnly {
			pinnedOnly = append(pinnedOnly, name)
		}
	}
	if settings.Host() != "" && w.accountRef != nil { // before the store is open there is nothing to claim
		if claimed, err := accounts.DefaultCodexStoreForReadOnlyInspection().ClaimLogins(); err != nil {
			slog.Error("a Codex login could not be claimed, so a copy of this folder can renew it too", "do", "look at the record that the error names", "host", settings.Host(), "error", err)
		} else if claimed > 0 {
			slog.Info("Codex logins are claimed for this host; no other one renews them", "host", settings.Host(), "logins", claimed)
		}
	}
	w.accountRef.SetTurns(settings.TurnsPerAccount, turns)
	w.accountRef.SetPinOnlyAccounts(pinnedOnly)
	w.inForce.Store(&settings)
}

// claimsResets is whose saved resets this worker uses by itself: by what config.json says, and where it says nothing, by upstream's
// flag, which was about Codex's alone.
func (w *worker) claimsResets(settings config.Settings) proxy.AutoResetMode {
	switch {
	case settings.ClaimResets != nil && *settings.ClaimResets:
		return proxy.AutoResetReal
	case settings.ClaimResets == nil && w.claims:
		return proxy.AutoResetCodex
	}
	return proxy.AutoResetShadow
}

// settingsEvery is how soon a change of config.json counts when nobody asks this worker for its settings before.
const settingsEvery = 2 * time.Second

// followSettings has this worker go by config.json for as long as it serves.
func (w *worker) followSettings(ctx context.Context) {
	ticker := time.NewTicker(settingsEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.takeSettings()
		}
	}
}

// takeSettings reads the file if it changed, goes by what it says, and logs each change once. It returns what counts of the file now.
func (w *worker) takeSettings() (now config.Settings, problems []string, broken, err error) {
	w.taking.Lock()
	defer w.taking.Unlock()
	if now, problems, broken, err = config.Now(storepath.StateDir()); err != nil {
		return now, nil, broken, err
	}
	says := slices.Clone(problems)
	if broken != nil {
		says = []string{"it cannot be used, and what counted before goes on counting: " + broken.Error()}
	}
	if slices.Equal(says, w.said) && reflect.DeepEqual(now, w.file) {
		return now, problems, broken, nil // as each two seconds but for a few in a year
	}
	for _, word := range says {
		if !slices.Contains(w.said, word) {
			slog.Warn("config.json: " + word)
		}
	}
	w.file, w.said = now, says
	was, taken := *w.inForce.Load(), w.settings.Taking(now)
	if waits := strings.Join(config.Differ(taken, now), " "); waits != w.waits {
		if w.waits = waits; waits != "" {
			slog.Info("changed in config.json, and counts with the next worker", "settings", waits)
		}
	}
	if len(config.Differ(was, taken)) == 0 {
		return now, problems, broken, nil
	}
	w.apply(taken)
	values := map[string][2]string{}
	for i, settings := range []config.Settings{was, taken} {
		mode := w.claimsResets(settings)
		settings.ClaimResets = new(mode != proxy.AutoResetShadow)
		for _, line := range configLines(settings.Masked()) {
			if line[0] == "claim_resets" && mode == proxy.AutoResetCodex {
				line[1] = codexAlone
			}
			value := values[line[0]]
			value[i] = line[1]
			values[line[0]] = value
		}
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if value := values[key]; value[0] != value[1] {
			slog.Info("a setting changed", "setting", key, "from", value[0], "to", value[1])
		}
	}
	for _, box := range taken.Boxes { // of these the lines above say only whether there is one
		i := slices.IndexFunc(was.Boxes, func(b config.Box) bool { return b.Name == box.Name })
		if i < 0 {
			continue
		}
		var anew []string
		for _, one := range [][3]string{{"token", string(was.Boxes[i].Token), string(box.Token)}, {"admin token", string(was.Boxes[i].AdminToken), string(box.AdminToken)}, {"pin", was.Boxes[i].Pin, box.Pin}} {
			if one[1] != one[2] && one[1] != "" && one[2] != "" {
				anew = append(anew, one[0])
			}
		}
		if len(anew) > 0 {
			slog.Info("a setting changed", "setting", "boxes."+box.Name, "new", strings.Join(anew, ", "))
		}
	}
	return now, problems, broken, nil
}

// memoryLimit is Go's limit for this process: the setting, else 60% of a Linux machine's memory. A Mac gets none.
func memoryLimit(set config.Size) int64 {
	if set > 0 {
		return int64(set)
	}
	if total := machineMemory("MemTotal"); runtime.GOOS == "linux" && total > 0 {
		return total / 10 * 6
	}
	return math.MaxInt64
}

func (w *worker) keptShares() map[string]float64 {
	kept := map[string]float64{}
	for name, account := range w.inForce.Load().Accounts {
		if account.Keep > 0 {
			kept[name] = account.Keep
		}
	}
	return kept
}

// goLast is the accounts that take a new chat only once no other has room.
func (w *worker) goLast() map[string]bool {
	names := map[string]bool{}
	for name, account := range w.inForce.Load().Accounts {
		if account.Last {
			names[name] = true
		}
	}
	return names
}

// settingsReport is what `sr config`, `sr status`, `sr doctor` and the health body say about the settings, as they stand now:
// the file may have changed since this worker read it. No token is in it.
func (w *worker) settingsReport() proxy.SettingsReport {
	report := proxy.SettingsReport{Settings: w.settings.Masked(), Supervisor: w.supervisorSocket, Untold: w.untold, Program: w.program, SupervisorFile: w.supervisorFile, PID: os.Getpid(), Version: buildversion.Version()}
	report.Begun = begunIn(storepath.StateDir(), w.server.AccessTokens.Path())
	tokens, _ := w.server.AccessTokens.Summary()
	report.TokensEnd = tokens.ExpiringSoon
	now, problems, broken, err := w.takeSettings()
	if err != nil {
		report.Broken = err.Error()
		return report
	}
	if report.Problems = append(slices.Clone(problems), w.besideTheFile(now)...); broken != nil {
		report.Broken = broken.Error()
	}
	runs := *w.inForce.Load()
	_, good := w.machineTokens()
	report.TokenGone = w.settings.Token != "" && runs.Token == ""
	report.OldTokenGood = !report.TokenGone && len(good) > 1
	report.Waiting = config.Differ(runs, now)
	if runs.PayWhenPlansAreSpent == "" {
		report.PaidOff = w.server.PaidWaysOff("", "")
	}
	report.Settings, report.ClaimsByFlag = runs.Masked(), runs.ClaimResets == nil && w.claims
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
	_, _, _, _ = w.takeSettings()
	return w.inForce.Load().Boxes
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

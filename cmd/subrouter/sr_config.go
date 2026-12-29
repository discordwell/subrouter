package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// `sr config` shows what this machine's daemon runs with, and changes config.json:
//
//	sr config
//	sr config set <key> <value>
//	sr config set token --from <file|->
//	sr config unset <key>
//
// A key is a line of what `sr config` shows, such as listen or accounts.work.keep. A box is not set here.

func (r srRunner) config(ctx context.Context, args []string) error {
	switch {
	case len(args) == 0:
		return r.showConfig(ctx)
	case len(args) == 4 && args[0] == "set" && args[1] == "token" && args[2] == "--from":
		token, err := r.readTokenFile(args[3])
		if err != nil {
			return err
		}
		return r.changeConfig(ctx, "token", &token)
	case len(args) == 3 && args[0] == "set" && args[1] == "token":
		return errors.New("a token is not typed on a command line, where others can read it: sr config set token --from <file|->")
	case len(args) == 3 && args[0] == "set":
		return r.changeConfig(ctx, args[1], &args[2])
	case len(args) == 2 && args[0] == "unset":
		return r.changeConfig(ctx, args[1], nil)
	}
	return r.usageError("config " + args[0])
}

// fetchSettings asks this machine's daemon what it runs with. available is false for a daemon from before the page. A variable,
// so that no test of this package reaches the machine's own daemon.
// With ways, it asks each box by each way first.
var fetchSettings = srRunner.daemonSettings

func (r srRunner) daemonSettings(ctx context.Context, ways bool) (report proxy.SettingsReport, available bool, err error) {
	budget, path := lastFiguresBudget, proxy.SettingsPath
	if ways {
		budget, path = waysBudget, path+"?ways=1"
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	available, err = r.daemonPage(ctx, path, &report)
	return report, available, err
}

func (r srRunner) showConfig(ctx context.Context) error {
	stateDir := daemonFolder()
	report, available, err := fetchSettings(r, ctx, true)
	if err != nil || !available {
		settings, problems, broken, loadErr := config.Load(stateDir)
		if loadErr != nil {
			return loadErr
		}
		report = proxy.SettingsReport{Settings: settings.Masked(), Problems: problems}
		if broken != nil {
			report.Broken = broken.Error()
		}
		fmt.Fprintln(r.out, "No daemon answers here. This is what the file says.")
	}
	if err := r.printSettings(report); err != nil {
		return err
	}
	for _, line := range settingsNotes(report, r.programOrSubrouter()) {
		fmt.Fprintln(r.out, line)
	}
	return nil
}

// printSettings is the table of the settings, each with its value and whether config.json says it.
func (r srRunner) printSettings(report proxy.SettingsReport) error {
	table := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "SETTING\tVALUE\tFROM")
	defaults := map[string]string{}
	for _, line := range configLines(config.Default()) {
		defaults[line[0]] = line[1]
	}
	for _, line := range configLines(report.Settings) {
		from := "default"
		switch {
		case line[1] != defaults[line[0]]:
			from = config.FileName
		case line[1] == "":
			line[1] = "-"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\n", line[0], line[1], from)
	}
	return table.Flush()
}

// configLines is each setting and its value, as config.json names it.
func configLines(settings config.Settings) (lines [][2]string) {
	value := reflect.ValueOf(settings)
	for i := range value.NumField() {
		key, _, _ := strings.Cut(value.Type().Field(i).Tag.Get("json"), ",")
		switch field := value.Field(i).Interface().(type) {
		case map[string]config.Account:
			for _, name := range slices.Sorted(maps.Keys(field)) {
				var said []string
				if a := field[name]; a.Keep > 0 {
					said = append(said, "keep "+strconv.FormatFloat(a.Keep, 'g', -1, 64))
				}
				if field[name].PinnedOnly {
					said = append(said, "pinned_only")
				}
				if field[name].Turns > 0 {
					said = append(said, "turns "+strconv.Itoa(field[name].Turns))
				}
				lines = append(lines, [2]string{key + "." + name, strings.Join(said, ", ")})
			}
		case []config.Box:
			for _, box := range field {
				said := []string{redactedURL(box.Address)}
				for word, has := range map[string]bool{"near " + box.Near: box.Near != "", "ssh " + box.SSH: box.SSH != "", "no pin": box.Pin == "", "no token": box.Token == "",
					"admin token": box.AdminToken != "", "shares clients": box.SharesClients} {
					if has {
						said = append(said, word)
					}
				}
				slices.Sort(said[1:])
				lines = append(lines, [2]string{key + "." + box.Name, strings.Join(said, ", ")})
			}
		case config.Access:
			lines = append(lines, [2]string{key, strings.Join(append(slices.Clone(field.Users), field.Tags...), ", ")})
		default:
			if key != "-" {
				lines = append(lines, [2]string{key, fmt.Sprint(field)})
			}
		}
	}
	return lines
}

// printSettingsNotes says under a table what is wrong with the settings of this machine, if anything is.
func (r srRunner) printSettingsNotes(ctx context.Context) {
	report, available, err := fetchSettings(r, ctx, true)
	if err != nil || !available {
		return // the table came from the same daemon, so it is one from before the page
	}
	if notes := settingsNotes(report, r.programOrSubrouter()); len(notes) > 0 {
		fmt.Fprintf(r.out, "\nSettings of this machine:\n  %s\n", strings.Join(notes, "\n  "))
	}
	if report.Supervisor == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, lastFiguresBudget)
	defer cancel()
	var now supervisorStatus // it says nothing while all is well, and nothing to a user who may not ask it
	if askSupervisor(ctx, report.Supervisor, http.MethodGet, "supervisor-status", nil, &now) != nil {
		return
	}
	if now.Starts == "" && report.Callers != nil { // it is from before 2026-12-27, and the daemon is not
		now.Says = append(now.Says, oldSupervisor(report, now.Version))
	}
	if len(now.Says) > 0 {
		fmt.Fprintf(r.out, "\n%s\n", strings.Join(now.Says, "\n"))
	}
}

// oldSupervisor says how a supervisor that can't change its own build comes to the one that serves: its process has to start anew. A
// file of its own, as activate-laptop-supervisor.sh gives it on a Mac, would be the old build then too, so that is replaced first.
func oldSupervisor(report proxy.SettingsReport, version string) string {
	said := "The part that holds the sockets is still " + cmp.Or(version, "a build") + ", from before 2026-12-27, which can't change its own build. "
	if file, program := report.SupervisorFile, report.Program; filepath.IsAbs(file) && identityOfFile(file) != identityOfFile(program) {
		said += fmt.Sprintf("It was started from %[2]s, which sr update leaves as it is, so first: `cp %[1]s %[2]s.new && mv %[2]s.new %[2]s`. ", program, file)
	}
	return said + startsAnew()
}

// startsAnew is how a person has the supervisor's process start anew, which ends what runs through it.
func startsAnew() string {
	if runtime.GOOS == "darwin" {
		return "Logging out and in makes it the build that serves"
	}
	return "When nobody works, `sr daemon restart` makes it the build that serves"
}

// settingsNotes is what a person should know about the settings, one line each; none when all is well.
func settingsNotes(report proxy.SettingsReport, program string) (lines []string) {
	if report.Broken != "" {
		lines = append(lines, "config.json cannot be used, and the last good copy of it counts: "+report.Broken)
	}
	for _, problem := range report.Problems {
		lines = append(lines, "config.json: "+problem)
	}
	if report.Untold != "" {
		lines = append(lines, "The address that the supervisor opens cannot be told, so no other is opened beside it: "+report.Untold)
	}
	if report.TokenGone {
		lines = append(lines, tokenGone)
	}
	if report.OldTokenGood {
		lines = append(lines, oldTokenGood(report, program))
	}
	if len(report.Waiting) > 0 {
		lines = append(lines, fmt.Sprintf("Changed since the daemon started: %s. %s", strings.Join(report.Waiting, ", "), nextWorker(report, program)))
	}
	return append(lines, boxNotes(report)...)
}

const tokenGone = "config.json has no token any more, and that counts at once: every program on this machine gets turns without a token."

// oldTokenGood says until when a token from before is taken.
func oldTokenGood(report proxy.SettingsReport, program string) string {
	return "The token from before stays good on this machine until a new worker starts, and an agent that runs with it is refused (401) from then on. " + nextWorker(report, program)
}

// nextWorker says how a change comes to count. A supervisor starts a new worker beside the old one and cuts nobody, where a restart
// of the service cuts every agent on the machine.
func nextWorker(report proxy.SettingsReport, program string) string {
	if report.Supervisor == "" {
		return fmt.Sprintf("It counts after `%s daemon restart`, or with the next deploy.", program)
	}
	return fmt.Sprintf("It counts with the next deploy, or at once and without a cut after `curl -sS -X POST --unix-socket %s http://supervisor/_subrouter/upgrade`.", report.Supervisor)
}

// changeSettings has change work on config.json, and begins one on a new machine. mends is what config.Change takes.
func changeSettings(mends string, change func(*config.Settings) error) error {
	stateDir := daemonFolder()
	if err := placesIn(stateDir).notWithLess(); err != nil {
		return err
	}
	return config.Change(stateDir, mends, change)
}

// beginWithToken gives a new machine a token, which its daemon asks this machine's own programs for and sr gives them.
func beginWithToken() error {
	if config.Exists(daemonFolder()) {
		return nil
	}
	return changeSettings("", func(settings *config.Settings) error {
		settings.Token = config.Secret(rand.Text())
		return nil
	})
}

// changeConfig sets key, or with no value puts it back to its default.
func (r srRunner) changeConfig(ctx context.Context, key string, value *string) error {
	stateDir, agentsGoTo := daemonFolder(), localBaseURL()
	if err := changeSettings(key, func(settings *config.Settings) error {
		before := *settings
		if err := config.Set(settings, key, value); err != nil {
			return err
		}
		return reachable(stateDir, before, *settings)
	}); err != nil {
		return err
	}
	report, _, _ := fetchSettings(r, ctx, false)
	when := nextWorker(report, r.programOrSubrouter())
	switch {
	case key == "turns" || strings.HasSuffix(key, ".turns"):
		when = "The running daemon takes it within two seconds."
	case key == "listen" && localBaseURL() != agentsGoTo:
		when += " Until then no new agent starts here, since sr goes to the address of the file."
	case key == "token" && report.TokenGone:
		when = tokenGone
	case key == "token" && report.OldTokenGood:
		when = oldTokenGood(report, r.programOrSubrouter())
	case key == "token" && value != nil:
		when += " Then an agent that runs already is refused (401), until it is started again: it still sends what it was given."
	}
	fmt.Fprintf(r.out, "%s is set in %s. %s\n", key, config.PathIn(stateDir), when)
	for _, problem := range report.Problems {
		if strings.HasPrefix(problem, key+" ") {
			fmt.Fprintln(r.out, problem)
		}
	}
	return nil
}

// reachable refuses an address that others reach on a machine where they could not be told apart (2026-08-13, 2026-09-24): a
// private one needs an administrator's token, or every caller there would be an administrator, and a public one some token.
func reachable(stateDir string, before, after config.Settings) error {
	checker := accesstoken.NewChecker(accesstoken.PathIn(stateDir), nil)
	if after.Listen != before.Listen && bindAddrRequiresAdminToken(after.Listen) && !checker.HasAdmin() {
		return fmt.Errorf("%s can be reached from other machines, and this daemon has no administrator's token, so each of them would be its administrator. First: subrouter token mint <name> --role admin", after.Listen)
	}
	if counts, _ := checker.Summary(); after.PublicListen != before.PublicListen && after.PublicListen != "" && counts.Active == 0 {
		return fmt.Errorf("nobody could use %s: no token is good here. First: subrouter token mint <name> --role peer", after.PublicListen)
	}
	return nil
}

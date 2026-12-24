package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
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
//	sr config import [--write]
//
// A key is a line of what `sr config` shows, such as listen or accounts.work.keep. A box is not set here.

const configUsage = "usage: sr config\n" +
	"       sr config set <key> <value>\n" +
	"       sr config set token --from <file|->\n" +
	"       sr config unset <key>\n" +
	"       sr config import [--write]"

func (r srRunner) config(ctx context.Context, args []string) error {
	switch {
	case len(args) == 0:
		return r.showConfig(ctx)
	case len(args) == 1 && slices.Contains([]string{"help", "-h", "--help"}, args[0]):
		fmt.Fprintln(r.out, configUsage)
		return nil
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
	case args[0] == "import" && (len(args) == 1 || len(args) == 2 && args[1] == "--write"):
		return r.importConfig(ctx, len(args) == 2)
	}
	return errors.New(configUsage)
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
		if !config.Exists(stateDir) {
			if err == nil {
				err = errors.New("it is of a build from before config.json")
			}
			return fmt.Errorf("this machine has no config.json, and its daemon does not say what it runs with: %w", err)
		}
		settings, problems, broken, loadErr := config.Load(stateDir)
		if loadErr != nil {
			return loadErr
		}
		report = proxy.SettingsReport{File: true, Settings: settings.Masked(), Problems: problems}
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

// printSettings is the table of the settings: each with its value and the place that it comes from.
func (r srRunner) printSettings(report proxy.SettingsReport) error {
	table := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "SETTING\tVALUE\tFROM")
	defaults := map[string]string{}
	for _, line := range configLines(config.Default()) {
		defaults[line[0]] = line[1]
	}
	for _, line := range configLines(report.Settings) {
		key, _, _ := strings.Cut(line[0], ".")
		from := "default"
		switch {
		case !report.File && report.Before[key] != "":
			from = report.Before[key]
		case report.File && line[1] != defaults[line[0]]:
			from = config.FileName
		case key == "listen" && line[1] == "":
			line[1], from = "cannot be told", "the supervisor"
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
				for word, has := range map[string]bool{"near " + box.Near: box.Near != "", "no pin": box.Pin == "", "no token": box.Token == "",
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
}

// settingsNotes is what a person should know about the settings, one line each; none when all is well.
func settingsNotes(report proxy.SettingsReport, program string) (lines []string) {
	if report.Broken != "" {
		lines = append(lines, "config.json cannot be used, and the last good copy of it counts: "+report.Broken)
	}
	for _, problem := range report.Problems {
		lines = append(lines, "config.json: "+problem)
	}
	for _, disagreement := range report.Disagree {
		lines = append(lines, "The file counts: "+disagreement)
	}
	if report.Untold != "" {
		lines = append(lines, "The address that the supervisor opens cannot be told, so no other is opened beside it, and no config.json is begun here: "+report.Untold)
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

// changeFile has change work on config.json, and begins one where nothing stands elsewhere. mends is what config.Change takes.
func (r srRunner) changeFile(ctx context.Context, mends string, change func(*config.Settings) error) error {
	stateDir := daemonFolder()
	startsWeeks := false
	if !config.Exists(stateDir) {
		runs, err := r.mayBegin(ctx)
		if err != nil {
			return err
		}
		startsWeeks = runs.StartCodexWeeks
	}
	return config.Change(stateDir, mends, func(settings *config.Settings) error {
		// On by default before the file and off by default in it: what this daemon does it goes on doing.
		settings.StartCodexWeeks = settings.StartCodexWeeks || startsWeeks
		return change(settings)
	})
}

// changeConfig sets key, or with no value puts it back to its default.
func (r srRunner) changeConfig(ctx context.Context, key string, value *string) error {
	stateDir := daemonFolder()
	if err := r.changeFile(ctx, key, func(settings *config.Settings) error {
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
	case key == "token" && report.TokenGone:
		when = tokenGone
	case key == "token" && report.OldTokenGood:
		when = oldTokenGood(report, r.programOrSubrouter())
	case key == "token" && value != nil:
		when += " Then an agent that runs already is refused (401), until it is started again: it still sends what it was given."
	}
	fmt.Fprintf(r.out, "%s is set in %s. %s\n", key, config.PathIn(stateDir), when)
	return nil
}

// mayBegin keeps a first config.json from switching off the settings from before: with the file, those count no more. It gives
// what the daemon runs with.
func (r srRunner) mayBegin(ctx context.Context) (config.Settings, error) {
	report, available, err := fetchSettings(r, ctx, false)
	switch {
	case err != nil:
		return report.Settings, fmt.Errorf("this machine has no config.json yet, and its daemon does not say what it runs with, which the file would replace: %w", err)
	case !available:
		return report.Settings, errors.New("this machine has no config.json yet, and its daemon is of a build that cannot say what the file would replace")
	case report.File:
		return report.Settings, nil
	case report.Untold != "":
		return report.Settings, fmt.Errorf("this machine has no config.json yet, and the address that its supervisor opens cannot be told, which the file would have to name: %s. Nothing was written", report.Untold)
	}
	if report.Settings.Listen == config.DefaultListen {
		delete(report.Before, "listen") // what the service file opens is served in any case, and the file would say the same
	}
	if len(report.Before) == 0 {
		return report.Settings, nil
	}
	return report.Settings, fmt.Errorf("this machine has no config.json yet, and its settings stand in other places (%s), which count no more once there is one. Nothing was written. First: %s config import",
		strings.Join(slices.Sorted(maps.Values(report.Before)), ", "), r.programOrSubrouter())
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

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// The way from the places before config.json into it, once for each machine. The daemon writes the file itself, from what it runs
// with, so that nobody has to read a plist or an env file. It is asked to over control.sock alone and by a person, says before
// what it would write, and touches none of the old places: the build before finds all of it where it was.

// importSettings writes config.json from what this daemon runs with, or without write says what it would say.
func (w *worker) importSettings(write bool) proxy.SettingsImport {
	stateDir := storepath.StateDir()
	report := proxy.SettingsImport{SettingsReport: proxy.SettingsReport{Supervisor: w.supervisorSocket, File: w.fromFile || config.Exists(stateDir)}}
	if report.File {
		return report
	}
	old := w.oldFiles()
	report.Settings, report.Before, report.Lost = old.Settings.Masked(), old.stands, old.lost
	report.Stops = append(slices.Clone(old.problems), old.unread...)
	if w.untold == "" { // else there is no address to look at, and that is one of the problems
		report.Stops = append(report.Stops, config.Check(old.Settings)...)
		if err := reachable(stateDir, config.Default(), old.Settings); err != nil {
			report.Stops = append(report.Stops, err.Error())
		}
	}
	if !write || len(report.Stops) > 0 {
		return report
	}
	if err := config.Begin(stateDir, old.Settings); err != nil {
		report.Stops = []string{err.Error()}
		return report
	}
	report.Written = config.PathIn(stateDir)
	return report
}

// importConfig is `sr config import`, which shows what the file would say, and with --write has it written.
func (r srRunner) importConfig(ctx context.Context, write bool) error {
	report, err := askImport(r, ctx, write)
	if err != nil {
		return err
	}
	program := r.programOrSubrouter()
	if report.File {
		return fmt.Errorf("this machine has %s already, or its good copy, and nothing was written. `%s config` shows it", config.FileName, program)
	}
	if err := r.printSettings(report.SettingsReport); err != nil {
		return err
	}
	say := func(head string, lines []string) {
		if len(lines) > 0 {
			fmt.Fprintf(r.out, "\n%s\n", head)
		}
		for _, line := range lines {
			fmt.Fprintln(r.out, "  "+line)
		}
	}
	say("What changes with it:", report.Lost)
	say("In the way:", report.Stops)
	switch {
	case len(report.Stops) > 0:
		return errors.New("nothing was written")
	case report.Written == "":
		fmt.Fprintf(r.out, "\nNothing was written. `%s config import --write` writes this to %s, and leaves the places from before as they are.\n", program, config.PathIn(daemonFolder()))
		return nil
	}
	fmt.Fprintf(r.out, "\nWritten to %s. The places from before are as they were, and the daemon runs as it did. %s\nTo go back, run the build from before, which does not know the file: what was changed in it since then, a box, a token, a limit, does not count there. Or move config.json and config.last-good.json away, both, and start a new worker the same way.\n",
		report.Written, nextWorker(report.SettingsReport, program))
	return nil
}

// askImport asks this machine's daemon for the import. A variable, so that no test of this package reaches the machine's own.
var askImport = func(r srRunner, ctx context.Context, write bool) (report proxy.SettingsImport, err error) {
	daemon, method := localDaemon(), http.MethodGet
	if daemon.requestClient == nil {
		return report, errors.New("the daemon writes the file itself, and none answers here on " + controlSockName + ": either it does not run, or it is of a build from before that socket")
	}
	if write {
		method = http.MethodPost
	}
	available, err := r.askDaemon(ctx, daemon, method, proxy.SettingsImportPath, &report)
	if err == nil && !available {
		err = errors.New("the daemon is of a build that cannot import its settings")
	}
	return report, err
}

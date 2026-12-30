package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/buildversion"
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
		report = proxy.SettingsReport{Settings: settings.Masked(), Problems: problems, Begun: begunIn(stateDir, accesstoken.PathIn(stateDir))}
		if broken != nil {
			report.Broken = broken.Error()
		}
		fmt.Fprintln(r.out, "No daemon answers here. This is what the file says.")
	}
	if err := r.printSettings(report); err != nil {
		return err
	}
	for _, line := range append([]string{begunNote(report)}, settingsNotes(report, r.programOrSubrouter())...) {
		if line != "" {
			fmt.Fprintln(r.out, line)
		}
	}
	return nil
}

// printSettings is two tables: the settings, each with its value and whether config.json says it, and the numbers of the rules, each
// with its bounds and what it does.
func (r srRunner) printSettings(report proxy.SettingsReport) error {
	table := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "SETTING\tVALUE\tFROM")
	values, defaults, set := map[string]string{}, map[string]string{}, config.Differ(config.Default(), report.Settings)
	for _, line := range configLines(config.Default()) {
		defaults[line[0]] = line[1]
	}
	isNumber := func(key string) bool {
		return slices.ContainsFunc(config.Numbers, func(number config.Number) bool { return number.Key == key })
	}
	for _, line := range configLines(report.Settings) {
		if values[line[0]] = line[1]; isNumber(line[0]) {
			continue
		}
		from, group := "default", strings.Split(line[0], ".")[0]
		if slices.Contains(set, group) {
			from = config.FileName
		} else if group == "claim_resets" && report.ClaimsByFlag {
			line[1], from = codexAlone, "--reset-credit-autospend"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\n", line[0], cmp.Or(line[1], "-"), from)
	}
	fmt.Fprintln(table)
	if err := table.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(table, "NUMBER\tVALUE\tDEFAULT\tFROM\tTO\tWHAT IT IS")
	for _, number := range config.Numbers {
		fmt.Fprintf(table, "%s\t%s\t%s\t%v\t%v\t%s\n", number.Key, cmp.Or(values[number.Key], "-"), cmp.Or(defaults[number.Key], "-"), number.Low, number.High, number.Says)
	}
	fmt.Fprintf(table, "\n`%[1]s config set <key> <value>` changes one, and `%[1]s config unset <key>` puts it back. A daemon that runs takes that within two seconds.\n", r.programOrSubrouter())
	return table.Flush()
}

// configLines is each setting and its value, as config.json names it.
func configLines(settings config.Settings) (lines [][2]string) {
	for key, field := range settings.Fields() {
		switch field := field.(type) {
		case map[string]config.Account:
			for _, name := range slices.Sorted(maps.Keys(field)) {
				var said []string
				if a := field[name]; a.Keep > 0 {
					said = append(said, "keep "+strconv.FormatFloat(a.Keep, 'g', -1, 64))
				}
				if field[name].PinnedOnly {
					said = append(said, "pinned_only")
				}
				if field[name].Last {
					said = append(said, "last")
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
		case []config.SharedServer:
			for _, one := range field {
				lines = append(lines, [2]string{key + "." + one.Name, redactedURL(one.Address)})
			}
		case config.Access:
			lines = append(lines, [2]string{key, strings.Join(append(slices.Clone(field.Users), field.Tags...), ", ")})
		case bool:
			lines = append(lines, [2]string{key, strconv.FormatBool(field)})
		case *bool:
			lines = append(lines, [2]string{key, strconv.FormatBool(field != nil && *field)})
		default:
			value := ""
			if !reflect.ValueOf(field).IsZero() {
				value = fmt.Sprint(field)
			}
			lines = append(lines, [2]string{key, value})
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
	// A box with one way in works, so sr doctor and sr box say that.
	works := func(note string) bool { return strings.Contains(note, oneWayIn) }
	if notes := slices.DeleteFunc(settingsNotes(untilActed(report), r.programOrSubrouter()), works); len(notes) > 0 {
		fmt.Fprintf(r.out, "\nSettings of this machine:\n  %s\n", strings.Join(notes, "\n  "))
	}
	now := supervisorNow(ctx, report)
	if old := now.old(report); old != nil && old.NeedsRenewal {
		now.Says = append(now.Says, old.Note)
	}
	now.Says = append(now.Says, autoHere().wrong(report, now, r.programOrSubrouter())...)
	if len(now.Says) > 0 {
		fmt.Fprintf(r.out, "\n%s\n", strings.Join(now.Says, "\n"))
	}
}

// supervisorNow is what the supervisor of this machine says of itself, and nothing to a user who may not ask it.
func supervisorNow(ctx context.Context, report proxy.SettingsReport) (now supervisorStatus) {
	ctx, cancel := context.WithTimeout(ctx, lastFiguresBudget)
	defer cancel()
	if report.Supervisor == "" || askSupervisor(ctx, report.Supervisor, http.MethodGet, "supervisor-status", nil, &now) != nil {
		return supervisorStatus{}
	}
	return now
}

// onTrial is what the trial of a new build shows, "" when none goes on.
func (now supervisorStatus) onTrial() string {
	if now.Trial == nil || now.Trial.Good {
		return ""
	}
	return now.Trial.Says
}

// oldSupervisor is a supervisor from before 2026-12-27, which can't change its own build: its process has to start anew for that.
type oldSupervisor struct {
	Version      string `json:"version"`
	NeedsRenewal bool   `json:"needs_renewal"`
	Note         string `json:"note"`
}

// old is nil for a supervisor that changes its build by itself. One that works is told in sr doctor and sr status --json, and sr status
// speaks of it only when it has to be renewed: by the owner's words of 2026-12-29, "only have that message show up if there's something
// wrong", "like if that part actually needs updating".
func (now supervisorStatus) old(report proxy.SettingsReport) *oldSupervisor {
	if now.Version == "" || now.Starts != "" || report.Callers == nil { // the last is a daemon of before, too
		return nil
	}
	here, how := "on this machine", "`sr daemon restart` does that, once nobody works"
	if runtime.GOOS == "darwin" {
		here, how = "on this Mac", "logging out and in does that"
	}
	if file, program := report.SupervisorFile, report.Program; filepath.IsAbs(file) && identityOfFile(file) != identityOfFile(program) {
		// As activate-laptop-supervisor.sh gives it on a Mac. sr update leaves that file as it is, so a start alone brings the old build again.
		how = fmt.Sprintf("first `cp %[1]s %[2]s.new && mv %[2]s.new %[2]s`, and then %[3]s", program, file, how)
	}
	from, made := "of an older build", buildversion.MadeAt(now.Version)
	if !made.IsZero() {
		from = "from " + made.Format("Jan 2")
	}
	if !made.IsZero() && made.Before(oldestGoodSupervisor) {
		return &oldSupervisor{now.Version, true, fmt.Sprintf("One part of subrouter %s is %s and has to be renewed: %s. To renew it, %s", here, from, olderSupervisorsLack, how)}
	}
	return &oldSupervisor{now.Version, false, fmt.Sprintf("One part of subrouter %s is %s. It works, and is renewed when it next starts: %s", here, from, how)}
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
	if report.ClaimsByFlag {
		lines = append(lines, claimsByFlag(program))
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
	if len(report.TokensEnd) > 0 {
		lines = append(lines, "Access tokens that end soon: "+strings.Join(report.TokensEnd, ", ")+". Whoever shows one is refused from then on. For each a new one: subrouter token mint <name> --role <role>")
	}
	if report.Begun != nil {
		for _, left := range report.Begun.Left {
			lines = append(lines, "From before config.json, "+left)
		}
	}
	if len(report.PaidOff) > 0 {
		how := strings.Replace(proxy.PayHow, "sr", program, 1)
		lines = append(lines, fmt.Sprintf("Set up here and not used, since it costs money by use: %s. `%s` has turns go there once no plan and no credit has room, and `off` in place of `on` ends this line.",
			strings.Join(report.PaidOff, ", "), how))
	}
	return append(lines, boxNotes(report)...)
}

// begunNote says what config.json has from the places before it, and what of them nothing sets any more. "" is a file that was not
// begun so.
func begunNote(report proxy.SettingsReport) string {
	if report.Begun == nil {
		return ""
	}
	note := "config.json was begun on " + report.Begun.At.Local().Format("Jan 2") + " with the settings from before: " + cmp.Or(strings.Join(report.Begun.Taken, ", "), "none") + "."
	if report.Begun.Until != "" {
		note += " The tokens among them open what they did, until " + report.Begun.Until + "."
	}
	if len(report.Begun.Gone) > 0 {
		note += " These set nothing any more: " + strings.Join(report.Begun.Gone, ", ") + "."
	}
	return note + " All of it stands where it stood, for the build before."
}

// untilActed is the report without what stood elsewhere before, once somebody has changed the settings or the tokens.
func untilActed(report proxy.SettingsReport) proxy.SettingsReport {
	if report.Begun != nil && report.Begun.Acted {
		report.Begun = nil
	}
	return report
}

// codexAlone is what the flag means, in the place of a value of claim_resets.
const codexAlone = "Codex's alone"

// claimsByFlag is said until config.json decides: a reset that is used is gone, and who once wrote the flag may not know that it counts.
func claimsByFlag(program string) string {
	return fmt.Sprintf("This daemon uses Codex's saved resets by itself, since its service starts with --reset-credit-autospend spend and config.json does not say claim_resets. For Claude's as well: `%[1]s config set claim_resets true`. To turn it off: `%[1]s config set claim_resets false`.", program)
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
	if err := placesIn(stateDir).beginTelling(os.Stderr); err != nil {
		return err
	}
	return config.Change(stateDir, mends, change)
}

// changeConfig sets key, or with no value puts it back to its default.
func (r srRunner) changeConfig(ctx context.Context, key string, value *string) error {
	stateDir, agentsGoTo := daemonFolder(), localBaseURL()
	if _, problems, _ := config.Read(stateDir); value == nil && slices.Contains(problems, key+" is no setting") {
		// What is written anew holds nothing that is no setting.
		if err := changeSettings(key, func(*config.Settings) error { return nil }); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "%s is gone from %s. It was no setting.\n", key, config.PathIn(stateDir))
		return nil
	}
	var now config.Settings
	if err := changeSettings(key, func(settings *config.Settings) error {
		before := *settings
		if err := config.Set(settings, key, value); err != nil {
			return err
		}
		now = settings.Masked()
		return reachable(stateDir, before, *settings)
	}); err != nil {
		return err
	}
	report, _, err := fetchSettings(r, ctx, false)
	when := nextWorker(report, r.programOrSubrouter())
	group, _, _ := strings.Cut(key, ".")
	switch {
	case err != nil:
		when = "No daemon answers here. It counts once one runs."
	case config.AtOnce(key) && !slices.Contains(config.Differ(report.Settings, now), group): // a daemon of an older build waits
		when = "The running daemon goes by it now."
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

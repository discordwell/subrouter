package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/discordwell/subrouter/internal/buildversion"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

const (
	// On a Mac the daemon is the person's own, elsewhere a service whose program belongs to root.
	sudo = "case $(uname) in Darwin) ;; *) [ $(id -u) = 0 ] || sudo=sudo;; esac; $sudo "
	// Without the second trap a line that breaks kills the shell before it has cleaned up.
	folder = `set -e; d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; trap 'exit 1' HUP INT TERM PIPE` + "\n"
)

// updateOn has another machine take a build and run that build's own sr update. The machine fetches one that GitHub keeps by itself,
// and gets a file of this machine's over ssh. One that arrives cut short, or is not the build that was named, is not run.
func updateOn(ctx context.Context, host string, wanted wantedBuild, out, errOut io.Writer) error {
	if strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t") {
		return fmt.Errorf("%q is no ssh destination", host)
	}
	const run = `chmod 755 "$d/subrouter"` + "\n" + sudo + `"$d/subrouter" update "$d/subrouter"`
	// Once it has gone back, the build that knows this command may be the one before.
	const back = `p=$(command -v subrouter) || p="$HOME/bin/subrouter"; "$p" update help 2>&1 | grep -q "previous <name>" || p=$(readlink -f "$p" || echo "$p").previous` +
		"\n" + sudo + `"$p" update previous `
	switch {
	case wanted.kept == nil && wanted.from == "previous" && wanted.name == "": // named first, since a line that breaks has it asked for twice
		var said bytes.Buffer
		wanted.name = askName
		if err := updateOn(ctx, host, wanted, &said, errOut); err != nil {
			return fmt.Errorf("it does not say which build it had before: %w", err)
		}
		if wanted.name = lastLine(said.String()); !previousName.MatchString(wanted.name) {
			return fmt.Errorf("on %s: %q is the name of no build", host, wanted.name)
		}
		return updateOn(ctx, host, wanted, out, errOut)
	case wanted.kept == nil && wanted.from == "previous":
		return runOn(ctx, host, back+wanted.name, nil, out, errOut)
	}
	there, file, err := wanted.arrives()
	if err != nil {
		return err
	}
	return runOn(ctx, host, there+"\n"+run, file, out, errOut)
}

// arrives is a script that has another machine take the build as $d/subrouter, from GitHub or, for a file of this one, from its standard
// input.
func (w wantedBuild) arrives() (script string, file []byte, err error) {
	if w.kept != nil {
		return folder + w.kept.fetched(), nil, nil
	}
	file, err = os.ReadFile(w.from)
	return folder + fmt.Sprintf(`cat > "$d/subrouter"; [ $(wc -c < "$d/subrouter") -eq %d ] || { echo "the build arrived cut short" >&2; exit 1; }`, len(file)), file, err
}

// runOn runs a script on another machine. An update that lost its line goes on by itself, and the same one again waits for its end. So a
// line that breaks is only tried again.
func runOn(ctx context.Context, host, script string, in []byte, out, errOut io.Writer) error {
	for began := time.Now(); ; {
		late := time.Since(began) > sshPatience // and it may be the update itself that took so long
		command := exec.CommandContext(ctx, "ssh", "-o", "ConnectTimeout=20", "-o", "ServerAliveInterval=10", "--", host, script)
		command.Stdin, command.Stdout, command.Stderr = bytes.NewReader(in), out, errOut
		err := command.Run()
		if left := new(exec.ExitError); err == nil {
			return nil
		} else if !errors.As(err, &left) || left.ExitCode() != 255 || ctx.Err() != nil || late {
			return fmt.Errorf("on %s: %w", host, err)
		}
		fmt.Fprintln(errOut, "the line to it broke, and it is asked again")
		time.Sleep(sshPause)
	}
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return lines[len(lines)-1]
}

// How long a machine is asked that does not answer over ssh. Variables for tests.
var sshPatience, sshPause = 5 * time.Minute, 5 * time.Second

// rounds are how many machines take a build at the same time: one, then a few, then all others. The owner, 2026-12-28: "Once you've
// watched the first machine and it looks good, then you can deploy on the other machines. If we have a truly large (somebody's running
// an absolute ton of machines), maybe you deploy first on one, then a few, then everything."
func rounds(machines int) []int {
	switch {
	case machines <= 1:
		return []int{machines}
	case machines <= 5:
		return []int{1, machines - 1}
	}
	return []int{1, 3, machines - 4}
}

// updateEverywhere goes through the boxes in the order of config.json, with this machine last, since it is the one that asks. Each
// machine judges its new build itself.
func (r srRunner) updateEverywhere(ctx context.Context, wanted wantedBuild) error {
	settings, _, broken, err := config.Load(daemonFolder())
	if err != nil {
		return err
	} else if broken != nil {
		return broken
	}
	all := fleetOf(settings.Boxes)
	again, to, g := "The same command again goes on", wanted.from, &going{left: all, others: "Update the others", regardless: wanted.others}
	ready := func(m *fleetMachine) error { return r.ask(ctx, m) }
	version := ""
	if wanted.kept != nil {
		if to, version = wanted.kept.name, wanted.kept.name; !strings.HasPrefix(version, "v") {
			version = "devel+" + version
		}
	}
	if wanted.from == "previous" {
		if wanted.name, err = r.goesBackTo(ctx, all, wanted.name); err != nil {
			return err
		}
		again = "This goes on: " + r.programOrSubrouter() + " update --everywhere previous " + wanted.name
		to, g.others = "previous "+wanted.name, "Roll back the others"
		version, _, _ = strings.Cut(wanted.name, "@")
		_, commit, _ := strings.Cut(version, "+")
		kept := cmp.Or(commit, version)
		if isKept(kept) {
			to = kept // which a machine that comes back can fetch
		}
		var finding sync.Mutex
		var found *keptBuild
		find := func() (_ *keptBuild, err error) {
			finding.Lock()
			defer finding.Unlock()
			if !isKept(kept) {
				return nil, errors.New("GitHub keeps no build of that name")
			}
			if found == nil {
				found, err = findBuild(ctx, kept, io.Discard)
			}
			return found, err
		}
		ready = func(m *fleetMachine) error { return r.goesBack(ctx, m, wanted.name, find) }
	} else {
		_ = os.Remove(goingBack())
	}
	err = r.decide(ctx, g, ready, fmt.Sprintf("%s update --everywhere --yes %s", r.programOrSubrouter(), strings.TrimSpace(wanted.from+" "+wanted.name)))
	see(all)
	if err != nil {
		return err
	}
	if wanted.from == "previous" { // from here on a command that is cut off goes on with the same build
		if err := os.WriteFile(goingBack(), []byte(wanted.name+"\n"), 0o600); err != nil {
			fmt.Fprintf(r.out, "This machine can't note that (%v). If it is cut off, this goes on: %s update --everywhere previous %s\n", err, r.programOrSubrouter(), wanted.name)
		}
	}
	all = g.who
	var lines sync.Mutex
	var said []*namedLines
	// Last of all stand the machines on which nobody has judged the build yet, so that nobody takes silence for a good word, and those
	// that did not go.
	unjudged := func() {
		see(all)
		defer func() {
			for _, m := range g.left {
				fmt.Fprintln(r.out, r.behind(m, to))
			}
		}()
		for _, one := range said {
			if one.unjudged != "" {
				fmt.Fprintf(r.out, "%s%s\n", one.name, one.unjudged)
			}
		}
	}
	left := all
	for _, size := range rounds(len(all)) {
		var running sync.WaitGroup
		failed := make([]error, size)
		for i, one := range left[:size] {
			out := &namedLines{to: r.out, mu: &lines, name: one.name + ": "}
			said = append(said, out)
			running.Go(func() {
				err := one.update(ctx, r, wanted, out)
				if err == nil {
					one.runs = version + "@"
				}
				if err != nil && !errors.As(err, new(*exec.ExitError)) { // else that machine has said it
					fmt.Fprintln(out, err)
				}
				if err != nil {
					failed[i] = fmt.Errorf("%s: %s", one.name, cmp.Or(out.last, err.Error()))
				}
			})
		}
		running.Wait()
		left = left[size:]
		if err := errors.Join(failed...); err != nil {
			var names []string
			for _, one := range all {
				names = append(names, one.name)
			}
			r.printRunning(ctx, names)
			unjudged()
			// One that was no good there would be tried once more, but where only something came between.
			if said := err.Error(); strings.Contains(said, stillServes) && !strings.Contains(said, errStartedAnew.Error()) {
				again = fmt.Sprintf("That build is no good there. When it is mended: %s update --everywhere <a build>", r.programOrSubrouter())
				if wanted.from != "previous" && len(left)+size < len(all) { // others took it before
					again += fmt.Sprintf(". Until then all go back with: %s update --everywhere previous", r.programOrSubrouter())
				}
			}
			return fmt.Errorf("it stopped there, and %d of %d machines were not asked. %s:\n%w", len(left), len(all), again, err)
		}
	}
	_ = os.Remove(goingBack())
	unjudged()
	return nil
}

// goingBack is the file with the name of the build to which --everywhere previous brings all machines, until all have it.
func goingBack() string { return filepath.Join(daemonFolder(), "going-back") }

// goesBackTo is the one build that previous means on every machine. It is what the first machine had before that answers, since the
// boxes take each build in their order. Where that machine has it already and another one does not, its previous is the build that all
// are to leave. So a command that was cut off within the last hour goes on with the name that it had.
func (r srRunner) goesBackTo(ctx context.Context, all []*fleetMachine, name string) (string, error) {
	if left, err := os.Stat(goingBack()); name == "" && err == nil && time.Since(left.ModTime()) < time.Hour {
		if said, _ := os.ReadFile(goingBack()); previousName.Match(bytes.TrimSpace(said)) {
			name = string(bytes.TrimSpace(said))
			fmt.Fprintln(r.out, "The last one was cut off, and this goes on with it")
		}
	}
	if name == "" {
		g := &going{left: all}
		g.round(func(m *fleetMachine) error { return r.ask(ctx, m) })
		for _, m := range all {
			if m.cannot == nil && previousName.MatchString(m.keeps) {
				name = m.keeps
				break
			}
		}
		if name == "" {
			return "", fmt.Errorf("no machine that answers has a build from before, and nothing changed\n%s", g.says())
		}
	}
	version, _, _ := strings.Cut(name, "@")
	fmt.Fprintf(r.out, "Back to %s\n", version)
	return name, nil
}

const thatProgram = `p=$(command -v subrouter) || p="$HOME/bin/subrouter"; p=$(readlink -f "$p" || echo "$p")` + "\n"

// keepAsPrevious puts the build that was fetched beside the program of that machine.
const keepAsPrevious = `case $(uname) in Darwin) /usr/bin/codesign -f -s - -i subrouter "$d/subrouter";; esac` + "\n" + thatProgram +
	sudo + `install -m 755 "$d/subrouter" "$p.previous.new"` + "\n" + `$sudo mv -f "$p.previous.new" "$p.previous"`

// fetchPrevious puts the build beside this machine's program as the one before.
func (r srRunner) fetchPrevious(ctx context.Context, build *keptBuild) error {
	u, _, err := r.updateOf(ctx)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "subrouter-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file, err := build.download(ctx, dir)
	if err != nil {
		return err
	}
	if err := putProgram(ctx, file, u.previous()+".new"); err != nil {
		return err
	}
	return moveOver(u.previous()+".new", u.previous())
}

// printRunning says which build serves on each machine. A box is asked through this machine's daemon, as for every command.
func (r srRunner) printRunning(ctx context.Context, names []string) {
	table := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	for _, name := range names {
		page := "/_subrouter/health"
		if name != thisMachine {
			page = proxy.AtPath + name + page
		}
		var health struct {
			Build buildversion.Info `json:"build"`
		}
		asked, cancel := context.WithTimeout(ctx, 10*time.Second)
		answers, err := r.askDaemon(asked, localDaemon(), http.MethodGet, page, &health)
		cancel()
		if serves := health.Build.Name(); err == nil && answers {
			fmt.Fprintf(table, "%s\t%s\n", name, serves)
		} else {
			fmt.Fprintf(table, "%s\tdoes not answer\n", name)
		}
	}
	_ = table.Flush()
}

// namedLines writes whole lines, each with the name of the machine that said it. The one that says that nothing shows yet of its build
// is kept for the end.
type namedLines struct {
	to       io.Writer
	mu       *sync.Mutex
	name     string
	rest     []byte
	last     string
	unjudged string
}

func (l *namedLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rest = append(l.rest, p...)
	for {
		line, rest, whole := bytes.Cut(l.rest, []byte("\n"))
		if !whole {
			return len(p), nil
		}
		if l.rest = rest; bytes.Contains(line, []byte(nothingShows)) {
			l.unjudged = string(line)
			continue
		}
		if _, err := fmt.Fprintf(l.to, "%s%s\n", l.name, line); err != nil {
			return 0, err
		}
		l.last = string(line)
	}
}

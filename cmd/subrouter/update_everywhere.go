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

// updateOn has another machine take a build and run that build's own sr update. The machine fetches one that GitHub keeps by itself,
// and gets a file of this machine's over ssh. One that arrives cut short, or is not the build that was named, is not run.
func updateOn(ctx context.Context, host string, wanted wantedBuild, out, errOut io.Writer) error {
	if strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t") {
		return fmt.Errorf("%q is no ssh destination", host)
	}
	// On a Mac the daemon is the person's own, elsewhere a service whose program belongs to root.
	const sudo = "case $(uname) in Darwin) ;; *) [ $(id -u) = 0 ] || sudo=sudo;; esac; $sudo "
	const run = `chmod 755 "$d/subrouter"` + "\n" + sudo + `"$d/subrouter" update "$d/subrouter"`
	const folder = `set -e; d=$(mktemp -d); trap 'rm -rf "$d"' EXIT` + "\n"
	// Once it has gone back, the build that knows this command may be the one before.
	const back = `p=$(command -v subrouter) || p="$HOME/bin/subrouter"; "$p" update help 2>&1 | grep -q "previous <name>" || p=$(readlink -f "$p" || echo "$p").previous` +
		"\n" + sudo + `"$p" update previous `
	var there string
	var file []byte
	switch {
	case wanted.kept != nil:
		there = folder + wanted.kept.fetched() + "\n" + run
	case wanted.from == "previous" && wanted.name == "": // named first, since a line that breaks has it asked for twice
		var said bytes.Buffer
		wanted.name = askName
		if err := updateOn(ctx, host, wanted, &said, errOut); err != nil {
			return fmt.Errorf("it does not say which build it had before: %w", err)
		}
		if wanted.name = lastLine(said.String()); !previousName.MatchString(wanted.name) {
			return fmt.Errorf("on %s: %q is the name of no build", host, wanted.name)
		}
		return updateOn(ctx, host, wanted, out, errOut)
	case wanted.from == "previous":
		there = back + wanted.name
	default:
		var err error
		if file, err = os.ReadFile(wanted.from); err != nil {
			return err
		}
		there = folder + fmt.Sprintf(`cat > "$d/subrouter"; [ $(wc -c < "$d/subrouter") -eq %d ] || { echo "the build arrived cut short" >&2; exit 1; }`, len(file)) + "\n" + run
	}
	// An update that lost its line goes on by itself, and the same one again waits for its end. So a line that breaks is only tried again.
	for began := time.Now(); ; {
		late := time.Since(began) > sshPatience // and it may be the update itself that took so long
		command := exec.CommandContext(ctx, "ssh", "-o", "ConnectTimeout=20", "-o", "ServerAliveInterval=10", "--", host, there)
		command.Stdin, command.Stdout, command.Stderr = bytes.NewReader(file), out, errOut
		err := command.Run()
		if left := new(exec.ExitError); err == nil {
			return nil
		} else if !errors.As(err, &left) || left.ExitCode() != 255 || ctx.Err() != nil || late {
			return fmt.Errorf("on %s: %w", host, err)
		}
		fmt.Fprintln(out, "the line to it broke, and it is asked again")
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
	type machine struct {
		name   string
		update func(out io.Writer) error
	}
	again := "The same command again goes on"
	if wanted.from == "previous" {
		if wanted.name, err = r.goesBackTo(ctx, settings.Boxes, wanted.name); err != nil {
			return err
		}
		again = "This goes on: " + r.programOrSubrouter() + " update --everywhere previous " + wanted.name
	} else {
		_ = os.Remove(goingBack())
	}
	var all []machine
	for _, box := range settings.Boxes {
		all = append(all, machine{box.Name, func(out io.Writer) error { return updateOn(ctx, cmp.Or(box.SSH, box.Name), wanted, out, out) }})
	}
	all = append(all, machine{"this machine", func(out io.Writer) error {
		here := r
		here.out = out
		return here.updateHere(ctx, wanted)
	}})
	var lines sync.Mutex
	var said []*namedLines
	// Last of all stand the machines on which nobody has judged the build yet, so that nobody takes silence for a good word.
	unjudged := func() {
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
				err := one.update(out)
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

// goesBackTo is the one build that previous means on every machine. It is what the first machine had before, since that one takes each
// build first. Where that machine has it already and another one does not, its previous is the build that all are to leave. So a
// command that was cut off within the last hour goes on with the name that it had.
func (r srRunner) goesBackTo(ctx context.Context, boxes []config.Box, name string) (string, error) {
	if left, err := os.Stat(goingBack()); name == "" && err == nil && time.Since(left.ModTime()) < time.Hour {
		if said, _ := os.ReadFile(goingBack()); previousName.Match(bytes.TrimSpace(said)) {
			name = string(bytes.TrimSpace(said))
			fmt.Fprintln(r.out, "The last one was cut off, and this goes on with it")
		}
	}
	if name == "" {
		var said bytes.Buffer
		var err error
		if ask := (wantedBuild{from: "previous", name: askName}); len(boxes) > 0 {
			err = updateOn(ctx, cmp.Or(boxes[0].SSH, boxes[0].Name), ask, &said, r.errOut)
		} else {
			here := r
			here.out = &said
			err = here.updateHere(ctx, ask)
		}
		if name = lastLine(said.String()); err != nil || !previousName.MatchString(name) {
			return "", fmt.Errorf("the first machine does not say which build it had before, and nothing changed: %w", cmp.Or(err, fmt.Errorf("it said %q", name)))
		}
	}
	version, _, _ := strings.Cut(name, "@")
	fmt.Fprintf(r.out, "Back to %s on every machine\n", version)
	if err := os.WriteFile(goingBack(), []byte(name+"\n"), 0o600); err != nil {
		fmt.Fprintf(r.out, "This machine can't note that (%v). If it is cut off, this goes on: %s update --everywhere previous %s\n", err, r.programOrSubrouter(), name)
	}
	return name, nil
}

// printRunning says which build serves on each machine. A box is asked through this machine's daemon, as for every command.
func (r srRunner) printRunning(ctx context.Context, names []string) {
	table := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	for _, name := range names {
		page := "/_subrouter/health"
		if name != names[len(names)-1] {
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

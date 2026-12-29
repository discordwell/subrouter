package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/fsutil"
)

// fleetMachine is one of those that sr update --everywhere goes through: the boxes in the order of config.json, and this one last,
// since it is the one that asks.
type fleetMachine struct {
	name, host  string // host is what ssh calls it, "" for this one
	runs, keeps string // its two builds (nameOf), once it has answered
	reached     bool
	cannot      error // why it can't go with the others, nil once it can
}

const thisMachine = "this machine"

func fleetOf(boxes []config.Box) (all []*fleetMachine) {
	for _, box := range boxes {
		all = append(all, &fleetMachine{name: box.Name, host: cmp.Or(box.SSH, box.Name)})
	}
	return append(all, &fleetMachine{name: thisMachine})
}

// update has the machine take the build. It judges that itself.
func (m *fleetMachine) update(ctx context.Context, r srRunner, wanted wantedBuild, out io.Writer) error {
	if m.host == "" {
		r.out = out
		return r.updateHere(ctx, wanted)
	}
	return updateOn(ctx, m.host, wanted, out, out)
}

// How long one question to a machine may take, how long all are asked where nobody can be, and the rest between two rounds. Variables
// for tests.
var askTakes, askedFor, askRest = 40 * time.Second, time.Minute, 5 * time.Second

// ask has a machine say which builds it has. It is asked without its own sr, which may be of any build.
func (r srRunner) ask(ctx context.Context, m *fleetMachine) error {
	if m.reached = m.host == ""; m.reached {
		u, _, err := r.updateOf(ctx)
		if err == nil {
			m.runs, m.keeps = nameOf(ctx, u.program), nameOf(ctx, u.previous())
		}
		return err
	}
	const builds = thatProgram + `for f in "$p" "$p.previous"; do echo "$({ sha256sum "$f" || shasum -a 256 "$f"; } 2>/dev/null | cut -c1-12) $("$f" version 2>/dev/null | head -1)"; done`
	ctx, cancel := context.WithTimeout(ctx, askTakes)
	defer cancel()
	said, err := exec.CommandContext(ctx, "ssh", "-o", "ConnectTimeout=20", "-o", "ServerAliveInterval=10", "--", m.host, builds).Output()
	if left := new(exec.ExitError); err != nil && (!errors.As(err, &left) || left.ExitCode() == 255 || ctx.Err() != nil) {
		return err
	}
	m.reached, m.runs, m.keeps = true, "", ""
	for i, line := range strings.Split(string(said), "\n") {
		hash, version, _ := strings.Cut(line, " ")
		if version = versionIn([]byte(version)); version == "" {
			continue
		} else if i == 0 {
			m.runs = version + "@" + hash
		} else {
			m.keeps = version + "@" + hash
		}
	}
	return nil
}

// goesBack has a machine ready to go to the build of that name: one that lacks it fetches it, before the first one goes back.
func (r srRunner) goesBack(ctx context.Context, m *fleetMachine, name string, find func() (*keptBuild, error)) error {
	has := func() bool { return isCalled(name, m.keeps, m.runs) || isCalled(name, m.runs, m.keeps) }
	version, _, _ := strings.Cut(name, "@")
	if err := r.ask(ctx, m); err != nil || has() {
		return err
	}
	build, err := find()
	if err == nil && m.host != "" {
		err = runOn(ctx, m.host, folder+build.fetched()+"\n"+keepAsPrevious, nil, &bytes.Buffer{}, &bytes.Buffer{})
	} else if err == nil {
		err = r.fetchPrevious(ctx, build)
	}
	if err == nil {
		err = r.ask(ctx, m)
	}
	if err == nil && !has() {
		err = errors.New("it is not there after that")
	}
	if err != nil {
		return fmt.Errorf("it has no %s, and could not fetch it: %w", version, err)
	}
	return nil
}

// going is what becomes of the machines of one command: who goes, and who is left as it is.
type going struct {
	who        []*fleetMachine
	left       []*fleetMachine
	others     string // the question about them, and what a command without a terminal calls it
	regardless bool   // --others: nobody is asked
}

// round asks each machine that can't go yet, all at the same time.
func (g *going) round(ready func(*fleetMachine) error) {
	var asking sync.WaitGroup
	for _, m := range g.left {
		asking.Go(func() { m.cannot = ready(m) })
	}
	asking.Wait()
	all := slices.Concat(g.who, g.left)
	g.left = slices.DeleteFunc(slices.Clone(g.left), func(m *fleetMachine) bool { return m.cannot == nil })
	g.who = slices.DeleteFunc(all, func(m *fleetMachine) bool { return m.cannot != nil })
}

// says names those that can't go. The owner, 2026-12-29: "okay so if there's like one bricked machine then we should get a warning not a
// hard no, and it keeps retrying until you answer. "Can't reach <machine names>" Roll back the others Y/N?" These are the words asked for.
func (g *going) says() string {
	var silent, unable []string
	for _, m := range g.left {
		if m.reached {
			unable = append(unable, fmt.Sprintf("%s can't: %v", m.name, m.cannot))
		} else {
			silent = append(silent, m.name)
		}
	}
	if len(silent) > 0 {
		unable = append([]string{"Can't reach " + strings.Join(silent, ", ")}, unable...)
	}
	return strings.Join(unable, "\n")
}

var errNothingChanged = errors.New("nothing was changed on any machine")

// decide asks every machine whether it can go. While one can't, it asks the person whether the others go without it, and goes on trying
// until there is an answer: once all can, nobody has to give one. Without a terminal it tries for a while and says how to go on.
func (r srRunner) decide(ctx context.Context, g *going, ready func(*fleetMachine) error, command string) error {
	order := slices.Clone(g.left)
	defer func() { // the first one is watched, so they stay in the order of config.json
		slices.SortFunc(g.who, func(a, b *fleetMachine) int { return cmp.Compare(slices.Index(order, a), slices.Index(order, b)) })
	}()
	g.round(ready)
	if len(g.left) == 0 || g.regardless && len(g.who) > 0 {
		return nil
	}
	if len(g.who) == 0 || !readerIsTerminal(r.in) || g.regardless {
		for began := time.Now(); time.Since(began) < askedFor && ctx.Err() == nil; {
			time.Sleep(askRest)
			if g.round(ready); len(g.left) == 0 {
				return nil
			}
		}
		fmt.Fprintln(r.out, g.says())
		if len(g.who) == 0 {
			return errNothingChanged
		}
		return fmt.Errorf("%w. %s all the same: %s", errNothingChanged, g.others, command)
	}
	return r.askWhile(ctx, g, ready)
}

// askWhile is the question at a terminal.
func (r srRunner) askWhile(ctx context.Context, g *going, ready func(*fleetMachine) error) error {
	typed := make(chan string)
	go func() {
		defer close(typed)
		for lines := bufio.NewScanner(r.in); lines.Scan(); {
			typed <- strings.ToLower(strings.TrimSpace(lines.Text()))
		}
	}()
	question := func() string { return g.says() + "\n" + g.others + " Y/N? " }
	asked := question()
	fmt.Fprint(r.out, asked)
	for {
		tried, stop := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(tried)
			select {
			case <-stop:
			case <-time.After(askRest):
				g.round(ready)
			}
		}()
		for waits := true; waits; {
			select {
			case <-tried:
				waits = false
			case answer, open := <-typed:
				switch {
				case answer == "y" || answer == "yes":
					close(stop)
					<-tried // it may be asking one, which goes along if it can
					return nil
				case !open || answer == "n" || answer == "no":
					return errNothingChanged
				}
				fmt.Fprint(r.out, asked)
			}
		}
		if len(g.left) == 0 {
			fmt.Fprintln(r.out, "\nAll of them answer now, so all go together")
			return nil
		}
		if now := question(); now != asked {
			asked = now
			fmt.Fprint(r.out, "\n"+asked)
		}
	}
}

// buildsSeen is the file with the build that each machine was on when one of these commands saw it last.
func buildsSeen() string { return filepath.Join(daemonFolder(), "builds-seen.json") }

type seenBuild struct {
	Build string    `json:"build"`
	At    time.Time `json:"at"`
}

func readSeen() map[string]seenBuild {
	seen := map[string]seenBuild{}
	body, _ := os.ReadFile(buildsSeen())
	_ = json.Unmarshal(body, &seen)
	return seen
}

// see notes what each machine runs. A file that can't be written costs a word in a later message, and nothing else.
func see(all []*fleetMachine) {
	seen := readSeen()
	before := maps.Clone(seen)
	for _, m := range all {
		if version, _, _ := strings.Cut(m.runs, "@"); m.reached && version != "" {
			seen[m.name] = seenBuild{version, time.Now().UTC().Truncate(time.Second)}
		}
	}
	if !maps.Equal(seen, before) {
		body, _ := json.MarshalIndent(seen, "", "  ")
		_ = fsutil.WriteFileAtomic(buildsSeen(), append(body, '\n'), 0o600)
	}
}

// behind is a line for a machine that did not go: what it is on, and how it follows once it can.
func (r srRunner) behind(m *fleetMachine, to string) string {
	why, on := "was not reached", "Nobody noted which build it is on."
	if m.reached {
		why = fmt.Sprintf("stayed as it is, since it can't: %v", m.cannot)
	}
	if seen, known := readSeen()[m.name]; known {
		on = fmt.Sprintf("It was on %s when last seen, %s.", seen.Build, seen.At.Local().Format("Jan 2 15:04"))
	}
	place := "--on " + m.host + " "
	if m.host == "" {
		place = ""
	}
	return fmt.Sprintf("%s %s. %s Once it can: %s update %s%s", m.name, why, on, r.programOrSubrouter(), place, to)
}

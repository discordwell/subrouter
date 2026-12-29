//go:build linux

package main

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A test is whoever may see a fault: a test of a package, a story of the net, or a kind of world as the quick tier plays it.
type test struct {
	name    string // internal/relay.TestX, net/a-closed-lid, world/calm
	folder  string // of a package's test
	short   string
	seconds float64 // by the clock, and for the net the processor's
	notes   []byte  // for each fault: 1 when it came by, 2 when the fault would have changed something there
	runs    int
	reds    int    // with nothing planted
	how     string // the first of them
	idle    bool   // it plays nothing here: it skips, or needs an older version of the program
}

func (t *test) ofTheNet() bool { return t.folder == "" }

func (t *test) meets(f *fault) bool { return f.n < len(t.notes) && t.notes[f.n]&2 != 0 }

func (t *test) passes(f *fault) bool { return f.n < len(t.notes) && t.notes[f.n] != 0 }

// limit is how long a test may take before it counts as hung.
func (t *test) limit() time.Duration {
	if t.seconds == 0 { // nobody has measured it
		return 2 * time.Minute
	}
	if t.ofTheNet() {
		return 20*time.Second + time.Duration(5*t.seconds*float64(time.Second))
	}
	return 8*time.Second + time.Duration(5*t.seconds*float64(time.Second))
}

// A sight is a test that went red.
type sight struct {
	Test  string
	How   string   // red, crash, hung, memory
	Cases []string `json:",omitempty"`
	Sure  bool     `json:",omitempty"` // it was so each time, alone in a box
}

type result struct {
	how     string // green, skipped, or a sight's
	cases   []string
	seconds float64
	first   string
	played  int // cases inside it that ran
}

const nothing = -1 // no fault

func (l *lab) environment() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=/tmp/home", "LANG=C", "GOMAXPROCS=2"}
}

// run plays tests of one package one after the other in one box, and goes on in another one behind a test that ends the
// program. It stops after some of those: a fault that breaks everything says nothing about anybody.
func (l *lab) run(folder string, tests []*test, fault int, notes *os.File) (map[*test]result, error) {
	results := map[*test]result{}
	left := slices.Clone(tests)
	// The quick ones first and together. A slow one gets a box of its own, in which its cases may run side by side.
	slices.SortStableFunc(left, func(a, b *test) int { return cmp.Compare(a.seconds, b.seconds) })
	for ends := 0; len(left) > 0 && ends < 6; {
		now, beside := left[:1], 8
		if left[0].seconds > 0 && left[0].seconds < 1 {
			n := slices.IndexFunc(left, func(t *test) bool { return t.seconds >= 1 })
			if n < 0 {
				n = len(left)
			}
			now, beside = left[:min(n, 300)], 1
		}
		names := make([]string, len(now))
		by := map[string]*test{}
		for i, t := range now {
			names[i], by[t.short] = t.short, t
		}
		b := box{Args: []string{l.binary(folder), "-test.v=test2json", "-test.parallel=" + strconv.Itoa(beside), "-test.timeout=0", "-test.run=^(" + strings.Join(names, "|") + ")$"},
			Env: l.environment(), Dir: l.tree(folder), Fault: fault, Faults: len(l.faults), Put: map[string]string{"/tmp/home": ""}, Memory: 3 << 30}
		how, _, err := play(b, notes, by, results)
		if err != nil {
			return results, err
		}
		before := len(left)
		left = slices.DeleteFunc(left, func(t *test) bool { _, ok := results[t]; return ok })
		if how != "" {
			ends++
		}
		if len(left) == before { // it ended before the first of them began
			results[left[0]] = result{how: cmp.Or(how, "crash")}
			left = left[1:]
			ends++
		}
	}
	return results, nil
}

var line = regexp.MustCompile(`^\s*(=== RUN  |=== CONT |=== PAUSE|--- PASS:|--- FAIL:|--- SKIP:)\s+(\S+)`)

// play runs one box and reads who was red. how says how it ended when it did not end by itself.
func play(b box, notes *os.File, by map[string]*test, results map[*test]result) (how string, worked time.Duration, err error) {
	c, err := b.command(notes)
	if err != nil {
		return "", 0, err
	}
	out, in, err := os.Pipe()
	if err != nil {
		return "", 0, err
	}
	defer out.Close()
	c.Stdout, c.Stderr = in, in
	err = c.Start()
	in.Close()
	if err != nil {
		return "", 0, err
	}
	hung := false
	watch := time.AfterFunc(30*time.Second, func() { hung = true; _ = c.Process.Kill() })
	var now *test
	since := time.Now()
	var last []string // of what was printed
	cases, inside, first := map[string][]string{}, map[string]int{}, ""
	for r := bufio.NewReaderSize(out, 1<<16); ; {
		text, more, err := r.ReadLine()
		if err != nil {
			break
		}
		if more {
			for more && err == nil {
				_, more, err = r.ReadLine()
			}
		}
		at := bytes.IndexByte(text, 0x16)
		if at < 0 {
			if last = append(last, string(text[:min(len(text), 300)])); len(last) > 12 {
				last = last[1:]
			}
			if first == "" && complains.Match(text) {
				first = strings.TrimSpace(string(text[:min(len(text), 200)]))
			}
			continue
		}
		m := line.FindSubmatch(text[at+1:])
		if m == nil {
			continue
		}
		top, inner, _ := strings.Cut(string(m[2]), "/")
		t := by[top]
		if t == nil {
			continue
		}
		switch what := string(m[1]); {
		case strings.HasPrefix(what, "==="):
			if inner == "" && what != "=== PAUSE" {
				if now != t {
					since = time.Now()
				}
				now, first = t, ""
				watch.Reset(t.limit())
			}
		case inner != "":
			if what == "--- PASS:" || what == "--- FAIL:" {
				inside[top]++
			}
			if what == "--- FAIL:" {
				cases[top] = append(cases[top], inner)
			}
		default:
			seconds := max(time.Since(since).Seconds(), 0.001) // what it prints leaves out its cases that ran side by side
			results[t] = result{map[string]string{"--- PASS:": "green", "--- FAIL:": "red", "--- SKIP:": "skipped"}[what], cases[top], seconds, first, inside[top]}
			now = nil
			watch.Reset(20 * time.Second)
		}
	}
	watch.Stop()
	err = c.Wait()
	code := c.ProcessState.ExitCode()
	worked = c.ProcessState.UserTime() + c.ProcessState.SystemTime()
	switch {
	case hung:
		how = "hung"
	case code == tooMuch:
		how = "memory"
	case code == 96 || code < 0:
		return "", worked, fmt.Errorf("the box did not hold: %w\n%s", err, strings.Join(last, "\n"))
	case now != nil:
		how = "crash"
	default:
		return "", worked, nil
	}
	if now != nil {
		results[now] = result{how: how, first: cmp.Or(first, strings.Join(last, " | "))}
	}
	return how, worked, nil
}

var complains = regexp.MustCompile(`_test\.go:\d+: |^panic:|^fatal error:`)

// runNet plays one story or one kind of world.
func (l *lab) runNet(t *test, fault int, notes *os.File) (result, error) {
	kind, name, _ := strings.Cut(t.name, "/")
	args := []string{l.in("built", "edge"), "-test.v=test2json", "-test.timeout=0", "-test.run=^TestScenarios$/^" + name + "$"}
	if kind == "world" {
		l.world <- true
		defer func() { <-l.world }()
		args = []string{l.in("built", "edge"), "-test.v=test2json", "-test.timeout=0", "-test.short", "-test.run=^TestWorlds$/^" + name + "$"}
	}
	b := box{Args: args, Dir: l.tree("internal/edge"), Fault: fault, Faults: len(l.faults),
		Env: []string{"PATH=/usr/bin:/bin", "TZ=UTC", "LANG=C", "GOMAXPROCS=2", "GODEBUG=x509usefallbackroots=1", "HOME=/tmp/e-1/home", "TMPDIR=/tmp/e-1/tmp", "EDGE_WORK=/tmp/e-1", "EDGE_PORTS=20000"},
		Put: map[string]string{"/tmp/e-1/home": "", "/tmp/e-1/tmp": "", "/tmp/e-1/subrouter": l.in("built", "subrouter")}}
	// The net switches the collector off, and a fault can make a story swell until the machine is full.
	if b.Env, b.Memory = append(b.Env, "GOMEMLIMIT=1GiB"), 5<<29; kind == "world" {
		b.Env, b.Memory = append(b.Env, "GOMEMLIMIT=4GiB"), 7<<30
	}
	results := map[*test]result{}
	top := &test{seconds: t.seconds}
	how, worked, err := play(b, notes, map[string]*test{"TestScenarios": top, "TestWorlds": top}, results)
	if err != nil {
		return result{}, err
	}
	r, ok := results[top]
	if !ok {
		r = result{how: cmp.Or(how, "crash")}
	}
	r.seconds = worked.Seconds()
	return r, nil
}

func (l *lab) runOne(t *test, fault int, notes *os.File) (result, error) {
	if t.ofTheNet() {
		return l.runNet(t, fault, notes)
	}
	results, err := l.run(t.folder, []*test{t}, fault, notes)
	return results[t], err
}

var aWorld = regexp.MustCompile(`(?m)^\t\{"([a-z-]+)", func\(l \*Lab, `)

// whoMaySee is every test, story and world, by asking the test programs, and the net's files.
func (l *lab) whoMaySee() error {
	folders, err := os.ReadFile(l.in("whose"))
	if err != nil {
		return err
	}
	for _, folder := range strings.Fields(string(folders)) {
		b := box{Args: []string{l.binary(folder), "-test.list=^Test"}, Env: l.environment(), Dir: l.tree(folder), Fault: nothing, Put: map[string]string{"/tmp/home": ""}, Memory: 3 << 30}
		c, err := b.command(nil)
		if err != nil {
			return err
		}
		out, err := c.Output()
		if err != nil {
			return fmt.Errorf("the tests of %s: %w\n%s", folder, err, out)
		}
		for name := range strings.Lines(string(out)) {
			if name = strings.TrimSpace(name); strings.HasPrefix(name, "Test") {
				l.tests = append(l.tests, &test{name: folder + "." + name, folder: folder, short: name})
			}
		}
	}
	tapes, _ := filepath.Glob(l.tree("internal/edge/testdata/*.tape"))
	for _, tape := range tapes {
		l.tests = append(l.tests, &test{name: "net/" + strings.TrimSuffix(filepath.Base(tape), ".tape")})
	}
	worlds, err := os.ReadFile(l.tree("internal/edge/worlds_test.go"))
	files, _ := filepath.Glob(l.tree("internal/edge/*_test.go"))
	kinds := map[string]bool{}
	for _, file := range files {
		if worlds, err = os.ReadFile(file); err != nil {
			return err
		}
		for _, m := range aWorld.FindAllSubmatch(worlds, -1) {
			if name := string(m[1]); !kinds[name] {
				kinds[name] = true
				l.tests = append(l.tests, &test{name: "world/" + name})
			}
		}
	}
	if len(tapes) == 0 || len(kinds) == 0 {
		return errors.New("the net has no stories or no worlds, as far as this program can tell")
	}
	l.named = map[string]*test{}
	for _, t := range l.tests {
		l.named[t.name] = t
	}
	return nil
}

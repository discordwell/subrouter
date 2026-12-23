//go:build edge

package edge

import (
	"flag"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// A knownBreak is a line of testdata/known-breaks: a promise that today's program breaks, and the step of the rebuild
// that ends it. The list only gets shorter: a story's line that nothing breaks any more fails a whole run, and
// .github/workflows/ci.yml refuses a line that main does not have.
type knownBreak struct {
	step, promise, where, words string
	seen                        int
	worlds                      map[string]int // how often it came up in each world
	most                        int            // in how many of 25 worlds it may come up, 0 when nobody has counted
}

// A line about a kind of world hides whatever breaks its promise there with those words, a new fault too. So
// testdata/known-breaks-in-worlds says in how many of 25 worlds it may come up. A changed program deals the worlds anew, and
// the limit leaves room for that: mostOf25 is passed by chance once in 2,000 times. To count again: play a kind with -worlds 80
// and copy what the lines "known, ..." say.
const inWorlds = "testdata/known-breaks-in-worlds"

// mostOf25 is a number of 25 worlds that a break hardly ever passes, when it came up in seen of played worlds.
func mostOf25(seen, played int) int {
	p := float64(seen+1) / float64(played+2)
	below, one := 0.0, math.Pow(1-p, 25) // one is the chance of exactly n
	for n := 0; n < 25; n++ {
		if below += one; 1-below < 1.0/2000 {
			return n
		}
		one *= float64(25-n) / float64(n+1) * p / (1 - p)
	}
	return 25
}

var (
	knownBreaks []*knownBreak
	knownMu     sync.Mutex
)

// withFront is whether the program under test was built with the front, which ends step 10: none of its lines counts then.
func withFront() bool {
	info, _ := debug.ReadBuildInfo()
	return slices.ContainsFunc(info.Settings, func(s debug.BuildSetting) bool {
		return s.Key == "-tags" && slices.Contains(strings.Split(s.Value, ","), "subrouter_front")
	})
}

func readKnownBreaks() error {
	text, err := os.ReadFile("testdata/known-breaks")
	if err != nil {
		return err
	}
	front := withFront()
	for line := range strings.Lines(string(text)) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		f := strings.Split(line, " | ")
		if len(f) != 4 || !strings.HasPrefix(f[0], "step ") {
			return fmt.Errorf("testdata/known-breaks: a line is: step N | promise | world or scenario | words of the break. Not %q", line)
		}
		if front && f[0] == "step 10" {
			continue
		}
		knownBreaks = append(knownBreaks, &knownBreak{step: f[0], promise: f[1], where: f[2], words: f[3]})
	}
	if text, err = os.ReadFile(inWorlds); err != nil {
		return err
	}
	for line := range strings.Lines(string(text)) {
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		f := strings.Split(line, " | ")
		most, err := strconv.Atoi(f[len(f)-1])
		if len(f) != 4 || err != nil {
			return fmt.Errorf("%s: a line is: kind of world | promise | words of the break | in how many of 25 worlds at most. Not %q", inWorlds, line)
		}
		for _, k := range knownBreaks { // one that is not on the list any more is no harm
			if k.where == f[0] && k.promise == f[1] && k.words == f[2] {
				k.most = most
			}
		}
	}
	return nil
}

func known(where, in string, b Broken) bool {
	knownMu.Lock()
	defer knownMu.Unlock()
	var it *knownBreak // the line that says most of it
	for _, k := range knownBreaks {
		if k.promise == b.Promise && k.where == where && strings.Contains(b.What, k.words) && (it == nil || len(k.words) > len(it.words)) {
			it = k
		}
	}
	if it == nil {
		return false
	}
	if it.seen++; it.worlds == nil {
		it.worlds = map[string]int{}
	}
	it.worlds[in]++
	return true
}

func TestMain(m *testing.M) {
	flag.Parse()
	err := loopback()
	if err == nil {
		err = readKnownBreaks()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	skipped := flag.Lookup("test.skip").Value.String()
	whole := *inside == "" && *kind == "" && *seed == 0 && flag.Lookup("test.run").Value.String() == "" && (skipped == "" || skipped == "TestWorlds")
	if code == 0 && whole {
		for _, k := range knownBreaks {
			if slices.ContainsFunc(kinds, func(kind Kind) bool { return kind.name == k.where }) {
				continue // a few worlds need not meet it
			}
			if s := slices.IndexFunc(scenarios, func(s Scenario) bool { return s.name == k.where }); s >= 0 && (scenarios[s].playedAs() == onAMac || scenarios[s].playedAs() == updates) {
				continue
			}
			if k.seen == 0 {
				fmt.Printf("nothing breaks this any more, so take its line out of testdata/known-breaks: %s | %s | %s | %s\n", k.step, k.promise, k.where, k.words)
				code = 1
			}
		}
	}
	os.Exit(code)
}

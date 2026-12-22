//go:build edge

package edge

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

// A knownBreak is a line of testdata/known-breaks: a promise that today's program breaks, and the step of the rebuild
// that ends it. The list only gets shorter: a line that nothing breaks any more fails a whole run, and
// .github/workflows/ci.yml refuses a line that main does not have.
type knownBreak struct {
	step, promise, where, words string
	seen                        bool
}

var (
	knownBreaks []*knownBreak
	knownMu     sync.Mutex
)

func readKnownBreaks() error {
	text, err := os.ReadFile("testdata/known-breaks")
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(text)) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		f := strings.Split(line, " | ")
		if len(f) != 4 || !strings.HasPrefix(f[0], "step ") && !strings.HasPrefix(f[0], "§") {
			return fmt.Errorf("testdata/known-breaks: a line is: step N (or §N, for work beside the rebuild) | promise | world or scenario | words of the break. Not %q", line)
		}
		knownBreaks = append(knownBreaks, &knownBreak{step: f[0], promise: f[1], where: f[2], words: f[3]})
	}
	return nil
}

func known(where string, b Broken) bool {
	knownMu.Lock()
	defer knownMu.Unlock()
	for _, k := range knownBreaks {
		if k.promise == b.Promise && k.where == where && strings.Contains(b.What, k.words) {
			k.seen = true
			return true
		}
	}
	return false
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
	whole := *inside == "" && *kind == "" && *seed == 0 && flag.Lookup("test.run").Value.String() == "" && flag.Lookup("test.skip").Value.String() == ""
	if code == 0 && whole {
		for _, k := range knownBreaks {
			if !k.seen {
				fmt.Printf("nothing breaks this any more, so take its line out of testdata/known-breaks: %s | %s | %s | %s\n", k.step, k.promise, k.where, k.words)
				code = 1
			}
		}
	}
	os.Exit(code)
}

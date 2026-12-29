//go:build linux

// Command plant says by machine which test is needed. See README.md.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var began = time.Now()

func say(format string, args ...any) {
	fmt.Printf("%7s  %s\n", time.Since(began).Round(time.Second), fmt.Sprintf(format, args...))
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "in-a-box" {
		os.Exit(inABox())
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "plant:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		packages = flag.String("package", "", "whose faults to play: folders of packages with commas between, such as internal/relay")
		out      = flag.String("out", "", "the folder for the planted program, the journals and the answer")
		part     = flag.String("part", "1/1", "which part of the faults to play here, such as 3/8")
		minutes  = flag.Float64("minutes", 0, "stop planting after this long. The same command goes on later")
		number   = flag.Int("faults", 0, "stop after this many faults, 0 for all")
		workers  = flag.Int("workers", 6, "how many boxes run at a time")
		net      = flag.Float64("net", 16, "seconds of stories for a fault that a test sees. One that no test sees gets a quarter. The first eight stories see nine tenths of what the net sees at all")
		most     = flag.Float64("risk", 0.1, "call a test needless when the chance is below this that a fault still to be played makes it needed")
		answer   = flag.Bool("answer", false, "play nothing: weigh what the journals in the folder say, from all parts")
		without  = flag.String("without", "", "with -answer: a file of tests, one on a line. Prints the faults that nobody sees any more when they go")
		patched  = flag.String("patch", "", "play a mistake that you wrote down as a patch, and print who notices it")
		show     = flag.String("show", "", "print one fault as a patch, by its name in faults.tsv")
	)
	flag.Parse()
	root, err := git(".", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	if *out == "" || *packages == "" && !*answer && *show == "" && *patched == "" {
		return errors.New("name the packages and a folder: -package internal/relay -out ~/plant/relay")
	}
	var k, of int
	if n, err := fmt.Sscanf(*part, "%d/%d", &k, &of); n != 2 || err != nil || k < 1 || k > of {
		return fmt.Errorf("-part %s: say which of how many, such as 3/8", *part)
	}
	l := &lab{root: strings.TrimSpace(root), workers: *workers, world: make(chan bool, 2)}
	if l.out, err = filepath.Abs(*out); err != nil {
		return err
	}
	if strings.HasPrefix(l.out, "/tmp/") {
		return errors.New("-out: each box has a /tmp of its own and would not see yours, so name a folder elsewhere")
	}
	for f := range strings.SplitSeq(*packages, ",") {
		if f = strings.Trim(strings.TrimPrefix(f, "./"), "/"); f != "" {
			l.play = append(l.play, f)
		}
	}
	if err := l.prepare(); err != nil {
		return err
	}
	if *show != "" {
		i := slices.IndexFunc(l.faults, func(f *fault) bool { return f.name == *show })
		if i < 0 {
			return fmt.Errorf("no fault has the name %s", *show)
		}
		text, err := patch(l.root, l.faults[i])
		fmt.Print(text)
		return err
	}
	if err := l.whoMaySee(); err != nil {
		return err
	}
	say("%d places to plant a fault, and %d tests, stories and worlds that may see one", len(l.faults), len(l.tests))
	if *patched != "" {
		return l.person(*patched)
	}
	if !*answer {
		name := fmt.Sprintf("%dof%d", k, of)
		if err := l.controls(name); err != nil {
			return err
		}
		say("each test has run with nothing planted")
		var until time.Time
		if *minutes > 0 {
			until = time.Now().Add(time.Duration(*minutes * float64(time.Minute)))
		}
		if err := l.plant(name, k, of, until, *number, *net); err != nil {
			return err
		}
	}
	return l.answer(*most, *without)
}

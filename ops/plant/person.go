//go:build linux

package main

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// person plays a mistake that somebody wrote down as a patch, with ordinary builds and none of the machine's faults: what
// a test fears is often something that is added, and the machine only breaks what is there. It prints who notices.
func (l *lab) person(patched string) error {
	text, err := os.ReadFile(patched)
	if err != nil {
		return err
	}
	said, err := rows[control](l.in("controls-*.jsonl"))
	if err != nil {
		return err
	}
	l.learn(said)
	played, err := rows[round](l.in("rounds-*.jsonl"))
	if err != nil {
		return err
	}
	l.distrust(played)
	p := &lab{root: l.root, out: l.in("person"), workers: l.workers, world: l.world}
	for line := range strings.Lines(string(text)) {
		if file, ok := strings.CutPrefix(line, "+++ b/"); ok {
			file, _, _ = strings.Cut(strings.TrimSpace(file), "\t")
			if folder := path.Dir(file); !slices.Contains(p.folders, folder) {
				p.folders = append(p.folders, folder)
			}
		}
	}
	if err := os.RemoveAll(p.out); err != nil {
		return err
	}
	defer os.RemoveAll(p.out)
	if err := os.MkdirAll(p.in("built"), 0o755); err != nil {
		return err
	}
	files, err := git(l.root, "ls-files", "-z")
	if err != nil {
		return err
	}
	if err := p.copyProgram(strings.Split(strings.TrimSuffix(files, "\x00"), "\x00")); err != nil {
		return err
	}
	c := exec.Command("patch", "-s", "-p1")
	c.Dir, c.Stdin = p.tree(), strings.NewReader(string(text))
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("%s does not apply: %w\n%s", filepath.Base(patched), err, out)
	}
	if err := p.buildTests(); err != nil {
		return err
	}
	whose, err := os.ReadFile(p.in("whose"))
	if err != nil {
		return err
	}
	var groups [][]*test
	in := map[string][]*test{}
	for _, t := range l.tests {
		switch {
		case !t.trusted():
		case t.ofTheNet():
			groups = append(groups, []*test{t})
		case slices.Contains(strings.Fields(string(whose)), t.folder):
			in[t.folder] = append(in[t.folder], t)
		}
	}
	for _, tests := range in {
		slices.SortFunc(tests, func(a, b *test) int { return cmp.Compare(b.seconds, a.seconds) })
		for n := 0; n < len(tests); {
			size := 1
			if tests[n].seconds < 1 {
				size = min(60, len(tests)-n)
			}
			groups, n = append(groups, tests[n:n+size]), n+size
		}
	}
	say("%s is built, and %d groups of tests, stories and worlds play it", filepath.Base(patched), len(groups))
	var mu sync.Mutex
	var red []string
	left := 0
	err = each(p.workers, time.Time{}, groups, func(tests []*test) error {
		results := map[*test]result{}
		if tests[0].ofTheNet() {
			r, err := p.runNet(tests[0], nothing, nil)
			if err != nil {
				return err
			}
			results[tests[0]] = r
		} else if results, err = p.run(tests[0].folder, tests, nothing, nil); err != nil {
			return err
		}
		for _, t := range tests {
			r, ok := results[t]
			if ok && r.how != "green" && r.how != "skipped" { // once more, or it may be chance
				if r, err = p.runOne(t, nothing, nil); err != nil {
					return err
				}
			}
			mu.Lock()
			if !ok {
				left++
			} else if r.how != "green" && r.how != "skipped" {
				red = append(red, t.name+"\t"+r.how+"\t"+strings.Join(r.cases, " "))
			}
			mu.Unlock()
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.Sort(red)
	for _, line := range red {
		fmt.Println(line)
	}
	say("%d notice it. %d were not asked, since it ended their program", len(red), left)
	return nil
}

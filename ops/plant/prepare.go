//go:build linux

package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	_ "embed"
)

//go:embed planted/planted.go
var plantedText []byte

// A lab is the program with every fault in it, built once, and whoever may see one.
type lab struct {
	root, out string
	folders   []string // where faults are planted: the packages of the program
	play      []string // of them, those whose faults are played now
	faults    []*fault
	tests     []*test
	named     map[string]*test
	workers   int
	world     chan bool // two at a time: each may take gigabytes
}

func (l *lab) in(name ...string) string {
	return filepath.Join(append([]string{l.out}, name...)...)
}

func (l *lab) tree(name ...string) string { return l.in(append([]string{"tree"}, name...)...) }

func (l *lab) binary(folder string) string {
	return l.in("built", strings.ReplaceAll(folder, "/", "-")+".test")
}

func git(root string, args ...string) (string, error) {
	c := exec.Command("git", args...)
	c.Dir, c.Stderr = root, os.Stderr
	out, err := c.Output()
	return string(out), err
}

// program is the folders of the packages that the program is built from.
func program(root string) ([]string, error) {
	all, err := list(root, "-deps", "./cmd/subrouter")
	if err != nil {
		return nil, err
	}
	var folders []string
	for _, p := range all {
		if folder, ok := strings.CutPrefix(p.ImportPath, module+"/"); ok {
			folders = append(folders, folder)
		}
	}
	slices.Sort(folders)
	return folders, nil
}

// whose is the folders of the packages whose tests can come by a fault: those that use a planted package, however far off.
func (l *lab) whose() ([]string, error) {
	all, err := list(l.root, "./...")
	if err != nil {
		return nil, err
	}
	deps := map[string][]string{}
	for _, p := range all {
		deps[p.ImportPath] = append(p.Deps, p.ImportPath)
	}
	var folders []string
	for _, p := range all {
		folder := strings.TrimPrefix(p.ImportPath, module+"/")
		if len(p.TestGoFiles)+len(p.XTestGoFiles) == 0 || folder == "internal/edge" {
			continue
		}
		uses := deps[p.ImportPath]
		for _, i := range append(p.TestImports, p.XTestImports...) {
			uses = append(uses, deps[i]...)
		}
		if slices.ContainsFunc(l.folders, func(f string) bool { return slices.Contains(uses, module+"/"+f) }) {
			folders = append(folders, folder)
		}
	}
	return folders, nil
}

// prepare copies the program, plants everything in the copy and builds it, unless that is done.
func (l *lab) prepare() error {
	files, err := git(l.root, "ls-files", "-co", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	sum := sha256.New()
	sum.Write(plantedText)
	var names []string
	for name := range strings.SplitSeq(files, "\x00") {
		if name == "" || strings.HasPrefix(name, "ops/plant/") {
			continue
		}
		text, err := os.ReadFile(filepath.Join(l.root, name))
		if os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		if !strings.HasPrefix(name, "ops/") {
			fmt.Fprintln(sum, name, len(text))
			sum.Write(text)
		}
		names = append(names, name)
	}
	if l.folders, err = program(l.root); err != nil {
		return err
	}
	for _, folder := range l.play {
		if !slices.Contains(l.folders, folder) {
			return fmt.Errorf("%s is no package that the program is built from", folder)
		}
	}
	if l.faults, err = find(l.root, l.folders); err != nil {
		return err
	}
	for _, f := range l.faults {
		fmt.Fprintln(sum, f.name)
	}
	is := fmt.Sprintf("%x\n", sum.Sum(nil)[:8])
	was, err := os.ReadFile(l.in("program"))
	if err == nil && string(was) != is {
		return fmt.Errorf("%s holds the answers for another program: name a new folder", l.out)
	}
	refused, err := os.ReadFile(l.in("refused"))
	for line := range strings.Lines(string(refused)) {
		if n, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && n < len(l.faults) {
			l.faults[n].doesNotBuild = true
		}
	}
	if err == nil {
		return nil
	}
	if err := os.RemoveAll(l.tree()); err != nil {
		return err
	}
	if err := os.MkdirAll(l.in("built"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(l.in("program"), []byte(is), 0o644); err != nil {
		return err
	}
	if err := l.copyProgram(names); err != nil {
		return err
	}
	if err := os.MkdirAll(l.tree("internal/planted"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(l.tree("internal/planted/planted.go"), plantedText, 0o644); err != nil {
		return err
	}
	if err := l.build(); err != nil {
		return err
	}
	var no strings.Builder
	for _, f := range l.faults {
		if f.doesNotBuild {
			fmt.Fprintln(&no, f.n)
		}
	}
	return os.WriteFile(l.in("refused"), []byte(no.String()), 0o644)
}

func (l *lab) copyProgram(names []string) error {
	for _, name := range names {
		if err := copyFile(filepath.Join(l.root, name), l.tree(name)); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	kind, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if kind.Mode()&os.ModeSymlink != 0 {
		where, err := os.Readlink(from)
		if err != nil {
			return err
		}
		return os.Symlink(where, to)
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, kind.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

var atLine = regexp.MustCompile(`(?m)^(?:vet: )?(?:\./)?([^\s:]+\.go):(\d+):\d+: (.*)$`)

// build makes the test programs and the net. A fault that the compiler or go vet does not take is left out, by its line.
func (l *lab) build() error {
	var paths []string
	for _, f := range l.folders {
		paths = append(paths, "./"+f)
	}
	for _, step := range [][]string{{"build", "-gcflags=-e"}, {"vet"}} {
		for round := 0; ; round++ {
			if err := lay(l.root, l.tree(), l.faults); err != nil {
				return err
			}
			c := exec.Command("go", append(step, paths...)...)
			c.Dir = l.tree()
			out, err := c.CombinedOutput()
			if err == nil {
				break
			}
			left := 0
			for _, m := range atLine.FindAllSubmatch(out, -1) {
				line, _ := strconv.Atoi(string(m[2]))
				for _, f := range l.faults {
					if f.file == string(m[1]) && f.line == line && !f.doesNotBuild {
						f.doesNotBuild = true
						left++
					}
				}
			}
			if left == 0 || round > 20 {
				return fmt.Errorf("go %s of the planted program: %w\n%s", step[0], err, out[:min(len(out), 3000)])
			}
			say("go %s refuses %d faults, which are left out", step[0], left)
		}
	}
	return l.buildTests()
}

// buildTests makes the test programs of whoever uses the planted packages, and the net.
func (l *lab) buildTests() error {
	whose, err := l.whose()
	if err != nil {
		return err
	}
	var all sync.WaitGroup
	failed := make([]error, len(whose)+1)
	turn := make(chan bool, 3)
	for i, folder := range whose {
		all.Go(func() {
			turn <- true
			defer func() { <-turn }()
			c := exec.Command("go", "test", "-c", "-vet=off", "-o", l.binary(folder), "./"+folder)
			c.Dir = l.tree()
			if out, err := c.CombinedOutput(); err != nil {
				failed[i] = fmt.Errorf("the tests of %s: %w\n%s", folder, err, out[:min(len(out), 3000)])
			}
		})
	}
	all.Go(func() { failed[len(whose)] = l.buildNet() })
	all.Wait()
	for _, err := range failed {
		if err != nil {
			return err
		}
	}
	return os.WriteFile(l.in("whose"), []byte(strings.Join(whose, "\n")), 0o644)
}

// The net builds its programs, plays, and takes them away. In the copy it gives them here instead of playing.
const (
	netFile = "internal/edge/build_test.go"
	netLine = "\tinner, err := fenced(work, here)\n"
	netKeep = "\tif keep := os.Getenv(\"PLANT_KEEP\"); keep != \"\" {\n\t\treturn 0, exec.Command(\"cp\", filepath.Join(work, \"edge\"), filepath.Join(work, \"subrouter\"), keep).Run()\n\t}\n"
)

func (l *lab) buildNet() error {
	text, err := os.ReadFile(l.tree(netFile))
	if err != nil {
		return err
	}
	if n := bytes.Count(text, []byte(netLine)); n != 1 {
		return fmt.Errorf("%s has %d of the line before which the net is built, and not one: %q", netFile, n, netLine)
	}
	if err := os.WriteFile(l.tree(netFile), bytes.Replace(text, []byte(netLine), []byte(netKeep+netLine), 1), 0o644); err != nil {
		return err
	}
	c := exec.Command("go", "test", "-count=1", "-vet=off", "./internal/edge")
	c.Dir, c.Env = l.tree(), append(os.Environ(), "PLANT_KEEP="+l.in("built"), "EDGE_OLD=", "EDGE_FAULT=", "EDGE_COVER=")
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("the net: %w\n%s", err, out[:min(len(out), 3000)])
	}
	return nil
}

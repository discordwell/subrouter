//go:build linux

package main

import (
	"bytes"
	"cmp"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const module = "github.com/discordwell/subrouter"

// apply makes edits in a text. Edits lie side by side or inside each other, and those of one piece go by their layers.
func apply(text []byte, edits []edit) []byte {
	type mark struct {
		at   int
		text string
		cut  int // bytes of the source that go
		less func() [4]int
	}
	var marks []mark
	for _, e := range edits {
		if e.instead {
			marks = append(marks, mark{e.from, e.before, e.to - e.from, func() [4]int { return [4]int{1, 0, 0, 0} }})
			continue
		}
		// At one place first what ends there, the inner one before the outer, then what begins there, the outer one first.
		if e.before != "" {
			marks = append(marks, mark{e.from, e.before, 0, func() [4]int {
				if e.layer < 0 {
					return [4]int{2, -1 << 40, 0, 0}
				}
				return [4]int{2, -e.to, e.layer, 0}
			}})
		}
		if e.after != "" {
			marks = append(marks, mark{e.to, e.after, 0, func() [4]int { return [4]int{0, -e.from, -e.layer, 0} }})
		}
	}
	slices.SortStableFunc(marks, func(a, b mark) int {
		if a.at != b.at {
			return cmp.Compare(a.at, b.at)
		}
		x, y := a.less(), b.less()
		return slices.Compare(x[:], y[:])
	})
	var out bytes.Buffer
	last := 0
	for _, m := range marks {
		out.Write(text[last:m.at])
		out.WriteString(m.text)
		last = m.at + m.cut
	}
	out.Write(text[last:])
	return out.Bytes()
}

// lay writes the planted text of every file that has faults into the tree, from the source in root.
func lay(root, tree string, all []*fault) error {
	in := map[string][]edit{}
	put := func(file string, n int, e edit) {
		if strings.Contains(e.before, "%d") {
			e.before = fmt.Sprintf(e.before, n)
		}
		in[file] = append(in[file], e)
	}
	for _, f := range all {
		if f.doesNotBuild {
			continue
		}
		for _, e := range f.laid {
			put(f.file, f.n, e)
		}
		for _, e := range f.elsewhere {
			put(e.file, f.n, e.edit)
		}
	}
	for file, edits := range in {
		text, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			return err
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, text, parser.ImportsOnly)
		if err != nil {
			return err
		}
		// On a line that is there already, so that each line keeps its number.
		line := "import planted_ \"" + module + "/internal/planted\"; "
		at := int(parsed.Name.End() - parsed.FileStart)
		if len(parsed.Decls) > 0 {
			at = int(parsed.Decls[0].Pos() - parsed.FileStart)
		} else {
			line = "; " + strings.TrimSuffix(line, "; ")
		}
		edits = append(edits, edit{from: at, to: at, before: line, layer: -2})
		if err := os.WriteFile(filepath.Join(tree, file), apply(text, edits), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// patch is one fault as a person would have made it, for EDGE_FAULT, for patch -p1, and to read.
func patch(root string, f *fault) (string, error) {
	in := map[string][]edit{f.file: slices.Clone(f.read)}
	if f.kind == shift {
		return "", fmt.Errorf("%s is no fault: it draws one more random number", f.name)
	}
	for _, e := range f.elsewhereRead {
		in[e.file] = append(in[e.file], e.edit)
	}
	var files []string
	for file := range in {
		files = append(files, file)
	}
	slices.Sort(files)
	work, err := os.MkdirTemp("", "plant-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	var out strings.Builder
	for _, file := range files {
		text, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			return "", err
		}
		now, err := format.Source(apply(text, in[file]))
		if err != nil {
			return "", err
		}
		for side, t := range map[string][]byte{"a": text, "b": now} {
			to := filepath.Join(work, side, file)
			if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(to, t, 0o644); err != nil {
				return "", err
			}
		}
		c := exec.Command("diff", "-u", "--label", "a/"+file, "--label", "b/"+file, "a/"+file, "b/"+file)
		c.Dir = work
		diff, _ := c.Output() // 1 when they differ
		out.Write(diff)
	}
	return out.String(), nil
}

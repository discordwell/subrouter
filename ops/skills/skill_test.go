// Package skills holds the subrouter skill to the tree. An agent follows it to the letter, so a command, a flag, a section of
// PATCHES or a line of the log that is renamed elsewhere sends it wrong. ops/docscheck looks at its paths, settings and routes. The
// other skills here name Claude Code's things.
package skills

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	sectionRE     = regexp.MustCompile(`§(\d+(?:\.\d+)*)`)
	spanRE        = regexp.MustCompile("`([^`\n]+)`")
	flagRE        = regexp.MustCompile("(?:^|[\\s\\[(`])--([a-z][a-z-]*)")
	placeholderRE = regexp.MustCompile(`\.\.\.|<[^>]*>`)
	wordRE        = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	// What another check or another program knows.
	elsewhereRE = regexp.MustCompile(`^(?:(?:\./)?(?:ops|deploy|cmd|internal|selectacct)/|(?:AGENTS|README)\.md|/_subrouter/|[A-Z][A-Z0-9]*_[A-Z0-9_]+(?:=\S*)?$|--|(?:codex|curl|git|journalctl|launchctl|go|env)\b)`)
)

type tree struct {
	source, cli, patches string
	sr                   string // the program, which says itself whether it has a command
}

func loadTree(t *testing.T) tree {
	t.Helper()
	root := filepath.Join("..", "..")
	list, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatal(err)
	}
	var tr tree
	for _, rel := range strings.Split(string(list), "\x00") {
		ext := filepath.Ext(rel)
		code := ext == ".go" || ext == ".py" || ext == ".sh" || strings.HasPrefix(rel, "ops/bin/") || rel == "Makefile"
		if !code && rel != "ops/PATCHES.md" || strings.HasPrefix(rel, "ops/skills/") || strings.HasSuffix(rel, "_test.go") {
			continue
		}
		text, _ := os.ReadFile(filepath.Join(root, rel)) // one that is deleted and not yet committed is empty
		switch {
		case !code:
			tr.patches = "\n" + string(text)
			continue
		case strings.HasPrefix(rel, "cmd/subrouter/"):
			tr.cli += string(text)
		}
		tr.source += "\n" + string(text)
	}
	tr.sr = filepath.Join(t.TempDir(), "sr")
	if out, err := exec.Command("go", "build", "-C", root, "-o", tr.sr, "./cmd/subrouter").CombinedOutput(); err != nil {
		t.Fatalf("build sr: %v\n%s", err, out)
	}
	return tr
}

// missing says what the text names and the tree has not.
func (tr tree) missing(text string) (missing []string) {
	inCode := false
	for i, line := range strings.Split(text, "\n") {
		add := func(what string, args ...any) {
			missing = append(missing, fmt.Sprintf("line %d: ", i+1)+fmt.Sprintf(what, args...))
		}
		for _, m := range sectionRE.FindAllStringSubmatch(line, -1) {
			top, _, nested := strings.Cut(m[1], ".")
			if !strings.Contains(tr.patches, "\n## "+top+". ") || nested && !regexp.MustCompile(`[^0-9.]`+regexp.QuoteMeta(m[1])+`[^0-9]`).MatchString(tr.patches) {
				add("ops/PATCHES.md has no §%s", m[1])
			}
		}
		var spans []string
		if strings.HasPrefix(line, "```") {
			inCode = !inCode
		} else if inCode {
			if command, _, _ := strings.Cut(line, " #"); strings.HasPrefix(command, "sr ") {
				spans = []string{command}
			}
		} else {
			for _, m := range spanRE.FindAllStringSubmatch(line, -1) {
				spans = append(spans, m[1])
			}
		}
		for _, span := range spans {
			fields := strings.Fields(span)
			if program := fields[0]; program == "sr" || program == "subrouter" || strings.HasPrefix(span, "--") {
				for _, m := range flagRE.FindAllStringSubmatch(span, -1) {
					if !strings.Contains(tr.cli, `"`+m[1]+`"`) && !strings.Contains(tr.cli, `"--`+m[1]+`"`) {
						add("`%s`: sr has no --%s", span, m[1])
					}
				}
				words := []string{"help"}
				for _, word := range fields[1:] {
					if !wordRE.MatchString(word) {
						break
					}
					words = append(words, word)
				}
				if len(words) > 1 && !strings.HasPrefix(span, "--") {
					ask := exec.Command(tr.sr, words...)
					ask.Env = []string{"HOME=" + filepath.Dir(tr.sr)}
					if said, err := ask.CombinedOutput(); err != nil {
						add("`%s`: %s", span, strings.TrimSpace(string(said)))
					}
				}
				continue
			}
			if target, make := strings.CutPrefix(span, "make "); make {
				span = target + ":"
			}
			if elsewhereRE.MatchString(span) {
				continue
			}
			for _, part := range placeholderRE.Split(span, -1) {
				if part = strings.TrimSpace(part); !strings.Contains(tr.source, part) {
					add("nothing in the tree says %q", part)
				}
			}
		}
	}
	return missing
}

func TestTheSubrouterSkillNamesOnlyWhatExists(t *testing.T) {
	text, err := os.ReadFile("subrouter/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(text), "---\nname: subrouter\ndescription: ") {
		t.Error("Claude Code loads no skill without its folder's name and a description at the top")
	}
	tr := loadTree(t)
	for _, problem := range tr.missing(string(text)) {
		t.Errorf("subrouter/SKILL.md, %s", problem)
	}
	for _, made := range []string{
		"See §999.", "See §46.99.", "Run `sr no-such-verb`.", "Run `sr claude kill <name>`.", "Run `sr status --no-such-flag`.", "Pass `--no-such-flag`.",
		"```bash\nsr daemon reset   # demo\n```", "Run `make no-such-target`.", "It logs `no such line`.", "It prints `<account> is nowhere in the tree`.",
	} {
		if got := tr.missing(made); len(got) != 1 {
			t.Errorf("%q: found %q, want one", made, got)
		}
	}
}

package docscheck

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// docs/design/rulings.tsv says where each section of PATCHES.md, each known
// issue and each dated ruling of the owner lives from now on. A row has six
// cells:
//
//	source  "§93", "known: " and the first words of the issue's heading, or
//	        "code: " and words of the comment, which still find it after a move
//	date    the day of the ruling or the incident, more than one with spaces
//	kind    ruling, incident, change or issue
//	says    one sentence
//	place   "file.md#heading", more than one with "; ", or "dropped: " and why
//	open    "step N keeps|moves|changes|breaks: " and what has to happen, or empty
const (
	rulingsFile  = "docs/design/rulings.tsv"
	promisesFile = "docs/design/promises.md"
	noteLines    = 1500
)

var (
	rulingKinds = map[string]bool{"ruling": true, "incident": true, "change": true, "issue": true}
	dateRE      = regexp.MustCompile(`\b20\d\d-\d\d-\d\d\b`)
	ownerRE     = regexp.MustCompile(`(?i)\b(?:owner(?:'s)?|ruling|ruled)\b`)
	commentRE   = regexp.MustCompile(`^\s*(?://+|#+|\*|--)\s?`)
	sectionRE   = regexp.MustCompile(`^## (\d+)\.`)
	sourceRE    = regexp.MustCompile(`^(?:§(\d+)(?:\.\d+)?|known: .+|code: .+)$`)
	openRE      = regexp.MustCompile(`^step \d+[abc]? (?:keeps|moves|changes|breaks): .+`)
	paragraphRE = regexp.MustCompile(`\n\s*\n|\n(?:[-*]|\d+\.) `)
)

type ruling struct {
	line                                  int
	source, date, kind, says, place, open string
}

func TestEveryRulingHasAPlace(t *testing.T) {
	root := repoRoot(t)
	files := map[string]string{}
	for _, rel := range trackedFiles(t, root) {
		if data, err := os.ReadFile(filepath.Join(root, rel)); err == nil && !strings.Contains(rel, "testdata/") {
			files[rel] = string(data)
		}
	}
	for _, problem := range rulingProblems(files) {
		t.Error(problem)
	}
}

// rulingProblems reads a tree, path to text, and names what has no place.
func rulingProblems(files map[string]string) (problems []string) {
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	var rows []ruling
	lines := strings.Split(strings.Trim(files[rulingsFile], "\n"), "\n")
	for n, line := range lines[1:] {
		cells := strings.Split(line, "\t")
		if len(cells) != 6 {
			report("%s:%d has %d cells, not 6", rulingsFile, n+2, len(cells))
			continue
		}
		rows = append(rows, ruling{n + 2, cells[0], cells[1], cells[2], cells[3], cells[4], cells[5]})
	}

	sections, issues, comments := sources(files)
	for _, r := range rows {
		at := fmt.Sprintf("%s:%d (%s)", rulingsFile, r.line, r.source)
		switch {
		case !sourceRE.MatchString(r.source):
			report("%s: no such kind of source", at)
		case strings.HasPrefix(r.source, "code: ") && !anyContains(comments, r.source[6:]):
			report("%s: no comment has these words any more; if the ruling still stands, find its new words, and if its section has a row, delete this one", at)
		}
		if !rulingKinds[r.kind] || r.says == "" || r.kind == "ruling" && !dateRE.MatchString(r.date) {
			report("%s: needs a kind, a sentence and, for a ruling, a date", at)
		}
		if r.open != "" && !openRE.MatchString(r.open) {
			report("%s: open must read \"step N keeps|moves|changes|breaks: what\"", at)
		}
		if because, dropped := strings.CutPrefix(r.place, "dropped: "); dropped {
			if because == "" {
				report("%s: dropped without a reason", at)
			}
			continue
		}
		dated := false
		for _, place := range strings.Split(r.place, "; ") {
			file, heading, _ := strings.Cut(place, "#")
			if file == promisesFile && files[file] == "" {
				continue // The promises come with internal/edge.
			}
			body, ok := underHeading(files[file], heading)
			if !ok || file == "ops/PATCHES.md" || file == "ops/KNOWN-ISSUES.md" {
				report("%s: %q is not a place", at, place)
			}
			inNote := path.Dir(file) == "docs/design" && file != promisesFile
			dated = dated || inNote && containsAny(body, strings.Fields(r.date))
		}
		if r.kind == "ruling" && !dated {
			report("%s: no design note has this ruling with its date %s", at, r.date)
		}
	}

	has := func(match func(ruling) bool) bool {
		for _, r := range rows {
			if match(r) {
				return true
			}
		}
		return false
	}
	for number, body := range sections {
		inSection := func(r ruling) bool {
			m := sourceRE.FindStringSubmatch(r.source)
			return m != nil && m[1] == number
		}
		if !has(inSection) {
			report("ops/PATCHES.md §%s has no row", number)
		}
		for _, paragraph := range paragraphRE.Split(body, -1) {
			for _, date := range rulingDates(paragraph) {
				if !has(func(r ruling) bool { return inSection(r) && strings.Contains(r.date, date) }) {
					report("ops/PATCHES.md §%s names the owner near %s, and no row of that section has the date", number, date)
				}
			}
		}
	}
	for _, heading := range issues {
		if !has(func(r ruling) bool { return strings.HasPrefix(heading, strings.TrimPrefix(r.source, "known: ")) }) {
			report("ops/KNOWN-ISSUES.md %q has no row", heading)
		}
	}
	for at, comment := range comments {
		for _, date := range rulingDates(comment) {
			if !has(func(r ruling) bool {
				words, ok := strings.CutPrefix(r.source, "code: ")
				return ok && strings.Contains(comment, words) && strings.Contains(r.date, date)
			}) {
				report("%s names the owner near %s, and no code row has words of it with that date", at, date)
			}
		}
	}

	total := 0
	for rel, text := range files {
		if path.Dir(rel) == "docs/design" && strings.HasSuffix(rel, ".md") && rel != promisesFile {
			total += strings.Count(text, "\n")
		}
	}
	if total > noteLines {
		report("the design notes have %d lines together, over %d", total, noteLines)
	}
	return problems
}

// sources finds what needs a row: the sections by number, the headings of the
// known issues, and every comment, as one line, by where it starts.
func sources(files map[string]string) (sections map[string]string, issues []string, comments map[string]string) {
	sections, comments = map[string]string{}, map[string]string{}
	number := ""
	for _, line := range strings.Split(files["ops/PATCHES.md"], "\n") {
		if m := sectionRE.FindStringSubmatch(line); m != nil {
			number = m[1]
		}
		if number != "" {
			sections[number] += line + "\n"
		}
	}
	for _, line := range strings.Split(files["ops/KNOWN-ISSUES.md"], "\n") {
		if heading, ok := strings.CutPrefix(line, "## "); ok {
			issues = append(issues, heading)
		}
	}
	for rel, text := range files {
		if strings.HasSuffix(rel, ".md") || strings.HasSuffix(rel, ".tsv") || rel == "ops/docscheck/rulings_test.go" {
			continue
		}
		start, words := 0, []string(nil)
		for n, line := range append(strings.Split(text, "\n"), "") {
			if mark := commentRE.FindString(line); mark != "" {
				if words == nil {
					start = n + 1
				}
				words = append(words, strings.Fields(line[len(mark):])...)
				continue
			}
			if words != nil {
				comments[fmt.Sprintf("%s:%d", rel, start)] = strings.Join(words, " ")
			}
			words = nil
		}
	}
	return sections, issues, comments
}

// rulingDates are the dates within 160 bytes of a word for the owner's say.
func rulingDates(text string) (dates []string) {
	for _, d := range dateRE.FindAllStringIndex(text, -1) {
		if ownerRE.MatchString(text[max(0, d[0]-160):min(len(text), d[1]+160)]) {
			dates = append(dates, text[d[0]:d[1]])
		}
	}
	return dates
}

// underHeading is the part of a Markdown file from the heading with this
// anchor to the next heading of its level or above.
func underHeading(text, anchor string) (string, bool) {
	level, body := 0, []string(nil)
	for _, line := range strings.Split(text, "\n") {
		marks := len(line) - len(strings.TrimLeft(line, "#"))
		if marks > 0 && strings.HasPrefix(line[marks:], " ") {
			if level > 0 && marks <= level {
				break
			}
			if level == 0 && slugs(line)[anchor] {
				level = marks
			}
		}
		if level > 0 {
			body = append(body, line)
		}
	}
	return strings.Join(body, "\n"), level > 0
}

func containsAny(text string, words []string) bool {
	for _, word := range words {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

func anyContains(texts map[string]string, words string) bool {
	for _, text := range texts {
		if strings.Contains(text, words) {
			return true
		}
	}
	return false
}

// A made-up tree in which everything has a place, and one fault at a time.
func TestTheRulingsCheckSeesWhatIsMissing(t *testing.T) {
	const head = "source\tdate\tkind\tsays\tplace\topen\n"
	tree := func() map[string]string {
		return map[string]string{
			"ops/PATCHES.md":         "## 1. One\n\nThe owner, 2026-01-02: \"stay\".\n",
			"ops/KNOWN-ISSUES.md":    "## A limit\n",
			"a.go":                   "// The owner, 2026-01-02:\n// \"stay put\".\nvar a int\n",
			"docs/design/running.md": "# Running\n\n## Stay\n\nIt stays (the owner, 2026-01-02).\n\n## Else\n\nNo date.\n",
			rulingsFile: head +
				"§1\t2026-01-02\truling\tIt stays.\tdocs/design/running.md#stay\tstep 9 keeps: the line.\n" +
				"known: A limit\t\tissue\tIt is limited.\tdropped: gone\t\n" +
				"code: \"stay put\"\t2026-01-02\truling\tIt stays.\tdocs/design/running.md#stay\t\n",
		}
	}
	if problems := rulingProblems(tree()); len(problems) > 0 {
		t.Fatalf("a whole tree has problems: %q", problems)
	}
	for _, fault := range []struct{ file, old, new, want string }{
		{"ops/PATCHES.md", "## 1.", "## 2. Two\n\n## 1.", "§2 has no row"},
		{"ops/PATCHES.md", "stay", "stay\". The owner, 2026-01-03: \"go", "near 2026-01-03"},
		{"ops/KNOWN-ISSUES.md", "A limit", "A limit\n## Another", `"Another" has no row`},
		{"a.go", "var a int", "var a int\n// Ruling 2026-02-02: go.", "a.go:4 names the owner"},
		{"a.go", "stay put", "stay", "no comment has these words"},
		{"docs/design/running.md", "## Stay", "## Stays", "is not a place"},
		{"docs/design/running.md", "(the owner, 2026-01-02)", "", "no design note has this ruling"},
		{"docs/design/running.md", "No date.", strings.Repeat("\n", noteLines), "over 1500"},
		{rulingsFile, "dropped: gone", "dropped: ", "without a reason"},
		{rulingsFile, "step 9 keeps", "later", "open must read"},
	} {
		files := tree()
		files[fault.file] = strings.Replace(files[fault.file], fault.old, fault.new, 1)
		if got := strings.Join(rulingProblems(files), "\n"); !strings.Contains(got, fault.want) {
			t.Errorf("%s with %q: got %q, want %q", fault.file, fault.new, got, fault.want)
		}
	}
}

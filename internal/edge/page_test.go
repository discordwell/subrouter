//go:build edge

package edge

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestThePageAndTheTestsAgree holds docs/design/promises.md to the names that are used here. Other pages point to its
// headings, and a reader trusts the names of tests under them.
func TestThePageAndTheTestsAgree(t *testing.T) {
	page := string(must1(os.ReadFile("../../docs/design/promises.md")))
	source := string(must1(os.ReadFile("judge_test.go")))
	var headings, promises []string
	for _, h := range regexp.MustCompile(`(?m)^### (.*)$`).FindAllStringSubmatch(page, -1) {
		headings = append(headings, strings.ReplaceAll(strings.ToLower(strings.ReplaceAll(h[1], ",", "")), " ", "-"))
	}
	for _, p := range regexp.MustCompile(`(?m)^\t\w+ += "([a-z-]+)"$`).FindAllStringSubmatch(source, -1) {
		promises = append(promises, p[1])
	}
	if !slices.Equal(headings, promises) || len(headings) == 0 {
		t.Errorf("the page has the headings\n%v\nand judge_test.go the promises\n%v", headings, promises)
	}
	var all strings.Builder
	for _, file := range must1(filepath.Glob("*_test.go")) {
		all.Write(must1(os.ReadFile(file)))
	}
	for i, section := range regexp.MustCompile(`(?m)^### .*$`).Split(page, -1)[1:] {
		if !strings.Contains(section, "\nHeld by ") {
			t.Errorf("the page names nothing that holds %s", headings[i])
		}
	}
	for _, p := range regexp.MustCompile(`(?m)^\t(\w+) += "[a-z-]+"$`).FindAllStringSubmatch(source, -1) {
		if len(regexp.MustCompile(`\b`+p[1]+`\b`).FindAllString(all.String(), 2)) < 2 {
			t.Errorf("no judge ever says that %s broke", p[1])
		}
	}
	names := map[string]bool{}
	for _, s := range scenarios {
		names[s.name] = true
	}
	for _, tape := range must1(filepath.Glob("testdata/*.tape")) {
		if name := strings.TrimSuffix(filepath.Base(tape), ".tape"); !names[name] {
			t.Errorf("no story has the tape of %s any more", name)
		}
	}
	for _, k := range kinds {
		names[k.name] = true
	}
	for _, line := range regexp.MustCompile(`(?m)^Held by .*$`).FindAllString(page, -1) {
		for _, name := range regexp.MustCompile("`([a-z-]+)`").FindAllStringSubmatch(line, -1) {
			if !names[name[1]] {
				t.Errorf("the page names a test that there is not: %s", name[1])
			}
		}
	}
	for _, k := range knownBreaks {
		if !slices.Contains(promises, k.promise) {
			t.Errorf("testdata/known-breaks names a promise that there is not: %s", k.promise)
		}
	}
}

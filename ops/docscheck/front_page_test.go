package docscheck

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const readmeWords = 1200

// A reader decides on the front page, so it stays short and what does not fit
// goes to docs/.
func TestTheReadmeStaysShort(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if words := len(strings.Fields(string(data))); words > readmeWords {
		t.Errorf("README.md has %d words, and %d is the most; move a section to docs/", words, readmeWords)
	}
}

var (
	anchorRE  = regexp.MustCompile(`\]\(([^)#\s]*)#([^)\s]+)\)`)
	headingRE = regexp.MustCompile(`(?m)^#{1,6} +(.+?) *$`)
	slugDrop  = regexp.MustCompile(`[^\p{L}\p{N} _-]`)
	fenceRE   = regexp.MustCompile("(?ms)^```.*?^```")
)

// slugs are the anchors GitHub gives a document's headings.
func slugs(doc string) map[string]bool {
	found := map[string]bool{}
	for _, m := range headingRE.FindAllStringSubmatch(fenceRE.ReplaceAllString(doc, ""), -1) {
		found[strings.ReplaceAll(slugDrop.ReplaceAllString(strings.ToLower(m[1]), ""), " ", "-")] = true
	}
	return found
}

func TestSectionLinksLandOnAHeading(t *testing.T) {
	root := repoRoot(t)
	for _, doc := range docs {
		file := path.Join("ops", doc)
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range anchorRE.FindAllStringSubmatch(string(data), -1) {
			target := file
			if strings.Contains(m[1], "://") {
				continue
			}
			if m[1] != "" {
				target = path.Join(path.Dir(file), m[1])
			}
			linked, err := os.ReadFile(filepath.Join(root, target))
			if err != nil {
				t.Errorf("%s links to %s: %v", file, target, err)
				continue
			}
			if !slugs(string(linked))[m[2]] {
				t.Errorf("%s links to %s#%s, and that document has no such heading", file, target, m[2])
			}
		}
	}
}

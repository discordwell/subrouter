package docscheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What a reader of the operator doc and the agent skill must find since
// PATCHES §96: that need holds a yes until under 0.9 and how a held answer
// reads, and that no other claim follows on one that is not settled.
var steadyNeedNames = []string{"still yes", "under 0.9", "30 minutes", "is not settled", "live read"}

func TestDocsSayHowNeedHolds(t *testing.T) {
	root := repoRoot(t)
	for _, rel := range []string{"ops/OPERATING.md", "ops/skills/subrouter/SKILL.md"} {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range steadyNeedNames {
			if !strings.Contains(string(data), name) {
				t.Errorf("%s does not name %q, which a reader needs since §96", rel, name)
			}
		}
	}
}

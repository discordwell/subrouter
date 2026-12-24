package skills

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// What the revive skill tells an agent about resuming a run, retrying a stage,
// and a `stopped` list, read as text. revive-workflow-agents/test_wf_prefix.mjs
// runs the prefix itself.

var (
	functionRE = regexp.MustCompile(`(?m)^(?:async )?function (\w+)\(`)
)

func reviveSkill(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("revive-workflow-agents", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// section returns the text under a "## " heading, up to the next one.
func section(t *testing.T, text, heading string) string {
	t.Helper()
	marker := "\n## " + heading + "\n"
	start := strings.Index(text, marker)
	if start < 0 {
		t.Fatalf("SKILL.md has no section %q", heading)
	}
	body := text[start+len(marker):]
	if end := strings.Index(body, "\n## "); end >= 0 {
		body = body[:end]
	}
	return body
}

func TestReviveSkillExplainsEachPartOfThePrefix(t *testing.T) {
	rule := section(t, reviveSkill(t), "Make a script revivable")
	defined := map[string]bool{}
	for _, m := range functionRE.FindAllStringSubmatch(rule, -1) {
		defined[m[1]] = true
	}
	for _, name := range []string{"step", "unit", "finish"} {
		if !defined[name] {
			t.Errorf("the prefix defines no function %s", name)
		}
		if !strings.Contains(rule, "\n- `"+name+"(") {
			t.Errorf("no bullet under the prefix explains %s()", name)
		}
	}
	if !strings.Contains(rule, "\n- **The probe gate.**") {
		t.Error("no bullet under the prefix explains the probe gate")
	}
}

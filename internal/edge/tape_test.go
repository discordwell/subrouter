//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"maps"

	"github.com/discordwell/subrouter/internal/models"
)

// Tape is what the outside saw, in order: turns and commands with their answers, provider calls that cost something,
// and at the end which accounts were read. Reads have no order and no count, because the daemon may read when it likes.
type Tape struct {
	mu    sync.Mutex
	lines []string
	reads map[string]map[string]bool
	sent  []byte // the last turn's body, as the client sent it
	muted bool
	clock bool // a world's tape says when, since nobody compares it
}

func (t *Tape) line(format string, args ...any) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.muted {
		return
	}
	line := fmt.Sprintf(format, args...)
	if t.clock {
		line = time.Now().UTC().Format("15:04:05.000 ") + line
	}
	t.lines = append(t.lines, line)
}

// background begins the name of a chat that a story only needs to go on: it stays off the tape.
const background = "works-on-"

// mute drops lines whose order the scenario does not fix.
func (t *Tape) mute(on bool) { t.mu.Lock(); t.muted = on; t.mu.Unlock() }

func (t *Tape) read(kind, account string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reads == nil {
		t.reads = map[string]map[string]bool{}
	}
	if t.reads[kind] == nil {
		t.reads[kind] = map[string]bool{}
	}
	t.reads[kind][account] = true
}

// call is one provider call that a turn or a command made, with the fields of its body that differ from what was sent.
func (t *Tape) call(path, account string, r *http.Request, body []byte) {
	if t == nil || strings.Contains(string(body), background) {
		return
	}
	var notes []string
	var got, sent map[string]json.RawMessage
	t.mu.Lock()
	known := json.Unmarshal(t.sent, &sent) == nil
	if json.Unmarshal(body, &got) == nil && got["model"] != nil {
		model := strings.Trim(string(got["model"]), `"`)
		if known && string(sent["model"]) != string(got["model"]) || strings.Contains(string(body), `"content":"."`) { // the daemon's own question
			model = chosen(model)
		}
		notes = append(notes, "model "+model)
	}
	if known && len(body) > 0 {
		for _, k := range slices.Sorted(maps.Keys(got)) {
			if string(sent[k]) != string(got[k]) {
				notes = append(notes, "changed "+k)
			}
		}
		for _, k := range slices.Sorted(maps.Keys(sent)) {
			if got[k] == nil {
				notes = append(notes, "without "+k)
			}
		}
	}
	t.mu.Unlock()
	if r.Header.Get("X-Api-Key") != "" {
		notes = append(notes, "has x-api-key")
	}
	t.line("  provider %s as %s%s", path, account, joined(notes))
}

// chosen is a model that no agent named. Each build takes the version that its own table puts first, so a tape says the family alone:
// it is not written anew for a new model, and an update shows none where the older build asks an older one.
func chosen(model string) string {
	if family, _ := models.Of(model); family.Name != "" {
		return "any " + family.Title
	}
	return model
}

func joined(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	return " (" + strings.Join(notes, "; ") + ")"
}

var scrubs = []struct {
	re *regexp.Regexp
	to string
}{
	{regexp.MustCompile(`(?m)^.*[┤│┼].*$`), "    (a line of the plot)"},
	{regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`), ""},
	{regexp.MustCompile(`/[^\s":]*/e-[0-9]+/[^\s":]*/m[0-9]+`), "$$HOME"},
	{regexp.MustCompile(`127\.0\.0\.1:[234]\d{4}`), "DAEMON"},
	{regexp.MustCompile(`0\.0\.0\.0:[234]\d{4}`), "0.0.0.0:PORT"},
	{regexp.MustCompile(`(begun on |until |tokens end"=")(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) \d+`), "${1}DATE"},
	{regexp.MustCompile(`srk_[0-9a-f]+`), "KEY"},
	{regexp.MustCompile(`\b[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\b`), "ID"},
	{regexp.MustCompile(`sr[a-z]?_[A-Za-z0-9_-]{16,}`), "TOKEN"},
	{regexp.MustCompile(`\b20\d\d-\d\d-\d\dT[0-9:.]+(Z|[+-]\d\d:\d\d)`), "TIME"},
	{regexp.MustCompile(`\b20\d\d-\d\d-\d\d\b`), "DATE"},
	{regexp.MustCompile(`( left) \d\d?/\d\d?\b`), "$1 DATE"},
	{regexp.MustCompile(`\b(Mon|Tue|Wed|Thu|Fri|Sat|Sun) \d\d:\d\d\b`), "DAY TIME"},
	{regexp.MustCompile(`\b\d+(\.\d+)?m?s\b`), "Ns"},
	{regexp.MustCompile(`codex-owner-[0-9a-f]{64}`), "codex-owner-HASH"},
	{regexp.MustCompile(`retry-after \d{4,}`), "retry-after HOURS"},
	{regexp.MustCompile(`\.tmp-\d+`), ".tmp-N"},
}

func (t *Tape) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	same := 0
	for i, line := range t.lines {
		if i > 0 && line == t.lines[i-1] {
			same++
		} else {
			same = 0
		}
		switch { // how often a loop went round is not the point
		case same < 3:
			out = append(out, line)
		case same == 3:
			out = append(out, line+" (and on)")
		}
	}
	for _, kind := range slices.Sorted(maps.Keys(t.reads)) {
		out = append(out, "read "+kind+": "+strings.Join(slices.Sorted(maps.Keys(t.reads[kind])), " "))
	}
	s := strings.Join(out, "\n") + "\n"
	for _, x := range scrubs {
		s = x.re.ReplaceAllString(s, x.to)
	}
	return s
}

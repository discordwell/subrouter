package burnpace

import (
	"flag"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

// thursday0701 is the clock of every captured page: only "Thu 07:01" and the
// day labels depend on it.
var thursday0701 = time.Date(2026, 11, 19, 7, 1, 0, 0, time.FixedZone("page", -6*3600))

func secondsAgo(seconds float64) time.Time {
	return thursday0701.Add(-time.Duration(seconds * float64(time.Second)))
}

// claude and codex are a measured oauth row with one weekly window, as the
// reference script's fixtures build them.
func claude(id string, usedPercent, resetHours float64) Row {
	return weekly("claude", "7d", id, usedPercent, resetHours)
}

func codex(id string, usedPercent, resetHours float64) Row {
	return weekly("codex", "primary", id, usedPercent, resetHours)
}

func weekly(provider, window, id string, usedPercent, resetHours float64) Row {
	return Row{
		Provider: provider, ID: id, AuthMode: "oauth", AuthChecked: true, AuthValid: true,
		Windows: []Window{{Name: window, UsedPercent: usedPercent, LimitSeconds: 604800,
			ResetAfterSeconds: int64(math.Round(resetHours * 3600))}},
	}
}

func localRows() []Row {
	return []Row{claude("l-one", 50, 40), claude("l-two", 30, 100), codex("shared-codex", 10, 90)}
}

func boxRows() []Row {
	return []Row{claude("b-one", 60, 30), claude("b-two", 20, 120), codex("shared-codex", 10, 90)}
}

// cutRow is a row the daemon's sweep never reached: unchecked, not valid, no
// windows.
func cutRow(provider, id string) Row {
	return Row{Provider: provider, ID: id, AuthMode: "oauth", SweepCut: true}
}

// home is a box of that name, read just now.
func home(rows ...Row) []Box { return []Box{BoxCurrent("home", time.Time{}, rows...)} }

const ioTimeout = "dial tcp 203.0.113.7:31416: i/o timeout"

// page is one recorded page, and the snapshot that draws it.
type page struct {
	golden   string // the file under testdata/ref/
	snapshot Snapshot
	outcome  Outcome
}

// pages show each line of the read-out once. The first was captured from the
// reference script; the others are this code's, for what only the daemon knows
// of a box.
func pages() []page {
	cut := make([]Row, 12)
	for i := range cut {
		cut[i] = cutRow("claude", fmt.Sprintf("cut-%d", i))
	}
	local := Answered(localRows()...)
	return []page{
		{"05-unmeasured-named", Snapshot{Local: Answered(
			claude("l-one", 50, 40),
			claude("l-two", 30, 100),
			cutRow("claude", "cut-new"),
			Row{Provider: "claude", ID: "cut-old", AuthMode: "oauth", AuthChecked: true, Error: "context deadline exceeded"},
			// Its login has ended, and what was read of its week before that does not count.
			Row{Provider: "claude", ID: "dead-one", AuthMode: "oauth", AuthChecked: true, Error: "invalid_grant", Windows: claude("dead-one", 40, 60).Windows},
			Row{Provider: "codex", ID: "key-row", AuthMode: "apikey"},
			Row{Provider: "kimi", ID: "kimi", SweepCut: true},
			cutRow("codex", "shared-codex"),
		), Boxes: home(boxRows()...)}, Numbers},
		{"box-last-good", Snapshot{Local: local, Boxes: []Box{BoxLastGood("home", secondsAgo(5), ioTimeout, boxRows()...)}}, Numbers},
		{"box-too-old", Snapshot{Local: local, Boxes: []Box{BoxLastGood("home", secondsAgo(6*3600), ioTimeout,
			claude("b-one", 95, 1), claude("b-two", 90, 2), codex("shared-codex", 10, 96))}}, Numbers},
		{"box-rebased", Snapshot{Local: local, Boxes: []Box{BoxCurrent("home", secondsAgo(600),
			claude("b-one", 60, 0.1), claude("b-two", 20, 3))}}, Numbers},
		{"box-without-a-reading", Snapshot{Local: local, Boxes: []Box{BoxBodiless("home", "dial tcp: connection refused")}}, Numbers},
		{"nothing-measured", Snapshot{Local: Answered(cut...), BoxesUnread: "HTTP 500"}, NothingMeasured},
		{"nothing-read", Snapshot{Local: Unread("timeout after 65s"), BoxesUnread: "timeout after 15s"}, NothingRead},
	}
}

func pageNamed(t *testing.T, golden string) page {
	t.Helper()
	for _, p := range pages() {
		if p.golden == golden {
			return p
		}
	}
	t.Fatalf("no page %q", golden)
	return page{}
}

func goldenText(t *testing.T, p page) string {
	t.Helper()
	text, err := os.ReadFile("testdata/ref/" + p.golden + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// pagesFrame is the frame every captured page was drawn at.
var pagesFrame = Page{Cols: 100, Lines: 40}

func render(t *testing.T, m Model, p Page) string {
	t.Helper()
	var page strings.Builder
	if err := Render(&page, m, p); err != nil {
		t.Fatal(err)
	}
	return page.String()
}

// requirePage fails with the first differing line and both whole pages.
func requirePage(t *testing.T, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	line := 0
	for line < min(len(g), len(w)) && g[line] == w[line] {
		line++
	}
	t.Fatalf("first difference at line %d\n--- want\n%s--- got\n%s", line+1, want, got)
}

var updatePages = flag.Bool("update-pages", false, "rewrite the recorded pages that are this code's own")

func TestRenderMatchesTheCapturedPages(t *testing.T) {
	for _, p := range pages() {
		t.Run(p.golden, func(t *testing.T) {
			m := Derive(p.snapshot, thursday0701)
			got := render(t, m, pagesFrame)
			if *updatePages && p.golden[0] > '9' {
				if err := os.WriteFile("testdata/ref/"+p.golden+".txt", []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			requirePage(t, got, goldenText(t, p))
			if m.Outcome() != p.outcome || m.Drawn() != (p.outcome == Numbers) {
				t.Fatalf("outcome %v, drawn %v; want %v", m.Outcome(), m.Drawn(), p.outcome)
			}
		})
	}
}

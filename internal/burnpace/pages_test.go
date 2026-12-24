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

// page is one drawn page of the reference script's fixture run, and the
// snapshot that draws it.
type page struct {
	// golden is the file under testdata/ref/, cut from the captured run.
	golden   string
	snapshot Snapshot
	outcome  Outcome
	// standings is the Standing of each source, in Model.Sources order.
	standings []Standing
	// dropped are lines of the golden this implementation does not print on
	// purpose. They are removed from the expected text before comparing, so the
	// golden stays as captured.
	dropped []string
}

// pages is every recorded page. The numbered ones are the reference script's
// own, captured before the daemon gave the boxes; the others are this code's,
// for what only the daemon knows of a box.
func pages() []page {
	allCut := make([]Row, 12)
	for i := range allCut {
		allCut[i] = cutRow("claude", fmt.Sprintf("cut-%d", i))
	}
	return []page{
		{
			golden:    "01-local-failed",
			snapshot:  Snapshot{Local: Unread("timeout after 65s"), Boxes: home(boxRows()...)},
			outcome:   Numbers,
			standings: []Standing{Missing, Counted},
		},
		{
			golden:    "02-cold-local",
			snapshot:  Snapshot{Local: Answered(localRows()...), Boxes: home(boxRows()...)},
			outcome:   Numbers,
			standings: []Standing{Counted, Counted},
		},
		{
			golden: "05-unmeasured-named",
			snapshot: Snapshot{
				Local: Answered(
					claude("l-one", 50, 40),
					claude("l-two", 30, 100),
					cutRow("claude", "cut-new"),
					Row{Provider: "claude", ID: "cut-old", AuthMode: "oauth", AuthChecked: true, Error: "context deadline exceeded"},
					// Its login has ended, and what was read of its week before that does not count.
					Row{Provider: "claude", ID: "dead-one", AuthMode: "oauth", AuthChecked: true, Error: "invalid_grant", Windows: claude("dead-one", 40, 60).Windows},
					Row{Provider: "codex", ID: "key-row", AuthMode: "apikey"},
					Row{Provider: "kimi", ID: "kimi", SweepCut: true},
					cutRow("codex", "shared-codex"),
				),
				Boxes: home(boxRows()...),
			},
			outcome:   Numbers,
			standings: []Standing{Counted, Counted},
		},
		{
			golden: "05b-no-weekly-window",
			snapshot: Snapshot{
				Local: Answered(append(localRows(), Row{
					Provider: "codex", ID: "codex-5h", AuthMode: "oauth", AuthChecked: true, AuthValid: true,
					Windows: []Window{{Name: "primary", UsedPercent: 5, LimitSeconds: 18000, ResetAfterSeconds: 900}},
				})...),
				Boxes: home(boxRows()...),
			},
			outcome:   Numbers,
			standings: []Standing{Counted, Counted},
		},
		{
			golden:    "05c-a-local-unmeasured",
			snapshot:  Snapshot{Local: Answered(allCut...), Boxes: home(boxRows()[:2]...)},
			outcome:   Numbers,
			standings: []Standing{AnsweredUnmeasured, Counted},
		},
		{
			golden: "11d-next-entry-read",
			snapshot: Snapshot{
				Local: Answered(localRows()...),
				Boxes: append(home(boxRows()...), BoxCurrent("work", time.Time{}, claude("w-one", 10, 50))),
			},
			outcome:   Numbers,
			standings: []Standing{Counted, Counted, Counted},
			dropped:   []string{"servers.json entry #2 unreadable (KeyError); not read"},
		},
		{
			golden:    "box-dated",
			snapshot:  Snapshot{Local: Answered(localRows()...), Boxes: []Box{BoxCurrent("home", secondsAgo(300), boxRows()...)}},
			outcome:   Numbers,
			standings: []Standing{Counted, Counted},
		},
		{
			golden:    "box-last-good",
			snapshot:  Snapshot{Local: Answered(localRows()...), Boxes: []Box{BoxLastGood("home", secondsAgo(5), ioTimeout, boxRows()...)}},
			outcome:   Numbers,
			standings: []Standing{Counted, Counted},
		},
		{
			golden: "box-too-old",
			snapshot: Snapshot{Local: Answered(localRows()...), Boxes: []Box{BoxLastGood("home", secondsAgo(6*3600), ioTimeout,
				claude("b-one", 95, 1), claude("b-two", 90, 2), codex("shared-codex", 10, 96))}},
			outcome:   Numbers,
			standings: []Standing{Counted, TooOld},
		},
		{
			golden: "box-rebased",
			snapshot: Snapshot{Local: Answered(localRows()...), Boxes: []Box{BoxCurrent("home", secondsAgo(600),
				claude("b-one", 60, 0.1), claude("b-two", 20, 3))}},
			outcome:   Numbers,
			standings: []Standing{Counted, Counted},
		},
		{
			golden:    "box-without-a-reading",
			snapshot:  Snapshot{Local: Answered(localRows()...), Boxes: []Box{BoxBodiless("home", "dial tcp: connection refused")}},
			outcome:   Numbers,
			standings: []Standing{Counted, NoReading},
		},
		{
			golden:    "nothing-measured",
			snapshot:  Snapshot{Local: Answered(allCut...), BoxesUnread: "HTTP 500"},
			outcome:   NothingMeasured,
			standings: []Standing{AnsweredUnmeasured},
		},
		{
			golden:    "nothing-read",
			snapshot:  Snapshot{Local: Unread("timeout after 65s"), BoxesUnread: "timeout after 15s"},
			outcome:   NothingRead,
			standings: []Standing{Missing},
		},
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

// goldenText is a captured page with its dropped lines removed.
func goldenText(t *testing.T, p page) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/ref/" + p.golden + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(raw), "\n")
	kept := lines[:0]
	for _, line := range lines {
		dropped := false
		for _, d := range p.dropped {
			dropped = dropped || strings.TrimSpace(line) == d
		}
		if !dropped {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "")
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

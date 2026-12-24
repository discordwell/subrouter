package burnpace

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	_ "time/tzdata"
)

// The SGR spans as the reference script writes them, so expected coloured
// text is spelled out here rather than taken from Render.
func bold(s string) string  { return "\x1b[1m" + s + "\x1b[0m" }
func dim(s string) string   { return "\x1b[2m" + s + "\x1b[0m" }
func blue(s string) string  { return "\x1b[38;5;39m" + s + "\x1b[0m" }
func amber(s string) string { return "\x1b[38;5;214m" + s + "\x1b[0m" }
func white(s string) string { return "\x1b[1;97m" + s + "\x1b[0m" }

func sp(n int) string { return strings.Repeat(" ", n) }

var sgrSpan = regexp.MustCompile("\x1b\\[[0-9;]*m")

func pageLines(t *testing.T, s Snapshot, p Page) []string {
	t.Helper()
	return strings.Split(render(t, Derive(s, thursday0701), p), "\n")
}

func lineWith(t *testing.T, lines []string, prefix string) (int, string) {
	t.Helper()
	for i, line := range lines {
		if strings.HasPrefix(line, prefix) {
			return i, line
		}
	}
	t.Fatalf("no line starts with %q in\n%s", prefix, strings.Join(lines, "\n"))
	return 0, ""
}

// chartRows are the lines between the chart's header and its axis.
func chartRows(t *testing.T, lines []string) []string {
	t.Helper()
	header, _ := lineWith(t, lines, "  ceiling · next 168h")
	axis, _ := lineWith(t, lines, "  1.0×└")
	return lines[header+1 : axis]
}

func requireLines(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("--- want\n%s\n--- got\n%s", strings.Join(want, "\n"), strings.Join(got, "\n"))
	}
}

func TestColourChangesNoText(t *testing.T) {
	for _, p := range pages() {
		coloured := render(t, Derive(p.snapshot, thursday0701), Page{Cols: 100, Lines: 40, Colour: true})
		if text := sgrSpan.ReplaceAllString(coloured, ""); text == coloured || text != goldenText(t, p) {
			t.Errorf("%s: the coloured page is not the plain one in colour", p.golden)
		}
	}
}

// barOf is the cells between a page's bar ends, for one claude account at
// 84 h into its week, drawn at 104 columns: 70 cells, the notch at cell 20,
// and exact = 40 × used.
func barOf(t *testing.T, usedPercent float64) string {
	t.Helper()
	lines := pageLines(t, Snapshot{Local: Answered(claude("a", usedPercent, 84))}, Page{Cols: 104, Colour: true})
	_, row := lineWith(t, lines, "  "+bold("claude  "))
	start, end := strings.Index(row, dim("▕")), strings.Index(row, dim("▏"))
	if start < 0 || end < start {
		t.Fatalf("no bar in %q", row)
	}
	return row[start+len(dim("▕")) : end]
}

func TestTheBarShowsThePace(t *testing.T) {
	for used, want := range map[float64]string{
		13:  strings.Repeat(blue("█"), 5) + blue("▎") + sp(14) + dim("╎") + sp(49),                // below pace
		75:  strings.Repeat(amber("█"), 20) + white("╎") + strings.Repeat(amber("█"), 9) + sp(40), // above it
		200: strings.Repeat(amber("█"), 20) + white("╎") + strings.Repeat(amber("█"), 49),         // off the scale
	} {
		if got := barOf(t, used); got != want {
			t.Errorf("%v%% used: bar\n got %q\nwant %q", used, got, want)
		}
	}
}

func TestAPoolWithoutSignalSaysSoAndHasNoChart(t *testing.T) {
	page := render(t, Derive(Snapshot{Local: Answered(claude("a", 3, 100), claude("b", 2, 100))}, thursday0701), pagesFrame)
	if !strings.Contains(page, "\n  claude      –    no signal · 5% across 2 accounts, under meter resolution\n") || strings.Contains(page, "ceiling") {
		t.Fatalf("the page is\n%s", page)
	}
}

// A lower terminal gets a lower chart, and one of unknown height the usual one.
func TestChartRowCounts(t *testing.T) {
	rows := func(lines int) int {
		return len(chartRows(t, pageLines(t, pageNamed(t, "box-last-good").snapshot, Page{Cols: 100, Lines: lines})))
	}
	if usual, low, unknown := rows(40), rows(24), rows(0); low >= usual || unknown != usual {
		t.Errorf("the chart has %d rows on 40 lines, %d on 24 and %d on an unknown terminal", usual, low, unknown)
	}
}

// The page fits a usual terminal of 80 columns, an unknown width draws as 92,
// and past 104 the page grows no more.
func TestNarrowAndClampedColumns(t *testing.T) {
	m := Derive(pageNamed(t, "box-last-good").snapshot, thursday0701)
	at := func(cols int) string { return render(t, m, Page{Cols: cols, Lines: 40}) }
	for _, line := range strings.Split(at(80), "\n") {
		if n := len([]rune(line)); n > 80 {
			t.Errorf("%d runes wide on 80 columns: %q", n, line)
		}
	}
	requirePage(t, at(0), at(92))
	requirePage(t, at(150), at(104))
	if at(80) == at(92) || at(92) == at(104) {
		t.Error("the width of the terminal changes nothing")
	}
}

func TestAnEmptyAnsweredPoolPrintsZeroAccounts(t *testing.T) {
	requireLines(t, pageLines(t, Snapshot{Local: Answered()}, pagesFrame), []string{
		"",
		"  subrouter · 7d burn pace · local" + sp(53) + "Thu 07:01",
		"  " + strings.Repeat("─", 96),
		"",
		"                   0×                 1×                                         3.5×",
		"                   0 accounts from local",
		"",
		"",
	})
}

func TestStaleAndConflictLines(t *testing.T) {
	var local, box []Row
	for _, id := range []string{"account-one", "account-two", "account-three", "account-four"} {
		cut := claude(id, 50, 40)
		cut.SweepCut = true
		local, box = append(local, cut), append(box, claude(id, 90, 40))
	}
	lines := pageLines(t, Snapshot{Local: Answered(local...), Boxes: home(box...)}, pagesFrame)
	i, _ := lineWith(t, lines, sp(19)+"4 accounts")
	requireLines(t, lines[i+1:i+3], []string{
		"  4 in the numbers on a last-good reading (sweep cut this read)",
		"  same account disagrees across scopes: account-one, account-two, account-three",
	})
}

// A read that failed to give an account is amber. A measured account whose
// plan has no weekly window is named too, and is not a warning.
func TestAPlanWithNoWeeklyWindowIsNotAWarning(t *testing.T) {
	fiveHour := Row{Provider: "codex", ID: "five-hour-only", AuthMode: "oauth", AuthChecked: true, AuthValid: true,
		Windows: []Window{{Name: "primary", LimitSeconds: 18000, ResetAfterSeconds: 900}}}
	dead := Row{Provider: "claude", ID: "dead", AuthMode: "oauth", AuthChecked: true, Error: "invalid_grant"}

	alone := leftOutNotes(Derive(Snapshot{Local: Answered(append(localRows(), fiveHour)...)}, thursday0701))
	if want := []Note{{Dim, "1 no weekly window — not in the numbers: five-hour-only"}}; !slices.Equal(alone, want) {
		t.Fatalf("notes = %v, want %v", alone, want)
	}
	both := leftOutNotes(Derive(Snapshot{Local: Answered(append(localRows(), fiveHour, dead, cutRow("claude", "cut"))...)}, thursday0701))
	want := []Note{
		{Amber, "1 unmeasured · 1 auth-invalid — not in the numbers: cut, dead"},
		{Dim, "1 no weekly window — not in the numbers: five-hour-only"},
	}
	if !slices.Equal(both, want) {
		t.Fatalf("notes = %v, want %v", both, want)
	}
}

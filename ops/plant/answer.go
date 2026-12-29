//go:build linux

package main

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// What the machine says of a test.
const (
	needed    = "needed"    // it alone sees a fault
	oneOf     = "one of"    // a fault is seen by few, and this is the cheapest of them
	needless  = "needless"  // whatever it sees, the net or a test that stays sees too
	undecided = "undecided" // faults are still to be played that could make it needed
	blind     = "blind"     // what it guards is hardly planted: a text, a page, a script
	notAsked  = "not asked" // it was red with nothing planted, or it plays nothing here
	costOfOne = 10.0        // lines that one second of a test is worth
)

type verdict struct {
	*test
	file      string
	lines     int
	mark      string
	met, sees int
	left      int     // faults that it meets and was not asked about
	risk      float64 // the chance that a fault that was not played yet would make it needed
	all       int     // faults that it meets, played or not
	alone     int
	word      string
	coveredBy string
	seen      map[string]bool
	aloneOf   []string
}

func (v *verdict) price() float64 { return float64(v.lines) + costOfOne*v.seconds }

type seenBy struct {
	f       *fault
	net     []string
	tests   []string
	r       round
	met     []string // the tests of packages that met it when it was played
	left    []string // and those that it would have met, but nobody asked them
	many    int      // how many tests of packages meet it
	stories int      // and how many stories and worlds
}

func (c *chances) learn(all []seenBy) {
	for _, s := range all {
		at := c.at(s.many, s.stories)
		if at.played++; len(s.net) == 0 && len(s.tests) == 1 {
			at.alone++
		}
	}
}

// weigh is the smallest set of tests that together with the net sees whatever anybody saw, and what is left of the others.
func weigh(tests map[string]*verdict, all []seenBy, most float64) {
	for _, v := range tests {
		v.met, v.left, v.sees, v.alone, v.word, v.coveredBy, v.seen, v.aloneOf = 0, 0, 0, 0, "", "", map[string]bool{}, nil
	}
	open := map[string][]string{} // fault -> the tests that see it, for one that the net doesn't
	net := map[string]string{}
	for _, s := range all {
		for _, name := range s.met {
			tests[name].met++
		}
		for _, name := range s.left {
			tests[name].left++
		}
		for _, t := range s.tests {
			if v := tests[t]; v != nil {
				v.sees++
				v.seen[s.f.name] = true
			}
		}
		switch {
		case len(s.net) > 0:
			net[s.f.name] = s.net[0]
		case len(s.tests) > 0:
			open[s.f.name] = s.tests
			if len(s.tests) == 1 && tests[s.tests[0]] != nil {
				v := tests[s.tests[0]]
				v.alone++
				v.aloneOf = append(v.aloneOf, s.f.name)
			}
		}
	}
	stays := map[string]bool{}
	covered := map[string]int{}
	keep := func(name, word string) {
		tests[name].word = word
		stays[name] = true
		for f := range tests[name].seen {
			covered[f]++
		}
	}
	names := slices.Sorted(maps.Keys(tests))
	for _, name := range names {
		if tests[name].alone > 0 {
			keep(name, needed)
		}
	}
	var rest []string
	for _, name := range names {
		if !stays[name] && tests[name].sees > 0 {
			rest = append(rest, name)
		}
	}
	more := func(name string) (n int) {
		for f := range tests[name].seen {
			if len(open[f]) > 0 && covered[f] == 0 {
				n++
			}
		}
		return n
	}
	bestFirst(tests, rest, more, func(name string) bool { keep(name, oneOf); return true })
	// The first that were taken may be needless next to those that came later.
	slices.SortStableFunc(names, func(a, b string) int { return cmp.Compare(tests[b].price(), tests[a].price()) })
	for _, name := range names {
		if v := tests[name]; v.word == oneOf {
			spare := true
			for f := range v.seen {
				spare = spare && (len(open[f]) == 0 || covered[f] > 1)
			}
			if spare {
				v.word = ""
				delete(stays, name)
				for f := range v.seen {
					covered[f]--
				}
			}
		}
	}
	for _, v := range tests {
		switch {
		case v.word != "":
		case !v.trusted():
			v.word = notAsked
		case v.all < 5:
			v.word = blind
		case v.risk > most || v.met < min(10, v.all):
			v.word = undecided
		default:
			v.word = needless
		}
		if v.word == needed || v.word == oneOf || v.word == notAsked || v.sees == 0 {
			continue
		}
		// Who sees what it sees: the net first, then the fewest of those that stay.
		by, left := map[string]int{}, map[string]bool{}
		for f := range v.seen {
			if story := net[f]; story != "" {
				by[story]++
			} else {
				left[f] = true
			}
		}
		for len(left) > 0 {
			best, most := "", 0
			for name := range stays {
				n := 0
				for f := range left {
					if tests[name].seen[f] {
						n++
					}
				}
				if n > most || n == most && n > 0 && name < best {
					best, most = name, n
				}
			}
			if best == "" {
				break
			}
			by[best] += most
			for f := range left {
				if tests[best].seen[f] {
					delete(left, f)
				}
			}
		}
		var who []string
		for _, name := range slices.SortedFunc(maps.Keys(by), func(a, b string) int { return cmp.Or(cmp.Compare(by[b], by[a]), cmp.Compare(a, b)) }) {
			who = append(who, fmt.Sprintf("%s (%d)", name, by[name]))
		}
		if len(who) > 6 {
			who = append(who[:6], fmt.Sprintf("and %d more", len(who)-6))
		}
		v.coveredBy = strings.Join(who, ", ")
	}
}

// bestFirst takes one test after the other, each time the one that brings the most for its price, until none brings
// anything. What a test brings only falls while others are taken, so most need not be counted again each time.
func bestFirst(tests map[string]*verdict, names []string, brings func(string) int, take func(string) bool) {
	type offer struct {
		name  string
		worth float64
	}
	worth := func(name string) float64 { return float64(brings(name)) / tests[name].price() }
	better := func(a, b offer) int { return cmp.Or(cmp.Compare(b.worth, a.worth), cmp.Compare(a.name, b.name)) }
	var offers []offer
	for _, name := range names {
		offers = append(offers, offer{name, worth(name)})
	}
	slices.SortFunc(offers, better)
	for len(offers) > 0 {
		now := offer{offers[0].name, worth(offers[0].name)}
		offers = offers[1:]
		if now.worth == 0 {
			continue
		}
		if len(offers) > 0 && better(now, offers[0]) > 0 {
			at, _ := slices.BinarySearchFunc(offers, now, better)
			offers = slices.Insert(offers, at, now)
			continue
		}
		if !take(now.name) {
			return
		}
	}
}

// curve is how much of what only tests see is still seen when fewer lines of them stay, the best value first.
func curve(tests map[string]*verdict, all []seenBy, folder string) (rows [][]any) {
	left, lines, kept, seen, total := map[string]*verdict{}, 0, 0, map[string]bool{}, 0
	only := map[string]bool{}
	for name, v := range tests {
		if v.folder == folder && v.trusted() {
			left[name] = v
		}
	}
	for _, s := range all {
		if len(s.net) == 0 && slices.ContainsFunc(s.tests, func(t string) bool { return left[t] != nil }) {
			only[s.f.name] = true
			total++
		}
	}
	shares := []float64{0.5, 0.7, 0.8, 0.9, 0.95, 0.98, 1}
	more := func(name string) (n int) {
		for f := range tests[name].seen {
			if only[f] && !seen[f] {
				n++
			}
		}
		return n
	}
	bestFirst(tests, slices.Sorted(maps.Keys(left)), more, func(name string) bool {
		for f := range tests[name].seen {
			if only[f] {
				seen[f] = true
			}
		}
		kept, lines = kept+1, lines+tests[name].lines
		for len(shares) > 0 && float64(len(seen)) >= shares[0]*float64(total) {
			rows = append(rows, []any{folder, fmt.Sprintf("%.0f%%", 100*shares[0]), kept, lines})
			shares = shares[1:]
		}
		return len(shares) > 0
	})
	return rows
}

// distrust takes the word from each test that was red when a shift was on, which is no fault.
func (l *lab) distrust(played []round) (shifts int, wobbly map[string]int) {
	wobbly = map[string]int{}
	for _, r := range played {
		if !strings.HasSuffix(r.Fault, ":"+shift) {
			continue
		}
		shifts++
		for _, s := range slices.Concat(r.Red, r.Unsure) {
			if t := l.named[s.Test]; t != nil {
				wobbly[s.Test]++
				t.reds, t.how = t.reds+1, s.How+" with nothing planted but "+r.Fault
			}
		}
	}
	return shifts, wobbly
}

// answer reads what all parts wrote, and writes the tables.
func (l *lab) answer(most float64, without string) error {
	said, err := rows[control](l.in("controls-*.jsonl"))
	if err != nil {
		return err
	}
	l.forget()
	l.learn(said)
	played, err := rows[round](l.in("rounds-*.jsonl"))
	if err != nil {
		return err
	}
	by := map[string]*fault{}
	for _, f := range l.faults {
		by[f.name] = f
	}
	shifts, wobbly := l.distrust(played)
	var all []seenBy
	var theirs []string // the packages of which faults were played
	rounds := map[string]round{}
	for _, r := range played {
		f := by[r.Fault]
		if f == nil || f.kind == shift || rounds[r.Fault].Fault != "" {
			continue
		}
		rounds[r.Fault] = r
		if !slices.Contains(theirs, f.belongsTo) {
			theirs = append(theirs, f.belongsTo)
		}
		s := seenBy{f: f, r: r}
		for _, red := range r.Red {
			switch t := l.named[red.Test]; {
			case t == nil || !t.trusted():
			case t.ofTheNet():
				s.net = append(s.net, red.Test)
			default:
				s.tests = append(s.tests, red.Test)
			}
		}
		all = append(all, s)
	}
	slices.SortFunc(all, func(a, b seenBy) int {
		return cmp.Compare(chance("trust "+a.f.name), chance("trust "+b.f.name))
	})
	if without != "" {
		return l.lost(without, all)
	}
	tests, spare, err := l.read()
	if err != nil {
		return err
	}
	met, stories, passed := make([]int, len(l.faults)), make([]int, len(l.faults)), make([]int, len(l.faults))
	for _, t := range l.tests {
		for _, f := range l.faults {
			if t.trusted() && t.meets(f) {
				met[f.n]++
				if t.ofTheNet() {
					stories[f.n]++
				}
			}
			if t.passes(f) {
				passed[f.n]++
			}
		}
	}
	places, byNobody, byAStory, byTests, byFew := 0, 0, 0, 0, 0
	for _, f := range l.faults {
		if f.kind == shift || f.doesNotBuild {
			continue
		}
		places++
		switch {
		case met[f.n] == 0:
			byNobody++
		case stories[f.n] > 0:
			byAStory++
		default:
			if byTests++; met[f.n] <= 3 {
				byFew++
			}
		}
	}
	say("of %d faults a story meets %d, only tests meet %d (%d of them three tests or fewer), and nobody meets %d", places, byAStory, byTests, byFew, byNobody)
	// What a package does as it starts is met by each of its tests, and says nothing of any.
	starts, count := map[string][]int{}, map[string]int{}
	for _, v := range tests {
		if starts[v.folder] == nil {
			starts[v.folder] = make([]int, len(l.faults))
		}
		count[v.folder]++
		for n := range min(len(v.notes), len(l.faults)) {
			starts[v.folder][n] += int(v.notes[n] >> 1)
		}
	}
	itself := func(v *verdict, f *fault) bool {
		return v.meets(f) && (count[v.folder] < 10 || starts[v.folder][f.n] < count[v.folder]*9/10)
	}
	for _, v := range tests {
		for _, f := range l.faults {
			if f.kind != shift && !f.doesNotBuild && itself(v, f) {
				v.all++
			}
		}
	}
	known := &chances{}
	for i := range all {
		s := &all[i]
		s.many = met[s.f.n] - stories[s.f.n]
		s.stories = stories[s.f.n]
		for name, v := range tests {
			switch {
			case !itself(v, s.f):
			case slices.Contains(s.r.Left, name):
				s.left = append(s.left, name)
			default:
				s.met = append(s.met, name)
			}
		}
	}
	if err := l.trust(tests, all); err != nil {
		return err
	}
	known.learn(all)
	for name, v := range tests {
		may := 0.0
		for _, f := range l.faults {
			many := met[f.n] - stories[f.n]
			if f.kind == shift || f.doesNotBuild || many == 0 || !v.trusted() || !v.meets(f) {
				continue
			}
			if r := rounds[f.name]; r.Fault == "" || slices.Contains(r.Left, name) {
				may += known.each(many, stories[f.n])
			}
		}
		v.risk = 1 - math.Exp(-may)
	}
	weigh(tests, all, most)

	table := func(name, head string, rows [][]any) error {
		var out strings.Builder
		out.WriteString(strings.ReplaceAll(head, ", ", "\t") + "\n")
		for _, r := range rows {
			for i, cell := range r {
				if i > 0 {
					out.WriteByte('\t')
				}
				text := fmt.Sprint(cell)
				if f, ok := cell.(float64); ok {
					text = fmt.Sprintf("%.2f", f)
				}
				out.WriteString(strings.Join(strings.Fields(text), " "))
			}
			out.WriteByte('\n')
		}
		return os.WriteFile(l.in(name), []byte(out.String()), 0o644)
	}

	// faults.tsv, seen.tsv and functions.tsv
	type fn struct{ net, small, nobody, unmet, unpassed, open int }
	in := map[string]*fn{}
	kinds := map[string]*fn{}
	var faultRows, seenRows [][]any
	sees := map[string]seenBy{}
	for _, s := range all {
		sees[s.f.name] = s
	}
	for _, f := range l.faults {
		if f.kind == shift || f.doesNotBuild || !slices.Contains(theirs, f.belongsTo) {
			continue
		}
		key := f.file + "\t" + f.fn
		if in[key] == nil {
			in[key] = &fn{}
		}
		if kinds[f.kind] == nil {
			kinds[f.kind] = &fn{}
		}
		s, was := sees[f.name]
		state, count := "not played", func(of *fn) *int { return &of.open }
		switch {
		case !was && passed[f.n] == 0:
			state, count = "nobody comes by", func(of *fn) *int { return &of.unpassed }
		case !was && met[f.n] == 0:
			state, count = "changes nothing for anybody", func(of *fn) *int { return &of.unmet }
		case !was:
		case len(s.net) > 0:
			state, count = "seen by the net", func(of *fn) *int { return &of.net }
		case len(s.tests) > 0:
			state, count = "seen by tests alone", func(of *fn) *int { return &of.small }
		case s.r.Net == 0 && len(s.r.NetLeft) > 0:
			state, count = "seen by no test, and the net was not asked", func(of *fn) *int { return &of.open }
		default:
			state, count = "seen by nobody", func(of *fn) *int { return &of.nobody }
		}
		*count(in[key])++
		*count(kinds[f.kind])++
		faultRows = append(faultRows, []any{f.name, f.fn, f.kind, f.was, state, strings.Join(s.net, " "), len(s.tests), met[f.n], s.r.Tests, s.r.Waived, len(s.r.Left), s.r.Net, len(s.r.NetLeft), s.r.Seconds})
		for _, red := range s.r.Red {
			if slices.Contains(s.net, red.Test) || slices.Contains(s.tests, red.Test) {
				seenRows = append(seenRows, []any{f.name, red.Test, red.How, strings.Join(red.Cases, " ")})
			}
		}
	}
	if err := table("faults.tsv", "fault, function, kind, line of the program, state, seen by the net, tests that see it, who meets it, tests that played it, tests spared, tests left, stories that played it, stories left, seconds", faultRows); err != nil {
		return err
	}
	if err := table("seen.tsv", "fault, test, how, cases", seenRows); err != nil {
		return err
	}
	var fnRows [][]any
	for _, key := range slices.SortedFunc(maps.Keys(in), func(a, b string) int {
		return cmp.Or(cmp.Compare(in[b].nobody, in[a].nobody), cmp.Compare(in[b].small, in[a].small), cmp.Compare(in[b].unpassed, in[a].unpassed), cmp.Compare(a, b))
	}) {
		file, name, _ := strings.Cut(key, "\t")
		n := in[key]
		fnRows = append(fnRows, []any{file, name, n.nobody, n.small, n.net, n.unpassed, n.unmet, n.open})
	}
	if err := table("functions.tsv", "file, function, seen by nobody, seen by tests alone, seen by the net, nobody comes by, changes nothing for anybody, not played", fnRows); err != nil {
		return err
	}

	// tests.tsv and files.tsv
	type inFile struct{ tests, lines, needless, needlessLines, marked, freed int }
	files := map[string]*inFile{}
	words, lines := map[string]int{}, map[string]int{}
	var testRows [][]any
	for _, name := range slices.Sorted(maps.Keys(tests)) {
		v := tests[name]
		if !slices.Contains(theirs, v.folder) {
			continue // the faults of its own package were not played, so there is nothing to say of it
		}
		if files[v.file] == nil {
			files[v.file] = &inFile{}
		}
		n := files[v.file]
		n.tests, n.lines = n.tests+1, n.lines+v.lines
		if v.word == needless {
			n.needless, n.needlessLines = n.needless+1, n.needlessLines+v.lines
			if v.mark != "" {
				n.marked += v.lines
			}
		}
		words[v.folder+"\t"+v.word]++
		lines[v.folder+"\t"+v.word] += v.lines
		testRows = append(testRows, []any{name, v.file, v.lines, v.seconds, v.sees, v.alone, v.coveredBy, v.mark, v.word, v.met, v.all, v.left, v.risk, strings.Join(v.aloneOf[:min(3, len(v.aloneOf))], " "), v.how})
	}
	if err := table("tests.tsv", "test, file, lines, seconds, faults seen, seen alone, covered by, marked, verdict, faults met, of so many, faults it was not asked about, risk, what it alone sees, trouble", testRows); err != nil {
		return err
	}
	for file, n := range spare(func(name string) bool {
		return tests[name] != nil && tests[name].word == needless && slices.Contains(theirs, tests[name].folder)
	}) {
		if files[file] == nil {
			files[file] = &inFile{}
		}
		files[file].freed = n
	}
	var fileRows [][]any
	for _, file := range slices.SortedFunc(maps.Keys(files), func(a, b string) int {
		return cmp.Or(cmp.Compare(files[b].needlessLines+files[b].freed, files[a].needlessLines+files[a].freed), cmp.Compare(a, b))
	}) {
		n := files[file]
		fileRows = append(fileRows, []any{file, n.tests, n.lines, n.needless, n.needlessLines, n.marked, n.freed})
	}
	if err := table("files.tsv", "file, tests, their lines, needless, their lines, of them marked, lines of helpers that nobody else uses", fileRows); err != nil {
		return err
	}

	var curves [][]any
	for _, folder := range slices.Sorted(slices.Values(theirs)) {
		curves = append(curves, curve(tests, all, folder)...)
	}
	if err := table("curve.tsv", "package, of the faults that only tests see, are seen by so many tests, with so many lines", curves); err != nil {
		return err
	}

	say("%d faults were played, and %d shifts, which %d tests took for one", len(all), shifts, len(wobbly))
	for _, kind := range slices.Sorted(maps.Keys(kinds)) {
		n := kinds[kind]
		say("  %-11s %5d seen by the net, %5d by tests alone, %5d by nobody; of the rest nobody comes by %d", kind, n.net, n.small, n.nobody, n.unpassed)
	}
	for _, key := range slices.Sorted(maps.Keys(words)) {
		folder, word, _ := strings.Cut(key, "\t")
		say("  %-24s %-10s %5d tests, %6d lines", folder, word, words[key], lines[key])
	}
	return nil
}

// lost says what nobody would see any more without the tests that a file names, one on a line.
func (l *lab) lost(file string, all []seenBy) error {
	text, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	goes := map[string]bool{}
	for _, name := range strings.Fields(string(text)) {
		if l.named[name] == nil {
			return fmt.Errorf("%s: there is no test %s, such as internal/relay.TestX", file, name)
		}
		goes[name] = true
	}
	lost := 0
	for _, s := range all {
		if len(s.net) == 0 && len(s.tests) > 0 && !slices.ContainsFunc(s.tests, func(t string) bool { return !goes[t] }) {
			lost++
			fmt.Printf("%s\t%s\t%s\t%s\n", s.f.name, s.f.fn, s.f.was, strings.Join(s.tests, " "))
		}
	}
	say("without these %d tests nobody sees %d of %d faults any more", len(goes), lost, len(all))
	return nil
}

// trust holds the risk against what came of it: from a part of the rounds, taken by chance, it says which tests are
// needless and how likely one of the other rounds shows that they are not, and then looks at those.
func (l *lab) trust(tests map[string]*verdict, all []seenBy) error {
	var out strings.Builder
	out.WriteString("rounds known\trisk that was foretold\ttests called needless\tforetold to be needed after all\tneeded after all\n")
	steps := []float64{0, 0.02, 0.05, 0.1, 0.2, 0.4, 0.7, 1.01}
	for _, part := range []int{8, 4, 2} {
		first, rest := all[:len(all)/part], all[len(all)/part:]
		known := &chances{}
		known.learn(first)
		weigh(tests, first, 2)
		may, alone := map[string]float64{}, map[string]bool{}
		for _, s := range rest {
			for _, name := range s.met {
				may[name] += known.each(s.many, s.stories)
			}
			if len(s.net) == 0 && len(s.tests) == 1 {
				alone[s.tests[0]] = true
			}
		}
		for i, from := range steps[:len(steps)-1] {
			called, foretold, came := 0, 0.0, 0
			for name, v := range tests {
				risk := 1 - math.Exp(-may[name])
				if !v.trusted() || v.alone > 0 || v.word == oneOf || may[name] == 0 || risk < from || risk >= steps[i+1] {
					continue
				}
				called++
				foretold += risk
				if alone[name] {
					came++
				}
			}
			if called > 0 {
				fmt.Fprintf(&out, "%d\t%.0f%% to %.0f%%\t%d\t%.1f\t%d\n", len(first), 100*from, 100*min(1, steps[i+1]), called, foretold, came)
			}
		}
	}
	return os.WriteFile(l.in("trust.tsv"), []byte(out.String()), 0o644)
}

var (
	aDate  = regexp.MustCompile(`\b20\d\d-\d\d-\d\d\b`)
	aBug   = regexp.MustCompile(`(?i)\bthe owner\b|\breported\b|\bincidents?\b|\bbugs?\b|\bregression\b|PATCHES|§`)
	aFixed = regexp.MustCompile(`(?i)\b(bugs?|fix|fixes|fixed|no longer|wrongly|lost|broke|broken|crash|crashed|hung|leaked|reported)\b`)
	aTest  = regexp.MustCompile(`^\+func (Test\w+)\(`)
)

func short(text string) string { return strings.ToValidUTF8(text[:min(len(text), 160)], "") }

// read finds each test in the source, and what only a person can weigh: the bug or the promise that it is there for.
// spare counts, for each file, the lines of helpers that only tests use of which go is true.
func (l *lab) read() (map[string]*verdict, func(goes func(string) bool) map[string]int, error) {
	promises, err := os.ReadFile(filepath.Join(l.root, "docs/design/promises.md"))
	if err != nil {
		return nil, nil, err
	}
	promised := map[string]bool{}
	for _, name := range regexp.MustCompile(`\bTest\w+`).FindAllString(string(promises), -1) {
		promised[name] = true
	}
	log, err := git(l.root, "log", "--reverse", "--no-renames", "-U0", "--format=commit %h %s", "-p", "--", "*_test.go")
	if err != nil {
		return nil, nil, err
	}
	came, commit := map[string]string{}, ""
	for line := range strings.Lines(log) {
		if c, ok := strings.CutPrefix(line, "commit "); ok {
			commit = strings.TrimSpace(c)
		} else if m := aTest.FindStringSubmatch(line); m != nil && came[m[1]] == "" {
			came[m[1]] = commit
		}
	}
	tests := map[string]*verdict{}
	type decl struct {
		file, name string
		lines      int
		uses       map[string]bool
		root       bool // the test program itself calls it
		test       string
	}
	packages := map[string][]decl{}
	for _, t := range l.tests {
		if !t.ofTheNet() {
			tests[t.name] = &verdict{test: t}
			packages[t.folder] = nil
		}
	}
	for folder := range packages {
		names, _ := filepath.Glob(filepath.Join(l.root, folder, "*_test.go"))
		for _, name := range names {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, name, nil, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				return nil, nil, err
			}
			file, _ := filepath.Rel(l.root, name)
			long := func(from, to token.Pos) int { return fset.Position(to).Line - fset.Position(from).Line + 1 }
			uses := func(n ast.Node) map[string]bool {
				all := map[string]bool{}
				ast.Inspect(n, func(n ast.Node) bool {
					if i, ok := n.(*ast.Ident); ok {
						all[i.Name] = true
					}
					return true
				})
				return all
			}
			for _, d := range f.Decls {
				switch d := d.(type) {
				case *ast.FuncDecl:
					from := d.Pos()
					if d.Doc != nil {
						from = d.Doc.Pos()
					}
					it := decl{file: file, name: d.Name.Name, lines: long(from, d.End()), uses: uses(d)}
					v := tests[folder+"."+d.Name.Name]
					switch {
					case d.Recv != nil:
						t := d.Recv.List[0].Type
						if s, ok := t.(*ast.StarExpr); ok {
							t = s.X
						}
						if i, ok := t.(*ast.Ident); ok {
							it.name = i.Name // it goes with its type
						}
					case v != nil:
						it.test = v.name
						v.file, v.lines = file, it.lines
						words := d.Doc.Text()
						for _, c := range f.Comments {
							if c.Pos() > d.Pos() && c.End() < d.End() {
								words += c.Text()
							}
						}
						var marks []string
						if promised[d.Name.Name] {
							marks = append(marks, "promise")
						}
						for sentence := range strings.SplitSeq(strings.Join(strings.Fields(words), " "), ". ") {
							if aDate.MatchString(sentence) || aBug.MatchString(sentence) {
								marks = append(marks, "comment: "+short(sentence))
								break
							}
						}
						if aFixed.MatchString(came[d.Name.Name]) {
							marks = append(marks, "commit: "+short(came[d.Name.Name]))
						}
						v.mark = strings.Join(marks, "; ")
					default:
						it.root = d.Name.Name == "init" || d.Name.Name == "TestMain" || strings.HasPrefix(d.Name.Name, "Benchmark") || strings.HasPrefix(d.Name.Name, "Fuzz") || strings.HasPrefix(d.Name.Name, "Example") || strings.HasPrefix(d.Name.Name, "Test")
					}
					packages[folder] = append(packages[folder], it)
				case *ast.GenDecl:
					if d.Tok == token.IMPORT {
						continue
					}
					for _, s := range d.Specs {
						from, to := s.Pos(), s.End()
						if len(d.Specs) == 1 {
							from, to = d.Pos(), d.End()
							if d.Doc != nil {
								from = d.Doc.Pos()
							}
						}
						switch s := s.(type) {
						case *ast.TypeSpec:
							packages[folder] = append(packages[folder], decl{file: file, name: s.Name.Name, lines: long(from, to), uses: uses(s)})
						case *ast.ValueSpec:
							for i, name := range s.Names {
								it := decl{file: file, name: name.Name, uses: uses(s), root: name.Name == "_"}
								if i == 0 {
									it.lines = long(from, to)
								}
								packages[folder] = append(packages[folder], it)
							}
						}
					}
				}
			}
		}
	}
	spare := func(goes func(string) bool) map[string]int {
		freed := map[string]int{}
		for _, all := range packages {
			reach := func(without bool) map[string]bool {
				names := map[string]bool{}
				var queue []decl
				for _, d := range all {
					if d.root || d.test != "" && !(without && goes(d.test)) {
						queue = append(queue, d)
					}
				}
				for ; len(queue) > 0; queue = queue[1:] {
					for name := range queue[0].uses {
						if names[name] {
							continue
						}
						names[name] = true
						for _, d := range all {
							if d.name == name && d.test == "" {
								queue = append(queue, d)
							}
						}
					}
				}
				return names
			}
			before, after := reach(false), reach(true)
			for _, d := range all {
				if d.test == "" && !d.root && before[d.name] && !after[d.name] {
					freed[d.file] += d.lines
				}
			}
		}
		return freed
	}
	return tests, spare, nil
}

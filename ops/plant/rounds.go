//go:build linux

package main

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A control is one run of one test with nothing planted, or with a shift.
type control struct {
	Test    string
	How     string
	First   string `json:",omitempty"`
	Seconds float64
	Notes   []byte `json:",omitempty"` // packed
	Shift   string `json:",omitempty"` // which one was on
	Played  bool
}

// A round is one fault and who saw it.
type round struct {
	Fault   string
	Red     []sight  `json:",omitempty"`
	Unsure  []sight  `json:",omitempty"` // red once, and not when it was asked again
	Tests   int      // of packages, that played it
	Waived  int      // of packages, that meet it and did not play it, since the net sees it
	Left    []string `json:",omitempty"` // of packages, that meet it and were not asked, for lack of time or since it breaks too much
	Net     int      // stories and worlds that played it
	NetLeft []string `json:",omitempty"` // that meet it and did not, for lack of time
	Seconds float64
	Broke   string `json:",omitempty"`
	Keen    bool   `json:",omitempty"` // it was played early because it decides much
}

// journal is a file of lines, each written whole, so that a stopped run goes on behind the last.
type journal struct {
	mu   sync.Mutex
	file *os.File
}

func open(name string) (*journal, error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	// The last line may be half a one.
	text, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	return &journal{file: f}, f.Truncate(int64(bytes.LastIndexByte(text, '\n') + 1))
}

func (j *journal) write(row any) error {
	text, err := json.Marshal(row)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err = j.file.Write(append(text, '\n'))
	return err
}

// rows reads the journals of all parts that lie in the folder.
func rows[T any](pattern string) (all []T, err error) {
	files, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		for r := bufio.NewReaderSize(f, 1<<20); ; {
			text, err := r.ReadBytes('\n')
			if err != nil {
				break // half a line is none
			}
			var row T
			if err := json.Unmarshal(text, &row); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			all = append(all, row)
		}
	}
	return all, nil
}

func pack(b []byte) []byte {
	var out bytes.Buffer
	w, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	w.Write(b)
	w.Close()
	return out.Bytes()
}

func unpack(b []byte) []byte {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	out, _ := io.ReadAll(r)
	return out
}

// each does the work side by side, and stops at the first error or when the time is over.
func each[T any](workers int, until time.Time, work []T, do func(T) error) error {
	var next atomic.Int64
	var all sync.WaitGroup
	var first atomic.Pointer[error]
	for range workers {
		all.Go(func() {
			for first.Load() == nil && (until.IsZero() || time.Now().Before(until)) {
				i := int(next.Add(1)) - 1
				if i >= len(work) {
					return
				}
				if err := do(work[i]); err != nil {
					first.CompareAndSwap(nil, &err)
				}
			}
		})
	}
	all.Wait()
	if err := first.Load(); err != nil {
		return *err
	}
	return nil
}

// learn takes in what the controls said.
func (l *lab) learn(all []control) {
	for _, c := range all {
		t := l.named[c.Test]
		if t == nil {
			continue
		}
		if c.How != "green" && c.How != "skipped" {
			t.reds++
			if t.how == "" {
				t.how = strings.TrimSpace(c.How + " " + c.Shift + " " + c.First)
			}
		}
		if c.Shift != "" {
			continue
		}
		t.runs++
		if !c.Played {
			t.idle = true
		}
		if t.seconds == 0 || c.Seconds < t.seconds {
			t.seconds = c.Seconds
		}
		if notes := unpack(c.Notes); t.notes == nil {
			t.notes = notes
		} else {
			for i := range min(len(notes), len(t.notes)) {
				t.notes[i] |= notes[i]
			}
		}
	}
}

// controls runs each test by itself twice with nothing planted: how long it takes, what it comes by, and whether it
// wobbles. The net, which always plays the same, plays once so, and then with a few shifts, which must not matter to it.
func (l *lab) controls(part string) error {
	file := l.in("controls-*.jsonl") // those of another machine will do
	j, err := open(l.in("controls-" + part + ".jsonl"))
	if err != nil {
		return err
	}
	had, err := rows[control](file)
	if err != nil {
		return err
	}
	l.learn(had)
	done := map[string]int{}
	for _, c := range had {
		done[c.Test+c.Shift]++
	}
	run := func(t *test, shifted *fault) error {
		c := control{Test: t.name}
		n, notes := nothing, (*os.File)(nil)
		if shifted != nil {
			n, c.Shift = shifted.n, shifted.name
		} else {
			if notes, err = os.CreateTemp(l.out, "notes-"); err != nil {
				return err
			}
			defer os.Remove(notes.Name())
			defer notes.Close()
		}
		r, err := l.runOne(t, n, notes)
		if err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		if notes != nil {
			raw, err := os.ReadFile(notes.Name())
			if err != nil {
				return err
			}
			c.Notes = pack(raw)
		}
		c.How, c.First, c.Seconds, c.Played = r.how, r.first, r.seconds, r.how != "skipped" && (!t.ofTheNet() || r.played > 0)
		if r.how == "green" {
			c.First = ""
		}
		return j.write(c)
	}
	var work []*test
	for _, t := range l.tests {
		for n := done[t.name]; n < 2 && (n == 0 || !t.ofTheNet()); n++ {
			work = append(work, t)
		}
	}
	// Two worlds at most play at a time, so they are dealt out between the others, the first at once.
	var worlds []*test
	work = slices.DeleteFunc(work, func(t *test) bool {
		if strings.HasPrefix(t.name, "world/") {
			worlds = append(worlds, t)
			return true
		}
		return false
	})
	for i, w := range worlds {
		work = slices.Insert(work, min(i*max(1, len(work)/(len(worlds)+4)), len(work)), w)
	}
	if err := each(l.workers, time.Time{}, work, func(t *test) error { return run(t, nil) }); err != nil {
		return err
	}
	if had, err = rows[control](file); err != nil {
		return err
	}
	l.forget()
	l.learn(had)
	type pair struct {
		t *test
		f *fault
	}
	var shifts []pair
	for _, f := range l.shifts() {
		for _, t := range l.tests {
			if t.ofTheNet() && !t.idle && t.seconds < 12 && t.meets(f) && done[t.name+f.name] == 0 {
				shifts = append(shifts, pair{t, f})
			}
		}
	}
	if err := each(l.workers, time.Time{}, shifts, func(p pair) error { return run(p.t, p.f) }); err != nil {
		return err
	}
	if had, err = rows[control](file); err != nil {
		return err
	}
	l.forget()
	l.learn(had)
	return nil
}

func (l *lab) forget() {
	for _, t := range l.tests {
		t.runs, t.reds, t.how, t.notes, t.seconds, t.idle = 0, 0, "", nil, 0, false
	}
}

// shifts are three that most of the net comes by.
func (l *lab) shifts() (few []*fault) {
	count := map[*fault]int{}
	for _, f := range l.faults {
		if f.kind != shift || f.doesNotBuild {
			continue
		}
		for _, t := range l.tests {
			if t.ofTheNet() && t.meets(f) {
				count[f]++
			}
		}
		if count[f] > 0 {
			few = append(few, f)
		}
	}
	slices.SortStableFunc(few, func(a, b *fault) int { return cmp.Compare(count[b], count[a]) })
	if len(few) > 9 {
		few = []*fault{few[0], few[4], few[8]}
	}
	return few[:min(3, len(few))]
}

// trusted is whether a test may be asked at all: it plays, and it has never been red without a fault.
func (t *test) trusted() bool { return t.reds == 0 && !t.idle && t.runs > 0 }

const (
	dear   = 15.0 // seconds of the package's own tests for one fault, above which the net goes first, and of all others
	enough = 5    // small tests that see a fault: with more, no one of them decides
)

// plant plays the faults of this part until the time is over or the number is reached. Two rows of them take turns. The
// even one has a fault of each function before it has a second one of any, and gets a quarter of the time. The keen one
// begins with those that are likeliest to decide about a test for the least time (keen).
func (l *lab) plant(part string, k, of int, until time.Time, number int, netSeconds float64) error {
	j, err := open(l.in("rounds-" + part + ".jsonl"))
	if err != nil {
		return err
	}
	had, err := rows[round](l.in("rounds-*.jsonl"))
	if err != nil {
		return err
	}
	s := &seers{l: l, saw: map[string]map[string]int{}}
	done, row := map[string]bool{}, newKeen(l, netSeconds)
	for _, r := range had {
		done[r.Fault] = true
		s.learn(r)
		row.learn(r)
	}
	var even, shifts []*fault
	for _, f := range l.faults {
		meets := row.by[f.name]
		if meets == nil || !slices.Contains(l.play, f.belongsTo) || done[f.name] || int(chance("part "+f.name)*float64(of)) != k-1 {
			continue
		}
		if f.kind == shift {
			shifts = append(shifts, f)
			continue
		}
		even = append(even, f)
		if len(meets.tests) > 0 {
			row.open = append(row.open, meets)
		}
	}
	slices.SortFunc(even, func(a, b *fault) int { return cmp.Or(cmp.Compare(a.order, b.order), cmp.Compare(a.name, b.name)) })
	slices.SortFunc(shifts, func(a, b *fault) int { return cmp.Compare(chance(a.name), chance(b.name)) })
	say("%d faults to play here that somebody meets. %s", len(even), row.sort())
	var mu sync.Mutex
	spent, given, last := [2]float64{}, 0, time.Now()
	next := func() (f *fault, keen bool) {
		mu.Lock()
		defer mu.Unlock()
		if number > 0 && given >= number {
			return nil, false
		}
		given++
		if given%100 == 0 && len(shifts) > 0 { // a control that goes along: whoever sees it sees what is not there
			f, shifts = shifts[0], shifts[1:]
			return f, false
		}
		if time.Since(last) > time.Minute {
			last = time.Now()
			say("%d played. %s", given, row.sort())
		}
		for _, keen := range []bool{spent[1] < 3*spent[0], spent[1] >= 3*spent[0]} {
			for {
				if keen {
					f = row.next()
				} else if f = nil; len(even) > 0 {
					f, even = even[0], even[1:]
				}
				if f == nil {
					break
				}
				if !done[f.name] {
					done[f.name] = true
					return f, keen
				}
			}
		}
		return nil, false
	}
	return each(l.workers, until, make([]bool, len(even)+len(shifts)), func(bool) error {
		f, keen := next()
		if f == nil {
			return nil
		}
		r, err := l.round(f, s, netSeconds, keen)
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		r.Keen = keen
		s.learn(r)
		mu.Lock()
		row.learn(r)
		if keen {
			spent[1] += r.Seconds
		} else {
			spent[0] += r.Seconds
		}
		mu.Unlock()
		return j.write(r)
	})
}

// keen is the row of faults that are likeliest to decide about a test. A test is decided once it has seen a fault alone,
// or once hardly any fault is left that it could see alone.
type keen struct {
	l     *lab
	by    map[string]*meeting
	open  []*meeting // not played yet, the keenest first
	alone map[string]bool
	known chances
}

// A meeting is a fault with those that meet it.
type meeting struct {
	f       *fault
	tests   []*test // of packages
	stories int
	price   float64 // seconds that it will take, roughly
	worth   float64
}

func newKeen(l *lab, netSeconds float64) *keen {
	k := &keen{l: l, by: map[string]*meeting{}, alone: map[string]bool{}}
	for _, f := range l.faults {
		m := &meeting{f: f, price: 0.3}
		near, far := 0.0, 0.0
		for _, t := range l.tests {
			switch {
			case f.doesNotBuild || !t.trusted() || !t.meets(f):
			case t.ofTheNet():
				m.stories++
			default:
				if m.tests = append(m.tests, t); t.folder == f.belongsTo {
					near += t.seconds
				} else {
					far += t.seconds
				}
			}
		}
		if m.price += near + min(far, dear); m.stories > 0 {
			m.price += netSeconds / 4
		}
		if len(m.tests)+m.stories > 0 {
			k.by[f.name] = m
		}
	}
	return k
}

func (k *keen) learn(r round) {
	m := k.by[r.Fault]
	if m == nil || m.f.kind == shift {
		return
	}
	saw, net := "", false
	n := 0
	for _, red := range r.Red {
		if t := k.l.named[red.Test]; t != nil && t.ofTheNet() {
			net = true
		} else if t != nil {
			saw = red.Test
			n++
		}
	}
	at := k.known.at(len(m.tests), m.stories)
	if at.played++; n == 1 && !net {
		at.alone++
		k.alone[saw] = true
	}
}

// sort puts the row in order by what is known now, and says how far the tests of the played packages are decided.
func (k *keen) sort() string {
	may := map[*test]float64{}
	for _, m := range k.open {
		undecided, each := 0, k.known.each(len(m.tests), m.stories)
		for _, t := range m.tests {
			if !k.alone[t.name] {
				undecided++
				may[t] += each
			}
		}
		m.worth = each * float64(undecided) / m.price
	}
	slices.SortFunc(k.open, func(a, b *meeting) int { return cmp.Or(cmp.Compare(b.worth, a.worth), cmp.Compare(a.f.name, b.f.name)) })
	needed, safe, open := 0, 0, 0
	for _, t := range k.l.tests {
		switch {
		case !slices.Contains(k.l.play, t.folder):
		case k.alone[t.name]:
			needed++
		case 1-math.Exp(-may[t]) < 0.1:
			safe++
		default:
			open++
		}
	}
	return fmt.Sprintf("Of the tests %d alone see a fault, %d hardly will, and %d are open", needed, safe, open)
}

func (k *keen) next() *fault {
	if len(k.open) == 0 {
		return nil
	}
	m := k.open[0]
	k.open = k.open[1:]
	return m.f
}

// chances is how often a fault is seen by one test alone, for faults that about as many tests meet, with a story among
// those that meet it or without. It is learnt from the faults that were played, and says what the others may bring.
type chances [2][20]struct{ played, alone float64 }

func (c *chances) at(tests, stories int) *struct{ played, alone float64 } {
	return &c[min(1, stories)][min(19, bits.Len(uint(tests)))]
}

// each is the chance that one certain test, of those that meet such a fault, is the only one to see it.
func (c *chances) each(tests, stories int) float64 {
	at := c.at(tests, stories)
	return (at.alone + 0.5) / (at.played + 1) / float64(tests)
}

// seers remembers which story saw faults in which function and file, since it will see their neighbours too.
type seers struct {
	mu  sync.Mutex
	l   *lab
	saw map[string]map[string]int
}

func (s *seers) learn(r round) {
	file, _, _ := strings.Cut(r.Fault, ":")
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, red := range r.Red {
		if t := s.l.named[red.Test]; t != nil && t.ofTheNet() {
			if s.saw[file] == nil {
				s.saw[file] = map[string]int{}
			}
			s.saw[file][red.Test]++
		}
	}
}

func (s *seers) inOrder(f *fault, all []*test) []*test {
	s.mu.Lock()
	defer s.mu.Unlock()
	saw := s.saw[f.file]
	worth := func(t *test) float64 { return (0.1 + float64(saw[t.name])) / (0.1 + t.seconds) }
	all = slices.Clone(all)
	slices.SortStableFunc(all, func(a, b *test) int { return cmp.Compare(worth(b), worth(a)) })
	return all
}

// round plays one fault. A keen one is there to decide about tests, so when none of them sees it the net is not asked.
func (l *lab) round(f *fault, s *seers, netSeconds float64, keen bool) (round, error) {
	began := time.Now()
	r := round{Fault: f.name}
	var near, far, net []*test // near are the tests of the package that the fault is in
	price := 0.0
	for _, t := range l.tests {
		switch {
		case !t.trusted() || !t.meets(f):
		case t.ofTheNet():
			net = append(net, t)
		case t.folder == f.belongsTo:
			near = append(near, t)
			price += t.seconds
		default:
			far = append(far, t)
		}
	}
	net = s.inOrder(f, net)
	netSees, spent := false, 0.0
	askNet := func(seconds float64) error {
		for i := 0; i < len(net) && spent < seconds && !netSees; {
			t := net[i]
			if spent > 0 && spent+t.seconds > seconds*1.5 {
				i++
				continue
			}
			net = slices.Delete(net, i, i+1)
			spent += t.seconds + 0.05
			r.Net++
			got, err := l.runNet(t, f.n, nil)
			if err != nil {
				return err
			}
			if got.how == "green" {
				continue
			}
			again, err := l.runNet(t, f.n, nil)
			if err != nil {
				return err
			}
			if again.how == "green" {
				r.Unsure = append(r.Unsure, sight{Test: t.name, How: got.how})
				continue
			}
			netSees = true
			r.Red = append(r.Red, sight{Test: t.name, How: got.how, Sure: true})
		}
		return nil
	}
	ask := func(tests []*test) error {
		in := map[string][]*test{}
		for _, t := range tests {
			in[t.folder] = append(in[t.folder], t)
		}
		for folder, tests := range in {
			results, err := l.run(folder, tests, f.n, nil)
			if err != nil {
				return err
			}
			for _, t := range tests {
				got, ok := results[t]
				if !ok {
					r.Left = append(r.Left, t.name)
					r.Broke = "too many tests ended the program"
					continue
				}
				r.Tests++
				if got.how != "green" && got.how != "skipped" {
					r.Red = append(r.Red, sight{Test: t.name, How: got.how, Cases: got.cases[:min(len(got.cases), 4)]})
				}
			}
		}
		return nil
	}
	// The tests of the package, unless they take long, then a few stories, then everybody else, then more stories if a test
	// would have to stay for this fault. The net stays in any case, so what it sees is no reason to keep a test.
	quick := price <= dear
	if quick {
		if err := ask(near); err != nil {
			return r, err
		}
	}
	some := netSeconds / 4
	if len(r.Red) > 0 {
		some = netSeconds
	} else if keen && quick {
		some = 0
	}
	if err := askNet(some); err != nil {
		return r, err
	}
	if netSees {
		if r.Waived += len(far); !quick {
			r.Waived += len(near)
		}
	} else {
		if !quick {
			if err := ask(near); err != nil {
				return r, err
			}
		}
		slices.SortStableFunc(far, func(a, b *test) int { return cmp.Compare(a.seconds, b.seconds) })
		in, price := 0, 0.0
		for in < len(far) && price+far[in].seconds < dear {
			price += far[in].seconds
			in++
		}
		for _, t := range far[in:] {
			r.Left = append(r.Left, t.name)
		}
		if err := ask(far[:in]); err != nil {
			return r, err
		}
		if n := len(r.Red); n > 0 && n <= enough { // each of them may decide, so each is asked again, alone
			r.Red = slices.DeleteFunc(r.Red, func(s sight) bool { return !l.sure(&r, f, s) })
			for i := range r.Red {
				r.Red[i].Sure = true
			}
		}
		if len(r.Red) > 0 {
			if err := askNet(netSeconds); err != nil {
				return r, err
			}
		}
	}
	for _, t := range net {
		if !netSees {
			r.NetLeft = append(r.NetLeft, t.name)
		}
	}
	r.Seconds = time.Since(began).Seconds()
	return r, nil
}

func (l *lab) sure(r *round, f *fault, s sight) bool {
	for range 2 {
		got, err := l.runOne(l.named[s.Test], f.n, nil)
		if err != nil || got.how == "green" || got.how == "skipped" {
			r.Unsure = append(r.Unsure, s)
			return false
		}
		if got.how == "hung" {
			break
		}
	}
	return true
}

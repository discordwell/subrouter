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
	"maps"
	"math"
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

// plant plays the faults of this part until the time is over or the number is reached. Two rows of them take turns, so
// that each gets half of the time. The even one has a fault of each function before it has a second one of any. The keen
// one begins with those that decide the most for the least time: few tests meet them, and no story.
func (l *lab) plant(part string, k, of int, until time.Time, most int, netSeconds float64) error {
	j, err := open(l.in("rounds-" + part + ".jsonl"))
	if err != nil {
		return err
	}
	had, err := rows[round](l.in("rounds-*.jsonl"))
	if err != nil {
		return err
	}
	done := map[string]bool{}
	s := &seers{l: l, saw: map[string]map[string]int{}}
	for _, r := range had {
		done[r.Fault] = true
		s.learn(r)
	}
	var even, shifts []*fault
	keen := map[*fault]float64{}
	of64 := float64(of)
	for _, f := range l.faults {
		if f.doesNotBuild || !slices.Contains(l.play, f.belongsTo) || done[f.name] || int(chance("part "+f.name)*of64) != k-1 {
			continue
		}
		small, stories, price := 0, 0, 0.3
		for _, t := range l.tests {
			switch {
			case !t.trusted() || !t.meets(f):
			case t.ofTheNet():
				stories++
			default:
				small++
				price += t.seconds
			}
		}
		if small+stories == 0 {
			continue
		}
		if f.kind == shift {
			shifts = append(shifts, f)
			continue
		}
		even = append(even, f)
		if small > 0 {
			keen[f] = 1 / float64(small)
			if stories > 0 {
				keen[f] /= 4
				price += netSeconds / 4
			}
			keen[f] *= math.Pow(0.8, math.Floor(f.order*4)) / price
		}
	}
	slices.SortFunc(even, func(a, b *fault) int { return cmp.Or(cmp.Compare(a.order, b.order), cmp.Compare(a.name, b.name)) })
	slices.SortFunc(shifts, func(a, b *fault) int { return cmp.Compare(chance(a.name), chance(b.name)) })
	keenest := slices.SortedFunc(maps.Keys(keen), func(a, b *fault) int { return cmp.Or(cmp.Compare(keen[b], keen[a]), cmp.Compare(a.name, b.name)) })
	say("%d faults to play here that somebody meets", len(even))
	var mu sync.Mutex
	spent, given := [2]float64{}, 0
	next := func() (f *fault, row int) {
		mu.Lock()
		defer mu.Unlock()
		if most > 0 && given >= most {
			return nil, 0
		}
		given++
		if given%100 == 0 && len(shifts) > 0 { // a control that goes along: whoever sees it sees what is not there
			f, shifts = shifts[0], shifts[1:]
			return f, 0
		}
		if spent[1] < spent[0] {
			row = 1
		}
		rows := [2]*[]*fault{&even, &keenest}
		for _, row := range []int{row, 1 - row} {
			for len(*rows[row]) > 0 {
				f, *rows[row] = (*rows[row])[0], (*rows[row])[1:]
				if !done[f.name] {
					done[f.name] = true
					return f, row
				}
			}
		}
		return nil, 0
	}
	played, last := 0, time.Now()
	return each(l.workers, until, make([]bool, len(even)+len(shifts)), func(bool) error {
		f, row := next()
		if f == nil {
			return nil
		}
		r, err := l.round(f, s, netSeconds, row == 1)
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		r.Keen = row == 1
		s.learn(r)
		mu.Lock()
		played++
		spent[row] += r.Seconds
		if time.Since(last) > time.Minute {
			last = time.Now()
			say("%d played, %d evenly spread and %d keen ones to go", played, len(even), len(keenest))
		}
		mu.Unlock()
		return j.write(r)
	})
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

//go:build edge

package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

var (
	worlds = flag.Int("worlds", 5, "how many made-up worlds of each kind")
	seed   = flag.Int("seed", 0, "play this one world and keep its tape and logs in the folder that is printed")
	kind   = flag.String("kind", "", "worlds of this kind only")
	_      = flag.Bool("update", false, "write the tapes anew")
	steps  = flag.Bool("steps", false, "with -seed: write each step of each goroutine to the file steps. Where two such files part is where the world does")
	inside = flag.String("inside", "", "used by the test itself: play one world in this folder")
)

// A Kind of world is what can happen in it.
type Kind struct {
	name string
	play func(*Lab, *rand.Rand)
}

var kinds = []Kind{
	{"calm", func(l *Lab, draw *rand.Rand) { l.day(draw, l.oneMachine(draw), false) }},
	{"faults", func(l *Lab, draw *rand.Rand) { l.day(draw, l.oneMachine(draw), true) }},
	{"restarts", func(l *Lab, draw *rand.Rand) {
		mac := l.oneMachine(draw)
		l.happens(draw, 1+draw.IntN(4), mac.deploy, mac.restart, func() { mac.lid(time.Duration(10+draw.IntN(200)) * time.Minute) })
		l.day(draw, mac, true)
	}},
	{"codex", func(l *Lab, draw *rand.Rand) {
		mac := l.machine("mac")
		mac.up()
		mac.hold(append(l.codex(draw, "x", 2+draw.IntN(2)), l.claude(draw, "a", 1+draw.IntN(2))...)...)
		l.happens(draw, draw.IntN(3), mac.deploy, mac.restart)
		l.models = []string{gpt, gpt, gpt, opus}
		l.day(draw, mac, true)
	}},
	{"saved-resets", func(l *Lab, draw *rand.Rand) {
		mac := l.machine("mac")
		mac.up()
		all := l.claude(draw, "a", 2+draw.IntN(3))
		for i, a := range all {
			a.Week = 60 + 39*draw.Float64()
			if draw.IntN(3) > 0 {
				a.Resets = append(a.Resets, &Reset{ID: fmt.Sprintf("week_reset_%d", i), Ends: l.began.Add(time.Duration(60+draw.IntN(60*40)) * time.Minute)})
			}
		}
		mac.hold(all...)
		(&Stage{World: l.World, lab: l}).watch(mac)
		l.happens(draw, draw.IntN(3), mac.deploy, mac.restart)
		l.day(draw, mac, true)
		l.lapsed()
	}},
	{"a-box", func(l *Lab, draw *rand.Rand) {
		mac, box := l.machine("mac"), l.machine("box").box()
		mac.up()
		box.up()
		mac.hold(l.claude(draw, "m", 1+draw.IntN(2))...)
		box.hold(l.claude(draw, "b", 1+draw.IntN(3))...)
		mac.knows(box)
		l.happens(draw, 1+draw.IntN(4), box.deploy, box.pause(draw), mac.deploy,
			func() { l.off(box, time.Duration(1+draw.IntN(40))*time.Minute) },
			func() {
				l.closed(Trouble{From: mac.id, To: "provider", Err: noName}, time.Duration(1+draw.IntN(20))*time.Minute)
			},
			func() { l.closed(Trouble{From: mac.id, Err: noName}, time.Duration(1+draw.IntN(7))*time.Minute) },
			func() { mac.lid(time.Duration(10+draw.IntN(100)) * time.Minute) })
		l.day(draw, mac, true)
	}},
	{"rented", func(l *Lab, draw *rand.Rand) {
		one, two := l.boxes(l.claude(draw, "b", 1+draw.IntN(2)), l.claude(draw, "c", 1+draw.IntN(3)))
		rented := l.rented("rented", one, two)
		l.happens(draw, 1+draw.IntN(4), one.deploy, two.deploy, one.pause(draw), two.pause(draw),
			func() { l.off(one, time.Duration(1+draw.IntN(40))*time.Minute) },
			func() { l.closed(Trouble{From: rented.id, Err: noName}, time.Duration(1+draw.IntN(7))*time.Minute) })
		l.day(draw, rented, true)
	}},
}

// codex is some Codex accounts.
func (l *Lab) codex(draw *rand.Rand, name string, count int) []*Account {
	var all []*Account
	for i := range count {
		all = append(all, &Account{Name: fmt.Sprintf("%s%d", name, i+1), Codex: true, Week: 90 * draw.Float64(), WeekRolls: l.began.Add(time.Duration(1+draw.IntN(166)) * time.Hour), FiveRolls: l.began.Add(3 * time.Hour)})
	}
	return all
}

// happens lets some of these things come about in the day, each at a minute of its own.
func (l *Lab) happens(draw *rand.Rand, count int, things ...func()) {
	for range count {
		time.AfterFunc(time.Duration(draw.IntN(1440))*time.Minute, things[draw.IntN(len(things))])
	}
}

// pause is a restart that takes from a second to a minute.
func (m *Machine) pause(draw *rand.Rand) func() {
	d := time.Duration(1+draw.IntN(60)) * time.Second
	return func() {
		m.stop()
		time.Sleep(d)
		m.start()
	}
}

// oneMachine is somebody's Mac with two to four Claude accounts.
func (l *Lab) oneMachine(draw *rand.Rand) *Machine {
	mac := l.machine("mac")
	mac.up()
	mac.hold(l.claude(draw, "a", 2+draw.IntN(3))...)
	return mac
}

// claude is some Claude accounts, now and then all alike, as when they were bought together.
func (l *Lab) claude(draw *rand.Rand, name string, count int) []*Account {
	alike, noFable := draw.IntN(3) == 0, draw.IntN(3) == 0
	var all []*Account
	for i := range count {
		a := &Account{Name: fmt.Sprintf("%s%d", name, i+1), Week: 95 * draw.Float64(), WeekRolls: l.began.Add(time.Duration(1+draw.IntN(166)) * time.Hour), FiveRolls: l.began.Add(3 * time.Hour)}
		if !noFable {
			a.Fable = a.Week * draw.Float64()
		}
		if alike && i > 0 {
			a.Week, a.Fable, a.WeekRolls = all[0].Week, all[0].Fable, all[0].WeekRolls
		}
		all = append(all, a)
	}
	return all
}

// faults closes the way to the providers now and then, ends logins, and has the providers fail a turn in fifty.
func (l *Lab) faults(draw *rand.Rand) {
	salt := draw.Uint64()
	for range draw.IntN(3) {
		from := l.began.Add(time.Duration(draw.IntN(1440)) * time.Minute)
		errs := []error{&net.DNSError{Err: "no such host", Name: "provider", IsNotFound: true}, syscall.ECONNREFUSED, errSilent}
		l.troubles = append(l.troubles, Trouble{To: "provider", At: from, Ends: from.Add(time.Duration(5+draw.IntN(300)) * time.Second), Err: errs[draw.IntN(len(errs))]})
	}
	if draw.IntN(2) == 0 {
		a := l.accounts[draw.IntN(len(l.accounts))]
		time.AfterFunc(time.Duration(draw.IntN(1440))*time.Minute, func() { l.set(a.Name, func(a *Account) { a.Dead = true }) })
	}
	l.fault = func(turn string, try int) Answer {
		switch x := drawn(salt, turn, try); {
		case x < 0.010:
			return Answer{Status: 529}
		case x < 0.015:
			return Answer{Status: 500}
		case x < 0.020:
			return Answer{Drop: true}
		case x < 0.023:
			return Answer{Cut: true}
		case x < 0.073:
			return Answer{Slow: 20 * time.Second}
		}
		return Answer{}
	}
}

// day has six to fifteen chats talk to a machine for a day. Most of an agent's turns follow each other at once.
func (l *Lab) day(draw *rand.Rand, m *Machine, faults bool) {
	l.burn = 0.1 + 0.3*draw.Float64()
	if faults {
		l.faults(draw)
	}
	var chats sync.WaitGroup
	for i := range 6 + draw.IntN(10) {
		models := l.models
		if models == nil {
			models = []string{opus, opus, opus, fable, haiku}
		}
		model := models[draw.IntN(len(models))]
		socket := model == gpt && draw.IntN(2) == 0
		c := m.chat(fmt.Sprintf("c%d", i), model)
		begins, pace, count := time.Duration(draw.IntN(20*60))*time.Minute+time.Duration(i)*time.Millisecond, time.Duration(1+draw.IntN(20))*time.Minute, 5+draw.IntN(40)
		own := rand.New(rand.NewPCG(draw.Uint64(), 1))
		chats.Go(func() {
			time.Sleep(begins)
			for range count {
				for try := 0; try < 12; try++ { // an agent sends a turn that failed again by itself
					ctx, stop := context.Background(), func() {}
					if own.IntN(50) == 0 { // somebody presses Esc
						ctx, stop = context.WithTimeout(ctx, time.Duration(own.IntN(5000))*time.Millisecond)
					}
					var a Answered
					if socket {
						a = c.SocketTurn()
					} else {
						a = c.Turn(ctx)
					}
					if stop(); ctx.Err() != nil {
						break
					}
					if a.Code == 200 {
						break
					}
					wait, _ := strconv.Atoi(a.Header.Get("Retry-After"))
					time.Sleep(time.Duration(min(max(wait, 5<<min(try, 3)), 60)) * time.Second)
				}
				pause := time.Duration(float64(pace) * (0.3 + 1.4*own.Float64()))
				if own.IntN(4) > 0 {
					pause = time.Duration(2+own.IntN(20)) * time.Second
				}
				time.Sleep(pause)
			}
		})
	}
	chats.Wait()
}

// Played is what one world had to show.
type Played struct {
	Turns    int
	Broken   []Broken
	Schedule uint64 // what ran and when, down to each step of each goroutine
	Tape     string
}

// TestWorlds plays made-up worlds, each in a process of its own, and fails for each promise that broke in one, but for
// the known breaks. A failure names its world, and -seed plays that one again, step for step.
func TestWorlds(t *testing.T) {
	if *inside != "" {
		t.Skip("this is one world's own process")
	}
	free := make(chan bool, max(2, min(8, runtime.NumCPU()/2)))
	for _, k := range kinds {
		if *kind != "" && *kind != k.name {
			continue
		}
		t.Run(k.name, func(t *testing.T) {
			first, last := 1, *worlds
			if *seed != 0 {
				first, last = *seed, *seed
			}
			played := make([]Played, last+1)
			var all sync.WaitGroup
			for n := first; n <= last; n++ {
				all.Go(func() {
					free <- true
					defer func() { <-free }()
					dir := filepath.Join(os.Getenv("EDGE_WORK"), fmt.Sprintf("%s%d", k.name, n))
					var err error
					if played[n], err = playInItsOwnProcess(k.name, n, dir); err != nil {
						t.Errorf("world %d could not be played: %v", n, err)
					}
				})
			}
			all.Wait()
			turns := 0
			for n, p := range played {
				turns += p.Turns
				times, first := map[string]int{}, map[string]string{}
				for _, b := range p.Broken {
					if !known(k.name, b) {
						if times[b.Promise]++; times[b.Promise] == 1 {
							first[b.Promise] = b.What
						}
					}
				}
				for promise, count := range times {
					t.Errorf("broken: %s, %d times in world %d, first: %s\n    again: go test ./internal/edge -run TestWorlds -kind %s -seed %d", promise, count, n, first[promise], k.name, n)
				}
			}
			t.Logf("%d worlds, %d turns", last-first+1, turns)
		})
	}
}

// TestASeedIsAWorld plays worlds twice. Without it a seed in a failure would lead to some other world.
func TestASeedIsAWorld(t *testing.T) {
	if *inside != "" || *seed != 0 {
		t.Skip("one world is being played")
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			var plays [2]Played
			for i := range plays {
				var err error
				if plays[i], err = playInItsOwnProcess(k.name, 2, filepath.Join(os.Getenv("EDGE_WORK"), fmt.Sprintf("%s2%c", k.name, 'x'+i))); err != nil {
					t.Fatal(err)
				}
			}
			if plays[0].Schedule != plays[1].Schedule {
				t.Errorf("world 2 took two ways: %d turns and %d broken promises, then %d and %d", plays[0].Turns, len(plays[0].Broken), plays[1].Turns, len(plays[1].Broken))
			}
		})
	}
}

func playInItsOwnProcess(kind string, number int, dir string) (Played, error) {
	if *seed == 0 {
		defer os.RemoveAll(dir)
	}
	c := exec.Command(os.Args[0], "-test.run=^TestOneWorld$", "-test.timeout=2m", "-kind="+kind, fmt.Sprintf("-seed=%d", number), "-inside="+dir)
	if *steps {
		c.Args = append(c.Args, "-steps")
	}
	c.Env = append(os.Environ(), "GOMAXPROCS=1", "GOGC=off") // what comes first never depends on the other work of this computer
	if os.Getenv("EDGE_PROFILE") != "" {
		c.Args = append(c.Args, "-test.cpuprofile="+dir+".cpu")
	}
	out, err := c.CombinedOutput()
	if use, ok := c.ProcessState.SysUsage().(*syscall.Rusage); ok && *seed != 0 {
		took := int64(use.Maxrss)
		if runtime.GOOS == "darwin" {
			took >>= 10
		}
		fmt.Printf("it took %d MB of memory\n", took>>10)
	}
	raw, readErr := os.ReadFile(filepath.Join(dir, "played.json"))
	if err != nil || readErr != nil {
		return Played{}, fmt.Errorf("%w\n%s", errors.Join(err, readErr), out[:min(len(out), 3000)])
	}
	var p Played
	return p, json.Unmarshal(raw, &p)
}

func TestOneWorld(t *testing.T) {
	if *inside == "" {
		t.Skip("TestWorlds plays each world in a process of its own")
	}
	must(os.MkdirAll(*inside, 0o700))
	play := func(l *Lab, _ *rand.Rand) { scenario(*kind).play(&Stage{World: l.World, lab: l}) }
	if i := slices.IndexFunc(kinds, func(k Kind) bool { return k.name == *kind }); i >= 0 {
		play = kinds[i].play
	}
	if *steps {
		runtime.EdgeSteps = new([1 << 22]runtime.EdgeStep)
	}
	var p Played
	synctest.Test(t, func(t *testing.T) {
		ca := newAuthority(filepath.Join(*inside, "ca.pem")) // in the bubble, whose keys come from the seed
		ca.trust()
		l := newLab(*inside, ca)
		play(l, rand.New(rand.NewPCG(uint64(*seed), 7)))
		if err := l.close(); err != nil {
			t.Errorf("a worker did not leave as it should: %v", err)
		}
		turns := 0
		for _, n := range l.turns {
			turns += n
		}
		p = Played{turns, l.judge.broken, runtime.EdgeSchedule, l.tape.String()}
		time.Sleep(time.Hour)
		if *steps {
			var out bytes.Buffer
			for _, s := range runtime.EdgeSteps[:min(runtime.EdgeCount, len(runtime.EdgeSteps))] {
				fmt.Fprintln(&out, time.Unix(0, s.Now).UTC().Format("02 15:04:05.000000000"), s.G, runtime.FuncForPC(s.PC).Name(), s.Why)
			}
			must(os.WriteFile(filepath.Join(*inside, "steps"), out.Bytes(), 0o644))
		}
		must(os.WriteFile(filepath.Join(*inside, "tape"), []byte(p.Tape), 0o644))
		must(os.WriteFile(filepath.Join(*inside, "played.json"), must1(json.Marshal(p)), 0o644))
		pprof.StopCPUProfile()
		os.Exit(0) // the program leaves loops behind when its serve returns, as a process may
	})
}

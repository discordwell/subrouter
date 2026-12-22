//go:build edge

package edge

import (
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
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

var (
	worlds = flag.Int("worlds", 30, "how many made-up worlds of each kind")
	seed   = flag.Int("seed", 0, "play this one world and keep its tape and logs in the folder that is printed")
	kind   = flag.String("kind", "", "worlds of this kind only")
	_      = flag.Bool("update", false, "write the tapes anew")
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
		for range 1 + draw.IntN(4) {
			at, how := time.Duration(draw.IntN(1440))*time.Minute, draw.IntN(3)
			time.AfterFunc(at, func() {
				switch how {
				case 0:
					mac.deploy()
				case 1:
					mac.restart()
				case 2:
					mac.lid(time.Duration(10+draw.IntN(200)) * time.Minute)
				}
			})
		}
		l.day(draw, mac, true)
	}},
}

// oneMachine is somebody's Mac with two to four Claude accounts, some of them alike, as when they were bought together.
func (l *Lab) oneMachine(draw *rand.Rand) *Machine {
	mac := l.machine("mac")
	mac.up()
	alike, noFable := draw.IntN(3) == 0, draw.IntN(3) == 0
	var all []*Account
	for i := range 2 + draw.IntN(3) {
		a := &Account{Name: fmt.Sprintf("a%d", i+1), Week: 95 * draw.Float64(), WeekRolls: l.began.Add(time.Duration(1+draw.IntN(166)) * time.Hour), FiveRolls: l.began.Add(3 * time.Hour)}
		if !noFable {
			a.Fable = a.Week * draw.Float64()
		}
		if alike && i > 0 {
			a.Week, a.Fable, a.WeekRolls = all[0].Week, all[0].Fable, all[0].WeekRolls
		}
		all = append(all, a)
	}
	mac.hold(all...)
	return mac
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
		model := []string{opus, opus, opus, fable, haiku}[draw.IntN(5)]
		c := m.chat(fmt.Sprintf("c%d", i), model)
		begins, pace, count := time.Duration(draw.IntN(20*60))*time.Minute+time.Duration(i)*time.Millisecond, time.Duration(1+draw.IntN(20))*time.Minute, 5+draw.IntN(40)
		own := rand.New(rand.NewPCG(draw.Uint64(), 1))
		chats.Go(func() {
			time.Sleep(begins)
			for range count {
				c.Turn(context.Background())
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
					dir := filepath.Join(os.Getenv("EDGE_WORK"), fmt.Sprintf("%s%d", k.name[:1], n))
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
		for n := 1; n <= 3; n++ {
			var plays [2]Played
			for i := range plays {
				var err error
				if plays[i], err = playInItsOwnProcess(k.name, n, filepath.Join(os.Getenv("EDGE_WORK"), fmt.Sprintf("%s%d%c", k.name[:1], n, 'x'+i))); err != nil {
					t.Fatal(err)
				}
			}
			if plays[0].Schedule != plays[1].Schedule {
				t.Errorf("world %d of %q took two ways: %d turns and %d broken promises, then %d and %d", n, k.name, plays[0].Turns, len(plays[0].Broken), plays[1].Turns, len(plays[1].Broken))
			}
		}
	}
}

func playInItsOwnProcess(kind string, seed int, dir string) (Played, error) {
	c := exec.Command(os.Args[0], "-test.run=^TestOneWorld$", "-test.timeout=2m", "-kind="+kind, fmt.Sprintf("-seed=%d", seed), "-inside="+dir)
	c.Env = append(os.Environ(), "GOMAXPROCS=1", "GOGC=off") // what comes first never depends on the other work of this computer
	if os.Getenv("EDGE_PROFILE") != "" {
		c.Args = append(c.Args, "-test.cpuprofile="+dir+".cpu")
	}
	out, err := c.CombinedOutput()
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
	ca := newAuthority(filepath.Join(*inside, "ca.pem"))
	ca.trust()
	play := func(l *Lab, _ *rand.Rand) { scenario(*kind).play(&Stage{World: l.World, lab: l}) }
	if i := slices.IndexFunc(kinds, func(k Kind) bool { return k.name == *kind }); i >= 0 {
		play = kinds[i].play
	}
	var p Played
	synctest.Test(t, func(t *testing.T) {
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
		must(os.WriteFile(filepath.Join(*inside, "tape"), []byte(p.Tape), 0o644))
		must(os.WriteFile(filepath.Join(*inside, "played.json"), must1(json.Marshal(p)), 0o644))
		pprof.StopCPUProfile()
		os.Exit(0) // the program leaves loops behind when its serve returns, as a process may
	})
}

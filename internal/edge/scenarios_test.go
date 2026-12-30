//go:build edge

package edge

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	older "github.com/discordwell/subrouter/internal/edge/older/program"
)

// Daemon is a running subrouter, whichever way it runs.
type Daemon interface {
	hold(accounts ...*Account)
	settle()
	chat(name, model string, headers ...string) *Chat
	call(method, path string, body any) (int, []byte)
	up()
	down() error
	restart()
	sr(args ...string)
}

// Stage is what a scenario plays on: the providers, and daemons that run in the lab or as real processes.
type Stage struct {
	*World
	lab   *Lab
	dir   string
	proxy string
	ca    string
	procs []*Proc
}

// daemon starts one with its settings, K=V.
func (s *Stage) daemon(name string, env ...string) Daemon {
	if s.lab != nil {
		m := s.lab.machine(name, env...)
		m.up()
		return m
	}
	p := &Proc{w: s.World, name: name, port: freePort(), home: filepath.Join(s.dir, fmt.Sprintf("m%d", len(s.procs)+1))}
	p.doorURL = fmt.Sprintf("http://127.0.0.1:%d", p.port)
	must(os.MkdirAll(filepath.Join(p.home, ".subrouter/codex"), 0o700))
	p.log = must1(os.Create(filepath.Join(p.home, "log")))
	p.env = append([]string{"HOME=" + p.home, "TMPDIR=" + p.home, "PATH=/usr/bin:/bin", "TZ=UTC", "TERM=dumb", "NO_COLOR=1", "HTTPS_PROXY=" + s.proxy, "SSL_CERT_FILE=" + s.ca, "GODEBUG=x509usefallbackroots=1",
		"EDGE_SECURITY=" + filepath.Join(workFolder, "security"), "SUBROUTER_URL=" + p.doorURL, "SUBROUTER_LOCAL_BASE_URL=" + p.doorURL + "/v1", "SUBROUTER_AUTO_RESET=1"}, env...)
	p.args = []string{"serve", "--addr", strings.TrimPrefix(p.doorURL, "http://"), "--sessions", filepath.Join(p.home, ".subrouter/sessions.json"), "--shutdown-timeout", "20s"}
	given := map[string]string{}
	for _, kv := range p.env {
		k, v, _ := strings.Cut(kv, "=")
		given[k] = v
	}
	set := inTheFile(given, "")
	set["listen"] = p.args[2]
	must(os.WriteFile(filepath.Join(p.home, ".subrouter/config.json"), must1(json.Marshal(set)), 0o600))
	must(os.WriteFile(filepath.Join(p.home, ".subrouter/access-tokens.json"), labsToken(), 0o600))
	s.procs = append(s.procs, p)
	p.up()
	return p
}

// say writes on the tape what a scenario counted.
func (s *Stage) say(format string, args ...any) { s.tape.line(format, args...) }

// quietly plays what comes in no fixed order, and leaves it off the tape.
func (s *Stage) quietly(play func()) {
	s.tape.mute(true)
	play()
	s.tape.mute(false)
}

func (c *Chat) turn() Answered { return c.Turn(context.Background()) }

// takes is how many chats an account takes as a rule (the owner, 2026-12-21).
const takes = 16

const (
	both     = "both"     // as real processes and in the lab, with one tape
	real     = "real"     // needs the command line, or what the lab leaves out
	virtual  = "virtual"  // takes minutes of time
	long     = "long"     // the same, and over ten seconds to play. Not with -short
	onAMac   = "on a Mac" // virtual, and needs its Keychain
	onLinux  = "on Linux" // real, and runs a script with python3, which the fence of a Mac lets nobody do
	slowly   = "slowly"   // real, on Linux, and over ten seconds, with releases of the program (Stage.release). Not with -short
	updates  = "updates"  // virtual, and needs an older version of the program: EDGE_OLD=<commit>
	forked   = "forked"   // real, on Linux, and needs the program that this one was forked from: EDGE_UPSTREAM=<commit>
	released = "released" // the same, with that of the last release: EDGE_RELEASE=<commit>
)

// Scenario is a fixed story. Its tape is what people and providers saw, in testdata/<name>.tape. A tape that changes
// fails until somebody writes it anew with -update, and the pull request then shows the change as text.
//
// A story counts only when a planted fault of its kind has made it fail once: EDGE_FAULT=<patch> lays one over the
// program. Two stories once stayed green for a day although what they protect was not in them (2026-12-22).
type Scenario struct {
	name string
	runs string
	play func(*Stage)
}

func (s Scenario) playedAs() string {
	switch {
	case s.runs == long || s.runs == onAMac && runtime.GOOS == "darwin" || s.runs == updates && older.Commit != "":
		return virtual
	case s.runs == forked && exists(filepath.Join(workFolder, "upstream")) || s.runs == released && exists(filepath.Join(workFolder, "release")):
		return real
	case s.runs == slowly && runtime.GOOS == "linux":
		return real
	case s.runs == onLinux && runtime.GOOS != "darwin" && exists("/usr/bin/python3"):
		return real
	}
	return s.runs
}

func scenario(name string) Scenario {
	return scenarios[slices.IndexFunc(scenarios, func(s Scenario) bool { return s.name == name })]
}

func TestScenarios(t *testing.T) {
	update := flag.Lookup("update").Value.String() == "true"
	for n, s := range scenarios {
		for _, runner := range []string{real, virtual} {
			if runs := s.playedAs(); runs != both && runs != runner || *kind != "" && *kind != s.name {
				continue
			}
			t.Run(s.name+"/"+runner, func(t *testing.T) {
				if (s.runs == long || s.runs == slowly) && testing.Short() {
					t.Skip("not with -short: over ten seconds")
				}
				t.Parallel()
				p, err := Played{}, error(nil)
				dir := filepath.Join(workFolder, fmt.Sprintf("%c%d", runner[0], n)) // short, for the sockets in it: see roomForSockets
				if runner == virtual {
					p, err = playInItsOwnProcess(s.name, 1, dir)
				} else {
					p = playForReal(t, s, dir)
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, b := range p.Broken {
					if !known(s.name, "", b) {
						t.Errorf("broken: %s: %s", b.Promise, b.What)
					}
				}
				file := filepath.Join("testdata", s.name+".tape")
				if update {
					if runner == real || s.playedAs() == virtual { // the next run holds the lab to the real program's tape
						must(os.WriteFile(file, []byte(p.Tape), 0o644))
					}
					return
				}
				if want, _ := os.ReadFile(file); string(want) != p.Tape {
					t.Errorf("another tape than %s:\n%s", file, difference(string(want), p.Tape))
				}
			})
		}
	}
}

var realRuns = make(chan bool, 4)

func playForReal(t *testing.T, s Scenario, dir string) (p Played) {
	realRuns <- true
	defer func() { <-realRuns }()
	must(os.MkdirAll(dir, 0o700))
	if *seed == 0 {
		defer os.RemoveAll(dir) // with -count=2 it is played again there
	}
	ca := newAuthority(filepath.Join(dir, "ca.pem"))
	w := newWorld()
	proxy, stop := w.serveAsProxy(ca)
	defer stop()
	stage := &Stage{World: w, dir: dir, proxy: proxy, ca: filepath.Join(dir, "ca.pem")}
	defer func() {
		for _, d := range stage.procs {
			if d.cmd.ProcessState == nil {
				_ = d.cmd.Process.Kill()
				_ = d.cmd.Wait()
			}
			portsLeft() <- d.port
			if t.Failed() {
				log, _ := os.ReadFile(d.log.Name())
				t.Logf("the end of %s's log:\n%s", d.name, log[max(0, len(log)-3000):])
			}
		}
	}()
	s.play(stage)
	return Played{Broken: w.judge.broken, Tape: w.tape.String()}
}

// difference is the lines that only one of two tapes has, with their numbers.
func difference(want, got string) string {
	a, b := strings.Split(want, "\n"), strings.Split(got, "\n")
	var out []string
	for i, j := 0, 0; (i < len(a) || j < len(b)) && len(out) < 40; {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			i, j = i+1, j+1
		case i < len(a) && (j >= len(b) || !slices.Contains(b[j:], a[i])):
			out = append(out, fmt.Sprintf("  - %d: %s", i+1, a[i]))
			i++
		default:
			out = append(out, fmt.Sprintf("  + %d: %s", j+1, b[j]))
			j++
		}
	}
	return strings.Join(out, "\n")
}

// failing gives a chat one answer after the other that is no answer.
func (s *Stage) failing(all ...[]Answer) {
	d := s.daemon("mac")
	d.hold(&Account{Name: "a1", Week: 50, WeekRolls: hours(10)}, &Account{Name: "a2", Week: 50, WeekRolls: hours(90)})
	c := d.chat("s1", opus)
	c.turn()
	for _, next := range all {
		s.set("a1", func(a *Account) { a.Next = next })
		c.turn()
	}
}

func (w *World) drop(down bool) { w.mu.Lock(); w.down = down; w.mu.Unlock() }

func hours(h float64) time.Time {
	return time.Now().Add(time.Duration(h*float64(time.Hour)) + 30*time.Minute)
}

var scenarios = slices.Concat(oneMachine, logins, boxes, claims, resets, crossing, sentTwice, claudeFails, openaiRefuses, record, needs, updating, movingAway, unseen, pausing, byItself)

var oneMachine = []Scenario{
	{"place-and-stay", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 20, WeekRolls: hours(100)}, &Account{Name: "a2", Week: 60, WeekRolls: hours(20)}, &Account{Name: "a3", Week: 90, WeekRolls: hours(90)})
		var chats []*Chat
		for i := range 6 {
			chats = append(chats, d.chat(fmt.Sprintf("s%d", i), opus))
		}
		for range 2 {
			for _, c := range chats {
				c.turn()
			}
		}
	}},
	{"a-wall-moves-the-chat-once", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50, WeekRolls: hours(10)}, &Account{Name: "a2", Week: 50, WeekRolls: hours(90)})
		c := d.chat("s1", opus)
		c.turn()
		s.set("a1", func(a *Account) { a.Week = 100 })
		c.turn()
		c.turn()
		s.set("a2", func(a *Account) { a.Week = 100 })
		c.turn()
		d.chat("s2", opus).turn()
	}},
	{"a-failing-provider-is-asked-again", virtual, func(s *Stage) {
		s.failing([]Answer{{Status: 529}, {Status: 529}}, []Answer{{Status: 500}}, []Answer{{Shed: true}}, []Answer{{Inside: "overloaded_error"}})
	}},
	{"a-provider-hangs-up", both, func(s *Stage) { s.failing([]Answer{{Drop: true}}, []Answer{{Cut: true}}) }},
	{"a-login-is-renewed-once", virtual, func(s *Stage) {
		d := s.daemon("mac")
		a1, c1 := &Account{Name: "a1", Week: 50, LoginFor: 65 * time.Minute}, &Account{Name: "c1", Codex: true, Week: 50, LoginFor: 65 * time.Minute}
		d.hold(a1, c1)
		// The next turns come when both have run out, and the daemon last read their limits minutes before.
		time.Sleep(65*time.Minute + time.Second)
		one, two := a1.generation, c1.generation
		s.quietly(func() {
			var all sync.WaitGroup
			for i := range 10 {
				c, x := d.chat(fmt.Sprintf("s%d", i), opus), d.chat(fmt.Sprintf("x%d", i), gpt)
				all.Go(func() { c.turn() })
				all.Go(func() { x.turn() })
			}
			all.Wait()
		})
		s.say("ten turns on each met a login that had run out: Claude's was renewed %d times, Codex's %d", a1.generation-one, c1.generation-two)
		d.restart()
		d.chat("s0", opus).turn()
		d.chat("x0", gpt).turn()
		s.say("after a restart both are good, renewed %d and %d times", a1.generation-one, c1.generation-two)
		// Another process of the program wants the same logins renewed at the same moment, and one waits for the other.
		time.Sleep(65 * time.Minute)
		one, two = a1.generation, c1.generation
		s.mu.Lock()
		s.slowRenewal = 2 * time.Second
		s.mu.Unlock()
		s.quietly(func() {
			var all sync.WaitGroup
			all.Go(func() { d.chat("s0", opus).turn() })
			all.Go(func() { d.chat("x0", gpt).turn() })
			time.Sleep(time.Second)
			s.lab.machines[0].states()
			all.Wait()
		})
		s.say("sr status asked at the same moment as two turns: renewed %d and %d times", a1.generation-one, c1.generation-two)
	}},
	{"a-login-is-kept-though-its-asker-left", virtual, func(s *Stage) {
		d := s.daemon("mac")
		a1 := &Account{Name: "a1", Week: 50, LoginFor: 65 * time.Minute}
		d.hold(a1)
		time.Sleep(65*time.Minute + time.Second)
		before := a1.generation
		s.mu.Lock()
		s.slowRenewal = 5 * time.Second
		s.mu.Unlock()
		ctx, leave := context.WithTimeout(context.Background(), time.Second)
		d.chat("s1", opus).Turn(ctx)
		leave()
		s.say("its agent left while the login was being renewed")
		time.Sleep(time.Minute)
		s.mu.Lock()
		s.slowRenewal = 0
		s.mu.Unlock()
		d.restart()
		d.chat("s2", opus).turn()
		s.say("the login was renewed %d times", a1.generation-before)
	}},
	// Until 2026-12-26 an exchange ended after thirty seconds, and the only live login was in the answer that came later.
	{"a-renewal-that-takes-forty-seconds", virtual, func(s *Stage) {
		d := s.daemon("mac")
		a1, c1 := &Account{Name: "a1", Week: 50, LoginFor: 65 * time.Minute}, &Account{Name: "c1", Codex: true, Week: 50, LoginFor: 65 * time.Minute}
		d.hold(a1, c1)
		time.Sleep(65*time.Minute + time.Second)
		s.mu.Lock()
		s.slowRenewal = 40 * time.Second
		s.mu.Unlock()
		d.chat("s1", opus).turn()
		d.chat("x1", gpt).turn()
		s.mu.Lock()
		s.slowRenewal = 0
		s.mu.Unlock()
		time.Sleep(time.Minute)
		d.chat("s2", opus).turn()
		d.chat("x2", gpt).turn()
	}},
	{"no-login-is-left", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50, WeekRolls: hours(10)}, &Account{Name: "a2", Week: 50, WeekRolls: hours(90)})
		c := d.chat("s1", opus)
		c.turn()
		s.set("a1", func(a *Account) { a.Dead = true })
		c.turn()
		c.turn()
		s.set("a2", func(a *Account) { a.Dead = true })
		c.turn()
		c.turn()
	}},
	{"fable-is-opus-only-at-the-end", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 30, Fable: 100}, &Account{Name: "a2", Week: 30, Fable: 40, WeekRolls: hours(60)})
		c := d.chat("s1", fable)
		c.turn()
		s.set("a2", func(a *Account) { a.Fable = 100 })
		c.turn()
		c.turn()
		d.chat("s2", opus).turn()
		s.set("a1", func(a *Account) { a.Fable = 0 })
		d.settle()
		d.chat("s3", fable).turn()
	}},
	{"haiku-goes-on", both, func(s *Stage) {
		d := s.daemon("mac")
		// Until 2026-12-28 it went by the names of the accounts, so to a0, whose five hours are nearly used up as well.
		d.hold(&Account{Name: "a0", Week: 100, WeekRolls: hours(90), Five: 97}, &Account{Name: "a1", Week: 100, WeekRolls: hours(10)}, &Account{Name: "a2", Week: 100, WeekRolls: hours(90)})
		d.chat("s1", opus).turn()
		c := d.chat("s2", haiku)
		for range 2 {
			if a := c.turn(); a.Code != 200 {
				s.judge.broke(haikuOnSpentWeek, "both weeks are spent for the big models, and Haiku gets %s", a.said())
			}
		}
	}},
	{"codex-over-http", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(30)}, &Account{Name: "c2", Codex: true, Week: 40, WeekRolls: hours(120)})
		c := d.chat("x1", gpt)
		c.turn()
		c.turn()
		s.set("c1", func(a *Account) { a.Next = []Answer{{Status: 500}} })
		c.turn()
		s.set("c1", func(a *Account) { a.Week = 100 })
		c.turn()
		c.turn()
		s.set("c2", func(a *Account) { a.Week = 100 })
		c.turn()
	}},
	{"codex-on-its-socket", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(30)}, &Account{Name: "c2", Codex: true, Week: 40, WeekRolls: hours(120)})
		c := d.chat("x1", gpt)
		c.SocketTurn()
		c.SocketTurn()
		s.set("c1", func(a *Account) { a.Week = 100 })
		c.SocketTurn()
		c.SocketTurn()
	}},
	// A 429 at the upgrade is made up: nobody has seen OpenAI send one. The laptop's log from 12-08 to 12-21 has 59 failed
	// dials for Codex's sockets, each for the network's sake, and none with a 401 or 429 (2026-12-22).
	{"codex-is-refused-a-socket", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(30)}, &Account{Name: "c2", Codex: true, Week: 40, WeekRolls: hours(120)})
		s.set("c1", func(a *Account) { a.Next = []Answer{{Status: 429}, {Status: 429}} })
		c := d.chat("x1", gpt)
		for range 3 {
			c.SocketTurn()
		}
	}},
	{"codex-whose-login-ended-opens-a-socket", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(30)}, &Account{Name: "c2", Codex: true, Week: 40, WeekRolls: hours(120)})
		s.set("c1", func(a *Account) { a.Dead = true })
		c := d.chat("x1", gpt)
		for _, minutes := range []int{0, 1, 14, 60} {
			time.Sleep(time.Duration(minutes) * time.Minute)
			s.say("%d minutes later", minutes)
			c.SocketTurn()
		}
	}},
	{"equal-accounts", virtual, func(s *Stage) {
		for _, used := range []float64{30, 50, 70} {
			d := s.daemon(fmt.Sprintf("mac%v", used))
			d.hold(&Account{Name: fmt.Sprintf("a%v", used), Week: used}, &Account{Name: fmt.Sprintf("b%v", used), Week: used})
			c := d.chat(fmt.Sprintf("s%v", used), opus)
			moves, last := 0, ""
			s.quietly(func() {
				for range 10 {
					a := c.turn()
					if last != "" && a.By != last {
						moves++
					}
					last = a.By
				}
			})
			s.say("two equal accounts %v%% used: %d moves in 10 turns of one chat", used, moves)
		}
	}},
	{"a-pin", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50}, &Account{Name: "a2", Week: 50})
		for _, name := range []string{"a1", "a2"} {
			c := d.chat("p-"+name, opus)
			c.pin = name
			c.turn()
		}
		s.set("a2", func(a *Account) { a.Week = 100 })
		c := d.chat("p-a2", opus)
		c.pin = "a2"
		c.turn()
		c = d.chat("p-none", opus)
		c.pin = "nobody"
		c.turn()
	}},
	// The providers see each question of a daemon. One that starts again goes on from what the worker before it asked: without that, each
	// start asks about each account, and asks Claude itself where an account waits for its limit or its page fails. The two workers of an
	// update know of each other, too.
	{"five-restarts-ask-nothing-anew", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		all := []*Account{
			{Name: "x1", Codex: true, Week: 20, WeekRolls: hours(60)}, {Name: "x2", Codex: true, Week: 100, WeekRolls: hours(60)},
			{Name: "plain", Week: 20, WeekRolls: hours(60)}, {Name: "spent", Week: 100, WeekRolls: hours(60)}, {Name: "fails", Week: 20, WeekRolls: hours(60), Silent: "an error"},
			{Name: "token", Week: 20, WeekRolls: hours(60), Setup: "sk-ant-oat01-" + strings.Repeat("meadow", 8)},
		}
		s.quietly(func() { mac.hold(all...); time.Sleep(55 * time.Minute) })
		usual := map[string]int{}
		asked := func(what string, idle bool, play func()) {
			from := len(s.unbidden)
			s.quietly(play)
			var said []string
			for _, a := range all {
				since := func(address string) (n int) {
					var last time.Time
					for i, u := range s.unbidden {
						if u.account != a.Name || !strings.Contains(u.what, address) {
							continue
						}
						if i >= from {
							if n++; u.at.Sub(last) < 2*time.Minute {
								s.judge.broke(nothingSpentUnasked, "%s: %s was asked about, and again after %s", what, a.Name, u.at.Sub(last))
							}
						}
						last = u.at
					}
					return n
				}
				pages, questions := since("/usage"), since("/messages")
				if most, ok := usual[a.Name]; idle && ok && questions > most {
					s.judge.broke(nothingSpentUnasked, "%s: %s got %d questions, and %d in an hour in which the daemon goes on", what, a.Name, questions, most)
				} else if !ok {
					usual[a.Name] = questions
				}
				said = append(said, fmt.Sprintf("%s %d and %d", a.Name, pages, questions))
			}
			if idle {
				s.say("%s, pages and questions: %s", what, strings.Join(said, ", "))
			}
		}
		each := func(again func()) func() {
			return func() {
				for range 5 {
					again()
					time.Sleep(12 * time.Minute)
				}
			}
		}
		asked("an hour in which the daemon goes on", true, func() { time.Sleep(time.Hour) })
		asked("an hour with five restarts", true, each(mac.restart))
		asked("an hour with five updates", true, each(mac.deploy))
		asked("an update while a chat works", false, func() {
			c := mac.chat("s1", opus)
			for n := range 40 {
				if n == 9 {
					mac.deploy()
				}
				c.turn()
				time.Sleep(30 * time.Second)
			}
		})
	}},
	{"a-restart-keeps-the-chats", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50}, &Account{Name: "a2", Week: 50}, &Account{Name: "a3", Week: 50})
		var chats []*Chat
		for i := range 5 {
			c := d.chat(fmt.Sprintf("s%d", i), opus)
			c.turn()
			chats = append(chats, c)
		}
		// One turn is in flight when the daemon is told to leave.
		release := make(chan struct{})
		s.set(chats[0].was, func(a *Account) { a.Next = []Answer{{Hold: release}} })
		done := make(chan bool)
		go func() { chats[0].turn(); close(done) }()
		time.Sleep(300 * time.Millisecond)
		time.AfterFunc(time.Second, func() { close(release) })
		d.restart()
		<-done
		for _, c := range chats {
			c.turn()
		}
	}},
	{"a-subagent-is-placed-by-itself", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50, WeekRolls: hours(40)}, &Account{Name: "a2", Week: 50, WeekRolls: hours(41)})
		c := d.chat("s1", opus)
		c.turn()
		for i := range 3 {
			sub := d.chat("s1", opus, "X-Claude-Code-Agent-Id", fmt.Sprintf("agent-%d", i))
			sub.turn()
		}
		c.turn()
	}},
	{"forty-chats-at-once", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50, WeekRolls: hours(40)}, &Account{Name: "a2", Week: 50, WeekRolls: hours(41)})
		answered := make([]Answered, 40)
		s.quietly(func() {
			var all sync.WaitGroup
			for i := range answered {
				c := d.chat(fmt.Sprintf("s%d", i), opus)
				all.Go(func() { answered[i] = c.turn() })
			}
			all.Wait()
		})
		by := map[string]int{}
		for _, a := range answered {
			by[a.By]++
		}
		s.say("forty chats at once: %d answered, on %d accounts", 40-by[""], len(by))
	}},
	{"a-window-that-rolled-under-a-chat", virtual, func(s *Stage) {
		d := s.daemon("mac")
		rolls := time.Now().Add(25 * time.Minute)
		d.hold(&Account{Name: "a1", Week: 40, WeekRolls: hours(20), FiveRolls: rolls}, &Account{Name: "a2", Week: 40, WeekRolls: hours(100), FiveRolls: rolls},
			&Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(20), FiveRolls: rolls}, &Account{Name: "c2", Codex: true, Week: 40, WeekRolls: hours(100)})
		c, x := d.chat("s1", opus), d.chat("x1", gpt)
		c.turn()
		x.turn()
		time.Sleep(15 * time.Minute)
		for _, name := range []string{"a1", "a2", "c1"} {
			s.set(name, func(a *Account) { a.Five = 100 })
		}
		d.settle()
		other := d.chat("s2", opus)
		other.turn()
		time.Sleep(time.Until(rolls.Add(2 * time.Second)))
		s.say("the five hours of three accounts were used up for ten minutes, and two seconds ago they rolled")
		other.turn()
		time.Sleep(3 * time.Minute)
		s.say("three minutes later the chats that live there go on")
		c.turn()
		x.turn()
	}},
	{"an-account-is-full-again-after-seconds", virtual, func(s *Stage) {
		// Somebody else is refused 17 seconds before its five hours refill. The chat that lives there comes 25 seconds later.
		m := s.lab.machine("mac")
		m.up()
		m.hold(&Account{Name: "a", Week: 30, WeekRolls: hours(20)}, &Account{Name: "b", Week: 60, WeekRolls: hours(140)})
		c := m.chat("s1", opus)
		c.turn()
		time.Sleep(5 * time.Minute)
		s.set("a", func(a *Account) { a.Five, a.FiveRolls = 100, time.Now().Add(17*time.Second) })
		m.chat("s2", opus).turn()
		time.Sleep(25 * time.Second)
		if a := c.turn(); a.By != "a" { // the judge gives a daemon two minutes to know of it, and this one was told the second
			s.judge.broke(warmChatStays, "%s has been full again for eight seconds, and its chat went to %s", "a", a.By)
		}
	}},
	{"an-outage-of-five-minutes", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50}, &Account{Name: "a2", Week: 50})
		c := d.chat("s1", opus)
		c.turn()
		s.outage(5 * time.Minute)
		a := c.turn()
		s.say("answered within half a minute of its end: %v", a.Took > 5*time.Minute && a.Took < 5*time.Minute+31*time.Second)
		c.turn()
	}},
	{"an-outage-of-an-hour", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50}, &Account{Name: "a2", Week: 50})
		c := d.chat("s1", opus)
		c.turn()
		s.outage(time.Hour)
		a := c.turn()
		s.say("given up after eight minutes: %v", a.Took > 7*time.Minute && a.Took <= 8*time.Minute+time.Second)
		time.Sleep(53 * time.Minute)
		c.turn()
	}},
	{"a-closed-lid", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50}, &Account{Name: "a2", Week: 50})
		c := d.chat("s1", opus)
		c.turn()
		was := c.was
		d.(*Machine).lid(40 * time.Minute)
		s.say("the lid was closed for 40 minutes, and the network comes back 5 seconds after it opened")
		if a := c.turn(); a.By != was {
			s.judge.broke(ownOutageMovesNothing, "the lid was closed for 40 minutes, and the chat goes from %s to %q", was, a.By)
		}
	}},
	{"a-deploy-under-a-turn", virtual, func(s *Stage) {
		d := s.daemon("mac").(*Machine)
		d.hold(&Account{Name: "a1", Week: 50}, &Account{Name: "a2", Week: 50})
		c, other := d.chat("s1", opus), d.chat("s2", opus)
		c.turn()
		other.turn()
		s.set(c.was, func(a *Account) { a.Next = []Answer{{Slow: 15 * time.Second}} })
		done := make(chan bool)
		go func() { c.turn(); close(done) }()
		time.Sleep(time.Second)
		d.deploy()
		other.turn()
		<-done
		c.turn()
	}},
	{"the-small-requests", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50}, &Account{Name: "c1", Codex: true, Week: 40})
		c := d.chat("s1", opus)
		for _, r := range [][]string{{"GET", "/v1/models", "claude"}, {"GET", "/v1/models?client_version=0.99.0", "codex"}, {"GET", "/api/oauth/profile", "claude"}, {"GET", "/api/claude_code/policy_limits", "claude"},
			{"HEAD", "/api/hello", "claude"}, {"POST", "/v1/messages/count_tokens", "claude"}, {"GET", "/v1/nothing", ""}} {
			c.ask(r[0], r[1], "X-Subrouter-Agent", r[2], "Anthropic-Version", "2023-06-01")
		}
	}},
	{"who-may-call", both, func(s *Stage) {
		d := s.daemon("mac", "SUBROUTER_PROXY_TOKEN=a-proxy-token-of-some-length")
		d.hold(&Account{Name: "a1", Week: 50})
		for _, token := range []string{"", "Bearer wrong", "Bearer a-proxy-token-of-some-length"} {
			c := d.chat("s1", opus)
			c.pin = "a1" // what a stranger gets is no promise to a chat
			if token != "" {
				c.headers = []string{"Authorization", token}
			}
			c.turn()
			for _, path := range []string{"/_subrouter/health", "/_subrouter/accounts", "/_subrouter/usage-status", "/_subrouter/sessions"} {
				c.ask("GET", path, c.headers...)
			}
		}
		for _, path := range []string{"/_subrouter/ready", "/_subrouter/accounts", "/_subrouter/usage-status", "/_subrouter/sessions", "/_subrouter/pool", "/_subrouter/nothing"} {
			code, _ := d.call("GET", path, nil)
			s.say("its owner asks GET %s -> %d", path, code)
		}
	}},
	{"what-sr-prints", real, func(s *Stage) {
		ends := hours(400).UTC()
		for len(ends.Format("1/2")) != len("1/10") { // the column is as wide as its date, and that shows on the tape
			ends = ends.AddDate(0, 0, 1)
		}
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 20, WeekRolls: hours(100)}, &Account{Name: "a2", Week: 60, Fable: 80, WeekRolls: hours(20), Resets: []*Reset{{ID: "week_reset_0", Ends: ends}}}, &Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(30)})
		d.chat("s1", opus).turn()
		for _, args := range [][]string{{"status"}, {"list"}, {"claude", "list"}, {"codex", "list"}, {"claude", "env", "a1"}, {"nonsense"}, {"claude", "rename", "a1", "work"}, {"claude", "list"}, {"claude", "remove", "a2"}, {"claude", "list"}, {"token", "mint", "laptop", "--role", "membership"}, {"token", "list"}} {
			d.sr(args...)
		}
		d.chat("s1", opus).turn()
	}},
	{"packets-vanish-for-five-minutes", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50}, &Account{Name: "a2", Week: 50})
		c, other := d.chat("s1", opus), d.chat("s2", opus)
		c.turn()
		time.Sleep(time.Minute) // the kept connections are gone
		s.lab.closed(Trouble{To: "provider", Err: errSilent}, 5*time.Minute)
		a := c.turn()
		s.say("answered within a minute of its end: %v", a.Took > 5*time.Minute && a.Took < 6*time.Minute)
		s.lab.closed(Trouble{To: "provider", Err: errSilent}, 5*time.Minute)
		s.lab.net.lose(1, "", true)
		a = c.turn()
		s.say("sent on a connection that was dead already, and it took %d minutes", int(a.Took.Minutes()))
		other.turn()
	}},
	{"both-windows-are-spent", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 100, WeekRolls: hours(50), Five: 100, FiveRolls: hours(1)}, &Account{Name: "a2", Week: 100, WeekRolls: hours(60), Five: 100, FiveRolls: hours(2)})
		d.chat("s1", opus).turn()
	}},
	{"a-deploy-while-codex-thinks", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(&Account{Name: "c1", Codex: true, Week: 40}, &Account{Name: "c2", Codex: true, Week: 40, WeekRolls: hours(120)})
		c := mac.chat("x1", gpt)
		c.SocketTurn()
		s.set("c1", func(a *Account) { a.Next = []Answer{{Slow: 40 * time.Second}} })
		time.AfterFunc(5*time.Second, mac.deploy)
		s.say("the model thinks for 40 seconds, and after five the daemon is updated")
		c.SocketTurn()
		time.Sleep(time.Minute)
		c.SocketTurn()
	}},
	{"codex-is-throttled-for-a-moment", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(30)}, &Account{Name: "c2", Codex: true, Week: 40, WeekRolls: hours(120)})
		c := d.chat("x1", gpt)
		c.turn()
		s.set("c1", func(a *Account) { a.Next = []Answer{{Shed: true}} })
		c.turn()
		c.turn()
	}},
	{"codex-meets-its-limit-in-mid-answer", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(30)}, &Account{Name: "c2", Codex: true, Week: 40, WeekRolls: hours(120)})
		c := d.chat("x1", gpt)
		c.SocketTurn()
		s.set("c1", func(a *Account) { a.Next = []Answer{{Late: true}}; a.Week = 100 })
		c.SocketTurn()
		c.SocketTurn()
	}},
	{"codex-at-capacity-with-a-long-chat", both, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(30)}, &Account{Name: "c2", Codex: true, Week: 40, WeekRolls: hours(120)})
		c := d.chat("x1", gpt)
		c.long = 400 << 10
		c.SocketTurn()
		c.long = 0
		s.set("c1", func(a *Account) {
			a.Next = []Answer{{Inside: "server_is_overloaded"}, {Inside: "server_is_overloaded"}}
		})
		c.SocketTurn()
		c.SocketTurn()
	}},
	{"a-share-that-is-kept", virtual, func(s *Stage) {
		d := s.daemon("mac", "SUBROUTER_RESERVED_ACCOUNTS=a1=0.2")
		d.hold(&Account{Name: "a1", Week: 85, WeekRolls: hours(26), Keeps: 20}, &Account{Name: "a2", Week: 100, WeekRolls: hours(100)})
		c := d.chat("s1", opus)
		c.turn()
		time.Sleep(3 * time.Hour)
		s.say("the last day of the week of a1 has begun")
		c.turn()
	}},
	{"a-name-is-where-chats-begin", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(liked("harbor"), disliked("meadow"))
		mac.starts("claude")("s0").turn()
		chat := mac.starts("claude", "meadow", "-p", "hi")
		first, second := chat("s1"), chat("s2")
		first.turn()
		second.turn()
		helper := func(id string) *Chat { return chat("s1", "X-Claude-Code-Agent-Id", id) }
		helper("agent-1").turn()
		time.Sleep(2 * time.Hour)
		s.say("after two hours the second one goes on, and meadow has room")
		second.turn()
		first.turn()
		s.set("meadow", func(a *Account) { a.Week = 100 })
		s.say("the week of meadow is used up")
		first.turn()
		helper("agent-2").turn()
		s.set("meadow", func(a *Account) { a.Week, a.WeekRolls = 0, hours(168) })
		time.Sleep(15 * time.Minute)
		s.say("meadow has had a new week for a quarter of an hour")
		first.turn()
		chat("s3").turn()
		time.Sleep(2 * time.Hour)
		s.say("and two hours later")
		first.turn()
	}},
	{"a-name-that-takes-no-chats", virtual, func(s *Stage) {
		mac := s.lab.machine("mac", "SUBROUTER_PIN_ONLY_ACCOUNTS=pinned", "SUBROUTER_RESERVED_ACCOUNTS=kept=0.5")
		mac.up()
		mac.hold(liked("harbor"), &Account{Name: "spent", Week: 100, WeekRolls: hours(50)}, &Account{Name: "short", Week: 40, Five: 100, FiveRolls: hours(2), WeekRolls: hours(150)},
			&Account{Name: "kept", Week: 60, WeekRolls: hours(100), Keeps: 50}, &Account{Name: "barred", Week: 40, WeekRolls: hours(150), Barred: true},
			&Account{Name: "pinned", Week: 40, WeekRolls: hours(150), PinnedOnly: true}, &Account{Name: "crowded", Week: 97, WeekRolls: hours(150)}, &Account{Name: "gone", Week: 40, WeekRolls: hours(150)})
		must(os.Remove(filepath.Join(mac.profile("gone"), ".credentials.json")))
		mac.settle()
		busy, over := mac.chat("busy", opus), make(chan Answered)
		busy.pin = "crowded"
		s.set("crowded", func(a *Account) { a.Next = []Answer{{Slow: 3 * time.Minute}} })
		go func() { over <- busy.turn() }()
		time.Sleep(time.Minute)
		s.say("a chat runs on crowded, which has 3%% of its week left and takes no second one. The login of gone is not in its folder any more")
		for i, name := range []string{"spent", "short", "kept", "barred", "pinned", "crowded", "gone"} {
			mac.starts("claude", name)(fmt.Sprintf("s%d", i)).turn()
		}
		<-over
	}},
	{"an-account-for-pins", virtual, func(s *Stage) {
		mac := s.lab.machine("mac", "SUBROUTER_PIN_ONLY_ACCOUNTS=a1")
		mac.up()
		mac.hold(&Account{Name: "a1", Week: 5, WeekRolls: hours(140), PinnedOnly: true}, &Account{Name: "a2", Week: 60, WeekRolls: hours(90)}, &Account{Name: "a3", Week: 70, WeekRolls: hours(80)})
		mac.chat("s1", opus).turn()
		c := mac.chat("s2", opus)
		c.pin = "a1"
		c.turn()
		time.Sleep(25 * time.Minute)
		s.say("the profile that a bare claude starts on: %s", mac.active())
	}},
	{"twenty-chats-while-a-login-is-renewed", virtual, func(s *Stage) {
		d := s.daemon("mac")
		a1 := &Account{Name: "a1", Week: 50, WeekRolls: hours(20), LoginFor: 65 * time.Minute}
		d.hold(a1, &Account{Name: "a2", Week: 50, WeekRolls: hours(100)}, &Account{Name: "a3", Week: 50, WeekRolls: hours(110)})
		time.Sleep(65*time.Minute + time.Second)
		s.mu.Lock()
		s.slowRenewal = 5 * time.Second
		s.fault = func(string, int) Answer { return Answer{Slow: 10 * time.Second} }
		s.mu.Unlock()
		answered := make([]Answered, 20)
		s.quietly(func() {
			var all sync.WaitGroup
			for i := range answered {
				c := d.chat(fmt.Sprintf("s%d", i), opus)
				all.Go(func() { time.Sleep(time.Duration(i) * 10 * time.Millisecond); answered[i] = c.turn() })
			}
			all.Wait()
		})
		by := map[string]int{}
		for _, a := range answered {
			by[a.By]++
		}
		for name, count := range by {
			if count > takes {
				s.judge.broke(burstFits, "%s got %d of 20 chats, while others had room", name, count)
			}
		}
		s.say("twenty chats at once, while the login of the first account is renewed: %d were answered", 20-by[""])
	}},
}

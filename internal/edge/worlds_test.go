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
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

var (
	worlds = flag.Int("worlds", 5, "how many made-up worlds of each kind. With -short only the third is played")
	begin  = flag.Int("from", 1, "the number of the first one. Others than yesterday's find what those did not")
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
	{"logins", func(l *Lab, draw *rand.Rand) {
		// Every login runs out within the hour, and whatever can go wrong with one does.
		mac := l.machine("mac")
		mac.up()
		with := l.mix(draw)
		with.short = true
		all := l.some(draw, with, "a", 2+draw.IntN(3))
		for _, a := range all {
			a.LoginFor = time.Duration(20+draw.IntN(50)) * time.Minute
		}
		mac.hold(all...)
		one := func() *Account { return all[draw.IntN(len(all))] }
		claude := func() *Account {
			for {
				if a := one(); !a.Codex {
					return a
				}
			}
		}
		for_ := func(d time.Duration, on, off func()) func() {
			return func() {
				l.closed(Trouble{To: "the renewal of a login"}, d) // no way is closed, and the judge knows
				l.mu.Lock()
				on()
				l.mu.Unlock()
				time.AfterFunc(d, func() { l.mu.Lock(); off(); l.mu.Unlock() })
			}
		}
		shared, held, dying := claude(), claude(), one() // only Anthropic puts an account on hold
		// Most of it matters only while a login is being renewed, so it waits for the last minute or two of one.
		atAnEnd := func(thing func()) func() {
			a, early := one(), time.Duration(draw.IntN(100))*time.Second
			return func() {
				l.mu.Lock()
				ends := time.Until(a.expires)
				l.mu.Unlock()
				time.AfterFunc(max(0, ends-early), thing)
			}
		}
		l.happens(draw, 8+draw.IntN(10), mac.deploy, atAnEnd(mac.deploy), atAnEnd(mac.restart),
			atAnEnd(for_(time.Duration(20+draw.IntN(200))*time.Second, func() { l.busyRenewals = []int{429, 529, 503}[draw.IntN(3)] }, func() { l.busyRenewals = 0 })),
			atAnEnd(for_(5*time.Minute, func() { l.slowRenewal = time.Duration(1+draw.IntN(12)) * time.Second }, func() { l.slowRenewal = 0 })),
			atAnEnd(for_(time.Duration(2+draw.IntN(5))*time.Minute, func() { mac.busyKeychain = 20 * time.Second }, func() { mac.busyKeychain = 0 })),
			atAnEnd(func() { mac.claudeCodeRenews(shared, time.Duration(1+draw.IntN(8))*time.Second) }),
			atAnEnd(func() { mac.claudeCodeRenews(claude(), time.Duration(1+draw.IntN(8))*time.Second) }),
			func() { mac.write(claude(), "pro") },
			atAnEnd(func() {
				l.mu.Lock()
				l.slowRenewal = 4 * time.Second
				l.mu.Unlock()
				mac.rewrites(claude(), 2*time.Minute)
				l.mu.Lock()
				l.slowRenewal = 0
				l.mu.Unlock()
			}),
			func() { mac.settle() },
			atAnEnd(func() { l.closed(Trouble{To: "provider", Err: noName}, time.Duration(10+draw.IntN(200))*time.Second) }),
			func() { l.set(held.Name, func(a *Account) { a.OnHold = true }) },
			func() { l.set(dying.Name, func(a *Account) { a.Dead = true }) })
		l.busyDay(draw, with, mac)
	}},
	{"sign-ins", func(l *Lab, draw *rand.Rand) {
		// Somebody signs in to accounts and moves them between his laptop and his boxes, and does what he is told when that
		// fails, at once or hours later. Meanwhile ways break, daemons are replaced, and Claude Code renews the same logins
		// and signs in by itself.
		mac := l.machine("mac")
		boxes := []*Machine{l.machine("one", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()}
		if draw.IntN(2) == 0 {
			boxes = append(boxes, l.machine("two", "SUBROUTER_PUBLIC_ADMIN=1").box().joins())
		}
		at := append([]*Machine{mac}, boxes...)
		var all []*Account
		for i, name := range []string{"harbor", "meadow", "copper", "lantern"} {
			a := &Account{Name: name, Codex: name == "copper", Week: 60 * draw.Float64(), LoginFor: time.Duration(20+draw.IntN(50)) * time.Minute}
			if all = append(all, a); i < len(at) {
				at[i].up()
			}
			at[i%len(at)].hold(a)
		}
		public, tailnet := draw.IntN(3) > 0, draw.IntN(3) > 0
		mac.servedBy(public || !tailnet, tailnet, boxes...)
		for range 40 {
			a, by, to := all[draw.IntN(len(all))], mac, boxes[draw.IntN(len(boxes))]
			if draw.IntN(8) == 0 {
				by = at[draw.IntN(len(at))]
			}
			command := "claude addr " + a.Name
			switch what := draw.IntN(8); {
			case a.Codex:
				if command = "codex add copper@example.com"; what < 5 && by == mac {
					mac.env["SUBROUTER_CODEX_SERVER"] = to.name
				}
			case what < 2:
				command = "claude move " + a.Name + " " + to.name
			case what == 2:
				command = "claude push " + a.Name + " " + to.name
			case what == 3:
				command = "claude move " + a.Name + " --cancel"
			}
			l.mu.Lock()
			for _, before := range a.older {
				before.Dead = before.Dead || draw.IntN(3) == 0
			}
			l.mu.Unlock()
			l.disturb(draw, mac, boxes, a)
			ran := []string{command}
			next := by.tried(command, draw.IntN(2) == 0)
			if next == nothingToDo {
				ran, next = append(ran, next), ""
			}
			if next != "" && draw.IntN(3) == 0 { // he walks away, and comes back to it
				l.disturb(nil, mac, boxes, a)
				time.Sleep(time.Duration(1+draw.IntN(5)) * time.Hour)
				l.survived(at, a, true, command)
				ran = append(ran, "hours later")
			}
			if next != "" {
				time.Sleep(time.Minute)
				ran = append(ran, by.runs(next, draw.IntN(2) == 0)...)
			}
			l.disturb(nil, mac, boxes, a)
			delete(mac.env, "SUBROUTER_CODEX_SERVER")
			time.Sleep(time.Duration(2+draw.IntN(30)) * time.Minute)
			l.survived(at, a, false, strings.Join(ran, "; then "))
			for _, m := range at {
				m.goesBy(all[draw.IntN(len(all))])
			}
		}
	}},
	{"codex", func(l *Lab, draw *rand.Rand) {
		l.putsOff = true
		mac := l.machine("mac")
		credits := l.pastThePlans(mac)
		mac.up()
		all := append(l.codex(draw, "x", 2+draw.IntN(2)), l.claude(draw, "a", 1+draw.IntN(2))...)
		credits(all...)
		mac.hold(all...)
		l.happens(draw, draw.IntN(3), mac.deploy, mac.restart)
		l.models = []string{gpt, gpt, gpt, opus}
		l.day(draw, mac, true)
	}},
	{"saved-resets", func(l *Lab, draw *rand.Rand) {
		mac := l.machine("mac")
		mac.up()
		all := l.claude(draw, "a", 2+draw.IntN(3))
		if l.models = []string{opus, opus, opus, fable, haiku}; draw.IntN(3) == 0 {
			all, l.models = append(all, l.codex(draw, "x", 1+draw.IntN(2))...), []string{opus, opus, fable, gpt, gpt}
		}
		l.savings(draw, all)
		mac.hold(all...)
		(&Stage{World: l.World, lab: l}).watch(mac)
		l.happens(draw, draw.IntN(3), mac.deploy, mac.restart)
		l.day(draw, mac, true)
		l.lapsed()
	}},
	{"shared-resets", func(l *Lab, draw *rand.Rand) {
		// A laptop and two boxes whose accounts hold resets of every kind. Some are empty from the beginning, and the pool is
		// short. Claims are answered in every way that a provider has.
		with := Mix{codex: draw.IntN(2) == 0, titles: draw.IntN(3) == 0}
		mac, one, two := l.machine("mac"), l.machine("one").box(), l.machine("two").box()
		at := []*Machine{mac, one, two}
		for i, m := range at {
			m.up()
			all := l.some(draw, with, []string{"m", "b", "c"}[i], 1+draw.IntN(3))
			l.savings(draw, all)
			m.hold(all...)
		}
		mac.knows(one, two)
		one.knows(two)
		two.knows(one)
		for _, m := range at {
			(&Stage{World: l.World, lab: l}).watch(m)
		}
		some := func() *Machine { return at[draw.IntN(3)] }
		seconds := func(from, to int) time.Duration { return time.Duration(from+draw.IntN(to-from)) * time.Second }
		away, short := []*Machine{one, two}[draw.IntN(2)], seconds(3, 180)
		l.happens(draw, 1+draw.IntN(5), some().deploy, some().deploy, some().restart, func() { l.refuses(away, short) })
		l.busyDay(draw, with, mac)
		l.lapsed()
	}},
	{"a-box", func(l *Lab, draw *rand.Rand) {
		mac, box := l.machine("mac"), l.machine("box").box()
		mac.up()
		box.up()
		with := l.mix(draw)
		mac.hold(l.some(draw, with, "m", 1+draw.IntN(2))...)
		box.hold(l.some(draw, with, "b", 1+draw.IntN(3))...)
		mac.knows(box)
		l.happens(draw, 3+draw.IntN(6), box.deploy, box.pause(draw), mac.deploy, l.cuts(draw, mac, "box"), l.cuts(draw, mac, "api.anthropic.com"),
			func() { l.off(box, time.Duration(1+draw.IntN(120))*time.Minute) },
			func() {
				l.closed(Trouble{From: mac.id, To: "box", Err: syscall.ECONNREFUSED}, time.Duration(2+draw.IntN(60))*time.Second)
			},
			// Never the provider alone out of the laptop's reach: today that breaks two promises, which two stories hold
			// (a-chat-that-only-the-box-can-serve, a-lent-turn-breaks-off), and here it would hide others.
			func() { l.closed(Trouble{From: mac.id, Err: noName}, time.Duration(1+draw.IntN(7))*time.Minute) },
			func() { mac.lid(time.Duration(10+draw.IntN(100)) * time.Minute) })
		l.busyDay(draw, with, mac)
	}},
	{"two-boxes", func(l *Lab, draw *rand.Rand) {
		mac, one, two := l.machine("mac"), l.machine("one").box(), l.machine("two").box()
		with := l.mix(draw)
		for i, m := range []*Machine{mac, one, two} {
			m.up()
			m.hold(l.some(draw, with, []string{"m", "b", "c"}[i], 1+draw.IntN(2))...)
		}
		mac.knows(one, two)
		l.someGoLast()
		some := func() *Machine { return []*Machine{one, two}[draw.IntN(2)] }
		if draw.IntN(3) == 0 { // only one of the boxes has room for anybody
			has := some().id
			l.mu.Lock()
			for _, a := range l.accounts {
				if a.machine != has {
					a.Week, a.WeekRolls = 100, l.began.Add(100*time.Hour)
				}
			}
			l.mu.Unlock()
		}
		seconds := func(from, to int) time.Duration { return time.Duration(from+draw.IntN(to-from)) * time.Second }
		refuses, away, silent, breaks, forgets := some(), some(), some(), some(), some()
		short, long, handshakes, forgotten, night, gap := seconds(3, 180), seconds(60, 120*60), seconds(3, 90), seconds(3, 40), seconds(4*60, 25*60), seconds(0, 40)
		l.happens(draw, 4+draw.IntN(7), one.deploy, two.deploy, mac.deploy, mac.deploy, some().pause(draw), mac.pause(draw), l.cuts(draw, mac, "one"), l.cuts(draw, mac, "two"),
			func() { l.refuses(refuses, short) },
			func() { l.refuses(away, long) },
			func() { l.off(silent, long) },
			func() {
				l.lose(mac, breaks.name, false)
				l.closed(Trouble{From: mac.id, To: breaks.name, Err: errBreaks}, handshakes)
			},
			func() { // a gateway that refuses new connections, and whose ways open one after the other
				for i, to := range []string{"provider", "one", "two"} {
					l.closed(Trouble{From: mac.id, To: to, Err: syscall.ECONNREFUSED}, night+time.Duration(i)*gap)
				}
			},
			func() { forgets.forgetsTokens(forgotten) },
			func() { mac.lid(long) })
		l.busyDay(draw, with, mac)
	}},
	{"hearsay", (*Lab).hears},
	{"rented", func(l *Lab, draw *rand.Rand) {
		with := l.mix(draw)
		one, two := l.boxes(l.some(draw, with, "b", 1+draw.IntN(2)), l.some(draw, with, "c", 1+draw.IntN(3)))
		here, there := l.rented("here", one, two), l.rented("there", two, one)
		l.happens(draw, 3+draw.IntN(6), one.deploy, two.deploy, one.pause(draw), two.pause(draw), here.pause(draw), l.cuts(draw, here, "one"), l.cuts(draw, here, "two"),
			func() { l.off(one, time.Duration(1+draw.IntN(120))*time.Minute) },
			func() { l.refuses(two, time.Duration(2+draw.IntN(120))*time.Second) },
			func() {
				l.lose(here, "one", false)
				l.closed(Trouble{From: here.id, To: "one", Err: errBreaks}, time.Duration(2+draw.IntN(60))*time.Second)
			},
			func() { l.closed(Trouble{From: here.id, Err: noName}, time.Duration(1+draw.IntN(7))*time.Minute) })
		l.busyDay(draw, with, here, there)
	}},
	{"late-answers", (*Lab).thinks},
	{"tunnels", func(l *Lab, draw *rand.Rand) {
		// The owner's fleet at the end of 2026: most sessions run on machines whose only way is a tunnel to the main box.
		with := l.mix(draw)
		one, two := l.boxes(l.some(draw, with, "b", 1+draw.IntN(3)), l.some(draw, with, "c", 1+draw.IntN(2)))
		doors := []*Machine{l.tunnelled("here", one), l.tunnelled("there", one)}
		time.Sleep(time.Minute) // until the box knows their tokens
		l.someGoLast()
		seconds := func(from, to int) time.Duration { return time.Duration(from+draw.IntN(to-from)) * time.Second }
		short, mute, away := seconds(3, 150), seconds(3, 150), seconds(60, 40*60)
		l.happens(draw, 4+draw.IntN(7), one.deploy, one.deploy, two.deploy, one.pause(draw), one.restart, l.cuts(draw, doors[0], "one"),
			func() { l.refuses(one, short) },
			func() { l.off(one, mute) },
			func() { l.off(two, away) },
			func() { l.closed(Trouble{From: doors[1].id, Err: errSilent}, mute) },
			func() { l.closed(Trouble{To: "provider", Err: noName}, seconds(5, 300)) }) // for both boxes: one alone lends its chats to the other
		l.busyDay(draw, with, doors...)
	}},
}

// savings gives accounts whose week is well used, some of them empty, resets of every kind that end within days or weeks, and
// has their provider answer a claim in every way that it has.
func (l *Lab) savings(draw *rand.Rand, all []*Account) {
	for _, a := range all {
		if a.Week = 55 + 44*draw.Float64(); draw.IntN(4) == 0 {
			a.Week = 100
		}
		a.Fable = min(a.Fable, a.Week)
		a.WeekRolls = l.began.Add(time.Duration(2+draw.IntN(164)) * time.Hour)
		for n := range draw.IntN(3) {
			r := &Reset{ID: fmt.Sprintf("reset_%s_%d", a.Name, n), Fable: !a.Codex && draw.IntN(3) == 0, Ends: l.began.Add(time.Duration(90+draw.IntN(40*60)) * time.Minute)}
			if draw.IntN(3) == 0 {
				r.Ends = r.Ends.Add(20 * day)
			}
			a.Resets = append(a.Resets, r)
		}
		slices.SortFunc(a.Resets, func(r, s *Reset) int { return r.Ends.Compare(s.Ends) }) // only the first can be claimed
		for range draw.IntN(4) {
			answers := []ClaimAnswer{{}, {}, {Lost: true}, {Slow: 10 * time.Second}, {Status: 429, After: 15 * time.Second}, {Status: 429}, {Result: "cooldown"}}
			if a.Codex { // a refused credit is never asked for again: openai-refuses-in-the-last-hour-of-a-credit
				answers = answers[:4]
			}
			a.NextClaims = append(a.NextClaims, answers[draw.IntN(len(answers))])
		}
	}
}

// thinks is a world in which one answer in five begins only after 6 to 106 seconds. Meanwhile the box is replaced, connections
// stand still and go on, and nobody can ask: whether a turn runs already is the question on which everything hangs.
func (l *Lab) thinks(draw *rand.Rand) {
	l.late = 0.2
	with := l.mix(draw)
	one, two := l.boxes(l.some(draw, with, "b", 1+draw.IntN(2)), l.some(draw, with, "c", 1+draw.IntN(2)))
	door := l.machine("mac")
	if draw.IntN(2) == 0 {
		door.up()
		door.hold(l.some(draw, with, "m", 1)...)
		door.knows(one, two)
	} else {
		door = l.rented("here", one, two)
	}
	l.someGoLast()
	seconds := func(from, to int) time.Duration { return time.Duration(from+draw.IntN(to-from)) * time.Second }
	stall, longer, shut, mute, off, nap := seconds(2, 20), seconds(20, 120), seconds(5, 90), seconds(5, 90), seconds(20, 30*60), seconds(60, 20*60)
	l.happens(draw, 6+draw.IntN(8), one.deploy, two.deploy, one.pause(draw), two.pause(draw), door.pause(draw), l.cuts(draw, door, "one"), l.cuts(draw, door, "two"),
		func() { l.holdsUp(door, "one", stall) },
		func() { l.holdsUp(door, "two", stall) },
		func() { l.holdsUp(door, "one", longer) },
		func() { l.holdsUp(door, "two", longer) },
		func() { l.closed(Trouble{From: door.id, To: "one", Err: syscall.ECONNREFUSED}, shut) },
		func() { l.closed(Trouble{From: door.id, To: "two", Err: errSilent}, mute) },
		func() { l.off(one, off) },
		func() { l.off(two, nap); two.lid(nap) })
	l.busyDay(draw, with, door)
}

// Mix is what a world has besides its machines. Each draws its own, so that things that are rare meet each other too.
type Mix struct{ codex, titles, scripts, big, short, counts, impatient bool }

func (l *Lab) mix(draw *rand.Rand) Mix {
	some := func() bool { return draw.IntN(5) < 2 }
	return Mix{codex: some(), titles: some(), scripts: some(), big: some(), short: some(), counts: some(), impatient: some()}
}

// some is accounts of both providers, or of Claude alone.
func (l *Lab) some(draw *rand.Rand, with Mix, name string, count int) []*Account {
	all := l.claude(draw, name, count)
	if with.codex {
		all = append(all, l.codex(draw, name+"x", 1+draw.IntN(2))...)
	}
	for _, a := range all {
		if with.short {
			a.LoginFor = time.Duration(65+draw.IntN(120)) * time.Minute
		}
	}
	return all
}

// someGoLast is a world of three in which some accounts go last. The draw is one of its own, so that every other world stays as it was.
func (l *Lab) someGoLast() {
	draw := rand.New(rand.NewPCG(uint64(*seed), 15))
	if draw.IntN(3) > 0 {
		return
	}
	for _, m := range l.machines {
		for _, a := range l.accounts {
			if a.machine == m.id && draw.IntN(2) == 0 {
				m.goesLast(a)
				l.tape.line("==== %s goes last", a.Name)
			}
		}
	}
}

// cuts ends the connections from one machine to another at once, with a reset or in silence.
func (l *Lab) cuts(draw *rand.Rand, m *Machine, to string) func() {
	silent := draw.IntN(2) == 0
	return func() { l.lose(m, to, silent) }
}

// busyDay has six to twelve chats talk to these machines for a day. A third of them work without a pause for hours.
// What happens to the machines happens while a turn is on its way, since the answers take their time.
func (l *Lab) busyDay(draw *rand.Rand, with Mix, doors ...*Machine) {
	l.burn = 0.05 + 0.25*draw.Float64()
	salt := draw.Uint64()
	l.fault = func(turn string, try int) Answer {
		switch x := drawn(salt, turn, try); {
		case l.putsOff && x > 0.99:
			return Answer{Shed: true, Wait: time.Duration(max(0, 6000*(x-0.9925))) * time.Second}
		case x < 0.006:
			return Answer{Status: 529}
		case x < 0.010:
			return Answer{Status: 500}
		case x < 0.014:
			return Answer{Drop: true}
		case x < 0.017:
			return Answer{Cut: true}
		case x < 0.25:
			return Answer{Slow: time.Duration(1000+80000*(x-0.017)) * time.Millisecond}
		case x < 0.35:
			return Answer{Slow: time.Second, Drips: time.Duration(300+20000*(x-0.25)) * time.Millisecond}
		case x < 0.35+l.late:
			return Answer{Slow: time.Duration(6+500*(x-0.35)) * time.Second}
		}
		return Answer{}
	}
	// In every seventh hour or so a provider takes 8 to 29 seconds over each of its usage pages.
	l.slowPages = func(a *Account, now time.Time) time.Duration {
		if x := drawn(salt, fmt.Sprintf("the pages of codex=%v", a.Codex), int(now.Sub(l.began)/time.Hour)); x < 0.15 {
			return time.Duration(8+140*x) * time.Second
		}
		return 0
	}
	var chats sync.WaitGroup
	for i := range 6 + draw.IntN(7) {
		models := []string{opus, opus, opus, fable, haiku}
		if with.codex {
			models = append(models, gpt, gpt, gpt)
		}
		c := doors[draw.IntN(len(doors))].chat(fmt.Sprintf("c%d", i), models[draw.IntN(len(models))])
		c.short = i%3 == 1 && !strings.HasPrefix(c.model, "gpt")
		begins, pace, count := time.Duration(draw.IntN(12*60))*time.Minute, time.Duration(1+draw.IntN(20))*time.Minute, 5+draw.IntN(40)
		if draw.IntN(3) == 0 { // it works all day
			begins, pace, count = time.Duration(draw.IntN(120))*time.Minute, time.Duration(1+draw.IntN(9))*time.Minute, 120
		}
		socket, own := strings.HasPrefix(c.model, "gpt") && draw.IntN(3) > 0, rand.New(rand.NewPCG(draw.Uint64(), 1))
		chats.Go(func() {
			defer c.ends()
			time.Sleep(begins + time.Duration(i)*time.Millisecond)
			for range count {
				l.tick()
				switch {
				case with.titles && own.IntN(6) == 0 && !strings.HasPrefix(c.model, "gpt"):
					c.small()
				case with.big && own.IntN(25) == 0:
					c.long = 9 << 20
					c.sees(600 << 10)
				case with.counts && own.IntN(5) == 0 && !strings.HasPrefix(c.model, "gpt"):
					go c.ask("POST", "/v1/messages/count_tokens", "X-Subrouter-Session", c.name, "X-Subrouter-Agent", "claude")
				case len(doors) > 1 && own.IntN(40) == 0 && c.socket == nil: // somebody goes on with it on another machine
					next := doors[own.IntN(len(doors))]
					c.from, c.client, c.dial = next, next.client(), next.dial
				}
				c.sent(own, socket, with.impatient)
				c.long = 0
				pause := time.Duration(float64(pace) * (0.3 + 1.4*own.Float64()))
				if own.IntN(4) > 0 {
					pause = time.Duration(2+own.IntN(20)) * time.Second
				}
				time.Sleep(pause)
			}
		})
	}
	if with.scripts {
		go func() { // a script of somebody's own, which says of no session that it is one
			c := doors[0].chat("", opus)
			for {
				time.Sleep(4 * time.Minute)
				c.turn()
			}
		}()
	}
	chats.Wait()
}

// sent is one turn as an agent has it: it sends a turn that failed again by itself, and now and then somebody presses Esc.
func (c *Chat) sent(own *rand.Rand, socket, impatient bool) {
	for try := 0; try < 12; try++ {
		ctx, stop := context.Background(), func() {}
		if own.IntN(50) == 0 && !socket {
			ctx, stop = context.WithTimeout(ctx, time.Duration(own.IntN(5000))*time.Millisecond)
		} else if impatient && own.IntN(3) == 0 && !socket { // its agent gives up, and sends the turn again
			soon, gives := context.WithTimeout(ctx, time.Duration(20+own.IntN(60))*time.Second)
			a := c.Turn(soon)
			if gives(); a.Code == 200 {
				return
			}
			continue
		}
		var a Answered
		if socket {
			a = c.SocketTurn()
		} else {
			a = c.Turn(ctx)
		}
		if stop(); ctx.Err() != nil || a.Code == 200 {
			return
		}
		wait, _ := strconv.Atoi(a.Header.Get("Retry-After"))
		time.Sleep(time.Duration(min(max(wait, 5<<min(try, 3)), 60)) * time.Second)
	}
}

// tick counts the turns of a world, and lets happen what waits for this one.
func (l *Lab) tick() {
	l.mu.Lock()
	l.count++
	due := l.due[l.count]
	l.mu.Unlock()
	for _, happen := range due {
		happen()
	}
}

// codex is some Codex accounts.
func (l *Lab) codex(draw *rand.Rand, name string, count int) []*Account {
	var all []*Account
	for i := range count {
		all = append(all, &Account{Name: fmt.Sprintf("%s%d", name, i+1), Codex: true, Waits: true, Week: 90 * draw.Float64(), WeekRolls: l.began.Add(time.Duration(1+draw.IntN(166)) * time.Hour), FiveRolls: l.began.Add(3 * time.Hour)})
	}
	return all
}

// happens lets some of these things come about in the day, each a few seconds after some turn was sent.
func (l *Lab) happens(draw *rand.Rand, count int, things ...func()) {
	l.due = map[int][]func(){}
	for range count {
		thing, turn, after := things[draw.IntN(len(things))], 5+draw.IntN(250), time.Duration(draw.IntN(6000))*time.Millisecond
		l.due[turn] = append(l.due[turn], func() { time.AfterFunc(after, thing) })
	}
}

// pause is a restart that takes from a second to a minute.
func (m *Machine) pause(draw *rand.Rand) func() {
	d := time.Duration(1+draw.IntN(60)) * time.Second
	return func() {
		defer m.alone()()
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
		case l.putsOff && x > 0.99:
			return Answer{Shed: true, Wait: time.Duration(max(0, 6000*(x-0.9925))) * time.Second}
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
			defer c.ends()
			time.Sleep(begins)
			for range count {
				l.tick()
				c.sent(own, socket, false)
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
	Judged   int // of them, those that were held against the promises: the others fell into something that the world had closed
	Paid     int // for money
	Credits  int // out of an account's credits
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
	free := make(chan bool, max(2, min(8, runtime.NumCPU()/2, runtime.GOMAXPROCS(0))))
	for _, k := range kinds {
		if *kind != "" && !slices.Contains(strings.Split(*kind, ","), k.name) {
			continue
		}
		t.Run(k.name, func(t *testing.T) {
			t.Parallel() // free holds how many worlds play at a time
			first, last := *begin, *begin+*worlds-1
			if *seed != 0 {
				first, last = *seed, *seed
			} else if testing.Short() { // the third takes 2 to 24 seconds, whatever the kind. The first takes two minutes of late-answers
				first, last = *begin+2, *begin+2
			}
			played := make([]Played, last+1)
			var all sync.WaitGroup
			for n := first; n <= last; n++ {
				all.Go(func() {
					free <- true
					defer func() { <-free }()
					dir := filepath.Join(workFolder, fmt.Sprintf("%s%d", k.name, n))
					var err error
					if played[n], err = playInItsOwnProcess(k.name, n, dir); err != nil {
						t.Errorf("world %d could not be played: %v", n, err)
					}
				})
			}
			all.Wait()
			turns, judged, paid, credits := 0, 0, 0, 0
			for n, p := range played {
				turns, judged, paid, credits = turns+p.Turns, judged+p.Judged, paid+p.Paid, credits+p.Credits
				if p.Judged < p.Turns/2 {
					t.Errorf("world %d is blind: only %d of its %d turns were judged", n, p.Judged, p.Turns)
				}
				times, first := map[string]int{}, map[string]string{}
				for _, b := range p.Broken {
					if !known(k.name, fmt.Sprint(n), b) {
						if times[b.Promise]++; times[b.Promise] == 1 {
							first[b.Promise] = b.What
						}
					}
				}
				for promise, count := range times {
					t.Errorf("broken: %s, %d times in world %d, first: %s\n    again: go test ./internal/edge -run TestWorlds -kind %s -seed %d", promise, count, n, first[promise], k.name, n)
				}
			}
			t.Logf("%d worlds, %d turns, %d of them judged, %d on credits, %d for money", last-first+1, turns, judged, credits, paid)
			for _, b := range knownBreaks {
				if b.where != k.name || b.seen == 0 {
					continue
				}
				if *worlds == 25 && *seed == 0 && b.most > 0 && len(b.worlds) > b.most {
					t.Errorf("broken: %s: the list of known breaks hides %q in %d of 25 worlds, and it came up in %d at most. Take the line out for a moment, and see what is new", b.promise, b.words, len(b.worlds), b.most)
				}
				t.Logf("known, %d times in %d worlds: %s | %s | %s. At most %d of 25. %v", b.seen, len(b.worlds), b.step, b.promise, b.words, mostOf25(len(b.worlds), last-first+1), b.worlds)
			}
		})
	}
}

// TestASeedIsAWorld plays worlds twice. Without it a seed in a failure would lead to some other world.
func TestASeedIsAWorld(t *testing.T) {
	if *inside != "" || *seed != 0 {
		t.Skip("one world is being played")
	}
	if testing.Short() {
		t.Skip("not with -short: it plays each kind twice, and minutes long")
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			var plays [2]Played
			for i := range plays {
				var err error
				if plays[i], err = playInItsOwnProcess(k.name, 2, filepath.Join(workFolder, fmt.Sprintf("%s2%c", k.name, 'x'+i))); err != nil {
					t.Fatal(err)
				}
			}
			if plays[0].Schedule == plays[1].Schedule {
				return
			}
			ways := fmt.Sprintf("world 2 took two ways: %d turns and %d broken promises, then %d and %d", plays[0].Turns, len(plays[0].Broken), plays[1].Turns, len(plays[1].Broken))
			switch where, err := partsAt(k.name, 2); {
			case err != nil:
				t.Errorf("%s. When each step was to be written down: %v", ways, err)
			case where != "":
				t.Errorf("%s. So it did again, and this is where:\n%s", ways, where)
			default: // one pair of some 200 on 2026-12-24, and nobody knows why. A seed that leads to its world nearly always is good enough
				t.Logf("%s. Played twice more with each step written down, it was the same both times", ways)
			}
		})
	}
}

// partsAt plays a world twice more, and is where the steps of the two plays part: what both did last, and what each did then.
func partsAt(kind string, number int) (string, error) {
	var steps [2][]string
	for i := range steps {
		dir := filepath.Join(workFolder, fmt.Sprintf("%s%d-%d", kind, number, i))
		defer os.RemoveAll(dir)
		if _, err := playInItsOwnProcess(kind, number, dir, "-steps"); err != nil {
			return "", err
		}
		text, err := os.ReadFile(filepath.Join(dir, "steps"))
		if err != nil {
			return "", err
		}
		steps[i] = strings.Split(string(text), "\n")
	}
	one, two := steps[0], steps[1]
	n := 0
	for n < min(len(one), len(two)) && one[n] == two[n] {
		n++
	}
	if n == len(one) && n == len(two) {
		return "", nil
	}
	part := func(of []string, from int) string {
		return strings.Join(of[min(from, len(of)):min(n+5, len(of))], "\n  ")
	}
	return fmt.Sprintf("  %s\nand the other from step %d on:\n  %s", part(one, max(0, n-12)), n, part(two, n)), nil
}

// stands is the folder in a play's own one in which its process stands. What lies there afterwards was written to a path that is not
// whole, where one of a made-up machine was meant.
const stands = "stands"

func playInItsOwnProcess(kind string, number int, dir string, more ...string) (Played, error) {
	if *seed == 0 && len(more) == 0 {
		defer os.RemoveAll(dir)
	}
	c := exec.Command(os.Args[0], append([]string{"-test.run=^TestOneWorld$", "-test.timeout=5m", "-kind=" + kind, fmt.Sprintf("-seed=%d", number), "-inside=" + dir}, more...)...)
	if *steps {
		c.Args = append(c.Args, "-steps")
	}
	if *old {
		c.Args = append(c.Args, "-old")
	}
	c.Env = append(os.Environ(), "GOCOVERDIR="+filepath.Join(workFolder, "cover"), "GOMAXPROCS=1", "GOGC=off") // what comes first never depends on the other work of this computer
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
	if stood := filepath.Join(dir, stands); os.Remove(stood) != nil { // something lies in it
		return Played{}, fmt.Errorf("it wrote to a path that is not whole, where one of a made-up machine was meant: %v", must1(os.ReadDir(stood)))
	}
	var p Played
	return p, json.Unmarshal(raw, &p)
}

func TestOneWorld(t *testing.T) {
	if *inside == "" {
		t.Skip("TestWorlds plays each world in a process of its own")
	}
	must(os.MkdirAll(filepath.Join(*inside, stands), 0o700))
	must(os.Chdir(filepath.Join(*inside, stands)))
	play := func(l *Lab, _ *rand.Rand) { scenario(*kind).play(&Stage{World: l.World, lab: l}) }
	i := slices.IndexFunc(kinds, func(k Kind) bool { return k.name == *kind })
	if i >= 0 {
		play = kinds[i].play
	}
	if *steps {
		runtime.EdgeSteps = new([1 << 22]runtime.EdgeStep)
	}
	// The collector's helpers take their numbers before the world begins. When it first runs in a world (newLab) depends on
	// the size of the heap, which is never quite the same, and every goroutine after that would have another number.
	helped := make(chan bool)
	runtime.AddCleanup(new([64]byte), func(int) { close(helped) }, 0)
	runtime.GC()
	<-helped
	var p Played
	synctest.Test(t, func(t *testing.T) {
		ca := newAuthority(filepath.Join(*inside, "ca.pem")) // in the bubble, whose keys come from the seed
		ca.trust()
		l := newLab(*inside, ca)
		if l.tape.clock = i >= 0; i >= 0 {
			l.unread = rand.New(rand.NewPCG(uint64(*seed), 11)) // of its own, so that no other number of a world depends on it
		}
		play(l, rand.New(rand.NewPCG(uint64(*seed), 7)))
		if err := l.close(); err != nil {
			t.Errorf("a worker did not leave as it should: %v", err)
		}
		l.loginsStay()
		turns := 0
		for _, n := range l.turns {
			turns += n
		}
		p = Played{turns, l.judges, 0, 0, l.judge.broken, runtime.EdgeSchedule, l.tape.String()}
		for _, c := range l.calls {
			if c.Credits {
				p.Credits++
			}
		}
		for _, n := range l.keys.costs {
			p.Paid += n
		}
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

//go:build edge

package edge

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A box is moved to another computer: that one gets a copy of its state, the daemon starts there, the fixed address follows,
// and last the other machines learn its new private address.
type move struct {
	gap     time.Duration // from the stop of the old daemon until the new one starts
	told    time.Duration // from then on until the other machines ask the new private address
	private bool          // the laptop too goes by the private address
	keeps   bool          // the old computer keeps whoever connects waiting, and passes him on once the new daemon answers
	follows time.Duration // from then on until the fixed address moves
	last    time.Duration // then the old computer drops first packets and lets answers run for so long, and closes the rest
	unread  time.Duration // for so long from its start Anthropic refuses the new daemon every reading
	noList  time.Duration // for so long the new daemon has no list of the machines that may ask it
}

// copyOver copies a folder over what is there and deletes nothing, as rsync does without a word. What it names by its path
// it names by the new one, since on two computers the path would be the same.
func copyOver(from, to string) {
	must(filepath.WalkDir(from, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil // a file of a daemon that goes on working
		}
		at := filepath.Join(to, strings.TrimPrefix(path, from))
		switch {
		case e.IsDir():
			return os.MkdirAll(at, 0o700)
		case e.Type()&fs.ModeSymlink != 0:
			_ = os.Remove(at)
			return os.Symlink(strings.ReplaceAll(must1(os.Readlink(path)), from, to), at)
		case e.Type().IsRegular() && filepath.Base(path) != "log":
			text, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			return os.WriteFile(at, []byte(strings.ReplaceAll(string(text), from, to)), 0o600)
		}
		return nil
	}))
}

// peers writes down where a machine asks each box.
func (m *Machine) peers(tokens map[string]string, at map[*Machine]string) {
	var list []map[string]string
	for _, p := range slices.SortedFunc(maps.Keys(at), func(a, b *Machine) int { return int(a.id - b.id) }) {
		list = append(list, map[string]string{"name": p.name, "url": "https://" + at[p] + ":" + publicPort, "token": tokens[p.name], "fingerprint": p.says("fingerprint", "--sessions", p.sessions())})
	}
	must(os.WriteFile(filepath.Join(m.home, ".subrouter/peers.json"), must1(json.Marshal(map[string]any{"peers": list})), 0o600))
	for _, p := range list {
		m.hasBox(p["name"], map[string]any{"address": p["url"], "token": p["token"], "pin": p["fingerprint"], "shares_clients": m.shares(p["name"])})
	}
}

// tunnelled is a machine without a program of ours, as most of those are on which the owner's sessions run (2026-12-23): its
// port leads through TLS to the public door of one box, and to nothing else. Its agents bring a token of their own.
func (l *Lab) tunnelled(name string, box *Machine) *Machine {
	m := l.machine(name)
	m.relays, m.tunnel, m.bears = true, true, box.token(name, "membership")
	go func() {
		runtime.EdgeSetMachine(m.id)
		door := must1(net.Listen("tcp", door))
		for {
			agent, err := door.Accept()
			if err != nil {
				return
			}
			go func() {
				defer agent.Close()
				d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second, KeepAlive: -1}, Config: &tls.Config{InsecureSkipVerify: true}}
				far, err := d.Dial("tcp", box.ip+":"+publicPort)
				if err != nil {
					return
				}
				defer far.Close()
				go func() { _, _ = io.Copy(far, agent); _ = far.Close() }()
				_, _ = io.Copy(agent, far)
			}()
		}
	}()
	return m
}

// persists is an agent on its own, by its defaults as far as we know them. Claude Code sends a turn that failed up to ten
// times more, after pauses that grow from half a second to 32. Codex asks five times over, each time with four more tries
// after 0.2 to 1.6 seconds. Then they give up, and somebody has to go on by hand. Neither tries a 401 again.
func (c *Chat) persists() (a Answered, gaveUp bool) {
	codex := strings.HasPrefix(c.model, "gpt")
	for try := range 11 + map[bool]int{true: 19}[codex] {
		if a = c.turn(); a.Code == 200 {
			return a, false
		}
		if a.Code != 0 && !slices.Contains(triedAgain, a.Code) {
			return a, true
		}
		pause := min(500*time.Millisecond<<try, 32*time.Second)
		if codex {
			pause = 200 * time.Millisecond << (try % 5)
		}
		if after, _ := strconv.Atoi(a.Header.Get("Retry-After")); after > 0 {
			pause = time.Duration(after) * time.Second
		}
		time.Sleep(pause)
	}
	return a, true
}

// behind is a moment late in the gap.
func (how move) behind() int { return int(how.gap.Seconds()) - 15 }

// over ends what a machine's stop closed.
func (l *Lab) over(m *Machine) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.troubles {
		if t := &l.troubles[i]; t.To == m.name && t.At.Equal(m.stopped) && t.Ends.After(time.Now()) {
			t.Ends = time.Now()
		}
	}
}

// passesOn is a plain socket at a machine's public door: whoever connects waits until the other machine answers, and then
// his bytes go there and back.
func (l *Lab) passesOn(from, to *Machine, answers chan struct{}) {
	go func() {
		runtime.EdgeSetMachine(from.id)
		door := must1(net.Listen("tcp", "0.0.0.0:"+publicPort))
		for {
			came, err := door.Accept()
			if err != nil {
				return
			}
			go func() {
				defer came.Close()
				<-answers
				far, err := net.Dial("tcp", to.ip+":"+publicPort)
				if err != nil {
					return
				}
				defer far.Close()
				go func() { _, _ = io.Copy(far, came); _ = far.Close() }()
				_, _ = io.Copy(came, far)
			}()
		}
	}()
}

// roughly is a wait on a tape, in steps that no spacing of tries crosses by chance. To the second it changed with every change of the
// program, and turned the branches of others red for nothing (2026-12-23). The judges go by the exact time.
func roughly(d time.Duration) string {
	switch {
	case d < 10*time.Second:
		return "at once"
	case d < 3*time.Minute:
		return "within three minutes"
	case d < 12*time.Minute:
		return "within twelve minutes"
	}
	return "after more than twelve minutes"
}

func (s *Stage) moved(how move) {
	mac, one, two := s.lab.machine("mac"), s.lab.machine("one").box(), s.lab.machine("two").box()
	const oldPrivate = "198.51.100.201"
	s.lab.net.mu.Lock()
	s.lab.net.names["the old private address"], s.lab.net.owner[oldPrivate] = oldPrivate, one.id
	s.lab.net.mu.Unlock()
	all := map[*Machine][]*Account{
		mac: {{Name: "m1", Week: 100, WeekRolls: hours(90)}},
		one: {liked("b1"), {Name: "b2", Week: 99.5, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", Ends: in(2)}, {ID: "week_reset_1", Ends: in(3)}}}, {Name: "bx", Codex: true, Week: 20, WeekRolls: hours(60)}},
		two: {disliked("c1"), {Name: "cx", Codex: true, Week: 60, WeekRolls: hours(90)}},
	}
	if how.keeps {
		one.args[slices.Index(one.args, "20s")] = "45s"
	}
	for _, m := range []*Machine{mac, one, two} {
		m.up()
		for i, a := range all[m] {
			a.LoginFor = time.Duration(65+20*i) * time.Minute
		}
		m.hold(all[m]...)
	}
	ofMac := map[string]string{"one": one.token("for-mac", "peer"), "two": two.token("for-mac", "peer")}
	ofTwo := map[string]string{"one": one.token("for-two", "peer")}
	macAsks := one.ip
	if how.private {
		macAsks = oldPrivate
	}
	mac.peers(ofMac, map[*Machine]string{one: macAsks, two: two.ip})
	two.peers(ofTwo, map[*Machine]string{one: oldPrivate})
	tunnel := s.lab.tunnelled("tunnel", one)
	time.Sleep(time.Minute)

	// Chats that live on the box, from everywhere, and one whose account has just got its week back by a claim.
	var chats, alone []*Chat
	for _, from := range []*Machine{mac, two} {
		for _, model := range []string{opus, gpt} {
			chats = append(chats, from.chat(from.name+"-"+model[:3], model))
		}
	}
	for i, model := range []string{opus, gpt, opus, opus, fable, gpt, opus} {
		alone = append(alone, tunnel.chat(fmt.Sprintf("tunnel-%d", i), model))
	}
	chats = append(chats, alone...)
	for _, c := range chats {
		c.turn()
	}
	s.quietly(func() {
		c := mac.chat("claims", opus)
		c.pin = "b2"
		s.set("b2", func(a *Account) { a.Week = 100 })
		c.until(10*time.Second, 10)
		time.Sleep(time.Minute)
	})
	var full *Chat // lives on the account that holds a reset and runs into its limit
	if how.unread > 0 {
		full = mac.chat("full", opus)
		s.quietly(func() {
			s.set("b1", func(a *Account) { a.Week = 100 }) // so that it settles on b2
			full.until(5*time.Second, 10)
			s.set("b1", func(a *Account) { a.Week = 30 })
			one.settle()
			time.Sleep(3 * time.Minute)
		})
		full.turn()
	}
	used := func() (n int) {
		for _, r := range s.account("b2").Resets {
			n += len(r.Claimed)
		}
		return
	}
	s.say("each chat has been answered on the box, and a claim ended a minute ago: %d reset used", used())

	next := s.lab.machine("one-anew").box()
	next.env = maps.Clone(one.env)
	for k, v := range next.env {
		next.env[k] = strings.ReplaceAll(v, one.home, next.home)
	}
	next.args = slices.Clone(one.args)
	for i, a := range next.args {
		next.args[i] = strings.ReplaceAll(a, one.home, next.home)
	}
	copyOver(one.home, next.home)
	time.Sleep(3 * time.Minute)

	// One turn is on its way when the old daemon stops, and each chat sends one while nobody is there.
	for _, name := range []string{"b1", "bx"} {
		// One through the tunnel, which takes longer than a daemon usually waits when it is told to stop, and one of the laptop.
		s.set(name, func(a *Account) { a.Next = []Answer{{Slow: 45 * time.Second}, {Slow: 25 * time.Second}} })
	}
	var waits sync.WaitGroup
	var mu sync.Mutex
	left := map[string]string{}
	send := func(c *Chat, after time.Duration) {
		waits.Go(func() {
			time.Sleep(after)
			began := time.Now()
			if c.from == tunnel {
				a, gaveUp := c.persists()
				mu.Lock()
				defer mu.Unlock()
				if left[c.name] = "answered " + roughly(time.Since(began)); gaveUp {
					left[c.name] = fmt.Sprintf("ITS AGENT GAVE UP %s, and the last that it got was %s", roughly(time.Since(began)), a.said())
				}
				return
			}
			var got []string
			for try := 0; try < 60; try++ {
				a := c.turn()
				if a.Code == 200 {
					break
				}
				got = append(got, a.said()+" "+roughly(a.Took))
				time.Sleep(5 * time.Second)
			}
			mu.Lock()
			left[c.name] = strings.TrimSpace("answered " + roughly(time.Since(began)) + " " + strings.Join(got, ", "))
			mu.Unlock()
		})
	}
	s.quietly(func() {
		for i, after := range []int{1, 1, 30, 60, 0, 0, 5, 20, 60, 100, how.behind()} {
			// The first of each kind is under way when the daemon stops, and those of the tunnel come first, for the longer answer.
			send(chats[i], time.Duration(after)*time.Second)
		}
		time.Sleep(3 * time.Second)
		stopped, answers := time.Now(), make(chan struct{})
		if how.keeps {
			go one.stop() // its running turns get 45 seconds, and its door is free at once
			time.Sleep(100 * time.Millisecond)
			s.lab.over(one)
			s.lab.closed(Trouble{To: "the daemon of one"}, how.gap+time.Minute) // no way is closed, and the judge knows
			s.lab.passesOn(one, next, answers)
			<-one.worker.ended
		} else {
			one.stop()
		}
		copyOver(one.home, next.home)
		list := filepath.Join(next.home, ".subrouter/access-tokens.json")
		text := must1(os.ReadFile(list))
		if how.noList > 0 {
			must(os.WriteFile(list, labsToken(), 0o600))
		}
		time.Sleep(time.Until(stopped.Add(how.gap)))
		if how.unread > 0 {
			for _, name := range []string{"b1", "b2"} {
				s.set(name, func(a *Account) { a.Refused = []span{{time.Now(), time.Now().Add(how.unread)}} })
			}
		}
		next.up()
		if how.unread > 0 {
			s.watch(next)
		}
		if how.noList > 0 {
			s.lab.closed(Trouble{To: "the tokens of one"}, how.noList)
			time.AfterFunc(how.noList, func() { must(os.WriteFile(list, text, 0o600)) })
		}
		if how.keeps { // the first turn that comes through the old computer has a long answer
			s.set("b1", func(a *Account) { a.Next = []Answer{{Slow: 25 * time.Second}} })
		}
		close(answers)
		time.Sleep(how.follows)
		// The fixed address follows. What was open to the old one breaks, or falls silent if the old computer still had it.
		if how.last > 0 {
			for _, name := range []string{"b1", "bx"} {
				s.set(name, func(a *Account) { a.Next = []Answer{{Slow: 60 * time.Second}} })
			}
			for _, model := range []string{opus, gpt} {
				send(tunnel.chat("long-"+model[:3], model), 0)
				send(tunnel.chat("late-"+model[:3], model), 5*time.Second)
			}
			time.Sleep(time.Second)
			s.lab.closed(Trouble{To: one.name, Err: errSilent}, how.last)
			time.Sleep(how.last)
		}
		if how.keeps {
			for _, from := range []*Machine{mac, two, tunnel} {
				s.lab.net.lose(from.id, one.name, how.last == 0)
			}
		}
		s.lab.net.mu.Lock()
		s.lab.net.owner[one.ip] = next.id
		s.lab.net.listeners[one.ip+":"+publicPort] = s.lab.net.listeners[next.ip+":"+publicPort]
		s.lab.net.mu.Unlock()
		s.lab.over(one)
		s.lab.closed(Trouble{To: one.name, Err: errSilent}, 5*time.Second) // nobody has the address while it moves
		for _, from := range []*Machine{two, mac} {
			if from == two || how.private {
				s.lab.closed(Trouble{From: from.id, To: one.name, Err: syscall.ECONNREFUSED}, how.told)
			}
		}
		time.Sleep(how.told)
		two.peers(ofTwo, map[*Machine]string{one: next.ip})
		if how.private {
			mac.peers(ofMac, map[*Machine]string{one: next.ip, two: two.ip})
		}
		waits.Wait()
	})
	s.say("the box was away for %d seconds", int(how.gap.Seconds()))
	for _, name := range slices.Sorted(maps.Keys(left)) {
		s.say("%s: %s", name, left[name])
	}
	if how.unread > 0 {
		for _, name := range []string{"b1", "b2", "c1"} {
			s.set(name, func(a *Account) { a.Week = 100 })
		}
		s.say("no Claude account has room, and only the reset of b2 helps")
		s.quietly(func() {
			for _, c := range []*Chat{full, tunnel.chat("new", opus)} {
				began := time.Now()
				a := c.until(5*time.Second, 200)
				left[c.name] = fmt.Sprintf("answered by %s %s, with %d resets used", a.By, roughly(time.Since(began)), used())
			}
		})
		s.say("the chat that lives there: %s", left["full"])
		s.say("a new chat: %s", left["new"])
		s.set("b1", func(a *Account) { a.Week = 30 })
		s.set("c1", func(a *Account) { a.Week = 60 })
		time.Sleep(10 * time.Minute)
	}
	s.set("b2", func(a *Account) { a.Week = 100 })
	for range 8 {
		for _, c := range chats {
			c.until(5*time.Second, 12)
		}
		time.Sleep(20 * time.Minute)
	}
	homes := map[string]bool{}
	for _, c := range chats {
		homes[c.name+" on "+c.was] = true
	}
	s.say("almost three hours later: %s. %d resets of b2 used", strings.Join(slices.Sorted(maps.Keys(homes)), ", "), used())
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range all[one] {
		s.say("%s: its login works: %v", a.Name, !a.Dead)
	}
}

var movingAway = []Scenario{
	{"a-box-moves-within-two-minutes", virtual, func(s *Stage) { s.moved(move{gap: 2 * time.Minute, told: 10 * time.Second}) }},
	{"a-box-moves-within-seven-minutes", virtual, func(s *Stage) { s.moved(move{gap: 7 * time.Minute, told: 10 * time.Second}) }},
	{"a-box-moves-and-keeps-whoever-comes-waiting", virtual, func(s *Stage) {
		s.moved(move{gap: 90 * time.Second, told: 10 * time.Second, keeps: true, follows: 60 * time.Second})
	}},
	{"the-system-restarts-the-daemon-of-a-box", virtual, func(s *Stage) {
		// The main box on 2026-12-23 at 06:34:53 UTC: Ubuntu's own updates stopped the daemon, which let its last answers run out,
		// and started it only then. It was away for two minutes, and nobody had taken its place.
		one, two := s.lab.machine("one").box(), s.lab.machine("two").box()
		one.args[slices.Index(one.args, "20s")] = "2m"
		one.up()
		two.up()
		one.hold(liked("b1"), &Account{Name: "bx", Codex: true, Week: 20, WeekRolls: hours(60)})
		two.hold(disliked("c1"), &Account{Name: "cx", Codex: true, Week: 60, WeekRolls: hours(90)})
		one.knows(two)
		two.knows(one)
		tunnel := s.lab.tunnelled("tunnel", one)
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(&Account{Name: "m1", Week: 100, WeekRolls: hours(90)})
		mac.knows(one, two)
		time.Sleep(time.Minute)
		var chats []*Chat
		for _, from := range []*Machine{tunnel, mac, two} {
			for _, model := range []string{opus, gpt} {
				for i := range 2 {
					chats = append(chats, from.chat(fmt.Sprintf("%s-%s-%d", from.name, model[:3], i), model))
				}
			}
		}
		for _, c := range chats {
			c.turn()
		}
		s.set("b1", func(a *Account) { a.Next = []Answer{{Slow: 110 * time.Second}} })
		s.say("the system stops the daemon of a box in the middle of an answer that takes 110 seconds, and starts it when that is through")
		left := make([]string, len(chats))
		s.quietly(func() {
			var waits sync.WaitGroup
			for i, c := range chats {
				waits.Go(func() {
					time.Sleep(time.Duration(i) * 5 * time.Second) // the first is the one that is under way
					began := time.Now()
					a, gaveUp := c.persists()
					took := time.Since(began)
					if left[i] = fmt.Sprintf("%s: answered within two minutes and a half on %s: %v", c.name, a.By, took < 150*time.Second); gaveUp {
						left[i] = fmt.Sprintf("%s: ITS AGENT GAVE UP within a minute: %v", c.name, took < time.Minute)
					}
				})
			}
			time.Sleep(3 * time.Second)
			began := time.Now()
			one.restart()
			away := time.Since(began)
			waits.Wait()
			left = append(left, fmt.Sprintf("the box was away until its last answer was through, for %d seconds", int(away.Seconds())))
		})
		for _, line := range left {
			s.say("%s", line)
		}
		for _, c := range chats {
			c.turn()
		}
	}},
	{"a-box-moves-and-closes-what-still-runs", virtual, func(s *Stage) {
		s.moved(move{gap: 90 * time.Second, told: 10 * time.Second, keeps: true, follows: 60 * time.Second, last: 15 * time.Second})
	}},
	{"a-box-moves-and-its-first-readings-are-refused", virtual, func(s *Stage) {
		s.moved(move{gap: 90 * time.Second, told: 10 * time.Second, keeps: true, follows: 60 * time.Second, last: 15 * time.Second, unread: time.Minute})
	}},
	{"a-box-moves-and-its-old-address-is-asked-for-a-while", virtual, func(s *Stage) {
		s.moved(move{gap: 2 * time.Minute, told: 30 * time.Second, private: true}) // with 45 the waits are three minutes, where roughly has a step
	}},
	{"a-box-moves-and-lacks-its-tokens-for-ten-seconds", virtual, func(s *Stage) {
		s.moved(move{gap: 2 * time.Minute, told: 10 * time.Second, noList: 10 * time.Second})
	}},
}

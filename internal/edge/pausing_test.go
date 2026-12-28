//go:build edge

package edge

import (
	"encoding/json"
	"strings"
	"time"
)

// crossed is how many bytes machines send each other while something plays.
func (s *Stage) crossed(play func()) int64 {
	n := s.lab.net
	n.mu.Lock()
	before := n.between
	n.mu.Unlock()
	play()
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.between - before
}

// thin is a laptop on the line of a hotel, which carries 0.7 MB in a second, and a box whose account every chat likes best.
func (s *Stage) thin() (mac, box *Machine) { return s.thinBetween(0, 0) }

// thinBetween has each of the two on a version of its own. A second pair has other names.
func (s *Stage) thinBetween(versionOfMac, versionOfBox int) (mac, box *Machine) {
	too := strings.Repeat("-too", len(s.lab.machines)/2)
	name := func(of string) string { return of + too }
	mac = s.lab.machine(name("mac")).goes(versionOfMac)
	box = s.lab.machine(name("box")).goes(versionOfBox).box()
	s.lab.closed(Trouble{From: mac.id, To: box.name, Slow: 1400 * time.Microsecond}, 100*time.Hour)
	mac.up()
	box.up()
	mac.hold(disliked(name("m1")))
	box.hold(liked(name("b1")))
	mac.knows(box)
	return mac, box
}

// goesAgain sends the whole chat, and says how much of it crossed and how long that took.
func (s *Stage) goesAgain(c *Chat, what string, most int64) {
	var a Answered
	n := s.crossed(func() { a = c.turn() })
	good := a.Code == 200 && n <= most && a.Took < time.Duration(2+most*3/2/1e6)*time.Second
	if s.say("%s: at most %d KB cross, and it takes no longer than they need: %v", what, most/1000, good); !good {
		s.judge.broke(outageWaitedOut, "%s: %d bytes crossed, status %d after %v", what, n, a.Code, a.Took)
	}
}

const longChat = 4 << 20 // of pictures, which cross at three quarters

var pausing = []Scenario{
	{"a-long-chat-pauses", virtual, func(s *Stage) {
		mac, box := s.thin()
		c, other := mac.chat("s1", opus), mac.chat("s2", opus)
		c.sees(longChat)
		s.goesAgain(c, "the first time", 3_400_000)
		for range 2 {
			time.Sleep(10 * time.Minute)
			s.goesAgain(c, "after ten minutes", 200_000)
		}
		other.past = c.past
		s.goesAgain(other, "a second agent with the same beginning", 200_000)
		time.Sleep(10 * time.Minute)
		c.sees(1 << 20)
		s.goesAgain(c, "it has seen one picture more", 1_100_000)
		time.Sleep(10 * time.Minute)
		c.past = c.past[1:]
		s.goesAgain(c, "the oldest one is dropped", 200_000)
		s.quietly(func() { time.Sleep(61 * time.Minute) })
		var health struct {
			Bodies struct {
				Later int64 `json:"for_later_bytes"`
			} `json:"request_bodies"`
		}
		_, page := box.call("GET", "/_subrouter/health", nil)
		must(json.Unmarshal(page, &health))
		s.say("an hour later the box keeps %d bytes", health.Bodies.Later)
		s.goesAgain(c, "so all of it goes", 1_200_000)
	}},
	{"the-line-breaks-in-a-long-send", virtual, func(s *Stage) {
		mac, _ := s.thin()
		c := mac.chat("s1", opus)
		c.turn()
		for _, silent := range []bool{false, true} {
			time.Sleep(10 * time.Minute)
			c.past = nil
			c.sees(longChat)
			for _, at := range []time.Duration{1500 * time.Millisecond, 3 * time.Second} {
				time.AfterFunc(at, func() { s.lab.lose(mac, "box", silent) })
			}
			began := time.Now()
			a := c.turn()
			s.say("the line broke twice under it, in silence: %v. Its agent waited no longer than for two whole sends: %v", silent, a.Code == 200 && time.Since(began) < 25*time.Second)
		}
	}},
	{"an-update-while-a-long-chat-comes", virtual, func(s *Stage) {
		mac, box := s.thin()
		c := mac.chat("s1", opus)
		c.sees(longChat)
		c.turn()
		time.Sleep(10 * time.Minute)
		c.past = nil
		c.sees(longChat)
		time.AfterFunc(2*time.Second, box.deploy)
		s.goesAgain(c, "the box is updated while the chat comes", 3_600_000)
		time.Sleep(10 * time.Minute)
		s.goesAgain(c, "the new process has nothing of it yet", 3_600_000)
		time.Sleep(10 * time.Minute)
		s.goesAgain(c, "and then it has", 200_000)
		time.Sleep(10 * time.Minute)
		c.past = nil
		c.sees(longChat)
		time.AfterFunc(2*time.Second, box.restart)
		s.say("the box is restarted while the chat comes, and what came is lost with it")
		c.until(5*time.Second, 5)
	}},
	{"a-long-chat-on-a-rented-machine", virtual, func(s *Stage) {
		one, _ := s.lab.boxes([]*Account{liked("b1")}, []*Account{disliked("c1")})
		rented := s.lab.rented("rented", one)
		c := rented.chat("s1", opus)
		c.sees(longChat)
		s.goesAgain(c, "the first time", 3_400_000)
		time.Sleep(10 * time.Minute)
		s.goesAgain(c, "after ten minutes", 200_000)
	}},
}

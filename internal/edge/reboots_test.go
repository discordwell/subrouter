//go:build edge

package edge

import (
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"
)

func init() { kinds = append(kinds, Kind{"reboots", (*Lab).reboots}) }

// reboots is a day on which chats work for hours, and move once in a while because their account has used up its five hours. Later
// two or three machines start anew within seconds, as after an update of all of them. A machine that has just started knows of a
// chat only what it wrote down, and that can be old: the chat went on elsewhere long ago. Nothing else happens, so whatever breaks
// here is new.
func (l *Lab) reboots(draw *rand.Rand) {
	l.burn = 0.01
	codex := draw.IntN(3) > 0
	some := func(name string) []*Account {
		all := l.claude(draw, name, 1+draw.IntN(2))
		if codex {
			all = append(all, l.codex(draw, name+"x", 1)...)
		}
		for _, a := range all { // enough for the day
			a.Week, a.Fable, a.Waits = a.Week/2, a.Fable/2, false
			if a.WeekRolls.Sub(l.began) < 30*time.Hour {
				a.WeekRolls = a.WeekRolls.Add(40 * time.Hour)
			}
		}
		return all
	}
	one, two := l.boxes(some("b"), some("c"))
	machines, doors := []*Machine{one, two}, []*Machine{}
	if draw.IntN(3) == 0 {
		mac := l.machine("mac")
		mac.up()
		mac.hold(some("m")...)
		mac.knows(one, two)
		doors = append(doors, mac)
	} else {
		doors = append(doors, l.rented("here", one, two), l.rented("there", two, one))
	}
	machines = append(machines, doors...)

	l.fault = func(turn string, try int) Answer {
		return Answer{Slow: time.Duration(1000+20000*drawn("reboots", turn, try)) * time.Millisecond}
	}
	var chats sync.WaitGroup
	var all []*Chat
	for i := range 7 + draw.IntN(4) {
		model := []string{opus, opus, opus, fable, gpt, gpt}[draw.IntN(6)]
		if model == gpt && !codex {
			model = opus
		}
		door := doors[draw.IntN(len(doors))]
		c := door.chat("c"+string(rune('a'+i)), model)
		all = append(all, c)
		begins, socket, own := time.Duration(draw.IntN(40*60))*time.Second, model == gpt && draw.IntN(2) == 0, rand.New(rand.NewPCG(draw.Uint64(), 1))
		chats.Go(func() {
			defer c.ends()
			time.Sleep(begins + time.Duration(i)*time.Millisecond)
			for time.Since(l.began) < 13*time.Hour {
				l.tick()
				if len(doors) > 1 && own.IntN(25) == 0 && c.socket == nil { // somebody goes on with it on the other machine
					next := doors[own.IntN(len(doors))]
					c.from, c.client, c.dial = next, next.client(), next.dial
				}
				c.sent(own, socket, false)
				pause := time.Duration(20+own.IntN(400)) * time.Second
				switch own.IntN(20) {
				case 0, 1, 2, 3:
					pause = time.Duration(8+own.IntN(40)) * time.Minute
				case 4: // its cache is cold by then, so it may go anywhere
					pause = time.Duration(62+own.IntN(20)) * time.Minute
				}
				time.Sleep(pause)
			}
		})
	}
	busiest := func(codex bool) string { // the account that most of these chats live on
		l.mu.Lock()
		defer l.mu.Unlock()
		best, most := "", 0
		for _, a := range l.accounts {
			n := 0
			for _, c := range all {
				if c.was == a.Name && strings.HasPrefix(c.model, "gpt") == codex {
					n++
				}
			}
			if n > most {
				best, most = a.Name, n
			}
		}
		return best
	}
	minutes := func(from, to int) time.Duration { return time.Duration(from*60+draw.IntN((to-from)*60)) * time.Second }
	chats.Go(func() {
		time.Sleep(50 * time.Minute)
		for time.Since(l.began) < 11*time.Hour {
			for _, codex := range []bool{false, true} {
				if a := busiest(codex); a != "" {
					// On Codex nearly: at the limit itself a chat hears of it and of no other account (step 19).
					used := map[bool]float64{false: 100, true: 96}[codex]
					l.set(a, func(a *Account) { a.Five, a.FiveRolls = used, time.Now().Add(minutes(30, 80)) })
					l.machines[l.World.account(a).machine-1].settle()
					l.tape.line("==== %s has used %.0f%% of its five hours", a, used)
				}
			}
			time.Sleep(minutes(65, 170))
			var together sync.WaitGroup
			which := slices.Clone(machines)
			draw.Shuffle(len(which), func(i, j int) { which[i], which[j] = which[j], which[i] })
			for _, m := range which[:2+draw.IntN(len(which)-1)] {
				after, off := time.Duration(draw.IntN(4000))*time.Millisecond, time.Duration(1+draw.IntN(12))*time.Second
				how := draw.IntN(4)
				together.Go(func() {
					time.Sleep(after)
					if how == 0 && !m.relays {
						m.deploy()
						return
					}
					defer m.alone()()
					m.stop()
					time.Sleep(off)
					m.start()
				})
			}
			together.Wait()
			time.Sleep(minutes(10, 40))
		}
	})
	chats.Wait()
}

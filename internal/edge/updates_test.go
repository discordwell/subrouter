//go:build edge

package edge

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	third "github.com/discordwell/subrouter/internal/edge/third/program"
)

// goes has a machine run another version from its next start or deploy on.
func (m *Machine) goes(version int) *Machine {
	m.release = version
	return m
}

// versionNames are what a tape calls the versions of EDGE_OLD, so that no commit stands in it: big.yml alone names them.
var versionNames = []string{"this version", "the build that runs now", "a third build"}

func exists(file string) bool { _, err := os.Stat(file); return err == nil }

// another is the version that a machine of a world has after its next start, when the worlds are played with -old: the
// fleet begins on the older one, and each machine that is replaced goes to the other, forth and back.
func (m *Machine) another() {
	if *old {
		m.release = 1 - m.release
	}
}

// whoRuns is which version each machine runs, for a failure in a world that is played with -old.
func (l *Lab) whoRuns() string {
	if !*old {
		return ""
	}
	var all []string
	for _, m := range l.machines {
		all = append(all, m.name+" "+[]string{"new", "OLD", "THIRD"}[m.release])
	}
	return "[" + strings.Join(all, ", ") + "] "
}

var old = flag.Bool("old", false, "the worlds begin on the version of EDGE_OLD, and each replacement changes the version")

// lived gives a machine what months of use leave on a disk: by using it where that is cheap, and by writing the files
// that other programs and people write. What the real machines have was compared by form alone (2026-12-22).
func (s *Stage) lived(m *Machine) (still func() string) {
	state := filepath.Join(m.home, ".subrouter")
	put := func(file, text string) {
		file = filepath.Join(state, file)
		must(os.MkdirAll(filepath.Dir(file), 0o700))
		must(os.WriteFile(file, []byte(text), 0o600))
	}
	revoked := ""
	when := func(ago time.Duration) string { return at(time.Now().Add(-ago)) }
	m.quietly(func() {
		put("admission.json", `{"limit":6,"per_account":{"spent-`+m.name+`":4}}`)
		m.writes(func(set map[string]any) {
			set["accounts"].(map[string]any)["spent-"+m.name] = map[string]any{"turns": 4}
		})
		put("machine-bindings.json", `{"spent-`+m.name+`":[{"machineId":"0f0e0d0c-0b0a-4908-8706-050403020100","firstSeen":"`+when(30*day)+`","lastSeen":"`+when(day)+`"}]}`)
		put("codex/.legacy-codex-migrated", "imported from ~/.codex-accounts\n")
		put("codex/.store-authority-key", strings.Repeat("k", 32))
		put("codex/session-accounts/launches/20000101T000000-1.json", `{"id":"20000101T000000-1","agent":"claude","pid":4242,"server":"local","cwd":"/somewhere","started_at":"`+when(2*day)+`","ended_at":"`+when(day)+`","exit_error":"exit status 1"}`)
		put("session-burn.json", `{"at":"`+when(time.Hour)+`","burned":{"spent-`+m.name+`":{"hours":3.5,"spent":0.04}},"pool_burn":0.011,"pool_burn_at":"`+when(time.Hour)+`"}`)
		put("codex/accounts/claude-cost-state.json", `{"keys":{},"revoked":{}}`)
		put("codex/accounts/claude-credential-deaths.jsonl", `{"at":"`+when(9*day)+`","event":"death","account":"gone","kind":"revoked","source":"turn","path":"/v1/messages","status":401,"error_type":"authentication_error","error_message":"x","request_id":"req_1","session":"s","first_seen":"`+when(20*day)+`","last_ok_at":"`+when(9*day)+`"}`+"\n")
		put("codex-capacity-events.jsonl", `{"time":"`+when(day)+`","account":"gone","agent":"codex","session":"s","model":"gpt-5.6-codex","transport":"http","reason":"overloaded","attempts":3,"outcome":"recovered"}`+"\n")
		// A reset that the daemon claims, and a login that ends, both by themselves.
		spent, ended := &Account{Name: "spent-" + m.name, Week: 100, WeekRolls: hours(120), Resets: []*Reset{{ID: "week_reset_" + m.name, Ends: in(1)}, {ID: "week_reset_2_" + m.name, Ends: in(20)}}}, &Account{Name: "ended-" + m.name, Week: 10, WeekRolls: hours(5)}
		gone, signed := &Account{Name: "gone-" + m.name, Codex: true, Week: 95, WeekRolls: hours(160)}, &Account{Name: "signed-" + m.name, Week: 95, WeekRolls: hours(160)}
		overloaded := &Account{Name: "crowded-" + m.name, Codex: true, Week: 5, WeekRolls: hours(5)}
		m.hold(spent, ended, overloaded, gone)
		s.mu.Lock()
		s.add(signed)
		signed.machine = m.id
		s.mu.Unlock()
		m.runs("claude addr "+signed.Name+" --new", true) // Claude Code writes down when this login ends
		put("codex/claude/spent-"+m.name+"/.claude.json", `{"hasCompletedOnboarding":true,"oauthAccount":{"emailAddress":"spent@example.com","accountUuid":"acct","organizationRole":null},"projects":{},"numStartups":412}`)
		put("codex/claude/spent-"+m.name+"/settings.json", `{"forceLoginMethod":"claudeai"}`)
		if slices.Contains(m.args, "--public-addr") {
			revoked = m.token("somebody-who-left", "membership")
			m.says("token", "revoke", "somebody-who-left", "--sessions", m.sessions())
		}
		c, e, x := m.chat("old-1", opus), m.chat("old-2", opus), m.chat("old-3", gpt)
		c.pin, e.pin, x.aside = spent.Name, ended.Name, true
		e.turn()
		s.set(ended.Name, func(a *Account) { a.Dead = true })
		e.turn()
		s.set(overloaded.Name, func(a *Account) { a.Next = []Answer{{Status: 529}, {Status: 529}, {Status: 529}} })
		x.turn()
		dead := m.chat("old-5", gpt)
		dead.pin = gone.Name + "@example.com"
		s.set(gone.Name, func(a *Account) { a.Dead = true })
		dead.turn()
		m.settle()
		for range 14 {
			c.turn()
			x.turn()
			time.Sleep(25 * time.Minute)
		}
		// And a turn whose agent left while it was held.
		s.lab.closed(Trouble{From: m.id, To: "provider", Err: noName}, 2*time.Minute)
		ctx, leaves := context.WithTimeout(context.Background(), time.Minute)
		m.chat("old-6", opus).Turn(ctx)
		leaves()
		time.Sleep(3 * time.Minute)
		// The story's chats go to the story's accounts, and not to a week that the claim gave back.
		s.set(spent.Name, func(a *Account) {
			a.Week, a.WeekRolls = 100, time.Now().Add(6*24*time.Hour)
			a.Resets = slices.DeleteFunc(a.Resets, func(r *Reset) bool { return len(r.Claimed) == 0 })
		})
		m.settle()
	})
	// still is what of that past must hold on every version.
	return func() string {
		spent, ended := s.account("spent-"+m.name), s.account("ended-"+m.name)
		claimed := 0
		for _, r := range spent.Resets {
			claimed += len(r.Claimed)
		}
		door := "it has none"
		if revoked != "" {
			client := &http.Client{Transport: &http.Transport{DialContext: s.lab.machines[0].dial, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
			req := must1(http.NewRequest("POST", m.address()+"/v1/messages", strings.NewReader(body(opus, "", "hello"))))
			req.Header.Set("Authorization", "Bearer "+revoked)
			r := must1(client.Do(req))
			_ = r.Body.Close()
			door = fmt.Sprint(r.StatusCode)
		}
		return fmt.Sprintf("%s: %d resets claimed, the ended login serves by %s login, a revoked token gets %s", m.name, claimed, m.goesBy(ended), door)
	}
}

func (m *Machine) quietly(play func()) { (&Stage{World: m.lab.World, lab: m.lab}).quietly(play) }

var updating = []Scenario{
	{"a-fleet-of-several-versions", updates, func(s *Stage) {
		laptops := 1
		if third.Commit != "" {
			laptops = 2
		}
		mac, one, two := s.lab.machine("mac").goes(laptops), s.lab.machine("one").goes(1).box(), s.lab.machine("two").goes(0).box()
		all := map[*Machine][]*Account{
			mac: {disliked("m1"), {Name: "mx", Codex: true, Week: 40, WeekRolls: hours(150)}},
			one: {liked("b1"), {Name: "bx", Codex: true, Week: 20, WeekRolls: hours(60)}},
			two: {{Name: "c1", Week: 35, WeekRolls: hours(30)}, {Name: "cx", Codex: true, Week: 30, WeekRolls: hours(80)}},
		}
		for _, m := range []*Machine{mac, one, two} {
			m.up()
			for _, a := range all[m] {
				a.LoginFor = 100 * time.Minute
			}
			m.hold(all[m]...)
		}
		mac.knows(one, two)
		one.knows(two)
		two.knows(one)
		mac.servedBy(true, false, one, two)
		var still []func() string
		for _, m := range []*Machine{mac, one, two} {
			still = append(still, s.lived(m))
		}
		var chats []*Chat
		for i, model := range []string{opus, fable, gpt, haiku, opus, opus, gpt} {
			chats = append(chats, mac.chat(fmt.Sprintf("s%d", i), model))
		}
		work := func(what string, rounds int) {
			homes := map[string]bool{}
			s.quietly(func() {
				for range rounds {
					for _, c := range chats {
						c.sent(rand.New(rand.NewPCG(1, 1)), false, false)
						homes[c.name+" on "+c.was] = true
					}
					time.Sleep(17 * time.Minute)
				}
			})
			s.say("%s: %s", what, strings.Join(slices.Sorted(maps.Keys(homes)), ", "))
			for _, of := range still {
				s.say("%s", of())
			}
		}
		work("the laptop on "+versionNames[laptops]+", box one on "+versionNames[1]+", box two on this version, for eight hours", 28)
		s.set("b1", func(a *Account) { a.Five, a.FiveRolls = 100, hours(2) })
		s.set("cx", func(a *Account) { a.Five, a.FiveRolls = 100, hours(2) })
		work("an account on each box meets its limit", 12)
		one.goes(0).deploy()
		work("box one is updated too", 4)
		mac.goes(0).deploy()
		work("and the laptop", 4)
		for _, m := range []*Machine{mac, one, two} {
			for _, a := range all[m] {
				s.say("%s goes by %s login", a.Name, m.goesBy(a))
			}
		}
	}},
	{"fifty-chats-and-an-update", updates, func(s *Stage) {
		mac, one := s.lab.machine("mac").goes(1), s.lab.machine("one").goes(1).box()
		mac.up()
		one.up()
		mac.hold(&Account{Name: "m1", Week: 100, WeekRolls: hours(90)})
		var theirs []*Account
		for i := range 10 { // each runs six turns at once
			theirs = append(theirs, &Account{Name: fmt.Sprintf("b%d", i+1), Week: 20, WeekRolls: hours(float64(30 + 9*i))})
		}
		one.hold(theirs...)
		mac.knows(one)
		rented := s.lab.rented("rented", one)
		s.fault = func(turn string, try int) Answer {
			x := drawn(7, turn, try)
			return Answer{Slow: time.Duration(1+6*x) * time.Second, Drips: time.Duration(500+2500*x) * time.Millisecond}
		}
		for _, from := range []*Machine{mac, rented, one} {
			{
				one.goes(1).restart() // it begins on the older version each time
				time.Sleep(2 * time.Minute)
				var all sync.WaitGroup
				var mu sync.Mutex
				said := map[string]int{}
				updated := time.Now().Add(3 * time.Minute)
				s.quietly(func() {
					for i := range 50 {
						c, own := from.chat(fmt.Sprintf("%s-%d", from.name, i), opus), rand.New(rand.NewPCG(uint64(i), 9))
						c.aside = true // in such a crowd accounts lend turns to each other, and that is not what is counted here
						all.Go(func() {
							time.Sleep(time.Duration(own.IntN(90000)) * time.Millisecond)
							for time.Now().Before(updated.Add(3 * time.Minute)) {
								began := time.Now()
								a := c.turn()
								mu.Lock()
								switch {
								case began.After(updated.Add(time.Minute)) || time.Now().Before(updated):
								case a.Code == 200 && a.Whole:
									said["whole"]++
								case a.Code == 200:
									said["cut in the middle"]++
								case a.Code == 0:
									said["no answer"]++
								default:
									said[a.said()]++
								}
								mu.Unlock()
								time.Sleep(time.Duration(1000+own.IntN(20000)) * time.Millisecond)
							}
						})
					}
					time.Sleep(time.Until(updated))
					one.goes(0).deploy()
					all.Wait()
				})
				// Their number differs with the build it starts from, so the tape has it only where something is wrong.
				ran := fmt.Sprint(said)
				if len(said) == 1 && said["whole"] >= 100 {
					ran = "at least 100, all whole"
				}
				s.say("50 chats on %s, whose box is updated from %s. The turns that ran then or began within a minute: %s", from.name, versionNames[1], ran)
			}
		}
	}},
	{"an-update-in-the-middle-of-an-outage", updates, func(s *Stage) {
		for _, way := range [][2]int{{1, 0}, {0, 1}} {
			mac := s.lab.machine(fmt.Sprintf("mac%d", way[0])).goes(way[0])
			mac.up()
			names := []string{fmt.Sprintf("a%d", way[0]+1), fmt.Sprintf("x%d", way[0]+1)}
			mac.hold(liked(names[0]), disliked(names[0]+"-other"), &Account{Name: names[1], Codex: true, Week: 40})
			c, x, gone := mac.chat("s1", opus), mac.chat("x1", gpt), mac.chat("s2", opus)
			c.turn()
			x.turn()
			gone.turn()
			s.lab.lose(mac, "", false)
			s.lab.closed(Trouble{From: mac.id, To: "provider", Err: noName}, 6*time.Minute)
			s.say("the provider cannot be reached for six minutes. Two turns wait, a third one's agent leaves. After two minutes the laptop goes from %s to %s", versionNames[way[0]], versionNames[way[1]])
			var all sync.WaitGroup
			all.Go(func() { c.until(5*time.Second, 20) })
			all.Go(func() { x.until(5*time.Second, 20) })
			ctx, leaves := context.WithTimeout(context.Background(), time.Minute)
			s.quietly(func() {
				gone.Turn(ctx)
				leaves()
				time.Sleep(time.Minute)
				mac.goes(way[1]).deploy()
				all.Wait()
			})
			time.Sleep(time.Minute)
			gone.turn()
			c.turn()
			x.turn()
		}
	}},
	{"an-update-while-a-chat-waits-for-its-box", updates, func(s *Stage) {
		for _, way := range []struct {
			from, to int
			away     time.Duration
		}{{1, 0, 90 * time.Minute}, {0, 0, 90 * time.Minute}, {1, 0, 40 * time.Minute}, {0, 1, 14 * time.Minute}} { // the older one leaves a box after 15
			name := func(of string) string { return fmt.Sprintf("%s%d", of, len(s.lab.machines)) }
			mac, one, two := s.lab.machine(name("mac")).goes(way.from), s.lab.machine(name("one")).goes(way.from).box(), s.lab.machine(name("two")).goes(way.from).box()
			for i, m := range []*Machine{mac, one, two} {
				m.up()
				m.hold([]*Account{disliked(name("m")), liked(name("b")), disliked(name("c"))}[i])
			}
			mac.knows(one, two)
			c := mac.chat(name("s"), opus)
			c.turn()
			home, began := c.was, time.Now()
			s.lab.off(one, way.away)
			s.quietly(func() {
				ended := make(chan bool)
				go func() { c.until(5*time.Second, 40); close(ended) }()
				time.Sleep(5 * time.Minute)
				mac.goes(way.to).deploy()
				<-ended
			})
			s.say("a box is silent for %v. After five minutes the laptop goes from %s to %s while a turn waits. The chat went on in its cache: %v, after more than %d minutes",
				way.away, versionNames[way.from], versionNames[way.to], c.was == home, 10*int(time.Since(began).Minutes()/10))
			c.turn()
		}
	}},
	{"an-update-in-the-middle-of-a-claim", updates, func(s *Stage) {
		for _, way := range [][2]int{{1, 0}, {0, 1}} {
			s.say("from %s to %s", versionNames[way[0]], versionNames[way[1]])
			s.replacedInAClaim(func(m *Machine) { m.goes(way[0]) }, func(m *Machine) { m.goes(way[1]) })
		}
	}},
	{"what-the-older-version-does-in-between", updates, func(s *Stage) {
		// The newer version keeps files that the older one does not know. It goes back for a while, and changes what they say.
		mac := s.lab.machine("mac")
		mac.up()
		harbor, copper := liked("harbor"), &Account{Name: "copper", Codex: true, Week: 40}
		harbor.LoginFor, copper.LoginFor = 100*time.Minute, 100*time.Minute
		mac.hold(harbor, disliked("meadow"), copper)
		c, x := mac.chat("s1", opus), mac.chat("x1", gpt)
		c.turn()
		x.turn()
		mac.goes(1).deploy()
		s.say("the laptop goes back to the older version. There meadow is removed, lantern signs in, and every login is renewed")
		s.say("%s", mac.says("claude", "remove", "meadow"))
		lantern := &Account{Name: "lantern", Week: 20, WeekRolls: hours(30)}
		s.mu.Lock()
		s.add(lantern)
		lantern.machine = mac.id
		s.mu.Unlock()
		s.say("he runs %s", mac.runs("claude addr lantern --new", true))
		time.Sleep(2 * time.Hour)
		c.turn()
		x.turn()
		mac.goes(0).deploy()
		s.say("then it is updated again")
		c.turn()
		x.turn()
		for _, a := range []*Account{harbor, lantern, copper} {
			s.say("%s goes by %s login", a.Name, mac.goesBy(a))
		}
		time.Sleep(time.Minute)
		list := filepath.Join(mac.home, ".subrouter/codex/claude.json")
		text := must1(os.ReadFile(list))
		must(os.WriteFile(list, text[:len(text)/2], 0o600))
		time.Sleep(12 * time.Minute)
		s.say("the list of profiles is torn, and its copy says what the older version did: %v", mac.goesBy(lantern) == "the new" && mac.goesBy(&Account{Name: "meadow"}) == "no")
		c.turn()
	}},
	{"what-the-older-version-makes-of-a-claim-by-hand", updates, func(s *Stage) {
		// Somebody asks for a reset on the newer version, and the provider refuses. The machine goes back to the older one, and then
		// the week is used up.
		for n, codex := range []bool{false, true} {
			kind, model := "Claude", opus
			a := &Account{Name: fmt.Sprintf("a%d", n), Codex: codex, Week: 60, WeekRolls: hours(100), Resets: []*Reset{{ID: fmt.Sprintf("week_reset_%d", n), Ends: in(2)}}, NextClaims: []ClaimAnswer{{Result: "cooldown"}}}
			mac := s.lab.machine(fmt.Sprintf("mac%d", n))
			mac.up()
			mac.hold(a)
			name := a.Name
			if codex {
				kind, model, name = "Codex", gpt, mac.inside(a)
				a.NextClaims = []ClaimAnswer{{Status: 409}}
			}
			s.quietly(func() {
				c := mac.chat(fmt.Sprintf("s%d", n), model)
				c.turn()
				s.World.byHand = true
				_, _ = mac.tries(strings.ToLower(kind), "reset", name, "--yes")
				s.World.byHand = false
				mac.goes(1).deploy()
				time.Sleep(15 * time.Minute)
				mac.settle() // before a reading a new worker knows of no credit
				s.set(a.Name, func(a *Account) { a.Week = 100 })
				c.until(30*time.Second, 6)
			})
			if s.say("%s: the provider refused the claim by hand, and at the limit the older version uses the reset %s times", kind, a.used()); a.used() != "1" {
				s.judge.broke(resetOnceNeverLapses, "%s: after a claim by hand that used nothing the older version uses the reset %s times", kind, a.used())
			}
		}
	}},
	{"a-fleet-with-a-long-chat", updates, func(s *Stage) {
		// Whichever of the two is replaced first, and back: a box that knows nothing of pieces gets all of a chat, and one that
		// does gets it from a front that names none.
		for _, first := range []int{0, 1} {
			mac, box := s.thinBetween(first, 1-first)
			c := mac.chat(fmt.Sprint("s", first), opus)
			c.sees(longChat)
			s.quietly(func() {
				for _, m := range []*Machine{nil, nil, box, nil, mac, nil, box, nil, mac, nil} {
					if m != nil {
						m.goes(1 - m.release).deploy()
					}
					time.Sleep(10 * time.Minute)
					if a := c.turn(); a.Code != 200 || a.Took > 10*time.Second {
						s.judge.broke(answerWhole, "%s: a long chat got %d after %v", c.name, a.Code, a.Took)
					}
				}
			})
			s.say("the laptop began on %s and the box on %s, each was replaced and went back, and every turn was answered within ten seconds", versionNames[first], versionNames[1-first])
		}
	}},
	{"an-update-and-back", updates, func(s *Stage) {
		mac, one, two := s.lab.machine("mac").goes(1), s.lab.machine("one").goes(1).box(), s.lab.machine("two").goes(1).box()
		all := map[*Machine][]*Account{
			mac: {disliked("m1"), {Name: "mx", Codex: true, Week: 40, WeekRolls: hours(150)}},
			one: {liked("b1"), {Name: "bx", Codex: true, Week: 20, WeekRolls: hours(60)}},
			two: {{Name: "c1", Week: 45, WeekRolls: hours(90)}},
		}
		for _, m := range []*Machine{mac, one, two} {
			m.up()
			for _, a := range all[m] {
				a.LoginFor = 100 * time.Minute
			}
			m.hold(all[m]...)
		}
		var still []func() string
		for _, m := range []*Machine{mac, one, two} {
			still = append(still, s.lived(m))
		}
		var chats []*Chat
		for i, model := range []string{opus, fable, gpt, haiku, opus} {
			chats = append(chats, mac.chat(fmt.Sprintf("s%d", i), model))
		}
		chats = append(chats, mac.chat("home", opus))
		chats[5].turn() // it lives on the laptop, which knows no box yet
		mac.knows(one, two)
		mac.servedBy(true, false, one, two)
		everyone := func() {
			for _, c := range chats {
				c.turn()
			}
		}
		everyone()
		for _, step := range []struct {
			who  *Machine
			on   int
			what string
		}{{one, 0, "box one is updated"}, {two, 0, "box two is updated"}, {mac, 0, "the laptop is updated"},
			{mac, 1, "the laptop goes back"}, {one, 1, "box one goes back"}, {mac, 0, "the laptop is updated again"}, {one, 0, "box one is updated again"}} {
			time.Sleep(25 * time.Minute)
			copied := func() bool { return exists(filepath.Join(step.who.home, ".subrouter/codex/claude.json.last")) }
			before := copied()
			step.who.goes(step.on)
			step.who.deploy()
			s.say("%s. The copy of the list of profiles, which only the newer version writes, was there: %v, is there: %v", step.what, before, copied())
			everyone()
			time.Sleep(6 * time.Minute)
			everyone()
			for _, of := range still {
				s.say("%s", of())
			}
		}
		for _, m := range []*Machine{mac, one, two} {
			for _, a := range all[m] {
				s.say("%s goes by %s login", a.Name, m.goesBy(a))
			}
		}
	}},
}

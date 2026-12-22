//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

// active is the profile that sr claude list marks as the one that a bare claude starts on.
func (m *Machine) active() string {
	if name := regexp.MustCompile(`(\S+) \(active\)`).FindStringSubmatch(m.says("claude", "list")); name != nil {
		return name[1]
	}
	return "none"
}

// profile is the folder that Claude Code is started with for an account.
func (m *Machine) profile(account string) string {
	said := m.says("claude", "env", account)
	dir := regexp.MustCompile(`CLAUDE_CONFIG_DIR='?([^'\s]+)`).FindStringSubmatch(said)
	if dir == nil {
		m.stuck("no folder in what it says: %s", said)
	}
	return dir[1]
}

// claudeCodeRenews has Claude Code renew a login that it shares with this machine's daemon: it takes its own locks, as
// claude_code_lock.go describes them, asks the provider, writes the file, and lets go.
func (m *Machine) claudeCodeRenews(a *Account, takes time.Duration) (done chan bool) {
	dir := m.profile(a.Name)
	locks := []string{filepath.Join(dir, ".oauth_refresh.lock"), dir + ".lock"}
	for _, l := range locks {
		if err := os.Mkdir(l, 0o700); err != nil {
			return nil // the daemon has it
		}
	}
	done = make(chan bool)
	time.AfterFunc(takes, func() {
		m.lab.mu.Lock()
		if !a.Dead && !a.OnHold {
			a.spent[a.refresh] = true
			a.issue(time.Now())
			m.lab.tape.line("  provider renews %s for Claude Code", a.Name)
		}
		m.lab.mu.Unlock()
		m.write(a, "max")
		for _, l := range locks {
			must(os.RemoveAll(l))
		}
		close(done)
	})
	return done
}

// file is the login as Claude Code writes it down.
func (a *Account) file(plan string) []byte {
	login := map[string]any{"accessToken": a.access, "refreshToken": a.refresh, "expiresAt": a.expires.UnixMilli(), "scopes": []string{"user:inference", "user:profile"}, "subscriptionType": plan}
	if !a.ends.IsZero() {
		login["refreshTokenExpiresAt"] = a.ends.UnixMilli()
	}
	return must1(json.Marshal(map[string]any{"claudeAiOauth": login}))
}

// write puts the login of an account into its file, as another program than the daemon does it.
func (m *Machine) write(a *Account, plan string) {
	m.lab.mu.Lock()
	text := a.file(plan)
	m.lab.mu.Unlock()
	must(os.WriteFile(filepath.Join(m.profile(a.Name), ".credentials.json"), text, 0o600))
}

// servedBy has this machine know boxes as servers that it sends logins to: by their public doors, by the network that
// Tailscale makes between somebody's machines, or by both.
func (m *Machine) servedBy(public, tailnet bool, boxes ...*Machine) {
	var servers []any
	for _, b := range boxes {
		e := map[string]any{"name": b.name, "url": "http://" + b.private() + ":31415", "tailscaleNodeID": "node-of-" + b.name, "adminToken": adminToken}
		if public {
			e["publicUrl"], e["fingerprint"], e["publicAdminToken"] = b.address(), b.says("fingerprint", "--sessions", b.sessions()), b.token("admin-for-"+m.name, "admin")
		}
		servers = append(servers, e)
	}
	must(os.WriteFile(filepath.Join(m.home, ".subrouter/codex/servers.json"), must1(json.Marshal(map[string]any{"servers": servers})), 0o600))
	if tailnet {
		m.tailnet = func() string { return "" }
		m.has("tailscale")
	}
}

func (m *Machine) private() string { return fmt.Sprint(private, m.id) }

// joins puts a box into the tailnet before it is up: it has an address there, and its own door is open to it.
func (m *Machine) joins() *Machine {
	m.lab.net.mu.Lock()
	m.lab.net.owner[m.private()], m.lab.net.names[m.name+".tailnet"] = m.id, m.private()
	m.lab.net.mu.Unlock()
	m.args[slices.Index(m.args, door)] = "0.0.0.0:31415"
	return m
}

// has installs a program that the lab stands in for.
func (m *Machine) has(tool string) {
	file := filepath.Join(m.home, "bin", tool)
	must(os.MkdirAll(filepath.Dir(file), 0o700))
	must(os.WriteFile(file, []byte("#!/bin/sh\n"), 0o700))
	m.env["PATH"] = filepath.Dir(file) + ":/usr/bin:/bin"
}

// tailscale is tailscale status --json.
func (m *Machine) tailscale(c *exec.Cmd) (int, error) {
	switch m.tailnet() {
	case "slowly":
		time.Sleep(5 * time.Second)
	case "never":
		time.Sleep(time.Hour)
	case "with an error":
		return 1, nil
	}
	node := func(n *Machine) any {
		return map[string]any{"ID": "node-of-" + n.name, "DNSName": n.name + ".tailnet.", "TailscaleIPs": []string{n.private()}, "Online": true}
	}
	peers := map[string]any{}
	for _, b := range m.lab.machines {
		if b != m {
			peers["key-of-"+b.name] = node(b)
		}
	}
	must1(c.Stdout.Write(must1(json.Marshal(map[string]any{"Self": node(m), "Peer": peers}))))
	return 0, nil
}

// signsIn is a person who signs in to an account with sr claude addr, and does what he is told if that fails.
func (m *Machine) signsIn(a *Account, first bool) (ran []string) {
	return m.runs("claude addr "+a.Name, first)
}

// runs is a person who runs a command, and then the one that the program tells him to run, a minute after each failure:
// the first that it names, or the last. It is all that he had to run.
func (m *Machine) runs(next string, first bool) (ran []string) {
	m.has("claude")
	for len(ran) < 6 {
		ran = append(ran, next)
		m.signing = strings.Fields(next)[2]
		said, err := m.tries(strings.Fields(next)...)
		m.notes("somebody runs %s, and it says %q, %v", next, said, err)
		if err == nil {
			return ran
		}
		told := toldToRun.FindAllString(said+"\n"+err.Error(), -1)
		if told == nil {
			return append(ran, "and nothing says what to do now: "+err.Error())
		}
		if next = told[len(told)-1]; first {
			next = told[0]
		}
		time.Sleep(time.Minute)
	}
	return append(ran, "and so on")
}

var toldToRun = regexp.MustCompile(`claude (?:move|addr) [a-z0-9]+(?: (?:box|one|two))?(?: --[a-z]+)*`)

// browser is Claude Code as sr claude addr starts it: somebody signs in, and it writes the new login down.
func (m *Machine) browser(c *exec.Cmd) (int, error) {
	switch strings.Join(c.Args[1:], " ") {
	case "auth login --help":
		return 0, nil
	case "auth login --claudeai":
		time.Sleep(20 * time.Second)
	default:
		m.notes("claude %s, which the lab does not know", strings.Join(c.Args[1:], " "))
		return 1, nil
	}
	for _, kv := range c.Env {
		if dir, ok := strings.CutPrefix(kv, "CLAUDE_CONFIG_DIR="); ok {
			m.lab.mu.Lock()
			defer m.lab.mu.Unlock()
			a := m.lab.account(m.signing)
			a.signIn(time.Now())
			return 0, os.WriteFile(filepath.Join(dir, ".credentials.json"), a.file("max"), 0o600)
		}
	}
	return 1, nil
}

// disturb lets things happen while a command and those after it run, at some of the packets that it sends to a box and at
// some of its questions to Tailscale. A nil draw ends that.
func (l *Lab) disturb(draw *rand.Rand, mac *Machine, boxes []*Machine, a *Account) {
	l.net.mu.Lock()
	defer l.net.mu.Unlock()
	if draw == nil {
		l.net.passes = nil
		if mac.tailnet != nil {
			mac.tailnet = func() string { return "" }
		}
		return
	}
	crossed, asked, replaced := 0, 0, false
	happens, answers := map[int]int{}, map[int]string{}
	for range draw.IntN(4) {
		happens[1+draw.IntN(70)] = draw.IntN(7)
		answers[1+draw.IntN(16)] = []string{"slowly", "never", "with an error"}[draw.IntN(3)]
	}
	box, long, dir := boxes[draw.IntN(len(boxes))], time.Duration(5+draw.IntN(120))*time.Second, mac.folder(a)
	l.net.passes = func(from int32, to string) bool {
		if from != mac.id || slices.Contains(providers, to) {
			return true
		}
		crossed++
		what, any := happens[crossed]
		if !any {
			return true
		}
		l.tape.line("(at packet %d: %d)", crossed, what)
		switch what {
		case 0:
			return false
		case 1:
			l.closed(Trouble{From: mac.id, Err: errSilent}, long)
			return false
		case 2, 3: // once in a command: a machine cannot be replaced while it is being replaced
			if !replaced {
				replaced = true
				time.AfterFunc(0, map[int]func(){2: box.deploy, 3: box.restart}[what])
			}
		case 4:
			time.AfterFunc(0, mac.deploy)
		case 5, 6: // Claude Code runs on the login that is being moved: it renews it, or somebody signs in with it
			time.AfterFunc(0, func() { mac.claudeCodeWrites(a, dir, what == 6) })
		}
		return true
	}
	if mac.tailnet != nil {
		mac.tailnet = func() string { asked++; return answers[asked] }
	}
}

// folder is where the login of an account would be on this machine, "" if it has none.
func (m *Machine) folder(a *Account) string {
	said, err := m.tries("claude", "env", a.Name)
	if dir := inFolder.FindStringSubmatch(said); err == nil && dir != nil {
		return dir[1]
	}
	return ""
}

var inFolder = regexp.MustCompile(`CLAUDE_CONFIG_DIR='?([^'\s]+)`)

// claudeCodeWrites is Claude Code on a login of the pool: it renews it under its own locks, or somebody signs in there.
func (m *Machine) claudeCodeWrites(a *Account, dir string, anew bool) {
	file := filepath.Join(dir, ".credentials.json")
	text, err := os.ReadFile(file)
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	if err != nil || !strings.Contains(string(text), a.refresh) {
		return // it has another login than the newest, or none
	}
	for _, lock := range []string{filepath.Join(dir, ".oauth_refresh.lock"), dir + ".lock"} {
		if os.Mkdir(lock, 0o700) != nil {
			return
		}
		defer os.RemoveAll(lock)
	}
	if anew {
		a.signIn(time.Now())
	} else {
		a.spent[a.refresh] = true
		a.issue(time.Now())
	}
	m.lab.tape.line("  Claude Code writes a login of %s, a new sign-in: %v", a.Name, anew)
	_ = os.WriteFile(file, a.file("max"), 0o600)
}

// survived holds a command to its promise: the newest login of the account serves on one machine at least. An older one
// will do when somebody moved that by hand to a box with a newer one.
func (l *Lab) survived(at []*Machine, a *Account, old bool, ran string) {
	var by []string
	for _, m := range at {
		how := m.goesBy(a)
		if by = append(by, m.name+" by "+how); how == "the new" || old && how != "no" {
			return
		}
	}
	where := "it is nowhere"
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range at {
		_ = filepath.WalkDir(m.home, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() {
				if text, _ := os.ReadFile(path); strings.Contains(string(text), a.refresh) {
					where = "it lies unused on " + m.name
				}
			}
			return nil
		})
	}
	if !a.Dead {
		l.judge.broke(loginSurvivesCommands, "at %s, after %s: nobody goes by the newest login of %s, and %s. %s", time.Now().UTC().Format("Mon 15:04:05"), ran, a.Name, where, strings.Join(by, ", "))
	}
}

// notes writes a line into what this machine logged, for whoever looks into a failure.
func (m *Machine) notes(format string, args ...any) {
	fmt.Fprintf(m.log, "time="+time.Now().UTC().Format("2006-01-02T15:04:05.000Z")+" "+format+"\n", args...)
}

// goesBy is by which of an account's logins this machine sends a turn that names it: the new one, the older one, or no one.
func (m *Machine) goesBy(a *Account) string {
	req := must1(http.NewRequest("POST", "http://"+door+"/v1/messages", strings.NewReader(body(opus, "", "hello"))))
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Account-ID", a.Name)
	r, err := m.client().Do(req)
	if err != nil {
		return "no"
	}
	defer r.Body.Close()
	said := string(must1(io.ReadAll(r.Body)))
	m.notes("asked for %s, it answers %d %.300q", a.Name, r.StatusCode, said)
	switch {
	case strings.Contains(said, a.Name+", its older login"):
		return "the older"
	case strings.Contains(said, "hello from "+a.Name):
		return "the new"
	}
	return "no"
}

var logins = []Scenario{
	{"a-sign-in-for-a-box-is-cut-short", virtual, func(s *Stage) {
		// The way to the box breaks at the first packet of a sign-in, then at the second one of the next, and so on, until
		// one gets through whole. It breaks for a moment, and he runs the last command that he is told, or for a minute, and
		// he runs the first. A fresh login was once lost so (2026-12-22).
		mac, box := s.lab.machine("mac"), s.lab.machine("box", "SUBROUTER_PUBLIC_ADMIN=1").box()
		mac.up()
		box.up()
		mac.hold(liked("laptops"))
		a1 := liked("a1")
		box.hold(a1)
		mac.servedBy(true, false, box)
		for _, old := range []string{"works", "has ended"} {
			for _, long := range []time.Duration{0, time.Minute} {
				s.say("the way breaks %s, and the older login on the box %s", map[bool]string{true: "for a minute", false: "once"}[long > 0], old)
				for at, whole := 1, false; !whole; at++ {
					crossed := 0
					s.lab.net.mu.Lock()
					s.lab.net.passes = func(from int32, to string) bool {
						if from != mac.id || to != "box" {
							return true
						}
						if crossed++; crossed == at && long > 0 {
							s.lab.closed(Trouble{From: mac.id, To: "box", Err: errSilent}, long)
						}
						return crossed != at
					}
					s.lab.net.mu.Unlock()
					s.set("a1", func(a *Account) { a.Dead = old != "works" })
					var ran []string
					var there, here string
					s.quietly(func() {
						ran = mac.signsIn(a1, long > 0)
						time.Sleep(2 * time.Minute)
						if whole = crossed < at; whole {
							time.Sleep(9 * time.Hour) // whoever has it had to renew it
						}
						there, here = box.goesBy(a1), mac.goesBy(a1)
					})
					s.say("%s: %s. The box goes by %s login, the laptop by %s", map[bool]string{true: "whole", false: fmt.Sprint(at)}[whole], strings.Join(ran, "; then "), there, here)
					if there != "the new" && here != "the new" {
						s.judge.broke(loginSurvivesCommands, "the way to the box broke at packet %d of a sign-in, and he ran %s. The login that he got in the browser is gone: the box goes by %s login, the laptop by %s", at, strings.Join(ran, "; then "), there, here)
					}
				}
			}
		}
	}},
	{"a-move-meets-a-better-login", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
		mac.up()
		box.up()
		harbor, meadow := liked("harbor"), liked("meadow")
		harbor.LoginFor, meadow.LoginFor = 65*time.Minute, 65*time.Minute
		mac.hold(harbor, meadow, liked("laptops"))
		mac.servedBy(true, true, box)
		s.say("two accounts are on the laptop, and somebody signs in to both on the box as well")
		for _, a := range []*Account{harbor, meadow} {
			box.signsIn(a, true)
			s.say("%s: the box goes by %s login, the laptop by %s", a.Name, box.goesBy(a), mac.goesBy(a))
		}
		s.set("meadow", func(a *Account) { a.older[0].Dead = true })
		s.say("the laptop's login of meadow ends")
		time.Sleep(70 * time.Minute)
		for _, a := range []*Account{harbor, meadow} {
			ran := strings.Join(mac.runs("claude move "+a.Name+" box", true), "; then ")
			there, here := box.goesBy(a), mac.goesBy(a)
			s.say("%s: he runs %s. The box goes by %s login, the laptop by %s", a.Name, ran, there, here)
			if there == "no" && here == "no" {
				s.judge.broke(loginSurvivesCommands, "the box had a login of %s that worked. After %s nobody has one", a.Name, ran)
			}
		}
		time.Sleep(3 * time.Hour)
		for _, a := range []*Account{harbor, meadow} {
			s.say("%s, three hours later: the box goes by %s login, the laptop by %s", a.Name, box.goesBy(a), mac.goesBy(a))
		}
	}},
	{"tailscale-fails-in-a-sign-in", virtual, func(s *Stage) {
		// Tailscale is slow, silent or broken the first time that a sign-in asks it, then the second time in the next one,
		// and so on. One such answer lost a fresh login (2026-12-22).
		mac, box := s.lab.machine("mac"), s.lab.machine("box", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
		mac.up()
		box.up()
		mac.hold(liked("laptops"))
		a1 := liked("a1")
		box.hold(a1)
		for _, public := range []bool{false, true} {
			mac.servedBy(public, true, box)
			for _, how := range []string{"slowly", "never", "with an error"} {
				s.say("Tailscale answers %s, and the box has a public door: %v", how, public)
				for at, whole := 1, false; !whole; at++ {
					asked := 0
					mac.tailnet = func() string {
						if asked++; asked == at {
							return how
						}
						return ""
					}
					var ran []string
					var there, here string
					s.quietly(func() {
						ran = mac.signsIn(a1, at%2 == 0)
						time.Sleep(2 * time.Minute)
						there, here = box.goesBy(a1), mac.goesBy(a1)
					})
					whole = asked < at
					s.say("%d: %s. The box goes by %s login, the laptop by %s", at, strings.Join(ran, "; then "), there, here)
					if there != "the new" && here != "the new" {
						s.judge.broke(loginSurvivesCommands, "Tailscale answered the call %d of a sign-in %s, and he ran %s. The login that he got in the browser is gone: the box goes by %s login, the laptop by %s", at, how, strings.Join(ran, "; then "), there, here)
					}
				}
			}
		}
	}},
	{"an-account-on-hold", virtual, func(s *Stage) {
		d := s.daemon("mac")
		a1 := liked("a1")
		a1.LoginFor = 65 * time.Minute
		d.hold(a1, disliked("a2"))
		d.chat("s1", opus).turn()
		s.set("a1", func(a *Account) { a.OnHold = true })
		s.say("Anthropic puts a1 on hold, and then its token runs out")
		time.Sleep(66 * time.Minute)
		d.chat("s2", opus).turn()
		d.chat("s3", opus).turn()
	}},
	{"a-login-ends-while-its-account-is-spent", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 40, FiveRolls: time.Now().Add(150 * time.Minute)})
		c := d.chat("s1", opus)
		c.turn()
		s.set("a1", func(a *Account) { a.Five = 100 })
		c.turn()
		s.set("a1", func(a *Account) { a.Dead = true })
		s.say("a1 waits for its five hours, and its login ends")
		for range 9 {
			time.Sleep(20 * time.Minute)
			c.turn()
		}
	}},
	{"only-an-account-on-hold-has-room", virtual, func(s *Stage) {
		d := s.daemon("mac")
		a1 := liked("a1")
		a1.LoginFor = 65 * time.Minute
		a2 := disliked("a2")
		a2.Week = 100
		d.hold(a1, a2)
		c := d.chat("s1", opus)
		c.turn()
		s.set("a1", func(a *Account) { a.OnHold = true })
		s.say("a2 has used up its week. Anthropic puts a1 on hold, and then its token runs out")
		time.Sleep(66 * time.Minute)
		for range 6 {
			c.turn()
			time.Sleep(7 * time.Minute)
		}
	}},
	{"claude-code-renews-first", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		a1 := &Account{Name: "a1", Week: 50, LoginFor: 65 * time.Minute}
		mac.hold(a1)
		time.Sleep(65*time.Minute - 5*time.Second)
		s.say("Claude Code, running on the same login, takes its lock to renew it")
		done := mac.claudeCodeRenews(a1, 10*time.Second)
		time.Sleep(6 * time.Second)
		mac.chat("s1", opus).until(5*time.Second, 5)
		<-done
		mac.chat("s2", opus).turn()
		s.say("the login was renewed %d times in all", a1.generation-1)
	}},
	{"a-keychain-that-says-nothing", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(liked("a1"), disliked("a2"))
		if runtime.GOOS == "darwin" { // a browser sign-in on a Mac leaves the login in the Keychain alone
			mac.keep("a1")
		}
		c := mac.chat("s1", opus)
		c.turn()
		mac.busyKeychain = 20 * time.Second
		s.say("the Mac is so busy that its Keychain takes 20 seconds to answer")
		for range 3 {
			c.until(5*time.Second, 5)
			time.Sleep(4 * time.Minute)
		}
		mac.busyKeychain = 0
		c.turn()
	}},
	{"a-codex-token-ends-early", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(30)})
		c := d.chat("x1", gpt)
		c.turn()
		s.set("c1", func(a *Account) { a.revoke() })
		s.say("OpenAI ends the token before its date, as after a change of the plan")
		for _, minutes := range []int{0, 1, 15, 120} {
			time.Sleep(time.Duration(minutes) * time.Minute)
			s.say("%d minutes later", minutes)
			c.turn()
		}
	}},
	{"your-own-codex-login", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		c1 := &Account{Name: "c1", Codex: true, Week: 40, LoginFor: 65 * time.Minute}
		mac.hold(c1)
		// An old record, from when sr copied the login of ~/.codex: it does not say that the login is the pool's own.
		_ = mac.down()
		files := must1(filepath.Glob(filepath.Join(mac.home, ".subrouter/codex/accounts/*.json")))
		for _, file := range files {
			text := must1(os.ReadFile(file))
			must(os.WriteFile(file, regexp.MustCompile(`(?i)"oauth_?credential_?origin": *"[a-z]+",?`).ReplaceAll(text, nil), 0o600))
		}
		mac.up()
		before := c1.generation
		time.Sleep(3 * time.Hour)
		mac.chat("x1", gpt).turn()
		s.say("the login that somebody uses himself was renewed %d times", c1.generation-before)
	}},
}

// keep moves a login from its file into the Keychain, under the name that Claude Code gives it there.
func (m *Machine) keep(account string) {
	dir := m.profile(account)
	file := filepath.Join(dir, ".credentials.json")
	secret := must1(os.ReadFile(file))
	m.lab.mu.Lock()
	m.asked = map[string]bool{}
	m.lab.mu.Unlock()
	must(os.Remove(file))
	m.settle()
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	for item := range m.asked { // the program itself says under which name it looks for it
		m.keychain[item] = string(secret)
	}
	if len(m.asked) == 0 {
		must(os.WriteFile(file, secret, 0o600))
		m.lab.tape.line("(the program did not look into the Keychain)")
	}
	m.asked = nil
}

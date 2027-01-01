//go:build edge

package edge

import (
	"cmp"
	"crypto/sha256"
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
// claude_code_lock.go describes them, asks the provider, stores the new login, and lets go.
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
		m.claudeCodeStores(a, dir)
		m.lab.mu.Unlock()
		for _, l := range locks {
			must(os.RemoveAll(l))
		}
		close(done)
	})
	return done
}

// claudeCodeStores is what Claude Code 2.1.357 was seen to do with a login that it has renewed (2026-12-24). On a Mac it
// goes into an item of the Keychain, and where there was none before, the file is deleted.
func (m *Machine) claudeCodeStores(a *Account, dir string) {
	file, item := filepath.Join(dir, ".credentials.json"), inItsKeychain(dir)
	if runtime.GOOS != "darwin" {
		must(os.WriteFile(file, a.file("max"), 0o600))
		return
	}
	_, had := m.keychain[item]
	if m.keychain[item] = string(a.file("max")); !had {
		_ = os.Remove(file)
	}
}

// file is the login as Claude Code writes it down.
func (a *Account) file(plan string) []byte {
	login := map[string]any{"accessToken": a.access, "refreshToken": a.refresh, "expiresAt": a.expires.UnixMilli(), "scopes": []string{"user:inference", "user:profile"}, "subscriptionType": plan}
	if !a.ends.IsZero() {
		login["refreshTokenExpiresAt"] = a.ends.UnixMilli()
	}
	return must1(json.Marshal(map[string]any{"claudeAiOauth": login}))
}

// rewrites is another program that writes down the same login again and again, with another plan.
func (m *Machine) rewrites(a *Account, d time.Duration) {
	file := filepath.Join(m.profile(a.Name), ".credentials.json")
	for began := time.Now(); time.Since(began) < d; time.Sleep(1300 * time.Millisecond) {
		if text, err := os.ReadFile(file); err == nil {
			plan := `"subscriptionType":"` + []string{"pro", "max"}[int(time.Since(began).Seconds())%2] + `"`
			_ = os.WriteFile(file, plans.ReplaceAll(text, []byte(plan)), 0o600)
		}
	}
}

var plans = regexp.MustCompile(`"subscriptionType": ?"[a-z]+"`)

// write puts the login of an account into its file, as another program than the daemon does it.
func (m *Machine) write(a *Account, plan string) {
	m.lab.mu.Lock()
	text := a.file(plan)
	m.lab.mu.Unlock()
	must(os.WriteFile(filepath.Join(m.profile(a.Name), ".credentials.json"), text, 0o600))
}

// refusalHelps is a turn that must name the command to run, if no account may take it.
func (c *Chat) refusalHelps() {
	if a := c.turn(); a.Code != 200 && !strings.Contains(a.Body, "sr add codex") {
		c.w.judge.broke(refusalNamesAll, "it says neither which login to renew nor how: %s", a.said())
	}
}

// servedBy has this machine give boxes commands: by their public address, over the tailnet, or by both.
func (m *Machine) servedBy(public, tailnet bool, boxes ...*Machine) {
	if m.tailnet = nil; tailnet {
		m.joins().tailnet = func() string { return "" }
	}
	for _, b := range boxes {
		pin, near := b.says("fingerprint", "--sessions", b.sessions()), ""
		address := "https://" + b.private() + ":" + publicPort
		if public {
			address = b.address()
			if tailnet {
				near = b.private()
			}
		}
		m.hasBox(b.name, map[string]any{"address": address, "pin": pin, "near": near, "admin_token": adminToken})
	}
}

func (m *Machine) private() string { return fmt.Sprint(private, m.id) }

// joins puts a machine into the tailnet, a box before it is up: it has an address there too.
func (m *Machine) joins() *Machine {
	m.lab.net.mu.Lock()
	defer m.lab.net.mu.Unlock()
	m.lab.net.owner[m.private()], m.lab.net.names[m.name+".tailnet"] = m.id, m.private()
	return m
}

// has installs a program that the lab stands in for.
func (m *Machine) has(tool string) {
	file := filepath.Join(m.home, "bin", tool)
	must(os.MkdirAll(filepath.Dir(file), 0o700))
	must(os.WriteFile(file, []byte("#!/bin/sh\n"), 0o700))
	m.env["PATH"] = filepath.Dir(file) + ":/usr/bin:/bin"
}

// signsIn is a person who signs in to an account with sr claude addr, and does what he is told if that fails.
func (m *Machine) signsIn(a *Account, first bool) (ran []string) {
	return m.runs("claude addr "+a.Name, first)
}

// runs is a person who runs a command, and then the one that the program tells him to run, a minute after each failure:
// the first that it names, or the last. It is all that he had to run.
func (m *Machine) runs(next string, first bool) (ran []string) {
	for len(ran) < 6 {
		ran = append(ran, next)
		if next = m.tried(next, first); next == "" {
			return ran
		}
		if next == nothingToDo {
			return append(ran, next)
		}
		time.Sleep(time.Minute)
	}
	return append(ran, "and so on")
}

const nothingToDo = "nothing says what to do now"

// tried runs one command, and is what the program tells him to run next: "" once it is done.
func (m *Machine) tried(command string, first bool) (next string) {
	m.has("claude")
	m.has("codex")
	if m.signing, _, _ = strings.Cut(strings.Fields(command)[2], "@"); m.browserHas != "" {
		m.signing = m.browserHas
	}
	said, err := m.tries(strings.Fields(command)...)
	m.notes("somebody runs %s, and it says %q, %v", command, said, err)
	told := toldToRun.FindAllString(fmt.Sprint(said, "\n", err), -1)
	switch {
	case err == nil:
		return ""
	case strings.HasPrefix(command, "codex add") && told == nil:
		return command // whether it says "sign in again" or only what failed
	case told == nil:
		return nothingToDo
	case first:
		return told[0]
	}
	return told[len(told)-1]
}

var toldToRun = regexp.MustCompile(`claude (?:move|addr) [a-z0-9-]+(?: (?:box|one|two))?(?: --[a-z]+)*|codex add [a-z0-9@.]+`)

// browser is Claude Code or Codex as sr starts it. At a sign-in it writes the new login down.
func (m *Machine) browser(c *exec.Cmd) (int, error) {
	env := func(key string) string {
		if c.Env == nil {
			return m.env[key]
		}
		for _, kv := range slices.Backward(c.Env) {
			if value, ok := strings.CutPrefix(kv, key+"="); ok {
				return value
			}
		}
		return ""
	}
	// Where Claude Code 2.1.329 looks for its login. Without a word it is the home of whoever started it.
	home := cmp.Or(env("CLAUDE_SECURESTORAGE_CONFIG_DIR"), env("CLAUDE_CONFIG_DIR"), filepath.Join(m.home, ".claude"))
	switch args := strings.Join(c.Args[1:], " "); {
	case args == "auth login --help":
		return 0, nil
	case args == "auth login --claudeai", args == "login":
		time.Sleep(20 * time.Second)
	case args == "auth status" && exists(filepath.Join(home, ".credentials.json")):
		who := ""
		if a := m.lab.account(m.signing); a != nil {
			who = fmt.Sprintf(`,"email":"%s@example.com","orgId":"%s"`, a.owner(), a.organization())
		}
		_, err := fmt.Fprintf(c.Stdout, `{"loggedIn":true%s}`, who)
		return 0, err
	case args == "setup-token":
		m.lab.set(m.signing, func(a *Account) { a.Setup += "again"; a.issue(time.Now()) })
		_, err := fmt.Fprintln(c.Stdout, m.lab.account(m.signing).Setup)
		return 0, err
	case strings.HasPrefix(args, "--settings "):
		m.lab.tape.line("  Claude Code starts with the login in %s", filepath.Base(home))
		var settings struct{ Env map[string]string }
		must(json.Unmarshal(must1(os.ReadFile(c.Args[2])), &settings))
		m.sends = nil
		for line := range strings.Lines(settings.Env["ANTHROPIC_CUSTOM_HEADERS"]) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), ": ")
			m.sends = append(m.sends, name, value)
		}
		return 0, nil
	default:
		m.notes("claude %s, which the lab does not know", args)
		return 1, nil
	}
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	a := m.lab.account(m.signing)
	a.signIn(time.Now())
	switch {
	case a.Codex:
		return 0, os.WriteFile(filepath.Join(cmp.Or(env("CODEX_HOME"), filepath.Join(m.home, ".codex")), "auth.json"), must1(json.Marshal(a.codexAuth())), 0o600)
	case m.inKeychain:
		m.keychain[inItsKeychain(home)] = string(a.file("max"))
		return 0, nil
	}
	return 0, os.WriteFile(filepath.Join(home, ".credentials.json"), a.file("max"), 0o600)
}

// starts is somebody who starts Claude Code with sr. The chats of what comes back are those of that Claude Code: each of its
// requests has the headers that sr gave it.
func (m *Machine) starts(words ...string) func(name string, headers ...string) *Chat {
	m.has("claude")
	said, err := m.tries(words...)
	m.lab.tape.line("$ sr %s, on %s: %s%s", strings.Join(words, " "), m.name, said, joined(failed(err)))
	sends := m.sends
	return func(name string, headers ...string) *Chat {
		return m.chat(name, opus, slices.Concat(headers, sends)...)
	}
}

func failed(err error) []string {
	if err == nil {
		return nil
	}
	return []string{err.Error()}
}

// breaks breaks the way from a machine to its boxes at one packet, and for so long after it. It counts the packets.
func (l *Lab) breaks(from *Machine, at int, long time.Duration) (crossed *int) {
	crossed = new(int)
	l.net.mu.Lock()
	defer l.net.mu.Unlock()
	l.net.passes = func(id int32, to string) bool {
		if id != from.id || slices.Contains(providers, to) {
			return true
		}
		if *crossed++; *crossed == at && long > 0 {
			l.closed(Trouble{From: from.id, To: to, Err: errSilent}, long)
		}
		return *crossed != at
	}
	return crossed
}

// states is what sr status says of the accounts, without the figures.
func (m *Machine) states() string {
	said, err := m.tries("status")
	return fmt.Sprintf("sr status says, %v:\n%s", err, said)
}

// disturb lets things happen while a command and those after it run, at some of the packets that it sends to a box and at
// some of its connections over the tailnet. A nil draw ends that.
func (l *Lab) disturb(draw *rand.Rand, mac *Machine, boxes []*Machine, a *Account) {
	dir := ""
	if draw != nil {
		dir = mac.folder(a) // asks the machine, over this network
	}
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
	box, long := boxes[draw.IntN(len(boxes))], time.Duration(5+draw.IntN(120))*time.Second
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
	if err != nil || a.Codex || !strings.Contains(string(text), a.refresh) {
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
	m.claudeCodeStores(a, dir)
}

// survived holds a command to its promise: the newest login of the account serves on one machine at least. While somebody
// has not done yet what he was told to do, it may lie unused, and a Codex login may be gone: he was told to sign in again.
func (l *Lab) survived(at []*Machine, a *Account, unused bool, ran string) {
	var by []string
	for _, m := range at {
		how := m.goesBy(a)
		if by = append(by, m.name+" by "+how); how == "the new" {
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
	if !a.Dead && !(unused && (a.Codex || where != "it is nowhere")) {
		l.judge.broke(loginSurvivesCommands, "at %s, %safter %s: nobody goes by the newest login of %s, and %s. %s", time.Now().UTC().Format("Mon 15:04:05"), l.whoRuns(), ran, a.Name, where, strings.Join(by, ", "))
	}
}

// holds is whether some file of this machine has the login of an account as it is now.
func (m *Machine) holds(a *Account) (found bool) {
	_ = filepath.WalkDir(m.home, func(path string, e os.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() && path != m.log.Name() {
			text, _ := os.ReadFile(path)
			found = found || strings.Contains(string(text), a.refresh)
		}
		return nil
	})
	return found
}

// names writes down where a command lets a login go: to the machine that it runs on, and to those that it names.
func (m *Machine) names(args []string) {
	if !slices.ContainsFunc(args, func(arg string) bool { return slices.Contains([]string{"add", "addr", "move", "push"}, arg) }) {
		return
	}
	places := []int32{m.id}
	for _, to := range m.lab.machines {
		if slices.Contains(args, to.name) || m.env["SUBROUTER_CODEX_SERVER"] == to.name {
			places = append(places, to.id)
		}
	}
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	meant := func(a *Account) bool {
		return slices.Contains(args, a.Name) || slices.Contains(args, a.Name+"@example.com")
	}
	if !slices.ContainsFunc(m.lab.accounts, meant) { // he has given it another name
		meant = func(a *Account) bool { return slices.Contains(a.places, m.id) }
	}
	for _, a := range m.lab.accounts {
		if meant(a) {
			a.places = append(a.places, places...)
		}
	}
}

// loginsStay holds each machine to it, once a story or a world is over: no file there has a login that nobody put there.
func (l *Lab) loginsStay() {
	for _, m := range l.machines {
		_ = filepath.WalkDir(m.home, func(path string, e os.DirEntry, err error) error {
			if err != nil || !e.Type().IsRegular() {
				return nil
			}
			text, _ := os.ReadFile(path)
			for _, login := range aLogin.FindAllSubmatch(text, -1) {
				of := func(a *Account) bool {
					return a.Name == string(login[1]) || strings.HasPrefix(a.Setup, string(login[0])) // a newer setup token begins with the older one
				}
				if i := slices.IndexFunc(l.accounts, of); i >= 0 && l.accounts[i].machine != m.id && !slices.Contains(l.accounts[i].places, m.id) {
					a := l.accounts[i]
					l.judge.broke(loginsStayHere, "a login of %s lies on %s, in %s, and nobody has named that machine for it", a.Name, m.name, strings.TrimPrefix(path, m.home))
					return nil
				}
			}
			return nil
		})
	}
}

// aLogin is what Account.issue makes up, or a setup token.
var aLogin = regexp.MustCompile(`\b(?:(?:refresh|tok)-([A-Za-z0-9-]+)-[0-9]+|sk-ant-oat01-[A-Za-z0-9]+)\b`)

// notes writes a line into what this machine logged, for whoever looks into a failure.
func (m *Machine) notes(format string, args ...any) {
	fmt.Fprintf(m.log, "time="+time.Now().UTC().Format("2006-01-02T15:04:05.000Z")+" "+format+"\n", args...)
}

// goesBy is by which of an account's logins this machine sends a turn that names it: the new one, the older one, or no one.
func (m *Machine) goesBy(a *Account) string {
	req := must1(http.NewRequest("POST", "http://"+door+"/v1/messages", strings.NewReader(body(opus, "", "hello"))))
	req.Header.Set("X-Subrouter-Agent", "claude")
	if a.Codex {
		req = must1(http.NewRequest("POST", "http://"+door+"/v1/responses", strings.NewReader(body(gpt, "", "hello"))))
		req.Header.Set("X-Subrouter-Agent", "codex")
	}
	if req.Header.Set("X-Subrouter-Account-ID", a.Name); a.Codex {
		req.Header.Set("X-Subrouter-Account-ID", a.Name+"@example.com")
	}
	if m.bears != "" {
		req.Header.Set("Authorization", "Bearer "+m.bears)
	}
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
	{"a-sign-in-for-a-box-is-cut-short", long, func(s *Stage) {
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
					crossed := s.lab.breaks(mac, at, long)
					s.set("a1", func(a *Account) { a.Dead = old != "works" })
					var ran []string
					var there, here string
					s.quietly(func() {
						ran = mac.signsIn(a1, long > 0)
						time.Sleep(2 * time.Minute)
						if whole = *crossed < at; whole {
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
	{"two-logins-of-one-codex-account", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		copper := &Account{Name: "copper", Codex: true, Week: 40, LoginFor: 65 * time.Minute}
		mac.hold(copper)
		s.say("copper is in the pool, and your own Codex is signed in to it as well, with a login of its own")
		file := filepath.Join(mac.home, ".codex/auth.json")
		must(os.MkdirAll(filepath.Dir(file), 0o700))
		s.set("copper", func(a *Account) { a.signIn(time.Now()) })
		for hour := range 6 {
			s.mu.Lock()
			if hour > 0 {
				copper.spent[copper.refresh] = true
				copper.issue(time.Now())
			}
			copper.InUse = true
			yours := string(must1(json.Marshal(copper.codexAuth())))
			s.mu.Unlock()
			must(os.WriteFile(file, []byte(yours), 0o600))
			// sr status comes in the second in which the pool's login has run out, and so renews it before the daemon does.
			s.mu.Lock()
			ends := time.Until(copper.older[0].expires)
			s.mu.Unlock()
			time.Sleep(ends + time.Second)
			s.quietly(func() { mac.states() })
			time.Sleep(4 * time.Minute)
			s.say("the pool goes by %s login, renewed %d times. Your own file is as Codex wrote it: %v", mac.goesBy(copper), copper.older[0].generation, string(must1(os.ReadFile(file))) == yours)
		}
		s.say("%s", mac.states())
	}},
	{"a-record-of-another-account-is-torn", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		copper, tin := &Account{Name: "copper", Codex: true, Week: 40, WeekRolls: hours(20), LoginFor: 65 * time.Minute}, &Account{Name: "tin", Codex: true, Week: 40, WeekRolls: hours(130), LoginFor: 65 * time.Minute}
		mac.hold(copper, tin)
		x := mac.chat("x1", gpt)
		x.turn()
		records := must1(filepath.Glob(filepath.Join(mac.home, ".subrouter/codex/accounts/*.json")))
		for _, record := range records {
			if text := must1(os.ReadFile(record)); strings.Contains(string(text), tin.refresh) {
				must(os.WriteFile(record, text[:len(text)/2], 0o600))
			}
		}
		s.set("tin", func(a *Account) { a.Dead = true })
		s.say("the disk was full for a moment, and half of tin's record is gone")
		for range 3 {
			time.Sleep(70 * time.Minute)
			x.turn()
		}
		defer func() {
			if stuck := recover(); stuck != nil {
				s.judge.broke(servedWhileAnyoneCan, "one torn record, and the daemon does not start: %v", stuck)
			}
		}()
		mac.restart()
		x.turn()
		s.say("%s", mac.states())
		s.say("he runs %s", mac.runs("codex add tin@example.com", true))
		s.set("copper", func(a *Account) { a.Week = 100 })
		mac.settle()
		x.turn()
		s.say("%s", mac.states())
	}},
	{"the-list-of-claude-profiles-and-its-copy-are-torn", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(liked("harbor"), disliked("meadow"), &Account{Name: "copper", Codex: true, Week: 40})
		c, x := mac.chat("s1", opus), mac.chat("x1", gpt)
		c.turn()
		x.turn()
		time.Sleep(time.Minute)
		files := must1(filepath.Glob(filepath.Join(mac.home, ".subrouter/codex/claude.json*")))
		for _, file := range files {
			text := must1(os.ReadFile(file))
			must(os.WriteFile(file, text[:len(text)/2], 0o600))
		}
		s.say("the list of Claude profiles and the copy beside it are torn, %d files, and the daemon is restarted", len(files))
		defer func() {
			if stuck := recover(); stuck != nil {
				s.judge.broke(servedWhileAnyoneCan, "the daemon does not start: %v", stuck)
			}
		}()
		mac.restart()
		x.turn()
		s.quietly(func() {
			req := must1(http.NewRequest("POST", "http://"+door+"/v1/messages", strings.NewReader(body(opus, "s1", "hello"))))
			req.Header.Set("X-Subrouter-Agent", "claude")
			r := must1(mac.client().Do(req))
			said := string(must1(io.ReadAll(r.Body)))
			_ = r.Body.Close()
			s.tape.mute(false)
			s.say("a Claude turn gets %d, and names both files: %v", r.StatusCode, strings.Contains(said, "claude.json") && strings.Contains(said, "claude.json.last"))
			s.tape.mute(true)
		})
	}},
	{"a-new-name-in-the-middle-of-a-move", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box().joins()
		mac.up()
		box.up()
		harbor, meadow := liked("harbor"), disliked("meadow")
		harbor.LoginFor, meadow.LoginFor = 65*time.Minute, 65*time.Minute
		mac.hold(harbor, meadow, liked("laptops"))
		mac.servedBy(false, true, box)
		for i, a := range []*Account{harbor, meadow} {
			name, then := []string{"lantern", "copper"}[i], []string{"claude move lantern box", "claude move copper --cancel"}[i]
			landed := false
			s.lab.net.mu.Lock()
			s.lab.net.passes = func(from int32, to string) bool {
				if from == mac.id && !slices.Contains(providers, to) && !landed && box.holds(a) {
					landed = true
					s.lab.closed(Trouble{From: mac.id, To: to, Err: errSilent}, time.Minute)
					return false
				}
				return true
			}
			s.lab.net.mu.Unlock()
			_, err := mac.tries("claude", "move", a.Name, "box")
			s.say("he moves %s, and the way breaks for a minute once the box has it: %v, %v", a.Name, landed, err != nil)
			time.Sleep(2 * time.Minute)
			said, err := mac.tries("claude", "rename", a.Name, name)
			s.say("then he renames it: %s %v", said, err)
			said, err = mac.tries(strings.Fields(then)...)
			s.say("and runs %s: %s %v", then, said, err)
		}
		time.Sleep(3 * time.Hour)
		s.say("three hours later the logins have ended: %v, %v", harbor.Dead, meadow.Dead)
	}},
	{"the-disk-is-full-for-an-hour", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor, meadow, copper, tin := liked("harbor"), disliked("meadow"), &Account{Name: "copper", Codex: true, Week: 40, WeekRolls: hours(20)}, &Account{Name: "tin", Codex: true, Week: 40, WeekRolls: hours(130)}
		all := []*Account{harbor, meadow, copper, tin}
		for _, a := range all {
			a.LoginFor = 65 * time.Minute
		}
		mac.hold(all...)
		c, x := mac.chat("s1", opus), mac.chat("x1", gpt)
		c.turn()
		x.turn()
		time.Sleep(50 * time.Minute)
		mac.full.Store(true)
		s.say("the disk is full. A quarter of an hour later every login has to be renewed")
		for range 4 {
			time.Sleep(16 * time.Minute)
			c.turn()
			x.turn()
		}
		s.say("%s", mac.states())
		mac.full.Store(false)
		s.say("there is room again, and an hour later the daemon is updated")
		time.Sleep(time.Hour)
		c.turn()
		x.turn()
		mac.deploy()
		for _, a := range all {
			s.say("%s goes by %s login", a.Name, mac.goesBy(a))
		}
		c.turn()
		x.turn()
	}},
	{"the-list-of-claude-profiles-is-torn", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor, meadow := liked("harbor"), disliked("meadow")
		mac.hold(harbor, meadow)
		c := mac.chat("s1", opus)
		c.turn()
		list := must1(filepath.Glob(filepath.Join(mac.home, ".subrouter/codex/claude*.json")))
		s.say("half of the list of Claude profiles is gone, while the daemon runs: %d file", len(list))
		for _, file := range list {
			text := must1(os.ReadFile(file))
			must(os.WriteFile(file, text[:len(text)/2], 0o600))
		}
		for range 3 {
			c.turn()
			mac.chat("s2", opus).turn()
			time.Sleep(12 * time.Minute)
		}
		s.say("%s", mac.states())
		defer func() {
			if stuck := recover(); stuck != nil {
				s.judge.broke(servedWhileAnyoneCan, "one torn list, and the daemon does not start: %v", stuck)
			}
		}()
		mac.restart()
		c.turn()
	}},
	{"a-file-of-another-claude-login-is-torn", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor, meadow := liked("harbor"), disliked("meadow")
		harbor.LoginFor, meadow.LoginFor = 65*time.Minute, 65*time.Minute
		mac.hold(harbor, meadow)
		c := mac.chat("s1", opus)
		c.turn()
		file := filepath.Join(mac.profile("meadow"), ".credentials.json")
		text := must1(os.ReadFile(file))
		must(os.WriteFile(file, text[:len(text)/2], 0o600))
		s.set("meadow", func(a *Account) { a.Dead = true })
		s.say("half of the file with meadow's login is gone")
		for range 3 {
			time.Sleep(70 * time.Minute)
			c.turn()
		}
		mac.restart()
		c.turn()
		s.say("%s", mac.states())
		s.say("he runs %s", mac.runs("claude addr meadow", true))
		s.set("harbor", func(a *Account) { a.Five = 100 })
		mac.settle()
		c.turn()
	}},
	{"a-login-cannot-be-read-for-a-moment", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor, lantern := liked("harbor"), disliked("lantern")
		mac.hold(harbor, disliked("meadow"))
		c := mac.chat("s1", opus)
		c.turn()
		folder := mac.profile("harbor")
		for i, what := range []string{"somebody adds lantern", "the daemon starts again"} {
			s.say("for ten seconds too many files are open whenever the program opens harbor's login, and %s", what)
			mac.tooMany.Store(folder)
			s.lab.closed(Trouble{To: "the login of harbor"}, 10*time.Second) // no way is closed, and the judge knows
			time.AfterFunc(10*time.Second, func() { mac.tooMany.Store("") })
			[]func(){func() { mac.hold(lantern) }, mac.restart}[i]()
			began := time.Now()
			c.turn()
			s.say("the answer came within a minute: %v", time.Since(began) < time.Minute)
			time.Sleep(20 * time.Minute)
			c.turn()
		}
	}},
	{"he-signs-in-from-inside-a-session", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor, meadow := liked("harbor"), disliked("meadow")
		mac.hold(meadow)
		s.mu.Lock()
		s.add(harbor)
		harbor.machine = mac.id
		s.mu.Unlock()
		dir := mac.profile("meadow")
		mac.env["CLAUDE_CONFIG_DIR"], mac.env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] = dir, dir
		s.say("in a shell of a session that sr claude started on meadow, he runs %s", mac.runs("claude addr harbor --new", true))
		delete(mac.env, "CLAUDE_CONFIG_DIR")
		delete(mac.env, "CLAUDE_SECURESTORAGE_CONFIG_DIR")
		s.say("%s", mac.states())
		for _, a := range []*Account{harbor, meadow} {
			s.say("%s goes by %s login", a.Name, mac.goesBy(a))
		}
	}},
	{"the-active-account-leaves", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(liked("harbor"), disliked("meadow"))
		mac.has("claude")
		time.Sleep(11 * time.Minute)
		for range 2 {
			said, err := mac.tries("claude", "run")
			s.say("sr claude run on %s: %s %v", mac.active(), said, err)
			said, err = mac.tries("claude", "remove", mac.active())
			s.say("%s %v", said, err)
		}
		said, err := mac.tries("claude", "run")
		s.say("sr claude run on %s: %s %v", mac.active(), said, err)
	}},
	{"he-types-a-part-of-a-name", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor, joann := liked("harbor"), &Account{Name: "joann", Codex: true, Week: 40}
		mac.hold(harbor, joann)
		c, x := mac.chat("s1", opus), mac.chat("x1", gpt)
		c.turn()
		x.turn()
		for _, command := range []string{"codex remove ann@example.com", "remove ann@example.com", "remove ann", "claude remove arbor", "claude remove harbo", "claude rename arbor lantern", "claude move arbor --cancel"} {
			said, err := mac.tries(strings.Fields(command)...)
			s.say("sr %s: %s, %v", command, said, err)
		}
		c.turn()
		x.turn()
		s.say("%s", mac.states())
	}},
	{"an-old-name-goes-to-a-new-account", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor := liked("harbor")
		mac.hold(&Account{Name: "meadow", Week: 100, WeekRolls: hours(90)})
		s.mu.Lock()
		s.add(harbor)
		harbor.machine = mac.id
		s.mu.Unlock()
		mac.runs("claude addr harbor --new", true) // a sign-in names its folder after the account, and an import does not
		s.say("%s", mac.says("claude", "rename", "harbor", "lantern"))
		first := harbor.access
		s.mu.Lock()
		harbor.Name = "lantern"
		apart := 50
		again := &Account{Name: "harbor", Week: 20, WeekRolls: hours(120), issued: &apart} // no token like the first one's
		s.add(again)
		again.machine = mac.id
		s.mu.Unlock()
		s.say("he signs in to another account under the old name: %s", mac.runs("claude addr harbor --new", true))
		s.say("lantern goes by its own login: %v, harbor by its own: %v", mac.goesBy(harbor) == "the new" && harbor.access == first, mac.goesBy(again) == "the new")
		s.say("%s", mac.says("claude", "remove", "harbor"))
		s.say("%s", mac.states())
		mac.chat("s1", opus).turn()
	}},
	{"the-active-profile-while-codex-is-out", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor, meadow, copper := liked("harbor"), disliked("meadow"), &Account{Name: "copper", Codex: true, Week: 40}
		mac.hold(harbor, meadow, copper)
		time.Sleep(11 * time.Minute)
		s.say("a bare claude starts on %s", mac.active())
		s.set("copper", func(a *Account) { a.Dead = true })
		mac.chat("x1", gpt).turn()
		s.say("no Codex account can take a turn, and the week of %s is used up", mac.active())
		s.set(mac.active(), func(a *Account) { a.Week = 100 })
		time.Sleep(21 * time.Minute)
		s.say("a bare claude starts on %s", mac.active())
	}},
	{"a-login-of-the-pool-is-copied-by-hand", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		copper := &Account{Name: "copper", Codex: true, Week: 40, LoginFor: 65 * time.Minute}
		mac.hold(copper)
		must(os.MkdirAll(filepath.Join(mac.home, ".codex"), 0o700))
		must(os.WriteFile(filepath.Join(mac.home, ".codex/auth.json"), must1(json.Marshal(copper.codexAuth())), 0o600))
		s.set("copper", func(a *Account) { a.Own, a.InUse = true, true })
		s.say("somebody copied copper's login from the pool into ~/.codex, and works with it")
		x := mac.chat("x1", gpt)
		for range 3 {
			x.refusalHelps()
			time.Sleep(50 * time.Minute)
		}
		s.say("%s", mac.states())
	}},
	{"a-setup-token-on-two-machines", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box().joins()
		mac.up()
		box.up()
		mac.hold(&Account{Name: "meadow", Week: 100, WeekRolls: hours(90)})
		mac.servedBy(false, true, box)
		harbor := &Account{Name: "harbor", Week: 20, WeekRolls: hours(40), Setup: "sk-ant-oat01-" + strings.Repeat("harbor", 8)}
		s.mu.Lock()
		s.add(harbor)
		harbor.machine = mac.id
		s.mu.Unlock()
		said, err := mac.tries("claude", "add", "harbor", "--new", "--token", harbor.Setup)
		s.say("sr claude add harbor: %s %v", said, err)
		c := mac.chat("s1", opus)
		c.turn()
		s.lab.loginsStay() // nobody has sent it to the box yet
		said, err = mac.tries("claude", "push", "harbor", "box", "--copy")
		s.say("sr claude push harbor box --copy: %s %v", said, err)
		time.Sleep(9 * time.Hour) // a usual login has to be renewed by then
		s.say("nine hours later the laptop goes by %s login, the box by %s", mac.goesBy(harbor), box.goesBy(harbor))
		s.say("%s", mac.states())
		s.set("harbor", func(a *Account) { a.Dead = true })
		s.say("somebody revokes the token")
		c.turn()
		s.say("%s", mac.states())
	}},
	{"a-login-ends-in-three-days", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor := liked("harbor")
		mac.hold(harbor)
		for _, days := range []int{28, 8, 4, 2} {
			s.set("harbor", func(a *Account) { a.SignInFor = time.Duration(days) * day })
			mac.runs("claude addr harbor", true)
			s.say("he has signed in, and that ends in %d days", days)
			time.Sleep(9 * time.Hour) // its access token is renewed once
			mac.chat("s1", opus).turn()
			s.say("%s", mac.states())
		}
		s.set("harbor", func(a *Account) { a.Dead, a.SignInFor = true, 0 })
		mac.chat("s2", opus).turn()
		s.say("he runs %s", mac.runs("claude addr harbor", true))
		mac.chat("s2", opus).turn()
		s.say("%s", mac.states())
	}},
	{"a-new-account-serves-at-once", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(&Account{Name: "harbor", Week: 100, WeekRolls: hours(90)}, &Account{Name: "copper", Codex: true, Week: 100, WeekRolls: hours(90)})
		c, x := mac.chat("s1", opus), mac.chat("x1", gpt)
		c.turn()
		x.turn()
		meadow, tin := liked("meadow"), &Account{Name: "tin", Codex: true, Week: 40}
		s.mu.Lock()
		s.add(meadow, tin)
		meadow.machine, tin.machine = mac.id, mac.id
		s.mu.Unlock()
		s.say("both accounts are spent. He signs in to a new one of each kind: %s, %s", mac.runs("claude addr meadow --new", true), mac.runs("codex add tin@example.com", true))
		c.turn()
		x.turn()
	}},
	{"somebody-signs-in-again", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor, copper := liked("harbor"), &Account{Name: "copper", Codex: true, Week: 40}
		mac.hold(harbor, copper)
		c, x := mac.chat("s1", opus), mac.chat("x1", gpt)
		c.turn()
		x.turn()
		s.set("harbor", func(a *Account) { a.Dead = true })
		s.set("copper", func(a *Account) { a.Dead = true })
		s.say("both logins end")
		c.turn()
		x.turn()
		s.say("%s", mac.states())
		s.say("he runs %s", mac.runs("claude addr harbor", true))
		s.say("he runs %s", mac.runs("codex add copper@example.com", true))
		c.turn()
		x.turn()
		s.say("%s", mac.states())
	}},
	// The owner, 2026-12-31, on sr claude addr: "if there's a matching account I'd like it to reject if the account I'm adding isn't the
	// same email". Nobody has told the box whose account harbor is, which it held before that was kept.
	{"the-browser-is-signed-in-to-another-account", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box", "SUBROUTER_PUBLIC_ADMIN=1").box()
		mac.up()
		box.up()
		harbor, meadow := liked("harbor"), disliked("meadow")
		box.hold(harbor)
		mac.hold(meadow)
		mac.knows(box)
		mac.servedBy(true, false, box)
		mac.has("claude")
		c := mac.chat("s1", opus)
		c.turn()
		time.Sleep(time.Minute)
		for _, mac.browserHas = range []string{"meadow", "harbor"} {
			s.say("the browser is signed in to %s, and he signs in to harbor again", mac.browserHas)
			mac.signing = mac.browserHas
			said, err := mac.tries("claude", "addr", "harbor")
			s.say("%s %v", said, err)
			s.say("the box goes by %s login of harbor", box.goesBy(harbor))
			c.turn()
		}
		s.say("%s", mac.states())
	}},
	{"somebody-signs-in-again-into-the-keychain", onAMac, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		mac.inKeychain = true
		harbor := liked("harbor")
		mac.hold(harbor)
		c := mac.chat("s1", opus)
		c.turn()
		for range 2 {
			s.set("harbor", func(a *Account) { a.Dead = true })
			s.say("the login ends, and an earlier one lies in a file")
			c.turn()
			s.say("he runs %s", mac.runs("claude addr harbor", true))
			c.turn()
			time.Sleep(9 * time.Hour)
			c.turn()
		}
	}},
	{"names-change-under-a-chat", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		harbor, meadow := liked("harbor"), disliked("meadow")
		mac.hold(harbor, meadow)
		c := mac.chat("s1", opus)
		c.turn()
		s.say("%s", mac.says("claude", "rename", "harbor", "lantern"))
		c = mac.chat("s2", opus) // the provider's name for the account stays, so the judge starts anew
		c.turn()
		time.Sleep(9 * time.Hour)
		c.turn()
		s.say("%s", mac.states())
		s.say("%s", mac.says("claude", "remove", "lantern"))
		c = mac.chat("s3", opus)
		c.turn()
		c.turn()
		s.say("%s", mac.states())
	}},
	{"a-command-for-a-box-that-cannot-be-found", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box().joins()
		mac.up()
		box.up()
		copper := &Account{Name: "copper", Codex: true, Week: 40}
		mac.hold(copper)
		mac.servedBy(false, true, box)
		s.quietly(func() { box.runs("codex add copper@example.com", true) })
		has := func() string {
			var on []string
			for _, m := range []*Machine{mac, box} {
				if strings.Contains(m.states(), "copper@example.com ") {
					on = append(on, m.name)
				}
			}
			return strings.Join(on, " and ")
		}
		s.say("copper has a login on %s. The box is reached over the tailnet alone, which is down, and he runs, for the box:", has())
		mac.tailnet = func() string { return "with an error" }
		for _, command := range []string{"codex add copper@example.com", "codex remove copper@example.com"} {
			mac.env["SUBROUTER_CODEX_SERVER"], mac.signing = "box", "copper"
			said, err := mac.tries(strings.Fields(command)...)
			delete(mac.env, "SUBROUTER_CODEX_SERVER")
			s.say("%s\n%s, %v", command, said, err)
			if on := has(); on != "mac and box" {
				s.judge.broke(loginSurvivesCommands, "%s was for the box, which could not be found. Now copper has a login on %s alone", command, on)
			}
		}
	}},
	{"a-codex-sign-in-for-a-box", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
		mac.up()
		box.up()
		copper := &Account{Name: "copper", Codex: true, Week: 40}
		box.hold(copper)
		mac.servedBy(true, true, box)
		mac.env["SUBROUTER_CODEX_SERVER"] = "box"
		x := box.chat("x1", gpt)
		x.turn()
		for at, whole := 1, false; !whole; at++ {
			crossed := s.lab.breaks(mac, at, 0)
			s.set("copper", func(a *Account) { a.Dead = true })
			var ran []string
			s.quietly(func() {
				ran = mac.runs("codex add copper@example.com", true)
				time.Sleep(2 * time.Minute)
				whole = *crossed < at
			})
			s.say("%d: he runs %s", at, strings.Join(ran, "; then "))
			x.turn()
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
		// The tailnet is slow, silent or broken for the first connection of a sign-in, then for the second one of the next,
		// and so on. One such answer of Tailscale lost a fresh login (2026-12-22).
		mac, box := s.lab.machine("mac"), s.lab.machine("box", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
		mac.up()
		box.up()
		mac.hold(liked("laptops"))
		a1 := liked("a1")
		box.hold(a1)
		for _, public := range []bool{false, true} {
			mac.servedBy(public, true, box)
			for _, how := range []string{"slowly", "never", "with an error"} {
				s.say("the tailnet answers %s, and the box has a public door: %v", how, public)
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
						s.judge.broke(loginSurvivesCommands, "The tailnet answered connection %d of a sign-in %s, and he ran %s. The login that he got in the browser is gone: the box goes by %s login, the laptop by %s", at, how, strings.Join(ran, "; then "), there, here)
					}
				}
			}
		}
	}},
	{"a-login-ends-while-its-account-is-spent", virtual, func(s *Stage) {
		for n, what := range []string{"its login ends", "Anthropic puts it on hold, and then its token runs out"} {
			d := s.daemon(fmt.Sprintf("mac%d", n))
			a := &Account{Name: fmt.Sprintf("a%d", n), Week: 40, LoginFor: 65 * time.Minute, FiveRolls: time.Now().Add(170 * time.Minute)}
			d.hold(a)
			c := d.chat(fmt.Sprintf("s%d", n), opus)
			c.turn()
			s.set(a.Name, func(a *Account) { a.Five = 100 })
			c.turn()
			s.set(a.Name, func(a *Account) { a.Dead, a.OnHold = n == 0, n == 1 })
			s.say("%s waits for its five hours, and %s", a.Name, what)
			time.Sleep(66 * time.Minute)
			for range 5 {
				c.turn()
				time.Sleep(30 * time.Minute)
			}
			d.(*Machine).leaves()
		}
	}},
	{"only-an-account-on-hold-has-room", virtual, func(s *Stage) {
		d := s.daemon("mac")
		a1 := liked("a1")
		a1.LoginFor = 65 * time.Minute
		d.hold(a1, disliked("a2"))
		c := d.chat("s1", opus)
		c.turn()
		s.set("a1", func(a *Account) { a.OnHold = true })
		s.say("Anthropic puts a1 on hold, and then its token runs out")
		time.Sleep(66 * time.Minute)
		c.turn()
		d.chat("s2", opus).turn()
		s.set("a2", func(a *Account) { a.Week = 100 })
		s.say("a2 has used up its week")
		for range 6 {
			c.turn()
			time.Sleep(7 * time.Minute)
		}
	}},
	{"logins-stay-where-somebody-put-them", virtual, func(s *Stage) {
		// Chats go to every machine's accounts, pages are read, daemons start anew, and one login moves to one of two boxes. The judge
		// looks after every story and world whether a login lies where nobody has named a place for it. Here the tape says where each is.
		mac, one, two := s.lab.machine("mac"), s.lab.machine("one", "SUBROUTER_PUBLIC_ADMIN=1", "SUBROUTER_SHARED_CLIENTS=two").box(), s.lab.machine("two", "SUBROUTER_PUBLIC_ADMIN=1", "SUBROUTER_SHARED_CLIENTS=one").box()
		all := []*Account{liked("harbor"), disliked("meadow"), {Name: "copper", Codex: true, Week: 40}, liked("birch"), disliked("cedar"), {Name: "tin", Codex: true, Week: 40}}
		for i, m := range []*Machine{mac, mac, mac, one, two, two} {
			if m.worker == nil {
				m.up()
			}
			all[i].LoginFor = 65 * time.Minute
			m.hold(all[i])
		}
		mac.servedBy(true, false, one, two)
		mac.knows(one, two)
		one.knows(two)
		two.knows(one)
		tunnel := s.lab.tunnelled("tunnel", one)
		lie := func(when string) {
			s.say("%s", when)
			for _, a := range all {
				var on []string
				for _, m := range s.lab.machines {
					if m.holds(a) {
						on = append(on, m.name)
					}
				}
				s.say("  the login of %s lies on %s", a.Name, strings.Join(on, " and "))
			}
		}
		busy := func() {
			s.quietly(func() {
				for i, m := range []*Machine{mac, one, two, tunnel} {
					for _, a := range all { // each is named once from everywhere, as far as that machine knows it
						m.goesBy(a)
					}
					m.chat(fmt.Sprintf("%s-%d", m.name, i), opus).turn()
				}
				mac.states()
				for _, m := range []*Machine{mac, one, two} {
					m.restart()
				}
				time.Sleep(70 * time.Minute)
				mac.states()
			})
		}
		busy()
		lie("a day like any other")
		said, err := mac.tries("claude", "move", "meadow")
		s.say("he moves meadow and names no place: %s %v", said, err)
		said, err = mac.tries("claude", "move", "harbor", "two")
		s.say("he moves harbor to box two: %s %v", said, err)
		busy()
		lie("an hour later")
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
	{"a-keychain-that-says-nothing", onAMac, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(liked("a1"), disliked("a2"))
		mac.keep("a1") // a browser sign-in on a Mac leaves the login in the Keychain alone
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
	{"a-new-login-waits-for-a-slow-renewal", virtual, func(s *Stage) {
		// A new login waits for whoever renews the old one, up to two minutes. The daemon that takes it had every turn of
		// every account wait with it (found on 2026-12-25).
		mac := s.lab.machine("mac")
		mac.up()
		harbor, meadow := liked("harbor"), disliked("meadow")
		harbor.LoginFor = 65 * time.Minute
		mac.hold(harbor, meadow)
		c := mac.chat("s1", opus, "X-Subrouter-Account-ID", "meadow")
		c.turn()
		time.Sleep(65*time.Minute + time.Second)
		s.mu.Lock()
		s.slowRenewal = 60 * time.Second
		s.mu.Unlock()
		go mac.goesBy(harbor)
		time.Sleep(time.Second)
		s.set("harbor", func(a *Account) { a.signIn(time.Now()) })
		s.say("somebody has signed in to harbor again, while its older login is being renewed")
		taken := make(chan int)
		go func() {
			code, _ := mac.call("POST", "/_subrouter/account-import", harbor.imported())
			taken <- code
		}()
		for range 3 {
			time.Sleep(10 * time.Second)
			began := time.Now()
			c.turn()
			s.say("within a second: %v", time.Since(began) < time.Second)
		}
		s.say("the daemon takes the new login: %d", <-taken)
		s.mu.Lock()
		s.slowRenewal = 0
		s.mu.Unlock()
		s.say("harbor goes by %s login", mac.goesBy(harbor))
		time.Sleep(9 * time.Hour)
		s.say("nine hours later harbor goes by %s login", mac.goesBy(harbor))
	}},
	{"claude-code-keeps-a-login-in-a-locked-keychain", onAMac, func(s *Stage) {
		// Claude Code, running on a login of the pool, takes it into the Keychain, and later the Keychain is locked, as after
		// a night: turns, renewals and a sign-in go on with the file (2026-12-24).
		mac := s.lab.machine("mac")
		mac.up()
		a1 := liked("a1")
		mac.hold(a1)
		c := mac.chat("s1", opus)
		c.turn()
		<-mac.claudeCodeRenews(a1, 2*time.Second)
		s.say("Claude Code has renewed the login, and %d items are in the Keychain", len(mac.keychain))
		c.turn()
		s.say("%d items are left after a turn", len(mac.keychain))
		mac.locked = true
		s.say("the Keychain is locked")
		for range 2 {
			c.turn()
			time.Sleep(9 * time.Hour)
		}
		said, err := mac.tries("claude", "remove", "a1")
		s.say("he removes a1: %s %v", said, err)
		s.set("a1", func(a *Account) { a.Dead = true })
		s.say("the login ends, and he runs %s", mac.runs("claude addr a1", true))
		c.turn()
		mac.locked = false
		said, err = mac.tries("claude", "remove", "a1")
		s.say("the Keychain is open, and he removes a1: %s %v", said, err)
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
	{"your-own-claude-login", virtual, func(s *Stage) {
		// It lies where a bare Claude Code keeps it, which renews it every hour. The pool runs beside it, and in the end has no room.
		mac := s.lab.machine("mac")
		mac.up()
		yours, harbor := &Account{Name: "yours", Week: 10, LoginFor: 65 * time.Minute}, liked("harbor")
		mac.hold(harbor, disliked("meadow"))
		s.mu.Lock()
		s.add(yours)
		yours.Own, yours.InUse, yours.machine = true, true, mac.id
		s.mu.Unlock()
		file := filepath.Join(mac.home, ".claude/.credentials.json")
		must(os.MkdirAll(filepath.Dir(file), 0o700))
		untouched := true
		c := mac.chat("s1", opus)
		for hour := range 5 {
			s.mu.Lock()
			if hour > 0 {
				yours.spent[yours.refresh] = true
				yours.issue(time.Now())
			}
			wrote := yours.file("max")
			s.mu.Unlock()
			must(os.WriteFile(file, wrote, 0o600))
			switch hour {
			case 1:
				mac.restart()
			case 2:
				mac.says("claude", "list")
			case 3: // whichever account a bare Claude Code starts on moves
				s.set("harbor", func(a *Account) { a.Week = 100 })
			case 4:
				s.set("meadow", func(a *Account) { a.Week = 100 })
			}
			c.turn()
			time.Sleep(70 * time.Minute)
			c.turn()
			untouched = untouched && string(must1(os.ReadFile(file))) == string(wrote)
		}
		if s.say("five hours later your own login is as your Claude Code wrote it: %v, and it works: %v", untouched, !yours.Dead); !untouched || yours.Dead {
			s.judge.broke(ownLoginUntouched, "your own login is as your Claude Code wrote it: %v, and it works: %v", untouched, !yours.Dead)
		}
	}},
	{"your-own-codex-login", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		yours, copper := &Account{Name: "yours", Codex: true, Week: 40, LoginFor: 65 * time.Minute}, &Account{Name: "copper", Codex: true, Week: 40, LoginFor: 65 * time.Minute}
		mac.hold(copper)
		// codexRenews is your own Codex, which renews what is in ~/.codex.
		codexRenews := func(a *Account, first bool) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if !first {
				a.spent[a.refresh] = true
				a.issue(time.Now())
			}
			yours.InUse, copper.InUse = a == yours, a == copper
			must(os.MkdirAll(filepath.Join(mac.home, ".codex"), 0o700))
			must(os.WriteFile(filepath.Join(mac.home, ".codex/auth.json"), must1(json.Marshal(a.codexAuth())), 0o600))
		}
		s.mu.Lock()
		s.add(yours)
		yours.Own, yours.machine = true, mac.id
		s.mu.Unlock()
		codexRenews(yours, true)
		x := mac.chat("x1", gpt)
		hours := func(a *Account) {
			for range 3 {
				time.Sleep(70 * time.Minute)
				x.refusalHelps()
				codexRenews(a, false)
				s.say("your own Codex renews its login")
			}
		}
		s.say("you use another account in ~/.codex, and run sr import\n%s", mac.says("import"))
		hours(yours)
		s.say("you hand copper to your own Codex\n%s", mac.says("switch", "copper@example.com"))
		s.set("copper", func(a *Account) { a.Own, a.InUse = true, true })
		s.set("yours", func(a *Account) { a.InUse = false }) // the pool keeps its only copy now
		hours(copper)
		s.say("%s", mac.states())
		s.say("is your own Codex still signed in: %v", !copper.Dead)
	}},
}

// inItsKeychain is the name under which Claude Code keeps the login of a folder in the Keychain.
func inItsKeychain(dir string) string {
	return fmt.Sprintf("Claude Code-credentials-%x", sha256.Sum256([]byte(dir)))[:len("Claude Code-credentials-")+8]
}

// keep moves a login from its file into the Keychain.
func (m *Machine) keep(account string) {
	file := filepath.Join(m.profile(account), ".credentials.json")
	secret := must1(os.ReadFile(file))
	must(os.Remove(file))
	m.lab.mu.Lock()
	m.keychain[inItsKeychain(filepath.Dir(file))] = string(secret)
	m.lab.mu.Unlock()
	m.settle()
}

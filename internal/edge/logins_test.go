//go:build edge

package edge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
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

// write puts the login of an account into its file, as another program than the daemon does it.
func (m *Machine) write(a *Account, plan string) {
	m.lab.mu.Lock()
	text := must1(json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": a.access, "refreshToken": a.refresh, "expiresAt": a.expires.UnixMilli(), "scopes": []string{"user:inference", "user:profile"}, "subscriptionType": plan}}))
	m.lab.mu.Unlock()
	must(os.WriteFile(filepath.Join(m.profile(a.Name), ".credentials.json"), text, 0o600))
}

var logins = []Scenario{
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

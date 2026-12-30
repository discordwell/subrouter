//go:build edge

package edge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func init() { scenarios = append(scenarios, installed...) }

// The program as it is installed: with its supervisor, and with the script that sets a machine up. Both are processes of their own, so
// these stories take real time.
var installed = []Scenario{
	{"a-supervisor-exchanges-its-worker-under-turns", real, func(s *Stage) {
		// One of the accounts is Codex's: a new worker reads those pages before it is ready, and the supervisor waits for half a minute.
		p := s.supervised("box")
		p.hold(liked("a1"), disliked("a2"), &Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(90)})
		chats := []*Chat{p.chat("s1", opus), p.chat("s2", opus), p.chat("s3", opus)}
		for _, c := range chats {
			c.turn()
		}
		for _, step := range []struct {
			words string
			do    func()
			kept  bool // the worker that serves stays the one that it was
		}{
			{"it is updated", func() {}, false},
			{"a setting is changed", func() { p.setting("turns", 32) }, false},
			{"the new build ends at its start", func() {
				must(os.Remove(p.worker()))
				must(os.WriteFile(p.worker(), []byte("#!/bin/sh\nexit 1\n"), 0o700))
			}, true},
		} {
			ends := make(chan struct{})
			s.set("a1", func(a *Account) { a.Next = slices.Repeat([]Answer{{Hold: ends}}, len(chats)) })
			before, whole := p.serving(), atomic.Int32{}
			var under, looks sync.WaitGroup
			var over atomic.Bool
			var asked, shut atomic.Int32
			s.quietly(func() {
				for _, c := range chats {
					under.Go(func() {
						if c.turn().Whole {
							whole.Add(1)
						}
					})
				}
				time.Sleep(300 * time.Millisecond)
				looks.Go(func() { // a new connection at each moment
					for ; !over.Load(); time.Sleep(5 * time.Millisecond) {
						if asked.Add(1); !p.answers() {
							shut.Add(1)
						}
					}
				})
				longer := time.After(1200 * time.Millisecond)
				step.do()
				err := p.reload()
				if (err != nil) != step.kept {
					s.judge.broke(updateWithoutAGap, "%s, and the supervisor says %v", step.words, err)
				}
				// The answers stay under way until somebody has looked ten times since, however long that takes: with a clock for it a
				// slow machine had looked twice (2026-12-30), and usually it is two hundred times.
				for since := asked.Load(); asked.Load() < since+10; {
					time.Sleep(5 * time.Millisecond)
				}
				<-longer
				close(ends)
				under.Wait()
				over.Store(true)
				looks.Wait()
			})
			same := p.serving() == before
			s.say("%s while three answers are under way: %d of them came whole, the address was shut at %d moments, and the worker is the same: %v", step.words, whole.Load(), shut.Load(), same)
			if whole.Load() < 3 || shut.Load() > 0 || same != step.kept {
				s.judge.broke(updateWithoutAGap, "%s: %d of three answers whole, %d of %d looks at the address shut, the same worker %v", step.words, whole.Load(), shut.Load(), asked.Load(), same)
			}
			for _, c := range chats {
				c.turn()
			}
		}
	}},
	{"a-new-daemon-serves-before-anybody-is-pointed-at-it", onLinux, func(s *Stage) {
		p := s.daemon("mac").(*Proc)
		p.has("claude", claudeByHand)
		logs := filepath.Join(p.home, "Library/Logs")
		must(os.MkdirAll(logs, 0o700))
		must(os.Symlink(p.log.Name(), filepath.Join(logs, "subrouter.err.log"))) // where launchd puts what the daemon says
		tries := func(words string) {
			out, code := p.python(quickstart, product("ops/bin/subrouter-quickstart"))
			last := ""
			for line := range strings.Lines(out) {
				if strings.HasPrefix(line, "STOPPED: ") || strings.HasPrefix(line, "Done.") {
					last, _, _ = strings.Cut(strings.TrimSpace(line), ":\n")
				}
			}
			pointed := strings.Contains(string(must1(os.ReadFile(filepath.Join(p.home, ".claude/settings.json")))), p.doorURL)
			s.mu.Lock()
			served := 0
			for _, call := range s.calls {
				if call.Kind == "begun" {
					served++
				}
			}
			s.mu.Unlock()
			seen, _ := os.ReadFile(filepath.Join(p.home, "seen"))
			_ = os.Remove(filepath.Join(p.home, "seen"))
			s.say("%s: the script leaves with %d and says %q. Claude Code is pointed at the daemon: %v. When it was tried it was pointed there: %s", words, code, last, pointed, strings.Join(strings.Fields(string(seen)), ", "))
			if first, _, _ := strings.Cut(string(seen), "\n"); pointed && (served == 0 || first != "no") {
				s.judge.broke(oneRealTurnFirst, "%s: Claude Code is pointed at a daemon that had served %d turns, and at the first try it was pointed there: %s", words, served, first)
			}
		}
		must(os.MkdirAll(filepath.Join(p.home, ".claude"), 0o700))
		must(os.WriteFile(filepath.Join(p.home, ".claude/settings.json"), []byte("{}"), 0o600))
		tries("no account")
		p.hold(liked("a1"))
		s.set("a1", func(a *Account) { a.Dead = true })
		tries("an account whose login has ended")
		s.set("a1", func(a *Account) { a.signIn(time.Now()) })
		p.call("POST", "/_subrouter/account-import", s.account("a1").imported())
		tries("somebody has signed in again")
	}},
}

// runs is a command as somebody gives it, with what it printed and how it left.
func (p *Proc) runs(args ...string) (string, int) {
	c := exec.Command(cmp.Or(p.program, filepath.Join(workFolder, "subrouter")), args...)
	c.Env, c.Dir = append(slices.Clone(p.env), "SUBROUTER_LOCAL_BASE_URL="), p.home // which would have it ask no control.sock
	out, err := c.CombinedOutput()
	if left := (*exec.ExitError)(nil); err != nil && !errors.As(err, &left) {
		panic(fmt.Sprintf("%v: %s", err, out))
	}
	return string(out), c.ProcessState.ExitCode()
}

// quickstart runs the script's last steps, which prove a turn and then point Claude Code at the daemon. Those before them are for macOS.
const quickstart = `
import importlib.machinery, importlib.util, sys
loader = importlib.machinery.SourceFileLoader("quickstart", sys.argv[1])
it = importlib.util.module_from_spec(importlib.util.spec_from_loader(loader.name, loader))
sys.dont_write_bytecode = True
loader.exec_module(it)
it.preflight = it.build = it.install = lambda *given: None
sys.exit(it.main([]))
`

// claudeByHand is claude -p: one turn by the settings that it is given, or by the ones of its home. It notes whether those point anywhere.
const claudeByHand = `#!/usr/bin/python3
import json, os, sys, urllib.request
home = json.load(open(os.path.expanduser("~/.claude/settings.json")))
open(os.path.expanduser("~/seen"), "a").write("yes\n" if home.get("env", {}).get("ANTHROPIC_BASE_URL") else "no\n")
given = json.load(open(sys.argv[sys.argv.index("--settings") + 1])) if "--settings" in sys.argv else home
env = given["env"]
turn = {"model": "claude-opus-5-6", "max_tokens": 32, "stream": True, "messages": [{"role": "user", "content": sys.argv[-1]}]}
head = {"Authorization": "Bearer " + env["ANTHROPIC_AUTH_TOKEN"], "User-Agent": "claude-cli/2.1.354 (external, cli)", "Content-Type": "application/json", "Anthropic-Version": "2023-06-01"}
try:
    said = urllib.request.urlopen(urllib.request.Request(env["ANTHROPIC_BASE_URL"] + "/v1/messages", json.dumps(turn).encode(), head)).read().decode()
except urllib.error.HTTPError as refused:
    sys.exit("API Error: %d" % refused.code)
print("subrouter-ok" if "message_stop" in said else said)
`

// product is a file of this repository that is no Go code, as it is or with the fault that was planted in it.
func product(file string) string {
	planted := filepath.Join(workFolder, "fault", file)
	if _, err := os.Stat(planted); err != nil {
		return must1(filepath.Abs(filepath.Join("../..", file)))
	}
	beside := filepath.Dir(must1(filepath.Abs(filepath.Join("../..", file))))
	for _, other := range must1(os.ReadDir(beside)) {
		_ = os.Symlink(filepath.Join(beside, other.Name()), filepath.Join(filepath.Dir(planted), other.Name()))
	}
	return planted
}

// supervised is a daemon whose worker a supervisor starts, holds the addresses for, and exchanges.
func (s *Stage) supervised(name string) *Proc {
	p := s.daemon(name).(*Proc)
	must(p.down())
	must(os.Symlink(filepath.Join(workFolder, "subrouter"), p.worker()))
	p.args = append([]string{"supervise", "--control-socket", filepath.Join(p.home, "supervisor.sock"), "--worker-bin", p.worker(), "--drain-timeout", "20s", "--"}, p.args[3:]...)
	p.up()
	return p
}

func (p *Proc) worker() string { return filepath.Join(p.home, "worker") }

// reload asks the supervisor for a new worker, as systemd and a deploy do.
func (p *Proc) reload() error {
	c := exec.Command(filepath.Join(workFolder, "subrouter"), append([]string{"supervise", "--reload"}, p.args[1:]...)...)
	c.Env, c.Dir = p.env, p.home
	if out, err := c.CombinedOutput(); err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return nil
}

// serving is the process that serves now, as the supervisor tells it.
func (p *Proc) serving() int {
	var status struct {
		Worker struct{ PID int } `json:"active_worker"`
	}
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(p.home, "supervisor.sock"))
	}}}
	r := must1(c.Get("http://supervisor/_subrouter/supervisor-status"))
	defer r.Body.Close()
	must(json.NewDecoder(r.Body).Decode(&status))
	return status.Worker.PID
}

// answers is whether somebody who connects now gets an answer.
func (p *Proc) answers() bool {
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	r, err := c.Get(p.doorURL + "/_subrouter/ready")
	if err != nil {
		return false
	}
	r.Body.Close()
	return r.StatusCode == 200
}

// setting changes one field of config.json.
func (p *Proc) setting(name string, value any) {
	file, set := filepath.Join(p.home, ".subrouter/config.json"), map[string]any{}
	must(json.Unmarshal(must1(os.ReadFile(file)), &set))
	set[name] = value
	must(os.WriteFile(file, must1(json.Marshal(set)), 0o600))
}

// has puts a program into the machine's own bin folder.
func (p *Proc) has(name, script string) {
	bin := filepath.Join(p.home, "bin")
	must(os.MkdirAll(bin, 0o700))
	must(os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700))
	p.env = append(p.env, "PATH="+bin+":/usr/bin:/bin")
}

// python runs a script on this machine, with what it printed and how it left.
func (p *Proc) python(script string, args ...string) (string, int) {
	c := exec.Command("/usr/bin/python3", append([]string{"-c", script}, args...)...)
	c.Env, c.Dir = p.env, p.home
	out, err := c.CombinedOutput()
	if left := (*exec.ExitError)(nil); err != nil && !errors.As(err, &left) {
		panic(fmt.Sprintf("%v: %s", err, out))
	}
	return string(out), c.ProcessState.ExitCode()
}

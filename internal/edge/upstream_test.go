//go:build edge

package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func init() { scenarios = append(scenarios, fromUpstream...) }

// Somebody who runs the program that this one was forked from, or its last release, puts this one in its place, and later that one again.
// Each story sets the real program of EDGE_UPSTREAM or EDGE_RELEASE up as its README and its installers do, with the settings where they
// stand there.
var fromUpstream = []Scenario{
	{"somebody-comes-from-upstream-by-hand", forked, func(s *Stage) {
		n := s.forker("mac", "state")
		n.put("admin-token", sharedAdmin+"\n")
		n.put("state/codex/servers.json", `{"servers":[{"name":"team","url":"http://100.64.0.9:31415/v1","adminToken":"`+sharedAdmin+`"},{"name":"office","url":"http://192.168.1.9:31415"},{"name":"guests","url":"https://router.example.com","tenantKey":"srt_`+strings.Repeat("0a", 16)+`"}],"default":"team"}`)
		n.env = append(n.env, "SUBROUTER_STATE_DIR="+n.folder, "SUBROUTER_PROXY_TOKEN="+sharedProxy, "SUBROUTER_ADMIN_TOKEN_FILE="+filepath.Join(n.home, "admin-token"),
			"SUBROUTER_CODEX_OVERLOAD_FAILOVER=1", "GOMEMLIMIT=2GiB")
		n.args = []string{"serve", "--addr", fmt.Sprintf("0.0.0.0:%d", n.port), "--account-import-token", sharedImport, "--min-new-session-headroom", "0.2", "--cx-switch-interval", "5m"}
		n.here, n.there = sharedProxy, sharedProxy
		n.comesAndGoes("admin-token", "state/codex/servers.json")
	}},
	{"somebody-comes-from-upstream-with-systemd", forked, func(s *Stage) {
		n := s.forker("box", "lib")
		// What `sudo sr install-systemd --addr 0.0.0.0:31415 --admin-token ...` writes to /etc/default/subrouter. Its unit has systemd open the
		// address, and starts the program with these.
		n.put("default", fmt.Sprintf("SUBROUTER_ADDR=0.0.0.0:%d\nSUBROUTER_STATE_DIR=%[2]s\nSUBROUTER_SESSIONS=%[2]s/sessions.json\nSUBROUTER_TRANSCRIPTS=\nSUBROUTER_TRANSCRIPT_ARGS=\"\"\nSUBROUTER_SR_SWITCH_INTERVAL=10m\nSUBROUTER_ADMIN_TOKEN=\"%s\"\nSUBROUTER_ACCOUNT_IMPORT_TOKEN=\"%s\"\nSUBROUTER_EXTRA_ARGS=\"\"\n",
			n.port, n.folder, sharedAdmin, sharedImport))
		set := map[string]string{}
		for line := range strings.Lines(string(must1(os.ReadFile(filepath.Join(n.home, "default"))))) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			set[name] = strings.Trim(value, `"`)
			n.env = append(n.env, name+"="+set[name])
		}
		n.args = []string{"serve", "--addr", set["SUBROUTER_ADDR"], "--sessions", set["SUBROUTER_SESSIONS"], "--sr-switch-interval", set["SUBROUTER_SR_SWITCH_INTERVAL"]}
		n.socket = must1(must1(net.Listen("tcp", set["SUBROUTER_ADDR"])).(*net.TCPListener).File())
		defer n.socket.Close()
		n.comesAndGoes("default")
	}},
	{"somebody-comes-from-upstream-with-launchd", forked, func(s *Stage) {
		n := s.forker("mac", ".subrouter")
		n.put(".config/subrouter/cloud.json", `{"version":1,"baseUrl":"https://cmux.com","accessToken":"","refreshToken":"","localProxyToken":"`+sharedProxy+`","credentialSource":"local"}`)
		// What install-daemon writes into the plist. launchd gives a daemon its HOME and PATH and nothing else.
		n.args = []string{"serve", "--addr", fmt.Sprintf("127.0.0.1:%d", n.port), "--cloud-config", filepath.Join(n.home, ".config/subrouter/cloud.json"), "--sr-switch-interval", "10m"}
		n.here = sharedProxy
		n.comesAndGoes(".config/subrouter/cloud.json")
	}},
	{"somebody-comes-from-upstream-with-its-supervisor", forked, func(s *Stage) {
		n := s.forker("mac", "lib")
		n.put("lib/worker-config.json", string(must1(json.Marshal(map[string]any{"args": []string{"serve", "--sessions", filepath.Join(n.folder, "sessions.json"), "--admin-token", sharedAdmin},
			"env": map[string]string{"SUBROUTER_PROXY_TOKEN": sharedProxy, "SUBROUTER_ACCOUNT_IMPORT_TOKEN": sharedImport}}))))
		n.env = append(n.env, "SUBROUTER_STATE_DIR="+n.folder)
		n.worker = filepath.Join(n.home, "worker")
		n.args = []string{"supervise", "--addr", fmt.Sprintf("0.0.0.0:%d", n.port), "--control-socket", filepath.Join(n.home, "supervisor.sock"), "--worker-bin", n.worker, "--worker-config", filepath.Join(n.folder, "worker-config.json"),
			"--local-data-socket", filepath.Join(n.home, "data.sock"), "--release-state", filepath.Join(n.folder, "release-state.json"), "--upgrade-inhibit-file", filepath.Join(n.folder, "hold")}
		n.here, n.there = sharedProxy, sharedProxy
		n.comesAndGoes("lib/worker-config.json")
	}},
	{"somebody-comes-from-the-last-release-on-a-mac", released, func(s *Stage) {
		n := s.forker("mac", ".subrouter")
		n.before = "release"
		// What ops/GETTING-STARTED.md of 0.2.0 leaves: install-daemon's job, moved under the supervisor by activate-laptop-supervisor.sh, with
		// what its guide has a person set in worker-config.json. No sr setup, so no token: whoever is on the Mac is served.
		must(os.MkdirAll(filepath.Join(n.folder, "codex"), 0o700))
		n.put(".subrouter/codex/remote.key", "sixteen characters of a key\n")
		n.put(".subrouter/peers.json", `{"peers":[{"name":"box","url":"https://203.0.113.10:31416","token":"srk_`+sharedImport+`","fingerprint":"`+strings.Repeat("0a", 32)+`"}]}`)
		n.put(".subrouter/admission.json", `{"limit":12,"per_account":{"a1":30}}`)
		n.put(".subrouter/worker-config.json", string(must1(json.Marshal(map[string]any{"args": []string{}, "env": map[string]string{"SUBROUTER_AUTO_RESET": "0", "SUBROUTER_RESERVED_ACCOUNTS": "a2=0.1",
			"SUBROUTER_PIN_ONLY_ACCOUNTS": "a9", "SUBROUTER_REMOTE_POOLS_FILE": filepath.Join(n.folder, "peers.json"), "SUBROUTER_PEER_TAILNET": "box=100.64.0.10", "SUBROUTER_HOLD_DEADLINE": "5m"}}))))
		n.env = append(n.env, "SUBROUTER_CLAUDE_SOCKET="+filepath.Join(n.home, "claude.sock"), "SUBROUTER_IDENTITY_ACCOUNT=a1")
		n.worker = filepath.Join(n.home, "worker")
		n.args = []string{"supervise", "--addr", fmt.Sprintf("127.0.0.1:%d", n.port), "--control-socket", filepath.Join(n.home, "supervisor.sock"), "--worker-bin", n.worker, "--worker-stop-grace", "30s", "--ready-timeout", "2m0s",
			"--drain-timeout", "10m0s", "--worker-config", filepath.Join(n.folder, "worker-config.json"), "--"}
		n.comesAndGoes(".subrouter/worker-config.json", ".subrouter/peers.json", ".subrouter/admission.json")
	}},
}

// lan is an address of the made-up machine that is not its loopback: whoever asks there comes from elsewhere.
const lan = "198.51.100.77"

const (
	sharedProxy  = "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c"
	sharedAdmin  = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4"
	sharedImport = "5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f7081"
)

// forker is a machine that upstream's program runs on, and what its clients show for a turn on the machine itself and on another.
type forker struct {
	*Proc
	s           *Stage
	folder      string // of its state
	here, there string
	socket      *os.File // that systemd holds
	chats       []*Chat
	worker      string // the file that a supervisor starts
	before      string // the program that it had: upstream or release
}

func (s *Stage) forker(name, folder string) *forker {
	p := s.daemon(name).(*Proc)
	must(p.down())
	must(os.RemoveAll(filepath.Join(p.home, ".subrouter")))
	must(p.log.Truncate(0))
	p.env = slices.DeleteFunc(p.env, func(kv string) bool { return strings.HasPrefix(kv, "SUBROUTER_AUTO_RESET=") })
	n := &forker{Proc: p, s: s, folder: filepath.Join(p.home, folder), before: "upstream"}
	must(os.MkdirAll(n.folder, 0o700))
	return n
}

func (n *forker) put(file, text string) {
	must(os.MkdirAll(filepath.Dir(filepath.Join(n.home, file)), 0o700))
	must(os.WriteFile(filepath.Join(n.home, file), []byte(text), 0o600))
}

// starts has the machine run one of the two programs, and is what that said in its log.
func (n *forker) starts(program string) func() string {
	file := must1(filepath.EvalSymlinks(filepath.Join(workFolder, program)))
	n.program = file
	if n.worker != "" {
		_ = os.Remove(n.worker)
		must(os.Symlink(file, n.worker))
	}
	n.held = n.socket
	before := len(must1(os.ReadFile(n.log.Name())))
	n.up()
	for deadline := time.Now().Add(10 * time.Second); !n.answers() && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
	}
	return func() string { return string(must1(os.ReadFile(n.log.Name()))[before:]) }
}

// ends stops it. Its clients hold no connection open then, since upstream's supervisor waits for each.
func (n *forker) ends() error {
	for _, c := range n.chats {
		c.client.CloseIdleConnections()
	}
	return n.down()
}

// asks is what one request gets, at an address of the machine and with a token.
func (n *forker) asks(method, at, path, token string, body any) (int, string) {
	raw := must1(json.Marshal(body))
	req := must1(http.NewRequest(method, fmt.Sprintf("http://%s:%d%s", at, n.port, path), strings.NewReader(string(raw))))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	r, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer r.Body.Close()
	return r.StatusCode, strings.TrimSpace(string(must1(io.ReadAll(r.Body))))
}

// opens is what each token opens, here and from another machine.
func (n *forker) opens() map[string]string {
	all := map[string]string{}
	for place, at := range map[string]string{"here": "127.0.0.1", "from another machine": lan} {
		for name, token := range map[string]string{"nothing": "", "the token for turns": sharedProxy, "the administrator's": sharedAdmin, "the one for imports": sharedImport} {
			var opened []string
			for _, ask := range []struct {
				what, method, path string
				body               any
			}{{"turns", "POST", "/v1/messages", json.RawMessage(body(opus, "", "hello"))}, {"commands", "GET", "/_subrouter/accounts", nil}, {"imports", "GET", "/_subrouter/account-import", nil}} {
				if code, _ := n.asks(ask.method, at, ask.path, token, ask.body); code == 200 {
					opened = append(opened, ask.what)
				}
			}
			all[place+", "+name] = strings.Join(opened, ", ")
		}
	}
	return all
}

// comesAndGoes plays upstream's program, this one, a second start of it, and upstream's again, under the same chats. files are those that
// hold the settings of before.
func (n *forker) comesAndGoes(files ...string) {
	s := n.s
	whose := map[string]string{"upstream": "upstream's", "release": "the last release's"}[n.before]
	name := whose + " program"
	upstream := func(play func()) { // which hands a header on that it does not know, and that is no fault of this one
		play()
		s.judge.broken = slices.DeleteFunc(s.judge.broken, func(b Broken) bool { return strings.Contains(b.What, "X-Subrouter-Made-Up") })
	}
	accounts := []*Account{liked("a1"), disliked("a2"), {Name: "c1", Codex: true, Week: 40, WeekRolls: hours(90)}, {Name: "c2", Codex: true, Week: 60, WeekRolls: hours(20)}}
	homes := map[*Chat]string{}
	turns := func(who string) {
		stayed, whole := true, 0
		s.quietly(func() {
			for _, c := range n.chats {
				a := c.turn()
				if a.Whole {
					whole++
				}
				if homes[c] == "" {
					homes[c] = a.By
				}
				stayed = stayed && a.By == homes[c]
			}
		})
		s.say("%s: %d of %d chats are answered, each by the account that it had: %v", who, whole, len(n.chats), stayed)
		if whole < len(n.chats) || !stayed {
			s.judge.broke(warmChatStays, "%s: %d of %d chats were answered, all by their own account: %v", who, whole, len(n.chats), stayed)
		}
	}
	was := map[string]string{}
	var before map[string]string
	upstream(func() {
		env := n.env
		n.env = append(slices.Clone(env), "SUBROUTER_ACCOUNT_IMPORT_TOKEN="+sharedImport) // that has it is no matter where a story does so too
		n.starts(n.before)
		s.quietly(func() {
			for _, a := range accounts {
				s.mu.Lock()
				s.add(a)
				s.mu.Unlock()
				if code, out := n.asks("POST", "127.0.0.1", "/_subrouter/account-import", sharedImport, a.imported()); code != 200 {
					panic(fmt.Sprintf("%s does not take %s: %d %s", name, a.Name, code, out))
				}
			}
			time.Sleep(time.Second)
			must(n.ends())
		})
		n.env = env
		n.starts(n.before)
		for i, model := range []string{opus, opus, gpt, gpt} {
			n.chats = append(n.chats, n.client(fmt.Sprintf("s%d", i), model, "127.0.0.1", n.here))
			if n.there != "" {
				n.chats = append(n.chats, n.client(fmt.Sprintf("t%d", i), model, lan, n.there))
			}
		}
		turns(name)
		s.quietly(func() { before = n.opens() })
		for _, file := range files {
			was[file] = string(must1(os.ReadFile(filepath.Join(n.home, file))))
		}
		must(n.ends())
	})
	generations := func() (all []int) {
		for _, a := range accounts {
			all = append(all, a.generation)
		}
		return all
	}
	logins := generations()
	if n.worker != "" { // a deploy of upstream's puts the new program in the worker's place alone, under a supervisor that goes on
		upstream(func() { n.starts(n.before) })
		must(os.Remove(n.worker))
		must(os.Symlink(filepath.Join(workFolder, "subrouter"), n.worker))
		for _, c := range n.chats {
			c.client.CloseIdleConnections()
		}
		must1(n.supervisor().Post("http://supervisor/_subrouter/upgrade", "", nil)).Body.Close()
		turns("this program under " + whose + " supervisor")
		s.say("where each token opens what it did: %v", n.same(before))
		must(n.ends())
		for _, made := range []string{"config.json", "config.last-good.json", "config.begun.json", "access-tokens.json"} {
			must(os.RemoveAll(filepath.Join(n.folder, made))) // a machine that nobody else reaches gets no access token
		}
	}
	said := n.starts("subrouter")
	turns("this program in its place")
	var now map[string]string
	s.quietly(func() { now = n.opens() })
	for _, who := range slices.Sorted(maps.Keys(before)) {
		if before[who] != now[who] {
			s.say("%s opened %s, and opens %s now", who, orNothing(before[who]), orNothing(now[who]))
		}
	}
	for line := range strings.Lines(said()) {
		if strings.Contains(line, "from before") || strings.Contains(line, "do not count") || strings.Contains(line, "does not know") {
			s.say("its log: %s", strings.TrimSpace(line[max(strings.Index(line, "INFO"), strings.Index(line, "WARN")):]))
		}
	}
	// What these say of the settings. The rest is each command's own story.
	n.reads("status", "Settings of this machine", "From before")
	n.reads("config", " config.json", "from before", "From before")
	n.reads("doctor", " settings ", "fail")
	must(n.ends())
	said = n.starts("subrouter")
	turns("its second start")
	s.say("which takes nothing over again: %v", !strings.Contains(said(), "from before"))
	must(n.ends())
	for _, file := range files {
		if string(must1(os.ReadFile(filepath.Join(n.home, file)))) != was[file] {
			s.judge.broke(updateWithoutAGap, "%s is another one than %s left", file, name)
		}
	}
	s.say("no login was renewed meanwhile: %v", slices.Equal(generations(), logins))
	upstream(func() {
		n.starts(n.before)
		turns(name + " again")
		var again map[string]string
		s.quietly(func() { again = n.opens() })
		s.say("and each token opens there what it did: %v", maps.Equal(again, before))
		must(n.ends())
	})
}

// reads writes on the tape which lines of a command have one of these words.
func (n *forker) reads(command string, words ...string) {
	c := exec.Command(filepath.Join(workFolder, "subrouter"), command)
	c.Env, c.Dir = n.env, n.home
	out, _ := c.CombinedOutput()
	n.s.say("$ sr %s   [exit %d]", command, c.ProcessState.ExitCode())
	for line := range strings.Lines(string(out)) {
		if slices.ContainsFunc(words, func(word string) bool { return strings.Contains(line, word) }) {
			n.s.say("    %s", strings.Join(strings.Fields(line), " ")) // a column is as wide as this run's paths
		}
	}
}

// supervisor is the way to the supervisor's own socket.
func (n *forker) supervisor() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(n.home, "supervisor.sock"))
	}}}
}

// same is whether each token opens what it did, and an administrator's perhaps turns too, which this build gives to every one.
func (n *forker) same(before map[string]string) (yes bool) {
	n.s.quietly(func() {
		now := n.opens()
		yes = !slices.ContainsFunc(slices.Collect(maps.Keys(before)), func(who string) bool { return now[who] != before[who] && now[who] != "turns, "+before[who] })
	})
	return yes
}

func orNothing(what string) string {
	if what == "" {
		return "nothing"
	}
	return what
}

func (n *forker) client(name, model, at, token string) *Chat {
	c := n.chat(name, model)
	if token != "" {
		c.headers = []string{"Authorization", "Bearer " + token}
	}
	c.url = fmt.Sprintf("http://%s:%d", at, n.port)
	return c
}

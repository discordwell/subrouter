//go:build edge

package edge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing/synctest"
	"time"

	"crypto/tls"

	"github.com/discordwell/subrouter/internal/accesstoken"
	older "github.com/discordwell/subrouter/internal/edge/older/program"
	"github.com/discordwell/subrouter/internal/edge/program"
	third "github.com/discordwell/subrouter/internal/edge/third/program"
)

// Lab is one made-up world inside a synctest bubble: the providers, a network, and machines that run the program.
type Lab struct {
	*World
	net      *memNet
	machines []*Machine
	dir      string
	servers  []*http.Server
	began    time.Time
	troubles []Trouble
	stalls   []Trouble        // of open connections alone
	count    int              // turns so far
	due      map[int][]func() // what happens at which turn
	models   []string         // that the chats of a day use
	late     float64          // how many of a day's answers begin late
	asleep   time.Duration    // for how long lids were closed
	unread   *rand.Rand       // draws when Anthropic refuses readings, nil for never
	chats    []*Chat
	putsOff  bool // now and then a provider puts a turn off for up to 45 seconds, as OpenAI did 31 times in half an hour on 2026-12-22
}

// Machine is a computer with a home folder of its own. Its worker is the program's own serve or relay.
type Machine struct {
	lab          *Lab
	id           int32
	name, ip     string
	relays       bool
	bears        string     // the token that its agents bring themselves
	told         []*Machine // whose accounts its daemon can use, when somebody told it of any
	tunnel       bool       // it has no program of ours, only a way to one address, and nothing there holds a turn
	home         string
	env          map[string]string
	args         []string
	worker       *worker
	log          *os.File
	stopped      time.Time
	turn         chan struct{}     // whoever replaces its worker holds it: a second one waits until the first is through
	gone         time.Time         // its part in a story was over
	keychain     map[string]string // macOS: service and account -> secret
	busyKeychain time.Duration     // how long it takes to answer
	locked       bool              // it answers with an error
	release      int               // which version of the program: 0 for the newest, 1 and 2 for those of EDGE_OLD=<commit>,<commit>
	single       time.Time         // since when one program of the newest version runs on it alone, zero while that is not so
	running      int               // how many do
	since        time.Time         // its program's last start, which knows nothing of what was silent before
	forgot       time.Time         // what it had written down of its accounts was lost then
	full         atomic.Bool       // its disk has no room
	tooMany      atomic.Value      // a folder: too many files are open whenever its program opens one in there
	signing      string            // the account that somebody signs in to here
	browserHas   string            // the account that the browser here is signed in to, whatever somebody asks for
	sends        []string          // the headers that sr told the last Claude Code to send with each request
	inKeychain   bool              // Claude Code writes a new login into the Keychain, as it does on a Mac
	tailnet      func() string     // how the tailnet treats its next connection: "", "slowly", "never" or "with an error"
}

type worker struct {
	signals []chan<- os.Signal
	ended   chan error
}

const (
	door       = "127.0.0.1:31415"
	publicPort = "8443"
)

// newLab must be called in a bubble, in a process that does nothing else: the program keeps settings in globals.
func newLab(dir string, ca authority) *Lab {
	l := &Lab{World: newWorld(), net: newMemNet(), dir: dir, began: time.Now()}
	l.World.uses = func(from, to int32) bool { return from == 0 || l.machines[from-1].uses(to) }
	l.lost = func(machine int32, since time.Time) bool {
		return slices.ContainsFunc(l.troubles, func(t Trouble) bool {
			return (t.From == 0 || t.From == machine) && (t.To == "" || t.To == "provider" || slices.Contains(providers, t.To)) && t.Ends.After(since.Add(-time.Second))
		})
	}
	l.comesNow = func(machine int32, since, now time.Time) bool {
		return slices.ContainsFunc(l.stalls, func(t Trouble) bool {
			return machine > 0 && t.To == l.machines[machine-1].name && !t.At.After(since) && now.Sub(t.Ends).Abs() < 2*time.Second
		})
	}
	l.single = func(machine int32, since time.Time) bool {
		return machine > 0 && !l.machines[machine-1].single.IsZero() && !since.Before(l.machines[machine-1].single)
	}
	l.versions = func() string { return strings.TrimRight(" "+l.whoRuns(), " ") }
	for i, name := range providers {
		l.net.names[name] = fmt.Sprintf("192.0.2.%d", i+1)
		l.net.owner[l.net.names[name]] = 0
	}
	l.net.away = func(from int32, to string) error {
		if m := l.me(); m != nil && m.tailnet != nil && strings.HasSuffix(to, ".tailnet") {
			switch m.tailnet() {
			case "slowly":
				time.Sleep(3 * time.Second) // not as long as the daemon waits: which of the two then comes first is no world's to say
			case "never":
				return errSilent
			case "with an error":
				return syscall.EHOSTUNREACH
			}
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, t := range l.troubles {
			if t.stops(from, to, time.Now()) {
				return t.Err
			}
		}
		return nil
	}
	l.net.lag = func(from int32, to string) time.Duration {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, t := range l.troubles {
			if t.slow(from, to, time.Now()) {
				return t.Slow
			}
		}
		return 0
	}
	l.net.unknown = func(name string) { l.only("a look for " + name + ", which nobody here is") }
	net.EdgeNet = l.net
	os.EdgeAlone = true
	os.EdgeFull = func(name string) bool {
		m := l.me()
		return m != nil && m.full.Load() && name != m.log.Name() && !strings.HasPrefix(filepath.Base(name), "said")
	}
	os.EdgeWritten = func(name string) {
		if l.me() != nil {
			_ = os.Chtimes(name, time.Now(), time.Now()) // the system's clock hardly moves while hours pass here
		}
	}
	os.EdgeOpens = func(name string) error {
		if m := l.me(); m != nil {
			if dir, _ := m.tooMany.Load().(string); dir != "" && strings.HasPrefix(name, dir) {
				return syscall.EMFILE
			}
		}
		return nil
	}
	exec.EdgeHelper = func(c *exec.Cmd) bool {
		return l.me() != nil && strings.Contains(strings.Join(c.Args, " "), "settings-cleanup") // it removes a file once Claude Code has ended
	}
	exec.EdgeRun = func(c *exec.Cmd) (int, error) {
		m := l.me()
		switch {
		case m != nil && filepath.Base(c.Path) == "security":
			return m.security(c)
		case m != nil && (filepath.Base(c.Path) == "claude" || filepath.Base(c.Path) == "codex"):
			return m.browser(c)
		}
		return 0, &os.PathError{Op: "fork/exec", Path: c.Path, Err: os.ErrNotExist}
	}
	syscall.EdgeEnviron = func() (all []string, mine bool) {
		m := l.me()
		if m == nil {
			return nil, false
		}
		for _, key := range slices.Sorted(maps.Keys(m.env)) {
			all = append(all, key+"="+m.env[key])
		}
		return all, true
	}
	syscall.EdgeEnv = func(key string) (string, bool, bool) {
		m := l.me()
		if m == nil {
			return "", false, false
		}
		v, ok := m.env[key]
		return v, ok, true
	}
	syscall.EdgeFlock = func(fd, how int) error {
		for {
			if err := syscall.Flock(fd, how|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	signal.EdgeNotify = func(c chan<- os.Signal) {
		if m := l.me(); m != nil && m.worker != nil {
			m.worker.signals = append(m.worker.signals, c)
		}
	}
	go func() {
		// Garbage goes when everything stands still. At any other moment the collector would decide who runs first.
		runtime.EdgeSetMachine(-1) // its own steps are not the world's
		// Some worlds send messages of 9 MB, and two of them once took 11 and 8 GB at the same time, which ended a machine at
		// GitHub.
		var use runtime.MemStats
		for {
			time.Sleep(time.Minute)
			synctest.Wait()
			if runtime.ReadMemStats(&use); use.HeapAlloc > 1<<28 {
				runtime.GC()
			}
		}
	}()
	slog.SetDefault(slog.New(perMachine{l, nil}))
	for _, name := range providers {
		listener, err := l.net.Listen("tcp", l.net.names[name]+":443")
		if err != nil {
			panic(err)
		}
		s := &http.Server{Handler: l.World, ConnContext: withWire, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0)}
		l.servers = append(l.servers, s)
		go s.Serve(wires{listener, &tls.Config{Certificates: []tls.Certificate{ca.cert}}, l.World})
	}
	return l
}

// me is the machine that the calling goroutine runs on.
func (l *Lab) me() *Machine {
	if id := runtime.EdgeMachine(); id > 0 && int(id) <= len(l.machines) {
		return l.machines[id-1]
	}
	return nil
}

// perMachine writes what a machine logs into that machine's own file, which a person reads after a failure.
type perMachine struct {
	l     *Lab
	attrs []slog.Attr
}

func (h perMachine) Enabled(context.Context, slog.Level) bool { return true }
func (h perMachine) WithGroup(string) slog.Handler            { return h }
func (h perMachine) WithAttrs(a []slog.Attr) slog.Handler {
	return perMachine{h.l, append(slices.Clip(h.attrs), a...)}
}
func (h perMachine) Handle(ctx context.Context, r slog.Record) error {
	if m := h.l.me(); m != nil {
		r.AddAttrs(h.attrs...)
		return slog.NewTextHandler(m.log, nil).Handle(ctx, r)
	}
	return nil
}

// machine makes a computer. env is its settings, K=V.
func (l *Lab) machine(name string, env ...string) *Machine {
	id := int32(len(l.machines) + 1)
	m := &Machine{lab: l, id: id, name: name, ip: fmt.Sprintf("198.51.100.%d", id), home: filepath.Join(l.dir, fmt.Sprintf("m%d", id)), turn: make(chan struct{}, 1)}
	m.keychain = map[string]string{}
	m.another()
	m.env = map[string]string{"HOME": m.home, "PATH": "/usr/bin:/bin", "TMPDIR": m.home, "SUBROUTER_AUTO_RESET": "1"}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m.env[k] = v
	}
	must(os.MkdirAll(filepath.Join(m.home, ".subrouter/codex"), 0o700))
	m.log = must1(os.Create(filepath.Join(m.home, "log")))
	m.args = []string{"serve", "--addr", door, "--sessions", filepath.Join(m.home, ".subrouter/sessions.json"), "--shutdown-timeout", "20s"}
	l.net.mu.Lock()
	l.net.names[name] = m.ip
	l.net.owner[m.ip] = id
	l.net.mu.Unlock()
	l.machines = append(l.machines, m)
	must(os.WriteFile(filepath.Join(m.home, ".subrouter/access-tokens.json"), labsToken(), 0o600))
	return m
}

// adminToken is the token that the lab gives each machine commands with, and labsToken the list with it alone. It is written down
// and not minted, since a draw of a random number at the start would change what every world draws after it.
const adminToken = "srk_e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1"

func labsToken() []byte {
	return must1(json.Marshal(map[string]any{"version": 1, "tokens": []accesstoken.Token{{Name: "the-lab", Role: accesstoken.RoleAdmin,
		Hash: accesstoken.HashSecret(adminToken), Prefix: adminToken[:8], CreatedAt: time.Now(), ExpiresAt: time.Now().Add(1000 * day)}}}))
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func must1[T any](v T, err error) T {
	must(err)
	return v
}

// security is the two commands of macOS's own tool that the program runs.
func (m *Machine) security(c *exec.Cmd) (int, error) {
	flags := map[string]string{}
	for i := 2; i+1 < len(c.Args); i++ {
		if strings.HasPrefix(c.Args[i], "-") {
			flags[c.Args[i]] = c.Args[i+1]
		}
	}
	if m.busyKeychain > 0 {
		time.Sleep(m.busyKeychain)
	}
	if m.locked {
		return 36, nil
	}
	item := flags["-s"]
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	secret, found := m.keychain[item]
	switch {
	case !found:
		if c.Stderr != nil {
			fmt.Fprintln(c.Stderr, "security: SecKeychainSearchCopyNext: The specified item could not be found in the keychain.")
		}
		return 44, nil
	case c.Args[1] == "find-generic-password":
		fmt.Fprintln(c.Stdout, secret)
	case c.Args[1] == "delete-generic-password":
		delete(m.keychain, item)
	}
	return 0, nil
}

// version is the program that this machine runs now.
func (m *Machine) version() func(args ...string) error {
	return []func(args ...string) error{program.Run, older.Run, third.Run}[m.release]
}

// up starts a worker and waits until it answers.
// readingsFail has Anthropic refuse to show how much of an account is used, by account and in stretches. After the update of
// 2026-12-23 at 08:49 UTC the resets of 15 of 22 accounts were unknown for four to six minutes, most of them once and all
// within a quarter of an hour. One refused reading does that: the daemon asks for that account again after five minutes.
func (l *Lab) readingsFail(m *Machine) {
	if l.unread == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, a := range l.accounts {
		if a.machine == m.id && !a.Codex && l.unread.IntN(3) > 0 {
			from := time.Now().Add(time.Duration(60+l.unread.IntN(11*60)) * time.Second)
			a.Refused = append(a.Refused, span{from, from.Add(time.Duration(60+l.unread.IntN(60)) * time.Second)})
		}
	}
}

func (m *Machine) up() {
	m.writes(func(map[string]any) {})
	m.lab.readingsFail(m)
	m.lab.mu.Lock()
	m.since = time.Now()
	newest := m.release == 0
	if m.running++; m.running == 1 && newest {
		m.single = m.since
	} else {
		m.single = time.Time{}
	}
	m.lab.mu.Unlock()
	w, run := &worker{ended: make(chan error, 1)}, m.version()
	m.worker = w
	go func() {
		runtime.EdgeSetMachine(m.id)
		err := run(m.args...)
		if err != nil {
			slog.Error("the worker ended", "error", err)
		}
		m.lab.mu.Lock()
		if m.running--; m.running == 1 && m.worker != w && m.release == 0 {
			m.single = time.Now()
		} else {
			m.single = time.Time{}
		}
		m.lab.mu.Unlock()
		w.ended <- err
		close(w.ended) // whoever asks later is not kept waiting
	}()
	for range 200 + int(m.busyKeychain.Seconds())*100 { // it asks the Keychain about each account first
		time.Sleep(50 * time.Millisecond)
		select {
		case err := <-w.ended:
			m.stuck("the program ended at its start: %v", err)
		default:
		}
		if code, _ := m.call("GET", "/_subrouter/health", nil); code == 200 || m.relays && code != 0 {
			return
		}
	}
	m.stuck("the program did not answer its health route within 10 seconds")
}

// stuck ends a world that could not be set up, with the last that the machine logged.
func (m *Machine) stuck(format string, args ...any) {
	log, _ := os.ReadFile(m.log.Name())
	panic(fmt.Sprintf("%s: %s\n%s", m.name, fmt.Sprintf(format, args...), log[max(0, len(log)-4000):]))
}

// down asks the worker to leave, and returns once it has left.
func (m *Machine) down() error { return m.worker.down() }

func (w *worker) down() error {
	w.signal(syscall.SIGTERM)
	return <-w.ended
}

func (w *worker) signal(s os.Signal) {
	for _, c := range w.signals {
		c <- s
	}
}

// deploy starts the next worker beside this one, as the supervisor does: this one retires, and leaves when nobody is
// connected to it any more, neither at its own door nor at a box's public one (PATCHES §151.3).
func (m *Machine) deploy() {
	defer m.alone()()
	m.another()
	m.event("deploys")
	old, its, public := m.worker, m.lab.net.listener(m.id, door), m.lab.net.listener(m.id, "0.0.0.0:"+publicPort)
	m.up()
	// The supervisor keeps the worker that it has until the next one is ready. The older builds may take ten minutes.
	for began := time.Now(); m.release == 0 && !m.relays; time.Sleep(100 * time.Millisecond) {
		if code, _ := m.call("GET", "/_subrouter/ready", nil); code == 200 {
			break
		}
		if time.Since(began) > 30*time.Second { // supervise's --ready-timeout
			m.stuck("an update does not go through: the next worker is not ready after half a minute")
		}
	}
	old.signal(syscall.SIGUSR1)
	go func() {
		for m.lab.net.connected(its) || public != nil && m.lab.net.connected(public) {
			time.Sleep(5 * time.Second)
		}
		_ = old.down()
	}()
}

// alone waits until nobody else replaces the machine's worker. Two restarts that ran into each other left the machine "away" for
// the rest of a world, in which nothing was judged any more (2026-12-23).
func (m *Machine) alone() func() {
	m.turn <- struct{}{}
	return func() { <-m.turn }
}

// restart stops the worker and starts it again: for as long as that takes, nothing answers.
func (m *Machine) restart() {
	defer m.alone()()
	m.stop()
	m.start()
}

// event says on a world's tape what happens to a machine.
func (m *Machine) event(what string) {
	if m.lab.tape.clock {
		if *old {
			what += ", on " + versionNames[m.release]
		}
		m.lab.tape.line("==== %s %s", m.name, what)
	}
}

// stop and start are a restart in two halves.
func (m *Machine) stop() {
	m.event("stops")
	m.stopped = time.Now()
	m.lab.mu.Lock()
	m.lab.troubles = append(m.lab.troubles, Trouble{To: m.name, At: m.stopped, Ends: m.stopped.Add(1000 * time.Hour), Err: syscall.ECONNREFUSED})
	m.lab.mu.Unlock()
	_ = m.down()
}

func (m *Machine) start() {
	m.another()
	m.event("starts")
	m.up()
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	for i := range m.lab.troubles {
		if t := &m.lab.troubles[i]; t.To == m.name && t.At.Equal(m.stopped) {
			t.Ends = time.Now()
		}
	}
}

// lid closes the lid of the machine for a while. Its programs and timers stand still, and when it opens again its
// connections are dead and its network comes back a few seconds later.
func (m *Machine) lid(d time.Duration) {
	m.event("closes its lid")
	m.lab.net.lose(m.id, "", true)
	runtime.EdgeLid(int64(d))
	m.lab.mu.Lock()
	m.lab.asleep += d
	m.lab.mu.Unlock()
	now := time.Now()
	m.lab.mu.Lock()
	m.lab.troubles = append(m.lab.troubles, Trouble{From: m.id, At: now.Add(-d), Ends: now.Add(5 * time.Second), Err: noName})
	m.lab.mu.Unlock()
}

// client is an HTTP client on this machine.
func (m *Machine) client() *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: m.dial, IdleConnTimeout: 90 * time.Second}}
}

func (m *Machine) dial(ctx context.Context, network, address string) (net.Conn, error) {
	was := runtime.EdgeMachine()
	runtime.EdgeSetMachine(m.id)
	defer runtime.EdgeSetMachine(was)
	return m.lab.net.Dial(ctx, &net.Dialer{}, network, address)
}

// call asks the daemon as its owner does.
func (m *Machine) call(method, path string, body any) (int, []byte) {
	return ask(m.client(), method, "http://"+door+path, body)
}

func ask(c *http.Client, method, url string, body any) (int, []byte) {
	defer c.CloseIdleConnections()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, url, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+adminToken)
	req.Header.Set("Content-Type", "application/json")
	r, err := c.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, b
}

// codexAuth is the login as Codex writes it down.
func (a *Account) codexAuth() any {
	return map[string]any{"auth_mode": "chatgpt", "last_refresh": at(time.Now()), "tokens": map[string]string{"access_token": a.access, "refresh_token": a.refresh, "id_token": a.access, "account_id": "ws-" + a.owner()}}
}

// imported is an account as `sr add` hands it to a daemon.
func (a *Account) imported() any {
	if a.Codex {
		return map[string]any{"provider": "codex", "codex": map[string]any{"email": a.Name + "@example.com", "addedAt": at(time.Now()), "oauthCredentialOrigin": "isolated", "auth": a.codexAuth()}}
	}
	return map[string]any{"provider": "claude", "claude": map[string]any{"name": a.Name, "credential": map[string]any{"accessToken": a.access, "refreshToken": a.refresh,
		"subscriptionType": cmp.Or(a.Plan, "max"), "rateLimitTier": map[string]string{"": "default_claude_max_20x", "max": "default_claude_max_5x", "pro": "default_claude_ai"}[a.Plan], "scopes": []string{"user:inference", "user:profile"}, "expiresAt": a.expires.UnixMilli()}}}
}

// hold gives accounts to the machine, which reads their limits.
func (m *Machine) hold(accounts ...*Account) {
	m.lab.mu.Lock()
	m.lab.add(accounts...)
	m.lab.mu.Unlock()
	for _, a := range accounts {
		a.machine, a.places = m.id, append(a.places, m.id)
		if code, out := m.call("POST", "/_subrouter/account-import", a.imported()); code >= 300 {
			m.stuck("does not take %s: %d %s", a.Name, code, out)
		}
	}
	m.settle()
}

// settle has the daemon read every account now, as sr status does.
func (m *Machine) settle() {
	m.call("GET", "/_subrouter/usage-status?refresh=1", nil)
	time.Sleep(150 * time.Millisecond)
}

func (m *Machine) sr(...string) { panic("sr runs beside the real binary only") }

// chat is a conversation of an agent on this machine.
func (m *Machine) chat(name, model string, headers ...string) *Chat {
	if m.bears != "" {
		headers = append(headers, "Authorization", "Bearer "+m.bears)
	}
	c := &Chat{w: m.lab.World, client: m.client(), dial: m.dial, url: "http://" + door, from: m, name: name, model: model, headers: headers}
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	m.lab.chats = append(m.lab.chats, c)
	return c
}

// slept is how long a lid was closed so far.
func (c *Chat) slept() time.Duration {
	if c.from == nil {
		return 0
	}
	c.w.mu.Lock()
	defer c.w.mu.Unlock()
	return c.from.lab.asleep
}

// open is whether the way from one machine to another, or to the providers, was open all through a stretch of time.
func (l *Lab) open(from *Machine, to string, began, ended time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range l.troubles {
		if t.At.Before(ended.Add(time.Nanosecond)) && t.Ends.After(began) && (t.From == 0 || t.From == from.id) && (t.To == "" || t.To == to) {
			return false
		}
	}
	return true
}

// uses is whether a machine's daemon was told of another machine.
func (m *Machine) uses(id int32) bool {
	return id == m.id || m.relays || len(m.told) == 0 || slices.Contains(m.told, m.lab.machines[id-1])
}

// reaches is whether an agent's machine could use the accounts of another one, all through a stretch of time. A daemon
// passes a turn on once. A relay has no accounts, and a box that it reaches may pass its turn on once too.
func (m *Machine) reaches(id int32, began, ended time.Time) bool {
	l, to := m.lab, m.lab.machines[id-1]
	if !l.open(to, "provider", began, ended) {
		return false
	}
	if !m.uses(id) {
		return false
	}
	if to == m || l.open(m, to.name, began, ended) {
		return true
	}
	return m.relays && slices.ContainsFunc(l.machines, func(by *Machine) bool {
		return by != m && by != to && !by.relays && l.open(m, by.name, began, ended) && l.open(by, to.name, began, ended)
	})
}

// silentSince is when the way from here to a machine closed, if it is closed now.
func (m *Machine) silentSince(id int32, now time.Time) (since time.Time, silent bool) {
	to := m.lab.machines[id-1].name
	m.lab.net.mu.Lock()
	heard := m.lab.net.heard[fmt.Sprint(m.id, " ", to)]
	m.lab.net.mu.Unlock()
	defer func() {
		if silent && heard.After(since) && heard.Before(now) {
			since = heard // a gateway that refuses new connections leaves the open ones alone
		}
	}()
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	for at, more := now, true; more; at = since.Add(-time.Nanosecond) { // one trouble may follow another without a gap
		more = false
		for _, t := range m.lab.troubles {
			if t.stops(m.id, to, at) && (!silent || t.At.Before(since)) {
				since, silent, more = t.At, true, true
			}
		}
	}
	return
}

// onlineSince is when this machine's own last outage or sleep ended.
func (m *Machine) onlineSince(now time.Time) (since time.Time) {
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	for _, t := range m.lab.troubles {
		if t.From == m.id && t.To == "" && t.Ends.After(since) && !t.Ends.After(now) {
			since = t.Ends
		}
	}
	return
}

// troubled is whether any way was closed in a stretch of time or shortly before it, and whether one is closed still.
func (l *Lab) troubled(began, ended time.Time) (ever, still bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range l.troubles {
		if !t.At.After(ended) && t.Ends.Add(time.Minute).After(began) {
			ever, still = true, still || t.Ends.After(ended)
		}
	}
	return
}

// noName is a lookup that finds nothing, as when a network is gone.
var noName = &net.DNSError{Err: "no such host", Name: "anything", IsNotFound: true}

// holdsUp keeps what a machine sends to another one on its way for a while, on the connections that it has.
func (l *Lab) holdsUp(from *Machine, to string, d time.Duration) {
	t := Trouble{From: from.id, To: to, At: time.Now(), Ends: time.Now().Add(d)}
	if l.tape.clock {
		l.tape.line("==== what %s sends to %q on open connections stands still for %v", from.name, to, d)
	}
	l.mu.Lock()
	l.stalls = append(l.stalls, t)
	l.mu.Unlock()
	l.net.holdsUp(from.id, to, d)
}

// stalled is for how long in this time an open connection of a machine stood still.
func (l *Lab) stalled(from int32, began, ended time.Time) (stood time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range l.stalls {
		if from == t.From {
			at, ends := t.At, t.Ends
			if began.After(at) {
				at = began
			}
			if ended.Before(ends) {
				ends = ended
			}
			stood = max(stood, ends.Sub(at))
		}
	}
	return
}

// closed closes a way from now on.
func (l *Lab) closed(t Trouble, d time.Duration) {
	t.At = time.Now()
	t.Ends = t.At.Add(d)
	if l.tape.clock {
		l.tape.line("==== machine %d (0 for all) and %q: %v %v for %v", t.From, t.To, t.Err, t.Slow, d)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.troubles = append(l.troubles, t)
}

// box makes this machine one that serves others too: it opens a public door, and only a token opens that.
func (m *Machine) box() *Machine {
	m.args = append(m.args, "--public-addr", "0.0.0.0:"+publicPort)
	m.bears = "the-proxy-token-of-" + m.name
	m.env["SUBROUTER_PROXY_TOKEN"] = m.bears
	return m
}

// writes changes config.json, by which the daemon goes.
func (m *Machine) writes(change func(set map[string]any)) {
	path := filepath.Join(m.home, ".subrouter/config.json")
	if m.relays {
		return
	}
	public := ""
	if i := slices.Index(m.args, "--public-addr"); i > 0 {
		public = m.args[i+1]
	}
	set := inTheFile(m.env, public)
	if text, err := os.ReadFile(path); err == nil && json.Unmarshal(text, &set) != nil {
		return // torn: the daemon goes by its last good copy
	}
	change(set)
	must(os.WriteFile(path+".new", must1(json.Marshal(set)), 0o600))
	must(os.Rename(path+".new", path))
}

// goesLast is the owner of an account of this machine who has it go last.
func (m *Machine) goesLast(a *Account) {
	name := a.Name
	if a.Codex {
		name += "@example.com"
	}
	m.says("config", "set", "accounts."+name+".last", "true")
	m.lab.set(a.Name, func(a *Account) { a.Last = true })
}

// inTheFile is config.json for the settings that a machine was given as an environment.
func inTheFile(env map[string]string, public string) map[string]any {
	set := map[string]any{"start_codex_weeks": env["SUBROUTER_SELF_START_WEEK"] != "0", "public_admin": env["SUBROUTER_PUBLIC_ADMIN"] == "1"}
	if claims := env["SUBROUTER_AUTO_RESET"]; claims != "" { // else nobody has said it
		set["claim_resets"] = claims == "1"
	}
	if token := env["SUBROUTER_PROXY_TOKEN"]; token != "" {
		set["token"] = token
	}
	if public != "" {
		set["public_listen"] = public
	}
	accounts := map[string]any{}
	for _, name := range strings.FieldsFunc(env["SUBROUTER_PIN_ONLY_ACCOUNTS"], func(r rune) bool { return r == ',' }) {
		accounts[name] = map[string]any{"pinned_only": true}
	}
	for _, kept := range strings.Split(env["SUBROUTER_RESERVED_ACCOUNTS"], ",") {
		if name, share, ok := strings.Cut(kept, "="); ok {
			accounts[name] = map[string]any{"keep": must1(strconv.ParseFloat(share, 64))}
		} else if name != "" {
			accounts[name] = map[string]any{"keep": 0.05} // what it is when nobody says how much
		}
	}
	set["accounts"] = accounts
	return set
}

// hasBox writes fields of the record of a box down, beside those that are there.
func (m *Machine) hasBox(name string, fields map[string]any) {
	m.writes(func(set map[string]any) {
		boxes, _ := set["boxes"].([]any)
		i := slices.IndexFunc(boxes, func(b any) bool { return b.(map[string]any)["name"] == name })
		if i < 0 {
			i, boxes = len(boxes), append(boxes, map[string]any{"name": name})
		}
		maps.Copy(boxes[i].(map[string]any), fields)
		set["boxes"] = boxes
	})
}

// says runs a command of the program on this machine, and is what it printed.
func (m *Machine) says(args ...string) string {
	said, err := m.tries(args...)
	if err != nil {
		m.stuck("subrouter %s: %v\n%s", strings.Join(args, " "), err, said)
	}
	return said
}

func (m *Machine) tries(args ...string) (string, error) {
	m.names(args)
	was, errors, id := os.Stdout, os.Stderr, runtime.EdgeMachine()
	out := must1(os.CreateTemp(m.home, "said"))
	defer os.Remove(out.Name())
	os.Stdout, os.Stderr = out, out
	runtime.EdgeSetMachine(m.id)
	err := m.version()(args...)
	runtime.EdgeSetMachine(id)
	os.Stdout, os.Stderr = was, errors
	text, _ := os.ReadFile(out.Name())
	return strings.TrimSpace(string(text)), err
}

func (m *Machine) sessions() string { return filepath.Join(m.home, ".subrouter/sessions.json") }

// token mints one of a role, and is the secret.
func (m *Machine) token(name, role string) string {
	said := m.says("token", "mint", name, "--role", role, "--sessions", m.sessions())
	secret := regexp.MustCompile(`srk_[0-9a-f]{64}`).FindString(said)
	if secret == "" {
		m.stuck("no token in what it says: %s", said)
	}
	return secret
}

func (m *Machine) address() string { return "https://" + m.ip + ":" + publicPort }

// knows tells this machine of its boxes, as sr box add does.
func (m *Machine) knows(boxes ...*Machine) {
	m.told = boxes
	for _, b := range boxes {
		token := b.token("for-"+m.name, "peer")
		m.hasBox(b.name, map[string]any{"address": b.address(), "token": token, "pin": b.says("fingerprint", "--sessions", b.sessions()), "shares_clients": m.shares(b.name)})
	}
	time.Sleep(time.Minute) // a daemon reads the file again by itself, and then asks each peer for its accounts
}

func (m *Machine) shares(box string) bool {
	return slices.Contains(strings.Split(m.env["SUBROUTER_SHARED_CLIENTS"], ","), box)
}

// rented is a machine without accounts, whose relay goes to these boxes. Its token is minted at the first and shared.
func (l *Lab) rented(name string, boxes ...*Machine) *Machine {
	m := l.machine(name)
	m.relays = true
	file := filepath.Join(m.home, "token")
	must(os.WriteFile(file, []byte(boxes[0].token(name, "membership")+"\n"), 0o600))
	m.args = []string{"relay", "--listen", door, "--token-file", file}
	for _, b := range boxes {
		m.args = append(m.args, "--box", b.address()+"#"+b.says("fingerprint", "--sessions", b.sessions()))
	}
	time.Sleep(time.Minute) // until the other boxes know the token
	m.up()
	return m
}

// boxes are two that serve each other's accounts and each other's clients.
func (l *Lab) boxes(one, two []*Account) (*Machine, *Machine) {
	a, b := l.machine("one", "SUBROUTER_SHARED_CLIENTS=two").box(), l.machine("two", "SUBROUTER_SHARED_CLIENTS=one").box()
	a.up()
	b.up()
	a.hold(one...)
	b.hold(two...)
	a.knows(b)
	b.knows(a)
	return a, b
}

// lose ends the connections from one machine to another, which can be reached as before.
func (l *Lab) lose(m *Machine, to string, silent bool) {
	l.closed(Trouble{From: m.id, To: to, Err: errSilent}, 0)
	l.net.lose(m.id, to, silent)
}

// off is a machine that is gone for a while: no packet gets through to it, and its program goes on.
func (l *Lab) off(m *Machine, d time.Duration) {
	l.closed(Trouble{To: m.name, Err: errSilent}, d)
	for _, other := range l.machines {
		l.net.lose(other.id, m.name, true)
	}
}

// refuses is a machine whose program is not there for a while: each connection to it is refused at once.
func (l *Lab) refuses(m *Machine, d time.Duration) {
	l.closed(Trouble{To: m.name, Err: syscall.ECONNREFUSED}, d)
	for _, other := range l.machines {
		l.net.lose(other.id, m.name, false)
	}
}

// outage closes the way from every machine to both providers.
func (s *Stage) outage(d time.Duration) {
	s.lab.closed(Trouble{To: "provider", Err: noName}, d)
}

// keepsNoBody: once no turn is under way, the daemon counts no body as kept. It refuses turns when it counts too many,
// and only a restart would mend that.
func (m *Machine) keepsNoBody() {
	var health struct {
		Bodies struct {
			Turns int
			Kept  int64 `json:"kept_bytes"`
		} `json:"request_bodies"`
	}
	if code, body := m.call("GET", "/_subrouter/health", nil); code != 200 || json.Unmarshal(body, &health) != nil {
		return
	}
	if health.Bodies.Turns == 0 && health.Bodies.Kept != 0 {
		m.lab.judge.broke(servedWhileAnyoneCan, "in the end no turn is under way on %s, and it counts %d bytes of bodies as kept", m.name, health.Bodies.Kept)
	}
}

// blamesNobodyButOthers: whatever befell the turns here, the daemon does not count it as its own doing. A supervisor takes a new build
// back for what that says of itself (proxy.Judge), so a story or a world in which it does is one that undoes a good update.
func (m *Machine) blamesNobodyButOthers() {
	var page struct {
		Callers []struct {
			Path  string
			Turns map[string]int
		}
	}
	if code, body := m.call("GET", "/_subrouter/config", nil); code != 200 || json.Unmarshal(body, &page) != nil {
		return
	}
	for _, c := range page.Callers {
		if c.Turns["refused"]+c.Turns["late"]+c.Turns["broken"] > 0 {
			m.lab.judge.broke(updateWithoutAGap, "%s says of itself that it failed turns of a caller at %s: %v", m.name, c.Path, c.Turns)
		}
	}
}

// close ends every worker and the providers. What still runs in the bubble after it is a leak of the program's.
func (l *Lab) close() error {
	var errs []error
	for _, m := range l.machines {
		if m.worker != nil {
			if !m.relays {
				m.keepsNoBody()
				m.blamesNobodyButOthers()
			}
			errs = append(errs, m.down())
		}
	}
	for _, s := range l.servers {
		s.Close()
	}
	return errors.Join(errs...)
}

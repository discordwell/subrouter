//go:build edge

package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"crypto/tls"

	"github.com/discordwell/subrouter/internal/edge/program"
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
}

// Machine is a computer with a home folder of its own. Its worker is the program's own serve or relay.
type Machine struct {
	lab      *Lab
	id       int32
	name, ip string
	home     string
	env      map[string]string
	args     []string
	worker   *worker
	log      *os.File
	keychain map[string]string // macOS: service and account -> secret
}

type worker struct {
	signals []chan<- os.Signal
	ended   chan error
}

const (
	door       = "127.0.0.1:31415"
	publicPort = "8443"
	adminToken = "admin-token-for-the-edge-tests"
)

// newLab must be called in a bubble, in a process that does nothing else: the program keeps settings in globals.
func newLab(dir string, ca authority) *Lab {
	l := &Lab{World: newWorld(), net: newMemNet(), dir: dir, began: time.Now()}
	for i, name := range providers {
		l.net.names[name] = fmt.Sprintf("192.0.2.%d", i+1)
		l.net.owner[l.net.names[name]] = 0
	}
	l.net.away = func(from int32, to string) error {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, t := range l.troubles {
			if t.stops(from, to, time.Now()) {
				return t.Err
			}
		}
		return nil
	}
	net.EdgeNet = l.net
	os.EdgeAlone = true
	exec.EdgeRun = func(c *exec.Cmd) (int, error) {
		m := l.me()
		if m == nil || filepath.Base(c.Path) != "security" {
			return 0, &os.PathError{Op: "fork/exec", Path: c.Path, Err: os.ErrNotExist}
		}
		return m.security(c)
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
	slog.SetDefault(slog.New(perMachine{l, nil}))
	for _, name := range providers {
		listener, err := l.net.Listen("tcp", l.net.names[name]+":443")
		if err != nil {
			panic(err)
		}
		s := &http.Server{Handler: l.World, TLSConfig: &tls.Config{Certificates: []tls.Certificate{ca.cert}}, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0)}
		l.servers = append(l.servers, s)
		go s.ServeTLS(listener, "", "")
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
	m := &Machine{lab: l, id: id, name: name, ip: fmt.Sprintf("198.51.100.%d", id), home: filepath.Join(l.dir, fmt.Sprintf("m%d", id))}
	m.keychain = map[string]string{}
	m.env = map[string]string{"HOME": m.home, "PATH": "/usr/bin:/bin", "TMPDIR": m.home, "SUBROUTER_ADMIN_TOKEN": adminToken, "SUBROUTER_BUDGET_ROUTING": "1"}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m.env[k] = v
	}
	// The key that lets a machine have other machines: ops/OPERATING.md.
	must(os.MkdirAll(filepath.Join(m.home, ".subrouter/codex"), 0o700))
	must(os.WriteFile(filepath.Join(m.home, ".subrouter/codex/remote.key"), []byte(strings.Repeat("k", 40)), 0o600))
	m.log = must1(os.Create(filepath.Join(m.home, "log")))
	m.args = []string{"serve", "--addr", door, "--sessions", filepath.Join(m.home, ".subrouter/sessions.json"), "--shutdown-timeout", "20s"}
	l.net.mu.Lock()
	l.net.names[name] = m.ip
	l.net.owner[m.ip] = id
	l.net.mu.Unlock()
	l.machines = append(l.machines, m)
	return m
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

// security is the three commands of macOS's own tool that the program runs.
func (m *Machine) security(c *exec.Cmd) (int, error) {
	flags := map[string]string{}
	for i := 2; i+1 < len(c.Args); i++ {
		if strings.HasPrefix(c.Args[i], "-") {
			flags[c.Args[i]] = c.Args[i+1]
		}
	}
	item := flags["-s"] + "\x00" + flags["-a"]
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	secret, found := m.keychain[item]
	switch {
	case c.Args[1] == "add-generic-password":
		m.keychain[item] = flags["-w"]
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

// up starts a worker and waits until it answers.
func (m *Machine) up() {
	w := &worker{ended: make(chan error, 1)}
	m.worker = w
	go func() {
		runtime.EdgeSetMachine(m.id)
		err := program.Run(m.args...)
		if err != nil {
			slog.Error("the worker ended", "error", err)
		}
		w.ended <- err
	}()
	for range 200 {
		time.Sleep(50 * time.Millisecond)
		select {
		case err := <-w.ended:
			m.stuck("the program ended at its start: %v", err)
		default:
		}
		if code, _ := m.call("GET", "/_subrouter/health", nil); code == 200 {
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
// connected to it any more.
func (m *Machine) deploy() {
	old, its := m.worker, m.lab.net.listener(m.id, door)
	m.up()
	old.signal(syscall.SIGUSR1)
	go func() {
		for m.lab.net.connected(its) {
			time.Sleep(5 * time.Second)
		}
		_ = old.down()
	}()
}

// restart stops the worker and starts it again: for as long as that takes, nothing answers.
func (m *Machine) restart() {
	_ = m.down()
	m.up()
}

// lid closes the lid of the machine for a while. Its programs and timers stand still, and when it opens again its
// connections are dead and its network comes back a few seconds later.
func (m *Machine) lid(d time.Duration) {
	m.lab.net.lose(m.id, "", true)
	runtime.EdgeLid(int64(d))
	now := time.Now()
	m.lab.mu.Lock()
	m.lab.troubles = append(m.lab.troubles, Trouble{From: m.id, At: now.Add(-d), Ends: now.Add(5 * time.Second), Err: &net.DNSError{Err: "no such host", Name: "anything", IsNotFound: true}})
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
	return m.lab.net.Dial(ctx, 0, network, address)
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

// imported is an account as `sr add` hands it to a daemon.
func (a *Account) imported() any {
	if a.Codex {
		return map[string]any{"provider": "codex", "codex": map[string]any{"email": a.Name + "@example.com", "addedAt": at(time.Now()), "oauthCredentialOrigin": "isolated",
			"auth": map[string]any{"auth_mode": "chatgpt", "last_refresh": at(time.Now()), "tokens": map[string]string{"access_token": a.access, "refresh_token": a.refresh, "id_token": a.access, "account_id": "ws-" + a.Name}}}}
	}
	return map[string]any{"provider": "claude", "claude": map[string]any{"name": a.Name, "credential": map[string]any{"accessToken": a.access, "refreshToken": a.refresh,
		"subscriptionType": "max", "rateLimitTier": "default_claude_max_20x", "scopes": []string{"user:inference", "user:profile"}, "expiresAt": a.expires.UnixMilli()}}}
}

// hold gives accounts to the machine, which reads their limits.
func (m *Machine) hold(accounts ...*Account) {
	m.lab.mu.Lock()
	m.lab.add(accounts...)
	m.lab.mu.Unlock()
	for _, a := range accounts {
		a.machine = m.id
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
	c := &Chat{w: m.lab.World, client: m.client(), dial: m.dial, url: "http://" + door, from: m.id, name: name, model: model, headers: headers}
	c.away = func(from, to time.Time) (ever, still bool) {
		m.lab.mu.Lock()
		defer m.lab.mu.Unlock()
		for _, t := range m.lab.troubles {
			if t.At.Before(to) && t.Ends.Add(time.Minute).After(from) {
				ever, still = true, still || t.Ends.After(to)
			}
		}
		return
	}
	return c
}

// outage closes the way from every machine to both providers.
func (s *Stage) outage(d time.Duration) {
	now := time.Now()
	s.mu.Lock()
	s.lab.troubles = append(s.lab.troubles, Trouble{To: "provider", At: now, Ends: now.Add(d), Err: &net.DNSError{Err: "no such host", Name: "provider", IsNotFound: true}})
	s.mu.Unlock()
}

// close ends every worker and the providers. What still runs in the bubble after it is a leak of the program's.
func (l *Lab) close() error {
	var errs []error
	for _, m := range l.machines {
		if m.worker != nil {
			errs = append(errs, m.down())
		}
	}
	for _, s := range l.servers {
		s.Close()
	}
	return errors.Join(errs...)
}

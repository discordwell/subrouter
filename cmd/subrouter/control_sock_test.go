//go:build !windows

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// controlWorker is one worker's control.sock, which answers with its name.
func controlWorker(t *testing.T, path, name string, ready func() error) *controlSock {
	t.Helper()
	c := keepControlSock(path, ready, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, name+" to "+strings.Fields(r.RemoteAddr)[1])
	}), nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(c.closeOnce())
	return c
}

func (c *controlSock) closeOnce() func() {
	return func() {
		select {
		case <-c.done:
		default:
			c.close()
		}
	}
}

func whoAnswers(path string) string {
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}}
	resp, err := client.Get("http://control/")
	if err != nil {
		return "nobody"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// Of several workers the newest that is ready has the path, one that stays takes it back, and there is no moment without an answer
// while they hand it over.
func TestControlSockGoesToTheNewestReadyWorkerAndBack(t *testing.T) {
	every := controlSockEvery
	controlSockEvery = 20 * time.Millisecond
	t.Cleanup(func() { controlSockEvery = every })
	path := filepath.Join(claudeSocketTestDir(t), controlSockName)
	is := func(name string) {
		t.Helper()
		want := fmt.Sprintf("%s to uid=%d", name, os.Getuid())
		for deadline := time.Now().Add(20 * time.Second); whoAnswers(path) != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("control.sock is answered by %q, want %q", whoAnswers(path), want)
			}
		}
	}
	notReady := func() error { return errors.New("no scores yet") }

	// A worker that is not ready yet answers when nobody else does: a daemon that cannot start is one that somebody asks.
	first := controlWorker(t, path, "first", notReady)
	is("first")
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != os.ModeSocket || info.Mode().Perm() != 0o600 {
		t.Fatalf("control.sock is %v (%v), want a socket of mode 0600", info, err)
	}

	var ready atomic.Bool
	second := controlWorker(t, path, "second", func() error {
		if ready.Load() {
			return nil
		}
		return notReady()
	})
	time.Sleep(200 * time.Millisecond)
	is("first") // the second is not ready
	silent := make(chan int, 1)
	stop := make(chan struct{})
	go func() {
		missed := 0
		for {
			select {
			case <-stop:
				silent <- missed
				return
			default:
				if whoAnswers(path) == "nobody" {
					missed++
				}
			}
		}
	}()
	ready.Store(true)
	is("second")
	time.Sleep(200 * time.Millisecond)
	is("second") // and the first leaves it there
	close(stop)
	if missed := <-silent; missed > 0 {
		t.Errorf("while the path changed hands, %d requests found nobody", missed)
	}

	second.close()
	is("first") // the second did not stay
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	is("first") // nor does it need a restart when somebody deletes the file
	first.close()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a daemon that ended left its socket: %v", err)
	}
	if left, _ := filepath.Glob(path + "*"); len(left) > 0 {
		t.Errorf("left over: %v", left)
	}
}

// A real bug, found on 2026-12-26: a machine whose Codex logins are all dead is never ready, and there the supervisor takes an update
// that is not ready either. The worker that left kept control.sock until its last answer, and what was asked of the daemon went there.
func TestControlSockLeavesAWorkerThatLeaves(t *testing.T) {
	every := controlSockEvery
	controlSockEvery = 20 * time.Millisecond
	t.Cleanup(func() { controlSockEvery = every })
	path := filepath.Join(claudeSocketTestDir(t), controlSockName)
	notReady := func() error { return errors.New("every login is dead") }
	leaving, answer := make(chan struct{}), make(chan struct{})
	old := keepControlSock(path, notReady, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			<-answer
		}
		_, _ = io.WriteString(w, "old")
	}), leaving, slog.New(slog.DiscardHandler))
	t.Cleanup(old.closeOnce())
	until := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !strings.HasPrefix(whoAnswers(path), want); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("control.sock is answered by %q, want %q", whoAnswers(path), want)
			}
		}
	}
	until("old")
	command := make(chan string, 1)
	go func() {
		client := unixHTTPClient(path)
		client.Timeout = time.Minute
		response, err := client.Post("http://control/", "", nil)
		if err != nil {
			command <- err.Error()
			return
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		command <- string(body)
	}()
	time.Sleep(200 * time.Millisecond)
	controlWorker(t, path, "new", notReady)
	close(leaving)
	until("new")
	close(answer)
	if got := <-command; got != "old" {
		t.Errorf("the command that ran in the old worker was answered %q", got)
	}
}

// Root and the daemon's own user get in, and nobody else, whatever the mode of the file says by then.
func TestControlSockRefusesAnotherUser(t *testing.T) {
	path := filepath.Join(claudeSocketTestDir(t), "refuses.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	served := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("another user's request was served") })}
	go func() {
		defer close(served)
		_ = server.Serve(peerListener{Listener: listener, addr: listener.Addr(), allow: func(unixPeer) bool { return false }, what: controlSockName,
			logger: slog.New(slog.NewTextHandler(&log, nil))})
	}()
	if got := whoAnswers(path); got != "nobody" {
		t.Errorf("another user is answered %q", got)
	}
	_ = server.Close()
	<-served
	if !strings.Contains(log.String(), "control.sock refused a peer") {
		t.Errorf("the refusal is not logged: %s", log.String())
	}
}

// A path at which no socket can be made costs the socket, says so once, and nothing else.
func TestControlSockThatCannotBeMadeCostsNothingElse(t *testing.T) {
	afterError := controlSockAfterError
	controlSockAfterError = 5 * time.Millisecond
	t.Cleanup(func() { controlSockAfterError = afterError })
	log := &lockedBuffer{}
	c := keepControlSock(filepath.Join(t.TempDir(), "no folder", controlSockName), func() error { return nil }, http.NotFoundHandler(), nil, slog.New(slog.NewTextHandler(log, nil)))
	time.Sleep(200 * time.Millisecond)
	c.close()
	if n := strings.Count(log.String(), "control.sock is not served"); n != 1 {
		t.Errorf("said %d times:\n%s", n, log.String())
	}
}

// sr on a machine goes to that machine's daemon over control.sock: with its state folder named, in its own, and as root on a box
// whose daemon is a service and listens on another address than loopback. It sends no token there. Where no such socket answers it asks
// the address, and an address that somebody named is asked in any case.
func TestSrFindsItsOwnDaemonOverControlSock(t *testing.T) {
	sandboxHostConfig(t)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "")
	home := claudeSocketTestDir(t)
	t.Setenv("HOME", home)
	service, own, named := filepath.Join(home, "service"), filepath.Join(home, ".subrouter"), filepath.Join(home, "named")
	was := systemdServiceHome
	systemdServiceHome = service
	t.Cleanup(func() { systemdServiceHome = was })
	var asked atomic.Value
	open := func(folder string) (stop func()) {
		t.Helper()
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		listener, err := net.Listen("unix", filepath.Join(folder, controlSockName))
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(r.Header.Values("Authorization"))+len(r.Header.Values(adminTokenHeaderForTest)) > 0 {
				t.Errorf("a token was sent to control.sock")
			}
			asked.Store(filepath.Base(folder) + " " + r.URL.Path)
			_, _ = io.WriteString(w, `[]`)
		})}
		go func() { _ = server.Serve(listener) }()
		return func() { _ = server.Close() }
	}
	reach := func() string {
		t.Helper()
		asked.Store("nobody")
		if _, _, err := (srRunner{store: accounts.DefaultCodexStore()}).localDaemonUsageStatuses(t.Context()); err != nil && asked.Load() != "nobody" {
			t.Fatal(err)
		}
		return strings.Fields(asked.Load().(string))[0]
	}
	t.Setenv("SUBROUTER_STATE_DIR", "")
	stopService := open(service)
	if got := reach(); got != "service" {
		t.Errorf("with the service's socket alone sr asks %s", got)
	}
	stopOwn := open(own)
	if got := reach(); got != ".subrouter" {
		t.Errorf("with a daemon of its own sr asks %s", got)
	}
	t.Setenv("SUBROUTER_STATE_DIR", named)
	if got := controlSockHere(); got != "" {
		t.Errorf("a named state folder without a daemon leads to %s", got)
	}
	stopNamed := open(named)
	if got := reach(); got != "named" {
		t.Errorf("with a named state folder sr asks %s", got)
	}

	tcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Store("address /")
		_, _ = io.WriteString(w, `[]`)
	}))
	defer tcp.Close()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", tcp.URL+"/v1")
	if got := reach(); got != "address" {
		t.Errorf("a daemon named by its address is not asked there but at %s", got)
	}
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "")
	stopNamed()

	// A dead socket, a link and an ordinary file are nobody.
	if got := controlSockHere(); got != "" {
		t.Errorf("a socket that nobody answers is taken for %s", got)
	}
	path := filepath.Join(named, controlSockName)
	_ = os.Remove(path)
	if err := os.Symlink(filepath.Join(own, controlSockName), path); err != nil {
		t.Fatal(err)
	}
	if got := controlSockHere(); got != "" {
		t.Errorf("a link is followed to another folder's daemon")
	}
	stopOwn()

	// Root writes the settings of the daemon that it commands, and not into a folder of its own.
	t.Setenv("SUBROUTER_STATE_DIR", "")
	daemonSays(t, proxy.SettingsReport{}, true, nil)
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: io.Discard, errOut: io.Discard}
	if err := runner.config(t.Context(), []string{"set", "turns_per_account", "9"}); err != nil {
		t.Fatal(err)
	}
	if settings, _, err := config.Read(service); err != nil || settings.TurnsPerAccount != 9 || config.Exists(own) {
		t.Errorf("the service's settings are %+v (%v); a file of root's own: %v", settings, err, config.Exists(own))
	}
	stopService()
}

const adminTokenHeaderForTest = "X-Subrouter-Admin-Token"

// The real serve: its control.sock gives sr every command with no token, also those that loopback has to show one for, takes no
// turn, and is gone when serve ends.
func TestControlSockOfServe(t *testing.T) {
	home := startFilesHome(t)
	state := filepath.Join(home, "state")
	child, stopped := serveIn(t, serveProgram(t), home, friendlyProvider(t).URL, func(c *serveChild) {
		c.cmd.Env = append(c.cmd.Env, "SUBROUTER_ADMIN_TOKEN=the-admin-token")
	})
	if stopped {
		t.Fatal(child.output.String())
	}
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "")
	t.Setenv("SUBROUTER_STATE_DIR", state)
	for deadline := time.Now().Add(20 * time.Second); controlSockHere() == ""; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no control.sock:\n%s", child.output.String())
		}
	}
	daemon := localDaemon()
	ask := func(client *http.Client, base, method, path string) (int, string) {
		t.Helper()
		request, err := http.NewRequest(method, base+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	const base = "http://127.0.0.1:31415" // no daemon of this test is there: the client goes to the socket whatever the address
	if code, body := ask(daemon.requestClient, base, http.MethodGet, "/_subrouter/accounts"); code != http.StatusOK || !strings.Contains(body, "harbor") {
		t.Errorf("the accounts over control.sock: %d %s", code, body)
	}
	const gone = "/_subrouter/accounts?account=meadow&provider=claude&confirm=claude:meadow"
	if code, body := ask(http.DefaultClient, child.base, http.MethodDelete, gone); code != http.StatusUnauthorized {
		t.Errorf("an account can be deleted over loopback with no credential: %d %s", code, body)
	}
	if code, body := ask(daemon.requestClient, base, http.MethodDelete, gone); code != http.StatusOK {
		t.Errorf("deleting an account over control.sock: %d %s", code, body)
	}
	if _, body := ask(daemon.requestClient, base, http.MethodGet, "/_subrouter/accounts"); strings.Contains(body, "meadow") {
		t.Errorf("the deleted account is still there: %s", body)
	}
	if code, body := ask(daemon.requestClient, base, http.MethodPost, claudeTurns); code != http.StatusNotFound {
		t.Errorf("a turn over control.sock is answered %d %s", code, body)
	}
	child.stop(t, syscall.SIGTERM, time.Minute)
	if _, err := os.Lstat(filepath.Join(state, controlSockName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("serve left its socket: %v", err)
	}
}

// A claim by hand may take six minutes, and an update or a stop of the daemon lets it end, as it does over TCP: it cut one after
// five seconds, with no answer, when the claim may have been sent. Until 2026-12-26 it cut one that had been silent for as long as a
// turn may be then, which is five minutes. The command here asks a provider that does not answer until the test says so.
func TestACommandOverControlSockEndsBeforeTheDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: three daemons that wait for a slow provider")
	}
	program := serveProgram(t)
	// machine is a daemon whose way to the provider is shut, and ask starts the command. answered has what came back.
	machine := func(t *testing.T) (home, proxyURL string, ask func() (answered chan string), let func()) {
		home = startFilesHome(t)
		if err := (agentclaude.Store{Dir: filepath.Join(home, "state/codex")}).ImportProfileCredential("willow", agentclaude.CredentialInfo{
			AccessToken: "access-willow", RefreshToken: "refresh-willow", ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(),
			Scopes: []string{"user:inference", "user:profile"}, SubscriptionType: "max"}); err != nil {
			t.Fatal(err)
		}
		asked, open := make(chan struct{}, 100), make(chan struct{})
		way := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked <- struct{}{}
			<-open
			w.WriteHeader(http.StatusBadGateway)
		}))
		let = sync.OnceFunc(func() { close(open) })
		t.Cleanup(func() { let(); way.Close() })
		// The path of a socket is short: the test's own folder is not.
		short := claudeSocketTestDir(t)
		if err := os.Rename(filepath.Join(home, "state"), filepath.Join(short, "state")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(short, "state"), filepath.Join(home, "state")); err != nil {
			t.Fatal(err)
		}
		if os.Geteuid() == 0 { // serve runs as nobody then, and its helpers do not go through a link
			runCommand(t, "chown", "-R", "65534:65534", short)
		}
		path := filepath.Join(short, "state", controlSockName)
		return home, way.URL, func() chan string {
			for deadline := time.Now().Add(30 * time.Second); !unixAnswers(path); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("no control.sock")
				}
			}
			for len(asked) > 0 {
				<-asked
			}
			answered := make(chan string, 1)
			go func() {
				client := unixHTTPClient(path)
				client.Timeout = time.Minute
				response, err := client.Post("http://control"+proxy.ClaudeResetPath, "application/json", strings.NewReader(`{"account":"willow","dry_run":true}`))
				if err != nil {
					answered <- err.Error()
					return
				}
				defer response.Body.Close()
				body, _ := io.ReadAll(response.Body)
				answered <- response.Status + " " + string(body)
			}()
			select {
			case <-asked:
			case got := <-answered:
				t.Fatalf("the command asked no provider, and the test proves nothing: %s", got)
			case <-time.After(30 * time.Second):
				t.Fatal("the command never got to the provider")
			}
			return answered
		}, let
	}
	waits := func(t *testing.T, answered chan string, long time.Duration, let func(), output fmt.Stringer) {
		t.Helper()
		select {
		case got := <-answered:
			t.Fatalf("the command was cut: %s\n%s", got, output.String())
		case <-time.After(long):
		}
		let()
		select {
		case got := <-answered:
			if !strings.HasPrefix(got, "200 ") || !strings.Contains(got, "willow") {
				t.Fatalf("the command is answered %s\n%s", got, output.String())
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("the command never ended\n%s", output.String())
		}
	}

	t.Run("an update under a supervisor that counts connections", func(t *testing.T) {
		t.Parallel()
		home, way, ask, let := machine(t)
		// The supervisor kills a worker one second after it told it to stop, and nobody else has a connection.
		child, stopped := superviseIn(t, program, home, friendlyProvider(t).URL, reserveSupervisorAddress(t), []string{supervisorBefore, "HTTPS_PROXY=" + way, "SUBROUTER_STUCK_AFTER=1s"})
		if stopped {
			t.Fatal(child.output.String())
		}
		old := getSupervisorStatus(t, child.control).Worker.PID
		answered := ask()
		upgradeSupervisor(t, child.control)
		waits(t, answered, 4*time.Second, let, child.output)
		if said := child.output.String(); strings.Contains(said, "an update may cut") {
			t.Errorf("the supervisor was not told:\n%s", said)
		}
		for deadline := time.Now().Add(20 * time.Second); syscall.Kill(old, 0) == nil; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the old worker stays when its command has ended:\n%s", child.output.String())
			}
		}
	})
	t.Run("an update under a supervisor that only holds sockets", func(t *testing.T) {
		t.Parallel()
		home, way, ask, let := machine(t)
		h := holdSockets(t, friendlyProvider(t).URL)
		h.home, h.patience, h.env = home, "1s", []string{"HTTPS_PROXY=" + way, "SUBROUTER_STUCK_AFTER=1s"}
		w := h.start(t, "").serve(t)
		answered := ask()
		if err := w.cmd.Process.Signal(retireSignal); err != nil {
			t.Fatal(err)
		}
		waits(t, answered, 4*time.Second, let, w.output)
		w.gone(t, 20*time.Second, "its command")
	})
	t.Run("a stop", func(t *testing.T) {
		t.Parallel()
		home, way, ask, let := machine(t)
		child, stopped := serveIn(t, program, home, friendlyProvider(t).URL, func(c *serveChild) {
			c.cmd.Env = append(c.cmd.Env, "HTTPS_PROXY="+way, "SUBROUTER_STUCK_AFTER=1s")
			for i, entry := range c.cmd.Env {
				// And it asks the provider nothing by itself, which would pass for the command's question.
				c.cmd.Env[i] = strings.Replace(entry, `"--shutdown-timeout","5s"`, `"--shutdown-timeout","30s","--fetch-usage=false"`, 1)
			}
		})
		if stopped {
			t.Fatal(child.output.String())
		}
		answered := ask()
		if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waits(t, answered, 6*time.Second, let, child.output)
	})
}

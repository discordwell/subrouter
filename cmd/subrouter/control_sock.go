package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/storepath"
)

// control.sock, in the state folder: how `sr` and the deploy scripts give this machine's daemon a command. Root and the daemon's
// own user get in, with no token, whatever address the daemon listens on. It takes no turns (proxy.Server.ControlHandler).
//
// The worker opens it, because the supervisor of a Mac may be older than it. Of several workers the newest that is ready has the
// path: it binds a name of its own and renames that over the path, so there is no moment without a socket. A worker that stays
// takes the path back when nobody answers there. An error costs the socket and nothing else.
//
// A command that runs when the daemon stops or is updated is waited for as one over TCP is: shutdownOnSignal drains this server
// with the others, and a supervisor is kept from stopping the worker (hold).
const controlSockName = "control.sock"

// How often a worker looks whether the path is answered, and how long it waits after an error. Variables for tests.
var controlSockEvery, controlSockAfterError = 2 * time.Second, time.Minute

type controlSock struct {
	path    string
	ready   func() error
	server  *http.Server
	logger  *slog.Logger
	mine    os.FileInfo // the socket that this worker bound last, and its listener
	listen  net.Listener
	said    string          // the last error, which is logged once
	begin   <-chan struct{} // it does nothing before that, unless this is nil
	leaving <-chan struct{}
	done    chan struct{}
	ended   chan struct{}
}

func (w *worker) openControlSock() *controlSock {
	if runtime.GOOS == "windows" || *w.multiTenant { // a server of tenants has commands that this door does not know
		return nil
	}
	commands := w.server.Lifecycle.TrackCommands(w.server.ControlHandler())
	if w.supervised && w.handed == nil && w.opened.listen != "" {
		commands = w.holding(commands)
	}
	c := newControlSock(filepath.Join(canonicalDir(storepath.StateDir()), controlSockName), w.server.ReadyCheck, commands, w.server.Lifecycle.Leaving(), slog.Default())
	if w.handed != nil { // the supervisor says which worker the commands are for, ready or not
		c.begin, c.ready = w.chosen, func() error { return nil }
	}
	go c.keep()
	return c
}

// A supervisor knows of the connections that it handed over and of nothing else. With the last of them gone it stops the worker
// that an update replaced, and a minute or two later it kills it, while a claim by hand may take six. So the worker also has a
// connection through its supervisor for as long as a command runs that changes something: a request to itself, at a path that
// only this process knows, which it answers and does not end.
const heldPath = "/_subrouter/held/"

// Drawn with the first such command and not at the start, since the net's random numbers are the same in each play: one more at
// every start would change all its tapes.
var heldName = sync.OnceValue(rand.Text)

func (w *worker) holding(commands http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			defer w.hold(r.Context())()
		}
		commands.ServeHTTP(rw, r)
	})
}

// hold returns once the supervisor counts a connection of this worker, or when it can't be had. The command runs in either case.
func (w *worker) hold(ctx context.Context) (release func()) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	client := &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
		ResponseHeaderTimeout: 2 * time.Second,
		DisableKeepAlives:     true, // each try is a connection that the supervisor hands to the worker that is active by then
	}}
	why := errors.New("another worker is the active one")
	for range 10 { // a worker that is ready is not the active one at once
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+w.opened.listen+heldPath+heldName(), nil)
		response, err := client.Do(request)
		if err != nil {
			why = errors.Unwrap(err) // without the path
			break
		}
		if response.StatusCode == http.StatusOK {
			return cancel
		}
		_ = response.Body.Close()
		time.Sleep(100 * time.Millisecond)
	}
	slog.Warn("an update may cut the command that begins now, since the supervisor does not know of it", "error", why)
	return cancel
}

// answerHeld serves heldPath before anything else does, so that nothing takes it for a stuck request.
func answerHeld(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if name, held := strings.CutPrefix(r.URL.Path, heldPath); !held || name != heldName() {
			next.ServeHTTP(rw, r)
			return
		}
		rw.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(rw).Flush()
		<-r.Context().Done()
	})
}

func keepControlSock(path string, ready func() error, commands http.Handler, leaving <-chan struct{}, logger *slog.Logger) *controlSock {
	c := newControlSock(path, ready, commands, leaving, logger)
	go c.keep()
	return c
}

func newControlSock(path string, ready func() error, commands http.Handler, leaving <-chan struct{}, logger *slog.Logger) *controlSock {
	c := &controlSock{path: path, ready: ready, logger: logger, leaving: leaving, done: make(chan struct{}), ended: make(chan struct{})}
	c.server = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = "control.sock" // what the log of a command calls its caller
			if peer, ok := r.Context().Value(unixPeerKey{}).(unixPeer); ok {
				r.RemoteAddr = fmt.Sprintf("control.sock uid=%d pid=%d", peer.UID, peer.PID)
			}
			commands.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       workerIdleTimeout,
		ConnContext:       withUnixPeer,
	}
	return c
}

func (c *controlSock) keep() {
	defer close(c.ended)
	if c.begin != nil {
		select {
		case <-c.begin:
		case <-c.leaving:
			return
		case <-c.done:
			return
		}
	}
	for {
		wait := controlSockEvery
		if !c.has() && (!unixAnswers(c.path) || c.mine == nil && c.ready() == nil) {
			if err := c.take(); err != nil {
				if wait = controlSockAfterError; err.Error() != c.said {
					c.said = err.Error()
					c.logger.Error("control.sock is not served; sr asks this daemon at its address instead", "path", c.path, "error", err)
				}
			}
		}
		select {
		case <-c.done:
			return
		case <-c.leaving:
			c.letGo()
			return
		case <-time.After(wait):
		}
	}
}

// letGo leaves the path to the next worker, which takes it once it is ready. One that is not, and was taken because this one was not
// either, waits until nobody answers there. So a path that nobody took by then is answered no more, or each command and each look
// at the new daemon went to this one for as long as its last answer takes.
func (c *controlSock) letGo() {
	select {
	case <-c.done:
	case <-time.After(3 * controlSockEvery):
		if c.has() {
			_ = c.listen.Close() // a command that runs goes on
		}
	}
}

// has reports whether the path is still the socket that this worker bound.
func (c *controlSock) has() bool {
	at, err := os.Lstat(c.path)
	return err == nil && c.mine != nil && os.SameFile(at, c.mine)
}

func (c *controlSock) take() error {
	own := fmt.Sprintf("%s.%d", c.path, os.Getpid())
	if err := os.Remove(own); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listener, err := net.Listen("unix", own)
	if err != nil {
		return err
	}
	if unix, ok := listener.(*net.UnixListener); ok {
		unix.SetUnlinkOnClose(false) // the path may be another worker's by then
	}
	if err = os.Chmod(own, 0o600); err == nil {
		c.mine, err = os.Lstat(own)
	}
	if err == nil {
		err = os.Rename(own, c.path)
	}
	if err != nil {
		_ = listener.Close()
		_ = os.Remove(own)
		return err
	}
	if c.listen != nil {
		_ = c.listen.Close() // another worker had the path since, and nobody can reach this one
	}
	c.listen = listener
	c.logger.Info("commands are taken", "at", c.path)
	go func() {
		_ = c.server.Serve(peerListener{Listener: listener, addr: listener.Addr(), allow: daemonsOwn, what: controlSockName, logger: c.logger})
	}()
	return nil
}

// close takes the path away if it is still this worker's. The commands have ended by then (shutdownOnSignal), or serve returns
// without a signal.
func (c *controlSock) close() {
	if c == nil {
		return
	}
	close(c.done)
	<-c.ended
	if c.has() {
		_ = os.Remove(c.path)
	}
	_ = c.server.Close()
}

// beside is the servers that end together with the private one.
func (w *worker) beside(c *controlSock) (servers []*http.Server) {
	if w.publicServer != nil {
		servers = append(servers, w.publicServer)
	}
	if c != nil {
		servers = append(servers, c.server)
	}
	return servers
}

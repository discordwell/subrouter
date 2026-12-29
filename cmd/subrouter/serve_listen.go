package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/front"
	"github.com/discordwell/subrouter/internal/proxy"
)

// A supervisor from before serve_handed.go copies each connection to the worker. These are the descriptors of the private sockets
// that it does so by: for the private address, the public one, and the drain socket. The first is also today's line.
const (
	inheritedListenerFDEnv = "SUBROUTER_LISTEN_FD"
	publicListenerFDEnv    = "SUBROUTER_PUBLIC_LISTEN_FD"
	drainListenerFDEnv     = "SUBROUTER_DRAIN_LISTEN_FD"
)

// privateServer serves everything, on the private address.
func (w *worker) privateServer() *http.Server {
	return &http.Server{
		Addr:              *w.addr,
		Handler:           answerHeld(w.refusingOthers(w.server.Lifecycle.TrackRequests(w.multiTenantHandler.Handler(w.server.Handler())))),
		ConnContext:       proxy.ConnContext,
		ConnState:         w.server.Lifecycle.TrackConnection,
		ReadHeaderTimeout: 10 * time.Second,
		// Bound how long an idle client connection can pin this worker. The
		// supervisor's drain waits for a retired generation's connections to
		// close and never times out, so without this a client that simply holds
		// a keep-alive connection keeps an obsolete worker alive forever: one
		// from 4.5 hours and two upgrades earlier was still serving 64
		// connections on a pool sizing that had since been fixed, so deployed
		// fixes never reached it. Closing a connection that has been idle this
		// long costs a client nothing (it reconnects on its next request, onto
		// the current generation) and never interrupts work in flight, since
		// IdleTimeout only applies between requests.
		IdleTimeout: workerIdleTimeout,
	}
}

// startPublicListener serves the turns of other machines, and nothing else, on the public address when there is one.
func (w *worker) startPublicListener() error {
	// The public listener, when configured. Deliberately NOT routed through the
	// inherited-fd ladder listenAndServeHTTP walks: those descriptors belong to
	// the PRIVATE address (supervisor socket or systemd ListenStream), and
	// reusing one here would serve the public mux on the private socket -- the
	// exact inversion this whole phase exists to prevent.
	//
	// Also not wrapped in multiTenantHandler: tenant routing would put /t/<key>/
	// surfaces on the internet, and the rule for this listener is that anything
	// not explicitly public is absent.
	// A supervisor holds the port itself and hands connections over.
	inherited, err := inheritedListenerNamed(publicListenerFDEnv)
	if err != nil {
		return fmt.Errorf("public listener: %w", err)
	}
	if publicListenAddr := *w.publicAddr; publicListenAddr != "" {
		// The public listener needs its OWN refusal: the guards of the private one key on
		// --addr and never see this second listener at all.
		if err := publicListenerRefusal(publicListenAddr, w.anyToken()); err != nil {
			return err
		}
		identity, err := proxy.LoadOrCreateBoxIdentity(filepath.Dir(*w.sessionPath))
		if err != nil {
			return fmt.Errorf("public listener identity: %w", err)
		}
		w.publicServer = &http.Server{
			Addr:        publicListenAddr,
			Handler:     w.server.Lifecycle.TrackRequests(w.server.PublicHandler()),
			ConnContext: proxy.ConnContext,
			ConnState:   w.server.Lifecycle.TrackConnection,
			TLSConfig: &tls.Config{
				Certificates: []tls.Certificate{identity.Certificate},
				MinVersion:   tls.VersionTLS12,
			},
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       workerIdleTimeout,
			// No ReadTimeout/WriteTimeout, matching the private server: model
			// responses stream for minutes and a write deadline would cut them.
		}
		// The fingerprint is logged at every start, not only at first
		// generation, because it is what an operator pastes into a peer and the
		// commonest question is "what is this box's pin".
		slog.Info("subrouter public listener",
			"addr", publicListenAddr, "fingerprint", identity.Fingerprint)
		if inherited != nil {
			go sayWhyItStopped(w.servePublic, inherited, "public", publicListenAddr)
		}
		if w.handed == nil && (inherited == nil || publicListenAddr != w.opened.public) {
			own, err := openShared(publicListenAddr)
			switch {
			case err == nil:
				w.serveUntilLeaving(w.servePublic, own, "public")
			case inherited == nil:
				return fmt.Errorf("public listener %s: %w", publicListenAddr, err)
			default:
				slog.Error("the new public address cannot be opened; the one of the service file is served", "addr", publicListenAddr, "error", err)
			}
		}
	}
	return nil
}

// servePublic takes the certificate from TLSConfig, so the file arguments are empty.
func (w *worker) servePublic(listener net.Listener) error {
	return w.publicServer.ServeTLS(listener, "", "")
}

func sayWhyItStopped(serve func(net.Listener) error, listener net.Listener, which, address string) {
	if err := serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		slog.Error(which+" listener stopped", "do", "restart the daemon", "addr", address, "error", err)
	}
}

// serveUntilLeaving serves an address that this worker opened itself. The next worker has opened it too by the time that this one
// is told to leave, and what comes then is that one's: what a supervisor hands over goes there as well.
func (w *worker) serveUntilLeaving(serve func(net.Listener) error, listener net.Listener, which string) {
	listener = closedTwice{listener}
	go sayWhyItStopped(serve, listener, which, listener.Addr().String())
	go func() {
		<-w.server.Lifecycle.Leaving()
		_ = listener.Close()
	}()
}

// closedTwice is a listener that two may close. http.Server.Shutdown closes it as well, and would report the second close as its own
// failure: shutdownOnSignal then waits neither for the turns on websockets nor for a login that is being renewed.
type closedTwice struct{ net.Listener }

func (l closedTwice) Close() error {
	if err := l.Listener.Close(); !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

// openShared opens an address that the worker before this one may still hold.
func openShared(address string) (net.Listener, error) {
	return (&net.ListenConfig{Control: setReusePort}).Listen(context.Background(), "tcp", address)
}

// startNewAddress serves the private address of config.json beside the one that a supervisor or systemd opened, when they
// differ, as they can't where the supervisor reads the file itself (serve_handed.go): a change of address needs a new worker and no restart. An address that cannot be opened is said, and costs nothing
// that was served before.
func (w *worker) startNewAddress(server *http.Server, guard listenerGuard) {
	inherited := w.supervised || strings.TrimSpace(os.Getenv("LISTEN_FDS")) != ""
	before, listen := w.opened.listen, w.settings.Listen
	if !inherited || listen == before || opensToo(before, listen) {
		return
	}
	cannot := func(why error) {
		slog.Error("the private address of config.json is not opened; the one of the service file is served", "addr", listen, "error", why)
	}
	if before == "" {
		cannot(errors.New("it may be the supervisor's own, which cannot be told"))
		return
	}
	go func() {
		// A supervisor opens its address once its first worker is ready. Until then even another address may be in its way, as
		// 127.0.0.1 is in that of 0.0.0.0, and a supervisor that finds its address taken ends.
		for !tcpAnswers(before) {
			select {
			case <-w.server.Lifecycle.Leaving():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		listener, err := openShared(listen)
		if err != nil {
			cannot(err)
			return
		}
		if err := guard(listener.Addr()); err != nil {
			_ = listener.Close()
			cannot(err)
			return
		}
		w.serveUntilLeaving(server.Serve, listener, "private")
	}()
}

// opensToo reports an address on every interface, as 0.0.0.0:31415, that opens the other one too.
func opensToo(wide, address string) bool {
	host, port, err := net.SplitHostPort(wide)
	_, its, other := net.SplitHostPort(address)
	return err == nil && other == nil && port == its && (host == "" || net.ParseIP(host).IsUnspecified())
}

func tcpAnswers(address string) bool {
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// askForSignals has the signals that end a worker wait for serveUntilSignal. serve asks before it opens the first address: one that was
// told to stop in its first moment died on the spot, and one that was told to leave never heard of it, since Go drops a retireSignal
// that nobody has asked for. A variable for a test in which this takes long.
var askForSignals = func() (signals chan os.Signal, stop func()) {
	signals = make(chan os.Signal, 2)
	watched := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if retireSignal != nil {
		watched = append(watched, retireSignal)
	}
	signal.Notify(signals, watched...)
	return signals, func() { signal.Stop(signals) }
}

// The guard is a fixed parameter on every serving entry point, ahead of the
// variadic stop hooks, so no caller can reach listenAndServeHTTP without
// deciding about it: it is the only §12 refusal an inherited listener gets.
//
// beside are the servers of --public-addr and control.sock, where there are
// any. serve starts them; the signal handling here retires and drains them with
// the private server, so no caller is treated worse than another.
func listenAndServeWithSignals(server *http.Server, beside []*http.Server, lifecycle *proxy.Lifecycle, shutdownTimeout time.Duration, logger *slog.Logger, guard listenerGuard, signals <-chan os.Signal, stopActiveGenerationTasks ...func()) error {
	errCh := make(chan error, 1)
	go func() {
		err := listenAndServeHTTP(server, logger, guard)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	return serveUntilSignal(server, beside, lifecycle, shutdownTimeout, logger, errCh, signals, stopActiveGenerationTasks...)
}

// listenerGuard inspects the address actually being served and may refuse it.
//
// It exists because bindAddrRequiresAdminToken reads the --addr STRING, while
// the real listener can come from somewhere else entirely: systemd's
// ListenStream, or a descriptor inherited from the supervisor. Under `supervise`
// the worker is even launched with a unix-socket --addr, so SplitHostPort errors
// and the guard returns false -- the proxy-token refusal then never fires, no
// matter how public the front is. Checking here is the first point where the
// address being served is known rather than assumed.
type listenerGuard func(net.Addr) error

func listenAndServeHTTP(server *http.Server, logger *slog.Logger, guard listenerGuard) error {
	check := func(addr net.Addr) error {
		if guard == nil {
			return nil
		}
		return guard(addr)
	}
	listener, err := inheritedListenerFromEnv()
	if err != nil {
		return err
	}
	if listener != nil {
		if err := check(listener.Addr()); err != nil {
			return err
		}
		if logger != nil {
			logger.Info("using inherited supervisor socket", "addr", listener.Addr().String())
		}
		return server.Serve(listener)
	}
	listeners, err := inheritedSystemdListeners()
	if err != nil {
		return err
	}
	if len(listeners) == 0 {
		return server.ListenAndServe()
	}
	if err := check(listeners[0].Addr()); err != nil {
		return err
	}
	if logger != nil {
		logger.Info("using inherited systemd socket", "listeners", len(listeners), "addr", listeners[0].Addr().String())
	}
	return server.Serve(listeners[0])
}

func inheritedListenerFromEnv() (net.Listener, error) {
	return inheritedListenerNamed(inheritedListenerFDEnv)
}

// inheritedListenerNamed is the listener the supervisor passed under a
// variable, or nil when it passed none.
func inheritedListenerNamed(variable string) (net.Listener, error) {
	raw := strings.TrimSpace(os.Getenv(variable))
	if raw == "" {
		return nil, nil
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("invalid %s %q", variable, raw)
	}
	_ = os.Unsetenv(variable)
	file := os.NewFile(uintptr(fd), "subrouter-supervisor-listener")
	if file == nil {
		return nil, fmt.Errorf("listener fd %d is unavailable", fd)
	}
	listener, err := net.FileListener(file)
	closeErr := file.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		_ = listener.Close()
		return nil, closeErr
	}
	if os.Getenv(handedSocketsEnv) != "" { // this is the supervisor's own line then
		return listener, nil
	}
	return front.NewProxyProtocolListener(listener), nil
}

func inheritedSystemdListeners() ([]net.Listener, error) {
	pid, fdCount, ok, err := systemdListenFDs(os.Getpid(), os.Getenv)
	if err != nil || !ok {
		return nil, err
	}
	unsetSystemdListenEnv()
	if pid != os.Getpid() {
		return nil, nil
	}
	listeners := make([]net.Listener, 0, fdCount)
	var errs []error
	for i := 0; i < fdCount; i++ {
		fd := uintptr(3 + i)
		file := os.NewFile(fd, fmt.Sprintf("systemd-listen-fd-%d", i))
		if file == nil {
			errs = append(errs, fmt.Errorf("fd %d is unavailable", fd))
			continue
		}
		listener, listenErr := net.FileListener(file)
		closeErr := file.Close()
		if listenErr != nil {
			errs = append(errs, fmt.Errorf("fd %d: %w", fd, listenErr))
			continue
		}
		if closeErr != nil {
			_ = listener.Close()
			errs = append(errs, fmt.Errorf("fd %d: %w", fd, closeErr))
			continue
		}
		listeners = append(listeners, listener)
	}
	if len(listeners) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return listeners, nil
}

func systemdListenFDs(currentPID int, getenv func(string) string) (int, int, bool, error) {
	rawFDs := strings.TrimSpace(getenv("LISTEN_FDS"))
	if rawFDs == "" {
		return 0, 0, false, nil
	}
	fdCount, err := strconv.Atoi(rawFDs)
	if err != nil || fdCount < 0 {
		return 0, 0, true, fmt.Errorf("invalid LISTEN_FDS %q", rawFDs)
	}
	rawPID := strings.TrimSpace(getenv("LISTEN_PID"))
	pid, err := strconv.Atoi(rawPID)
	if err != nil {
		return 0, 0, true, fmt.Errorf("invalid LISTEN_PID %q", rawPID)
	}
	if pid != currentPID {
		return pid, fdCount, true, nil
	}
	return pid, fdCount, true, nil
}

func unsetSystemdListenEnv() {
	_ = os.Unsetenv("LISTEN_PID")
	_ = os.Unsetenv("LISTEN_FDS")
	_ = os.Unsetenv("LISTEN_FDNAMES")
}

package main

import (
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

	"github.com/discordwell/subrouter/internal/proxy"
)

// The guard is a fixed parameter on every serving entry point, ahead of the
// variadic stop hooks, so no caller can reach listenAndServeHTTP without
// deciding about it: it is the only §12 refusal an inherited listener gets.
//
// public is the --public-addr server, or nil. serve starts it; the signal
// handling here retires and drains it with the private server, so neither
// listener's clients are treated worse than the other's.
func listenAndServeWithSignalsAndLocalSocket(server, public *http.Server, socket string, lifecycle *proxy.Lifecycle, shutdownTimeout time.Duration, logger *slog.Logger, guard listenerGuard, stopActiveGenerationTasks ...func()) error {
	socket = filepath.Clean(strings.TrimSpace(socket))
	if socket == "." || socket == "" {
		return listenAndServeWithSignals(server, public, lifecycle, shutdownTimeout, logger, guard, stopActiveGenerationTasks...)
	}
	listener, err := openPrivateLocalDataListener(socket)
	if err != nil {
		return fmt.Errorf("local-data-socket: %w", err)
	}
	defer func() {
		_ = listener.Close()
	}()
	localErrCh := make(chan error, 1)
	go func() {
		serveErr := server.Serve(listener)
		if errors.Is(serveErr, http.ErrServerClosed) || errors.Is(serveErr, net.ErrClosed) {
			serveErr = nil
		}
		localErrCh <- serveErr
	}()
	return listenAndServeWithSignalsExtra(server, public, lifecycle, shutdownTimeout, logger, guard, localErrCh, stopActiveGenerationTasks...)
}

func openPrivateLocalDataListener(socket string) (net.Listener, error) {
	if !filepath.IsAbs(socket) || socket == string(filepath.Separator) {
		return nil, errors.New("path must be absolute")
	}
	parent, err := validatePrivateLocalServingStorePath(filepath.Dir(socket), true)
	if err != nil || parent != filepath.Dir(socket) {
		return nil, errors.New("parent must be canonical, current-user-owned, and not group/world writable")
	}
	parentInfo, err := os.Stat(parent)
	if err != nil {
		return nil, err
	}
	lease, err := acquireLocalDataSocketLease(socket)
	if err != nil {
		return nil, err
	}
	releaseLease := true
	defer func() {
		if releaseLease {
			_ = lease.Close()
		}
	}()
	if !lease.parentMatches(parentInfo) {
		return nil, errors.New("local data socket parent changed during lease acquisition")
	}
	if err := lease.removeStaleSocket(); err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if unixListener, ok := listener.(*net.UnixListener); ok {
		unixListener.SetUnlinkOnClose(false)
	}
	if currentParent, err := os.Stat(parent); err != nil || !lease.parentMatches(currentParent) {
		_ = listener.Close()
		return nil, errors.New("local data socket parent changed during listener creation")
	}
	if err := unixFchmodatLocalDataSocket(lease, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	owned, err := wrapOwnedLocalDataListener(listener, socket, lease)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	releaseLease = false
	return owned, nil
}

func listenAndServeWithSignals(server, public *http.Server, lifecycle *proxy.Lifecycle, shutdownTimeout time.Duration, logger *slog.Logger, guard listenerGuard, stopActiveGenerationTasks ...func()) error {
	return listenAndServeWithSignalsExtra(server, public, lifecycle, shutdownTimeout, logger, guard, nil, stopActiveGenerationTasks...)
}

func listenAndServeWithSignalsExtra(server, public *http.Server, lifecycle *proxy.Lifecycle, shutdownTimeout time.Duration, logger *slog.Logger, guard listenerGuard, extraErrCh <-chan error, stopActiveGenerationTasks ...func()) error {
	errCh := make(chan error, 1)
	go func() {
		err := listenAndServeHTTP(server, logger, guard)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	sigCh := make(chan os.Signal, 2)
	watched := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if retireSignal != nil {
		watched = append(watched, retireSignal)
	}
	signal.Notify(sigCh, watched...)
	defer signal.Stop(sigCh)
	return serveUntilSignal(server, public, lifecycle, shutdownTimeout, logger, errCh, extraErrCh, sigCh, stopActiveGenerationTasks...)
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

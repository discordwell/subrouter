package main

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// A supervisor that only holds sockets hands each worker the open ones, and the worker accepts on them itself: no byte goes
// through the supervisor. One that says none of this copies each connection to the worker as before (serve_listen.go).
const (
	// handedSocketsEnv names the sockets, in the order of their descriptors from 4 on. Descriptor 3 stays the supervisor's own line
	// to this worker, and then no PROXY line stands before what comes on it.
	handedSocketsEnv = "SUBROUTER_SOCKETS"
	// supervisorSocketEnv is where the supervisor takes commands, which sr asks the daemon.
	supervisorSocketEnv = "SUBROUTER_SUPERVISOR"
	// supervisorPIDEnv is the supervisor's process. A worker with another parent has lost it.
	supervisorPIDEnv = "SUBROUTER_SUPERVISOR_PID"
	// servePath is where the supervisor says on its line that this worker is the one. Until then it accepts nobody, and the
	// supervisor reads there what this worker has (proxy.SettingsReport).
	servePath = "/_subrouter/serve"

	handedPrivate = "private"
	handedPublic  = "public"
	handedClaude  = "claude"
)

func handedSockets() (map[string]net.Listener, error) {
	names := strings.TrimSpace(os.Getenv(handedSocketsEnv))
	if names == "" {
		return nil, nil
	}
	handed := map[string]net.Listener{}
	for i, name := range strings.Split(names, ",") {
		file := os.NewFile(uintptr(4+i), name)
		listener, err := net.FileListener(file)
		_ = file.Close()
		if err != nil {
			return nil, fmt.Errorf("the supervisor's socket %q: %w", name, err)
		}
		handed[name] = listener
	}
	return handed, nil
}

// serveHanded has servePath begin the accepting. When this worker is told to leave it closes its copies at once: the next one
// accepts on the same sockets, and what waits in their queue is that one's.
func (w *worker) serveHanded(server *http.Server, guard listenerGuard) error {
	private := w.handed[handedPrivate]
	if private == nil {
		return nil
	}
	if err := guard(private.Addr()); err != nil {
		return err
	}
	begin := sync.OnceFunc(func() {
		close(w.chosen)
		w.serveUntilLeaving(server.Serve, private, handedPrivate)
		if public := w.handed[handedPublic]; public != nil && w.publicServer != nil {
			w.serveUntilLeaving(w.servePublic, public, handedPublic)
		}
		if claude := w.handed[handedClaude]; claude != nil {
			w.serveUntilLeaving(server.Serve, loopbackTCPListener{Listener: claude, addr: claude.Addr()}, handedClaude)
		}
	})
	next, commands := server.Handler, w.server.ControlHandler()
	server.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, line := r.Context().Value(http.LocalAddrContextKey).(*net.UnixAddr) // the sockets that clients come by are TCP's, or say so
		switch {
		case !line || r.URL.Path != servePath:
			next.ServeHTTP(rw, r)
		case r.Method == http.MethodPost:
			begin()
			rw.WriteHeader(http.StatusNoContent)
		default:
			page := r.Clone(r.Context())
			page.URL.Path = proxy.SettingsPath
			commands.ServeHTTP(rw, page)
		}
	})
	return nil
}

// leaveWithoutSupervisor has a worker leave whose supervisor died, or it would keep the sockets from the next one. It is the first
// thing that serve starts, since a worker that was not told to serve yet holds them too. That one has nobody to finish.
func (w *worker) leaveWithoutSupervisor() {
	parent := os.Getenv(supervisorPIDEnv)
	for ; parent != ""; time.Sleep(200 * time.Millisecond) {
		if strconv.Itoa(os.Getppid()) != parent {
			select {
			case <-w.chosen:
			default:
				os.Exit(1)
			}
			slog.Warn("the supervisor is gone; this worker leaves")
			if self, err := os.FindProcess(os.Getpid()); err == nil {
				_ = self.Signal(retireSignal)
			}
			return
		}
	}
}

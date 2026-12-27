//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	settings "github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// heldSocket is an address that the supervisor keeps open for as long as it runs. It accepts nobody there. Each worker does, on its
// own copy of the same socket, so no connection ends with a worker that another one replaces, and what comes while none accepts
// waits in the queue.
type heldSocket struct {
	name, address string
	file          *os.File // what the workers inherit
}

func holdSocket(name, address string, listener net.Listener) (heldSocket, error) {
	defer listener.Close()
	if named, ok := listener.(*net.UnixListener); ok {
		named.SetUnlinkOnClose(false)
	}
	file, err := listener.(interface{ File() (*os.File, error) }).File()
	if err != nil {
		return heldSocket{}, err
	}
	defer file.Close()
	// os/exec asks a file for its descriptor, and one that knows that it does not block is made to block then, for every process
	// that has the socket. So the file that is kept is made here while the socket blocks, and knows nothing.
	fd, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		return heldSocket{}, err
	}
	return heldSocket{name, address, os.NewFile(uintptr(fd), name)}, unix.SetNonblock(fd, true)
}

func (h heldSocket) close() {
	_ = h.file.Close()
	if h.name == handedClaude {
		_ = os.Remove(h.address)
	}
}

// openAddresses opens what config.json names now and is not open yet. dropped are those that it names no more: the worker that runs
// accepts there still, and they close once the next one serves. unopened says what this machine does not let it open. What was held
// under that name stays then, so a slip in the file, or an address that comes late, takes nobody else's with it.
func openAddresses(open []heldSocket) (sockets, dropped []heldSocket, unopened []string, err error) {
	named, _, _, err := settings.Load(storepath.StateDir())
	if err != nil {
		return nil, nil, nil, err
	}
	for _, one := range []struct {
		name, address string
		open          func(string) (net.Listener, error)
	}{
		{handedPrivate, named.Listen, openPrivateAddr},
		{handedPublic, named.PublicListen, openShared}, // with the process that this supervisor takes over from
		{handedClaude, "", nil},
	} {
		i := slices.IndexFunc(open, func(held heldSocket) bool { return held.name == one.name })
		if i >= 0 && (open[i].address == one.address || one.open == nil) {
			sockets = append(sockets, open[i])
			continue
		}
		if one.address != "" {
			var held heldSocket
			listener, err := one.open(one.address)
			if err == nil {
				held, err = holdSocket(one.name, one.address, listener)
			}
			if err != nil {
				unopened = append(unopened, fmt.Sprintf("the %s address %s can't be opened: %v", one.name, one.address, err))
				if i >= 0 {
					sockets = append(sockets, open[i])
				}
				continue
			}
			sockets = append(sockets, held)
		}
		if i >= 0 {
			dropped = append(dropped, open[i])
		}
	}
	return sockets, dropped, unopened, nil
}

// closeNew closes what was opened for a worker that does not serve.
func (s *supervisor) closeNew(sockets []heldSocket) {
	for _, held := range sockets {
		if !slices.Contains(s.sockets, held) {
			held.close()
		}
	}
}

// ownClaudeSocket is as long as the name for which the path's length is checked (checkPrivateSocketPathLength).
func ownClaudeSocket(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".own")
}

// openClaudeSocket binds the Claude socket once, under a name of its own beside the served path. The path is only a second name of
// it, which the keeper puts there and takes away (linkLeasedClaudeSocket). So whatever happens to the path, no worker needs another
// socket.
func openClaudeSocket(path string) (heldSocket, error) {
	if _, _, err := servedSocketParent(path); err != nil {
		return heldSocket{}, err
	}
	own := ownClaudeSocket(path)
	if err := prepareControlSocket(own); err != nil {
		return heldSocket{}, err
	}
	listener, err := net.Listen("unix", own)
	if err != nil {
		return heldSocket{}, err
	}
	held, err := holdSocket(handedClaude, own, listener)
	return held, errors.Join(err, os.Chmod(own, 0o600))
}

// linkLeasedClaudeSocket is openLeasedClaudeSocket for a socket that openClaudeSocket bound.
func linkLeasedClaudeSocket(path string) (leasedListener, error) {
	return leaseClaudeSocket(path, filepath.Base(ownClaudeSocket(path)))
}

// parked is the listener of a name whose socket the workers accept on.
type parked struct {
	addr   net.Addr
	closed context.Context
	close  context.CancelFunc
}

func park(path string) net.Listener {
	closed, end := context.WithCancel(context.Background())
	return parked{&net.UnixAddr{Name: path, Net: "unix"}, closed, end}
}

func (p parked) Accept() (net.Conn, error) { <-p.closed.Done(); return nil, net.ErrClosed }
func (p parked) Close() error              { p.close(); return nil }
func (p parked) Addr() net.Addr            { return p.addr }

// openMissing gives the workers an address that can be opened by now, and a new Claude socket where the supervisor's own name for
// it is gone too, with its folder for one. Only a new worker can get another socket, so one is started when there is one to get.
func (s *supervisor) openMissing() {
	if !s.upgradeMu.TryLock() {
		return
	}
	defer s.unlock()
	if !s.accepting() {
		return
	}
	if len(s.unopened) > 0 {
		sockets, _, unopened, err := openAddresses(s.sockets)
		s.owed = s.owed || err == nil && len(unopened) < len(s.unopened)
		s.closeNew(sockets) // the change of worker opens them again
	}
	if s.claudeSocket.kept() != nil {
		if _, err := os.Lstat(ownClaudeSocket(s.claudeSocket.path)); errors.Is(err, os.ErrNotExist) {
			if next, err := openClaudeSocket(s.claudeSocket.path); err == nil { // else the keeper says what is wrong with the path
				kept := slices.DeleteFunc(slices.Clone(s.sockets), func(held heldSocket) bool { return held.name == handedClaude })
				for _, held := range s.sockets {
					if held.name == handedClaude {
						_ = held.file.Close() // and its name is the next one's
					}
				}
				s.sockets, s.owed = append(kept, next), true
			}
		}
	}
	if s.owed {
		if err := s.changeWorker(s.known.wanted(s.config.WorkerBin), false); err != nil {
			slog.Error("a socket can be opened now, and no new worker comes up to take it", "do", "read what the worker logged", "error", err)
		}
	}
}

// pageOf is what a worker says of itself on its line, before anybody else can ask it. A build from before this says nothing.
func (s *supervisor) pageOf(worker *workerGeneration, patience time.Duration) (page proxy.SettingsReport, err error) {
	response, err := s.ask(worker, http.MethodGet, patience)
	if err != nil {
		return page, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusOK {
		err = json.NewDecoder(response.Body).Decode(&page)
	}
	return page, err
}

// serveWith tells a worker that it is the one. A build that knows no handed sockets says 404, and is refused.
func (s *supervisor) serveWith(worker *workerGeneration) error {
	response, err := s.ask(worker, http.MethodPost, 10*time.Second)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("this build cannot accept on the supervisor's sockets (it answered %d): it is too old for it", response.StatusCode)
	}
	return nil
}

func (s *supervisor) ask(worker *workerGeneration, method string, patience time.Duration) (*http.Response, error) {
	request, err := http.NewRequestWithContext(s.running, method, "http://subrouter-worker"+servePath, nil)
	if err != nil {
		return nil, err
	}
	transport := workerTransport(worker)
	transport.DisableKeepAlives = true
	return (&http.Client{Timeout: patience, Transport: transport}).Do(request)
}

// look refuses a worker with fewer accounts than the one that serves, before it answers anybody.
func (s *supervisor) look(next *workerGeneration) error {
	after, err := s.pageOf(next, 10*time.Second)
	if err != nil {
		return fmt.Errorf("it does not say what it has: %w", err)
	}
	before, err := s.pageOf(s.activeWorker(), 2*time.Second)
	if err == nil && before.Accounts != nil && after.Accounts != nil && *after.Accounts < *before.Accounts {
		return fmt.Errorf("it has %d accounts, and the one before had %d", *after.Accounts, *before.Accounts)
	}
	return nil
}

// hungLeaver is how long a worker that leaves may say nothing on its line. Its last ten minutes, in which the line is closed
// already, are shorter. A variable for a test.
var hungLeaver = 15 * time.Minute

// sayGoodbye waits for the end of a worker that was told to leave. At the signal it lets go of the sockets, tells each client on
// its next answer to connect anew, and exits by itself after its last answer. Nobody waits for that, so no answer that moves is cut.
// One that is silent already may not hear the signal either, and then accepts beside the next one: it has --worker-stop-grace.
func (s *supervisor) sayGoodbye(worker *workerGeneration) {
	started, limit := time.Now(), hungLeaver
	if _, err := readyStatus(worker, 2*time.Second); err != nil {
		limit = min(limit, s.config.WorkerStopGrace)
	}
	heard, every := started, min(10*time.Second, limit/4)
	for gone := false; !gone; {
		select {
		case <-worker.done:
			gone = true
		case <-time.After(every):
			if _, err := readyStatus(worker, every); err == nil {
				heard = time.Now()
			} else if time.Since(heard) > limit {
				_ = worker.command.Process.Kill()
			}
		}
	}
	slog.Info("subrouter worker gone", "generation", worker.id, "pid", worker.command.Process.Pid, "after", time.Since(started).Round(time.Second), "error", worker.waitError())
	s.forget(worker)
}

// openWorkerSocket binds a private socket in directory for a worker to
// inherit. The supervisor keeps no copy and dials the path, so closing its
// own must not unlink it.
func openWorkerSocket(directory, name string) (string, *os.File, error) {
	address := filepath.Join(directory, name+".sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		return "", nil, err
	}
	defer listener.Close()
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(address, 0o600); err != nil {
		return "", nil, err
	}
	file, err := listener.File()
	return address, file, err
}

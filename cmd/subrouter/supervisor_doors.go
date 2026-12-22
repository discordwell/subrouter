package main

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
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/front"
)

// PATCHES section 151.3. The supervisor holds every address a worker serves
// and hands each connection to the generation that was active when it came,
// so an upgrade closes none of them. Beside --addr these are the TLS listener
// (--public-addr) and the drain socket. A worker gets one private socket for
// each, inherited under the door's variable, and ends TLS itself.
type supervisorDoor struct {
	name  string
	fdEnv string
}

const (
	publicListenerFDEnv = "SUBROUTER_PUBLIC_LISTEN_FD"
	drainListenerFDEnv  = "SUBROUTER_DRAIN_LISTEN_FD"
)

var (
	publicDoor = supervisorDoor{name: "public", fdEnv: publicListenerFDEnv}
	drainDoor  = supervisorDoor{name: "drain", fdEnv: drainListenerFDEnv}
)

// workerDoors are the doors a worker with these arguments serves.
func workerDoors(args []string) []supervisorDoor {
	doors := []supervisorDoor{drainDoor}
	if publicAddrOf(args) != "" {
		doors = append(doors, publicDoor)
	}
	return doors
}

// publicAddrOf is the --public-addr in serve arguments, or "".
func publicAddrOf(args []string) string {
	address := ""
	for i, arg := range args {
		name, value, joined := strings.Cut(strings.TrimPrefix(arg, "-"), "=")
		if name != "-public-addr" && name != "public-addr" || !strings.HasPrefix(arg, "-") {
			continue
		}
		switch {
		case joined:
			address = value
		case i+1 < len(args):
			address = args[i+1]
		}
	}
	return strings.TrimSpace(address)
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

// stableDoors are the open stable listeners behind the doors.
type stableDoors struct {
	listeners []net.Listener
	names     []string
	serving   sync.WaitGroup
}

// openStableDoors binds the public address the initial worker was given and
// the drain socket. The address is fixed until the supervisor restarts. The
// drain socket is soft, as it is in a plain daemon.
func openStableDoors(publicAddr string) (*stableDoors, error) {
	doors := &stableDoors{}
	if publicAddr != "" {
		// Shared with the process this supervisor takes over from, which binds
		// the same port as the same user (setReusePort).
		listener, err := (&net.ListenConfig{Control: setReusePort}).Listen(context.Background(), "tcp", publicAddr)
		if err != nil {
			return nil, fmt.Errorf("public listener %s: %w", publicAddr, err)
		}
		doors.add(publicDoor, listener)
	}
	path, err := drainSocketPath(os.Getenv)
	if err == nil && path != "" {
		var listener net.Listener
		if listener, err = openPrivateDrainSocketListener(path, drainSocketPeerAllowed, slog.Default()); err == nil {
			doors.add(drainDoor, listener)
		}
	}
	if err != nil {
		slog.Error("drain socket not served; drain with the admin token instead", "path", path, "error", err)
	}
	return doors, nil
}

func (d *stableDoors) add(door supervisorDoor, listener net.Listener) {
	d.listeners = append(d.listeners, listener)
	d.names = append(d.names, door.name)
}

// serve routes every door's connections. failed is told of a listener that
// stopped without being closed.
func (d *stableDoors) serve(router *front.Router, failed func(error)) {
	for i, listener := range d.listeners {
		name := d.names[i]
		d.serving.Add(1)
		go func() {
			defer d.serving.Done()
			if err := router.ServeDoor(listener, name); !errors.Is(err, net.ErrClosed) {
				failed(fmt.Errorf("%s listener stopped: %w", name, err))
			}
		}()
	}
}

// close closes the doors and joins their accept loops, so that no connection
// is accepted after it returns.
func (d *stableDoors) close() {
	for _, listener := range d.listeners {
		_ = listener.Close()
	}
	d.serving.Wait()
}

// workerLaunch is what a reload gives the workers from then on: serve's
// arguments and the whole environment.
type workerLaunch struct {
	Args []string `json:"args"`
	Env  []string `json:"env"`
}

// maxWorkerLaunchBytes is above the most a kernel passes a process.
const maxWorkerLaunchBytes = 8 << 20

// workerLaunchFrom reads the launch an upgrade carries, or nil for none.
func (s *supervisor) workerLaunchFrom(body io.Reader) (*workerLaunch, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxWorkerLaunchBytes+1))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil, err
	}
	var launch workerLaunch
	if err := json.Unmarshal(raw, &launch); err != nil {
		return nil, fmt.Errorf("parse worker launch: %w", err)
	}
	if s.config.WorkerConfig != "" {
		return nil, errors.New("this supervisor reads its workers' arguments and environment from --worker-config")
	}
	if len(launch.Env) == 0 {
		return nil, errors.New("worker launch has no environment")
	}
	return &launch, validateWorkerArgs(launch.Args)
}

// reloadSupervisor asks the supervisor on config.ControlSocket for a worker
// with this process's arguments and environment. It is systemd's ExecReload,
// for which systemd reads the unit's EnvironmentFile again, so a reload
// applies an edited one with no connection closed.
func reloadSupervisor(config supervisorConfig, out io.Writer) error {
	body, err := json.Marshal(workerLaunch{Args: config.WorkerArgs, Env: os.Environ()})
	if err != nil {
		return err
	}
	client := &http.Client{
		// The supervisor waits ReadyTimeout for the worker, and answers then.
		Timeout: config.ReadyTimeout + 30*time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", config.ControlSocket)
		}},
	}
	response, err := client.Post("http://supervisor/_subrouter/upgrade", "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("ask the supervisor to reload: %w", err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("the supervisor kept its worker: %s", strings.TrimSpace(string(answer)))
	}
	_, err = fmt.Fprintf(out, "reloaded: %s", answer)
	return err
}

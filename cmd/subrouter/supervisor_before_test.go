//go:build !windows

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// supervisorBefore has a test's `supervise` play a supervisor from before 2026-12-27.
const supervisorBefore = "SUBROUTER_TEST_SUPERVISOR_BEFORE=1"

// superviseAsBefore is such a supervisor, as a Mac runs until its next login: it opens the addresses of its command line, copies each
// connection to its worker behind a PROXY line, and starts what has the program's name and nothing else. It goes with what the worker
// and sr update have for it.
func superviseAsBefore(args []string) error {
	c, err := parseSupervisorConfig(args)
	if err != nil {
		return err
	}
	type its struct {
		folder string
		cmd    *exec.Cmd
		ended  chan struct{}
		open   atomic.Int64
	}
	var active atomic.Pointer[its]
	var all []*its
	public := flagsIn(c.WorkerArgs)["public-addr"]
	start := func() (*its, error) {
		folder, err := os.MkdirTemp("", "before-")
		if err != nil {
			return nil, err
		}
		w := &its{folder: folder, ended: make(chan struct{})}
		w.cmd = exec.Command(c.WorkerBin, append([]string{"serve", "--addr", filepath.Join(folder, "worker.sock")}, c.WorkerArgs...)...)
		w.cmd.Env, w.cmd.Stdout, w.cmd.Stderr = os.Environ(), os.Stdout, os.Stderr
		for i, one := range [][2]string{{"worker", inheritedListenerFDEnv}, {"drain", drainListenerFDEnv}, {"public", publicListenerFDEnv}} {
			if one[0] == "public" && public == "" {
				continue
			}
			_, file, err := openWorkerSocket(folder, one[0])
			if err != nil {
				return nil, err
			}
			defer file.Close()
			w.cmd.ExtraFiles, w.cmd.Env = append(w.cmd.ExtraFiles, file), append(w.cmd.Env, fmt.Sprintf("%s=%d", one[1], 3+i))
		}
		if err := w.cmd.Start(); err != nil {
			return nil, err
		}
		all = append(all, w)
		go func() {
			err = w.cmd.Wait()
			close(w.ended)
		}()
		line := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true, Dial: func(string, string) (net.Conn, error) {
			conn, err := net.Dial("unix", filepath.Join(folder, "worker.sock"))
			if err == nil {
				_, err = io.WriteString(conn, "PROXY UNKNOWN\r\n")
			}
			return conn, err
		}}}
		answers := false
		for deadline := time.Now().Add(c.ReadyTimeout); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			select {
			case <-w.ended:
				return nil, fmt.Errorf("worker exited before readiness: %w", err)
			default:
			}
			if response, err := line.Get("http://worker/_subrouter/ready"); err == nil {
				_ = response.Body.Close()
				if answers = true; response.StatusCode == http.StatusOK {
					return w, nil
				}
			}
		}
		if answers {
			return w, nil // as it does where the one before is not ready either
		}
		_ = w.cmd.Process.Kill()
		return nil, fmt.Errorf("worker readiness timed out")
	}
	first, err := start()
	if err != nil {
		return err
	}
	active.Store(first)
	for name, address := range map[string]string{"worker": c.Addr, "public": public} {
		if address == "" {
			continue
		}
		listener, err := (&net.ListenConfig{Control: setReusePort}).Listen(context.Background(), "tcp", address)
		if err != nil {
			return err
		}
		go func() {
			for {
				client, err := listener.Accept()
				if err != nil {
					return
				}
				w := active.Load()
				w.open.Add(1)
				go func() {
					defer w.open.Add(-1)
					defer client.Close()
					worker, err := net.Dial("unix", filepath.Join(w.folder, name+".sock"))
					if err != nil {
						return
					}
					defer worker.Close()
					from, to := client.RemoteAddr().(*net.TCPAddr), client.LocalAddr().(*net.TCPAddr)
					_, _ = fmt.Fprintf(worker, "PROXY TCP4 %s %s %d %d\r\n", from.IP, to.IP, from.Port, to.Port)
					var both sync.WaitGroup
					for _, way := range [][2]net.Conn{{worker, client}, {client, worker}} {
						both.Go(func() {
							_, _ = io.Copy(way[0], way[1])
							_ = way[0].(interface{ CloseWrite() error }).CloseWrite()
						})
					}
					both.Wait()
				}()
			}
		}()
	}
	end := func(w *its, grace time.Duration) {
		_ = w.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-w.ended:
		case <-time.After(grace):
			_ = w.cmd.Process.Kill()
			<-w.ended
		}
	}
	var one sync.Mutex
	commands := http.NewServeMux()
	status := func(w http.ResponseWriter, _ *http.Request) {
		now := active.Load()
		_ = json.NewEncoder(w).Encode(map[string]any{"active": map[string]string{"address": filepath.Join(now.folder, "worker.sock")}, "active_worker": map[string]int{"pid": now.cmd.Process.Pid},
			"version": cmp.Or(os.Getenv("SUBROUTER_TEST_SUPERVISOR_VERSION"), "v0.1.168-0.20261122223258-24c12612c893")})
	}
	commands.HandleFunc("GET /_subrouter/supervisor-status", status)
	commands.HandleFunc("POST /_subrouter/upgrade", func(w http.ResponseWriter, r *http.Request) {
		one.Lock()
		defer one.Unlock()
		next, err := start()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		old := active.Swap(next)
		_ = old.cmd.Process.Signal(retireSignal)
		go func() {
			for old.open.Load() > 0 {
				time.Sleep(20 * time.Millisecond)
			}
			end(old, c.WorkerStopGrace)
		}()
		status(w, r)
	})
	control, err := net.Listen("unix", c.ControlSocket)
	if err != nil {
		return err
	}
	go func() { _ = http.Serve(control, commands) }()
	told := make(chan os.Signal, 1)
	signal.Notify(told, syscall.SIGTERM)
	<-told
	one.Lock()
	var stopped sync.WaitGroup
	for _, w := range all {
		stopped.Go(func() { end(w, c.DrainTimeout+c.WorkerStopGrace) })
	}
	stopped.Wait()
	return nil
}

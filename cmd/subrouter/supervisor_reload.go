//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
)

// workerLaunch is what a reload gives the workers from then on: serve's
// arguments and the whole environment.
type workerLaunch struct {
	Args []string `json:"args"`
	Env  []string `json:"env"`
	// Start is a build for this one worker, by its path. sr update gives it the program's name once it serves, so one that never
	// came up is not what the next crash or the next start of the machine finds (PATCHES section 69.2).
	Start string `json:"start"`
	// Back is the end of a build on trial that sr update found to be no good. Any other word leaves the build that serves.
	Back bool `json:"back"`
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
	if launch.Start != "" || launch.Back {
		return &launch, nil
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
	post := func() (*http.Response, error) {
		return client.Post("http://supervisor/_subrouter/upgrade", "application/json", bytes.NewReader(body))
	}
	response, err := post()
	for range 20 { // its socket is closed for a moment while it goes on in a new build
		if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
			break
		}
		time.Sleep(250 * time.Millisecond)
		response, err = post()
	}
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

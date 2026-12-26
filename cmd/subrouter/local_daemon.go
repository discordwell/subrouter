package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/storepath"
)

// localDaemon is this machine's daemon as sr gives it a command: over control.sock, which asks for no token and works whatever
// address the daemon listens on. Where no such socket answers, a daemon from before it, it is asked at its private address.
func localDaemon() srServerConfig {
	server := srServerConfig{Name: "local", URL: localBaseURL()}
	if path := controlSockHere(); path != "" {
		server.requestClient = &http.Client{
			Transport: &http.Transport{
				DisableKeepAlives: true,
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", path)
				},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return server
}

// controlSockHere is the control.sock that a daemon of this machine answers, or "". SUBROUTER_LOCAL_BASE_URL names a daemon by
// its address, and then that one is asked and no other.
func controlSockHere() string {
	path, _ := findControlSock()
	return path
}

// findControlSock is controlSockHere, and where no daemon answers what kept this user from one: a folder that it may not look into,
// as that of a box's service, or a socket that is another's.
func findControlSock() (path string, denied error) {
	if runtime.GOOS == "windows" || strings.TrimSpace(os.Getenv("SUBROUTER_LOCAL_BASE_URL")) != "" {
		return "", nil
	}
	for _, folder := range daemonFolders(os.Getenv) {
		path := filepath.Join(folder, controlSockName)
		// Not through a link: for root, in a folder of the service's user, that could lead to any socket.
		info, err := os.Lstat(path)
		if err == nil && info.Mode().Type() == os.ModeSocket {
			var conn net.Conn
			if conn, err = net.DialTimeout("unix", path, 250*time.Millisecond); err == nil {
				_ = conn.Close()
				return path, nil
			}
		}
		if denied == nil && errors.Is(err, fs.ErrPermission) {
			denied = err
		}
	}
	return "", denied
}

// daemonFolders are the state folders in which this machine's daemon may be: the one that SUBROUTER_STATE_DIR names, and else
// this user's own and the systemd service's.
func daemonFolders(getenv func(string) string) (folders []string) {
	if named := strings.TrimSpace(getenv("SUBROUTER_STATE_DIR")); named != "" {
		return []string{named}
	}
	envFile := systemdDefaultPath(systemdConfig{ServiceName: defaultSystemdServiceName})
	for _, folder := range []string{storepath.StateDir(), readDefaultValue(envFile, "SUBROUTER_STATE_DIR"), systemdServiceHome} {
		if folder = filepath.Clean(folder); filepath.IsAbs(folder) && !slices.Contains(folders, folder) {
			folders = append(folders, folder)
		}
	}
	return folders
}

// systemdServiceHome is install-systemd's default --home, the state folder of a box's service (its bootstrap script never overrides
// it). A variable for tests.
var systemdServiceHome = "/var/lib/subrouter"

// daemonFolder is the state folder of this machine's daemon: where its control.sock answers, else this user's own.
func daemonFolder() string {
	if path := controlSockHere(); path != "" {
		return filepath.Dir(path)
	}
	return storepath.StateDir()
}

// readyLocalDaemon is localDaemon, started first if it does not run.
func (r srRunner) readyLocalDaemon(ctx context.Context, start daemonStarter) (srServerConfig, error) {
	if server := localDaemon(); server.requestClient != nil {
		return server, nil
	}
	if !ensureLocalHealthy(ctx, fallbackHTTPClient(), localBaseURL(), start, r.errOut) {
		return srServerConfig{}, fmt.Errorf("local proxy is unavailable; run '%s doctor'", r.programOrSubrouter())
	}
	return r.localServingServer()
}

func (r srRunner) serverRequestClient(server srServerConfig, timeout time.Duration) *http.Client {
	if server.requestClient != nil {
		client := *server.requestClient
		client.Timeout = timeout
		return &client
	}
	if r.client != nil {
		return r.client
	}
	return &http.Client{Timeout: timeout}
}

func (r srRunner) securedRequestClientForServer(server srServerConfig, rawURL string, timeout time.Duration) (*http.Client, error) {
	client := r.serverRequestClient(server, timeout)
	if server.requestClient != nil {
		return client, nil
	}
	return securedServerRequestClient(client, rawURL)
}

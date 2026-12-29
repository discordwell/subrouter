package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/agents/claude"
)

// What tests call by a shorter name than the program does.

func codexArgs(args []string, baseURL, userEmail, accountID string) []string {
	return codexArgsWithLocalProxyToken(
		args,
		baseURL,
		userEmail,
		accountID,
		"",
	)
}

func (r srRunner) requireNativeProxyDataPlane(ctx context.Context, root, proxyToken string) error {
	client := r.client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return r.requireNativeProxyDataPlaneWithClient(ctx, root, proxyToken, client)
}

func startNativeProxyRelay(targetRoot string, spec nativeProxySpec, sessionID, proxyToken, forcedAccountID string) (*nativeProxyRelay, error) {
	transport, err := nativeProxyRelayTransport(targetRoot)
	if err != nil {
		return nil, fmt.Errorf("secure proxy target transport: %w", err)
	}
	return startProxyRelay(targetRoot, spec.route, spec.agent, sessionID, proxyToken, forcedAccountID, "", "", transport)
}

// emptyClaudeProfile lists an account that has a folder and no login.
func emptyClaudeProfile(t *testing.T, store claude.Store, name string) string {
	t.Helper()
	folder := filepath.Join(store.InstancesDir(), name)
	if err := errors.Join(os.MkdirAll(folder, 0o700), store.RegisterProfile(name, name)); err != nil {
		t.Fatal(err)
	}
	return folder
}

// lockedBuffer takes the output of a child process while a test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

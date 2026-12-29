package claude

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
)

// What tests call by a shorter name than the program does.

// CreateProfile lists an account that has a folder and no login.
func (s Store) CreateProfile(name string) (string, error) {
	folder := filepath.Join(s.InstancesDir(), name)
	return folder, errors.Join(s.initInstanceDir(folder), s.RegisterProfile(name, name))
}

// capturedLog swaps the process-wide slog default for a text handler writing
// to a buffer, and runs onRecord (when set) for every record, on the logging
// goroutine, before the call that logged returns.
type capturedLog struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	onRecord func(slog.Record)
}

func (c *capturedLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *capturedLog) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

type capturedLogHandler struct {
	slog.Handler
	log *capturedLog
}

func (h capturedLogHandler) Handle(ctx context.Context, record slog.Record) error {
	err := h.Handler.Handle(ctx, record)
	if h.log.onRecord != nil {
		h.log.onRecord(record)
	}
	return err
}

func captureLog(t *testing.T) *capturedLog {
	t.Helper()
	captured := &capturedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(capturedLogHandler{Handler: slog.NewTextHandler(captured, nil), log: captured}))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return captured
}

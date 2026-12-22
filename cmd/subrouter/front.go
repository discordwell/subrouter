package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/relay"
)

// startFront has server's own front carry its clients' turns. stop ends it and
// saves where each chat lives a last time.
func startFront(server *proxy.Server, stateDir, publicAddr string) (stop func(), err error) {
	if strings.TrimSpace(publicAddr) != "" {
		identity, err := proxy.LoadOrCreateBoxIdentity(stateDir)
		if err != nil {
			return nil, fmt.Errorf("public listener identity: %w", err)
		}
		server.FrontPin = identity.Fingerprint
	}
	slog.Warn(forTests)
	front := server.NewFront()
	front.Moves = true
	places := filepath.Join(stateDir, "peer-holds.json")
	ctx, cancel := context.WithCancel(context.Background())
	kept := front.Keep(ctx, places)
	go front.Run(ctx)
	server.Front = front
	return func() { cancel(); <-kept }, nil
}

type warmFront struct{ *relay.Front }

func (f warmFront) KeepWarm(ctx context.Context) { f.Run(ctx) }

// newRelayFront is a front that runs alone, on a machine without accounts.
func newRelayFront(boxes []*relay.Box, token string, logger *slog.Logger) *relay.Front {
	for _, box := range boxes {
		box.Know(token)
	}
	logger.Warn(forTests)
	front := relay.NewFront(func() []*relay.Box { return boxes }, logger)
	front.Moves = true
	// A rented machine can be small, and its work comes first.
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		var total int64 // in kB, on the first line
		if _, err := fmt.Sscanf(string(raw), "MemTotal: %d", &total); err == nil {
			front.Room.Bytes = min(front.Room.Bytes, total<<10/8)
		}
	}
	return front
}

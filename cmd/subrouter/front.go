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
	"github.com/discordwell/subrouter/internal/storepath"
)

// moves is relay.Front's Moves. The owner hasn't said yet whether a chat may leave
// a box that is gone, so it is off (2026-12-23). Tests turn it on (front_moves.go).
var moves bool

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
	life, end := context.WithCancel(context.Background())
	front := server.NewFront(life)
	front.Moves = moves
	askInOrder(front)
	kept := front.Keep(filepath.Join(stateDir, "peer-holds.json"))
	go front.Run()
	server.Front = front
	return func() { end(); <-kept }, nil
}

type warmFront struct{ *relay.Front }

func (f warmFront) KeepWarm(context.Context) { f.Run() }

// newRelayFront is a front that runs alone, on a machine without accounts. It
// keeps its places on disk where it can: after a restart it can ask no box that
// is silent whose a session is, and would place each of its sessions anew.
func newRelayFront(boxes []*relay.Box, token string, logger *slog.Logger) (front *relay.Front, stop func()) {
	for _, box := range boxes {
		box.Know(token)
	}
	logger.Warn(forTests)
	life, end := context.WithCancel(context.Background())
	front = relay.NewFront(life, func() []*relay.Box { return boxes }, logger)
	front.Moves = moves
	askInOrder(front)
	front.NewToken = "\"subrouter token mint <name> --role membership\" there makes a new one. Put it in the relay's --token-file and restart the relay."
	// A rented machine can be small, and its work comes first.
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		var total int64 // in kB, on the first line
		if _, err := fmt.Sscanf(string(raw), "MemTotal: %d", &total); err == nil {
			front.Room.Bytes = min(front.Room.Bytes, total<<10/8)
		}
	}
	state := storepath.StateDir()
	if err := os.MkdirAll(state, 0o700); err != nil {
		logger.Warn("where each session lives is forgotten at a restart", "error", err)
		return front, end
	}
	saved := front.Keep(filepath.Join(state, "relay-places.json"))
	return front, func() { end(); <-saved }
}

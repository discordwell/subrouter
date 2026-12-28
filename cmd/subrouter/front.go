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
	life, end := context.WithCancel(context.Background())
	front := server.NewFront(life)
	// The first box keeps peer-holds.json, every other one peer-holds-<name>.json.
	kept := front.Keep(filepath.Join(stateDir, "peer-holds.json"))
	go front.Run()
	server.Front = front
	return func() { end(); <-kept }, nil
}

// newRelayFront is a front that runs alone, on a machine without accounts. It
// keeps its places on disk where it can: after a restart it can ask no box that
// is silent whose a session is, and would place each of its sessions anew.
func newRelayFront(boxes []*relay.Box, token string, logger *slog.Logger) (front *relay.Front, stop func()) {
	for _, box := range boxes {
		box.Know(token)
	}
	life, end := context.WithCancel(context.Background())
	front = relay.NewFront(life, func() []*relay.Box { return boxes }, logger)
	front.NewToken = "\"subrouter token mint <name> --role membership\" there makes a new one. Put it in the relay's --token-file and restart the relay."
	// A rented machine can be small, and its work comes first.
	if total := machineMemory("MemTotal"); total > 0 {
		front.Room.Bytes = min(front.Room.Bytes, total/8)
	}
	state := storepath.StateDir()
	if err := os.MkdirAll(state, 0o700); err != nil {
		logger.Warn("where each session lives is forgotten at a restart", "error", err)
		return front, end
	}
	saved := front.Keep(filepath.Join(state, "relay-places.json"))
	return front, func() { end(); <-saved }
}

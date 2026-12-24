package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/relay"
)

// `subrouter relay` is all of subrouter that a client machine needs (PATCHES
// §153): no account, no state folder, no peer.

const slowStartSetting = "/proc/sys/net/ipv4/tcp_slow_start_after_idle"

func relayCommand(args []string) error {
	flags := flag.NewFlagSet("relay", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:31415", "the `address` Claude Code and Codex are pointed at")
	tokenFile := flags.String("token-file", "", "the `file` with this machine's token, which subrouter token mint --role membership prints at any of the boxes")
	var boxes []*relay.Box
	flags.Func("box", "a box as `https://host:port#FINGERPRINT`; once for each box, in any order", func(address string) error {
		box, err := relay.ParseBox(address, proxy.PinnedTLSConfig)
		if err == nil {
			boxes = append(boxes, box)
		}
		return err
	})
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), `usage: subrouter relay --box https://HOST:PORT#FINGERPRINT [--box ...] --token-file FILE [--listen 127.0.0.1:31415]

Runs on a machine with no accounts of its own. Point Claude Code and Codex at
the address it listens on; it sends each session to the box that holds its
account, and goes on with the others when one is down.`)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 || *tokenFile == "" || len(boxes) == 0 {
		return errors.New("subrouter relay needs --token-file and at least one --box (subrouter relay --help)")
	}
	host, _, err := net.SplitHostPort(*listen)
	if ip := net.ParseIP(host); err != nil || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
		// Whoever reaches the relay spends its token.
		return fmt.Errorf("--listen must be a loopback address, not %q", *listen)
	}
	token, err := readRelayToken(*tokenFile)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var handler interface {
		http.Handler
		KeepWarm(context.Context)
	}
	if handler, err = relay.New(boxes, token, logger); err != nil {
		return err
	}
	if frontCarries {
		front, stopFront := newRelayFront(boxes, token, logger)
		defer stopFront()
		front.Leaving = ctx.Done()
		handler = warmFront{front}
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	if setting, err := os.ReadFile(slowStartSetting); err == nil && strings.TrimSpace(string(setting)) == "1" {
		logger.Info("this machine starts each upload slowly after a pause; faster with: sudo sysctl -w net.ipv4.tcp_slow_start_after_idle=0")
	}
	go handler.KeepWarm(ctx)
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 30 * time.Second}
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(listener) }()
	logger.Info("relay ready", "listen", "http://"+listener.Addr().String(), "boxes", len(boxes))
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
	}
	// The turns that are running end first; a second signal ends them.
	stop()
	last, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	return server.Shutdown(last)
}

func readRelayToken(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("--token-file: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("--token-file %s can be read by others; chmod 600 it", path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("--token-file: %w", err)
	}
	return strings.TrimSpace(string(body)), nil
}

// sharedClientsEnv names the peers, separated by commas, whose client
// machines' tokens are good at this box, and its own at theirs once they name
// it. Unset, a token is good at the box it was minted on, as before.
const sharedClientsEnv = "SUBROUTER_SHARED_CLIENTS"

func serveSharedClients(stateDir, names string) *proxy.SharedClients {
	boxes := splitAndTrim(names)
	if len(boxes) == 0 {
		return nil
	}
	return &proxy.SharedClients{Store: accesstoken.Store{Path: accesstoken.PathIn(stateDir)}, Boxes: boxes}
}

// sharedClients goes by the variable, or by what config.json says of each box while the daemon runs.
func (w *worker) sharedClients() *proxy.SharedClients {
	stateDir := filepath.Dir(*w.sessionPath)
	if w.fromFile {
		return &proxy.SharedClients{Store: accesstoken.Store{Path: accesstoken.PathIn(stateDir)}}
	}
	return serveSharedClients(stateDir, os.Getenv(sharedClientsEnv))
}

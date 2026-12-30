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
	"slices"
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
	tokenFile := flags.String("token-file", "", "the `file` with this machine's token, which subrouter token mint --role membership prints at any of the boxes. A new one in it counts at once")
	var boxes []*relay.Box
	flags.Func("box", "a box as `https://host:port#FINGERPRINT`; once for each box, in any order", func(address string) error {
		box, err := relay.ParseBox(address, proxy.PinnedTLSConfig)
		if err == nil && slices.ContainsFunc(boxes, func(b *relay.Box) bool { return b.Pin == box.Pin }) {
			err = errors.New("this box is named twice")
		}
		boxes = append(boxes, box)
		return err
	})
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), `usage: subrouter relay --box https://HOST:PORT#FINGERPRINT [--box ...] --token-file FILE [--listen 127.0.0.1:31415]

Runs on a machine with no accounts of its own. Point Claude Code and Codex at
the address it listens on; it sends each session to the box that holds its
account. A new session goes on with the others when one is down. A session waits
for its box as long as its prompt cache is there, and then goes on with them too.`)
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
	front, stopFront := newRelayFront(boxes, token, logger)
	defer stopFront()
	front.Leaving = ctx.Done()
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	if setting, err := os.ReadFile(slowStartSetting); err == nil && strings.TrimSpace(string(setting)) == "1" {
		logger.Info("this machine starts each upload slowly after a pause; faster with: sudo sysctl -w net.ipv4.tcp_slow_start_after_idle=0")
	}
	go front.Run()
	go takeNewToken(ctx, *tokenFile, token, boxes, logger)
	server := &http.Server{Handler: front, ReadHeaderTimeout: 30 * time.Second}
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(listener) }()
	logger.Info("relay ready", "listen", "http://"+listener.Addr().String(), "boxes", len(boxes))
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
	}
	// The turns that are running end first. A second Ctrl-C ends them, and a second SIGTERM does not: systemd sends two.
	signal.Ignore(syscall.SIGTERM)
	stop()
	last, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	return server.Shutdown(last)
}

// takeNewToken has the boxes know this machine by what is in the token's file now, so that a new token ends no connection.
func takeNewToken(ctx context.Context, path, token string, boxes []*relay.Box, logger *slog.Logger) {
	for ctx.Err() == nil {
		time.Sleep(time.Second)
		if now, err := readRelayToken(path); err == nil && now != token {
			token = now
			for _, box := range boxes {
				box.Know(token)
			}
			logger.Info("the token's file has a new one, which counts from now on")
		}
	}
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
	token := strings.TrimSpace(string(body))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", fmt.Errorf("--token-file %s holds no token", path)
	}
	return token, nil
}

// sharedClients takes the tokens of the boxes that say shares_clients in config.json.
func (w *worker) sharedClients() *proxy.SharedClients {
	return &proxy.SharedClients{Store: accesstoken.Store{Path: accesstoken.PathIn(filepath.Dir(*w.sessionPath))}}
}

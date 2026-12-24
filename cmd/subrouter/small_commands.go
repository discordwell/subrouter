package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/session"
)

func probe(args []string) error {
	flags := flag.NewFlagSet("probe", flag.ContinueOnError)
	baseURL := flags.String("url", "http://127.0.0.1:31415", "Subrouter base URL")
	timeout := flags.Duration("timeout", 2*time.Second, "health request timeout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *timeout <= 0 {
		return errors.New("probe timeout must be positive")
	}
	target, err := url.Parse(strings.TrimSpace(*baseURL))
	if err != nil {
		return fmt.Errorf("probe URL: %w", err)
	}
	if target.Scheme != "http" && target.Scheme != "https" {
		return fmt.Errorf("probe URL uses unsupported scheme %q", target.Scheme)
	}
	if target.Host == "" {
		return errors.New("probe URL has no host")
	}
	target.Path = "/_subrouter/health"
	target.RawPath = ""
	target.RawQuery = ""
	target.Fragment = ""
	client := &http.Client{Timeout: *timeout}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return fmt.Errorf("probe %s: %w", target.Redacted(), err)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("probe %s: %w", target.Redacted(), err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("probe %s returned status %d", target.Redacted(), response.StatusCode)
	}
	return nil
}

func listAccounts() error {
	codexAccounts, err := accounts.DefaultCodexStore().List()
	if err != nil {
		return err
	}
	if len(codexAccounts) == 0 {
		fmt.Println("No Codex accounts found. Run: subrouter add")
		return nil
	}
	for _, account := range codexAccounts {
		fmt.Printf("%s\t%s\t%s\n", account.ID, account.Provider, account.AuthMode)
	}
	return nil
}

// fingerprintCommand prints the pin a peer must configure to reach this box's
// public listener over the internet.
//
// It exists because the alternative is scraping the startup log. The pin is
// otherwise only emitted by slog at bind time, so bootstrap would have to grep
// journalctl for it -- which silently returns nothing once the unit has been
// running long enough for the line to rotate out, and returns a STALE pin if the
// identity was ever replaced.
//
// Bare hex on stdout, no label and no trailing prose: bootstrap captures this in
// a command substitution and an operator pastes it into `sr server add
// --fingerprint`. Anything else printed here ends up inside the pin.
func fingerprintCommand(args []string) error {
	flags := flag.NewFlagSet("fingerprint", flag.ContinueOnError)
	sessionPath := flags.String("sessions", session.DefaultStorePath(),
		"session assignment store; its directory is the state dir holding the TLS identity")
	if err := flags.Parse(args); err != nil {
		return err
	}
	// Derived exactly as serve derives it, rather than guessed at a second time:
	// serve passes filepath.Dir(*sessionPath) to LoadOrCreateBoxIdentity, so any
	// other derivation here would print a pin for an identity nothing serves --
	// and a wrong pin fails as a TLS handshake error that says nothing about the
	// path being wrong.
	stateDir := filepath.Dir(*sessionPath)
	identity, err := proxy.LoadBoxIdentity(stateDir)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("no TLS identity in %s: this box has no public listener yet. "+
				"Set --public-addr and start the daemon -- it generates the identity as the user "+
				"it runs as, and this command then reads it", stateDir)
		}
		return err
	}
	fmt.Println(identity.Fingerprint)
	return nil
}

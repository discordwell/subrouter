package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const tailscaleBinaryEnv = "SUBROUTER_TAILSCALE_BIN"

// tailscaleStatusTimeout bounds one `tailscale status`, which is started again
// once when it runs out: a person waits for every command that asks. At 2 s
// and one try, a Mac with a load of 65 on 16 cores refused an upload
// (PATCHES §161). A variable so tests can shorten it.
var tailscaleStatusTimeout = 10 * time.Second

type tailscaleNodeStatus struct {
	ID           string   `json:"ID"`
	DNSName      string   `json:"DNSName"`
	TailscaleIPs []string `json:"TailscaleIPs"`
	Online       bool     `json:"Online"`
}

type tailscaleStatusDocument struct {
	Self tailscaleNodeStatus            `json:"Self"`
	Peer map[string]tailscaleNodeStatus `json:"Peer"`
}

type tailscaleStatusLoader func(context.Context) ([]byte, error)

func defaultTailscaleStatusLoader(ctx context.Context) ([]byte, error) {
	binary, err := findTailscaleBinary()
	if err != nil {
		return nil, err
	}
	for try := 1; ; try++ {
		output, err := runTailscaleStatus(ctx, binary)
		if err == nil {
			return output, nil
		}
		if try == 2 || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("run %s status --json: %w", filepath.Base(binary), err)
		}
	}
}

// runTailscaleStatus is one try. Its error is context.DeadlineExceeded when
// the time ran out, and not the "signal: killed" of the command.
func runTailscaleStatus(ctx context.Context, binary string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, tailscaleStatusTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "status", "--json")
	command.Env = append(envWithout(os.Environ(), []string{"TAILSCALE_BE_CLI"}), "TAILSCALE_BE_CLI=true")
	output, err := command.Output()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return output, err
}

func findTailscaleBinary() (string, error) {
	if configured := strings.TrimSpace(os.Getenv(tailscaleBinaryEnv)); configured != "" {
		info, err := os.Stat(configured)
		if err != nil {
			return "", fmt.Errorf("%s=%q: %w", tailscaleBinaryEnv, configured, err)
		}
		if info.IsDir() || info.Mode()&0o111 == 0 {
			return "", fmt.Errorf("%s=%q is not executable", tailscaleBinaryEnv, configured)
		}
		return configured, nil
	}
	if binary, err := exec.LookPath("tailscale"); err == nil {
		return binary, nil
	}
	for _, candidate := range []string{
		"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
		"/Applications/Tailscale.app/Contents/MacOS/tailscale",
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", errors.New("tailscale CLI not found in PATH or the standard macOS app bundle")
}

func redactedServerURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "<invalid URL>"
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.RawFragment = ""
	parts := strings.Split(parsed.Path, "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "t" && parts[i+1] != "" {
			parts[i+1] = "[redacted]"
		}
	}
	parsed.Path = strings.Join(parts, "/")
	parsed.RawPath = ""
	return strings.ReplaceAll(parsed.Redacted(), "%5Bredacted%5D", "[redacted]")
}

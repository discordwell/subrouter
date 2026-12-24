package main

import (
	"log/slog"
	"os"
	"strings"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/proxy"
)

// envTrue reports whether an environment variable is set to a truthy value
// ("1", "true", "yes", "on", case-insensitive).
func envTrue(name string) bool {
	return truthy(os.Getenv(name))
}

// truthy is envTrue's reading of a value, for an installer checking an
// environment it is about to write rather than the one it runs in.
func truthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

const paceSampleInterval = 30 * time.Second

// selfStartScanInterval is how often the daemon looks for an unstarted Codex
// week to start (PATCHES §90): a reading arrives about every two minutes, so
// a pass this often sends within seconds of the one that says unstarted.
const selfStartScanInterval = 10 * time.Second

// codexResetExpiryScanInterval is how often the daemon looks for a Codex
// account whose reset credit list is due a read (PATCHES §91.1). The pass
// reads the last sweep's counts, so a changed count is read within seconds.
const codexResetExpiryScanInterval = 10 * time.Second

// autoResetScanInterval is how often the daemon looks at its newest usage
// readings for the reading moment of an automatic claim (PATCHES §93.1), and for
// a reset about to expire, of which it claims one a pass (§142).
const autoResetScanInterval = 10 * time.Second

// claimFollowUpScanInterval is how often the daemon looks for an account whose
// saved resets a landed claim left unread and the provider now lets it read
// (PATCHES §102.2).
const claimFollowUpScanInterval = 10 * time.Second

// setRules sets what the packages below keep for the whole process. Some of it is settings. The rest were switches that nobody
// turned, and they go with the rules they belong to.
func (w *worker) setRules() error {
	proxy.SetBudgetRouting(true)
	proxy.SetResetLoading(true)
	proxy.SetAutoResetWorth(true)
	proxy.SetSelfStartWeek(w.settings.StartCodexWeeks)
	if !w.settings.StartCodexWeeks {
		slog.Info("the daemon starts no Codex week by itself; an account whose weekly window has not started waits for a session to start it")
	}
	mode := proxy.AutoResetShadow
	switch {
	case w.settings.ClaimsOff:
		mode = proxy.AutoResetOff
		slog.Info("automatic resets are off; nothing decides or logs a claim")
	case w.settings.ClaimResets:
		mode = proxy.AutoResetReal
		slog.Warn("this daemon claims its accounts' saved resets by itself, when an account runs out or a reset is about to expire")
	}
	// Always under 1% left: the owner's ruling of 2026-11-23, at autoResetNearEmptyLeft.
	proxy.SetAutoReset(mode, true)
	agentclaude.NameClaudeCodeVersion(w.settings.ClaudeCodeVersion)
	return nil
}

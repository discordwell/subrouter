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

// codexCreditScanInterval is how often the daemon looks for a Codex
// account whose list of credits is due a read (PATCHES §91.1). The pass
// goes by the usage pages' counts, so a changed one is heard within seconds.
const codexCreditScanInterval = 10 * time.Second

// autoResetScanInterval is how often the daemon looks at its newest usage
// readings for the reading moment of an automatic claim (PATCHES §93.1), and for
// a reset about to expire, of which it claims one a pass (§142).
const autoResetScanInterval = 10 * time.Second

// claimFollowUpScanInterval is how often the daemon looks for an account whose
// saved resets a landed claim left unread and the provider now lets it read
// (PATCHES §102.2).
const claimFollowUpScanInterval = 10 * time.Second

// setRules sets what the packages below keep for the whole process and no change of the file reaches, and says at the start what
// this daemon does by itself.
func (w *worker) setRules() error {
	proxy.SetAutoResetWorth(true)
	if !w.settings.StartCodexWeeks {
		slog.Info("the daemon starts no Codex week by itself; an account whose weekly window has not started waits for a session to start it")
	}
	if w.claims && w.settings.ClaimResets == nil {
		slog.Warn(claimsByFlag("sr"))
	} else if w.claimsResets(w.settings) == proxy.AutoResetReal {
		slog.Warn("this daemon claims its accounts' saved resets by itself, when an account runs out or a reset is about to expire")
	}
	agentclaude.NameClaudeCodeVersion(w.settings.ClaudeCodeVersion)
	return nil
}

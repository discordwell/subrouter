package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/discordwell/subrouter/internal/proxy"
)

// serveFallbacks is what serves a turn that no account of the pool can: a key, Bedrock, Azure, or for Codex another region or account.
type serveFallbacks struct {
	fableAPIKey         string
	fableBedrockEnabled bool
	azureCodexConfig    *proxy.AzureCodexConfig
	codexEgressConfig   *proxy.CodexEgressConfig
	codexOverloadConfig *proxy.CodexOverloadFailoverConfig
}

// readFallbacks reads them. Storage for a hosted team allows none of the paid ones.
func (w *worker) readFallbacks() (err error) {
	w.fableAPIKey = strings.TrimSpace(
		os.Getenv("SUBROUTER_CLAUDE_FABLE_API_KEY"),
	)
	w.fableBedrockEnabled = *w.fableBedrockPrimary ||
		envTrue("SUBROUTER_FABLE_BEDROCK_PRIMARY")
	w.azureCodexConfig, err = azureCodexConfigFromEnvironment()
	if err != nil {
		return err
	}
	if w.cloudConfig.TeamModeReady() &&
		(*w.bedrockEnable || w.fableAPIKey != "" || w.fableBedrockEnabled || w.azureCodexConfig != nil) {
		return errors.New(
			"team credential storage cannot use local Bedrock, personal Fable, or Azure Codex credential fallback; remove those options or run 'sr storage local'",
		)
	}
	if azureCodexDisabled() {
		// Say it once at startup. A route that is off by configuration looks
		// identical to one that was never set up, and the difference matters
		// when the pool runs out of quota and nothing catches the traffic.
		slog.Info("azure codex fallback disabled by SUBROUTER_AZURE_CODEX_DISABLED",
			"reenable", "unset SUBROUTER_AZURE_CODEX_DISABLED and restart")
	}
	w.codexEgressConfig, err = codexEgressConfigFromEnvironment(*w.sessionPath)
	if err != nil {
		return err
	}
	if w.codexEgressConfig != nil {
		slog.Info("codex regional egress enabled", "proxy_count", len(w.codexEgressConfig.Proxies))
	}
	w.codexOverloadConfig, err = codexOverloadFailoverConfigFromEnvironment()
	if err != nil {
		return err
	}
	if w.codexOverloadConfig.Enabled {
		slog.Info("codex overload account failover enabled", "max_accounts", w.codexOverloadConfig.MaxAccounts, "mark_ttl", w.codexOverloadConfig.MarkTTL)
	} else {
		// Shipped on (PATCHES section 27): say so when an operator turned it
		// off, since capacity failures then only wait on their account.
		slog.Info("codex overload account failover disabled by SUBROUTER_CODEX_OVERLOAD_FAILOVER; capacity failures wait on the session's account",
			"reenable", "unset SUBROUTER_CODEX_OVERLOAD_FAILOVER and restart")
	}
	// Upstream's Claude overload ladder (SUBROUTER_CLAUDE_OVERLOAD_REROUTE,
	// SUBROUTER_CLAUDE_OVERLOAD_RETRY_*: #389's Claude half) is not wired here:
	// PATCHES 27 ported only the Codex stay ladder and left the Claude 8-minute
	// ladder and its reroute for the owner to decide.
	if w.azureCodexConfig != nil {
		w.azureCodexConfig.CostLogPath = filepath.Join(filepath.Dir(*w.sessionPath), "azure-codex-cost.jsonl")
		w.azureCodexConfig.PinStorePath = filepath.Join(filepath.Dir(*w.sessionPath), "azure-codex-pins.json")
		slog.Info("azure codex fallback enabled", "endpoints", azureCodexEndpointNames(w.azureCodexConfig))
	}
	return nil
}

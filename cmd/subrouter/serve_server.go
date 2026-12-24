package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/session"
)

// openStore opens the sessions, the hosted broker and the connections to the providers.
func (w *worker) openStore() (err error) {
	if w.cloudConfig.TeamModeReady() {
		w.credentialBroker = broker.NewClient(w.cloudConfig)
	}
	w.outboundTransport = proxy.NewOutboundTransport()

	w.store, err = session.NewStore(*w.sessionPath)
	if err != nil {
		return err
	}
	return nil
}

// buildServer puts together what every lane has read and opened.
func (w *worker) buildServer(activeGenerationCtx context.Context) {
	peerHoldsPath := filepath.Join(filepath.Dir(*w.sessionPath), "peer-holds.json")
	if frontCarries {
		peerHoldsPath = "" // the front writes it (startFront)
	}
	w.server = proxy.Server{
		StreamDrops:              &proxy.StreamDropStats{},
		TokenUsage:               w.tokenUsage,
		ErrorEvents:              w.errorEvents,
		Traffic:                  proxy.NewTrafficStats(time.Now()),
		ReleaseStatePath:         strings.TrimSpace(*w.releaseStatePath),
		Upstream:                 w.upstream,
		CodexUpstream:            w.codexUpstream,
		APIUpstream:              w.apiUpstream,
		ClaudeUpstream:           w.claudeUpstream,
		KimiUpstream:             w.kimiUpstream,
		ZAIUpstream:              w.zaiUpstream,
		OpenRouterUpstream:       w.openRouterUpstream,
		DeepSeekUpstream:         w.deepSeekUpstream,
		TogetherUpstream:         w.togetherUpstream,
		FireworksUpstream:        w.fireworksUpstream,
		OpenCodeZenUpstream:      w.openCodeZenUpstream,
		GrokUpstream:             w.grokUpstream,
		GrokSubscriptionUpstream: w.grokSubscriptionUpstream,
		QwenUpstream:             w.qwenUpstream,
		QwenTokenUpstream:        w.qwenTokenUpstream,
		QwenAnthropicUpstream:    w.qwenAnthropicUpstream,
		ClaudeSocketStatus:       w.claudeSock.statusFunc(),
		ClaudeSocketGuard:        w.claudeSock.socketGuard(),
		Accounts:                 nil,
		AccountRef:               w.accountRef,
		CredentialBroker:         w.credentialBroker,
		Sessions:                 w.store,
		MachinePolicy:            w.machinePolicy,
		AccountReserves:          w.keptShares(),
		SchedulerRef:             w.schedulerRef,
		SessionBurnFile:          w.sessionBurnFile,
		UsageScoreTTL:            usageScoreTTLForServe(*w.fetchUsage, *w.usageScoreTTL),
		ReadyCheck:               w.startupScores.check,
		Transport:                w.outboundTransport,
		Logger:                   slog.Default(),
		Lifecycle:                proxy.NewLifecycle(),
		Hold:                     proxy.NewHoldPolicy(proxy.DefaultHoldDeadline, proxy.DefaultHoldMaxRequests, proxy.DefaultHoldMaxBytes, proxy.DefaultStrandedGiveUp),
		OutageSpill:              proxy.NewOutageSpillPolicy(proxy.DefaultOutageSpillRate, proxy.DefaultOutageSpillBurst),
		PeerDownGrace:            proxy.DefaultPeerDownGrace,
		ClientRetryAfterMax:      proxy.DefaultClientRetryAfterMax,
		AdminToken:               *w.adminToken,
		ShadowHealthKey:          w.shadowHealthKey,
		AccountImportToken:       *w.accountImportToken,
		PublicURL:                *w.publicURL,
		TailnetAuth:              w.tailnetAuthorizer,
		RequireSessionLease:      *w.requireSessionLeases || envTrue("SUBROUTER_REQUIRE_SESSION_LEASES"),
		ForwardSessionHeaders:    envTrue("SUBROUTER_FORWARD_SESSION_HEADERS"),
		// The first box keeps peer-holds.json, every other one peer-holds-<name>.json.
		PeerSet:                   proxy.NewPeerSet(proxy.PeerSetConfig{StateDir: storepath.StateDir(), HoldsPath: peerHoldsPath, Generation: activeGenerationCtx, Logger: slog.Default()}),
		LocalProxyToken:           w.localProxyToken,
		MachineTokens:             w.machineTokens,
		Settings:                  w.settingsReport,
		Boxes:                     w.boxes,
		AllowUnauthenticatedProxy: *w.allowUnauthenticatedProxy,
		PublicRateLimit:           proxy.RateLimitMode(strings.TrimSpace(*w.publicRateLimit)),
		PublicAdmin:               w.settings.PublicAdmin,
		Lends:                     strings.TrimSpace(*w.publicAddr) != "" || bindAddrRequiresAdminToken(*w.addr),
		MaxBodyBytes:              *w.maxBodyBytes,
		Bedrock:                   w.bedrockConfig,
		ClaudeFableAPIKey:         w.fableAPIKey,
		IdentityAccountID:         w.settings.Identity,
		// With the Claude socket configured, Claude Code's policy call has no
		// credential of its own, so its identity must be the named one or a
		// loud 503, never a fallback account.
		IdentityPinRequired:     w.claudeSock != nil,
		AzureCodex:              w.azureCodexConfig,
		CodexEgress:             w.codexEgressConfig,
		CodexCapacityEventsPath: filepath.Join(filepath.Dir(*w.sessionPath), "codex-capacity-events.jsonl"),
		CodexFaultInjection:     envTrue("SUBROUTER_CODEX_FAULT_INJECTION"),
		CodexOverloadFailover:   w.codexOverloadConfig,
		FableBedrockPrimary:     w.fableBedrockEnabled,
		Transcripts:             w.transcriptRecorder,
		// Named access tokens (PATCHES §43), from the same state dir as the
		// session store and the box identity. No file means none.
		AccessTokens:  serveAccessTokens(filepath.Dir(*w.sessionPath), slog.Default()),
		SharedClients: w.sharedClients(),
		// Each account's last automatic claim (PATCHES §93.2), kept for the
		// next worker generation.
		AutoResetStateDir: filepath.Dir(*w.sessionPath),
	}
}

// logListening says what is served, and with how many accounts.
func (w *worker) logListening() {
	if w.upstream != nil {
		slog.Info("subrouter listening", "addr", *w.addr, "upstream", w.upstream.String(), "codex_accounts", len(w.codexAccounts), "claude_accounts", len(w.claudeAccounts), "cloud_team", w.cloudConfig.TeamID, "transcripts", *w.transcriptDir, "transcript_gcs_uri", *w.transcriptGCSURI)
	} else {
		slog.Info("subrouter listening", "addr", *w.addr, "codex_upstream", w.codexUpstream.String(), "api_upstream", w.apiUpstream.String(), "claude_upstream", w.claudeUpstream.String(), "codex_accounts", len(w.codexAccounts), "claude_accounts", len(w.claudeAccounts), "cloud_team", w.cloudConfig.TeamID, "transcripts", *w.transcriptDir, "transcript_gcs_uri", *w.transcriptGCSURI)
	}
}

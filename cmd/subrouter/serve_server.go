package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/proxy"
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
	// The peer holds' file; the static single peer keeps it when there is one.
	peerHoldsPath := filepath.Join(filepath.Dir(*w.sessionPath), "peer-holds.json")
	if frontCarries {
		peerHoldsPath = "" // the front writes it (startFront)
	}
	singlePeer := remotePoolFromEnv(filepath.Dir(*w.sessionPath)).PersistHolds(activeGenerationCtx, nil, peerHoldsPath)
	w.server = proxy.Server{
		StreamDrops:               &proxy.StreamDropStats{},
		TokenUsage:                w.tokenUsage,
		ErrorEvents:               w.errorEvents,
		Traffic:                   proxy.NewTrafficStats(time.Now()),
		ReleaseStatePath:          strings.TrimSpace(*w.releaseStatePath),
		Upstream:                  w.upstream,
		CodexUpstream:             w.codexUpstream,
		APIUpstream:               w.apiUpstream,
		ClaudeUpstream:            w.claudeUpstream,
		KimiUpstream:              w.kimiUpstream,
		ZAIUpstream:               w.zaiUpstream,
		OpenRouterUpstream:        w.openRouterUpstream,
		DeepSeekUpstream:          w.deepSeekUpstream,
		TogetherUpstream:          w.togetherUpstream,
		FireworksUpstream:         w.fireworksUpstream,
		OpenCodeZenUpstream:       w.openCodeZenUpstream,
		GrokUpstream:              w.grokUpstream,
		GrokSubscriptionUpstream:  w.grokSubscriptionUpstream,
		QwenUpstream:              w.qwenUpstream,
		QwenTokenUpstream:         w.qwenTokenUpstream,
		QwenAnthropicUpstream:     w.qwenAnthropicUpstream,
		LegacyStoreAttestation:    strings.TrimSpace(*w.localDataSocket) == "" && !envTrue("SUBROUTER_PRIVATE_DATA_ROUTER"),
		ClaudeSocketStatus:        w.claudeSock.statusFunc(),
		ClaudeSocketGuard:         w.claudeSock.socketGuard(),
		Accounts:                  nil,
		AccountRef:                w.accountRef,
		CredentialBroker:          w.credentialBroker,
		Sessions:                  w.store,
		MachinePolicy:             w.machinePolicy,
		AccountReserves:           w.reservedAccounts,
		SchedulerRef:              w.schedulerRef,
		SessionBurnFile:           w.sessionBurnFile,
		UsageScoreTTL:             usageScoreTTLForServe(*w.fetchUsage, *w.usageScoreTTL),
		ReadyCheck:                w.startupScores.check,
		Transport:                 w.outboundTransport,
		Logger:                    slog.Default(),
		Lifecycle:                 proxy.NewLifecycle(),
		Hold:                      w.holdSettings.policy(slog.Default()),
		OutageSpill:               w.outage.apply(slog.Default()),
		PeerDownGrace:             w.outage.peerDownGrace,
		ClientRetryAfterMax:       resolveClientRetryAfterMax(os.Getenv, slog.Default()),
		AdminToken:                *w.adminToken,
		AllowUnauthenticatedAdmin: *w.allowUnauthenticatedAdmin,
		ShadowHealthKey:           w.shadowHealthKey,
		AccountImportToken:        *w.accountImportToken,
		PublicURL:                 *w.publicURL,
		TailnetAuth:               w.tailnetAuthorizer,
		RequireSessionLease:       *w.requireSessionLeases || envTrue("SUBROUTER_REQUIRE_SESSION_LEASES"),
		ForwardSessionHeaders:     envTrue("SUBROUTER_FORWARD_SESSION_HEADERS"),
		// SUBROUTER_REMOTE_POOL_FINGERPRINT pins the peer's self-signed
		// certificate. Required for an https:// peer -- without it the dialers
		// fall back to CA validation, which refuses a self-signed box. Ignored
		// for a plain-http tailnet peer, which is what exists today.
		// Gated: without the key the peer pool cannot be armed by environment
		// alone. This is the daemon half of the gate -- hiding the CLI would be
		// theatre if an env var still forwarded traffic to another machine.
		RemotePool: singlePeer,
		// SUBROUTER_REMOTE_POOLS_FILE lists several peers (PATCHES §31, D0), and
		// unset, peers.json in the state dir (§121); while the file exists the
		// single-peer variables above are ignored. serve re-reads it while it
		// serves (§125). The first peer keeps peer-holds.json, every other one
		// peer-holds-<name>.json.
		PeerSet:                        remotePeerSet(os.Stderr, filepath.Dir(*w.sessionPath), activeGenerationCtx, peerHoldsPath, singlePeer),
		LocalProxyToken:                w.localProxyToken,
		PublicRateLimit:                proxy.RateLimitMode(strings.TrimSpace(*w.publicRateLimit)),
		PublicAdmin:                    w.publicAdmin,
		Lends:                          strings.TrimSpace(*w.publicAddr) != "" || bindAddrRequiresAdminToken(*w.addr),
		AllowLoopbackProxyWithoutToken: envTrue("SUBROUTER_ALLOW_LOOPBACK_PROXY"),
		// SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET lets quota failover spend a
		// complimentary rate-limit-reset credit when the whole Codex pool is
		// cooked, instead of interrupting the turn. Opt-in because the credits
		// are finite: see internal/proxy/codex_quota_reset_failover.go.
		AutoRedeemRateLimitReset: envTrue("SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET"),
		MaxBodyBytes:             *w.maxBodyBytes,
		Bedrock:                  w.bedrockConfig,
		ClaudeFableAPIKey:        w.fableAPIKey,
		IdentityAccountID:        w.identityPin,
		// With the Claude socket configured, Claude Code's policy call has no
		// credential of its own, so its identity must be the named one or a
		// loud 503, never a fallback account.
		IdentityPinRequired: w.claudeSock != nil,
		IdentityOnly:        w.identityOnly,
		// SUBROUTER_FABLE_CACHE_1H_OFF=1 disables the ephemeral->1h
		// cache_control TTL upgrade on the Bedrock path.
		ClaudeFableCacheTTLUpgradeOff: envTrue("SUBROUTER_FABLE_CACHE_1H_OFF"),
		AzureCodex:                    w.azureCodexConfig,
		CodexEgress:                   w.codexEgressConfig,
		CodexCapacityEventsPath:       filepath.Join(filepath.Dir(*w.sessionPath), "codex-capacity-events.jsonl"),
		CodexFaultInjection:           envTrue("SUBROUTER_CODEX_FAULT_INJECTION"),
		CodexOverloadFailover:         w.codexOverloadConfig,
		FableBedrockPrimary:           w.fableBedrockEnabled,
		Transcripts:                   w.transcriptRecorder,
		// Named access tokens (PATCHES §43), from the same state dir as the
		// session store and the box identity. No file means none.
		AccessTokens:  serveAccessTokens(filepath.Dir(*w.sessionPath), slog.Default()),
		SharedClients: serveSharedClients(filepath.Dir(*w.sessionPath), os.Getenv(sharedClientsEnv)),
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

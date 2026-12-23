package main

import (
	"flag"
	"os"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/session"
)

// serveFlags is the command line of serve. A flag that the environment or a secret file can fill holds that value once its
// lane has read it.
type serveFlags struct {
	addr, publicAddr, localDataSocket, claudeSocketFlag            *string
	publicAdminFlag                                                *bool
	publicAdminFlagSet                                             bool
	shutdownTimeout                                                *time.Duration
	adminToken, accountImportToken, publicRateLimit, sharingPolicy *string
	allowUnauthenticatedProxy, requireSessionLeases                *bool
	tailscaleAuth                                                  *bool
	tailscaleAuthUsers, tailscaleAuthTags, tailscaleCLI            *string
	cloudConfigPath, cloudBaseURL, cloudCredentialSource           *string
	sessionPath, releaseStatePath                                  *string
	maxBodyBytes                                                   *int64
	retiredFlags                                                   []string

	// Readings, scores and claims.
	fetchUsage       *bool
	srSwitchInterval time.Duration
	usageScoreTTL    *time.Duration

	// Where each provider is.
	upstreamRaw, codexUpstreamRaw, apiUpstreamRaw, claudeUpstreamRaw, kimiUpstreamRaw, zaiUpstreamRaw *string
	openRouterUpstreamRaw, deepSeekUpstreamRaw, togetherUpstreamRaw, fireworksUpstreamRaw             *string
	openCodeZenUpstreamRaw, grokUpstreamRaw, grokSubscriptionUpstreamRaw                              *string
	qwenAnthropicUpstreamRaw, qwenTokenUpstreamRaw, qwenUpstreamRaw                                   *string
	openAICompatibleRaw                                                                               stringList

	// Transcripts.
	transcriptDir, transcriptGCSURI, transcriptMaxLocalBytesRaw, transcriptAzureRate *string
	transcriptStoreURL, transcriptHost, transcriptAzureURL                           *string
	transcriptGCSSyncInterval, transcriptGCSSyncTimeout, transcriptLocalRetention    *time.Duration
	transcriptSegmentAge, transcriptSegmentIdle, transcriptIndexFlush                *time.Duration

	// Hosted tenants.
	multiTenant                                  *bool
	publicURL, stackAPIURL, stackProjectID       *string
	stackPublishableClientKey                    *string
	stackTenantKeySecret, stackTenantDeleteToken *string
	stackLegacyKeyGrace                          *time.Duration

	// Bedrock.
	bedrockEnable, bedrockAutoBump, fableBedrockPrimary *bool
	bedrockRegion, bedrockGatewayToken, bedrockProfiles *string
}

// readFlags reads the command line, and which of the flags were given.
func (w *worker) readFlags(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	w.addr = flags.String("addr", "127.0.0.1:31415", "listen address")
	// The public listener is a SAFETY BOUNDARY, not a feature flag: empty means
	// the daemon is exactly what it is today, and nothing about the tailnet
	// deployment changes until an operator names an address here.
	//
	// It serves PublicHandler() -- provider traffic and liveness only. The admin
	// surface is not mounted on it at all, so no gate has to hold for the
	// internet to be unable to reach accounts, drain, the pool writes, tenant
	// CRUD or lease minting. --public-admin (below) is the one exception, and
	// the owner's explicit opt-in: admin routes behind named admin tokens only.
	w.publicAddr = flags.String("public-addr", "",
		"additional TLS listen address serving ONLY provider traffic and liveness "+
			"(no admin surface unless --public-admin). Empty disables it. Peers verify by pinned certificate "+
			"fingerprint, printed at startup and by `subrouter fingerprint`")
	// Defaults to ENFORCE, unlike --sharing-policy below.
	//
	// The two look alike and want opposite defaults. Machine sharing observes
	// first because refusing wrongly costs a routed turn on a policy still being
	// tuned. This limiter only ever runs on the public listener -- which is
	// reachable from the internet by definition -- and observing there means an
	// unauthenticated flood buys full TLS handshakes for free. The limits are
	// generous enough that enforcing is close to free: 20/s sustained against a
	// heavy fan-out's measured ~0.8/s, keyed on the presented TOKEN so one busy
	// peer cannot exhaust another's bucket.
	//
	// Deployments without --public-addr are unaffected; there is no listener for
	// it to run on.
	// Admin over the public listener (PATCHES §43.1): off by default, and even
	// on it admits named admin-role access tokens and nothing else. Set
	// SUBROUTER_PUBLIC_ADMIN=1 in the env file rather than this flag on a box:
	// a rolled-back binary that predates it exits on the unknown flag.
	// Given explicitly, the flag wins over the variable either way.
	w.publicAdminFlag = flags.Bool("public-admin", false,
		"also mount the admin routes on the --public-addr listener, opened ONLY by named admin-role access tokens "+
			"(never the static admin or import token, loopback or a tailnet identity); env "+publicAdminEnv+"=1. "+
			"Given explicitly, this flag wins over the variable")
	w.publicRateLimit = flags.String("public-rate-limit", "enforce",
		"rate limiting on the --public-addr listener: off | observe | enforce. "+
			"observe logs what it would have refused and refuses nothing")
	w.sharingPolicy = flags.String("sharing-policy", "observe",
		"machine-sharing policy: off | observe | enforce. observe records and logs decisions without refusing anything; "+
			"enforce refuses a route when an account has reached its machine cap or is held by another machine")
	w.localDataSocket = flags.String("local-data-socket", "", "private mode-0600 Unix socket for local credential-bearing requests")
	// PATCHES section 29. Put SUBROUTER_CLAUDE_SOCKET in a LaunchAgent plist,
	// never this flag: a rolled-back older binary exits on an unknown flag and
	// launchd respawns it forever (claude_socket.go).
	w.claudeSocketFlag = flags.String("unix-socket", "", "opt-in private mode-0600 Unix socket serving Claude Code in first-party mode (env "+claudeSocketEnv+"; the flag wins)")
	w.upstreamRaw = flags.String("upstream", "", "force one upstream base URL for all accounts")
	w.codexUpstreamRaw = flags.String("codex-upstream", "https://chatgpt.com/backend-api/codex", "Codex subscription upstream base URL")
	w.apiUpstreamRaw = flags.String("api-upstream", "https://api.openai.com", "OpenAI API-key upstream base URL")
	w.claudeUpstreamRaw = flags.String("claude-upstream", "https://api.anthropic.com", "Claude subscription upstream base URL")
	w.kimiUpstreamRaw = flags.String("kimi-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderKimi), "Kimi For Coding upstream base URL")
	w.zaiUpstreamRaw = flags.String("zai-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderZAI), "Z.AI coding upstream base URL")
	w.openRouterUpstreamRaw = flags.String("openrouter-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderOpenRouter), "OpenRouter upstream base URL")
	w.deepSeekUpstreamRaw = flags.String("deepseek-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderDeepSeek), "DeepSeek upstream base URL")
	w.togetherUpstreamRaw = flags.String("together-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderTogether), "Together AI upstream base URL")
	w.fireworksUpstreamRaw = flags.String("fireworks-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderFireworks), "Fireworks AI upstream base URL")
	w.openCodeZenUpstreamRaw = flags.String("opencode-zen-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderOpenCodeZen), "OpenCode Zen upstream base URL")
	w.grokUpstreamRaw = flags.String("grok-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderGrok), "xAI Grok upstream base URL")
	w.grokSubscriptionUpstreamRaw = flags.String("grok-subscription-upstream", "https://cli-chat-proxy.grok.com/v1", "Grok subscription (OAuth) upstream base URL")
	flags.Var(&w.openAICompatibleRaw, "openai-compatible", "declare an OpenAI-compatible provider as name=BASE_URL (repeatable); aliases may follow the name as name|alias=BASE_URL")
	w.qwenAnthropicUpstreamRaw = flags.String("qwen-anthropic-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderQwenAnthropic), "Alibaba Model Studio Token Plan Anthropic-protocol upstream base URL (Beijing: https://token-plan.cn-beijing.maas.aliyuncs.com/apps/anthropic)")
	w.qwenTokenUpstreamRaw = flags.String("qwen-token-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderQwenToken), "Alibaba Model Studio Token Plan upstream base URL (Beijing: https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1)")
	w.qwenUpstreamRaw = flags.String("qwen-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderQwen), "Alibaba Model Studio Coding Plan upstream base URL (Beijing: https://coding.dashscope.aliyuncs.com/v1)")
	w.sessionPath = flags.String("sessions", session.DefaultStorePath(), "session assignment store")
	w.releaseStatePath = flags.String("release-state", os.Getenv("SUBROUTER_RELEASE_STATE"), "release-state.json written by the macOS deploy scripts; when set, /_subrouter/health reports it as \"release\" (env SUBROUTER_RELEASE_STATE)")
	w.transcriptDir = flags.String("transcripts", "", "directory for raw Subrouter transcript JSONL files")
	w.transcriptGCSURI = flags.String("transcript-gcs-uri", "", "optional gs:// bucket/prefix for background transcript sync")
	w.transcriptGCSSyncInterval = flags.Duration("transcript-gcs-sync-interval", 5*time.Minute, "interval for background transcript GCS sync; 0 disables")
	w.transcriptGCSSyncTimeout = flags.Duration("transcript-gcs-sync-timeout", 30*time.Minute, "timeout for each transcript GCS sync command")
	w.transcriptLocalRetention = flags.Duration("transcript-local-retention", 0, "delete local transcript files older than this after successful GCS sync; 0 disables")
	w.transcriptMaxLocalBytesRaw = flags.String("transcript-max-local-bytes", "0", "max bytes to keep in the local transcript spool after successful GCS sync; supports KiB/MiB/GiB suffixes; 0 disables")
	w.transcriptAzureRate = flags.String("transcript-azure-max-bytes-per-second", "2MiB", "cap on Azure transcript upload throughput; supports KiB/MiB/GiB suffixes; 0 disables the cap")
	w.transcriptStoreURL = flags.String("transcript-azure-container-url", "", "stream transcripts straight to this Azure blob container (https://<account>.blob.core.windows.net/<container>), with no local files; credential from SUBROUTER_TRANSCRIPT_AZURE_SAS_FILE (create+write SAS) or SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE; defaults to SUBROUTER_TRANSCRIPT_AZURE_CONTAINER_URL")
	w.transcriptHost = flags.String("transcript-host", "", "host name recorded in transcript blob names and index rows; default the machine host name")
	w.transcriptSegmentAge = flags.Duration("transcript-segment-max-age", time.Hour, "commit a session's transcript segment at this age")
	w.transcriptSegmentIdle = flags.Duration("transcript-segment-idle", 15*time.Minute, "commit a session's transcript segment after this long without events")
	w.transcriptIndexFlush = flags.Duration("transcript-index-flush", 10*time.Minute, "write transcript index rows this often")
	w.transcriptAzureURL = flags.String("transcript-azure-url", "", "optional Azure blob container URL (https://<account>.blob.core.windows.net/<container>[/<prefix>]) for background transcript sync; defaults to SUBROUTER_TRANSCRIPT_AZURE_URL")
	w.srSwitchInterval = defaultSRSwitchInterval
	flags.DurationVar(&w.srSwitchInterval, "sr-switch-interval", defaultSRSwitchInterval, "interval for refreshing OAuth usage scores used by routing and rotating the active Claude profile; non-positive disables scheduled refresh")
	w.usageScoreTTL = flags.Duration("usage-score-ttl", 30*time.Second, "maximum age for usage scores before account selection refreshes them; 0 disables")
	w.shutdownTimeout = flags.Duration("shutdown-timeout", 10*time.Minute, "maximum time to drain in-flight proxy requests after SIGTERM/SIGINT")
	w.adminToken = flags.String("admin-token", "", "admin token required for non-loopback _subrouter endpoints; defaults to SUBROUTER_ADMIN_TOKEN")
	w.allowUnauthenticatedProxy = flags.Bool("allow-unauthenticated-proxy", false, "serve the PROXY to REMOTE callers without any proxy token; they spend the pool's subscription credentials with no credential of their own")
	w.accountImportToken = flags.String("account-import-token", "", "token limited to protected account import; defaults to SUBROUTER_ACCOUNT_IMPORT_TOKEN")
	w.tailscaleAuth = flags.Bool("tailscale-auth", false, "authenticate non-loopback callers with their tailnet identity instead of a token; defaults to SUBROUTER_TAILSCALE_AUTH")
	w.tailscaleAuthUsers = flags.String("tailscale-auth-users", "", "comma-separated tailnet logins allowed by --tailscale-auth; --tailscale-auth refuses to start unless this or --tailscale-auth-tags names someone")
	w.tailscaleAuthTags = flags.String("tailscale-auth-tags", "", "comma-separated tailnet tags allowed by --tailscale-auth; --tailscale-auth refuses to start unless this or --tailscale-auth-users names someone")
	w.tailscaleCLI = flags.String("tailscale-cli", "", "path to the tailscale CLI used for peer identity")
	w.requireSessionLeases = flags.Bool("require-session-leases", false, "reject proxy requests without a valid session lease; defaults to SUBROUTER_REQUIRE_SESSION_LEASES")
	w.maxBodyBytes = flags.Int64("max-body-bytes", 1<<20, "max JSON request body bytes to inspect for session IDs")
	w.fetchUsage = flags.Bool("fetch-usage", true, "fetch Codex usage on startup for account selection")
	w.multiTenant = flags.Bool("multi-tenant", false, "reject unknown srt_ tenant keys even before the first tenant exists; tenant routing itself activates automatically once tenants exist")
	w.publicURL = flags.String("public-url", "", "public Subrouter origin used in hosted tenant responses; defaults to SUBROUTER_PUBLIC_URL")
	w.stackAPIURL = flags.String("stack-api-url", "", "Stack Auth API base URL; defaults to SUBROUTER_STACK_API_URL")
	w.stackProjectID = flags.String("stack-project-id", "", "Stack Auth project ID enabling hosted login; defaults to SUBROUTER_STACK_PROJECT_ID")
	w.stackPublishableClientKey = flags.String("stack-publishable-client-key", "", "Stack Auth publishable client key; defaults to SUBROUTER_STACK_PUBLISHABLE_CLIENT_KEY")
	w.stackTenantKeySecret = flags.String("stack-tenant-key-secret", "", "local-development override for stable Stack-team tenant keys; deployments use SUBROUTER_STACK_TENANT_KEY_SECRET")
	w.stackTenantDeleteToken = flags.String("stack-tenant-delete-token", "", "trusted cmux.com token required for hosted tenant exchange and deletion; deployments use SUBROUTER_STACK_TENANT_DELETE_TOKEN")
	w.stackLegacyKeyGrace = flags.Duration("stack-legacy-key-grace", 30*24*time.Hour, "one-time grace for pre-broker Stack tenant keys; capped at 90 days")
	w.bedrockEnable = flags.Bool("bedrock", false, "enable the /bedrock/* AWS SigV4 signing gateway for Claude Code Bedrock mode")
	w.bedrockRegion = flags.String("bedrock-region", "us-east-1", "comma-separated AWS regions for the Bedrock signing gateway")
	w.bedrockGatewayToken = flags.String("bedrock-gateway-token", "", "optional bearer token clients must present to the Bedrock gateway; defaults to SUBROUTER_BEDROCK_GATEWAY_TOKEN")
	w.bedrockProfiles = flags.String("bedrock-profiles", "", "comma-separated AWS profiles for the Bedrock gateway; defaults to SUBROUTER_BEDROCK_PROFILES or discovered awN profiles")
	w.bedrockAutoBump = flags.Bool("bedrock-autobump", false, "request a Service Quotas increase (2x, deduped) when Bedrock throttles Fable/Opus")
	w.fableBedrockPrimary = flags.Bool("fable-bedrock-primary", false, "route Claude Fable to Bedrock first (before the subscription pool); defaults to SUBROUTER_FABLE_BEDROCK_PRIMARY")
	w.cloudConfigPath = flags.String("cloud-config", "", "cmux.com team credential config; defaults to ~/.config/subrouter/cloud.json")
	w.cloudBaseURL = flags.String("cloud-base-url", "", "override the cmux.com API origin loaded from the cloud config")
	w.cloudCredentialSource = flags.String("cloud-credential-source", "", "override the credential source loaded from the cloud config: team, local, or legacy")
	acceptRetiredFlags(flags, &w.retiredFlags)
	if err := flags.Parse(args); err != nil {
		return err
	}
	w.publicAdminFlagSet = false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "public-admin" {
			w.publicAdminFlagSet = true
		}
	})
	return nil
}

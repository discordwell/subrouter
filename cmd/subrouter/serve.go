package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentgrok "github.com/discordwell/subrouter/internal/agents/grok"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/stackauth"
	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/internal/tailnet"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

func serve(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := flags.String("addr", "127.0.0.1:31415", "listen address")
	// The public listener is a SAFETY BOUNDARY, not a feature flag: empty means
	// the daemon is exactly what it is today, and nothing about the tailnet
	// deployment changes until an operator names an address here.
	//
	// It serves PublicHandler() -- provider traffic and liveness only. The admin
	// surface is not mounted on it at all, so no gate has to hold for the
	// internet to be unable to reach accounts, drain, the pool writes, tenant
	// CRUD or lease minting. --public-admin (below) is the one exception, and
	// the owner's explicit opt-in: admin routes behind named admin tokens only.
	publicAddr := flags.String("public-addr", "",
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
	publicAdminFlag := flags.Bool("public-admin", false,
		"also mount the admin routes on the --public-addr listener, opened ONLY by named admin-role access tokens "+
			"(never the static admin or import token, loopback or a tailnet identity); env "+publicAdminEnv+"=1. "+
			"Given explicitly, this flag wins over the variable")
	publicRateLimit := flags.String("public-rate-limit", "enforce",
		"rate limiting on the --public-addr listener: off | observe | enforce. "+
			"observe logs what it would have refused and refuses nothing")
	sharingPolicy := flags.String("sharing-policy", "observe",
		"machine-sharing policy: off | observe | enforce. observe records and logs decisions without refusing anything; "+
			"enforce refuses a route when an account has reached its machine cap or is held by another machine")
	localDataSocket := flags.String("local-data-socket", "", "private mode-0600 Unix socket for local credential-bearing requests")
	// PATCHES section 29. Put SUBROUTER_CLAUDE_SOCKET in a LaunchAgent plist,
	// never this flag: a rolled-back older binary exits on an unknown flag and
	// launchd respawns it forever (claude_socket.go).
	claudeSocketFlag := flags.String("unix-socket", "", "opt-in private mode-0600 Unix socket serving Claude Code in first-party mode (env "+claudeSocketEnv+"; the flag wins)")
	upstreamRaw := flags.String("upstream", "", "force one upstream base URL for all accounts")
	codexUpstreamRaw := flags.String("codex-upstream", "https://chatgpt.com/backend-api/codex", "Codex subscription upstream base URL")
	apiUpstreamRaw := flags.String("api-upstream", "https://api.openai.com", "OpenAI API-key upstream base URL")
	claudeUpstreamRaw := flags.String("claude-upstream", "https://api.anthropic.com", "Claude subscription upstream base URL")
	kimiUpstreamRaw := flags.String("kimi-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderKimi), "Kimi For Coding upstream base URL")
	zaiUpstreamRaw := flags.String("zai-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderZAI), "Z.AI coding upstream base URL")
	openRouterUpstreamRaw := flags.String("openrouter-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderOpenRouter), "OpenRouter upstream base URL")
	deepSeekUpstreamRaw := flags.String("deepseek-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderDeepSeek), "DeepSeek upstream base URL")
	togetherUpstreamRaw := flags.String("together-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderTogether), "Together AI upstream base URL")
	fireworksUpstreamRaw := flags.String("fireworks-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderFireworks), "Fireworks AI upstream base URL")
	openCodeZenUpstreamRaw := flags.String("opencode-zen-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderOpenCodeZen), "OpenCode Zen upstream base URL")
	grokUpstreamRaw := flags.String("grok-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderGrok), "xAI Grok upstream base URL")
	grokSubscriptionUpstreamRaw := flags.String("grok-subscription-upstream", "https://cli-chat-proxy.grok.com/v1", "Grok subscription (OAuth) upstream base URL")
	var openAICompatibleRaw stringList
	flags.Var(&openAICompatibleRaw, "openai-compatible", "declare an OpenAI-compatible provider as name=BASE_URL (repeatable); aliases may follow the name as name|alias=BASE_URL")
	qwenAnthropicUpstreamRaw := flags.String("qwen-anthropic-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderQwenAnthropic), "Alibaba Model Studio Token Plan Anthropic-protocol upstream base URL (Beijing: https://token-plan.cn-beijing.maas.aliyuncs.com/apps/anthropic)")
	qwenTokenUpstreamRaw := flags.String("qwen-token-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderQwenToken), "Alibaba Model Studio Token Plan upstream base URL (Beijing: https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1)")
	qwenUpstreamRaw := flags.String("qwen-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderQwen), "Alibaba Model Studio Coding Plan upstream base URL (Beijing: https://coding.dashscope.aliyuncs.com/v1)")
	sessionPath := flags.String("sessions", session.DefaultStorePath(), "session assignment store")
	releaseStatePath := flags.String("release-state", os.Getenv("SUBROUTER_RELEASE_STATE"), "release-state.json written by the macOS deploy scripts; when set, /_subrouter/health reports it as \"release\" (env SUBROUTER_RELEASE_STATE)")
	transcriptDir := flags.String("transcripts", "", "directory for raw Subrouter transcript JSONL files")
	transcriptGCSURI := flags.String("transcript-gcs-uri", "", "optional gs:// bucket/prefix for background transcript sync")
	transcriptGCSSyncInterval := flags.Duration("transcript-gcs-sync-interval", 5*time.Minute, "interval for background transcript GCS sync; 0 disables")
	transcriptGCSSyncTimeout := flags.Duration("transcript-gcs-sync-timeout", 30*time.Minute, "timeout for each transcript GCS sync command")
	transcriptLocalRetention := flags.Duration("transcript-local-retention", 0, "delete local transcript files older than this after successful GCS sync; 0 disables")
	transcriptMaxLocalBytesRaw := flags.String("transcript-max-local-bytes", "0", "max bytes to keep in the local transcript spool after successful GCS sync; supports KiB/MiB/GiB suffixes; 0 disables")
	transcriptAzureRate := flags.String("transcript-azure-max-bytes-per-second", "2MiB", "cap on Azure transcript upload throughput; supports KiB/MiB/GiB suffixes; 0 disables the cap")
	transcriptStoreURL := flags.String("transcript-azure-container-url", "", "stream transcripts straight to this Azure blob container (https://<account>.blob.core.windows.net/<container>), with no local files; credential from SUBROUTER_TRANSCRIPT_AZURE_SAS_FILE (create+write SAS) or SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE; defaults to SUBROUTER_TRANSCRIPT_AZURE_CONTAINER_URL")
	transcriptHost := flags.String("transcript-host", "", "host name recorded in transcript blob names and index rows; default the machine host name")
	transcriptSegmentAge := flags.Duration("transcript-segment-max-age", time.Hour, "commit a session's transcript segment at this age")
	transcriptSegmentIdle := flags.Duration("transcript-segment-idle", 15*time.Minute, "commit a session's transcript segment after this long without events")
	transcriptIndexFlush := flags.Duration("transcript-index-flush", 10*time.Minute, "write transcript index rows this often")
	transcriptAzureURL := flags.String("transcript-azure-url", "", "optional Azure blob container URL (https://<account>.blob.core.windows.net/<container>[/<prefix>]) for background transcript sync; defaults to SUBROUTER_TRANSCRIPT_AZURE_URL")
	srSwitchInterval := defaultSRSwitchInterval
	flags.DurationVar(&srSwitchInterval, "sr-switch-interval", defaultSRSwitchInterval, "interval for refreshing OAuth usage scores used by routing and rotating the active Claude profile; non-positive disables scheduled refresh")
	flags.DurationVar(&srSwitchInterval, "cx-switch-interval", defaultSRSwitchInterval, "compatibility alias for --sr-switch-interval")
	resetCreditInterval := flags.Duration("reset-credit-interval", time.Hour, "how often to check cooked accounts for a rate-limit reset credit worth spending now (early in the weekly window, or expiring before the next chance); non-positive disables")
	resetCreditAutospendRaw := flags.String("reset-credit-autospend", string(proxy.ResetCreditAutospendWarn), "what the reset-credit sweep does with a credit worth spending now (early cook, expiring before the next chance, or a blocked Codex pool with demand): off (evaluate nothing), warn (log it and show reset_advice in /_subrouter/usage-status, spend nothing), or spend (redeem it; with SUBROUTER_AUTO_RESET=1 it only advises, as warn does, and automatic resets decide). The redeem lock is per process: two hosts in spend mode that share accounts could both redeem for the same reset")
	usageScoreTTL := flags.Duration("usage-score-ttl", 30*time.Second, "maximum age for usage scores before account selection refreshes them; 0 disables")
	shutdownTimeout := flags.Duration("shutdown-timeout", 10*time.Minute, "maximum time to drain in-flight proxy requests after SIGTERM/SIGINT")
	// PATCHES §58. A LaunchAgent or unit sets the variables, never these flags:
	// an older binary rolled back under the same plist exits on an unknown flag.
	holdDeadline := flags.Duration("hold-deadline", proxy.DefaultHoldDeadline,
		"how long a proxied request is held and retried through a transient upstream failure (DNS, a refused dial, a token refresh with no answer, an upstream 500/502/503/504) before the failure is answered; 0 turns holding off (env "+holdDeadlineEnv+"; the flag wins)")
	holdMaxRequests := flags.Int("hold-max-requests", proxy.DefaultHoldMaxRequests,
		"most requests held at once; past it a failure is answered at once (env "+holdMaxRequestsEnv+"; the flag wins)")
	holdMaxBytes := flags.String("hold-max-bytes", "512MiB",
		"most request-body bytes held at once, and never more than a sixth of GOMEMLIMIT when that is set; supports KiB/MiB/GiB suffixes (env "+holdMaxBytesEnv+"; the flag wins)")
	adminToken := flags.String("admin-token", "", "admin token required for non-loopback _subrouter endpoints; defaults to SUBROUTER_ADMIN_TOKEN")
	allowUnauthenticatedAdmin := flags.Bool("allow-unauthenticated-admin", false, "legacy opt-in for tokenless REMOTE admin, still accepted so existing unit files start. serve no longer refuses a tokenless non-loopback bind without it, and upstream's tokenless admin fallback (owner decision 8) does not depend on it: with no admin or account-import token, remote callers of the private listener are admin")
	allowUnauthenticatedProxy := flags.Bool("allow-unauthenticated-proxy", false, "serve the PROXY to REMOTE callers without any proxy token; they spend the pool's subscription credentials with no credential of their own")
	accountImportToken := flags.String("account-import-token", "", "token limited to protected account import; defaults to SUBROUTER_ACCOUNT_IMPORT_TOKEN")
	tailscaleAuth := flags.Bool("tailscale-auth", false, "authenticate non-loopback callers with their tailnet identity instead of a token; defaults to SUBROUTER_TAILSCALE_AUTH")
	tailscaleAuthUsers := flags.String("tailscale-auth-users", "", "comma-separated tailnet logins allowed by --tailscale-auth; --tailscale-auth refuses to start unless this or --tailscale-auth-tags names someone")
	tailscaleAuthTags := flags.String("tailscale-auth-tags", "", "comma-separated tailnet tags allowed by --tailscale-auth; --tailscale-auth refuses to start unless this or --tailscale-auth-users names someone")
	tailscaleCLI := flags.String("tailscale-cli", "", "path to the tailscale CLI used for peer identity")
	requireSessionLeases := flags.Bool("require-session-leases", false, "reject proxy requests without a valid session lease; defaults to SUBROUTER_REQUIRE_SESSION_LEASES")
	maxBodyBytes := flags.Int64("max-body-bytes", 1<<20, "max JSON request body bytes to inspect for session IDs")
	fetchUsage := flags.Bool("fetch-usage", true, "fetch Codex usage on startup for account selection")
	multiTenant := flags.Bool("multi-tenant", false, "reject unknown srt_ tenant keys even before the first tenant exists; tenant routing itself activates automatically once tenants exist")
	publicURL := flags.String("public-url", "", "public Subrouter origin used in hosted tenant responses; defaults to SUBROUTER_PUBLIC_URL")
	stackAPIURL := flags.String("stack-api-url", "", "Stack Auth API base URL; defaults to SUBROUTER_STACK_API_URL")
	stackProjectID := flags.String("stack-project-id", "", "Stack Auth project ID enabling hosted login; defaults to SUBROUTER_STACK_PROJECT_ID")
	stackPublishableClientKey := flags.String("stack-publishable-client-key", "", "Stack Auth publishable client key; defaults to SUBROUTER_STACK_PUBLISHABLE_CLIENT_KEY")
	stackTenantKeySecret := flags.String("stack-tenant-key-secret", "", "local-development override for stable Stack-team tenant keys; deployments use SUBROUTER_STACK_TENANT_KEY_SECRET")
	stackTenantDeleteToken := flags.String("stack-tenant-delete-token", "", "trusted cmux.com token required for hosted tenant exchange and deletion; deployments use SUBROUTER_STACK_TENANT_DELETE_TOKEN")
	stackLegacyKeyGrace := flags.Duration("stack-legacy-key-grace", 30*24*time.Hour, "one-time grace for pre-broker Stack tenant keys; capped at 90 days")
	bedrockEnable := flags.Bool("bedrock", false, "enable the /bedrock/* AWS SigV4 signing gateway for Claude Code Bedrock mode")
	bedrockRegion := flags.String("bedrock-region", "us-east-1", "comma-separated AWS regions for the Bedrock signing gateway")
	bedrockGatewayToken := flags.String("bedrock-gateway-token", "", "optional bearer token clients must present to the Bedrock gateway; defaults to SUBROUTER_BEDROCK_GATEWAY_TOKEN")
	bedrockProfiles := flags.String("bedrock-profiles", "", "comma-separated AWS profiles for the Bedrock gateway; defaults to SUBROUTER_BEDROCK_PROFILES or discovered awN profiles")
	bedrockAutoBump := flags.Bool("bedrock-autobump", false, "request a Service Quotas increase (2x, deduped) when Bedrock throttles Fable/Opus")
	fableBedrockPrimary := flags.Bool("fable-bedrock-primary", false, "route Claude Fable to Bedrock first (before the subscription pool); defaults to SUBROUTER_FABLE_BEDROCK_PRIMARY")
	cloudConfigPath := flags.String("cloud-config", "", "cmux.com team credential config; defaults to ~/.config/subrouter/cloud.json")
	cloudBaseURL := flags.String("cloud-base-url", "", "override the cmux.com API origin loaded from the cloud config")
	cloudCredentialSource := flags.String("cloud-credential-source", "", "override the credential source loaded from the cloud config: team, local, or legacy")
	if err := flags.Parse(args); err != nil {
		return err
	}
	// Said first, before anything else can fail: a daemon that exposes admin on
	// its internet-facing listener says so at the top of every start.
	publicAdminFlagSet := false
	holdFlagsSet := map[string]bool{}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "public-admin" {
			publicAdminFlagSet = true
		}
		if strings.HasPrefix(f.Name, "hold-") {
			holdFlagsSet[f.Name] = true
		}
	})
	publicAdmin := publicAdminRequested(*publicAdminFlag, publicAdminFlagSet, os.Getenv)
	if publicAdmin {
		warnPublicAdmin(slog.Default(), *publicAddr)
	}
	resetCreditAutospend, err := proxy.ParseResetCreditAutospend(*resetCreditAutospendRaw)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*transcriptGCSURI) != "" && strings.TrimSpace(*transcriptDir) == "" {
		return errors.New("--transcripts is required when --transcript-gcs-uri is set")
	}
	transcriptAzureDestination := strings.TrimSpace(*transcriptAzureURL)
	if transcriptAzureDestination == "" {
		transcriptAzureDestination = strings.TrimSpace(os.Getenv("SUBROUTER_TRANSCRIPT_AZURE_URL"))
	}
	if transcriptAzureDestination != "" && strings.TrimSpace(*transcriptDir) == "" {
		return errors.New("--transcripts is required when the Azure transcript destination is set")
	}
	transcriptMaxLocalBytes, err := parseByteSize(*transcriptMaxLocalBytesRaw)
	if err != nil {
		return fmt.Errorf("transcript-max-local-bytes: %w", err)
	}
	holdSettings, err := resolveHoldSettings(
		*holdDeadline, holdFlagsSet["hold-deadline"],
		*holdMaxRequests, holdFlagsSet["hold-max-requests"],
		*holdMaxBytes, holdFlagsSet["hold-max-bytes"],
		os.Getenv, slog.Default())
	if err != nil {
		return fmt.Errorf("hold-max-bytes: %w", err)
	}
	outage := resolveOutageSettings(os.Getenv, slog.Default())
	*adminToken, err = secretValue(*adminToken, "SUBROUTER_ADMIN_TOKEN", "SUBROUTER_ADMIN_TOKEN_FILE")
	if err != nil {
		return err
	}
	*accountImportToken, err = secretValue(*accountImportToken, "SUBROUTER_ACCOUNT_IMPORT_TOKEN", "SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE")
	if err != nil {
		return err
	}
	// No admin-token refusal on a non-loopback --addr (nor on an inherited
	// listener, below). This fork used to refuse one at startup (PATCHES 12);
	// owner decision 8 (2026-09 merge, round 2) took upstream's tokenless admin
	// fallback in authorizeAdmin instead, and upstream starts such a bind. A
	// startup refusal would leave that fallback unreachable -- the daemon it
	// governs would never run -- so upstream's startup behaviour is taken with
	// it. What stays: a wide bind still needs a PROXY token (below), the public
	// listener needs one too (publicListenerRefusal), and admin routes are never
	// mounted on the public listener (TestServeStartsTokenlessAdminOnAWideBind).
	shadowHealthKey, err := shadowHealthKeyFromEnvironment()
	if err != nil {
		return err
	}
	if *publicURL == "" {
		*publicURL = strings.TrimSpace(os.Getenv("SUBROUTER_PUBLIC_URL"))
	}
	if *stackAPIURL == "" {
		*stackAPIURL = strings.TrimSpace(os.Getenv("SUBROUTER_STACK_API_URL"))
	}
	if *stackAPIURL == "" {
		*stackAPIURL = stackauth.DefaultAPIURL
	}
	if *stackProjectID == "" {
		*stackProjectID = strings.TrimSpace(os.Getenv("SUBROUTER_STACK_PROJECT_ID"))
	}
	if *stackPublishableClientKey == "" {
		*stackPublishableClientKey = strings.TrimSpace(os.Getenv("SUBROUTER_STACK_PUBLISHABLE_CLIENT_KEY"))
	}
	*stackTenantKeySecret, err = secretValue(
		*stackTenantKeySecret,
		"SUBROUTER_STACK_TENANT_KEY_SECRET",
		"SUBROUTER_STACK_TENANT_KEY_SECRET_FILE",
	)
	if err != nil {
		return err
	}
	*stackTenantDeleteToken, err = secretValue(
		*stackTenantDeleteToken,
		"SUBROUTER_STACK_TENANT_DELETE_TOKEN",
		"SUBROUTER_STACK_TENANT_DELETE_TOKEN_FILE",
	)
	if err != nil {
		return err
	}
	stackLoginValues := []string{
		*stackProjectID,
		*stackPublishableClientKey,
		*stackTenantKeySecret,
	}
	stackLoginConfigured := 0
	for _, value := range stackLoginValues {
		if value != "" {
			stackLoginConfigured++
		}
	}
	if stackLoginConfigured != 0 && stackLoginConfigured != len(stackLoginValues) {
		return errors.New("hosted Stack login requires all of --stack-project-id, --stack-publishable-client-key, and --stack-tenant-key-secret (or their SUBROUTER_STACK_* environment or secret-file equivalents)")
	}
	if *stackTenantKeySecret != "" && len(*stackTenantKeySecret) < 32 {
		return errors.New("--stack-tenant-key-secret or SUBROUTER_STACK_TENANT_KEY_SECRET must be at least 32 bytes")
	}
	if *stackTenantDeleteToken != "" && len(*stackTenantDeleteToken) < 32 {
		return errors.New("--stack-tenant-delete-token or SUBROUTER_STACK_TENANT_DELETE_TOKEN must be at least 32 bytes")
	}
	*publicURL, err = normalizePublicSubrouterURL(*publicURL)
	if err != nil {
		return err
	}

	var upstream *url.URL
	if *upstreamRaw != "" {
		var err error
		upstream, err = url.Parse(*upstreamRaw)
		if err != nil {
			return err
		}
	}
	codexUpstream, err := url.Parse(*codexUpstreamRaw)
	if err != nil {
		return err
	}
	apiUpstream, err := url.Parse(*apiUpstreamRaw)
	if err != nil {
		return err
	}
	claudeUpstream, err := url.Parse(*claudeUpstreamRaw)
	if err != nil {
		return err
	}
	kimiUpstream, err := url.Parse(*kimiUpstreamRaw)
	if err != nil {
		return err
	}
	zaiUpstream, err := url.Parse(*zaiUpstreamRaw)
	if err != nil {
		return err
	}
	openRouterUpstream, err := url.Parse(*openRouterUpstreamRaw)
	if err != nil {
		return err
	}
	deepSeekUpstream, err := url.Parse(*deepSeekUpstreamRaw)
	if err != nil {
		return err
	}
	togetherUpstream, err := url.Parse(*togetherUpstreamRaw)
	if err != nil {
		return err
	}
	fireworksUpstream, err := url.Parse(*fireworksUpstreamRaw)
	if err != nil {
		return err
	}
	openCodeZenUpstream, err := url.Parse(*openCodeZenUpstreamRaw)
	if err != nil {
		return err
	}
	grokUpstream, err := url.Parse(*grokUpstreamRaw)
	if err != nil {
		return err
	}
	grokSubscriptionUpstream, err := url.Parse(*grokSubscriptionUpstreamRaw)
	if err != nil {
		return err
	}
	qwenUpstream, err := url.Parse(*qwenUpstreamRaw)
	if err != nil {
		return err
	}
	qwenTokenUpstream, err := url.Parse(*qwenTokenUpstreamRaw)
	if err != nil {
		return err
	}
	qwenAnthropicUpstream, err := url.Parse(*qwenAnthropicUpstreamRaw)
	if err != nil {
		return err
	}
	declaredProviders := make([]proxy.OpenAICompatibleProvider, 0, len(openAICompatibleRaw))
	for _, raw := range openAICompatibleRaw {
		declared, parseErr := proxy.ParseOpenAICompatibleFlag(raw)
		if parseErr != nil {
			return parseErr
		}
		declaredProviders = append(declaredProviders, declared)
	}
	if err := proxy.ConfigureOpenAICompatibleProviders(declaredProviders); err != nil {
		return err
	}
	// PATCHES §55, set once for the process before any scheduler exists.
	measuredInputs, err := endgameMeasuredInputsEnabled()
	if err != nil {
		return err
	}
	selectacct.SetEndgameMeasuredInputs(measuredInputs)
	if !measuredInputs {
		slog.Info("endgame measured inputs disabled by SUBROUTER_ENDGAME_MEASURED_INPUTS; a draining account's session cap and 5h floor read this daemon's per-request debit",
			"reenable", "unset SUBROUTER_ENDGAME_MEASURED_INPUTS and restart")
	}
	// PATCHES §56, the same way.
	resetHoldPriority, err := resetHoldPriorityEnabled()
	if err != nil {
		return err
	}
	selectacct.SetResetHoldPriority(resetHoldPriority)
	if !resetHoldPriority {
		slog.Info("reset hold priority disabled by SUBROUTER_RESET_HOLD_PRIORITY; accounts holding an unclaimed saved reset rank at 1x, never drain early, and no hold is published to peers",
			"reenable", "unset SUBROUTER_RESET_HOLD_PRIORITY and restart")
	}
	// PATCHES §60, the same way.
	releaseReserveFinalDay, err := releaseReserveFinalDayEnabled()
	if err != nil {
		return err
	}
	selectacct.SetReleaseReserveFinalDay(releaseReserveFinalDay)
	if !releaseReserveFinalDay {
		slog.Info("final-day reserve release disabled by SUBROUTER_RELEASE_RESERVE_FINAL_DAY; a reserved account keeps its holdout through its weekly roll",
			"reenable", "unset SUBROUTER_RELEASE_RESERVE_FINAL_DAY and restart")
	}
	// PATCHES §57, the same way, except that its default is off: logged only
	// when it is on.
	fableReservation, err := fableReservationEnabled()
	if err != nil {
		return err
	}
	selectacct.SetFableReservation(fableReservation)
	if fableReservation {
		slog.Info("fable reservation enabled by SUBROUTER_FABLE_RESERVATION; a Claude account's non-Fable weekly headroom is less half its unspent Fable meter",
			"disable", "unset SUBROUTER_FABLE_RESERVATION and restart")
	}
	// PATCHES §65, the same way as §56.
	fableSpentPreference, err := fableSpentPreferenceEnabled()
	if err != nil {
		return err
	}
	selectacct.SetFableSpentPreference(fableSpentPreference)
	if !fableSpentPreference {
		slog.Info("fable spent preference disabled by SUBROUTER_FABLE_SPENT_PREFERENCE; Opus and Sonnet turns rank every account on its weekly pace alone, and the Fable meter is still published to peers",
			"reenable", "unset SUBROUTER_FABLE_SPENT_PREFERENCE and restart")
	}
	// PATCHES §86, the same way as §65.
	startUnstartedWeek, err := startUnstartedWeekEnabled()
	if err != nil {
		return err
	}
	selectacct.SetStartUnstartedWeek(startUnstartedWeek)
	if !startUnstartedWeek {
		slog.Info("unstarted week priority disabled by SUBROUTER_START_UNSTARTED_WEEK; an account whose weekly window has not started ranks on its weekly pace like any other",
			"reenable", "unset SUBROUTER_START_UNSTARTED_WEEK and restart")
	}
	// PATCHES §114, the same way as §86.
	releaseOnModelChange, err := releaseOnModelChangeEnabled()
	if err != nil {
		return err
	}
	proxy.SetReleaseOnModelChange(releaseOnModelChange)
	if !releaseOnModelChange {
		slog.Info("release on main model change disabled by SUBROUTER_RELEASE_ON_MODEL_CHANGE; a session keeps its account when its main model changes, and the main model is still recorded",
			"reenable", "unset SUBROUTER_RELEASE_ON_MODEL_CHANGE and restart")
	}
	// PATCHES §90, the same way as §86. SUBROUTER_SELF_START_MODEL names the
	// turn's model; unset, it is proxy.SelfStartDefaultModel.
	selfStartWeek, err := selfStartWeekEnabled()
	if err != nil {
		return err
	}
	proxy.SetSelfStartWeek(selfStartWeek, os.Getenv("SUBROUTER_SELF_START_MODEL"))
	if !selfStartWeek {
		slog.Info("self-start of unstarted weeks disabled by SUBROUTER_SELF_START_WEEK; an account whose weekly window has not started waits for a session to start it",
			"reenable", "unset SUBROUTER_SELF_START_WEEK and restart")
	}
	// PATCHES §115, the same way as §90.
	subagentOwnPlacement, err := subagentOwnPlacementEnabled()
	if err != nil {
		return err
	}
	proxy.SetSubagentOwnPlacement(subagentOwnPlacement)
	if !subagentOwnPlacement {
		slog.Info("subagent own placement disabled by SUBROUTER_SUBAGENT_OWN_PLACEMENT; every subagent turn is served on its session's account, as before PATCHES 115",
			"reenable", "unset SUBROUTER_SUBAGENT_OWN_PLACEMENT and restart")
	}
	// PATCHES §117, the same way as §115.
	placementLiveAtChoice, err := placementLiveAtChoiceEnabled()
	if err != nil {
		return err
	}
	proxy.SetPlacementLiveAtChoice(placementLiveAtChoice)
	if !placementLiveAtChoice {
		slog.Info("placement live at choice disabled by SUBROUTER_PLACEMENT_LIVE_AT_CHOICE; a new placement counts as live on its account only once its request is under way, as before PATCHES 117",
			"reenable", "unset SUBROUTER_PLACEMENT_LIVE_AT_CHOICE and restart")
	}
	// PATCHES §118, the same way as §115.
	fableWeekHold, err := fableWeekHoldEnabled()
	if err != nil {
		return err
	}
	selectacct.SetFableWeekHold(fableWeekHold)
	if !fableWeekHold {
		slog.Info("fable week hold disabled by SUBROUTER_FABLE_WEEK_HOLD; Opus and Sonnet turns rank every account as before PATCHES 118, and no account here is published as held for Fable",
			"reenable", "unset SUBROUTER_FABLE_WEEK_HOLD and restart")
	}
	budgetRouting, err := budgetRoutingEnabled()
	if err != nil {
		return err
	}
	proxy.SetBudgetRouting(budgetRouting)
	if !budgetRouting {
		slog.Info("ranking on budget disabled by SUBROUTER_BUDGET_ROUTING; new sessions are placed by the rules before PATCHES 146",
			"reenable", "unset SUBROUTER_BUDGET_ROUTING and restart")
	}
	// PATCHES §91.1, the same way as §90.
	readCodexResetExpiry, err := readCodexResetExpiryEnabled()
	if err != nil {
		return err
	}
	proxy.SetReadCodexResetExpiry(readCodexResetExpiry)
	if !readCodexResetExpiry {
		slog.Info("codex reset credit expiry reads disabled by SUBROUTER_READ_CODEX_RESET_EXPIRY; usage-status shows each Codex credit with its expiry not read",
			"reenable", "unset SUBROUTER_READ_CODEX_RESET_EXPIRY and restart")
	}
	// PATCHES §92.1, read with the other switches so a value it cannot read
	// stops serve before anything starts.
	usageHistoryOn, err := usageHistoryEnabled()
	if err != nil {
		return err
	}
	if !usageHistoryOn {
		slog.Info("usage history disabled by SUBROUTER_USAGE_HISTORY; no meter reading or reset claim is recorded",
			"reenable", "unset SUBROUTER_USAGE_HISTORY and restart")
	}
	// PATCHES §93.1, refused like §86's switch on a value it cannot read.
	autoReset, err := autoResetMode()
	if err != nil {
		return err
	}
	autoResetNearEmpty, err := autoResetNearEmptyEnabled()
	if err != nil {
		return err
	}
	autoResetWorth, err := autoResetWorthEnabled()
	if err != nil {
		return err
	}
	resetLoading, err := resetLoadingEnabled()
	if err != nil {
		return err
	}
	choices, err := fableChoices()
	if err != nil {
		return err
	}
	proxy.SetAutoReset(autoReset, autoResetNearEmpty)
	proxy.SetAutoResetWorth(autoResetWorth)
	proxy.SetResetLoading(resetLoading)
	proxy.SetFableChoices(choices)
	if !resetLoading {
		slog.Warn("SUBROUTER_RESET_LOADING=0: this daemon chooses no account to run to its limit for a saved reset, and ignores a peer's choice",
			"reenable", "unset SUBROUTER_RESET_LOADING and restart")
	}
	if choices != proxy.DefaultFableChoices {
		slog.Info("accounts chosen for their Fable meter outside the expiry window set by SUBROUTER_FABLE_CHOICES",
			"accounts", choices, "default", proxy.DefaultFableChoices)
	}
	// §94.2: in real mode only automatic resets spend Codex credits.
	for _, warning := range autoResetFoldWarnings(autoReset, envTrue("SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET"), resetCreditAutospend) {
		slog.Warn(warning)
	}
	if !autoResetWorth {
		slog.Warn("SUBROUTER_AUTO_RESET_WORTH=0: an automatic claim follows §93's rule alone, at the limit with demand, whatever the pool's burn",
			"reenable", "unset SUBROUTER_AUTO_RESET_WORTH and restart")
	}
	switch {
	case autoReset == proxy.AutoResetOff:
		slog.Info("automatic resets disabled by SUBROUTER_AUTO_RESET=0; nothing decides or logs a claim",
			"reenable", "unset SUBROUTER_AUTO_RESET and restart")
	case autoReset == proxy.AutoResetReal:
		slog.Warn("SUBROUTER_AUTO_RESET=1: this daemon claims its accounts' saved resets by itself, when an account runs out or a reset is about to expire",
			"shadow", "unset SUBROUTER_AUTO_RESET and restart")
	}
	if !autoResetNearEmpty {
		slog.Warn("the under-1-percent condition on automatic claims is off (SUBROUTER_AUTO_RESET_NEAR_EMPTY=0)",
			"reenable", "unset SUBROUTER_AUTO_RESET_NEAR_EMPTY and restart")
	}
	pacedAllowance, err := pacedAllowanceEnabled()
	if err != nil {
		return err
	}
	selectacct.SetPacedAllowance(pacedAllowance)
	if !pacedAllowance {
		slog.Info("paced allowance disabled by SUBROUTER_PACED_ALLOWANCE; a burndown account keeps the taper of at most four sessions and every account takes four refugees, except an account with a closed admission queue, which takes none",
			"reenable", "unset SUBROUTER_PACED_ALLOWANCE and restart",
			"closed_queue_off", "set closed_queue to 0 in admission.json to stop closing queues; it applies within seconds, with no restart")
	}
	wasteThreshold, err := paceWasteThreshold()
	if err != nil {
		return err
	}
	selectacct.SetPaceWasteThreshold(wasteThreshold)
	if wasteThreshold != defaultPaceWastePoints/100 {
		slog.Info("pace waste threshold set by SUBROUTER_PACE_WASTE_THRESHOLD", "points", wasteThreshold*100)
	}
	ceiling, err := pacedSessionCeiling()
	if err != nil {
		return err
	}
	selectacct.SetPacedSessionCeiling(ceiling)
	if ceiling != selectacct.DefaultPacedSessionCeiling {
		slog.Info("paced session ceiling per account set by SUBROUTER_PACED_SESSION_CEILING", "sessions", ceiling, "default", selectacct.DefaultPacedSessionCeiling)
	}
	earlyDrain, err := earlyDrainEnabled()
	if err != nil {
		return err
	}
	drainHours, err := earlyDrainHours()
	if err != nil {
		return err
	}
	selectacct.SetEarlyDrain(earlyDrain)
	selectacct.SetEarlyDrainHours(drainHours)
	switch {
	case !earlyDrain:
		slog.Info("early drain disabled by SUBROUTER_EARLY_DRAIN; an account projected to waste budget drains only inside its 24h roll window",
			"reenable", "unset SUBROUTER_EARLY_DRAIN and restart")
	case drainHours != selectacct.DefaultEarlyDrainHours:
		slog.Info("early drain horizon set by SUBROUTER_EARLY_DRAIN_HOURS", "hours", drainHours, "default", selectacct.DefaultEarlyDrainHours)
	}

	cloudConfigFile := strings.TrimSpace(*cloudConfigPath)
	if cloudConfigFile == "" {
		cloudConfigFile, err = broker.DefaultConfigPath()
		if err != nil {
			return fmt.Errorf("load cmux.com config: %w", err)
		}
	}
	cloudConfigExists := false
	if info, statErr := os.Stat(cloudConfigFile); statErr == nil && info.Mode().IsRegular() {
		cloudConfigExists = true
	}
	cloudConfig, err := broker.LoadConfig(*cloudConfigPath)
	if err != nil {
		return fmt.Errorf("load cmux.com config %s, which holds the proxy token: %w", cloudConfigFile, err)
	}
	if strings.TrimSpace(*cloudBaseURL) != "" {
		cloudConfig.BaseURL = *cloudBaseURL
	}
	if strings.TrimSpace(*cloudCredentialSource) != "" {
		cloudConfig.CredentialSource = broker.CredentialSource(*cloudCredentialSource)
	}
	cloudConfig = cloudConfig.Normalized()
	if err := cloudConfig.Validate(); err != nil {
		return fmt.Errorf("configure cmux.com client: %w", err)
	}
	if cloudConfig.EffectiveCredentialSource() == broker.CredentialSourceTeam &&
		cloudConfig.LoggedIn() &&
		cloudConfig.TeamID == "" {
		return errors.New("cmux.com login has no selected team; run 'sr team use <team>'")
	}
	if cloudConfig.EffectiveCredentialSource() == broker.CredentialSourceTeam &&
		!cloudConfig.TeamModeReady() {
		return errors.New("team credential storage requires login and a hosted tenant; run 'sr login'")
	}
	if cloudConfig.TeamModeReady() &&
		strings.TrimSpace(cloudConfig.LocalProxyToken) == "" {
		return errors.New("team credential storage has no local proxy secret; run 'sr setup' to repair it")
	}
	// The same fail-loud stance for local storage: a config file that selects
	// local storage but holds no proxy secret means some writer skipped the
	// key ceremony, and serving unauthenticated (or minting here, behind the
	// clients' backs) is how machines got bricked. A machine with no config
	// file at all still serves unenforced, exactly as before.
	if cloudConfig.EffectiveCredentialSource() == broker.CredentialSourceLocal &&
		cloudConfigExists &&
		strings.TrimSpace(cloudConfig.LocalProxyToken) == "" {
		return errors.New("local credential storage has no local proxy secret; run 'sr setup' to repair it")
	}
	localProxyToken := cloudServerProxyToken(cloudConfig)
	configuredProxyToken, err := secretFromEnvironment("SUBROUTER_PROXY_TOKEN", "SUBROUTER_PROXY_TOKEN_FILE")
	if err != nil {
		return err
	}
	if configuredProxyToken != "" {
		if localProxyToken != "" && localProxyToken != configuredProxyToken {
			return errors.New("configured proxy secret does not match the cloud config proxy secret")
		}
		localProxyToken = configuredProxyToken
	}
	// The same argument as the admin guard above, applied to the surface that
	// spends money instead of the one that leaks information -- and it has to
	// live here rather than beside that guard, because the proxy secret is not
	// resolved until this point.
	//
	// localProxyAuthorized opens with `if token == "" { return true }`, with no
	// reference to the bind address. So an unset proxy token on a non-loopback
	// bind hands /v1/messages to every host that can reach the port: they spend
	// the pool's subscription accounts with no credential of their own, and the
	// response even names which account paid for it. A tailnet is not a
	// trust boundary here -- it is however many devices the ACLs admit, plus
	// anyone those devices share a node with.
	//
	// This was found the hard way: a box bound to a tailnet address booted
	// happily for a day because SUBROUTER_ADMIN_TOKEN was set, while the proxy
	// sat wide open and nothing said so. The admin check was written for
	// exactly this hazard and stopped one endpoint short of the expensive one.
	if !*allowUnauthenticatedProxy && strings.TrimSpace(localProxyToken) == "" &&
		bindAddrRequiresAdminToken(*addr) {
		return fmt.Errorf(
			"refusing to bind %s without a proxy token: every host that can reach this address would be able to spend the pooled subscription accounts through /v1/messages without any credential. Set SUBROUTER_PROXY_TOKEN (or SUBROUTER_PROXY_TOKEN_FILE), bind a loopback address, or pass --allow-unauthenticated-proxy to accept an unsecured deployment",
			*addr,
		)
	}
	fableAPIKey := strings.TrimSpace(
		os.Getenv("SUBROUTER_CLAUDE_FABLE_API_KEY"),
	)
	fableBedrockEnabled := *fableBedrockPrimary ||
		envTrue("SUBROUTER_FABLE_BEDROCK_PRIMARY")
	azureCodexConfig, err := azureCodexConfigFromEnvironment()
	if err != nil {
		return err
	}
	if cloudConfig.TeamModeReady() &&
		(*bedrockEnable || fableAPIKey != "" || fableBedrockEnabled || azureCodexConfig != nil) {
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
	codexEgressConfig, err := codexEgressConfigFromEnvironment(*sessionPath)
	if err != nil {
		return err
	}
	if codexEgressConfig != nil {
		slog.Info("codex regional egress enabled", "proxy_count", len(codexEgressConfig.Proxies))
	}
	codexOverloadConfig, err := codexOverloadFailoverConfigFromEnvironment()
	if err != nil {
		return err
	}
	if codexOverloadConfig.Enabled {
		slog.Info("codex overload account failover enabled", "max_accounts", codexOverloadConfig.MaxAccounts, "mark_ttl", codexOverloadConfig.MarkTTL)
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
	if azureCodexConfig != nil {
		azureCodexConfig.CostLogPath = filepath.Join(filepath.Dir(*sessionPath), "azure-codex-cost.jsonl")
		azureCodexConfig.PinStorePath = filepath.Join(filepath.Dir(*sessionPath), "azure-codex-pins.json")
		slog.Info("azure codex fallback enabled", "endpoints", azureCodexEndpointNames(azureCodexConfig))
	}
	var credentialBroker proxy.CredentialBroker
	if cloudConfig.TeamModeReady() {
		credentialBroker = broker.NewClient(cloudConfig)
	}
	outboundTransport := proxy.NewOutboundTransport()

	store, err := session.NewStore(*sessionPath)
	if err != nil {
		return err
	}
	// Validate the mode rather than coercing it: an unrecognised value would
	// otherwise land in a state that is neither off nor enforcing, so a typo in
	// --sharing-policy would quietly disable enforcement the operator asked for.
	sharingMode := proxy.MachinePolicyMode(strings.TrimSpace(*sharingPolicy))
	switch sharingMode {
	case proxy.MachinePolicyOff, proxy.MachinePolicyObserve, proxy.MachinePolicyEnforce:
	default:
		return fmt.Errorf("invalid --sharing-policy %q: want off, observe, or enforce", *sharingPolicy)
	}
	// Same trap, and it bites harder here: newRateLimiter normalizes anything it
	// does not recognise to OBSERVE, so `--public-rate-limit=enfroce` would leave
	// an internet-facing listener refusing nothing, with no error and a config
	// that reads as though it asked for enforcement.
	switch proxy.RateLimitMode(strings.TrimSpace(*publicRateLimit)) {
	case proxy.RateLimitOff, proxy.RateLimitObserve, proxy.RateLimitEnforce:
	default:
		return fmt.Errorf("invalid --public-rate-limit %q: want off, observe, or enforce", *publicRateLimit)
	}
	// Bindings live beside the session store; an unparseable file starts empty
	// and permissive rather than refusing traffic.
	//
	// Gated on multi-tenant, because that is the only mode where a credential
	// leaves this daemon. A forwarding daemon calls the provider itself, so
	// every client shares one egress IP and per-client machine identity is
	// invisible upstream -- see NewMachinePolicy for what that cost.
	machinePolicy := proxy.NewMachinePolicy(filepath.Dir(*sessionPath), sharingMode, *multiTenant)

	// Start anyway, and complain. A malformed holdout must never be the reason
	// the daemon is not listening: that turns a typo into the same outage the
	// holdout exists to keep you out of, and takes the tooling to diagnose it
	// down at the same time.
	reservedAccounts, reserveProblems := accountReserves(os.Getenv("SUBROUTER_RESERVED_ACCOUNTS"))
	for _, problem := range reserveProblems {
		slog.Default().Error("SUBROUTER_RESERVED_ACCOUNTS is malformed; starting without that holdout", "problem", problem)
	}

	// Serving must not perform the account manager's one-time legacy-store
	// migration. Account-manager commands own that import, while a daemon
	// startup may only inspect the effective source and enforce isolation.
	codexStore := accounts.DefaultCodexStoreForReadOnlyInspection()
	// Serving traffic is credential-read-only with respect to the daemon user's
	// interactive Codex login. Stored credentials may refresh for proxy routing,
	// but only explicit account-manager commands may replace auth.json.
	codexStore.DisableActiveAuthSync = true
	// A serving process cannot safely rotate a legacy refresh-token chain whose
	// independence from interactive auth is unknown. Account-manager commands
	// provide the explicit isolated re-enrollment path for both local and shared
	// stores, so serve fails closed until each legacy account is re-added.
	codexStore.RequireIsolatedOAuth = true
	claudeStore := agentclaude.DefaultStoreForReadOnlyInspection()
	oauthSources := []proxy.OAuthAccountSource{agentkimi.ServingStore(), agentgrok.DefaultStore()}
	// The Claude control plane's identity (internal/proxy/control_plane.go).
	// Identity-only is opt-in: the owner may keep the identity account
	// spendable.
	identityPin := strings.TrimSpace(os.Getenv("SUBROUTER_IDENTITY_ACCOUNT"))
	identityOnly := envTrue("SUBROUTER_IDENTITY_ONLY")
	var accountRef *proxy.AccountRef
	var accountGeneration uint64
	var credentialRevision uint64
	var initialAccounts []accounts.Account
	var codexAccounts, claudeAccounts []accounts.Account
	if credentialBroker == nil {
		// Host claims are opt-in through SUBROUTER_HOST_ID. Stamping every
		// account up front makes a state copy taken from this host refuse to
		// refresh on another one instead of burning the chain (#129).
		if claimed, err := codexStore.ClaimUnclaimedOAuth(); err != nil {
			slog.Warn("codex host claim stamping failed", "host", accounts.LocalHostID(), "error", err)
		} else if claimed > 0 {
			slog.Info("codex host claims stamped", "host", accounts.LocalHostID(), "accounts", claimed)
		}
		accountRef, err = proxy.OpenAccountRefWithSources(context.Background(), codexStore, claudeStore, &http.Client{
			Timeout:   15 * time.Second,
			Transport: outboundTransport,
		}, oauthSources)
		if err != nil {
			return err
		}
		// PATCHES §46: if the sweep's usage read ever comes back without the
		// saved-reset block, read it with Claude Code's own query, at most
		// hourly per account; nothing extra is sent while the sweep's read
		// carries it.
		accountRef.EnableClaudeResetFallback(time.Hour)
		if identityOnly {
			// Before any sweep can start: none may send the identity-only
			// account a paid Messages probe.
			accountRef.SetClaudeIdentityOnly(identityPin)
		}
		// PATCHES §98, before any sweep or pass can start.
		if pinOnly := pinOnlyAccounts(os.Getenv("SUBROUTER_PIN_ONLY_ACCOUNTS")); len(pinOnly) > 0 {
			accountRef.SetPinOnlyAccounts(pinOnly)
			slog.Default().Warn("SUBROUTER_PIN_ONLY_ACCOUNTS: these accounts take pinned sessions only; the pool places no new session, failover or refugee on them and claims none of their resets",
				"accounts", strings.Join(pinOnly, ","))
		}
		var generation, revision uint64
		initialAccounts, generation, revision = accountRef.CredentialSnapshot()
		accountGeneration = generation
		credentialRevision = revision
		codexAccounts, claudeAccounts = schedulerAccountsByProvider(initialAccounts)
	}
	// Start with optimistic fallback scores so the proxy begins accepting
	// connections immediately. Blocking startup on a synchronous usage fetch
	// (an OAuth refresh per account) stalls socket-activated connections during
	// a deploy restart, so the real scores are fetched in the background and
	// swapped in once ready. Per-request 401/429 failover covers the brief
	// window before fresh scores land.
	//
	// Both scheduler pools are seeded, Codex and Claude (PATCHES.md §9); the
	// keyed and credential-only providers stay out (see fallbackScores).
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler(fallbackScores(append(append([]accounts.Account(nil), codexAccounts...), claudeAccounts...))))
	schedulerRef.AdvanceAccountGenerationWithAccounts(accountGeneration, credentialRevision, initialSchedulerCredentialAccounts(initialAccounts))
	// Route Claude on the previous worker's saved windows until the first live
	// sweep; without them every Claude account reads as fully healthy at
	// start. This runs before the Codex startup score tasks begin, so it can
	// neither overwrite their fresh scores nor invalidate their publication.
	if seeded := (proxy.Server{AccountRef: accountRef, SchedulerRef: schedulerRef, Logger: slog.Default()}).SeedScoresFromRestoredUsage(time.Now()); seeded > 0 {
		slog.Info("seeded Claude usage scores from the saved snapshot", "accounts", seeded)
	}
	// Beside the other state, in the folder of --sessions (PATCHES §156.2).
	sessionBurnFile := filepath.Join(filepath.Dir(*sessionPath), "session-burn.json")
	proxy.Server{SchedulerRef: schedulerRef, SessionBurnFile: sessionBurnFile, Logger: slog.Default()}.RestoreSessionBurn(time.Now())
	activeGenerationCtx, stopActiveGenerationTasks := context.WithCancel(context.Background())
	defer stopActiveGenerationTasks()
	autoSwitchScoresEnabled := srSwitchInterval > 0 && *fetchUsage && credentialBroker == nil
	// /_subrouter/ready answers 503 until the first fresh Codex score sweep
	// lands (upstream 9cec8bc), and forever while every Codex account fails
	// the serving isolation gate. The box's deploy script probes /ready about
	// 5 s after a restart; it has to tolerate a 503 {"startup_ready":false}
	// while the sweep runs.
	startupScores := &startupScoreReadiness{
		required: autoSwitchScoresEnabled && requiresStartupScoreReadiness(initialAccounts),
	}
	var sharedScoreStore *srUsageScoreStore
	if autoSwitchScoresEnabled {
		sharedScoreStore = newSRUsageScoreStore(storepath.StateDir())
	}
	// The initial background score fetches launch AFTER the proxy server is
	// constructed (below), because scoring goes through
	// Server.ScoreOAuthAccounts — the provider-aware path. The retired
	// codex-shaped sweep looked every account up in the Codex store and
	// fetched every account's usage from the Codex endpoint, so each Claude
	// account 401'd on every sweep, scored headroom=0 forever, and the
	// scheduler ran blind: it piled sessions onto one account until the
	// provider 429'd it, then the next, until the whole pool read as exhausted
	// at once.
	var bedrockConfig *proxy.BedrockConfig
	if *bedrockEnable {
		token := strings.TrimSpace(*bedrockGatewayToken)
		if token == "" {
			token = strings.TrimSpace(os.Getenv("SUBROUTER_BEDROCK_GATEWAY_TOKEN"))
		}
		regions := parseBedrockRegions(*bedrockRegion)
		if len(regions) == 0 {
			return errors.New("bedrock: no AWS regions configured")
		}
		profileNames := bedrockAWSProfileNames(*bedrockProfiles)
		awsCfg, sources, err := loadBedrockAWSSources(context.Background(), regions[0], profileNames, *bedrockAutoBump)
		if err != nil {
			return fmt.Errorf("bedrock: load AWS config: %w", err)
		}
		if len(sources) == 0 {
			return errors.New("bedrock: no AWS credentials available")
		}
		bedrockConfig = &proxy.BedrockConfig{
			Regions:      regions,
			Sources:      sources,
			GatewayToken: token,
			Transport:    outboundTransport,
			CostLogPath:  filepath.Join(filepath.Dir(*sessionPath), "bedrock-cost.jsonl"),
		}
		if *bedrockAutoBump {
			bedrockConfig.Bumper = proxy.NewBedrockQuotaBumper(awsCfg, slog.Default())
		}
		slog.Info("bedrock gateway enabled", "regions", strings.Join(regions, ","), "auth", token != "", "autobump", *bedrockAutoBump, "profiles", strings.Join(bedrockSourceNames(sources), ","))
	}

	// Tailnet authentication is for self-hosted servers whose port is already
	// restricted to a tailnet by ACL. It is deliberately incompatible with
	// multi-tenant mode: a shared cloud deployment authenticates tenants, not
	// network peers, and must never fall back to trusting a network boundary.
	// Off by default, and never with an empty allowlist (tailnetAllowlistRefusal).
	var tailnetAuthorizer proxy.TailnetAuthorizer
	var tokenUsageWhoIs proxy.TokenUsageWhoIs
	if *tailscaleAuth || envTrue("SUBROUTER_TAILSCALE_AUTH") {
		if *multiTenant {
			return errors.New("--tailscale-auth cannot be combined with --multi-tenant")
		}
		allowedUsers := splitAndTrim(*tailscaleAuthUsers)
		allowedTags := splitAndTrim(*tailscaleAuthTags)
		if err := tailnetAllowlistRefusal(allowedUsers, allowedTags); err != nil {
			return err
		}
		resolver, err := tailnet.NewResolver(*tailscaleCLI)
		if err != nil {
			return fmt.Errorf("tailscale auth: %w", err)
		}
		authorizer := &tailnet.Authorizer{
			Resolver: resolver,
			Users:    allowedUsers,
			Tags:     allowedTags,
		}
		tailnetAuthorizer = authorizer
		tokenUsageWhoIs = resolver
		slog.Info(
			"tailnet authentication enabled",
			"cli", resolver.CLIPath,
			"users", strings.Join(authorizer.Users, ","),
			"tags", strings.Join(authorizer.Tags, ","),
		)
	}

	if tokenUsageWhoIs == nil && !*multiTenant {
		// Token usage labels tailnet peers that send no client header by
		// their node name. Without a tailscale CLI they are "unknown".
		if resolver, err := tailnet.NewResolver(*tailscaleCLI); err == nil {
			tokenUsageWhoIs = resolver
		}
	}
	tokenUsage := proxy.NewTokenUsageRecorder(filepath.Join(filepath.Dir(*sessionPath), "token-usage.jsonl"), tokenUsageWhoIs)
	// Not activeGenerationCtx: a retiring worker still finishes its streams,
	// and their usage must keep flushing until the process exits.
	tokenUsageCtx, stopTokenUsage := context.WithCancel(context.Background())
	defer stopTokenUsage()
	tokenUsage.RunFlushLoop(tokenUsageCtx)
	// Same lifetime as token usage, and beside it in the folder of
	// --sessions: only this daemon's own accounts feed it (PATCHES §92.1).
	var usageHistory *proxy.UsageHistory
	if accountRef != nil {
		usageHistory = serveUsageHistory(usageHistoryOn, filepath.Dir(*sessionPath), slog.Default())
		accountRef.SetUsageHistory(usageHistory)
		usageHistory.RunFlushLoop(tokenUsageCtx)
	}
	// Same lifetime as token usage: a retiring worker still records the
	// failures of the streams it finishes.
	errorEvents := proxy.NewErrorEventLog(filepath.Join(filepath.Dir(*sessionPath), "error-events.jsonl"), slog.Default())
	go errorEvents.Run(tokenUsageCtx)

	transcriptAzureKey, err := secretFromEnvironment("SUBROUTER_TRANSCRIPT_AZURE_KEY", "SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE")
	if err != nil {
		return fmt.Errorf("transcript azure key: %w", err)
	}
	transcriptAzureMaxBytesPerSecond, err := parseByteSize(*transcriptAzureRate)
	if err != nil {
		return fmt.Errorf("transcript-azure-max-bytes-per-second: %w", err)
	}
	if transcriptAzureMaxBytesPerSecond == 0 {
		// The syncer reads zero as "use the default", so an explicit 0 from the
		// operator has to say "no cap" in the syncer's own terms.
		transcriptAzureMaxBytesPerSecond = -1
	}
	transcriptRecorder, transcriptSegmentMode, err := newServeTranscriptRecorder(serveTranscriptOptions{
		dir: *transcriptDir, storeURL: *transcriptStoreURL, host: *transcriptHost,
		maxSegmentAge: *transcriptSegmentAge, idleSeal: *transcriptSegmentIdle, indexFlush: *transcriptIndexFlush,
		whois: tokenUsageWhoIs,
	})
	if err != nil {
		return err
	}

	// The opt-in Claude Code socket (PATCHES section 29). Read before the proxy
	// server exists so its health can report it; opened just before serving,
	// once the private http.Server it shares exists.
	claudeSock := newClaudeSocket(*claudeSocketFlag, os.Getenv)

	// The peer holds' file; the static single peer keeps it when there is one.
	peerHoldsPath := filepath.Join(filepath.Dir(*sessionPath), "peer-holds.json")
	if frontCarries {
		peerHoldsPath = "" // the front writes it (startFront)
	}
	singlePeer := remotePoolFromEnv(filepath.Dir(*sessionPath)).PersistHolds(activeGenerationCtx, nil, peerHoldsPath)
	server := proxy.Server{
		StreamDrops:               &proxy.StreamDropStats{},
		TokenUsage:                tokenUsage,
		ErrorEvents:               errorEvents,
		Traffic:                   proxy.NewTrafficStats(time.Now()),
		ReleaseStatePath:          strings.TrimSpace(*releaseStatePath),
		Upstream:                  upstream,
		CodexUpstream:             codexUpstream,
		APIUpstream:               apiUpstream,
		ClaudeUpstream:            claudeUpstream,
		KimiUpstream:              kimiUpstream,
		ZAIUpstream:               zaiUpstream,
		OpenRouterUpstream:        openRouterUpstream,
		DeepSeekUpstream:          deepSeekUpstream,
		TogetherUpstream:          togetherUpstream,
		FireworksUpstream:         fireworksUpstream,
		OpenCodeZenUpstream:       openCodeZenUpstream,
		GrokUpstream:              grokUpstream,
		GrokSubscriptionUpstream:  grokSubscriptionUpstream,
		QwenUpstream:              qwenUpstream,
		QwenTokenUpstream:         qwenTokenUpstream,
		QwenAnthropicUpstream:     qwenAnthropicUpstream,
		LegacyStoreAttestation:    strings.TrimSpace(*localDataSocket) == "" && !envTrue("SUBROUTER_PRIVATE_DATA_ROUTER"),
		ClaudeSocketStatus:        claudeSock.statusFunc(),
		ClaudeSocketGuard:         claudeSock.socketGuard(),
		Accounts:                  nil,
		AccountRef:                accountRef,
		CredentialBroker:          credentialBroker,
		Sessions:                  store,
		MachinePolicy:             machinePolicy,
		AccountReserves:           reservedAccounts,
		SchedulerRef:              schedulerRef,
		SessionBurnFile:           sessionBurnFile,
		UsageScoreTTL:             usageScoreTTLForServe(*fetchUsage, *usageScoreTTL),
		ReadyCheck:                startupScores.check,
		Transport:                 outboundTransport,
		Logger:                    slog.Default(),
		Lifecycle:                 proxy.NewLifecycle(),
		Hold:                      holdSettings.policy(slog.Default()),
		OutageSpill:               outage.apply(slog.Default()),
		PeerDownGrace:             outage.peerDownGrace,
		ClientRetryAfterMax:       resolveClientRetryAfterMax(os.Getenv, slog.Default()),
		AdminToken:                *adminToken,
		AllowUnauthenticatedAdmin: *allowUnauthenticatedAdmin,
		ShadowHealthKey:           shadowHealthKey,
		AccountImportToken:        *accountImportToken,
		PublicURL:                 *publicURL,
		TailnetAuth:               tailnetAuthorizer,
		RequireSessionLease:       *requireSessionLeases || envTrue("SUBROUTER_REQUIRE_SESSION_LEASES"),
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
		PeerSet:                        remotePeerSet(os.Stderr, filepath.Dir(*sessionPath), activeGenerationCtx, peerHoldsPath, singlePeer),
		LocalProxyToken:                localProxyToken,
		PublicRateLimit:                proxy.RateLimitMode(strings.TrimSpace(*publicRateLimit)),
		PublicAdmin:                    publicAdmin,
		Lends:                          strings.TrimSpace(*publicAddr) != "" || bindAddrRequiresAdminToken(*addr),
		AllowLoopbackProxyWithoutToken: envTrue("SUBROUTER_ALLOW_LOOPBACK_PROXY"),
		// SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET lets quota failover spend a
		// complimentary rate-limit-reset credit when the whole Codex pool is
		// cooked, instead of interrupting the turn. Opt-in because the credits
		// are finite: see internal/proxy/codex_quota_reset_failover.go.
		AutoRedeemRateLimitReset: envTrue("SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET"),
		MaxBodyBytes:             *maxBodyBytes,
		Bedrock:                  bedrockConfig,
		ClaudeFableAPIKey:        fableAPIKey,
		IdentityAccountID:        identityPin,
		// With the Claude socket configured, Claude Code's policy call has no
		// credential of its own, so its identity must be the named one or a
		// loud 503, never a fallback account.
		IdentityPinRequired: claudeSock != nil,
		IdentityOnly:        identityOnly,
		// SUBROUTER_FABLE_CACHE_1H_OFF=1 disables the ephemeral->1h
		// cache_control TTL upgrade on the Bedrock path.
		ClaudeFableCacheTTLUpgradeOff: envTrue("SUBROUTER_FABLE_CACHE_1H_OFF"),
		AzureCodex:                    azureCodexConfig,
		CodexEgress:                   codexEgressConfig,
		CodexCapacityEventsPath:       filepath.Join(filepath.Dir(*sessionPath), "codex-capacity-events.jsonl"),
		CodexFaultInjection:           envTrue("SUBROUTER_CODEX_FAULT_INJECTION"),
		CodexOverloadFailover:         codexOverloadConfig,
		FableBedrockPrimary:           fableBedrockEnabled,
		Transcripts:                   transcriptRecorder,
		// Named access tokens (PATCHES §43), from the same state dir as the
		// session store and the box identity. No file means none.
		AccessTokens:  serveAccessTokens(filepath.Dir(*sessionPath), slog.Default()),
		SharedClients: serveSharedClients(filepath.Dir(*sessionPath), os.Getenv(sharedClientsEnv)),
		// Each account's last automatic claim (PATCHES §93.2), kept for the
		// next worker generation.
		AutoResetStateDir: filepath.Dir(*sessionPath),
	}
	defer saveSessionsBehind(store, server.Lifecycle.Leaving(), slog.Default())()
	if frontCarries {
		stopFront, err := startFront(&server, filepath.Dir(*sessionPath), *publicAddr)
		if err != nil {
			return err
		}
		defer stopFront()
	}
	logClientRetryAfterMax(server.ClientRetryAfterMax, slog.Default())
	if err := server.ValidateCredentialUpstreams(); err != nil {
		return err
	}
	if credentialBroker == nil {
		server.WarnControlPlaneIdentity(context.Background())
	}
	// The admission gate's limits, from the same state dir as the session
	// store, re-read while this worker serves (PATCHES §70). No file means
	// 6/64/8 with self-tuning on.
	accountRef.StartAdmission(activeGenerationCtx, filepath.Join(filepath.Dir(*sessionPath), "admission.json"), slog.Default())
	if !transcriptSegmentMode {
		if err := startLegacyTranscriptSync(legacyTranscriptSyncOptions{
			dir: *transcriptDir, gcsURI: *transcriptGCSURI, interval: *transcriptGCSSyncInterval, timeout: *transcriptGCSSyncTimeout,
			retention: *transcriptLocalRetention, maxLocalBytes: transcriptMaxLocalBytes, azureDestination: transcriptAzureDestination,
			azureKey: transcriptAzureKey, azureRate: transcriptAzureMaxBytesPerSecond,
		}); err != nil {
			return err
		}
	} else if strings.TrimSpace(*transcriptGCSURI) != "" {
		slog.Warn("--transcript-gcs-uri only applies to --transcript-format jsonl; segments upload to Azure")
	}
	if *fetchUsage && credentialBroker == nil {
		// Every sweep in serve goes through the provider-aware scorer:
		// per-provider credential refresh and the cached usage-window fetch,
		// exactly what the serving path uses. The retired codex-shaped sweep
		// (upstream's fetchCodexScores*) fetched every account's usage from the
		// Codex endpoint and 401'd every Claude account; it is not restored,
		// not even for the Codex-only startup coordinator.
		scoreOAuthAccounts := server.ScoreOAuthAccounts
		fetchScores := func(ctx context.Context, candidates []accounts.Account) ([]selectacct.Score, int) {
			scores, successful := scoreOAuthAccounts(ctx, candidates)
			// A refresh inside the sweep may rotate a credential; re-key the
			// scheduler's credential-scoped marks to what is loaded now.
			loaded, generation, revision := accountRef.CredentialSnapshot()
			schedulerRef.SyncAccountCredentials(generation, revision, proxy.SchedulerAccounts(loaded))
			return scores, successful
		}
		// With auto-switch on, the startup coordinator owns the immediate Codex
		// sweep (shared across overlapping workers through its lock and
		// snapshot) and the periodic sweep waits one interval. The coordinator
		// is Codex-only, so Claude gets its own immediate startup fetch here;
		// with auto-switch off this one fetch covers both providers.
		startupAccounts := append([]accounts.Account(nil), claudeAccounts...)
		if shouldStartStandaloneUsageFetch(*fetchUsage, credentialBroker != nil, srSwitchInterval) {
			startupAccounts = append(append([]accounts.Account(nil), codexAccounts...), claudeAccounts...)
		}
		if len(startupAccounts) > 0 {
			go func() {
				fetchedScores, successful := fetchScores(activeGenerationCtx, startupAccounts)
				if successful == 0 {
					if activeGenerationCtx.Err() == nil {
						slog.Warn("initial usage score fetch skipped", "reason", "no fresh OAuth usage scores")
					}
					return
				}
				if !publishStartupScores(schedulerRef, fetchedScores, accountGeneration) {
					slog.Debug("initial usage score fetch discarded after account reload")
				}
			}()
		}
		if autoSwitchScoresEnabled {
			go func() {
				if err := ensureStartupScores(activeGenerationCtx, startupScoreConfig{
					Interval:         srSwitchInterval,
					AccountsSnapshot: accountRef.Snapshot,
					RefreshAccounts: func() error {
						loaded, generation, err := accountRef.ReloadSnapshot()
						if err != nil {
							return err
						}
						_, _, revision := accountRef.CredentialSnapshot()
						schedulerRef.AdvanceAccountGenerationWithAccounts(
							generation, revision, proxy.SchedulerAccounts(loaded),
						)
						return nil
					},
					SchedulerRef:     schedulerRef,
					FetchScores:      fetchScores,
					Store:            sharedScoreStore,
					RetryFailedSweep: true,
				}); err != nil && activeGenerationCtx.Err() == nil {
					slog.Error("startup Codex usage scores unavailable", "error", err)
					return
				}
				if activeGenerationCtx.Err() == nil {
					startupScores.ready.Store(true)
				}
			}()
			go runSRAutoSwitch(activeGenerationCtx, srAutoSwitchConfig{
				Interval:             srSwitchInterval,
				AccountsSnapshotFunc: accountRef.Snapshot,
				Sessions:             store,
				SchedulerRef:         schedulerRef,
				Logger:               slog.Default(),
				FetchScores:          fetchScores,
				Lease:                newSRAutoSwitchLease(storepath.StateDir()),
				// SwitchActive stays nil: the daemon never writes
				// ~/.codex/auth.json. The serving Codex store runs with
				// DisableActiveAuthSync and RequireIsolatedOAuth, and a pooled
				// chain exported there is the shared chain that gate refuses.
				// The Claude half still rotates the active profile.
				DelayFirstSweep:    true,
				ScoreSnapshots:     sharedScoreStore,
				ClaudeIdentityOnly: server.IdentityOnlyAccountID,
				PinOnly:            accountRef.PinOnlyAccount,
			})
		}
	} else if srSwitchInterval > 0 && credentialBroker == nil {
		slog.Info("sr auto-switch disabled because usage fetching is disabled", "interval", srSwitchInterval.String())
	}

	// A server with no import credential rejects every `sr add`, and no other
	// signal reports it: ordinary admin reads stay open, health stays green, and
	// the accounts already on disk keep serving traffic. Say it once at startup
	// so the gap is visible when it appears rather than when someone next needs
	// to onboard an account.
	if !*multiTenant && server.AccountImportState() == proxy.AccountImportDisabled {
		slog.Warn(
			"account import is disabled: no admin or account-import credential is configured, so this server rejects every sr add",
			// Not `sr server install`: it rewrites the unit or plist that this
			// fork's deploy scripts write, and those scripts set the token files.
			"fix", "set SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE and SUBROUTER_ADMIN_TOKEN_FILE",
		)
	}

	go server.RunPaceSampler(activeGenerationCtx, paceSampleInterval)
	// PATCHES §90: each pass reads the scores the usage reads already
	// published, so it adds no usage fetch; SUBROUTER_SELF_START_WEEK=0 keeps
	// every pass empty.
	go server.RunSelfStartWeek(activeGenerationCtx, selfStartScanInterval)
	// PATCHES §91.1: each pass reads the counts the last sweep published and
	// only reads the credit list; SUBROUTER_READ_CODEX_RESET_EXPIRY=0 keeps
	// every pass empty.
	go server.RunCodexResetExpiryReader(activeGenerationCtx, codexResetExpiryScanInterval)
	// PATCHES §93.1: the reading moment. Each pass reads the rows the usage
	// reads already published; SUBROUTER_AUTO_RESET=0 keeps every pass empty.
	go server.RunAutoReset(activeGenerationCtx, autoResetScanInterval)
	go server.RunSharedClients(activeGenerationCtx)
	// PATCHES §102.2: after a landed claim whose own read did not read the
	// account's saved resets, each pass reads it again once the provider's
	// hold-off ends. Off with --fetch-usage=false, since it reads usage.
	if *fetchUsage {
		go server.RunClaimFollowUps(activeGenerationCtx, claimFollowUpScanInterval)
	}

	// No upstream idle score refresher (RunUsageScoreRefresher, #378): PATCHES
	// 44.3 took #378's hand-off only. The auto-switch sweep and the usage-status
	// reads keep an idle pool's scores minutes old, and a TTL loop would refresh
	// every account's token and fetch its usage around the clock.

	tenantRegistry := tenant.NewRegistry(storepath.StateDir())

	// Find reset credits worth spending now (see proxy.planResetCreditSpends)
	// and, per --reset-credit-autospend, log them (warn, the default) or
	// redeem them (spend). Off with --fetch-usage=false, since it reads live
	// usage, and whenever tenant routing is active: --multi-tenant, or tenants
	// exist (checked each sweep, so a tenant added later stops it too). An
	// unreadable registry counts as active.
	if *fetchUsage && !*multiTenant {
		tenantRoutingActive := func() bool {
			tenants, err := tenantRegistry.List()
			return err != nil || len(tenants) > 0
		}
		go server.RunResetCreditSpender(activeGenerationCtx, resetCreditAutospend, *resetCreditInterval, tenantRoutingActive)
	}
	multiTenantHandler := &proxy.MultiTenant{
		Base:          server,
		Registry:      tenantRegistry,
		TranscriptDir: *transcriptDir,
		Enabled:       *multiTenant,
		PublicURL:     *publicURL,
	}
	if *stackProjectID != "" {
		stackHTTPClient := &http.Client{Timeout: 15 * time.Second}
		multiTenantHandler.StackVerifier = &stackauth.Verifier{
			APIURL: *stackAPIURL, ProjectID: *stackProjectID,
			HTTPClient: stackHTTPClient,
		}
		multiTenantHandler.StackTeams = &stackauth.Client{
			APIURL: *stackAPIURL, ProjectID: *stackProjectID,
			PublishableClientKey: *stackPublishableClientKey,
			HTTPClient:           stackHTTPClient,
		}
		multiTenantHandler.StackProjectID = *stackProjectID
		multiTenantHandler.StackTenantKeySecret = []byte(*stackTenantKeySecret)
		multiTenantHandler.StackTenantDeleteToken = []byte(*stackTenantDeleteToken)
		cutoff, err := tenantRegistry.EnsureLegacyCredentialCutoff(
			time.Now(),
			*stackLegacyKeyGrace,
		)
		if err != nil {
			return fmt.Errorf("initialize legacy Stack credential cutoff: %w", err)
		}
		multiTenantHandler.StackLegacyKeyCutoff = cutoff
		slog.Info(
			"legacy Stack tenant credentials have a fixed migration cutoff",
			"cutoff", cutoff.Format(time.RFC3339),
		)
	}
	httpServer := &http.Server{
		Addr:    *addr,
		Handler: server.Lifecycle.TrackRequests(multiTenantHandler.Handler(server.Handler())),
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return proxy.ConnContext(proxy.LocalDataConnContext(ctx, conn), conn)
		},
		ConnState:         server.Lifecycle.TrackConnection,
		ReadHeaderTimeout: 10 * time.Second,
		// Bound how long an idle client connection can pin this worker. The
		// supervisor's drain waits for a retired generation's connections to
		// close and never times out, so without this a client that simply holds
		// a keep-alive connection keeps an obsolete worker alive forever: one
		// from 4.5 hours and two upgrades earlier was still serving 64
		// connections on a pool sizing that had since been fixed, so deployed
		// fixes never reached it. Closing a connection that has been idle this
		// long costs a client nothing (it reconnects on its next request, onto
		// the current generation) and never interrupts work in flight, since
		// IdleTimeout only applies between requests.
		IdleTimeout: workerIdleTimeout,
	}

	// The public listener, when configured. Deliberately NOT routed through the
	// inherited-fd ladder listenAndServeHTTP walks: those descriptors belong to
	// the PRIVATE address (supervisor socket or systemd ListenStream), and
	// reusing one here would serve the public mux on the private socket -- the
	// exact inversion this whole phase exists to prevent.
	//
	// Also not wrapped in multiTenantHandler: tenant routing would put /t/<key>/
	// surfaces on the internet, and the rule for this listener is that anything
	// not explicitly public is absent.
	var publicServer *http.Server
	if publicListenAddr := strings.TrimSpace(*publicAddr); publicListenAddr != "" {
		// The public listener needs its OWN refusal. The guards above key on
		// --addr and never see this second listener at all, and
		// localProxyAuthorized returns true UNCONDITIONALLY when no proxy token
		// is configured -- so a box with an unset proxy token would publish an
		// internet-facing endpoint that spends the pool for anyone who finds it.
		//
		// The admin token is deliberately NOT accepted as a substitute here:
		// PublicHandler clears it precisely so the more powerful secret never
		// crosses the public wire, which would be pointless if its presence
		// satisfied this check.
		if err := publicListenerRefusal(publicListenAddr, localProxyToken); err != nil {
			return err
		}
		identity, err := proxy.LoadOrCreateBoxIdentity(filepath.Dir(*sessionPath))
		if err != nil {
			return fmt.Errorf("public listener identity: %w", err)
		}
		publicServer = &http.Server{
			Addr:        publicListenAddr,
			Handler:     server.Lifecycle.TrackRequests(server.PublicHandler()),
			ConnContext: proxy.ConnContext,
			ConnState:   server.Lifecycle.TrackConnection,
			TLSConfig: &tls.Config{
				Certificates: []tls.Certificate{identity.Certificate},
				MinVersion:   tls.VersionTLS12,
			},
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       workerIdleTimeout,
			// No ReadTimeout/WriteTimeout, matching the private server: model
			// responses stream for minutes and a write deadline would cut them.
		}
		// The fingerprint is logged at every start, not only at first
		// generation, because it is what an operator pastes into a peer and the
		// commonest question is "what is this box's pin".
		slog.Info("subrouter public listener",
			"addr", publicListenAddr, "fingerprint", identity.Fingerprint)
		// A supervisor holds the port itself and hands connections over.
		publicListener, err := inheritedListenerNamed(publicListenerFDEnv)
		if err == nil && publicListener == nil {
			publicListener, err = (&net.ListenConfig{Control: setReusePort}).
				Listen(context.Background(), "tcp", publicListenAddr)
		}
		if err != nil {
			return fmt.Errorf("public listener %s: %w", publicListenAddr, err)
		}
		go func() {
			// Certificates come from TLSConfig, so the file arguments are empty.
			if err := publicServer.ServeTLS(publicListener, "", ""); err != nil &&
				!errors.Is(err, http.ErrServerClosed) {
				slog.Error("public listener stopped", "addr", publicListenAddr, "error", err)
			}
		}()
		// Only the backstop for serve returning WITHOUT a signal (a failed
		// private bind, say). On SIGTERM the public server drains with the
		// private one (shutdownOnSignal) before this runs: a Close here was
		// the whole shutdown until PATCHES §38, and it cut every stream in
		// flight on this listener -- the peer and public traffic -- the moment
		// the private side, often idle, finished.
		defer publicServer.Close()
	}

	if upstream != nil {
		slog.Info("subrouter listening", "addr", *addr, "upstream", upstream.String(), "codex_accounts", len(codexAccounts), "claude_accounts", len(claudeAccounts), "cloud_team", cloudConfig.TeamID, "transcripts", *transcriptDir, "transcript_gcs_uri", *transcriptGCSURI)
	} else {
		slog.Info("subrouter listening", "addr", *addr, "codex_upstream", codexUpstream.String(), "api_upstream", apiUpstream.String(), "claude_upstream", claudeUpstream.String(), "codex_accounts", len(codexAccounts), "claude_accounts", len(claudeAccounts), "cloud_team", cloudConfig.TeamID, "transcripts", *transcriptDir, "transcript_gcs_uri", *transcriptGCSURI)
	}
	// The same refusal the --addr proxy-token guard makes, applied to the
	// address actually being served. Under socket activation or the supervisor,
	// this is the only place the two can be compared. There is no admin-token
	// branch, for the reason the --addr guard has none (owner decision 8).
	proxyTokenSet := strings.TrimSpace(localProxyToken) != ""
	guard := func(addr net.Addr) error {
		if !inheritedListenerNeedsToken(addr) {
			return nil
		}
		if !*allowUnauthenticatedProxy && !proxyTokenSet {
			return fmt.Errorf(
				"refusing to serve %s (inherited listener) without a proxy token: every host that can reach it could spend the pooled subscription accounts. Set --proxy-token (or SUBROUTER_PROXY_TOKEN), serve a loopback address, or pass --allow-unauthenticated-proxy",
				addr)
		}
		return nil
	}
	// Soft by design: a socket that cannot open is logged and reported in
	// health, and TCP serves regardless (claude_socket.go).
	claudeSock.startGuarded(httpServer, *localDataSocket, slog.Default())
	defer claudeSock.close()
	// The drain socket (PATCHES section 38.1): drain, resume, drain-status and
	// what `subrouter status` reads, for root and this user on this machine,
	// with no token.
	// Soft like the Claude socket. Deferred, so it answers drain-status through
	// the SIGTERM drain and closes only when serve returns.
	drainSock := startDrainSocket(os.Getenv, server.DrainSocketHandler(drainSocketCaller), slog.Default())
	defer drainSock.close()
	serveErr := listenAndServeWithSignalsAndLocalSocket(httpServer, publicServer, *localDataSocket, server.Lifecycle, *shutdownTimeout, slog.Default(), guard, stopActiveGenerationTasks)
	if err := tokenUsage.Flush(); err != nil {
		slog.Warn("token usage flush at shutdown failed", "error", err)
	}
	// The history's one last write, after the drain; its flush loop writes
	// nothing when it stops. A failure was already logged by the history.
	_ = usageHistory.Close()
	// Transcript events are buffered; write them out once the server has
	// drained so a graceful stop loses nothing.
	if err := errors.Join(server.Transcripts.Close(), multiTenantHandler.CloseTranscripts()); err != nil {
		slog.Error("transcript flush on shutdown failed", "error", err)
	}
	return serveErr
}

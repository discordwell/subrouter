package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/discordwell/subrouter/session"
)

// serveFlags is the command line of serve. A flag that the environment or a secret file can fill holds that value once its
// lane has read it.
type serveFlags struct {
	addr, publicAddr                                               *string
	given, unknown                                                 map[string]string
	shutdownTimeout                                                *time.Duration
	adminToken, accountImportToken, publicRateLimit, sharingPolicy *string
	allowUnauthenticatedProxy, requireSessionLeases                *bool
	tailscaleCLI                                                   *string
	cloudConfigPath, cloudBaseURL, cloudCredentialSource           *string
	sessionPath                                                    *string
	maxBodyBytes                                                   *int64

	// Readings, scores and claims.
	fetchUsage       *bool
	srSwitchInterval time.Duration
	usageScoreTTL    *time.Duration
	autospend        *string
	claims           bool // --reset-credit-autospend spend

	// Where each provider is.
	upstreamRaw, codexUpstreamRaw, apiUpstreamRaw, claudeUpstreamRaw *string
	providerUpstreamsRaw                                             map[string]*string
	openAICompatibleRaw                                              stringList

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

// parser is what serve knows of a command line. It fills w.
func (w *worker) parser() *flag.FlagSet {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	w.addr = flags.String("addr", "127.0.0.1:31415", "the address that the service opens; listen in config.json is the setting")
	// The public listener serves PublicHandler(): provider traffic and liveness.
	// The admin surface is not mounted on it at all, so no gate has to hold for
	// the internet to be unable to reach accounts, drain, the pool writes, tenant
	// CRUD or lease minting. public_admin is the one exception, and the owner's
	// explicit opt-in: admin routes behind named admin tokens only.
	w.publicAddr = flags.String("public-addr", "",
		"the public address that the service opens; public_listen in config.json is the setting")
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
	// Deployments without a public address are unaffected; there is no listener for
	// it to run on.
	w.publicRateLimit = flags.String("public-rate-limit", "enforce",
		"rate limiting on the public listener: off | observe | enforce. "+
			"observe logs what it would have refused and refuses nothing")
	w.sharingPolicy = flags.String("sharing-policy", "observe",
		"machine-sharing policy: off | observe | enforce. observe records and logs decisions without refusing anything; "+
			"enforce refuses a route when an account has reached its machine cap or is held by another machine")
	w.upstreamRaw = flags.String("upstream", "", "force one upstream base URL for all accounts")
	w.codexUpstreamRaw = flags.String("codex-upstream", "https://chatgpt.com/backend-api/codex", "Codex subscription upstream base URL")
	w.apiUpstreamRaw = flags.String("api-upstream", "https://api.openai.com", "OpenAI API-key upstream base URL")
	w.claudeUpstreamRaw = flags.String("claude-upstream", "https://api.anthropic.com", "Claude subscription upstream base URL")
	w.providerUpstreamsRaw = providerFlags(flags)
	flags.Var(&w.openAICompatibleRaw, "openai-compatible", "declare an OpenAI-compatible provider as name=BASE_URL (repeatable); aliases may follow the name as name|alias=BASE_URL")
	w.sessionPath = flags.String("sessions", session.DefaultStorePath(), "session assignment store")
	w.transcriptDir = flags.String("transcripts", "", "directory for raw Subrouter transcript JSONL files")
	w.transcriptGCSURI = flags.String("transcript-gcs-uri", "", "copy the files of --transcripts to this gs://bucket/prefix, on a machine of Google's")
	w.transcriptGCSSyncInterval = flags.Duration("transcript-gcs-sync-interval", 5*time.Minute, "how often the files of --transcripts are copied to the clouds that are set; 0 never")
	w.transcriptGCSSyncTimeout = flags.Duration("transcript-gcs-sync-timeout", 30*time.Minute, "the longest that one pass of those copies takes; the next goes on where it stopped")
	w.transcriptLocalRetention = flags.Duration("transcript-local-retention", 0, "delete a file of --transcripts that is older than this once every cloud that is set has all of it; 0 never")
	w.transcriptMaxLocalBytesRaw = flags.String("transcript-max-local-bytes", "0", "delete the oldest files of --transcripts that every cloud has while the folder is larger than this; supports KiB/MiB/GiB suffixes; 0 never")
	w.transcriptAzureRate = flags.String("transcript-azure-max-bytes-per-second", "2MiB", "cap on Azure transcript upload throughput; supports KiB/MiB/GiB suffixes; 0 disables the cap")
	w.transcriptStoreURL = flags.String("transcript-azure-container-url", "", "stream transcripts straight to this Azure blob container (https://<account>.blob.core.windows.net/<container>), with no local files; credential from SUBROUTER_TRANSCRIPT_AZURE_SAS_FILE (create+write SAS) or SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE; defaults to SUBROUTER_TRANSCRIPT_AZURE_CONTAINER_URL")
	w.transcriptHost = flags.String("transcript-host", "", "host name recorded in transcript blob names and index rows; default the machine host name")
	w.transcriptSegmentAge = flags.Duration("transcript-segment-max-age", time.Hour, "commit a session's transcript segment at this age")
	w.transcriptSegmentIdle = flags.Duration("transcript-segment-idle", 15*time.Minute, "commit a session's transcript segment after this long without events")
	w.transcriptIndexFlush = flags.Duration("transcript-index-flush", 10*time.Minute, "write transcript index rows this often")
	w.transcriptAzureURL = flags.String("transcript-azure-url", "", "copy the files of --transcripts to this Azure blob container (https://<account>.blob.core.windows.net/<container>[/<prefix>]); defaults to SUBROUTER_TRANSCRIPT_AZURE_URL")
	w.srSwitchInterval = defaultSRSwitchInterval
	flags.DurationVar(&w.srSwitchInterval, "sr-switch-interval", defaultSRSwitchInterval, "interval for refreshing OAuth usage scores used by routing and rotating the active Claude profile; non-positive disables scheduled refresh")
	flags.DurationVar(&w.srSwitchInterval, "cx-switch-interval", defaultSRSwitchInterval, "the older name of --sr-switch-interval")
	w.usageScoreTTL = flags.Duration("usage-score-ttl", 30*time.Second, "maximum age for usage scores before account selection refreshes them; 0 disables")
	w.shutdownTimeout = flags.Duration("shutdown-timeout", 10*time.Minute, "maximum time to drain in-flight proxy requests after SIGTERM/SIGINT")
	w.adminToken = flags.String("admin-token", "", "a server of tenants: its administrator's token; defaults to SUBROUTER_ADMIN_TOKEN")
	w.allowUnauthenticatedProxy = flags.Bool("allow-unauthenticated-proxy", false, "serve the PROXY to REMOTE callers without any proxy token; they spend the pool's subscription credentials with no credential of their own")
	w.accountImportToken = flags.String("account-import-token", "", "a server of tenants: the token limited to account import; defaults to SUBROUTER_ACCOUNT_IMPORT_TOKEN")
	w.tailscaleCLI = flags.String("tailscale-cli", "", "path to the tailscale CLI used for peer identity")
	w.requireSessionLeases = flags.Bool("require-session-leases", false, "reject proxy requests without a valid session lease; defaults to SUBROUTER_REQUIRE_SESSION_LEASES")
	w.maxBodyBytes = flags.Int64("max-body-bytes", 1<<20, "max JSON request body bytes to inspect for session IDs")
	w.fetchUsage = flags.Bool("fetch-usage", true, "fetch Codex usage on startup for account selection")
	w.multiTenant = flags.Bool("multi-tenant", false, "a server of tenants: it takes the shared tokens of the environment (SUBROUTER_ADMIN_TOKEN, SUBROUTER_ACCOUNT_IMPORT_TOKEN, SUBROUTER_PROXY_TOKEN), and callers on this machine show a token before the first tenant exists too. Tenants need no flag: sr tenant create makes one")
	w.publicURL = flags.String("public-url", "", "the address by which other people reach this server, through a relay that speaks TLS; it goes into the answers to hosted tenants, and callers on this machine show a token; defaults to SUBROUTER_PUBLIC_URL")
	w.stackAPIURL = flags.String("stack-api-url", "", "Stack Auth API base URL; defaults to SUBROUTER_STACK_API_URL")
	w.stackProjectID = flags.String("stack-project-id", "", "Stack Auth project ID enabling hosted login; defaults to SUBROUTER_STACK_PROJECT_ID")
	w.stackPublishableClientKey = flags.String("stack-publishable-client-key", "", "Stack Auth publishable client key; defaults to SUBROUTER_STACK_PUBLISHABLE_CLIENT_KEY")
	w.stackTenantKeySecret = flags.String("stack-tenant-key-secret", "", "local-development override for stable Stack-team tenant keys; deployments use SUBROUTER_STACK_TENANT_KEY_SECRET")
	w.stackTenantDeleteToken = flags.String("stack-tenant-delete-token", "", "trusted cmux.com token required for hosted tenant exchange and deletion; deployments use SUBROUTER_STACK_TENANT_DELETE_TOKEN")
	w.stackLegacyKeyGrace = flags.Duration("stack-legacy-key-grace", 0, "for so long from the first start with it, 90 days at most, a key that a Stack team got before such keys named their rights opens everything of its team; without it such a key opens nothing")
	w.bedrockEnable = flags.Bool("bedrock", false, "enable the /bedrock/* AWS SigV4 signing gateway for Claude Code Bedrock mode")
	w.bedrockRegion = flags.String("bedrock-region", "us-east-1", "comma-separated AWS regions for the Bedrock signing gateway")
	w.bedrockGatewayToken = flags.String("bedrock-gateway-token", "", "optional bearer token clients must present to the Bedrock gateway; defaults to SUBROUTER_BEDROCK_GATEWAY_TOKEN")
	w.bedrockProfiles = flags.String("bedrock-profiles", "", "comma-separated AWS profiles for the Bedrock gateway; defaults to SUBROUTER_BEDROCK_PROFILES or discovered awN profiles")
	w.bedrockAutoBump = flags.Bool("bedrock-autobump", false, "request a Service Quotas increase (2x, deduped) when Bedrock throttles Fable/Opus")
	w.fableBedrockPrimary = flags.Bool("fable-bedrock-primary", false, "route Claude Fable to Bedrock first (before the subscription pool); defaults to SUBROUTER_FABLE_BEDROCK_PRIMARY")
	w.cloudConfigPath = flags.String("cloud-config", "", "cmux.com team credential config; defaults to ~/.config/subrouter/cloud.json")
	w.cloudBaseURL = flags.String("cloud-base-url", "", "override the cmux.com API origin loaded from the cloud config")
	w.cloudCredentialSource = flags.String("cloud-credential-source", "", "override the credential source loaded from the cloud config: team, local, or legacy")
	w.autospend = flags.String("reset-credit-autospend", "off", "upstream's option: spend uses Codex's saved resets by itself while config.json does not say claim_resets, which is about Claude's too; warn and off do not")
	return flags
}

// readFlags reads the command line, and which of the flags were given. A service manager starts a daemon that ends over its command
// line again for ever, so there it runs without what it does not know. A person at a terminal is told of the slip.
func (w *worker) readFlags(args []string) error {
	flags := w.parser()
	known, unknown := splitWords(args, flags)
	if w.unknown = unknown; !term.IsTerminal(int(os.Stdin.Fd())) || len(w.notKnown()) == 0 { // or it knows what became of each
		args = nil
		for _, flag := range known {
			args = append(args, flag.words...)
		}
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	switch mode := strings.ToLower(strings.TrimSpace(*w.autospend)); mode {
	case "off", "warn", "spend":
		w.claims = mode == "spend"
	default:
		return errors.New("--reset-credit-autospend is off, warn or spend")
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("%q belongs to no flag. A switch takes its value with =, as in --fetch-usage=false", flags.Arg(0))
	}
	w.given = map[string]string{}
	flags.Visit(func(f *flag.Flag) { w.given[f.Name] = f.Value.String() })
	return nil
}

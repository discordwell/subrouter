package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	baseaccount "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentgrok "github.com/discordwell/subrouter/internal/agents/grok"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/mattn/go-runewidth"
	"golang.org/x/term"
)

const (
	ansiReset    = "\x1b[0m"
	ansiBold     = "\x1b[1m"
	ansiDim      = "\x1b[2m"
	ansiGreen    = "\x1b[32m"
	ansiYellow   = "\x1b[33m"
	ansiRed      = "\x1b[31m"
	ansiCyan     = "\x1b[36m"
	ansiMagenta  = "\x1b[35m"
	ansiWhite    = "\x1b[37m"
	ansiBGGreen  = "\x1b[42m"
	ansiBGYellow = "\x1b[43m"
	ansiBGRed    = "\x1b[41m"
	ansiBGGray   = "\x1b[100m"
	ansiBGRowAlt = "\x1b[48;5;236m"
)

const srHelp = `sr - Manage Subrouter accounts

Usage:
  sr                    Show usage across all configured providers
                           Local accounts first, then each server its daemon reaches
  sr <provider> <verb>  Provider first always works: sr claude add, sr codex add
  sr add                Ask whether to add Codex or Claude
  sr add codex [<email>] [--device-auth]
                        The same as sr codex add
  sr add claude <name>  Add a Claude profile from a 1-year setup token (same as
                        sr claude add <name>): no refresh token, nothing rotates
                        With a selected server the token is also copied there
  sr addr claude [<name>]
                        Add a Claude profile with the browser OAuth login: a
                        refresh token, name inferred from the email (same as
                        sr claude addr / sr claude login). It stays on this
                        machine; a refresh token held in two places dies
                        When exactly one server holds that name, it MOVES there
  sr claude move <name> [<server>]
                        MOVE a Claude profile to a server: upload, confirm the
                        server can use it, then remove the local copy;
                        --cancel [--force] keeps one whose move did not finish
  sr claude rename <old> <new>
                        Re-label a local Claude profile
  sr claude remove <name> --server <server>
                        Remove a Claude account from a server
  sr add grok           Add a Grok subscription to the local pool
  sr add-key            Add an API key account for Codex
  sr add-key --provider <name>
                        Add an API key account for another provider
                        (kimi, zai, openrouter, deepseek, together, fireworks,
                        opencode-zen, grok, qwen, qwen-token,
                        qwen-anthropic, claude)
  sr key-credit         List Claude API-key credit grants (remaining, expiry, pace)
  sr key-credit set <label> --amount 200 --expires YYYY-MM-DD [--spent N]
  sr g [email]          Switch active account and restart Codex.app
  sr gui [email]        Switch active account and restart Codex.app
  sr gui-switch [email] Switch active account and restart Codex.app
  sr status [--json]    Show usage across all configured providers (non-interactive)
  sr status <account>   Show one account: its saved resets, its tokens by kind
                        and what they would cost, and its cache rebuilds
  sr plot               Chart 7-day burn pace per provider, with its ceiling
                        and the unspent accounts expiring soonest
  sr agent claude|codex -m MODEL -e EFFORT -f BRIEF.md
                        Start another agent through the pool and print its answer
                        as JSON. sr agent help has the options
  sr agent resume|wait|stop <ID>
                        Go on with an agent, wait for it, or stop it
  sr agent list         List the last 20
  sr recover list [--json] [--query TEXT] [--limit N]
                        Find interrupted local Claude sessions and task artifacts
  sr recover show --session ID [--json]
  sr recover prompt --session ID [--task ID]
  sr sessions [--all] [--json]
                        List pooled Claude/Codex sessions, the account serving each
                        one now with its 5h/weekly limits, and past account switches
                        (alias: sr whoami)
  sr qwen login [--console-account <email-or-label>] <account>
                        Authorize live Lite/Pro and quota status for one Token Plan
  sr qwen [args]        Run Qwen Code through the selected Token Plan pool
  sr qwen --account [account] [-- args]
                        Run pinned to one Qwen account with no account failover
  sr qwen proxy [args]  Explicit launcher alias for sr qwen
  sr kimi login <label> Add an isolated Kimi subscription account
  sr kimi [args]        Run Kimi Code through the selected Kimi pool
  sr kimi --account [account] [-- args]
                        Run pinned to one Kimi account with no account failover
  sr kimi proxy [args]  Explicit launcher alias for sr kimi
  sr kimi list          List Kimi CLI and managed subscription accounts
  sr kimi remove <label>
                        Remove one managed Kimi subscription account
  sr claude reset <name|email>
                        Claim a Claude account's one saved usage-limit reset
                        now, through the daemon that holds it (same as
                        sr reset claude <name|email>). It asks first only when
                        the week has more than 10% left or rolls within a day
  sr reset [email]      Redeem a rate-limit reset credit (pick best, or --all)
                        The older Codex spelling, verb first, with its smart pick
  sr errors [--provider claude|codex] [--since 1h] [--account ID] [--json]
                        Show recent upstream errors and every account's quota at the newest one
  sr daemon bind-state <absolute-state-dir>
                        Bind loopback CLI relays to an isolated supervised daemon store
  sr daemon unbind-state
                        Remove the loopback serving-store binding
  sr az status          Show whether the Azure Codex fallback is armed
  sr az test [model]    Prove the Azure route with one forced request
  sr az codex [args]    Run Codex exclusively on Azure (alias: sr azure codex)
  sr oai codex [args]   Run Codex with OpenAI API keys (alias: sr openai codex)

` + srCodexAccountsHelp + `
Getting started:
  sr login              Authenticate with cmux.com through Stack Auth
                        Use --hosted-url for a staging public origin
  sr add codex          Add a Codex account to hosted cmux
  sr add claude         Add a Claude account to hosted cmux
  sr logout             Revoke this machine's cmux.com session
  sr remote -v          List local, cmux hosted, and self-hosted remotes
  sr remote use local   Route agents through this computer
  sr remote use cmux    Route agents through hosted cmux
  sr remote add <name> <url>
                        Add a self-hosted Subrouter
  sr remote use <name>  Route agents through a self-hosted Subrouter

Advanced setup:
  sr setup              Install the local daemon and verify it
  sr setup --storage local
                        Install the daemon with credentials kept on this machine
  sr storage            Show the active credential source
  sr storage hosted     Use credentials hosted for the selected Stack team
  sr storage local      Keep and use credentials only on this machine
  sr storage legacy     Use the selected legacy remote Subrouter server
  sr team list          List available Stack teams
  sr team use <team>    Select the team whose accounts this machine uses
  sr account list       List credentials shared with the selected team
  sr account import --only <label>
                        Copy one local credential for a canary
  sr account import --all
                        Copy every local Codex, Claude, and API-key account
  sr account repair <id>
                        Replace a broken shared credential in place
  sr doctor             Diagnose login, team, daemon, and credential access
  sr cleanup            Remove the local daemon (--yes to apply, --purge for credentials)
  sr version            Print build version, commit, and build date

Running agents:
  sr codex [args]       Run codex through Subrouter
  sr codex --account [ACCOUNT] [-- args]
                        Pin one Codex account (no failover); omit ACCOUNT for a picker
                        showing each account's health and usage
  sr claude             Pick a preferred account, then run pooled with failover
  sr claude proxy [options] [args...]
                        Run pooled using the server's current recommendation
  sr claude proxy --account [profile]
                        Run pinned to one Claude profile with no account failover
  sr kimi [args]        Run Kimi Code through Subrouter (plain kimi stays direct)
  sr qwen [args]        Run Qwen Code through Subrouter (plain qwen stays direct)
  sr <kimi|qwen> --account [account] [-- args]
                        Pin this process with no account failover
  sr kimi proxy [args]  Explicit launcher alias for sr kimi
  sr qwen proxy [args]  Explicit launcher alias for sr qwen

  sr server             Legacy form of sr remote
  sr server add <name> --url <url> [--default]
  sr server use <name|local> [--no-codex-config]
  sr server rename <old> <new>
  sr server install <name>
  sr server login <name> [--device-auth]
  sr server sync <name> [--device-auth] [--yes]

  sr peer add <name> --url <url> --token-file <path|-> [--fingerprint <sha256>] [--wake-command <cmd>]
                        Spend another daemon's pool from this one; the running daemon picks it up
  sr peer remove <name>
  sr peer list

  sr tenant create <name> [--server <name>]
  sr tenant list [--server <name>]
  sr tenant key create <tenant> [--server <name>]
  sr tenant key revoke <tenant> <key-prefix> [--server <name>]

  sr admin-keys         List stored OpenAI admin keys
  sr add-admin-key      Add an sk-admin-* key
  sr remove-admin-key <label>
  sr attach-project <api-key-label> [--project-id <id-or-name>]

  sr claude             Interactively launch pooled Claude through Subrouter
  sr claude-aws [--model fable] [claude args...]
                        Launch Claude Code on AWS Bedrock via the server (Fable 5)
  sr claude-direct [claude args...]
                        Launch Claude Code directly on Anthropic (bypass subrouter)
  sr spend              Show AWS Bedrock spend tracked by the server

These account commands also work at top level as subrouter <command> and sr <command>.
The subrouter cx <command> form is kept as a compatibility alias.
`

// srCodexAccountsHelp is the Codex accounts section of both help texts,
// srHelp and usageText. It is written for sr, so a help line names `sr codex
// …` as ops/skills's check reads it, and helpForProgram lays it out for the
// program typed.
const srCodexAccountsHelp = `Codex accounts:
  sr codex add [<email>] [--device-auth]
                        Sign an account in to the pool with a browser login of
                        its own (--device-auth: with a device code). The email
                        pins who must sign in; --email <email> is the same.
                        Your own ~/.codex is not touched
                        With a selected server the account is added there
  sr codex list [--ids] List the stored accounts and API keys; --ids adds
                        exact identifiers
  sr codex status [--json]
                        Show every provider's usage, as sr status does
  sr codex remove <account>
                        Remove one account or API key, named in full
  sr codex switch [<email>]
                        Make a pool account your own Codex login (~/.codex).
                        If the pool was serving the account's login, it no
                        longer does; an API key keeps serving. With no email
                        it shows the accounts and asks which
  sr codex pick         Switch to the recommended account, as switch does;
                        fails if none has quota
  sr codex import       Store your own ~/.codex login as an account; the pool
                        does not serve it
  sr codex reset <name|email>
                        Redeem one account's saved reset credit now (same as
                        sr reset codex <name|email>). It asks first when the
                        week has more than 10% left or rolls within a day
  sr codex first [<name|email>] [--until roll|empty|TIME] [--off]
                        New chats go to this account before all others, until
                        its week rolls, it is empty, or a time (18:00, 3h).
                        Without a name: what is on
  sr codex trace <email>
                        Show an account's OAuth refresh breadcrumbs
  sr codex usage [days] Refresh and show API-key spend
  sr codex isolation-check [--json] [--retiring-state-dir PATH] [--allow-shared-active ACCOUNT]...
                        Name each account the daemon will not serve, and why;
                        changes nothing
  sr codex migrate-isolation [--device-auth]
                        Sign each of those accounts in again, one login at a
                        time
  sr codex attest-legacy [--state-dir PATH] [--dry-run] [--only ACCOUNT]...
                        Without a browser, prove that accounts stored before
                        isolated logins are isolated: refresh each once and
                        require its refresh token to rotate
  sr codex enroll-isolated --retiring-state-dir PATH [--device-auth] [--only ACCOUNT]...
                        For a cutover: sign each account of the retiring store
                        in again, into this state directory. With --only, just
                        those, to validate; such a store cannot go live
  sr codex login|logout The Codex CLI's own login and logout, on your ~/.codex,
                        never the pool. Any other word after sr codex starts Codex
  sr list|status|remove|switch|pick|import|trace|usage
                        The same commands without the word codex
`

// srCompletionHelp is usageText's line for `completion`, which
// programCommandWords offers because the help names it. srHelp, which `cx
// --help` prints, leaves it out: cx does not dispatch completion.
const srCompletionHelp = `  sr completion zsh|bash
                        Print a tab-completion script for zsh or bash
`

// srRunner deliberately has no useServingAPI switch. Upstream (977e933, #293)
// routes add/list/status/remove over HTTP to a separate serving store and
// starts the local daemon to do it; this fork's daemon and CLI share one
// ~/.subrouter, and that routing re-created the box-only `sr status` view that
// PATCHES.md 19 removed. The serving-store topology is not adopted here.
type srRunner struct {
	program                     string
	store                       accounts.CodexStore
	in                          io.Reader
	out                         io.Writer
	errOut                      io.Writer
	client                      *http.Client
	cmd                         srCommandRunner
	grok                        srGrokStore
	withCodexRefreshPublication func(context.Context, string, func(func() error) error) error
	// adminReach remembers, for one command, the servers.json entries whose
	// private URL was out of reach (PATCHES §43.2). run sets it.
	adminReach *serverAdminReach
	// credentialUploadPublicOnly sends a credential upload's whole
	// conversation with the server -- the account-import preflight, the POST
	// that carries the credential, and a Claude move's usage-status check --
	// to the entry's public admin path only (serverAdminCall.publicOnly).
	// pushClaudeProfileTo, moveClaudeProfileTo and serverLoginOne (a Codex
	// login) set it on their own copies of the runner for an unpinned
	// plaintext entry (PATCHES §51).
	credentialUploadPublicOnly bool
	// credentialUploadDated sends a Claude login only with its end date: a
	// server that keeps none then refuses it, and nothing is installed
	// (loginOnServer, PATCHES §161).
	credentialUploadDated bool
	// signedInNow is a move of a login that a browser sign-in has just made
	// (settleClaudeOAuthAdd). It is newer than any that a server holds, so it
	// is compared with none (compareFirstMove, PATCHES §162).
	signedInNow bool
	// sessionLaunchID names this pooled launch in the local session ledger
	// (see sr_session_ledger.go). Empty when the launch is not recorded.
	sessionLaunchID string
	// cloudLoginPollInterval spaces cmux.com approval polls. Zero uses
	// srCloudLoginPollInterval; tests shorten it.
	cloudLoginPollInterval time.Duration
}

type srGrokStore interface {
	Authorize(context.Context, *http.Client, io.Writer) (agentgrok.CredentialInfo, error)
	SaveCredential(agentgrok.CredentialInfo) (baseaccount.Account, error)
	RemoveCredential() (baseaccount.Account, bool, error)
	ListAccounts(context.Context) ([]baseaccount.Account, error)
	RefreshAccount(context.Context, *http.Client, baseaccount.Account) (baseaccount.Account, error)
}

type srSwitchOptions struct {
	restartCodexGUI bool
}

type srUsageRow struct {
	// providerHealth is the key's validation state. Local status deliberately
	// reports "not checked" when it does not know the daemon's configured
	// upstream; it must not send a possibly gateway-specific key to a vendor
	// default merely to populate this field.
	providerHealth string
	authChecked    bool
	authValid      bool
	// providerModels counts the models the key is entitled to, from that same
	// probe. Negative means unknown.
	providerModels    int
	providerEndpoints []string
	keyFingerprint    string
	assignedSessions  int
	sessionsKnown     bool
	// email retains the saved selector; displayAccount is the human account name.
	email string
	// loginEmail is the account's login email: a local Codex record's, whose
	// displayAccount may carry a workspace, or a server's when it reports one;
	// email may instead hold a stable ID or profile name.
	loginEmail string
	first      *proxy.First
	// budget is the daemon's word on new chats, nil when it was not asked.
	budget *proxy.BudgetedEntry
	// accountID is the server's routing ID for the row, when known.
	accountID          string
	active             bool
	planType           string
	quotaStatus        string
	accountIdentity    string
	displayAccount     string
	showShortWindow    bool
	showLongWindow     bool
	quotaUsageKnown    bool
	usageFetchedAt     time.Time
	windows            []accounts.UsageWindow
	credits            *accounts.CreditsInfo
	complimentaryReset *accounts.ComplimentaryResetInfo
	extraUsage         *accounts.ExtraUsageInfo
	// resets is the daemon's list of every saved reset the account holds
	// (PATCHES §91).
	resets []accounts.HeldReset
	// lastClaim and tokenomics are for the page of the account alone: the last
	// decision on claiming one of its resets, and what it spent.
	lastClaim  *proxy.AutoResetDecision
	tokenomics proxy.AccountTokenomics
	// resetsFromClaim marks complimentaryReset as known from the account's
	// last landed claim, not from a reading (the daemon's resets_from_claim,
	// PATCHES §102): the Resets cell ends in "^".
	resetsFromClaim bool
	// costTier and costTierRank are the server's Claude cost tier for this
	// account (see proxy.ClaudeCostOrder); empty when the server predates it.
	costTier              string
	costTierRank          int
	creditsExhaustedUntil time.Time
	// credit is a Claude API key's grant state; revokedSince marks a Claude
	// OAuth credential Anthropic revoked.
	credit *proxy.ClaudeCreditStatus
	// verdict is the router's own answer to a new session on the account
	// (normalized.new_session, PATCHES §31); nil is no verdict, never
	// "ineligible". The Status cell reads it (§113).
	verdict *selectacct.NewSessionVerdict
	// headroom is the share the daemon counts as left on the tightest meter, 0
	// to 1, or that of the row's own meters when it gives no such figure.
	headroom float64
	// stale is a row whose figures are not a present reading: the daemon's
	// latest read failed or its sweep was cut, and these are its last good ones.
	stale        bool
	revokedSince time.Time
	// revokedKind is the server's death kind: "revoked" or
	// "org_oauth_disallowed".
	revokedKind      string
	loginEndsAt      time.Time
	apiKeySpend      *accounts.APIKeyUsageSnapshot
	usageThrottled   bool
	err              error
	gtoRecommended   bool
	cooked           bool
	cookedReason     string
	tempCooked       bool
	tempCookedReason string
	authMode         accounts.AuthMode
	provider         accounts.Provider
	// claudeProfile names the profile of a row of this machine, and
	// serverClaudeProfile that of a server's row, for the command in the row's
	// repair hint (claudeUsageRowRepair): the status's ID, never the email the
	// row displays, which for an OAuth profile is its oauthAccount address and
	// names no profile at all.
	// hostedAccount marks a row of hosted cmux storage, whose accounts are
	// added only through that storage.
	claudeProfile       string
	serverClaudeProfile string
	hostedAccount       bool
	// fromServer marks a server's row. This machine's rows are repaired here.
	fromServer bool
	// serving is the holding daemon's word on whether it serves a Codex record,
	// nil when it says nothing, and servingRefusal why it does not.
	serving        *bool
	servingRefusal accounts.CodexServingRefusal
}

func cxAlias(args []string) error {
	return srForProgram("cx", args)
}

func srForProgram(program string, args []string) error {
	store := codexStoreForCommand(args)
	runner := srRunner{
		program: program,
		store:   store,
		in:      os.Stdin,
		out:     os.Stdout,
		errOut:  os.Stderr,
		client:  &http.Client{Timeout: 120 * time.Second},
	}
	return runner.run(context.Background(), args)
}

func codexStoreForCommand(args []string) accounts.CodexStore {
	if isCodexIsolatedEnrollmentCommand(args) {
		return rawCodexStoreForStateRoot(storepath.StateDir())
	}
	if isCodexIsolationCheckCommand(args) {
		return accounts.DefaultCodexStoreForReadOnlyInspection()
	}
	return accounts.DefaultCodexStore()
}

// helpText is srHelp with the gated commands removed when this machine holds no
// key. srHelp itself stays whole so the constant keeps describing the build's
// full capability; what a locked machine may not do is see it.
func (r srRunner) helpText() string {
	if remoteUnlocked() {
		return srHelp
	}
	return stripRemoteHelp(srHelp, "sr")
}

// normalizeProviderAddArgs is upstream's (c0af43c): provider-first `add`
// folds into the verb-first form. foldAccountGrammar folds this and the
// fork's other spellings; this stays, unwired, so upstream edits to it merge.
func normalizeProviderAddArgs(args []string) []string {
	if len(args) >= 2 && args[1] == "add" && (args[0] == "codex" || args[0] == "claude") {
		return append([]string{"add", args[0]}, args[2:]...)
	}
	return args
}

func (r srRunner) run(ctx context.Context, args []string) error {
	if r.adminReach == nil {
		r.adminReach = &serverAdminReach{}
	}
	// runForProgram has folded already; `cx` reaches here without it. The fold
	// is idempotent.
	args, err := foldAccountGrammar(r.programOrSubrouter(), args)
	if err != nil {
		return err
	}
	args = onlyExplain(args)
	// Bare sr prints the status table, so `sr --json` is the machine-readable
	// form of that same view: `sr status --json` (upstream #499).
	if len(args) == 1 && args[0] == "--json" {
		args = []string{"status", "--json"}
	}
	// One guard for every gated command, placed above both switches -- the
	// recovery switch below handles login/logout/storage, so a guard inside the
	// main switch alone would leave those three reachable. `subrouter <cmd>` and
	// `cx <cmd>` funnel here too (main.go directSRCommands), so this is the only
	// dispatch gate the CLI needs.
	if len(args) > 0 && !remoteUnlocked() && isRemoteCommand(args[0]) {
		return unknownRemoteCommandError(args[0])
	}
	// The other one-guard-for-everything (PATCHES §47): a shell whose macOS
	// login session has ended may run only what srVerbAllowedInEndedSession
	// names. After the remote gate, so a keyless machine still answers a gated
	// verb as a typo and names nothing remote.
	if err := refuseInUnusableLoginSession(r.programOrSubrouter(), args, srVerbAllowedInEndedSession); err != nil {
		return err
	}
	// A spelling the 2026-09 grammar pass retired gets one line naming its
	// replacement -- before the credential-source routing below, which would
	// otherwise hand an unrecognised verb to the remote-account switch.
	if err := r.retiredSpelling(args); err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "addr" {
		return fmt.Errorf("usage: %s addr claude [<name>] -- addr is the Claude browser OAuth login "+
			"(a Codex account is '%s codex add <email>')", r.programOrSubrouter(), r.programOrSubrouter())
	}
	// Keep recovery commands available when cloud.json is malformed. Login can
	// replace it after a successful device flow, while help, doctor, and cleanup
	// need no valid cloud state to explain or remove the broken installation.
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "--help":
			fmt.Fprint(r.out, r.helpText())
			return nil
		case "login":
			return r.cloudLogin(ctx, args[1:])
		case "logout":
			return r.logout(ctx, args[1:])
		case "storage":
			return r.cloudStorage(args[1:])
		case "setup":
			return r.cloudSetup(ctx, args[1:])
		case "cleanup":
			return runCleanup(r.store, args[1:], r.out)
		case "doctor":
			return runDoctor(ctx, r.store, r.out)
		case "add":
			// `sr codex add --help`, as the fold spells it: the usage line,
			// before any storage below can take the add to a login.
			if len(args) == 3 && args[1] == "codex" && (args[2] == "--help" || args[2] == "-h") {
				fmt.Fprintln(r.out, codexAddUsage(r.programOrSubrouter()))
				return nil
			}
		case "codex":
			if isCodexAccountCommand(args) {
				return r.codexAccount(ctx, args[1:])
			}
			// The rest is the launcher, as it is for `sr codex` in
			// runForProgram, which `cx` never passes through.
			return codexLauncher(r.programOrSubrouter(), args)
		case "kimi":
			if len(args) > 1 && (args[1] == "help" || args[1] == "-h" || args[1] == "--help") {
				return r.kimiCommand(ctx, args[1:])
			}
			if !isKimiManagementCommand(args[1:]) {
				launchArgs := args[1:]
				if len(launchArgs) > 0 && launchArgs[0] == "proxy" {
					launchArgs = launchArgs[1:]
				}
				return r.launchKimiProxy(ctx, launchArgs)
			}
		case "qwen":
			if len(args) > 1 && (args[1] == "help" || args[1] == "-h" || args[1] == "--help") {
				return r.qwen(ctx, args[1:])
			}
			if !isQwenManagementCommand(args[1:]) {
				launchArgs := args[1:]
				if len(launchArgs) > 0 && launchArgs[0] == "proxy" {
					launchArgs = launchArgs[1:]
				}
				return r.launchQwenProxy(ctx, launchArgs)
			}
		}
	}
	if len(args) == 0 {
		return r.defaultInteractive(ctx, srSwitchOptions{})
	}
	if args[0] == "key-credit" || args[0] == "key-credits" {
		return r.keyCredit(ctx, args[1:])
	}
	var source broker.CredentialSource
	// A named server in the environment is an explicit, one-command target.
	// Honor it before the persisted credential source so wrappers such as
	// `SUBROUTER_CODEX_SERVER=gcp-staging sr add` upload directly to that
	// server even when this machine normally uses the team vault.
	// Upstream's explicitServerTarget resolver (SUBROUTER_SERVER first, #380)
	// is not taken: PATCHES 29.5 keeps SUBROUTER_CODEX_SERVER as the one
	// spelling, and selectedRemoteServer and the PATCHES 17 gate untouched.
	if target := strings.TrimSpace(os.Getenv("SUBROUTER_CODEX_SERVER")); target != "" && shouldRouteSRCommand(args[0]) {
		if strings.EqualFold(target, "local") {
			source = broker.CredentialSourceLocal
		} else if handled, err := r.runSelectedRemoteAccountCommand(ctx, args); handled {
			return err
		}
	} else if strings.EqualFold(target, "local") && args[0] == "status" {
		// status is never routed (it renders this machine and every server),
		// but an explicit local override must still keep it off team or hosted
		// storage's own view, as it does bare sr (defaultInteractive) and
		// argless sr switch -- upstream #397's rule, in this fork's spelling.
		// A named server is not honoured here: status already shows it.
		source = broker.CredentialSourceLocal
	}
	if source == "" {
		config, err := cloudModeConfig()
		if err != nil {
			return fmt.Errorf("load credential storage: %w", err)
		}
		source = config.EffectiveCredentialSource()
	}
	if source == broker.CredentialSourceTeam || source == broker.CredentialSourceHosted {
		if handled, err := r.runTeamCredentialCommand(ctx, args); handled {
			return err
		}
	}
	// Upstream's `&& !explicitLocalStateAuthority()` (977e933) is not taken
	// here: it belongs to the skipped serving-store routing, and SUBROUTER_STATE_DIR
	// is this fork's isolation knob (tests, docker) -- it must not
	// silently turn a keyed Legacy machine's `sr add` into a local add.
	if source == broker.CredentialSourceLegacy && shouldRouteSRCommand(args[0]) {
		if handled, err := r.runSelectedRemoteAccountCommand(ctx, args); handled {
			return err
		}
	}
	switch args[0] {
	case "add":
		return r.addProvider(ctx, args[1:])
	case "logout":
		return r.logout(ctx, args[1:])
	case "team":
		return r.cloudTeam(ctx, args[1:])
	case "account", "accounts":
		return r.cloudAccount(ctx, args[1:])
	case "storage":
		return r.cloudStorage(args[1:])
	case "add-key", "add-api-key":
		return r.addKey(ctx, args[1:])
	case "import":
		return r.importActive(ctx)
	case "list", "ls":
		return r.list(args[1:])
	case "switch", "use":
		selector, opts, err := parseSRSwitchArgs(args[1:], srSwitchOptions{})
		if err != nil {
			return err
		}
		if selector == "" {
			return r.defaultInteractive(ctx, opts)
		}
		return r.switchAccount(ctx, selector, opts)
	case "g", "gui", "gui-switch", "gui-use":
		selector, opts, err := parseSRSwitchArgs(args[1:], srSwitchOptions{restartCodexGUI: true})
		if err != nil {
			return err
		}
		if selector == "" {
			return r.defaultInteractive(ctx, opts)
		}
		return r.switchAccount(ctx, selector, opts)
	case "remove", "rm":
		name, err := removeTarget(r.programOrSubrouter(), args)
		if err != nil {
			return err
		}
		return r.remove(ctx, name)
	case "status":
		opts, err := r.parseStatusArgs(args[1:])
		if err != nil {
			return err
		}
		return r.status(ctx, opts)
	case "sessions", "whoami":
		return r.sessions(ctx, args[1:])
	case "recover":
		return runRecoveryCommand(args[1:], r.out)
	case "qwen":
		return r.qwen(ctx, args[1:])
	case "kimi":
		return r.kimiCommand(ctx, args[1:])
	case "pick":
		return r.pick(ctx, srSwitchOptions{})
	case "reset":
		return r.reset(ctx, args[1:])
	case "usage":
		days := 30
		if len(args) > 1 {
			parsed, err := strconv.Atoi(args[1])
			if err != nil || parsed < 1 || parsed > 30 {
				return fmt.Errorf("days must be 1..30")
			}
			days = parsed
		}
		return r.usage(ctx, days)
	case "trace", "breadcrumbs", "why":
		if len(args) < 2 {
			return fmt.Errorf("usage: %s trace <email>", r.programOrSubrouter())
		}
		return r.trace(args[1])
	case "add-admin-key":
		return r.addAdminKey(ctx)
	case "list-admin-keys", "admin-keys":
		return r.listAdminKeys()
	case "remove-admin-key":
		if len(args) < 2 {
			return fmt.Errorf("usage: %s remove-admin-key <label>", r.programOrSubrouter())
		}
		return r.removeAdminKey(args[1])
	case "attach-project":
		if len(args) < 2 {
			return fmt.Errorf("usage: %s attach-project <api-key-label> [--project-id <id-or-name>]", r.programOrSubrouter())
		}
		projectID := ""
		if idx := indexOf(args, "--project-id"); idx >= 0 && idx+1 < len(args) {
			projectID = args[idx+1]
		}
		return r.attachProject(ctx, args[1], projectID)
	case "server", "servers":
		return r.server(ctx, args[1:])
	// Upstream's `sr host attach|status|watch|detach` (#437, #440) is not
	// dispatched: attach installs a release binary (or a `go install` build of
	// this module) on the other machine and points it at this pool, a remote
	// surface outside the PATCHES 17 gate.
	case "remote", "remotes":
		return r.remote(ctx, args[1:])
	case "tenant", "tenants":
		return r.tenant(ctx, args[1:])
	case "peer", "peers":
		return r.peer(args[1:])
	case "help", "-h", "--help":
		fmt.Fprint(r.out, r.helpText())
		return nil
	case "daemon":
		return runDaemonCommand(ctx, args[1:], r.store, r.out, r.errOut)
	case "setup":
		return r.cloudSetup(ctx, args[1:])
	case "claude":
		return r.claude(ctx, args[1:])
	case "claude-aws":
		return r.claudeAWS(ctx, args[1:])
	case "claude-direct":
		return r.claudeDirect(ctx, args[1:])
	case "spend", "cost":
		return r.spend(ctx)
	case "errors", "error":
		return r.upstreamErrors(ctx, args[1:])
	case "plot":
		return r.plot(ctx, args[1:])
	case "agent":
		return r.agent(args[1:])
	case "oai", "openai":
		return r.openai(ctx, args[1:])
	case "az", "azure":
		return r.az(ctx, args[1:])
	default:
		if strings.Contains(args[0], "@") {
			return r.statusOne(ctx, args[0], false)
		}
		return r.unknownAccountCommand(args[0])
	}
}

func isKimiManagementCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "help", "-h", "--help", "login", "add", "list", "ls", "remove", "rm":
		return true
	default:
		return false
	}
}

func isQwenManagementCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "help", "-h", "--help", "login", "label":
		return true
	default:
		return false
	}
}

// runSelectedRemoteAccountCommand runs an account command on the selected
// server, and reports false when none is selected. A selected server that
// cannot be found ends the command: the accounts on this machine are not the
// ones it is for (PATCHES §162.1).
func (r srRunner) runSelectedRemoteAccountCommand(ctx context.Context, args []string) (bool, error) {
	server, ok, err := r.selectedRemoteServer()
	if err != nil {
		return true, fmt.Errorf("%w; nothing was done. SUBROUTER_CODEX_SERVER=local before the command runs it on this machine", err)
	}
	if !ok {
		return false, nil
	}
	return true, r.runRemoteAccountCommand(ctx, server, args)
}

func shouldRouteSRCommand(command string) bool {
	switch command {
	case "server", "servers", "remote", "remotes", "tenant", "tenants", "codex", "claude", "claude-aws", "claude-direct", "spend", "cost", "az", "azure", "oai", "openai", "recover", "help", "-h", "--help":
		return false
	// Setup, cleanup and doctor act on this machine, never the remote server,
	// and so does peer, which edits this daemon's peers file.
	case "setup", "cleanup", "daemon", "doctor", "login", "logout", "team", "account", "accounts", "storage", "peer", "peers":
		return false
	// Upstream's session and error views read this machine's session ledger
	// and choose their own server. Routed, a Legacy machine handed them to
	// runRemoteAccountCommand, which has no case for them.
	case "sessions", "whoami", "errors", "error":
		return false
	// addr is the Claude OAuth login, always on this machine; run() folds
	// `addr claude` into `claude addr` before routing, so this only keeps a
	// bare `addr` from being sent to a server.
	case "addr":
		return false
	// status renders local AND every configured server. Routing it to the box
	// replaced that combined view with the box alone, which is the other half of
	// the bug fixed above -- `sr status` never even reached r.status. plot
	// draws the same pool, and runRemoteAccountCommand has no arm for it.
	case "status", "plot":
		return false
	// agent runs agents on this machine.
	case "agent":
		return false
	default:
		return true
	}
}

func (r srRunner) runTeamCredentialCommand(
	ctx context.Context,
	args []string,
) (bool, error) {
	switch args[0] {
	case "list", "ls":
		showIDs, err := r.accountListIDs(args[1:])
		if err != nil {
			return true, err
		}
		if showIDs {
			return true, r.cloudAccount(ctx, []string{"list"})
		}
		return true, r.cloudStatus(ctx)
	case "status":
		opts, err := r.parseStatusArgs(args[1:])
		if err != nil {
			return true, err
		}
		if opts.account != "" || opts.why {
			return false, nil
		}
		if opts.json {
			return true, r.cloudStatusJSON(ctx)
		}
		return true, r.cloudStatus(ctx)
	case "usage":
		return true, r.cloudStatus(ctx)
	case "add":
		_, _, client, err := loadCloudClient(true)
		if err != nil {
			return true, err
		}
		providerArgs := args[1:]
		if len(providerArgs) == 0 {
			chosen, chooseErr := r.promptProvider()
			if chooseErr != nil {
				return true, chooseErr
			}
			providerArgs = []string{chosen}
		}
		return true, r.cloudAccountAdd(ctx, client, providerArgs)
	case "add-key", "add-api-key":
		provider, err := parseAddKeyProviderArgs(r.programOrSubrouter()+" add-key", r.errOut, args[1:])
		if err != nil {
			return true, err
		}
		if provider != accounts.ProviderCodex {
			return true, fmt.Errorf("hosted credential storage does not support %s API keys; use 'sr storage local' or a self-hosted remote", provider)
		}
		_, _, client, err := loadCloudClient(true)
		if err != nil {
			return true, err
		}
		return true, r.cloudAccountAdd(ctx, client, []string{"openai-key"})
	case "import":
		_, _, client, err := loadCloudClient(true)
		if err != nil {
			return true, err
		}
		return true, r.cloudAccountImport(ctx, client, args[1:])
	case "qwen":
		return true, r.cloudQwen(ctx, args[1:])
	case "kimi":
		return true, fmt.Errorf("hosted Kimi profile management is not available yet; use 'sr remote use local' or a self-hosted server")
	case "remove", "rm":
		return true, r.cloudAccount(ctx, args)
	case "switch", "use", "g", "gui", "gui-switch", "gui-use", "pick", "reset":
		return true, fmt.Errorf(
			"hosted cmux selects an account per request; use 'sr account list' or switch with 'sr remote use local'",
		)
	default:
		return false, nil
	}
}

func (r srRunner) runRemoteAccountCommand(ctx context.Context, server srServerConfig, args []string) error {
	command := args[0]
	switch command {
	case "add", "login":
		// Upstream's arms. `sr add claude` under a selected remote is upstream's
		// addClaudeToServer: a setup token is enrolled here and COPIED to this
		// server (it cannot race; an unpinned plaintext server gets no copy,
		// PATCHES §51); `--oauth` is never copied, because a refresh token
		// held in two places dies at the next rotation. It moves only to a
		// server that already holds its name (PATCHES §109).
		if command == "add" && len(args) > 1 && claudeProviderWords[strings.ToLower(args[1])] {
			return r.addClaudeToServer(ctx, server, args[2:])
		}
		if command == "add" && len(args) > 1 && (strings.EqualFold(args[1], "kimi") || strings.EqualFold(args[1], "moonshot")) {
			return r.kimiRemote(ctx, server, append([]string{"login"}, args[2:]...))
		}
		if command == "add" && len(args) > 1 && (strings.EqualFold(args[1], "grok") || strings.EqualFold(args[1], "xai")) {
			return r.unsupportedRemoteCommand(command, server, "self-hosted Grok subscription import is not available yet; use 'sr remote use local' and then 'sr add grok'")
		}
		loginArgs := args[1:]
		if len(loginArgs) > 0 && codexProviderWords[strings.ToLower(loginArgs[0])] {
			loginArgs = loginArgs[1:]
		} else if word := firstPositional(loginArgs); command == "add" && word != "" {
			// No provider word: upstream's bare `sr add` is the Codex add,
			// which takes only its flags here. An email answers as it does on
			// this machine's pool.
			if isBareEmail(word) {
				return addEmailNamesNoProvider(r.programOrSubrouter(), word)
			}
			return fmt.Errorf("usage: %s codex add [<email>] [--device-auth]: unexpected arguments: %s", r.programOrSubrouter(), word)
		}
		// The email pins who the server-side login must sign in as. The pin is
		// checked for shape BEFORE the login and against the signed-in identity
		// by serverLoginOne, so a browser signed in as someone else cannot enrol
		// itself on the server.
		deviceAuth, expectedEmail, err := r.parseCodexAddArgs(loginArgs)
		if err != nil {
			return err
		}
		if err := r.serverLoginOne(ctx, server, deviceAuth, codexLoginPin{email: expectedEmail, typed: true}); err != nil {
			return err
		}
		r.printCodexAddsDone()
		return nil
	case "add-key", "add-api-key":
		return r.addKeyToServer(ctx, server, args[1:])
	case "list", "ls":
		return r.listServerAccounts(ctx, server, args[1:])
	case "status":
		opts, err := r.parseStatusArgs(args[1:])
		if err != nil {
			return err
		}
		if opts.account != "" {
			return r.statusOneRemote(ctx, server, opts.account)
		}
		if opts.json {
			return r.serverStatusJSONFor(ctx, server)
		}
		return r.serverStatusFor(ctx, server)
	case "usage":
		if len(args) > 1 {
			return fmt.Errorf("remote usage does not accept a day count; use %s server status %s", r.programOrSubrouter(), server.Name)
		}
		return r.serverStatusFor(ctx, server)
	case "pick":
		return r.pickRemoteAccount(ctx, server)
	case "reset":
		return r.resetAgainstServer(ctx, args[1:], &server)
	case "qwen":
		return r.qwenRemote(ctx, server, args[1:])
	case "kimi":
		return r.kimiRemote(ctx, server, args[1:])
	case "switch", "use", "g", "gui", "gui-switch", "gui-use":
		selector, _, err := parseSRSwitchArgs(args[1:], srSwitchOptions{})
		if err != nil {
			return err
		}
		if selector == "" {
			return r.serverStatusFor(ctx, server)
		}
		return r.unsupportedRemoteCommand(command, server, "remote servers select accounts per session; use SUBROUTER_CODEX_ACCOUNT_ID for a one-off forced account")
	case "import":
		return r.unsupportedRemoteCommand(command, server, "copying a local refresh-token chain to a server is unsafe; use "+r.programOrSubrouter()+" codex add <email> or "+r.programOrSubrouter()+" server sync "+server.Name)
	case "remove", "rm":
		// The selected server's Codex account, by its whole name, through the
		// one DELETE the account-import token may send.
		name, err := removeTarget(r.programOrSubrouter(), args)
		if err != nil {
			return err
		}
		return r.deleteServerAccount(ctx, server, name, accounts.ProviderCodex)
	case "trace", "breadcrumbs", "why", "add-admin-key", "list-admin-keys", "admin-keys", "remove-admin-key", "attach-project":
		return r.unsupportedRemoteCommand(command, server, "this command has no remote-safe implementation yet")
	default:
		if strings.Contains(command, "@") {
			return r.statusOneRemote(ctx, server, command)
		}
		return r.unknownAccountCommand(command)
	}
}

func parseRemoteAddArgs(command string, args []string) (bool, error) {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	deviceAuth := flags.Bool("device-auth", false, "use codex login --device-auth")
	if err := flags.Parse(args); err != nil {
		return false, err
	}
	if flags.NArg() != 0 {
		return false, fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	return *deviceAuth, nil
}

func (r srRunner) unsupportedRemoteCommand(command string, server srServerConfig, detail string) error {
	return fmt.Errorf("%s is configured to use server %s (%s), so %s will not edit local Codex state; %s", r.programOrSubrouter(), server.Name, redactedServerURL(server.URL), r.programOrSubrouter()+" "+command, detail)
}

// addProvider is the one command a new user runs to attach a credential.
// "sr add codex" and "sr add claude" are explicit; bare "sr add" asks, because
// a user who has just installed this does not yet know which provider names the
// tool expects, and guessing Codex silently was a trap for Claude users.
func (r srRunner) addProvider(ctx context.Context, args []string) error {
	provider := ""
	if len(args) > 0 {
		provider = strings.ToLower(strings.TrimSpace(args[0]))
	}
	if provider == "" {
		chosen, err := r.promptProvider()
		if err != nil {
			return err
		}
		provider = chosen
		args = []string{chosen}
	}
	switch provider {
	case "codex", "openai", "chatgpt":
		deviceAuth, expectedEmail, err := r.parseCodexAddArgs(args[1:])
		if err != nil {
			return err
		}
		return r.addCodexPinned(ctx, deviceAuth, expectedEmail)
	case "claude", "anthropic":
		return r.claude(ctx, append([]string{"add"}, args[1:]...))
	case "grok", "xai":
		if len(args) != 1 {
			return fmt.Errorf("usage: %s add grok", r.programOrSubrouter())
		}
		return r.grokSignIn(ctx)
	case "kimi", "moonshot":
		label := ""
		if len(args) > 1 {
			label = args[1]
		}
		return r.kimiLogin(ctx, label)
	default:
		// The first word that is no option, as the selected server's add
		// reads it, so an option before the email does not change the answer;
		// or the email of --email, which names no provider either.
		if email := typedCodexEmail(args); email != "" {
			return addEmailNamesNoProvider(r.programOrSubrouter(), strings.TrimSpace(email))
		}
		return fmt.Errorf("unknown provider %q; use '%s add codex', '%s add claude', '%s add kimi', or '%s add grok'",
			provider, r.program, r.program, r.program, r.program)
	}
}

// addEmailNamesNoProvider answers `sr add <email>`, on this machine's pool and
// with a server selected alike: an email is no provider, and the Codex add is
// the one that takes it.
func addEmailNamesNoProvider(program, email string) error {
	return fmt.Errorf("unknown provider %q; a Codex account is added with '%s codex add %s'", email, program, email)
}

// isBareEmail reports an address alone, as a Codex add pins one.
func isBareEmail(word string) bool {
	word = strings.TrimSpace(word)
	address := session.NormalizeUserEmail(word)
	return address != "" && strings.EqualFold(address, word)
}

func (r srRunner) grokStore() srGrokStore {
	if r.grok != nil {
		return r.grok
	}
	return agentgrok.DefaultStore()
}

// grokSignIn keeps Subrouter's routed subscription credential independent from
// the Grok CLI's single global auth file. Human authorization happens before
// the short account-disk transaction that makes the new credential visible to
// running workers.
func (r srRunner) grokSignIn(ctx context.Context) error {
	store := r.grokStore()
	credential, err := store.Authorize(ctx, r.client, r.out)
	if err != nil {
		return fmt.Errorf("grok login failed: %w", err)
	}
	err = proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
		_, saveErr := store.SaveCredential(credential)
		return saveErr == nil, saveErr
	})
	if err != nil {
		return fmt.Errorf("signed in but could not publish the Grok credential: %w", err)
	}
	fmt.Fprintln(r.out, "Added Grok subscription account. Run: sr status")
	return nil
}

// promptProvider asks which provider to attach. A non-interactive caller gets
// an error naming both commands rather than a hang on a read that never returns.
func (r srRunner) promptProvider() (string, error) {
	if !readerIsTerminal(r.in) {
		return "", fmt.Errorf("no provider given; run '%s add codex' or '%s add claude'",
			r.program, r.program)
	}
	fmt.Fprintf(r.out, "Which account do you want to add?\n\n  1) Codex   (ChatGPT subscription or API key)\n  2) Claude  (Anthropic subscription or API key)\n\nChoice [1]: ")
	line, err := bufio.NewReader(r.in).ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return "", fmt.Errorf("no provider selected")
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "", "1", "codex":
		return "codex", nil
	case "2", "claude":
		return "claude", nil
	default:
		return "", fmt.Errorf("unrecognised choice %q; run '%s add codex' or '%s add claude'",
			strings.TrimSpace(line), r.program, r.program)
	}
}

func (r srRunner) add(ctx context.Context) error { return r.addCodex(ctx, false) }

// addCodex is upstream's isolated add (decision 1 of the 2026-09 merge): the
// login runs in a throwaway CODEX_HOME, the record is stamped
// isolated-server-login, and ~/.codex/auth.json is never read into the store
// or written. The fork's old first-account activation (SwitchActive on a fresh
// machine) is gone with it: auth.json belongs to the human's own Codex login.
func (r srRunner) addCodex(ctx context.Context, deviceAuth bool) error {
	return r.addCodexPinned(ctx, deviceAuth, "")
}

// addCodexPinned layers the fork's optional identity pin on upstream's
// isolated add. The pin is checked AFTER the login and BEFORE anything is
// stored, exactly as serverLoginOne checks it for a server add: a browser
// signed in as someone else cannot enrol itself here either.
func (r srRunner) addCodexPinned(ctx context.Context, deviceAuth bool, expectedEmail string) error {
	if expectedEmail != "" {
		pin, err := r.confirmNearCodexPin(expectedEmail, r.localCodexLoginEmails(), "on this machine")
		if err != nil {
			return err
		}
		expectedEmail = pin
	}
	auth, email, err := r.isolatedCodexLogin(ctx, deviceAuth, "")
	if err != nil {
		return err
	}
	if expectedEmail != "" && !r.codexLoginMatchesExpected(auth, email, expectedEmail) {
		return fmt.Errorf("logged in as %s, expected %s; no account was added", email, expectedEmail)
	}
	account, existed, err := r.store.ResolveCodexOAuthAccount(auth)
	if err != nil {
		return err
	}
	added := newCodexAdded(auth, email, codexAddToThisMachine)
	added.again = existed
	added.revived = existed && codexDaemonRefuses(r.store, account)
	account.Provider = accounts.ProviderCodex
	account.OAuthCredentialOrigin = accounts.CodexOAuthOriginIsolatedServerLogin
	account.Auth = auth
	err = proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
		saveErr := r.store.SaveStored(account)
		return saveErr == nil, saveErr
	})
	if err != nil {
		return err
	}
	added.daemon = readCodexDaemonStore(r.store)
	r.reportCodexAdd(added)
	return nil
}

// codexLoginMatchesExpected is the identity pin of a Codex add to this
// machine's pool or to a server: codexLoginIsPinned, or the login is the owner
// of a record stored here whose key or login email is exactly the pin (an
// account whose email changed since it was stored). Never a fragment:
// FindStored's substring fallback would let a stored data@example.com satisfy
// a pin of a@example.com.
func (r srRunner) codexLoginMatchesExpected(auth accounts.CodexAuthFile, email, expected string) bool {
	if codexLoginIsPinned(auth, email, expected) {
		return true
	}
	stored, err := r.store.ListStored()
	if err != nil {
		return false
	}
	for _, account := range stored {
		named := strings.EqualFold(strings.TrimSpace(account.Email), expected) || strings.EqualFold(account.LoginEmail(), expected)
		if named && accounts.SameCodexOAuthIdentity(account.Auth, auth) {
			return true
		}
	}
	return false
}

// codexLoginIsPinned is the pin that needs no store: the login's email, or its
// Codex OAuth identifier, equals the pin.
func codexLoginIsPinned(auth accounts.CodexAuthFile, email, expected string) bool {
	if strings.EqualFold(email, expected) {
		return true
	}
	identifier, err := accounts.CodexOAuthIdentifier(auth)
	return err == nil && strings.EqualFold(identifier, expected)
}

// parseCodexAddArgs reads `[<email>] [--device-auth]` for every Codex add: to
// this machine's pool, a server, or team or hosted storage. The email pins who
// must sign in (the fork's, layered on upstream's argument-free add): it is
// checked for shape BEFORE any login starts, and against the signed-in
// identity after it and before anything is stored or uploaded. --email
// <email> and --email=<email> are the same pin.
func (r srRunner) parseCodexAddArgs(args []string) (deviceAuth bool, expectedEmail string, err error) {
	usage := codexAddUsage(r.programOrSubrouter())
	pin := func(value string) error {
		value = strings.TrimSpace(value)
		address := session.NormalizeUserEmail(value)
		if address == "" {
			return fmt.Errorf("%s: %q is not an email; a Codex account is pinned by the email it signs in as", usage, value)
		}
		// The pin is the address itself: a display form such as `Alice
		// <a@example.com>` parses, but the login would then be compared
		// with the whole text and refused only after it ran.
		if !strings.EqualFold(address, value) {
			return fmt.Errorf("%s: %q is not a bare email; give the address alone: %s", usage, value, address)
		}
		if expectedEmail != "" && !strings.EqualFold(expectedEmail, value) {
			return fmt.Errorf("%s: two different emails were given, %s and %s", usage, expectedEmail, value)
		}
		expectedEmail = value
		return nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--device-auth" || arg == "-device-auth":
			deviceAuth = true
		case arg == "--email" || arg == "-email":
			if i+1 >= len(args) {
				return false, "", fmt.Errorf("%s: --email needs an address", usage)
			}
			i++
			if err := pin(args[i]); err != nil {
				return false, "", err
			}
		case strings.HasPrefix(arg, "--email="):
			if err := pin(strings.TrimPrefix(arg, "--email=")); err != nil {
				return false, "", err
			}
		case strings.HasPrefix(arg, "-"):
			return false, "", fmt.Errorf("%s: flag provided but not defined: %s", usage, arg)
		default:
			// 2026-12-19: a positional email is the pin. The owner typed "sr codex add <email>" and
			// was told the spelling was retired; every sr claude verb takes its account positionally, and this one now
			// does too. --email stays.
			if err := pin(arg); err != nil {
				return false, "", err
			}
		}
	}
	return deviceAuth, expectedEmail, nil
}

func codexAddUsage(program string) string {
	return "usage: " + program + " codex add [<email>] [--device-auth]"
}

func (r srRunner) addKey(ctx context.Context, args []string) error {
	provider, err := parseAddKeyProviderArgs(r.programOrSubrouter()+" add-key", r.errOut, args)
	if err != nil {
		return err
	}
	reader := bufio.NewReader(r.in)
	label, err := promptLine(r.out, reader, "Label (e.g. work, personal): ")
	if err != nil {
		return err
	}
	if label == "" {
		return errors.New("label is required")
	}
	keyPrompt := "API key"
	if provider == accounts.ProviderCodex {
		keyPrompt = "API key (sk-...)"
	}
	key, err := promptSecret(
		r.out,
		reader,
		r.in,
		keyPrompt+": ",
	)
	if err != nil {
		return err
	}
	if key == "" {
		return errors.New("API key is required")
	}
	if provider == accounts.ProviderCodex && !strings.HasPrefix(key, "sk-") {
		return errors.New("invalid API key format, expected sk-...")
	}
	var account accounts.StoredCodexAccount
	var existed bool
	err = proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
		var addErr error
		account, existed, addErr = r.store.AddProviderAPIKey(provider, label, key)
		return addErr == nil, addErr
	})
	if err != nil {
		return err
	}
	if existed {
		fmt.Fprintf(r.out, "Updated API key account: %s\n", account.APIKeyLabel())
	} else {
		fmt.Fprintf(r.out, "Added API key account: %s\n", account.APIKeyLabel())
	}
	return nil
}

func parseAddKeyProviderArgs(command string, errOut io.Writer, args []string) (accounts.Provider, error) {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(errOut)
	providerRaw := flags.String("provider", string(accounts.ProviderCodex), "API-key provider: "+proxy.APIKeyProviderList())
	if err := flags.Parse(args); err != nil {
		return "", err
	}
	if flags.NArg() != 0 {
		return "", fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	provider, err := parseAPIKeyProvider(*providerRaw)
	if err != nil {
		return "", err
	}
	return provider, nil
}

func (r srRunner) importActive(ctx context.Context) error {
	ready, err := activeCodexOAuthImportReady()
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("no active Codex OAuth auth found in %s", accounts.DefaultCodexAuthPath())
	}
	servedBefore, servingKnown := codexServingBefore(r.store)
	var account accounts.StoredCodexAccount
	var existed bool
	err = proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
		var importErr error
		account, existed, importErr = r.store.ImportActive()
		return importErr == nil, importErr
	})
	if err != nil {
		return err
	}
	if existed {
		fmt.Fprintf(r.out, "Updated existing account: %s\n", account.DisplayName())
	} else {
		fmt.Fprintf(r.out, "Imported account: %s\n", account.DisplayName())
	}
	if servingKnown {
		r.printImportServing(servedBefore, account)
	}
	return nil
}

// activeCodexOAuthImportReady mirrors ImportActive's non-mutating validation.
// Keeping this check outside PublishAccountDiskMutation avoids advertising a
// new account generation when there is no importable Codex OAuth credential.
func activeCodexOAuthImportReady() (bool, error) {
	auth, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil || !ok {
		return false, err
	}
	if auth.Tokens == nil || strings.TrimSpace(auth.Tokens.IDToken) == "" {
		return false, nil
	}
	email, err := accounts.ExtractEmailFromJWT(auth.Tokens.IDToken)
	if err != nil || strings.TrimSpace(email) == "" {
		return false, fmt.Errorf("could not extract email from current auth token")
	}
	return true, nil
}

func (r srRunner) publishActiveSync(ctx context.Context) error {
	return proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
		if err := r.store.SyncActiveToStore(); err != nil {
			return false, err
		}
		// SyncActiveToStore intentionally has no changed return. Publishing an
		// unchanged generation is harmless and prevents a rotated active token
		// from remaining stale in a running worker.
		return true, nil
	})
}

func (r srRunner) accountListIDs(args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	if len(args) == 1 && args[0] == "--ids" {
		return true, nil
	}
	return false, fmt.Errorf("usage: %s list [--ids]", r.programOrSubrouter())
}

func (r srRunner) list(args []string) error {
	showIDs, err := r.accountListIDs(args)
	if err != nil {
		return err
	}
	all, err := r.store.ListStored()
	if err != nil {
		return err
	}
	active, err := r.store.DetectActiveAccount()
	if err != nil {
		return err
	}
	unreadable := r.store.Unreadable()
	if len(all)+len(unreadable) == 0 {
		fmt.Fprintln(r.out, r.noAccountsConfigured())
		return nil
	}

	names := codexRecordNames(all)
	nameKey := func(account accounts.StoredCodexAccount) string {
		if name := names[account.Email]; name != codexRecordLabel(account) {
			return string(account.ProviderOrDefault()) + "\x00" + strings.ToLower(name)
		}
		return localAccountNameKey(account)
	}
	duplicateNames := map[string]int{}
	for _, account := range all {
		duplicateNames[nameKey(account)]++
	}
	needsIDsHint := false
	// The list only marks a refused record: `sr status` says why and what
	// fixes it.
	serving := accounts.ReadCodexServingCheck()
	fmt.Fprintln(r.out)
	for _, account := range all {
		marker := ""
		if account.Email == active {
			marker = " *"
		}
		name := localAccountDisplayName(account, showIDs)
		if workspaceName := names[account.Email]; workspaceName != codexRecordLabel(account) {
			name = workspaceName
			if showIDs {
				name += " [" + account.Email + "]"
			}
		}
		if duplicateNames[nameKey(account)] > 1 && !showIDs {
			needsIDsHint = true
		}
		plan := ""
		if planType := account.PlanType(); planType != "" {
			plan = "  " + planType
		}
		if serving.Refusal(account) != "" {
			plan += " (not serving)"
		}
		fmt.Fprintf(r.out, "  %s%s%s (added %s)\n", name, marker, plan, formatDate(account.AddedAt))
	}
	for _, record := range unreadable {
		fmt.Fprintf(r.out, "  %s (cannot be read: %s)\n", record.Login, record.Path)
	}
	fmt.Fprintln(r.out)
	if needsIDsHint {
		fmt.Fprintf(r.out, "Some accounts share a display name. Use `%s list --ids` to select one.\n", r.programOrSubrouter())
	}
	fmt.Fprintln(r.out, "* = currently active in ~/.codex/auth.json")
	return nil
}

func localAccountDisplayName(account accounts.StoredCodexAccount, showID bool) string {
	name := displayAccountName(account.Email)
	if display := account.DisplayName(); display != "" && display != account.Email {
		name = display
	}
	if showID && account.Email != "" && account.Email != name {
		name += " [" + account.Email + "]"
	}
	return name
}

func localAccountNameKey(account accounts.StoredCodexAccount) string {
	return string(account.ProviderOrDefault()) + "\x00" + strings.ToLower(localAccountDisplayName(account, false))
}

func (r srRunner) trace(selector string) error {
	account, ok, err := r.store.FindStored(selector)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no account found matching %q", selector)
	}
	fmt.Fprintf(r.out, "\nOAuth breadcrumbs for %s\n\n", account.DisplayName())
	if len(account.Breadcrumbs) == 0 {
		fmt.Fprintln(r.out, "  none")
		return nil
	}
	for _, crumb := range account.Breadcrumbs {
		fmt.Fprintf(r.out, "  %s  %s\n", crumb.At, crumb.Event)
		fmt.Fprintf(r.out, "    where: %s\n", formatBreadcrumbWhere(crumb))
		fmt.Fprintf(r.out, "    why: %s\n", formatBreadcrumbWhy(crumb))
		fmt.Fprintf(r.out, "    token: %s\n", formatBreadcrumbToken(crumb))
		if errLine := formatBreadcrumbError(crumb); errLine != "" {
			fmt.Fprintf(r.out, "    error: %s\n", errLine)
		}
		if crumb.SourcePath != "" {
			fmt.Fprintf(r.out, "    file: %s\n", crumb.SourcePath)
		}
	}
	return nil
}

func formatBreadcrumbWhere(crumb accounts.CodexAuthBreadcrumb) string {
	parts := []string{}
	appendKV(&parts, "host", crumb.Host)
	if crumb.PID != 0 {
		appendKV(&parts, "pid", strconv.Itoa(crumb.PID))
	}
	if crumb.PPID != 0 {
		appendKV(&parts, "ppid", strconv.Itoa(crumb.PPID))
	}
	appendKV(&parts, "exe", crumb.Executable)
	appendKV(&parts, "cwd", crumb.WorkingDir)
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, " ")
}

func formatBreadcrumbWhy(crumb accounts.CodexAuthBreadcrumb) string {
	parts := []string{}
	appendKV(&parts, "source", crumb.Source)
	appendKV(&parts, "reason", crumb.Reason)
	appendKV(&parts, "force", strconv.FormatBool(crumb.Force))
	appendKV(&parts, "last_refresh", crumb.LastRefresh)
	appendKV(&parts, "access_exp", crumb.AccessExp)
	appendKV(&parts, "access_expired", strconv.FormatBool(crumb.AccessExpired))
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, " ")
}

func formatBreadcrumbToken(crumb accounts.CodexAuthBreadcrumb) string {
	parts := []string{}
	appendKV(&parts, "refresh", crumb.RefreshFP)
	appendKV(&parts, "old_refresh", crumb.OldRefreshFP)
	appendKV(&parts, "new_refresh", crumb.NewRefreshFP)
	appendKV(&parts, "recovered_refresh", crumb.RecoveredRefreshFP)
	appendKV(&parts, "account_id", crumb.AccountID)
	appendKV(&parts, "old_account_id", crumb.OldAccountID)
	appendKV(&parts, "new_account_id", crumb.NewAccountID)
	appendKV(&parts, "recovered_account_id", crumb.RecoveredAccountID)
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, " ")
}

func formatBreadcrumbError(crumb accounts.CodexAuthBreadcrumb) string {
	parts := []string{}
	if crumb.StatusCode != 0 {
		appendKV(&parts, "status", strconv.Itoa(crumb.StatusCode))
	}
	appendKV(&parts, "provider_type", crumb.ProviderType)
	appendKV(&parts, "provider_code", crumb.ProviderCode)
	appendKV(&parts, "provider_message", crumb.ProviderMessage)
	return strings.Join(parts, " ")
}

func appendKV(parts *[]string, key, value string) {
	if strings.TrimSpace(value) == "" {
		return
	}
	*parts = append(*parts, key+"="+strconv.Quote(value))
}

func (r srRunner) status(ctx context.Context, opts srStatusOptions) error {
	switch {
	case opts.why:
		return r.statusWhy(ctx, opts.json)
	case chatIDPattern.MatchString(opts.account):
		return r.statusChat(ctx, opts.account, opts.json)
	case opts.account != "":
		return r.statusOne(ctx, opts.account, opts.json)
	}
	config, err := cloudModeConfig()
	if err != nil {
		return err
	}
	switch config.EffectiveCredentialSource() {
	case broker.CredentialSourceTeam:
		if opts.json {
			return r.cloudStatusJSON(ctx)
		}
		return r.cloudStatus(ctx)
	}
	// The accounts of this machine first, then each box. The credential source
	// has no bearing on which accounts exist, so a machine that is set to a
	// server shows its own accounts too: its daemon spans both.
	//
	// Nothing is imported here, nor in statusOne, pick or defaultInteractive.
	// ~/.codex is the person's own login, never the pool's, and to look is no
	// request to change the pool. `sr import` stays the explicit way.
	if opts.json {
		// The accounts of this machine alone, as one JSON document, and whether
		// each box answers.
		boxes, budget := r.startBoxReads(ctx), r.startBudgetRead(ctx)
		rows, notice, err := r.localRows(ctx)
		if err != nil {
			return err
		}
		if notice != "" {
			fmt.Fprintln(r.errOut, notice)
		}
		budget.tell(localPool, rows)
		<-boxes.done
		return writeSRStatusJSON(r.out, rows, "", time.Now(), boxes.boxes...)
	}
	boxes := r.startBoxReads(ctx)
	rows, notice, err := r.localRows(ctx)
	if err != nil {
		return err
	}
	r.printLocalTable(boxes, rows, notice, false)
	// One total across every pool.
	printAccountCountSummary(r.out, append(rows, r.printBoxes(boxes)...))
	printKimiCLIOnlyStatusHint(r.out, rows)
	return nil
}

// printLocalTable prints this machine's accounts under their heading, with the
// notes that follow them.
func (r srRunner) printLocalTable(boxes *boxReads, rows []srUsageRow, notice string, numbered bool) {
	printLocalAccountsHeading(r.out, boxes)
	if notice != "" {
		fmt.Fprintln(r.out, style(colorEnabled(r.out), ansiYellow, notice))
	}
	if len(rows) == 0 {
		fmt.Fprintln(r.out, r.noAccountsConfigured())
		return
	}
	displayUsageRows(r.out, r.programOrSubrouter(), rows, numbered)
	printRowNotes(r.out, r.programOrSubrouter(), rows)
}

func explicitLocalStateAuthority() bool {
	return strings.TrimSpace(os.Getenv("SUBROUTER_STATE_DIR")) != ""
}

func printKimiCLIOnlyStatusHint(out io.Writer, rows []srUsageRow) {
	if out == nil {
		return
	}
	hasKimiPool := false
	for _, row := range rows {
		if row.provider != accounts.ProviderKimi {
			continue
		}
		hasKimiPool = true
		if row.authMode == accounts.AuthModeOAuth {
			fmt.Fprintln(out, "Plain 'kimi' uses the local direct login; use 'sr kimi' for the managed Subrouter pool.")
			return
		}
	}
	if hasKimiPool {
		fmt.Fprintln(out, "Plain 'kimi' uses its local direct configuration; use 'sr kimi' for the routed Subrouter Kimi key pool.")
		return
	}
	_, ok, err := agentkimi.DefaultStore().ReadLocalCredential(time.Now())
	if err != nil || !ok {
		return
	}
	fmt.Fprintln(out, "The plain 'kimi' login is direct. Run 'sr kimi login <label>' to add a managed account, then use 'sr kimi'.")
}

func (r srRunner) pick(ctx context.Context, opts srSwitchOptions) error {
	rows, _, err := r.localRows(ctx)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return fmt.Errorf("no accounts configured. Run '%s add' to add one", r.programOrSubrouter())
	}
	target := recommendedUsableUsageRow(rows)
	if target == nil {
		displayUsageRows(r.out, r.programOrSubrouter(), rows, false)
		return fmt.Errorf("no recommended account has quota for a new session")
	}
	if target.active {
		displayUsageRows(r.out, r.programOrSubrouter(), []srUsageRow{*target}, false)
		fmt.Fprintf(r.out, "Already using recommended account: %s\n", displayUsageAccountName(*target))
		return nil
	}
	if err := ensureUsageRowSwitchable(r.programOrSubrouter(), *target); err != nil {
		return err
	}
	displayUsageRows(r.out, r.programOrSubrouter(), []srUsageRow{*target}, false)
	if err := r.switchAccount(ctx, target.email, opts); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Picked recommended account: %s\n", displayUsageAccountName(*target))
	return nil
}

func (r srRunner) defaultInteractive(ctx context.Context, opts srSwitchOptions) error {
	config, err := cloudModeConfig()
	if err != nil {
		return err
	}
	switch config.EffectiveCredentialSource() {
	case broker.CredentialSourceTeam:
		return r.cloudStatus(ctx)
	case broker.CredentialSourceHosted:
		// Hosted cmux storage answers bare `sr` with its usage dashboard, as
		// team storage does above and as `sr status` already does through
		// runTeamCredentialCommand (upstream #397). SUBROUTER_CODEX_SERVER=local
		// keeps it on this machine's accounts. Upstream's explicitLocalServerTarget
		// also reads SUBROUTER_SERVER, the resolver this fork did not take
		// (PATCHES 29.5), so the check here is the one run() makes.
		if !strings.EqualFold(strings.TrimSpace(os.Getenv("SUBROUTER_CODEX_SERVER")), "local") {
			return r.cloudStatus(ctx)
		}
	}
	boxes := r.startBoxReads(ctx)
	rows, notice, err := r.localRows(ctx)
	if err != nil {
		return err
	}
	allCooked := allOAuthRowsCooked(rows)
	allBlocked := allOAuthRowsBlockedForNewSession(rows)
	if allCooked {
		fmt.Fprintln(r.out)
		fmt.Fprintln(r.out, "All of your OAuth accounts are cooked. Every usable 7d window is fully consumed, so sr will keep the current active account and will not switch.")
	} else if allBlocked {
		fmt.Fprintln(r.out)
		fmt.Fprintln(r.out, "All of your OAuth accounts are unavailable for new sessions. Usable windows are exhausted, so sr will keep the current active account and will not switch.")
	}
	r.printLocalTable(boxes, rows, notice, true)
	printAccountCountSummary(r.out, append(rows, r.printBoxes(boxes)...))
	if allCooked || allBlocked || !hasSwitchableUsageRows(rows) {
		return nil
	}
	if err := refuseInUnusableLoginSession(r.programOrSubrouter(), []string{"switch"}, srVerbAllowedInEndedSession); err != nil {
		// The table is the daemon's and right in any shell. A switch is not.
		fmt.Fprintln(r.out, err)
		return nil
	}
	r.recommendOverExhaustedActive(rows)

	reader := bufio.NewReader(r.in)
	answer, cancelled, err := promptSwitchSelection(r.out, reader, r.in, "Switch to (#): ")
	if err != nil {
		return err
	}
	if cancelled {
		return nil
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return nil
	}
	index, isNumber, err := parsePickerNumber(answer, len(rows))
	if err != nil {
		return err
	}
	if isNumber {
		row := rows[index]
		if err := ensureUsageRowSwitchable(r.programOrSubrouter(), row); err != nil {
			return err
		}
		return r.switchAccount(ctx, row.email, opts)
	}
	return r.switchAccount(ctx, answer, opts)
}

// parsePickerNumber interprets a "# or name" picker answer. A whole number
// must name a listed row (1..n) and is returned as a zero-based index; any
// other number is an error rather than falling through to a name or
// substring match that could select the wrong account -- "12" typed against
// a two-row list used to switch to whichever account's email contained "12".
// A non-number returns isNumber=false so the caller can resolve it as a name.
func parsePickerNumber(answer string, n int) (index int, isNumber bool, err error) {
	number, parseErr := strconv.Atoi(strings.TrimSpace(answer))
	if parseErr != nil {
		return 0, false, nil
	}
	if number < 1 || number > n {
		return 0, true, fmt.Errorf("selection %d is out of range; choose 1-%d", number, n)
	}
	return number - 1, true, nil
}

// recommendOverExhaustedActive names a better Codex login when the active one
// is exhausted, and changes nothing.
//
// Upstream's bare `sr` switched automatically here (autoSwitchExhaustedActive).
// A switch exports the target's refresh-token chain to ~/.codex, and
// demotes that record (and the one matching ~/.codex) out of serving:
// under the isolated-Codex model (decision 1) that is allowed only on an
// explicit request. Viewing the table is not one; typing the row's number at
// the prompt below, or `sr switch|g <account>`, is.
func (r srRunner) recommendOverExhaustedActive(rows []srUsageRow) {
	active := activeCodexUsageRow(rows)
	if active == nil || active.err != nil || active.authMode != accounts.AuthModeOAuth || !spentRow(*active) {
		return
	}
	target := recommendedUsableOAuthRow(rows)
	if target == nil || target.email == active.email {
		return
	}
	program := r.programOrSubrouter()
	// Display names, not stored selectors, in the prose (upstream #406); the
	// command keeps target.email, the selector switchAccount resolves.
	fmt.Fprintf(r.out, "\nActive Codex login %s is exhausted; recommended: %s. Switching exports %s to ~/.codex "+
		"and takes it out of serving: pick its number below, or run `%s switch %s`.\n",
		displayUsageAccountName(*active), displayUsageAccountName(*target), displayUsageAccountName(*target), program, target.email)
}

// activeCodexUsageRow is the row ~/.codex holds. Only Codex: a Claude profile
// is marked active too, and its exhaustion says nothing about ~/.codex.
func activeCodexUsageRow(rows []srUsageRow) *srUsageRow {
	for i := range rows {
		if rows[i].active && usageProvider(rows[i]) == accounts.ProviderCodex {
			return &rows[i]
		}
	}
	return nil
}

// recommendedUsableOAuthRow is Codex-only already: recommendedForNewSession
// refuses every non-Codex row, so a recommended Claude or Kimi row (one is
// marked per provider heading) is never named for ~/.codex.
func recommendedUsableOAuthRow(rows []srUsageRow) *srUsageRow {
	for i := range rows {
		if rows[i].gtoRecommended && recommendedForNewSession(rows[i]) && rows[i].authMode == accounts.AuthModeOAuth {
			return &rows[i]
		}
	}
	return nil
}

func recommendedUsableUsageRow(rows []srUsageRow) *srUsageRow {
	for i := range rows {
		if rows[i].gtoRecommended && recommendedForNewSession(rows[i]) {
			return &rows[i]
		}
	}
	return nil
}

func (r srRunner) switchAccount(ctx context.Context, selector string, opts srSwitchOptions) error {
	account, ok, err := r.store.FindStored(selector)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no account found matching %q", selector)
	}
	if err := codexSwitchRefusesProvider(r.programOrSubrouter(), account.DisplayName(), account.ProviderOrDefault()); err != nil {
		return err
	}
	servedBefore, servingKnown := codexServingBefore(r.store)
	var restamped accounts.StoredCodexAccount
	var didRestamp, switched bool
	// The pre-sync below can take a serving record out of serving before the
	// switch is refused or fails. It is said then too, so a serving account
	// never leaves the pool silently; a switch that goes through says it with
	// the rest (printSwitchLeftServing).
	defer func() {
		if !switched && didRestamp && servingKnown && servedBefore.served(restamped.Email) {
			fmt.Fprintln(r.out, r.codexLeftServing(restamped, false))
		}
	}()
	err = proxy.WithAccountDiskMutationPublication(ctx, r.store.StoreDir(), func(publish func() error) error {
		var syncErr error
		restamped, didRestamp, syncErr = r.store.SyncActiveToStoreBeforeSave(publish)
		return syncErr
	})
	if err != nil {
		return err
	}
	refreshCtx := accounts.WithCodexRefreshReason(ctx, "sr.switch")
	var refreshed accounts.StoredCodexAccount
	var didRefresh bool
	withRefreshPublication := proxy.WithAccountDiskMutationPublication
	if r.withCodexRefreshPublication != nil {
		withRefreshPublication = r.withCodexRefreshPublication
	}
	err = withRefreshPublication(refreshCtx, r.store.StoreDir(), func(publish func() error) error {
		var refreshErr error
		refreshed, didRefresh, refreshErr = r.store.RefreshStoredIfExpiredBeforeRefresh(
			refreshCtx, r.client, account, publish,
		)
		return refreshErr
	})
	if err != nil {
		if didRefresh {
			// The provider may have rotated and persisted the refresh-token chain
			// before transaction teardown reported an error. Do not fall back to
			// the pre-refresh copy or activate anything after a partial failure.
			return fmt.Errorf("token refresh committed but account transaction did not complete cleanly: %w", err)
		}
		if !yourOwnCodexLogin(err) { // Codex renews that one itself, once it is in ~/.codex
			fmt.Fprintf(r.errOut, "Warning: token refresh failed, using cached tokens: %s\n", err)
		}
		refreshed = account
	} else if didRefresh {
		account = refreshed
	}
	if err := r.ensureSwitchable(ctx, account); err != nil {
		return err
	}
	var activated accounts.StoredCodexAccount
	var demoted bool
	err = proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
		var switchErr error
		activated, demoted, switchErr = r.store.SwitchActiveStored(account.Email)
		return switchErr == nil, switchErr
	})
	if err != nil {
		return err
	}
	switched = true
	fmt.Fprintf(r.out, "Switched to %s\n", activated.DisplayName())
	if servingKnown {
		r.printSwitchLeftServing(servedBefore, activated, demoted, restamped, didRestamp)
	}
	if opts.restartCodexGUI {
		return r.reportCodexGUIRestart(ctx)
	}
	fmt.Fprintln(r.out, "Restart any running Codex sessions to use the new account.")
	return nil
}

func (r srRunner) reportCodexGUIRestart(ctx context.Context) error {
	status, err := restartCodexGUI(ctx)
	if err != nil {
		fmt.Fprintf(r.errOut, "Warning: %s\n", err)
		fmt.Fprintln(r.errOut, "Restart Codex.app manually to use the new account in the GUI.")
		return nil
	}
	switch status {
	case "restarted":
		fmt.Fprintln(r.out, "Restarted Codex.app so the GUI uses the new account.")
	case "not-running":
		fmt.Fprintln(r.out, "Codex.app is not running; it will use the new account on next launch.")
	case "unsupported":
		fmt.Fprintln(r.out, "Codex.app restart is only supported on macOS.")
	}
	return nil
}

func (r srRunner) remove(ctx context.Context, selector string) error {
	selector = strings.TrimSpace(selector)
	removeGrok := selector == "grok-subscription"
	if !removeGrok {
		grokAccounts, listErr := r.grokStore().ListAccounts(ctx)
		if listErr == nil {
			for _, candidate := range grokAccounts {
				if strings.EqualFold(selector, candidate.ID) ||
					strings.EqualFold(selector, candidate.Email) ||
					strings.EqualFold(selector, candidate.Label) {
					removeGrok = true
					break
				}
			}
		}
	}
	if removeGrok {
		if selector != "grok-subscription" {
			if stored, storedOK, storedErr := r.store.FindStoredByName(selector); storedErr != nil {
				return storedErr
			} else if storedOK {
				return fmt.Errorf("account selector %q matches both %s and the Grok subscription; use the exact account ID or 'grok-subscription'", selector, stored.Email)
			}
		}
		var removed baseaccount.Account
		var ok bool
		err := proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
			var removeErr error
			removed, ok, removeErr = r.grokStore().RemoveCredential()
			return ok, removeErr
		})
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("no Grok subscription account found")
		}
		fmt.Fprintf(r.out, "Removed account: %s\n", removed.ID)
		return nil
	}
	if strings.HasPrefix(selector, "kimi-subscription:") {
		var removed baseaccount.Account
		var ok bool
		err := proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
			var removeErr error
			removed, ok, removeErr = agentkimi.DefaultStore().RemoveManagedAccountID(selector)
			return ok, removeErr
		})
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("no managed Kimi account found matching %q", selector)
		}
		fmt.Fprintf(r.out, "Removed account: %s\n", removed.ID)
		return nil
	}

	account, ok, err := r.store.FindStoredByName(selector)
	if err != nil || !ok {
		return r.storedRemovalMiss(selector, err)
	}
	accountID := account.Email
	isQwenToken := account.ProviderOrDefault() == accounts.ProviderQwenToken
	err = proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
		if isQwenToken {
			root := agentqwen.ConsoleRootForStore(r.store)
			account, ok, err = removeQwenStoredAccount(
				func() error { return agentqwen.RemoveConsoleCredentialIn(root, accountID) },
				func() (accounts.StoredCodexAccount, bool, error) { return r.store.RemoveStoredKey(accountID) },
			)
			return ok, err
		}
		var removeErr error
		account, ok, removeErr = r.store.RemoveStoredKey(accountID)
		if removeErr != nil {
			return false, removeErr
		}
		return ok, nil
	})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("account %q changed while it was being removed", accountID)
	}
	fmt.Fprintf(r.out, "Removed account: %s\n", account.DisplayName())
	return nil
}

func removeQwenStoredAccount(
	removeConsole func() error,
	removeStored func() (accounts.StoredCodexAccount, bool, error),
) (accounts.StoredCodexAccount, bool, error) {
	if cleanupErr := removeConsole(); cleanupErr != nil {
		// The routing account remains authoritative until its auxiliary console
		// credential is gone. This ordering makes a failed removal safe to retry
		// and cannot strand a secret after the selector disappears from status.
		return accounts.StoredCodexAccount{}, false, fmt.Errorf(
			"could not remove Qwen console credential; account remains and removal can be retried: %w",
			cleanupErr,
		)
	}
	removed, ok, removeErr := removeStored()
	if removeErr != nil {
		return removed, false, fmt.Errorf("Qwen console credential removed but account remains; retry removal: %w", removeErr)
	}
	return removed, ok, nil
}

func (r srRunner) addAdminKey(ctx context.Context) error {
	reader := bufio.NewReader(r.in)
	label, err := promptLine(r.out, reader, "Label (e.g. work): ")
	if err != nil {
		return err
	}
	key, err := promptSecret(
		r.out,
		reader,
		r.in,
		"Admin key (sk-admin-...): ",
	)
	if err != nil {
		return err
	}
	label = strings.TrimSpace(label)
	key = strings.TrimSpace(key)
	if label == "" {
		return fmt.Errorf("label is required")
	}
	if !strings.HasPrefix(key, "sk-admin-") {
		return fmt.Errorf("invalid admin key format, expected sk-admin-...")
	}
	fmt.Fprint(r.out, "Validating with OpenAI... ")
	if err := accounts.ValidateAdminKey(ctx, r.client, key); err != nil {
		fmt.Fprintln(r.out, "failed")
		return err
	}
	fmt.Fprintln(r.out, "ok")
	entry := accounts.AdminKeyEntry{Label: label, Key: key, AddedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := r.store.SaveAdminKey(entry); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Added admin key: %s\n", label)
	return nil
}

func (r srRunner) listAdminKeys() error {
	all, err := r.store.ListAdminKeys()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Fprintf(r.out, "No admin keys. Run '%s add-admin-key' to add one.\n", r.programOrSubrouter())
		return nil
	}
	fmt.Fprintln(r.out)
	for _, key := range all {
		fmt.Fprintf(r.out, "  %s  %s  added %s\n", key.Label, maskSecret(key.Key), formatDate(key.AddedAt))
	}
	fmt.Fprintln(r.out)
	return nil
}

func (r srRunner) removeAdminKey(label string) error {
	removed, err := r.store.RemoveAdminKey(label)
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("no admin key labeled %q", label)
	}
	fmt.Fprintf(r.out, "Removed admin key: %s\n", label)
	return nil
}

func (r srRunner) attachProject(ctx context.Context, apiKeyLabel, projectID string) error {
	selector := apiKeyLabel
	if !strings.HasPrefix(selector, "apikey:") {
		selector = "apikey:" + selector
	}
	account, ok, err := r.store.FindStored(selector)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no API-key account named %q", apiKeyLabel)
	}
	if !account.IsAPIKey() {
		return fmt.Errorf("%q is not an API-key account", apiKeyLabel)
	}
	admin, ok, err := r.store.PickAdminKeyFor(account)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no admin key configured, run '%s add-admin-key' first", r.programOrSubrouter())
	}
	projects, err := accounts.ListOpenAIProjects(ctx, r.client, admin.Key)
	if err != nil {
		return err
	}
	chosen := -1
	if projectID != "" {
		if projectID == "none" || projectID == "org" {
			chosen = -1
		} else {
			for i, project := range projects {
				if project.ID == projectID || project.Name == projectID {
					chosen = i
					break
				}
			}
			if chosen == -1 {
				return fmt.Errorf("no project matching %q", projectID)
			}
		}
	} else {
		fmt.Fprintln(r.out)
		for i, project := range projects {
			fmt.Fprintf(r.out, "  %d) %s  %s\n", i+1, project.Name, project.ID)
		}
		fmt.Fprintln(r.out, "  0) <none / org-wide>")
		reader := bufio.NewReader(r.in)
		answer, err := promptLine(r.out, reader, "Pick project (#): ")
		if err != nil {
			return err
		}
		idx, err := strconv.Atoi(strings.TrimSpace(answer))
		if err != nil || idx < 0 || idx > len(projects) {
			return fmt.Errorf("invalid selection")
		}
		chosen = idx - 1
	}
	if chosen < 0 {
		account.ProjectID = ""
		account.ProjectName = ""
	} else {
		account.ProjectID = projects[chosen].ID
		account.ProjectName = projects[chosen].Name
	}
	account.AdminKeyLabel = admin.Label
	if err := r.store.SaveStored(account); err != nil {
		return err
	}
	scope := "<org-wide>"
	if account.ProjectName != "" {
		scope = account.ProjectName
	}
	fmt.Fprintf(r.out, "Updated %s: project=%s via admin=%s\n", account.APIKeyLabel(), scope, admin.Label)
	return nil
}

func (r srRunner) usage(ctx context.Context, days int) error {
	all, err := r.store.ListStored()
	if err != nil {
		return err
	}
	var apiAccounts []accounts.StoredCodexAccount
	for _, account := range all {
		if account.IsAPIKey() {
			apiAccounts = append(apiAccounts, account)
		}
	}
	if len(apiAccounts) == 0 {
		fmt.Fprintf(r.out, "No API-key accounts. Run '%s add-key' first.\n", r.programOrSubrouter())
		return nil
	}
	admins, err := r.store.ListAdminKeys()
	if err != nil {
		return err
	}
	if len(admins) == 0 {
		return fmt.Errorf("no admin keys. Run '%s add-admin-key' first", r.programOrSubrouter())
	}

	fmt.Fprintf(r.out, "Fetching %d-day usage for %d API-key account(s)...\n\n", days, len(apiAccounts))
	active, _ := r.store.DetectActiveAccount()
	rows := make([]srUsageRow, len(apiAccounts))
	var wg sync.WaitGroup
	for i, account := range apiAccounts {
		i, account := i, account
		rows[i] = srUsageRow{email: account.Email, active: account.Email == active, planType: "api key", authMode: accounts.AuthModeAPIKey}
		wg.Add(1)
		go func() {
			defer wg.Done()
			admin, ok, err := r.store.PickAdminKeyFor(account)
			if err != nil || !ok {
				rows[i].err = fmt.Errorf("no admin key linked")
				return
			}
			started := time.Now()
			snapshot, err := accounts.FetchAPIKeyUsageSnapshot(ctx, r.client, admin, account, days)
			if err != nil {
				rows[i].err = err
				fmt.Fprintf(r.out, "  %s via %s: failed (%s)\n", account.APIKeyLabel(), admin.Label, time.Since(started).Round(time.Second))
				return
			}
			rows[i].apiKeySpend = &snapshot
			fmt.Fprintf(r.out, "  %s via %s: ok (%s)\n", account.APIKeyLabel(), admin.Label, time.Since(started).Round(time.Second))
		}()
	}
	wg.Wait()
	rankUsageRows(rows)
	displayUsageRows(r.out, r.programOrSubrouter(), rows, false)
	return nil
}

// isModelScopedWindow reports whether a window is a per-model quota pool (e.g.
// Fable), identified by a non-empty Feature. Such a pool being exhausted must
// not cook the whole account: the scheduler already scores it as its own pool,
// and the account stays usable for other models (Opus/Sonnet).
func isModelScopedWindow(window accounts.UsageWindow) bool {
	return accounts.IsModelScopedWindow(window)
}

func cookedFromWindows(windows []accounts.UsageWindow) (bool, string) {
	window, cooked := accounts.WeeklyCookedWindow(windows)
	if !cooked {
		return false, ""
	}
	if window.Name == "reached" {
		return true, "usage limit reached"
	}
	if window.Name == accounts.CodexSpendReachedWindowName {
		return true, "spend cap reached"
	}
	if window.ResetAfterSeconds > 0 {
		return true, fmt.Sprintf("%s fully consumed, resets in %s", windowLabel(window), formatDuration(window.ResetAfterSeconds))
	}
	return true, fmt.Sprintf("%s fully consumed", windowLabel(window))
}

func tempCookedFromWindows(windows []accounts.UsageWindow) (bool, string) {
	if longQuotaSaturated(windows) {
		return false, ""
	}
	for _, window := range windows {
		if isModelScopedWindow(window) || !isShortQuotaWindow(window) || clampUsagePercent(window.UsedPercent) < 100 {
			continue
		}
		if window.ResetAfterSeconds > 0 {
			return true, fmt.Sprintf("%s fully consumed, resets in %s", windowLabel(window), formatDuration(window.ResetAfterSeconds))
		}
		return true, fmt.Sprintf("%s fully consumed", windowLabel(window))
	}
	return false, ""
}

func longQuotaSaturated(windows []accounts.UsageWindow) bool {
	cooked, _ := cookedFromWindows(windows)
	return cooked
}

func isShortQuotaWindow(window accounts.UsageWindow) bool {
	if window.LimitWindowSeconds > 0 {
		return window.LimitWindowSeconds <= int64((6*time.Hour)/time.Second)
	}
	name := strings.ToLower(window.Name)
	return strings.Contains(name, "5h") || strings.Contains(name, "primary")
}

func isLongQuotaWindow(window accounts.UsageWindow) bool {
	return accounts.IsLongQuotaWindow(window)
}

func isClaudeSessionWindow(window accounts.UsageWindow) bool {
	name := strings.ToLower(window.Name)
	return name == "5h" || strings.Contains(name, "session")
}

func isClaudeWeeklyWindow(window accounts.UsageWindow) bool {
	name := strings.ToLower(window.Name)
	return name == "7d" || name == "weekly"
}

func isClaudeOAuthAppsWeeklyWindow(window accounts.UsageWindow) bool {
	name := strings.ToLower(window.Name)
	return strings.Contains(name, "oauth-apps") || strings.Contains(name, "7d_oi")
}

func isClaudeOpusWeeklyWindow(window accounts.UsageWindow) bool {
	return strings.Contains(strings.ToLower(window.Name), "opus")
}

func isClaudeSonnetWeeklyWindow(window accounts.UsageWindow) bool {
	return strings.Contains(strings.ToLower(window.Name), "sonnet")
}

func clampUsagePercent(value float64) float64 {
	switch {
	case value < 0:
		return 0
	case value > 100:
		return 100
	default:
		return value
	}
}

func allOAuthRowsCooked(rows []srUsageRow) bool {
	seenOAuth := false
	for _, row := range rows {
		if row.provider != "" && row.provider != accounts.ProviderCodex {
			continue
		}
		if row.err != nil || row.authMode == accounts.AuthModeAPIKey {
			return false
		}
		if row.authMode != accounts.AuthModeOAuth {
			continue
		}
		seenOAuth = true
		if !row.cooked {
			return false
		}
	}
	return seenOAuth
}

func allOAuthRowsBlockedForNewSession(rows []srUsageRow) bool {
	seenOAuth := false
	for _, row := range rows {
		if row.provider != "" && row.provider != accounts.ProviderCodex {
			continue
		}
		if row.err != nil || row.authMode == accounts.AuthModeAPIKey {
			return false
		}
		if row.authMode != accounts.AuthModeOAuth {
			continue
		}
		seenOAuth = true
		if !spentRow(row) {
			return false
		}
	}
	return seenOAuth
}

func hasSwitchableUsageRows(rows []srUsageRow) bool {
	for _, row := range rows {
		if row.provider != "" && row.provider != accounts.ProviderCodex {
			continue
		}
		if row.err != nil {
			continue
		}
		if row.authMode == accounts.AuthModeAPIKey {
			return true
		}
		if row.authMode == accounts.AuthModeOAuth && !row.cooked && !row.tempCooked {
			return true
		}
	}
	return false
}

func ensureUsageRowSwitchable(program string, row srUsageRow) error {
	if err := codexSwitchRefusesProvider(program, row.email, row.provider); err != nil {
		return err
	}
	if row.cooked {
		return fmt.Errorf("cannot switch to %s: account is cooked (%s)", displayUsageAccountName(row), row.cookedReason)
	}
	if row.tempCooked {
		return fmt.Errorf("cannot switch to %s: account is temporarily cooked (%s)", displayUsageAccountName(row), row.tempCookedReason)
	}
	return nil
}

// ensureSwitchable refuses a switch to an account whose meters are spent, by the
// daemon's figures. Without any, or for an account that it does not read,
// nothing speaks against the switch.
func (r srRunner) ensureSwitchable(ctx context.Context, account accounts.StoredCodexAccount) error {
	if account.IsAPIKey() {
		return nil
	}
	rows, _, _ := r.localRows(ctx)
	for _, row := range rows {
		if usageProvider(row) == accounts.ProviderCodex && row.email == account.Email {
			return ensureUsageRowSwitchable(r.programOrSubrouter(), row)
		}
	}
	return nil
}

// rankUsageRows marks the first recommendable row of each heading in rank
// order (usageRowRankLess) as `rec`, then re-sorts every heading for display
// (usageRowWeekLess).
func rankUsageRows(rows []srUsageRow) {
	sortUsageRowsWithinHeadings(rows, usageRowRankLess)
	recommended := map[string]bool{}
	for i := range rows {
		group := usageProviderLabel(rows[i])
		rows[i].gtoRecommended = !recommended[group] && displayRecommendedForNewSession(rows[i])
		recommended[group] = recommended[group] || rows[i].gtoRecommended
	}
	sortUsageRowsWithinHeadings(rows, usageRowWeekLess)
}

// usageRowRankLess is the order that `sr pick` and `rec` go by, on the daemon's
// word alone: a row that works, one that it gives a new session, a plan before
// an API key, one that it drains before its roll, and the most left.
func usageRowRankLess(a, b srUsageRow) bool {
	if at, bt := usageRowStatusTier(a), usageRowStatusTier(b); at != bt {
		return at < bt
	}
	if at, bt := takesNewSession(a), takesNewSession(b); at != bt {
		return at
	}
	if ak, bk := a.authMode == accounts.AuthModeAPIKey, b.authMode == accounts.AuthModeAPIKey; ak != bk {
		return bk
	}
	if ad, bd := a.verdict != nil && a.verdict.Burndown, b.verdict != nil && b.verdict.Burndown; ad != bd {
		return ad
	}
	if a.headroom != b.headroom {
		return a.headroom > b.headroom
	}
	return a.email < b.email
}

// takesNewSession is the daemon's answer to a new session on the account. Where
// it gives none, only a spent meter speaks against one.
func takesNewSession(row srUsageRow) bool {
	return !row.cooked && !row.tempCooked && (row.verdict == nil || row.verdict.Eligible)
}

// spentRow is an account with nothing left on a meter that every model needs.
func spentRow(row srUsageRow) bool {
	return row.cooked || row.tempCooked || row.headroom <= 0
}

// leastLeft is the share left on the tightest of an account's own meters, 1
// without one.
func leastLeft(windows []accounts.UsageWindow) float64 {
	left := 1.0
	for _, window := range windows {
		if window.ExtraUsage == nil && !isModelScopedWindow(window) {
			left = min(left, 1-clampUsagePercent(window.UsedPercent)/100)
		}
	}
	return left
}

func sortUsageRowsWithinHeadings(rows []srUsageRow, less func(a, b srUsageRow) bool) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		ao, bo := usageProviderOrder(a), usageProviderOrder(b)
		if ao != bo {
			return ao < bo
		}
		// Every printed heading must occupy one contiguous run. Providers beyond
		// Codex and Claude share the broad ordering tier above, while Kimi further
		// splits OAuth subscriptions from API keys; comparing the actual heading
		// keeps those groups from interleaving by account label.
		if al, bl := usageProviderLabel(a), usageProviderLabel(b); al != bl {
			return al < bl
		}
		return less(a, b)
	})
}

// usageRowWeekLess lists a heading by time left in the week: the longest wait
// for the 7d column's reset first, so accounts about to roll sit at the
// bottom. A weekly reading with no reset time counts as 0 left; rows with no
// weekly reading follow, and rows in error come last.
func usageRowWeekLess(a, b srUsageRow) bool {
	inError := func(row srUsageRow) bool { return row.err != nil || usageRowStatusTier(row) == usageStatusTierFailed }
	if ae, be := inError(a), inError(b); ae != be {
		return be
	}
	aw, aok := usageRowWeeklyWindow(a)
	bw, bok := usageRowWeeklyWindow(b)
	if aok != bok {
		return aok
	}
	if aok {
		ar, br := aw.ResetAfterSeconds, bw.ResetAfterSeconds
		if ar < 0 {
			ar = 0
		}
		if br < 0 {
			br = 0
		}
		if ar != br {
			return ar > br
		}
		if aw.UsedPercent != bw.UsedPercent {
			return aw.UsedPercent < bw.UsedPercent
		}
	}
	if an, bn := displayUsageAccountName(a), displayUsageAccountName(b); an != bn {
		return an < bn
	}
	return a.email < b.email
}

func displayRecommendedForNewSession(row srUsageRow) bool {
	if row.cooked || row.tempCooked {
		return false
	}
	switch provider := usageProvider(row); {
	case provider == accounts.ProviderKimi && row.authMode == accounts.AuthModeOAuth:
		return row.err == nil && takesNewSession(row)
	case provider == accounts.ProviderQwenToken:
		healthUsable := row.providerHealth == "auth ok" ||
			(row.providerHealth == "" && (row.quotaStatus == "live" || row.quotaStatus == "partial"))
		return row.authMode == accounts.AuthModeAPIKey && healthUsable && (row.err == nil || qwenTelemetryOnlyFailure(row))
	case provider == accounts.ProviderGrok && row.authMode == accounts.AuthModeOAuth:
		// Grok currently exposes no live status/usage probe. A locally refreshable
		// token is not enough evidence to recommend it for a new session.
		return false
	case isKeyedProviderSection(provider):
		return row.err == nil && row.authMode == accounts.AuthModeAPIKey &&
			row.providerHealth == "auth ok" && row.quotaStatus != "exhausted"
	}
	return recommendedForNewSession(row)
}

// claudeCreditCooldownActive reports whether a Claude API-credit row is held
// out until its next bounded probe.
func claudeCreditCooldownActive(row srUsageRow) bool {
	return usageProvider(row) == accounts.ProviderClaude && row.creditsExhaustedUntil.After(time.Now())
}

func usageProvider(row srUsageRow) accounts.Provider {
	if row.provider == "" {
		return accounts.ProviderCodex
	}
	return row.provider
}

func usageProviderOrder(row srUsageRow) int {
	switch usageProvider(row) {
	case accounts.ProviderCodex:
		return 0
	case accounts.ProviderClaude:
		return 1
	default:
		return 2
	}
}

func usageProviderLabel(row srUsageRow) string {
	if usageProvider(row) == accounts.ProviderKimi {
		if row.authMode == accounts.AuthModeOAuth {
			return "Kimi subscription accounts"
		}
		return "Kimi API-key accounts"
	}
	switch usageProvider(row) {
	case accounts.ProviderCodex:
		return "Codex accounts"
	case accounts.ProviderClaude:
		return "Claude profiles"
	case accounts.ProviderQwenToken:
		return "Qwen accounts"
	default:
		return providerDisplayName(usageProvider(row)) + " accounts"
	}
}

// providerDisplayName renders a provider id as a section heading. Only the
// first letter is capitalized: a provider id is a single token that may carry
// its own hyphens ("qwen-token"), and title-casing every segment reads as two
// words that do not exist.
func providerDisplayName(provider accounts.Provider) string {
	name := string(provider)
	if name == "" {
		return ""
	}
	runes := []rune(name)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func recommendedForNewSession(row srUsageRow) bool {
	if row.provider != "" && row.provider != accounts.ProviderCodex {
		return false
	}
	if row.err != nil || row.cooked || row.tempCooked || claudeCreditCooldownActive(row) {
		return false
	}
	if row.authMode == accounts.AuthModeAPIKey {
		return true
	}
	return row.authMode == accounts.AuthModeOAuth && takesNewSession(row)
}

func (r srRunner) noAccountsConfigured() string {
	return fmt.Sprintf("No accounts configured. Run '%s add' to add one.", r.programOrSubrouter())
}

// displayUsageRows renders the table; program is the name the user typed,
// which the rows' repair hints name (usageRowErrorHint). Its callers say "no
// accounts" in their own words; the line below is only a guard, and names no
// command.
func displayUsageRows(out io.Writer, program string, rows []srUsageRow, numbered bool) {
	if len(rows) == 0 {
		fmt.Fprintln(out, "No accounts configured.")
		return
	}
	colored := colorEnabled(out)
	displayUsageRowsGrid(out, program, rows, numbered, false, colored)
}

// displayUsageRowsPerGroup renders the table with numbering that restarts at 1
// for each provider group. Use for the informational status view; the switch
// picker keeps global numbering because it selects an account by that index.
func displayUsageRowsPerGroup(out io.Writer, program string, rows []srUsageRow) {
	if len(rows) == 0 {
		fmt.Fprintln(out, "No accounts configured.")
		return
	}
	colored := colorEnabled(out)
	displayUsageRowsGrid(out, program, rows, true, true, colored)
}

func displayUsageRowsGrid(out io.Writer, program string, rows []srUsageRow, numbered, perGroupNumbers bool, colored bool) {
	fmt.Fprintln(out)
	identityCounts := map[string]int{}
	qwenShortWindow := map[string]bool{}
	qwenLongWindow := map[string]bool{}
	for i := range rows {
		row := &rows[i]
		if usageProvider(*row) != accounts.ProviderQwenToken {
			continue
		}
		group := usageProviderLabel(*row)
		if row.accountIdentity != "" {
			identityCounts[group+"\x00"+row.accountIdentity]++
		}
		if usageGridShortWindowCell(*row).Text != "" {
			qwenShortWindow[group] = true
		}
		if usageGridWindowCell(row.windows, isLongQuotaWindow).Text != "" {
			qwenLongWindow[group] = true
		}
	}
	for i := range rows {
		if usageProvider(rows[i]) == accounts.ProviderQwenToken {
			group := usageProviderLabel(rows[i])
			rows[i].showShortWindow = qwenShortWindow[group]
			rows[i].showLongWindow = qwenLongWindow[group]
			if rows[i].accountIdentity != "" {
				rows[i].displayAccount = rows[i].accountIdentity
				if identityCounts[group+"\x00"+rows[i].accountIdentity] > 1 {
					rows[i].displayAccount += " (" + displayUsageSavedAccountName(rows[i]) + ")"
				}
			}
		}
	}
	currentGroup := ""
	var columns []usageGridColumn
	accountRowIndex := 0
	groupRowIndex := 0
	for i, row := range rows {
		group := usageProviderLabel(row)
		if group != currentGroup {
			end := i + 1
			for end < len(rows) && usageProviderLabel(rows[end]) == group {
				end++
			}
			columns = usageGridColumnsForRows(out, numbered, rows[i:end])
			if currentGroup != "" {
				fmt.Fprintln(out)
			}
			groupLabel := group
			if usesUsageTable(row) {
				groupLabel = usageTableTitle(rows[i:end])
			}
			printUsageGridGroup(out, columns, groupLabel, colored)
			printUsageGridLine(out, columns, func(col usageGridColumn) usageGridCell {
				return usageGridCell{Text: col.Title, Style: ansiDim}
			}, colored, "")
			printUsageGridSeparator(out, columns, colored)
			currentGroup = group
			groupRowIndex = 0
		}
		rowIndex := ""
		if numbered {
			if perGroupNumbers {
				rowIndex = strconv.Itoa(groupRowIndex + 1)
			} else {
				rowIndex = strconv.Itoa(i + 1)
			}
		}
		values := usageGridValues(row, rowIndex)
		printUsageGridLine(out, columns, func(col usageGridColumn) usageGridCell {
			return values[col.Key]
		}, colored, usageGridRowStyle(accountRowIndex))
		accountRowIndex++
		groupRowIndex++
	}
	fmt.Fprintln(out)
	if usageRowsHaveErrors(rows) || usageRowsHaveRevokedClaude(rows) || slices.ContainsFunc(rows, loginEndsSoonRow) {
		for _, row := range rows {
			switch {
			case row.err != nil:
				fmt.Fprintf(out, "  %s %s: %s%s\n",
					style(colored, ansiBold+ansiWhite, displayUsageAccountName(row)),
					style(colored, ansiDim, "["+string(usageProvider(row))+"]"),
					style(colored, ansiRed, row.err.Error()),
					style(colored, ansiDim, usageRowErrorHint(row, program)))
			case revokedClaudeRow(row):
				// A revoked row is published with no error, so it needs its
				// own line: the Status cell can only say "revoked", and only
				// this line gives the date and names the command (PATCHES
				// §36, §113).
				fmt.Fprintf(out, "  %s %s: %s%s\n",
					style(colored, ansiBold+ansiWhite, displayUsageAccountName(row)),
					style(colored, ansiDim, "["+string(usageProvider(row))+"]"),
					style(colored, ansiRed, revokedLabel(row)+" since "+row.revokedSince.UTC().Format("01-02 15:04Z")),
					style(colored, ansiDim, " ("+revokedClaudeRepair(row)+")"))
			}
			if loginEndsSoonRow(row) {
				fmt.Fprintf(out, "  %s %s: %s%s\n",
					style(colored, ansiBold+ansiWhite, displayUsageAccountName(row)),
					style(colored, ansiDim, "["+string(usageProvider(row))+"]"),
					style(colored, ansiYellow, agentclaude.LoginEndWords(row.loginEndsAt)),
					style(colored, ansiDim, " ("+claudeUsageRowRepair(row)+")"))
			}
		}
		fmt.Fprintln(out)
	}
}

// revokedClaudeRow reports a Claude row whose credential Anthropic revoked.
func revokedClaudeRow(row srUsageRow) bool {
	return usageProvider(row) == accounts.ProviderClaude && !row.revokedSince.IsZero()
}

// loginEndsSoonRow reports a Claude row whose login still works and ends soon.
// One that has ended says so itself.
func loginEndsSoonRow(row srUsageRow) bool {
	return !revokedClaudeRow(row) && !authErrorNeedsReadd(row.err) && agentclaude.LoginEndsSoon(row.loginEndsAt, time.Now())
}

func usageRowsHaveRevokedClaude(rows []srUsageRow) bool {
	for _, row := range rows {
		if revokedClaudeRow(row) {
			return true
		}
	}
	return false
}

// revokedClaudeRepair is the repair for a revoked Claude credential, by the
// row's login (claudeUsageRowRepair, PATCHES §36): an OAuth login is signed in
// again in place, only a setup token is re-minted. An organization that
// disallows subscription logins is fixed by neither.
func revokedClaudeRepair(row srUsageRow) string {
	if row.revokedKind == "org_oauth_disallowed" {
		return "the organization disallows subscription logins; use another account"
	}
	return claudeUsageRowRepair(row)
}

// claudeListRow is the row that says that the list of the Claude accounts
// cannot be read. It is no account.
const claudeListRow = "claude.json"

// printAccountCountSummary prints a one-line total across providers so the user
// can see how many accounts are configured at a glance, e.g.
// "Total: 23 Codex accounts, 2 Claude profiles (25 accounts)".
func printAccountCountSummary(out io.Writer, rows []srUsageRow) {
	rows = slices.DeleteFunc(slices.Clone(rows), func(row srUsageRow) bool { return row.email == claudeListRow || row.email == unnamedRow })
	if len(rows) <= 1 {
		return
	}
	order := []accounts.Provider{}
	counts := map[accounts.Provider]int{}
	for _, row := range rows {
		p := usageProvider(row)
		if _, seen := counts[p]; !seen {
			order = append(order, p)
		}
		counts[p]++
	}
	parts := make([]string, 0, len(order))
	for _, p := range order {
		parts = append(parts, fmt.Sprintf("%d %s", counts[p], providerCountNoun(p, counts[p])))
	}
	colored := colorEnabled(out)
	summary := fmt.Sprintf("Total: %s (%d accounts)", strings.Join(parts, ", "), len(rows))
	fmt.Fprintln(out, style(colored, ansiDim, summary))
}

func providerCountNoun(provider accounts.Provider, n int) string {
	switch provider {
	case accounts.ProviderCodex:
		return "Codex"
	case accounts.ProviderClaude:
		if n == 1 {
			return "Claude profile"
		}
		return "Claude profiles"
	default:
		return strings.Title(string(provider))
	}
}

// usageRowErrorHint is the repair a row's error footnote ends with, naming
// program, the name the user typed, where the repair is a Codex or keyed
// command.
func usageRowErrorHint(row srUsageRow, program string) string {
	if claudeAccountOnHold(row.err) {
		return " (restricted by Anthropic; use another account)"
	}
	if row.err == nil || !authErrorNeedsReadd(row.err) {
		return ""
	}
	switch provider := usageProvider(row); {
	case provider == accounts.ProviderClaude:
		return " (" + claudeUsageRowRepair(row) + ")"
	case row.authMode == accounts.AuthModeAPIKey && isKeyedProviderSection(provider):
		return " (re-add" + serverRowRepairPlace(row) + " with: " + program + " add-key --provider " + string(provider) + ")"
	case provider == accounts.ProviderCodex:
		return " (" + codexUsageRowRepair(row, program) + ")"
	}
	return " (re-add with: " + providerReaddCommand(usageProvider(row)) + ")"
}

// codexUsageRowRepair names the command that gives one Codex row a working
// credential. An API key is replaced with add-key. An OAuth login is the
// isolated add pinned to the row's login email; a server's row is repaired
// on that server, as a Claude row is (claudeUsageRowRepair), and only a
// machine holding remote.key may say so (PATCHES §17). Hosted storage's add
// is the same command, run against that storage.
func codexUsageRowRepair(row srUsageRow, program string) string {
	if row.authMode == accounts.AuthModeAPIKey {
		return "re-add" + serverRowRepairPlace(row) + " with: " + program + " add-key"
	}
	return "re-add" + serverRowRepairPlace(row) + " with: " + codexAddCommand(program, codexRowLoginEmail(row))
}

// serverRowRepairPlace is " on that server" for a server's row, whose
// repair runs there, and "" for this machine's rows and hosted storage's,
// whose add is run here against that storage. Only a machine holding
// remote.key names a server (PATCHES §17).
func serverRowRepairPlace(row srUsageRow) string {
	if row.fromServer && !row.hostedAccount && remoteUnlocked() {
		return " on that server"
	}
	return ""
}

// codexRowLoginEmail is the login email a Codex row shows or was read
// with, "" when it has none that is an address: a stored key may be an
// opaque codex-owner-<hash>, which no add can pin.
func codexRowLoginEmail(row srUsageRow) string {
	for _, candidate := range []string{row.loginEmail, row.displayAccount, row.email} {
		if email := pinnableCodexEmail(candidate); email != "" {
			return email
		}
	}
	return ""
}

// claudeUsageRowRepair names the command that revives one Claude row's login,
// with the row's own profile name (PATCHES §36). Since the 2026-09 grammar
// (§22) the two Claude logins are repaired differently: a dead OAuth refresh
// token (invalid_grant, a failed refresh, a 401) is signed in again in place
// with `sr claude addr <name>`, and only a one-year setup token is re-minted
// with `sr claude add <name>`. The hint used to say `sr add claude` for every
// Claude row -- the setup-token verb, with no name, which refuses without one
// -- and on 2026-09-27 following it minted setup tokens for OAuth accounts.
//
// A row is judged by its error: only an expired setup token says so, and a
// setup token never refreshes, so everything else is an OAuth login. A server's account is
// a profile on that server, so the hint says to run the command there. The
// same command on this machine reaches that server only with remote.key and
// when it is the one configured server holding the name (PATCHES §109);
// otherwise it signs in a new local profile and leaves the server's copy dead.
// It names the server's profile ID, never the row's email: the email is the
// account's address from .claude.json, and `sr claude addr <email>` on the
// server would sign a NEW profile in under that name and leave the dead one in
// the pool.
func claudeUsageRowRepair(row srUsageRow) string {
	if row.hostedAccount {
		// Hosted cmux storage: there `sr add claude` is the storage's own add
		// (cloudAccountAdd), the only way an account reaches it.
		return "re-add with: sr add claude"
	}
	name, where := row.claudeProfile, ""
	if name == "" {
		name, where = row.serverClaudeProfile, " on that server"
	}
	if name == "" {
		// A server that sent no ID: say what goes there rather than guess.
		name = "<name>"
	}
	if row.err != nil && strings.Contains(strings.ToLower(row.err.Error()), "setup token expired") {
		return "re-add" + where + " with: sr claude add " + name
	}
	return "re-auth" + where + " with: sr claude addr " + name
}

func providerReaddCommand(provider accounts.Provider) string {
	switch provider {
	default:
		return "sr add"
	}
}

func authErrorNeedsReadd(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "permission denied") {
		return false // the login is there, and its file's rights are what is wrong
	}
	for _, marker := range []string{"unauthorized", "invalid_grant", "reauth", "refresh failed", "access_expired", "setup token expired", "cannot be read from"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return saysStatus(msg, "401")
}

// saysStatus reports an error text that names an HTTP status, as "HTTP 401" and
// "401 Unauthorized" do. Inside a longer word, such as the path of a file, the
// same digits stand by chance.
func saysStatus(text, status string) bool {
	words := strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(`()[]{}:;,"'`, r) })
	return slices.ContainsFunc(words, func(word string) bool { return strings.TrimSuffix(word, ".") == status })
}

// usageStatusTierFailed is usageRowStatusTier's last tier: a failed usage
// read, a rejected credential or key, a revoked login.
const usageStatusTierFailed = 6

// usageRowStatusTier keeps rows that need human attention out of the usable
// portion of the table. A headerless 429 is a telemetry throttle, not proof
// that quota is exhausted, so it belongs in the low-signal tail after rows
// with authoritative quota state. Authentication failures remain last because
// they require re-verification before the account can be considered usable.
func usageRowStatusTier(row srUsageRow) int {
	if !row.revokedSince.IsZero() {
		return usageStatusTierFailed
	}
	if claudeCreditCooldownActive(row) {
		return 3
	}
	if row.tempCooked {
		return 3
	}
	if row.cooked {
		return 4
	}
	if row.usageThrottled || (row.err != nil && serverUsageThrottleError(row.err.Error())) {
		return 5
	}
	if row.err != nil || (row.authChecked && !row.authValid) || usageRowProviderFailure(row) {
		return usageStatusTierFailed
	}
	return 0
}

// usageRowProviderFailure recognizes an explicit provider/key failure even
// when the status probe recorded it as providerHealth rather than err.
func usageRowProviderFailure(row srUsageRow) bool {
	switch strings.ToLower(strings.TrimSpace(row.providerHealth)) {
	case "", "auth ok", "ok", "ready", "stored", "not checked":
		return false
	default:
		return true
	}
}

// printUsageGridGroup prints a group's title as wide as its table, or wider
// when the title needs it and the terminal has room: a Claude or Codex title
// carries the group's plan (PATCHES §113), which a narrow table must not cut.
func printUsageGridGroup(out io.Writer, columns []usageGridColumn, label string, colored bool) {
	width := max(usageGridWidth(columns), runewidth.StringWidth(label))
	if termWidth := terminalColumns(out); termWidth > 0 {
		width = min(width, max(termWidth, usageGridWidth(columns)))
	}
	fmt.Fprintln(out, style(colored, ansiBold+ansiDim, fitCell(label, width)))
}

func usageGridColumnsForRows(out io.Writer, numbered bool, rows []srUsageRow) []usageGridColumn {
	if len(rows) == 0 {
		return nil
	}
	row := rows[0]
	provider := usageProvider(row)
	termWidth := terminalColumns(out)
	if usesUsageTable(row) {
		return usageTableColumns(rows, numbered, termWidth)
	}
	accountWidth := 22
	planWidth := 8
	stateWidth := 10
	pickWidth := 22
	creditsWidth := 7
	if termWidth < 100 {
		accountWidth = 20
		planWidth = 6
		stateWidth = 14
		pickWidth = 16
	}

	columns := []usageGridColumn{}
	if numbered {
		columns = append(columns, usageGridColumn{Key: "#", Title: "#", Width: 3})
	}
	columns = append(columns,
		usageGridColumn{Key: "Account", Title: "Account", Width: accountWidth},
		usageGridColumn{Key: "Plan", Title: "Plan", Width: planWidth},
		usageGridColumn{Key: "State", Title: "State", Width: stateWidth},
		usageGridColumn{Key: "Pick", Title: "Use", Width: pickWidth},
	)
	if provider == accounts.ProviderKimi && row.authMode == accounts.AuthModeOAuth {
		columns = dropUsageGridColumn(columns, "Pick")
		columns = dropUsageGridColumn(columns, "Plan")
		columns = append(columns,
			usageGridColumn{Key: "5h", Title: "5h", Width: 12},
			usageGridColumn{Key: "Weekly", Title: "Weekly", Width: 12},
		)
	} else if provider == accounts.ProviderKimi && row.authMode == accounts.AuthModeAPIKey && row.quotaUsageKnown {
		columns = append(columns,
			usageGridColumn{Key: "5h", Title: "5h", Width: 12},
			usageGridColumn{Key: "Weekly", Title: "Weekly", Width: 12},
		)
	} else if provider == accounts.ProviderQwenToken && row.authMode == accounts.AuthModeAPIKey {
		// Token Plan names are longer than the generic API-key plan labels, while
		// their Use text is compact. Reserve enough space to show Lite, Standard,
		// and Pro without truncating the vendor-owned plan identity.
		for i := range columns {
			switch columns[i].Key {
			case "Plan":
				columns[i].Width = 19
			case "Pick":
				columns[i].Width = 18
			}
		}
		if row.showShortWindow {
			columns = append(columns, usageGridColumn{Key: "5h", Title: "5h", Width: 12})
		}
		if row.showLongWindow {
			columns = append(columns, usageGridColumn{Key: "7d", Title: "7d", Width: 12})
		}
	} else if isKeyedProviderSection(provider) {
		// API-key providers without a quota API use the same compact account,
		// plan, routing-state, and use vocabulary as the subscription tables.
		// Do not substitute model/endpoint inventory for unavailable quota data.
		if usageGridRowsHaveValue(rows, "Credits") {
			columns = appendUsageGridColumnIfFits(columns, usageGridColumn{Key: "Credits", Title: "$", Width: creditsWidth}, termWidth)
		}
	}

	extra := termWidth - usageGridWidth(columns)
	if extra <= 0 {
		return columns
	}
	extra = widenUsageGridColumnForRows(columns, rows, "Plan", extra, 16)
	extra = widenUsageGridColumnForRows(columns, rows, "Account", extra, 36)
	extra = widenUsageGridColumnForRows(columns, rows, "Pick", extra, 34)
	extra = widenUsageGridColumnForRows(columns, rows, "Session", extra, 12)
	extra = widenUsageGridColumnForRows(columns, rows, "Weekly", extra, 12)
	extra = widenUsageGridColumnForRows(columns, rows, "State", extra, 20)
	_ = widenUsageGridColumn(columns, "7d", extra, 12)
	return columns
}

func shrinkUsageGridColumnsToFit(columns []usageGridColumn, termWidth int, priority []string) {
	overflow := usageGridWidth(columns) - termWidth
	if termWidth <= 0 || overflow <= 0 {
		return
	}
	for _, key := range priority {
		for i := range columns {
			if columns[i].Key != key {
				continue
			}
			minimum := max(1, runewidth.StringWidth(columns[i].Title))
			shrink := min(overflow, columns[i].Width-minimum)
			columns[i].Width -= shrink
			overflow -= shrink
			break
		}
		if overflow == 0 {
			return
		}
	}
}

func usageGridDesiredWidth(rows []srUsageRow, key, title string, capWidth int) int {
	desired := runewidth.StringWidth(title)
	for _, row := range rows {
		desired = max(desired, runewidth.StringWidth(usageGridValues(row, "")[key].Text))
	}
	if capWidth <= 0 {
		return desired
	}
	return min(desired, capWidth)
}

func usageGridRowsHaveValue(rows []srUsageRow, key string) bool {
	for _, row := range rows {
		if usageGridValues(row, "")[key].Text != "" {
			return true
		}
	}
	return false
}

func widenUsageGridColumnForRows(columns []usageGridColumn, rows []srUsageRow, key string, extra, capWidth int) int {
	desired := 0
	for _, row := range rows {
		desired = max(desired, runewidth.StringWidth(usageGridValues(row, "")[key].Text))
	}
	desired = min(desired, capWidth)
	return widenUsageGridColumn(columns, key, extra, desired)
}

func usageGridValues(row srUsageRow, rowIndex string) map[string]usageGridCell {
	_, status := usageRowStatus(row)
	return map[string]usageGridCell{
		"#":          {Text: rowIndex, Style: ansiDim},
		"Account":    {Text: displayUsageAccountName(row), Style: ansiBold + ansiWhite},
		"Plan":       {Text: usagePlanLabel(row), Style: ansiDim},
		"Login":      {Text: row.accountIdentity, Style: ansiDim},
		"State":      {Text: usageGridState(row), Style: usageGridStateColor(row)},
		"Key ID":     {Text: row.keyFingerprint, Style: ansiDim},
		"Sessions":   {Text: usageGridSessions(row), Style: ansiDim},
		"Models":     {Text: usageGridModels(row), Style: ansiDim},
		"Endpoints":  {Text: strings.Join(proxy.ProviderEndpoints(row.provider), " "), Style: ansiDim},
		"Quota":      {Text: usageGridProviderQuota(row), Style: ansiDim},
		"Pick":       {Text: compactPickReason(row), Style: usageGridPickColor(row)},
		"5h":         usageGridProviderShortWindowCell(row),
		"7d":         usageGridProviderLongWindowCell(row),
		"Reset":      usageGridResetCell(row),
		"ResetShort": usageGridResetCellUndated(row),
		"Credits":    usageGridCreditsCell(row),
		"Detail":     usageGridClaudeDetailCell(row),
		"Session":    usageGridWindowCell(row.windows, isClaudeSessionWindow),
		"Weekly":     usageGridWindowCell(row.windows, isClaudeWeeklyWindow),
		// The Claude and Codex table's cells (sr_status_table.go, PATCHES §113).
		"Week":            usageTablePercentCell(row.windows, accountWideWindow(isLongQuotaWindow)),
		"Fable":           usageTableMeterCell(row, isClaudeOAuthAppsWeeklyWindow),
		"Opus":            usageTableMeterCell(row, isClaudeOpusWeeklyWindow),
		"Sonnet":          usageTableMeterCell(row, isClaudeSonnetWeeklyWindow),
		"Short":           usageTablePercentCell(row.windows, accountWideWindow(isShortQuotaWindow)),
		"Rolls":           usageTableRollsCell(row),
		"Status":          status,
		"Spend":           usageTableSpendCell(row),
		"Extra":           usageGridClaudeExtraCell(row),
		"Credit":          usageGridClaudeCreditCell(row),
		"ExtraAutoReload": usageGridClaudeExtraAutoReloadCell(row),
	}
}

// usageGridClaudeCreditCell shows a Claude API key's free credit:
// "$187.20/$200 left, exp 10-24, behind, promoted" (expiry date in UTC). A "~" marks a defaulted
// grant or expiry (set the real one with `sr key-credit set`).
func usageGridClaudeCreditCell(row srUsageRow) usageGridCell {
	credit := row.credit
	if credit == nil {
		return usageGridCell{}
	}
	text := fmt.Sprintf("$%.2f/$%.0f left, exp %s", credit.RemainingUSD, credit.GrantUSD, credit.ExpiresAt.UTC().Format("01-02"))
	if credit.Defaulted {
		text += "~"
	}
	if credit.Pace != "" {
		text += ", " + credit.Pace
	}
	style := ansiDim
	if credit.Promoted {
		style = ansiYellow
	}
	return usageGridCell{Text: text, Style: style}
}

// revokedLabel names a dead Claude credential for the table: "revoked" for
// a revoked OAuth token, "org disabled" when the organization no longer
// allows OAuth.
func revokedLabel(row srUsageRow) string {
	if row.revokedKind == "org_oauth_disallowed" {
		return "org disabled"
	}
	return "revoked"
}

// usageGridClaudeDetailCell is a Claude API key's credit grant, in the
// table's last column: "$187.20/$200 exp 10-24". A revoked login is named in
// Status, and the line under the table gives its date and repair (PATCHES
// §113: one fact, one place).
func usageGridClaudeDetailCell(row srUsageRow) usageGridCell {
	credit := row.credit
	if credit == nil {
		return usageGridCell{}
	}
	text := fmt.Sprintf("$%.2f/$%.0f exp %s", credit.RemainingUSD, credit.GrantUSD, credit.ExpiresAt.UTC().Format("01-02"))
	if credit.Defaulted {
		text += "~"
	}
	style := ansiDim
	if credit.Promoted {
		style = ansiYellow
	}
	return usageGridCell{Text: text, Style: style}
}

// claudeExtraUsageForRow finds the account's paid-usage metadata, whether the
// server exposed it directly or on the synthetic "extra" window.
func claudeExtraUsageForRow(row srUsageRow) *accounts.ExtraUsageInfo {
	if row.extraUsage != nil {
		return row.extraUsage
	}
	for i := range row.windows {
		if row.windows[i].ExtraUsage != nil {
			return row.windows[i].ExtraUsage
		}
	}
	return nil
}

// usageGridClaudeExtraCell is the Claude table's one "Extra usage" cell. A
// known-off account says so (with Anthropic's reason). Otherwise the cell
// shows the most useful dollar figure sr knows: a prepaid balance, over the
// monthly cap when known ("$3.74/$50.00"; the OAuth usage API has only ever
// returned null for the balance), or Claude's "Monthly spend limit: $X of $Y"
// metered spend. "on" means enabled with no figures, and "?" is reserved for
// knowing nothing at all.
func usageGridClaudeExtraCell(row srUsageRow) usageGridCell {
	extra := claudeExtraUsageForRow(row)
	if extra == nil {
		// Older native and hosted servers exposed only the synthetic percentage
		// window. Keep that useful status until every server carries balances.
		for _, window := range row.windows {
			if strings.Contains(strings.ToLower(window.Name), "extra") {
				return usageGridWindowStatusCell(window)
			}
		}
		return usageGridCell{}
	}
	if !extra.EnablementUnknown && !extra.IsEnabled {
		text := "off"
		if reason := humanizeClaudeExtraDisabledReason(extra.DisabledReason); reason != "" {
			text = "off · " + reason
		}
		return usageGridCell{Text: text, Style: ansiDim}
	}
	if extra.CreditsBalance != nil {
		balance := *extra.CreditsBalance / 100
		styleName := ansiGreen
		if balance <= 0 {
			styleName = ansiYellow
		}
		if extra.MonthlyLimit == nil {
			return usageGridCell{Text: fmt.Sprintf("$%.2f", balance), Style: styleName}
		}
		return usageGridCell{Text: fmt.Sprintf("$%.2f/$%.2f", balance, *extra.MonthlyLimit/100), Style: styleName}
	}
	if extra.MonthlyLimit != nil && extra.UsedCredits != nil {
		limit := *extra.MonthlyLimit / 100
		used := *extra.UsedCredits / 100
		styleName := ansiGreen
		if limit-used <= 0 {
			styleName = ansiYellow
		}
		return usageGridCell{Text: fmt.Sprintf("$%.2f/$%.2f", used, limit), Style: styleName}
	}
	if extra.IsEnabled {
		return usageGridCell{Text: "on", Style: ansiGreen}
	}
	return usageGridCell{Text: "?", Style: ansiYellow}
}

func usageGridClaudeExtraAutoReloadCell(row srUsageRow) usageGridCell {
	extra := claudeExtraUsageForRow(row)
	if extra == nil || !extra.IsEnabled || extra.AutoReload == nil {
		return usageGridCell{}
	}
	if *extra.AutoReload {
		return usageGridCell{Text: "on", Style: ansiGreen}
	}
	return usageGridCell{Text: "off", Style: ansiDim}
}

func humanizeClaudeExtraDisabledReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case "":
		return ""
	case "out_of_credits":
		return "out of credits"
	case "spend_limit_reached":
		return "spend limit reached"
	default:
		return strings.ReplaceAll(reason, "_", " ")
	}
}

func usageGridPlan(row srUsageRow) string {
	if usageProvider(row) == accounts.ProviderQwenToken {
		plan := strings.TrimSpace(row.planType)
		if plan == "" || strings.HasPrefix(strings.ToLower(plan), "token plan") {
			return plan
		}
		return "Token Plan " + plan
	}
	if row.authMode != accounts.AuthModeAPIKey || !isKeyedProviderSection(usageProvider(row)) || usageProvider(row) == accounts.ProviderQwenToken {
		return row.planType
	}
	lower := strings.ToLower(row.planType)
	if strings.Contains(lower, "credit") {
		return "credits"
	}
	return "API key"
}

func usageGridSessions(row srUsageRow) string {
	if !row.sessionsKnown {
		return "?"
	}
	return strconv.Itoa(row.assignedSessions)
}

func usageGridProviderQuota(row srUsageRow) string {
	if row.quotaStatus != "" {
		return row.quotaStatus
	}
	switch usageProvider(row) {
	case accounts.ProviderKimi:
		return "OAuth only"
	case accounts.ProviderQwen, accounts.ProviderQwenToken, accounts.ProviderQwenAnthropic:
		return "console only"
	default:
		return "not exposed"
	}
}

func usageGridProviderShortWindowCell(row srUsageRow) usageGridCell {
	return usageGridShortWindowCell(row)
}

func usageGridProviderLongWindowCell(row srUsageRow) usageGridCell {
	window, ok := usageRowWeeklyWindow(row)
	if !ok {
		return usageGridCell{}
	}
	return usageGridWindowStatusCell(window)
}

// usageRowWeeklyWindow is the window the 7d column prints, and the one
// usageRowWeekLess orders rows by.
func usageRowWeeklyWindow(row srUsageRow) (accounts.UsageWindow, bool) {
	weekly := accountWideWindow(isLongQuotaWindow)
	for _, window := range row.windows {
		if weekly(window) {
			return window, true
		}
	}
	return accounts.UsageWindow{}, false
}

func usageGridResetCell(row srUsageRow) usageGridCell {
	if usageProvider(row) == accounts.ProviderClaude {
		return resetFromClaimCell(row, usageGridClaudeResetCell(row, true))
	}
	return resetFromClaimCell(row, usageGridCodexResetCell(row))
}

// usageGridResetCellUndated is the reset cell without a use-by date, for a
// table too narrow to carry one.
func usageGridResetCellUndated(row srUsageRow) usageGridCell {
	if usageProvider(row) == accounts.ProviderClaude {
		return resetFromClaimCell(row, usageGridClaudeResetCell(row, false))
	}
	return resetFromClaimCell(row, usageGridCodexResetCell(row))
}

// resetFromClaimCell marks a reset cell read from a block the daemon knows
// from the account's last landed claim, not from a reading: "1 Fable 3/9^",
// "0^" when the claim used the last one (PATCHES §102). No automatic claim
// goes by such a block.
func resetFromClaimCell(row srUsageRow, cell usageGridCell) usageGridCell {
	if row.resetsFromClaim && cell.Text != "" {
		cell.Text += "^"
	}
	return cell
}

// usageGridClaudeResetCell reads a Claude account's saved usage-limit reset
// (complimentary_reset with Source "cedar_ember", PATCHES §46): "1 left" (with
// its use-by date when dated), "1 left !elig" (held, but Anthropic calls the
// account ineligible), "not elig" (another ineligible_reason), "n/a" (a
// token that cannot read it), and "?" when nothing was read -- an old daemon,
// a failed read, Anthropic's own "unavailable", or a usage answer without the
// block. An account with none left -- used, expired, or never granted --
// prints nothing (PATCHES §113), so "?" is never "none". Resets that clear
// only the Fable limit are named as such (PATCHES §64): "2 Fable 3/9" when
// every reset left is one, "1 +1F 12/10" (one reset that clears the week, one
// Fable reset) when both kinds are left.
func usageGridClaudeResetCell(row srUsageRow, dated bool) usageGridCell {
	if row.authMode != accounts.AuthModeOAuth {
		return usageGridCell{}
	}
	info := row.complimentaryReset
	if info == nil || (info.Source != "" && info.Source != agentclaude.ResetProgram) {
		return usageGridCell{Text: "?", Style: ansiDim}
	}
	if info.Status == "unreadable" || info.IneligibleReason == agentclaude.ResetUnreadableReason {
		return usageGridCell{Text: "n/a", Style: ansiDim}
	}
	if !info.Known {
		return usageGridCell{Text: "?", Style: ansiDim}
	}
	eligible := info.Eligible == nil || *info.Eligible
	if info.Remaining != nil && *info.Remaining > 0 {
		if !eligible {
			// Held, but Anthropic will not honour it from here: said in
			// words, not only by color, so piped output and agents see it.
			if dated {
				return usageGridCell{Text: fmt.Sprintf("%d left !elig", *info.Remaining), Style: ansiDim}
			}
			return usageGridCell{Text: "not elig", Style: ansiDim}
		}
		fable := info.RemainingByKind[string(agentclaude.ResetKindFable)]
		expiresAt := info.ExpiresAt
		text := fmt.Sprintf("%d left", *info.Remaining)
		switch {
		case fable >= *info.Remaining:
			text = fmt.Sprintf("%d Fable", fable)
		case fable > 0:
			text = fmt.Sprintf("%d +%dF", *info.Remaining-fable, fable)
			if info.WeekHeldUntil != "" {
				expiresAt = info.WeekHeldUntil
			}
		}
		if dated {
			if expires, ok := agentclaude.ParseResetTime(expiresAt); ok {
				text += " " + expires.Local().Format("1/2")
			}
			if info.ReadAt != "" {
				text += ", read " + formatAge(info.ReadAt)
			}
		}
		return usageGridCell{Text: text, Style: ansiGreen}
	}
	if info.Status == "expired" || (info.Total != nil && *info.Total > 0) {
		return noResetsLeftCell(row)
	}
	if !eligible && info.IneligibleReason != "" && info.IneligibleReason != "no_grant" {
		return usageGridCell{Text: "not elig", Style: ansiDim}
	}
	return noResetsLeftCell(row)
}

// noResetsLeftCell is the reset cell of an account with none left: blank,
// or "0^" when the account's last landed claim used the last one (PATCHES
// §102, §113).
func noResetsLeftCell(row srUsageRow) usageGridCell {
	if row.resetsFromClaim {
		return usageGridCell{Text: "0", Style: ansiYellow}
	}
	return usageGridCell{}
}

func usageGridCodexResetCell(row srUsageRow) usageGridCell {
	if usageProvider(row) != accounts.ProviderCodex || row.authMode != accounts.AuthModeOAuth {
		return usageGridCell{}
	}
	info := row.complimentaryReset
	if info == nil || !info.Known {
		return usageGridCell{Text: "unknown", Style: ansiDim}
	}
	if info.Eligible != nil && !*info.Eligible {
		return usageGridCell{Text: "not elig", Style: ansiDim}
	}
	// Prefer the concrete count over a bare "avail" so >1 credits are visible.
	if info.Remaining != nil {
		if *info.Remaining > 0 {
			text := fmt.Sprintf("%d left", *info.Remaining)
			if expires, ok := soonestReadCreditExpiry(row.resets); ok {
				text += " " + expires.Local().Format("1/2")
			}
			return usageGridCell{Text: text, Style: ansiGreen}
		}
		return noResetsLeftCell(row)
	}
	if info.Available {
		return usageGridCell{Text: "avail", Style: ansiGreen}
	}
	if info.Consumed {
		return noResetsLeftCell(row)
	}
	if strings.TrimSpace(info.Status) != "" {
		return usageGridCell{Text: compactResetStatus(info.Status), Style: ansiDim}
	}
	return usageGridCell{Text: "unknown", Style: ansiDim}
}

// soonestReadCreditExpiry is the soonest expiry the daemon read from a Codex
// account's credit list (PATCHES §91.2): "3 left 12/14". A date it has not
// read is not one; the last good read's dates are.
func soonestReadCreditExpiry(resets []accounts.HeldReset) (time.Time, bool) {
	var soonest time.Time
	for _, entry := range resets {
		if entry.Expiry != accounts.ResetExpiryRead && entry.Expiry != accounts.ResetExpiryLastGood {
			continue
		}
		if expires, ok := entry.Expires(); ok && (soonest.IsZero() || expires.Before(soonest)) {
			soonest = expires
		}
	}
	return soonest, !soonest.IsZero()
}

func compactResetStatus(status string) string {
	status = strings.ToLower(strings.TrimSpace(status))
	status = strings.ReplaceAll(status, "_", " ")
	if len(status) <= 8 {
		return status
	}
	return status[:8]
}

type usageGridColumn struct {
	Key   string
	Title string
	Width int
	// Lead is a percent column's width for the percent (PATCHES §113): the
	// title and each cell's Text stand right-aligned in it, and a cell's
	// Note follows. 0 is a left-aligned column.
	Lead int
}

type usageGridCell struct {
	Text  string
	Style string
	// Note follows Text in a percent column: a meter's own roll time,
	// "(2h25m)".
	Note string
}

func usageGridWidth(columns []usageGridColumn) int {
	if len(columns) == 0 {
		return 0
	}
	width := 2 * (len(columns) - 1)
	for _, col := range columns {
		width += col.Width
	}
	return width
}

func appendUsageGridColumnIfFits(columns []usageGridColumn, column usageGridColumn, termWidth int) []usageGridColumn {
	next := append(append([]usageGridColumn{}, columns...), column)
	if termWidth <= 0 || usageGridWidth(next) <= termWidth {
		return next
	}
	return columns
}

func widenUsageGridColumn(columns []usageGridColumn, title string, extra int, maxWidth int) int {
	if extra <= 0 {
		return 0
	}
	for i := range columns {
		if columns[i].Key != title {
			continue
		}
		add := min(extra, maxWidth-columns[i].Width)
		if add > 0 {
			columns[i].Width += add
			extra -= add
		}
		return extra
	}
	return extra
}

func printUsageGridLine(out io.Writer, columns []usageGridColumn, value func(usageGridColumn) usageGridCell, colored bool, rowStyle string) {
	for i, col := range columns {
		if i > 0 {
			fmt.Fprint(out, style(colored, rowStyle, "  "))
		}
		cell := value(col)
		text := usageGridCellText(cell, col)
		if cell.Style != "" || rowStyle != "" {
			text = style(colored, rowStyle+cell.Style, text)
		}
		fmt.Fprint(out, text)
	}
	fmt.Fprintln(out)
}

// usageGridCellText is a cell fitted to its column: left-aligned, or in a
// percent column its Text right-aligned in the column's Lead and its Note
// after it.
func usageGridCellText(cell usageGridCell, col usageGridColumn) string {
	value := cell.Text
	if cell.Note != "" {
		value += " " + cell.Note
	}
	if col.Lead <= 0 {
		return fitCell(value, col.Width)
	}
	indent := min(col.Width, max(0, col.Lead-runewidth.StringWidth(cell.Text)))
	return strings.Repeat(" ", indent) + fitCell(value, col.Width-indent)
}

func usageGridRowStyle(rowIndex int) string {
	if rowIndex%2 == 1 {
		return ansiBGRowAlt
	}
	return ""
}

func printUsageGridSeparator(out io.Writer, columns []usageGridColumn, colored bool) {
	for i, col := range columns {
		if i > 0 {
			fmt.Fprint(out, "  ")
		}
		fmt.Fprint(out, style(colored, ansiDim, strings.Repeat("─", col.Width)))
	}
	fmt.Fprintln(out)
}

// usageGridState is the State cell of the providers beside Claude and Codex,
// whose one Status cell is usageRowStatus.
func usageGridState(row srUsageRow) string {
	if row.usageThrottled {
		if row.err != nil {
			return "error"
		}
		if row.active {
			return "active, throttled"
		}
		return "throttled"
	}
	if usageProvider(row) == accounts.ProviderGrok && row.authMode == accounts.AuthModeOAuth {
		var states []string
		if row.active || (row.sessionsKnown && row.assignedSessions > 0) {
			states = append(states, "active")
		}
		if row.err != nil {
			states = append(states, "error")
		} else if row.providerHealth != "" && !row.active {
			states = append(states, row.providerHealth)
		}
		if len(states) == 0 {
			return "stored"
		}
		return strings.Join(states, ", ")
	}
	if usageProvider(row) == accounts.ProviderKimi && row.authMode == accounts.AuthModeOAuth {
		var states []string
		if row.active || (row.sessionsKnown && row.assignedSessions > 0) {
			states = append(states, "active")
		}
		if row.gtoRecommended {
			states = append(states, "rec")
		}
		if row.cooked {
			states = append(states, "cooked")
		} else if row.tempCooked {
			states = append(states, "temp")
		}
		if row.err != nil {
			states = append(states, "error")
		}
		if len(states) == 0 {
			return "ready"
		}
		return strings.Join(states, ", ")
	}
	if usageProvider(row) == accounts.ProviderQwenToken && row.authMode == accounts.AuthModeAPIKey {
		if row.providerHealth != "" && row.providerHealth != "auth ok" {
			return row.providerHealth
		}
		var states []string
		if row.active || (row.sessionsKnown && row.assignedSessions > 0) {
			states = append(states, "active")
		}
		if row.gtoRecommended {
			states = append(states, "rec")
		}
		if row.err != nil && !qwenTelemetryOnlyFailure(row) {
			states = append(states, "error")
		}
		if len(states) > 0 {
			return strings.Join(states, ", ")
		}
		if row.providerHealth == "auth ok" {
			return "ready"
		}
		if row.quotaStatus == "live" || row.quotaStatus == "partial" {
			return "quota live"
		}
		if row.quotaStatus != "" {
			return row.quotaStatus
		}
		return "unchecked"
	}
	if isKeyedProviderSection(usageProvider(row)) && row.authMode == accounts.AuthModeAPIKey {
		if row.providerHealth != "" && row.providerHealth != "auth ok" {
			return row.providerHealth
		}
		var states []string
		if row.active || (row.sessionsKnown && row.assignedSessions > 0) {
			states = append(states, "active")
		}
		if row.quotaStatus == "exhausted" {
			states = append(states, "exhausted")
		}
		if row.gtoRecommended {
			states = append(states, "rec")
		}
		if row.err != nil {
			states = append(states, "error")
		}
		if len(states) > 0 {
			return strings.Join(states, ", ")
		}
		if row.providerHealth == "auth ok" {
			return "ready"
		}
		return "unchecked"
	}
	// For a keyed provider the useful state is whether the key still works,
	// not the Codex scheduler's view of it: none of the Codex states apply to a
	// vendor that publishes no quota.
	if row.providerHealth != "" {
		return row.providerHealth
	}
	var states []string
	if row.active && row.gtoRecommended {
		states = append(states, "active rec")
	} else {
		if row.active {
			states = append(states, "active")
		}
		if row.gtoRecommended {
			states = append(states, "rec")
		}
	}
	if row.cooked {
		states = append(states, "cooked")
	} else if row.tempCooked {
		states = append(states, "temp")
	}
	if row.err != nil {
		states = append(states, "error")
	}
	return strings.Join(states, ", ")
}

func usageGridStateColor(row srUsageRow) string {
	switch {
	case qwenTelemetryOnlyFailure(row) && row.gtoRecommended:
		return ansiGreen
	case qwenTelemetryOnlyFailure(row) && (row.active || (row.sessionsKnown && row.assignedSessions > 0)):
		return ansiCyan
	case qwenTelemetryOnlyFailure(row):
		return ""
	case usageProvider(row) == accounts.ProviderQwenToken && row.quotaStatus == "error":
		return ansiRed
	case usageProvider(row) == accounts.ProviderQwenToken && row.quotaStatus == "live" && row.providerHealth == "":
		return ansiDim
	case usageProvider(row) == accounts.ProviderGrok && row.authMode == accounts.AuthModeOAuth && row.providerHealth == "stored" && row.err == nil:
		return ansiDim
	case row.usageThrottled:
		return ansiYellow
	case row.providerHealth != "" && row.providerHealth != "auth ok" && row.providerHealth != "ok" && row.providerHealth != "not checked":
		return ansiRed
	case row.err != nil || row.cooked:
		return ansiRed
	case row.tempCooked:
		return ansiYellow
	case row.gtoRecommended:
		return ansiGreen
	case row.active:
		return ansiCyan
	default:
		return ""
	}
}

func usageGridPickColor(row srUsageRow) string {
	switch {
	case row.usageThrottled:
		return ansiYellow
	case (row.err != nil && !qwenTelemetryOnlyFailure(row)) || row.cooked:
		return ansiRed
	case row.tempCooked || !displayRecommendedForNewSession(row):
		return ansiYellow
	case row.gtoRecommended:
		return ansiGreen
	default:
		return ""
	}
}

// compactPickReason is their Use cell.
func compactPickReason(row srUsageRow) string {
	if qwenTelemetryOnlyFailure(row) {
		switch row.quotaStatus {
		case "login needed":
			return "quota login needed"
		case "error":
			return "quota unavailable"
		}
	}
	if row.usageThrottled || (row.err != nil && serverUsageThrottleError(row.err.Error())) {
		// Model-scoped headers (for example Fable's weekly bucket) can be
		// present on a plain telemetry 429. They are useful in their own
		// column, but they do not prove that the account-wide subscription
		// quota is exhausted or that the account is otherwise unavailable.
		// Keep the high-signal Use text as "usage throttled" until an
		// account-wide window or a successful usage read supplies routing
		// evidence.
		if len(row.windows) > 0 && hasAccountWideQuotaEvidence(row.windows) {
			row.err = nil
			row.usageThrottled = false
			return compactPickReason(row)
		}
		return "usage throttled"
	}
	// A usage refresh can fail after the server has retained a last-known-good
	// quota snapshot. Keep the reset-aware Use text in that case; State and the
	// error footer still make the failed refresh visible. Returning only
	// "usage unavailable" discarded the hourly/weekly reset evidence that the
	// table already had.
	if row.err != nil && len(row.windows) > 0 {
		row.err = nil
		return compactPickReason(row)
	}
	if row.err != nil {
		return "usage unavailable"
	}
	switch {
	case row.quotaStatus == "exhausted":
		return "0% left, cannot start"
	case row.cooked:
		return "cooked, cannot switch"
	case row.tempCooked:
		return "temp cooked, cannot start"
	case row.quotaUsageKnown && len(row.windows) > 0:
		return fmt.Sprintf("%d%% left", int(row.headroom*100+0.5))
	case usageProvider(row) == accounts.ProviderKimi:
		return "OAuth quota only"
	}
	return "quota not exposed"
}

func hasAccountWideQuotaEvidence(windows []accounts.UsageWindow) bool {
	for _, window := range windows {
		if window.Feature == "" && (isShortQuotaWindow(window) || isLongQuotaWindow(window)) {
			return true
		}
	}
	return false
}

// A successful model-key probe is authoritative for routing. Console quota is
// optional, independently authenticated telemetry, so its failure must not
// turn a working Qwen account red or make it ineligible for routing.
func qwenTelemetryOnlyFailure(row srUsageRow) bool {
	return usageProvider(row) == accounts.ProviderQwenToken &&
		row.authMode == accounts.AuthModeAPIKey && row.providerHealth == "auth ok" && row.err != nil
}

func modelScopedWindowLabel(window accounts.UsageWindow) string {
	f := strings.ToLower(window.Feature)
	switch {
	case strings.Contains(f, "fable"):
		return "Fable"
	case strings.Contains(f, "opus"):
		return "Opus"
	case strings.Contains(f, "sonnet"):
		return "Sonnet"
	case strings.Contains(f, "haiku"):
		return "Haiku"
	default:
		return window.Feature
	}
}

func usageGridShortWindowCell(row srUsageRow) usageGridCell {
	return usageGridWindowCell(row.windows, accountWideWindow(isShortQuotaWindow))
}

func accountWideWindow(match func(accounts.UsageWindow) bool) func(accounts.UsageWindow) bool {
	return func(window accounts.UsageWindow) bool {
		retiredSpark := strings.Contains(strings.ToLower(windowLabel(window)), "codex-spark")
		return !isModelScopedWindow(window) && !retiredSpark && match(window)
	}
}

func usageGridWindowCell(windows []accounts.UsageWindow, match func(accounts.UsageWindow) bool) usageGridCell {
	for _, window := range windows {
		if match(window) {
			return usageGridWindowStatusCell(window)
		}
	}
	return usageGridCell{}
}

func usageGridWindowStatusCell(window accounts.UsageWindow) usageGridCell {
	return usageGridCell{Text: compactWindowStatus(window), Style: usageColor(window.UsedPercent)}
}

func compactWindowStatus(window accounts.UsageWindow) string {
	left := compactPercentLeft(window.UsedPercent)
	if window.ResetAfterSeconds <= 0 {
		if window.UsedPercent >= 100 && !window.ResetAt.IsZero() {
			// A provider reset timestamp in the past is stale evidence, not
			// proof that the subscription is banned. Keep that distinction
			// visible until a fresh response supplies the next reset.
			return left + "/stale"
		}
		return left
	}
	return left + "/" + strings.ReplaceAll(formatDuration(window.ResetAfterSeconds), " ", "")
}

func compactPercentLeft(used float64) string {
	left := 100 - used
	if left < 0 {
		left = 0
	}
	return fmt.Sprintf("%.0f%%", left)
}

func usageGridCreditsCell(row srUsageRow) usageGridCell {
	if row.credits != nil {
		if row.credits.Unlimited {
			return usageGridCell{Text: "unlimited", Style: ansiGreen}
		}
		if row.credits.Balance != "" {
			// Subscription accounts commonly expose a zero-valued credits
			// object even though they are billed through their included quota.
			// Rendering that placeholder as "$0" makes the status table look
			// like it is reporting spend when it is not. Keep real balances,
			// including non-zero values from a provider that omits HasCredits.
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(row.credits.Balance), 64); err == nil && parsed == 0 && !row.credits.HasCredits {
				return usageGridCell{}
			}
			return usageGridCell{Text: "$" + row.credits.Balance}
		}
	}
	if row.apiKeySpend != nil {
		return usageGridCell{Text: fmtUSD(row.apiKeySpend.WeekUSD) + "/7d", Style: ansiDim}
	}
	return usageGridCell{}
}

func usageRowsHaveErrors(rows []srUsageRow) bool {
	for _, row := range rows {
		if row.err != nil {
			return true
		}
	}
	return false
}

func parseSRSwitchArgs(args []string, defaults srSwitchOptions) (string, srSwitchOptions, error) {
	opts := defaults
	selector := ""
	for _, arg := range args {
		switch arg {
		case "--restart-codex-gui", "--restart-gui":
			opts.restartCodexGUI = true
		case "--no-restart-codex-gui", "--no-restart-gui":
			opts.restartCodexGUI = false
		default:
			if strings.HasPrefix(arg, "-") {
				return "", opts, fmt.Errorf("unknown switch option: %s", arg)
			}
			if selector != "" {
				return "", opts, fmt.Errorf("unexpected extra account selector: %s", arg)
			}
			selector = arg
		}
	}
	return selector, opts, nil
}

func promptLine(out io.Writer, reader *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(out, prompt)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func promptSecret(
	out io.Writer,
	reader *bufio.Reader,
	input io.Reader,
	prompt string,
) (string, error) {
	file, interactive := input.(*os.File)
	if !interactive ||
		reader.Buffered() != 0 ||
		!term.IsTerminal(int(file.Fd())) {
		return promptLine(out, reader, prompt)
	}
	fmt.Fprint(out, prompt)
	value, err := term.ReadPassword(int(file.Fd()))
	fmt.Fprintln(out)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(value)), nil
}

func restartCodexGUI(ctx context.Context) (string, error) {
	if runtime.GOOS != "darwin" {
		return "unsupported", nil
	}
	pids, err := commandOutput(ctx, "pgrep", "-x", "Codex")
	if err != nil {
		if exitError(err) == 1 {
			return "not-running", nil
		}
		return "", fmt.Errorf("pgrep Codex failed: %w", err)
	}
	if strings.TrimSpace(pids) == "" {
		return "not-running", nil
	}
	if _, err := commandOutput(ctx, "pkill", "-x", "Codex"); err != nil && exitError(err) != 1 {
		return "", fmt.Errorf("pkill Codex failed: %w", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, err := commandOutput(ctx, "pgrep", "-x", "Codex")
		if exitError(err) == 1 || strings.TrimSpace(out) == "" {
			break
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	if _, err := commandOutput(ctx, "open", "-b", "com.openai.codex"); err == nil {
		return "restarted", nil
	}
	if _, err := commandOutput(ctx, "open", "/Applications/Codex.app"); err == nil {
		return "restarted", nil
	}
	return "", fmt.Errorf("failed to reopen Codex.app")
}

func commandOutput(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	body, err := cmd.CombinedOutput()
	return string(body), err
}

func exitError(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func windowLabel(window accounts.UsageWindow) string {
	name := window.Name
	switch name {
	case "primary":
		if window.LimitWindowSeconds >= 3600 {
			return fmt.Sprintf("%dh limit", int((window.LimitWindowSeconds+1800)/3600))
		}
		return fmt.Sprintf("%dm limit", int((window.LimitWindowSeconds+30)/60))
	case "secondary":
		if window.LimitWindowSeconds >= 86400 {
			return fmt.Sprintf("%dd limit", int((window.LimitWindowSeconds+43200)/86400))
		}
		return "Weekly limit"
	}
	if strings.HasSuffix(name, "/primary") {
		return strings.TrimSuffix(name, "/primary")
	}
	if strings.HasSuffix(name, "/secondary") {
		return strings.TrimSuffix(name, "/secondary") + " (weekly)"
	}
	if name == agentclaude.FableWindowName {
		return "Fable (weekly)"
	}
	return name
}

func colorEnabled(out io.Writer) bool {
	if os.Getenv("SR_NO_COLOR") != "" {
		return false
	}
	if os.Getenv("CX_NO_COLOR") != "" {
		return false
	}
	if force := os.Getenv("FORCE_COLOR"); force != "" && force != "0" {
		return true
	}
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	file, ok := out.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func style(enabled bool, code, value string) string {
	if !enabled || value == "" {
		return value
	}
	return code + value + ansiReset
}

func usageColor(usedPercent float64) string {
	switch {
	case usedPercent >= 90:
		return ansiRed
	case usedPercent >= 70:
		return ansiYellow
	default:
		return ansiGreen
	}
}

func barBGColor(usedPercent float64) string {
	switch {
	case usedPercent >= 90:
		return ansiBGRed
	case usedPercent >= 70:
		return ansiBGYellow
	default:
		return ansiBGGreen
	}
}

func renderBar(usedPercent float64, colored bool) string {
	width := 22
	filled := int(usedPercent/100*float64(width) + 0.5)
	if filled < 0 {
		filled = 0
	}
	if filled > width {
		filled = width
	}
	if colored {
		return barBGColor(usedPercent) + strings.Repeat(" ", filled) + ansiBGGray + strings.Repeat(" ", width-filled) + ansiReset
	}
	return "[" + strings.Repeat("=", filled) + strings.Repeat(" ", width-filled) + "]"
}

func formatPercentLeft(used float64) string {
	left := 100 - used
	if left < 0 {
		left = 0
	}
	return fmt.Sprintf("%.1f%%", left)
}

func formatDuration(seconds int64) string {
	if seconds <= 0 {
		return "now"
	}
	days := seconds / 86400
	hours := (seconds % 86400) / 3600
	mins := (seconds % 3600) / 60
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if mins > 0 && days == 0 {
		parts = append(parts, fmt.Sprintf("%dm", mins))
	}
	if len(parts) == 0 {
		return "<1m"
	}
	return strings.Join(parts, " ")
}

func displayAccountName(email string) string {
	if strings.HasPrefix(email, "apikey:") {
		return strings.TrimPrefix(email, "apikey:") + " (api key)"
	}
	return email
}

func displayUsageAccountName(row srUsageRow) string {
	if row.displayAccount != "" {
		return row.displayAccount
	}
	return displayUsageSavedAccountName(row)
}

func displayUsageSavedAccountName(row srUsageRow) string {
	name := displayAccountName(row.email)
	if !isKeyedProviderSection(usageProvider(row)) {
		return name
	}
	prefix := string(usageProvider(row)) + ":"
	return strings.TrimPrefix(name, prefix)
}

func formatDate(value string) string {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	return t.Format("2006-01-02")
}

func formatAge(value string) string {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	age := time.Since(t)
	switch {
	case age < time.Minute:
		return fmt.Sprintf("%ds ago", int(age.Seconds()))
	case age < time.Hour:
		return fmt.Sprintf("%dm ago", int(age.Minutes()))
	case age < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(age.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(age.Hours()/24))
	}
}

func fmtUSD(n float64) string {
	switch {
	case n == 0:
		return "$0"
	case n < 0.01:
		return fmt.Sprintf("$%.4f", n)
	case n < 1:
		return fmt.Sprintf("$%.3f", n)
	default:
		return fmt.Sprintf("$%.2f", n)
	}
}

func fmtTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	default:
		return strconv.FormatInt(n, 10)
	}
}

func maskSecret(value string) string {
	if len(value) <= 18 {
		return value
	}
	return value[:12] + "***" + value[len(value)-6:]
}

func pad(value string, width int) string {
	valueWidth := runewidth.StringWidth(value)
	if width <= valueWidth {
		return value
	}
	return value + strings.Repeat(" ", width-valueWidth)
}

func fitCell(value string, width int) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "\n", " ")
	if width <= 0 {
		return ""
	}
	if runewidth.StringWidth(value) > width {
		if width <= 3 {
			return pad(runewidth.Truncate(value, width, ""), width)
		}
		return pad(runewidth.Truncate(value, width, "..."), width)
	}
	return pad(value, width)
}

func indexOf(values []string, needle string) int {
	for i, value := range values {
		if value == needle {
			return i
		}
	}
	return -1
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// isKeyedProviderSection reports whether a status section belongs to a
// non-Codex/Claude API-key provider. Operator-declared providers are not in the
// standalone status process's registry, so their stored provider identity is
// the authoritative signal here.
func isKeyedProviderSection(provider accounts.Provider) bool {
	return provider != "" && provider != accounts.ProviderCodex && provider != accounts.ProviderClaude
}

// usageGridModels renders the entitled model count from the health probe.
func usageGridModels(row srUsageRow) string {
	if row.providerModels < 0 {
		return "?"
	}
	return strconv.Itoa(row.providerModels)
}

// dropUsageGridColumn removes a column that does not apply to a section.
func dropUsageGridColumn(columns []usageGridColumn, key string) []usageGridColumn {
	out := columns[:0]
	for _, column := range columns {
		if column.Key != key {
			out = append(out, column)
		}
	}
	return out
}

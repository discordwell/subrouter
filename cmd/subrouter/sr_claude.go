package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/proxy"
)

var claudeSetupTokenPattern = regexp.MustCompile(`sk-ant-oat[[:alnum:]_-]{20,510}`)

type claudeRunner struct {
	store  claude.Store
	in     io.Reader
	out    io.Writer
	errOut io.Writer
	client *http.Client
	// pushToServer uploads a profile to the server named, or to the one
	// claudeUploadTarget picks when server is empty. nil when the claude
	// runner is built without server support (tests). pushAfterAdd uploads to
	// the box that the environment names, and no-ops silently without one.
	//
	// pushToServer is `sr claude push`: a setup token is copied, a
	// refresh-token profile is moved (copyOnly asks for the copy, which is
	// refused for a refresh token). pushAfterAdd runs after a setup-token add
	// only -- an OAuth add is never copied (settleOAuthAdd can move it).
	pushToServer func(ctx context.Context, name, server string, copyOnly bool) error
	pushAfterAdd func(ctx context.Context, name string) error
	pick         func(ctx context.Context) error
	// reset is `sr claude reset` (PATCHES §46): it finds the daemon holding
	// the account and claims through it. nil without server support.
	reset func(ctx context.Context, args []string) error
	// first is `sr claude first`.
	first func(ctx context.Context, args []string) error
	// moveToServer, renameProfile and removeFromServer are this fork's
	// provider-first verbs (`sr claude move|rename|remove --server`). nil when
	// the runner is built without server support.
	moveToServer     func(ctx context.Context, name, server string) error
	cancelMove       func(ctx context.Context, name string, force bool) error
	renameProfile    func(ctx context.Context, oldName, newName string) error
	removeFromServer func(ctx context.Context, name, server string) error
	// settleOAuthAdd runs once a browser OAuth add has registered its profile
	// on a machine that knows a box. It prints where the login stays, or moves
	// it to the one configured server that already holds a Claude account of
	// that name and reports moved. nil without server support.
	settleOAuthAdd func(ctx context.Context, name string) (moved bool, err error)
	// serverClaudeNames reads every configured server's Claude account names
	// for confirmNewProfileName and confirmSameAccount. nil without server support.
	serverClaudeNames func(ctx context.Context, bound time.Duration) []serverClaudeNames
	// ephemeral is used by hosted account onboarding. OAuth runs in a
	// temporary store, the credential is uploaded, and no local profile or
	// trajectory directory survives the command.
	ephemeral bool
	// mutateProfileInventoryForTest injects failures at the publication wrapper
	// boundary, including errors returned after mutate has committed.
	mutateProfileInventoryForTest func(context.Context, func() (bool, error)) error
	// verifyToken proves a pasted setup token against Anthropic before it is
	// stored. nil selects verifyClaudeSetupToken with the runner's client.
	verifyToken func(ctx context.Context, token string) error
	// now is the clock used to stamp a setup token's expiry. nil selects
	// time.Now.
	now func() time.Time
}

// claudeProfileReconcileTimeout is how long a command goes on that cannot be left
// any more, such as a sign-in whose login is made: it may wait for a renewal.
const claudeProfileReconcileTimeout = 3 * time.Minute

// verifyClaudeSetupToken asks Anthropic whether it takes a setup token before
// that is stored. A variable only so a test driving the whole CLI can stand in for
// Anthropic; claudeRunner.verifyToken is the seam of one runner.
var verifyClaudeSetupToken = claude.VerifySetupToken

func (r srRunner) claude(ctx context.Context, args []string) error {
	if claudeLaunchesAgent(args) {
		rest, waits, err := takeRetryFlags(args)
		if err != nil {
			return err
		}
		for _, header := range waits {
			args, r.waits = rest, "\n"+header[0]+": "+header[1]
		}
	}
	if len(args) > 0 && args[0] == "proxy-scope" {
		return r.printClaudeProxyScope()
	}
	if err := r.claudeVerbTypo(ctx, args); err != nil {
		return err
	}
	// Opt-in first-party mode over the daemon's Unix socket (PATCHES section
	// 29, sr_claude_socket.go). Only a LEADING flag counts; without it nothing
	// below changes.
	if socket, rest, ok, err := takeClaudeUnixSocketFlag(args); ok {
		if err != nil {
			return err
		}
		return r.claudeViaUnixSocket(ctx, rest, socket)
	}
	// Launching Claude needs a live daemon; account management does not. Start
	// the daemon only for the launching forms so `sr claude list` stays quiet.
	if claudeLaunchesAgent(args) {
		if len(args) > 0 && args[0] == "proxy" {
			return r.claudeProxyLaunch(ctx, args[1:])
		}
		if shared, ok := sharedServer(explicitServerTarget()); ok {
			root, err := serverProxyRootURL(shared)
			if err != nil {
				return err
			}
			r.launch.Server = shared.Name
			return r.proxyClaudeTo(ctx, args, root, shared.TenantKey)
		}
		config, err := cloudModeConfig()
		if err != nil {
			return fmt.Errorf("load cmux.com login: %w", err)
		}
		source := config.EffectiveCredentialSource()
		if source == broker.CredentialSourceTeam && !config.Ready() {
			return fmt.Errorf("team credential storage requires login and a selected team; run '%s login'", programBase())
		}
		if source == broker.CredentialSourceHosted {
			server, ok, err := r.selectedRemoteServer()
			if err != nil {
				return err
			}
			if !ok || server.Name != "cmux" || server.TenantKey == "" {
				return fmt.Errorf("hosted cmux remote is unavailable; run '%s login'", programBase())
			}
			root, err := serverProxyRootURL(server)
			if err != nil {
				return err
			}
			r.launch.Server = server.Name
			return r.proxyClaudeTo(ctx, args, root, server.TenantKey)
		}
		// Everything else runs on this machine's daemon. A box that the
		// environment names is refused, except with team credentials, which
		// are sent from here whatever it says.
		if source != broker.CredentialSourceTeam {
			if _, _, err := r.launchServer(); err != nil {
				return err
			}
		}
		local := localBaseURL()
		if !ensureLocalHealthy(ctx, fallbackHTTPClient(), local, defaultDaemonStarter(), r.errOut) {
			return fmt.Errorf("local proxy is unavailable; run '%s doctor'", programBase())
		}
		return r.proxyClaudeTo(ctx, args, local, clientTokenFor(local))
	}
	return r.newClaudeRunner(claude.DefaultStore()).run(ctx, args)
}

// newClaudeRunner is the profile manager with every server hook wired. The
// hooks reach a box only through claudeUploadTarget, resolveServer and
// selectedRemoteServer.
func (r srRunner) newClaudeRunner(store claude.Store) claudeRunner {
	return claudeRunner{
		store:            store,
		in:               r.in,
		out:              r.out,
		errOut:           r.errOut,
		client:           r.client,
		pushToServer:     r.pushClaudeProfileToServer,
		pushAfterAdd:     r.pushClaudeProfileAfterAdd,
		pick:             r.pickClaudeProfile,
		reset:            r.claudeReset,
		first:            r.claudeFirst,
		moveToServer:     r.moveClaudeProfile,
		cancelMove:       r.cancelClaudeMove,
		renameProfile:    r.renameClaudeProfile,
		removeFromServer: r.deleteRemoteAccount,
		settleOAuthAdd:   r.settleClaudeOAuthAdd,

		serverClaudeNames: r.claudeNamesOnServers,
	}
}

// claudeProxyLaunch is `sr claude proxy`: Claude Code on the pool in a folder of
// its own, without reading or changing a local profile. The pool chooses the
// account, unless --account pins one.
func (r srRunner) claudeProxyLaunch(ctx context.Context, args []string) error {
	options, args, err := parseClaudeProxyLaunchArgs(args)
	if err != nil {
		return err
	}
	// Before the pool is asked, so that a refused launch leaves nothing behind.
	if err := validateClaudeCLISettings(args); err != nil {
		return err
	}
	stored, err := cloudModeConfig()
	if err != nil {
		return fmt.Errorf("load cmux.com login: %w", err)
	}
	if stored.EffectiveCredentialSource() == broker.CredentialSourceTeam && !stored.Ready() {
		return fmt.Errorf("team credential storage requires login and a selected team; run '%s login'", programBase())
	}
	server, hosted, err := r.launchServer()
	if err != nil {
		return err
	}
	scope := "local"
	if hosted {
		scope = claudeProxyScope(server)
	}
	if actual := opaqueClaudeProxyScope(scope); options.expectedScope != "" && options.expectedScope != actual {
		return fmt.Errorf("Claude proxy scope changed (expected %s, current %s); no request was sent", options.expectedScope, actual)
	}
	if !hosted {
		if server, err = r.readyLocalDaemon(ctx, defaultDaemonStarter()); err != nil {
			return err
		}
	}
	accountID, chosen := "", true
	if options.pickPinnedAccount {
		accountID, chosen, err = r.pickClaudeProxyAccount(ctx, server, claudeResumeSessionID(args))
	} else if options.accountSelector != "" {
		accountID, err = r.resolveClaudeProxyAccount(ctx, server, options.accountSelector)
	}
	if err != nil || !chosen {
		return err
	}

	address := localBaseURL()
	proxyToken := clientTokenFor(address)
	if hosted {
		proxyToken = server.TenantKey
		// A prompt goes there also when there is no key to protect, so the
		// transport is checked as if there were one.
		protected := server
		protected.TenantKey = cmp.Or(strings.TrimSpace(server.TenantKey), "protected-profileless-claude")
		if address, err = secureTenantServerURL(ctx, canonicalServerProxyRootURL(server), protected); err != nil {
			return err
		}
	}
	proxyToken = cmp.Or(strings.TrimSpace(proxyToken), claudeProxyPlaceholderToken)
	configDir := claudeProxyConfigDir(r.store.StoreDir(), scope, accountID)
	if err := errors.Join(os.MkdirAll(configDir, 0o700), os.Chmod(configDir, 0o700)); err != nil {
		return fmt.Errorf("create isolated Claude proxy config: %w", err)
	}
	r.sayNotShared(prepareClaudeProxySharedState(configDir, r.store.StoreDir()))
	r.launch = launchNote{Server: server.Name, Pinned: accountID != "", AccountID: accountID, resume: "claude proxy --resume"}
	if hosted {
		return r.launchProxyClaude(ctx, args, address, proxyToken, configDir, accountID)
	}
	// The relay keeps the durable token and the choice of the account, and Claude
	// gets only its short-lived word. It drops every X-Subrouter-Session that the
	// client sends and sets its own, so the caller's session key has to be its.
	relay, err := startLocalProxyRelay(codexProxyRootURL(address), "v1", "claude", claudeProxySessionKey(), proxyToken, accountID)
	if err != nil {
		return fmt.Errorf("start local Claude proxy relay: %w", err)
	}
	defer relay.Close()
	return r.launchProxyClaude(ctx, args, relay.URL(), relay.Credential(), configDir, "")
}

// claudeProxyPlaceholderToken satisfies Claude Code's requirement that
// ANTHROPIC_AUTH_TOKEN be set, for targets that enforce no token of their own
// and substitute pooled credentials themselves. It is the same placeholder
// `sr claude push` writes into a profile's settings.json.
const claudeProxyPlaceholderToken = "subrouter"

type claudeProxyLaunchOptions struct {
	expectedScope     string
	accountSelector   string
	pickPinnedAccount bool
}

// claudeProxyScope names the hosted pool of server, so that a resumed session
// finds the folder it had there. It holds the key: only its hash is a name.
func claudeProxyScope(server srServerConfig) string {
	endpoint := canonicalServerProxyRootURL(server)
	if parsed, err := url.Parse(endpoint); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		parsed.Scheme = strings.ToLower(parsed.Scheme)
		parsed.Host = strings.ToLower(parsed.Host)
		parsed.Fragment = ""
		endpoint = parsed.String()
	}
	if key := strings.TrimSpace(server.TenantKey); key != "" {
		return "tenant:" + key + "|endpoint:" + endpoint
	}
	return "server:" + strings.TrimSpace(server.Name) + "|endpoint:" + endpoint
}

func opaqueClaudeProxyScope(scope string) string {
	hash := sha256.Sum256([]byte(scope))
	return fmt.Sprintf("%x", hash[:12])
}

func validOpaqueClaudeProxyScope(scope string) bool {
	if len(scope) != 24 {
		return false
	}
	for _, char := range scope {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

// printClaudeProxyScope prints the scope a `sr claude proxy` launch would bind
// to right now. A launch bound with --sr-expect-scope to another one refuses with
// "scope changed" before sending anything, which is the flag's contract.
func (r srRunner) printClaudeProxyScope() error {
	server, hosted, err := r.launchServer()
	if err != nil {
		return err
	}
	scope := "local"
	if hosted {
		scope = claudeProxyScope(server)
	}
	fmt.Fprintf(r.out, "scope=%s\n", opaqueClaudeProxyScope(scope))
	return nil
}

func parseClaudeProxyLaunchArgs(args []string) (options claudeProxyLaunchOptions, launchArgs []string, err error) {
	for i := 0; i < len(args); {
		switch {
		case args[i] == "--account":
			if options.accountSelector != "" {
				return options, nil, fmt.Errorf("--account may be specified only once")
			}
			if i+1 >= len(args) {
				options.pickPinnedAccount = true
				return options, nil, nil
			}
			if args[i+1] == "--" {
				options.pickPinnedAccount = true
				return options, args[i+2:], nil
			}
			if strings.HasPrefix(args[i+1], "-") || strings.TrimSpace(args[i+1]) == "" {
				return options, nil, fmt.Errorf("--account requires a Claude account/profile selector")
			}
			options.accountSelector = strings.TrimSpace(args[i+1])
			i += 2
			// `--account SEL -- claude args` ends wrapper options exactly like
			// the picker form `--account -- claude args`; passing the `--`
			// on would make Claude read `--resume ID` as a prompt.
			if i < len(args) && args[i] == "--" {
				return options, args[i+1:], nil
			}
		case strings.HasPrefix(args[i], "--account="):
			if options.accountSelector != "" {
				return options, nil, fmt.Errorf("--account may be specified only once")
			}
			options.accountSelector = strings.TrimSpace(strings.TrimPrefix(args[i], "--account="))
			if options.accountSelector == "" {
				return options, nil, fmt.Errorf("--account requires a Claude account/profile selector")
			}
			i++
			if i < len(args) && args[i] == "--" {
				return options, args[i+1:], nil
			}
		case args[i] == "--sr-expect-scope":
			if len(args)-i < 3 || args[i+2] != "--" {
				return options, nil, fmt.Errorf("usage: sr claude proxy [--account <account>] --sr-expect-scope <scope> -- [claude args...]")
			}
			if !validOpaqueClaudeProxyScope(args[i+1]) {
				return options, nil, fmt.Errorf("invalid opaque Claude proxy scope")
			}
			options.expectedScope = args[i+1]
			return options, args[i+3:], nil
		default:
			// The first non-wrapper argument starts Claude's argv. In particular,
			// preserve a delimiter and everything after it byte-for-byte so an
			// apparent wrapper option there remains literal Claude input.
			return options, args[i:], nil
		}
	}
	return options, nil, nil
}

// pickClaudeProxyAccount shows the Claude accounts of server with the health and
// usage table of `sr status` and asks for one, for `sr claude proxy --account`
// without a name. A resumed session's last account is the default while its
// prompt cache may still be warm. chosen is false when the person cancels.
func (r srRunner) pickClaudeProxyAccount(ctx context.Context, server srServerConfig, resumeSessionID string) (accountID string, chosen bool, err error) {
	// Usage is display-only and can be slow; fetch it alongside the inventory
	// so its bounded wait overlaps the account listing.
	type pickerUsage struct {
		statuses []proxy.AccountUsageStatus
		notice   string
	}
	usage := make(chan pickerUsage, 1)
	go func() {
		statuses, notice := r.accountPickerUsage(ctx, server)
		usage <- pickerUsage{statuses: statuses, notice: notice}
	}()
	inventory, err := r.fetchServerAccounts(ctx, server)
	if err != nil {
		return "", false, fmt.Errorf("load Claude accounts from server %s: %w", server.Name, err)
	}
	eligible := slices.DeleteFunc(claudeSubscriptions(inventory), func(account proxy.AccountStatus) bool {
		return !validClaudeProxyAccountID(strings.TrimSpace(account.ID))
	})
	if len(eligible) == 0 {
		return "", false, fmt.Errorf("no Claude subscription profiles are available on server %s", server.Name)
	}
	loaded := <-usage
	if loaded.notice != "" {
		fmt.Fprintln(r.errOut, loaded.notice)
	}
	picker := newAccountPicker(accounts.ProviderClaude, eligible, loaded.statuses)
	if resumeSessionID != "" {
		chats, _ := r.serverChats(ctx, server, url.Values{"agent_type": {"claude"}, "session_id": {resumeSessionID}})
		for _, chat := range chats {
			if chat.SessionID == resumeSessionID && chat.AccountID != "" && chat.ServedPeer == "" {
				picker.applyResumeAffinity(chat.AccountID, chatLastSeen(chat), time.Now())
			}
		}
	}
	return picker.ask(r.in, r.out, r.programOrSubrouter(), inventory)
}

// claudeSubscriptions are the accounts that a launch of Claude Code can be
// pinned to.
func claudeSubscriptions(inventory []proxy.AccountStatus) (eligible []proxy.AccountStatus) {
	for _, account := range inventory {
		if account.Provider == accounts.ProviderClaude && account.AuthMode == accounts.AuthModeOAuth {
			eligible = append(eligible, account)
		}
	}
	return eligible
}

// accountPickerUsageWait bounds how long the account picker waits for a new reading. A server whose last one is over 30 s old
// answers only after it has read every account, which can take 30 s.
var accountPickerUsageWait = 2 * time.Second

// accountPickerUsage is how the accounts stand, for an interactive picker, which a slow server must not hold: the server's last
// reading, with a line that says so, when a new one takes too long.
func (r srRunner) accountPickerUsage(ctx context.Context, server srServerConfig) ([]proxy.AccountUsageStatus, string) {
	ask := func(route string) ([]proxy.AccountUsageStatus, error) {
		ctx, cancel := context.WithTimeout(ctx, accountPickerUsageWait)
		defer cancel()
		statuses, _, err := r.fetchServerUsageStatusesAt(ctx, server, route)
		return statuses, err
	}
	if statuses, err := ask(usageStatusRoute); err == nil {
		return statuses, ""
	}
	last, err := ask(usageStatusSnapshotRoute)
	if err != nil || len(last) == 0 {
		return nil, ""
	}
	return last, lastFiguresNotice(last, time.Now())
}

func (r srRunner) resolveClaudeProxyAccount(ctx context.Context, server srServerConfig, selector string) (string, error) {
	inventory, err := r.fetchServerAccounts(ctx, server)
	if err != nil {
		return "", fmt.Errorf("validate pinned Claude account on server %s: %w", server.Name, err)
	}
	accountID, err := resolveAccountSelector("Claude", claudeSubscriptions(inventory), inventory, selector)
	if err != nil {
		return "", fmt.Errorf("server %s: %w", server.Name, err)
	}
	return accountID, nil
}

func validClaudeProxyAccountID(accountID string) bool {
	if accountID == "" || len(accountID) > 256 {
		return false
	}
	for _, char := range accountID {
		if char < 0x20 || char == 0x7f {
			return false
		}
	}
	return true
}

func (r srRunner) proxyClaudeTo(
	ctx context.Context,
	args []string,
	baseURL string,
	proxyToken string,
) error {
	r, configDir, launchArgs, err := r.claudeInvocation(ctx, args, baseURL)
	if err != nil {
		return err
	}
	if proxyToken == "" && !claude.DefaultStore().SignedIn(ctx, configDir) {
		proxyToken = claudeProxyPlaceholderToken
	}
	return r.runProxyClaude(ctx, launchArgs, baseURL, proxyToken, configDir)
}

func claudeProxyConfigDir(storeDir, scope, accountID string) string {
	identity := scope
	if accountID != "" {
		identity += "\x00account:" + accountID
	}
	scopeHash := sha256.Sum256([]byte(identity))
	return filepath.Join(storeDir, "claude-proxy", fmt.Sprintf("%x", scopeHash[:12]))
}

func prepareClaudeProxySharedState(configDir, storeDir string) error {
	defaultStore := claude.DefaultStore()
	if filepath.Clean(storeDir) != filepath.Clean(defaultStore.Dir) {
		// Hermetic/test stores must never attach to the user's real Claude home.
		return nil
	}
	notShared := defaultStore.PrepareSharedStateDir(configDir)
	// Skills, agents, commands, CLAUDE.md and key bindings (upstream #441). A
	// launch never depends on them, so a failure is logged, not returned.
	if err := defaultStore.ShareUserConfigDir(configDir); err != nil {
		slog.Warn("share Claude user config with proxy config", "error", err)
	}
	// Folder trust the user granted in their own Claude (upstream #430, one
	// way: claude_proxy_trust.go). This reads the user's .claude.json and
	// writes only the proxy home's; like the rest it runs only for the real
	// default store.
	if err := syncClaudeProjectTrustToProxy(claudeUserConfigPath(), configDir); err != nil {
		slog.Warn("share Claude folder trust with proxy config", "error", err)
	}
	return notShared
}

// sayNotShared says in one line which chats of a launch's folder are not beside
// the person's others in ~/.claude, and why. Claude Code runs without.
func (r srRunner) sayNotShared(err error) {
	if err == nil {
		return
	}
	first, others, more := strings.Cut(err.Error(), "\n")
	if more {
		first += fmt.Sprintf(" (and %d more)", strings.Count(others, "\n")+1)
	}
	fmt.Fprintf(r.errOut, "%s: not all chats of this profile are beside your others in ~/.claude; the next launch tries again: %s\n", r.programOrSubrouter(), first)
}

func (r srRunner) runProxyClaude(
	ctx context.Context,
	args []string,
	baseURL string,
	proxyToken string,
	configDir string,
) error {
	credential := strings.TrimSpace(proxyToken)
	if credential == claudeProxyPlaceholderToken {
		credential = ""
	}
	secureBaseURL, err := secureTenantProxyURL(ctx, baseURL, credential)
	if err != nil {
		return err
	}
	return r.launchProxyClaude(ctx, args, secureBaseURL, proxyToken, configDir, "")
}

func (r srRunner) launchProxyClaude(ctx context.Context, args []string, baseURL, proxyToken, configDir, accountID string) error {
	settingsBody, err := proxyClaudeLaunchSettings(baseURL, proxyToken, configDir, accountID, r.beginsOn, r.waits)
	if err != nil {
		return err
	}
	return r.launchPooledClaude(ctx, args, configDir, baseURL, settingsBody, nil)
}

// launchPooledClaude starts Claude Code on the route that settingsBody and
// environ name, over the daemon's address or its socket, with the caller's own
// --settings and the person's hooks, permissions and status line. A launch that
// wantsLine gets sr's own line and a note (launchNote).
func (r srRunner) launchPooledClaude(ctx context.Context, args []string, configDir, baseURL string, settingsBody []byte, environ map[string]string) error {
	if r.wantsLine() {
		r.launch.ID, r.launch.Agent, r.launch.Server, r.launch.Resumes = newLaunchID(), "claude", cmp.Or(r.launch.Server, "local"), claudeResumeSessionID(args)
	}
	// managedClaudeLaunchArgs drops the caller's --settings; their content
	// rides in the private file instead (upstream #502).
	settingsBody, err := withClaudeCLISettings(settingsBody, args)
	if err != nil {
		return err
	}
	if !claudeArgsChooseSettingSources(args) {
		// The profile or proxy directory hides ~/.claude/settings.json from the
		// child; carry it in the one private settings file (upstream #435).
		settingsBody, err = withClaudeUserSettings(settingsBody,
			claudeProxyUserSettingsPath(r.store.StoreDir(), configDir), claudeOwnSettingsPath(configDir))
		if err != nil {
			return err
		}
	}
	memoryRoot := claudeLaunchMemoryRoot(r.store.StoreDir(), configDir)
	if memoryRoot != "" {
		// A launch never depends on the grant: without it, auto-memory writes
		// through the projects link ask first, as they did before.
		if granted, grantErr := withClaudeProxyMemoryDirectory(settingsBody, memoryRoot); grantErr != nil {
			slog.Warn("grant Claude shared project memory to launch", "error", grantErr)
			memoryRoot = ""
		} else {
			settingsBody = granted
		}
	}
	// The hook chains the user's own status line; a launch that chose its
	// setting sources hands them on, so it never runs one from a source the
	// caller left out (PATCHES 29.9.2).
	var chainSources *string
	if sources, chosen := claudeArgsSettingSources(args); chosen {
		chainSources = &sources
	}
	settingsBody, err = withClaudeSessionStatusLine(settingsBody, r.launch.ID, r.store.StoreDir(), chainSources)
	if err != nil {
		return err
	}
	claudePath, ok := claude.DetectCLI()
	if !ok {
		return fmt.Errorf("Claude CLI not found. Install from https://claude.ai/download")
	}
	cmd := exec.CommandContext(ctx, claudePath)
	settingsArg, cleanupSettings, err := attachClaudeLaunchSettings(cmd, keepClaudeTranscripts(settingsBody, configDir))
	if err != nil {
		return err
	}
	defer cleanupSettings()
	launchArgs, err := managedClaudeLaunchArgs(args, settingsArg)
	if err != nil {
		return err
	}
	cmd.Args = append([]string{claudePath}, launchArgs...)
	cmd.Stdin = r.in
	cmd.Stdout = r.out
	cmd.Stderr = r.errOut

	// The authoritative private settings file carries every routing value. Keep the
	// child environment credential-free so tenant URLs and keys cannot be read
	// through process inspection or inherited by subprocesses.
	cmd.Env = proxyClaudeEnvironment(os.Environ(), baseURL, configDir, settingsBody)
	for key, value := range environ {
		cmd.Env = upsertEnv(cmd.Env, key, value)
	}
	if memoryRoot != "" {
		// Claude resolves auto-memory before it applies settings.env, so the
		// shared root goes in the child environment too and the per-project
		// memory path never begins at the config directory's projects link
		// (upstream #485).
		cmd.Env = upsertEnv(cmd.Env, "CLAUDE_CODE_REMOTE_MEMORY_DIR", memoryRoot)
	}
	if r.launch.ID == "" {
		return cmd.Run()
	}
	running := r.launch.begin(r.store.StoreDir())
	runErr := cmd.Run()
	r.sayChatEnded(r.errOut, running, runErr, r.programOrSubrouter()+" "+cmp.Or(r.launch.resume, "claude --resume"))
	return runErr
}

// wantsLine is whether the chats of this launch get sr's line and are remembered (config.Settings.StatusLine).
func (r srRunner) wantsLine() bool {
	settings, _, _, _ := config.Load(daemonFolder())
	return settings.StatusLine == "on" || settings.StatusLine == "" && r.launch.resume != "" && !r.launch.hosted()
}

// claudeLaunchMemoryRoot is the shared Claude home whose projects/ a launch's
// config directory links to (prepareSharedState), for the real default store
// only, and "" when the child reads that home itself (no profile selected, or
// the home is the config directory): Claude Code then resolves its memory
// root there with no link to follow (upstream #484/#485, adapted).
func claudeLaunchMemoryRoot(storeDir, configDir string) string {
	if strings.TrimSpace(configDir) == "" {
		return ""
	}
	store := claude.DefaultStore()
	if filepath.Clean(storeDir) != filepath.Clean(store.Dir) || strings.TrimSpace(store.SharedStateDir) == "" {
		return ""
	}
	if sameClaudePath(store.SharedStateDir, configDir) {
		return ""
	}
	return store.SharedStateDir
}

// withClaudeSessionStatusLine adds sr's status line hook to a pooled launch's
// private settings so the session shows its serving account and limits.
// settingSources is the launch's --setting-sources value, nil when it chose
// none (claudeStatusLineSetting).
func withClaudeSessionStatusLine(settingsBody []byte, launchID, storeDir string, settingSources *string) ([]byte, error) {
	statusLine := claudeStatusLineSetting(launchID, storeDir, settingSources)
	if launchID == "" || statusLine == nil {
		return settingsBody, nil
	}
	var settings map[string]any
	if err := json.Unmarshal(settingsBody, &settings); err != nil {
		return nil, fmt.Errorf("encode Claude status line settings: %w", err)
	}
	settings["statusLine"] = statusLine
	body, err := json.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("encode Claude status line settings: %w", err)
	}
	return body, nil
}

// proxyClaudeEnvironment is the child environment that a pooled Claude Code
// starts with: credential-free (claudeSettingsChildEnvironment; the routing
// values travel in the private --settings file), and asking for the 1-hour
// prompt cache unless the environment, the user settings.json that the child
// will read, or launchSettings, the private --settings file, records a decision
// of the user's.
//
// The key goes in the environment, not in the private --settings file. Claude
// Code applies every settings file's env over its environment, so a TTL the
// user put in any settings file still wins; the --settings file outranks the
// user's settings.json, so a value there would override their decision. The
// private file carries the user's settings.json (withClaudeUserSettings), and a
// top-level promptCacheTtl in it loses to the environment, so it is read here.
func proxyClaudeEnvironment(environ []string, baseURL, configDir string, launchSettings []byte) []string {
	env := claudeSettingsChildEnvironment(environ, baseURL, configDir)
	var overlay map[string]any
	if len(launchSettings) > 0 && json.Unmarshal(launchSettings, &overlay) == nil {
		overlayEnv, _ := overlay["env"].(map[string]any)
		if claudeCacheTTLDecided(overlay, overlayEnv) {
			return env
		}
	}
	return withClaudeCacheTTL(env, claudeLaunchSettings(env))
}

// claudeLaunchSettings is the user settings.json a Claude Code child launched
// with env will read: $CLAUDE_CONFIG_DIR from that env, else ~/.claude
// (homeClaudeConfigDir). Not defaultClaudeConfigDir: CLAUDE_CONFIG_DIR is a
// routing key, so claudeSettingsChildEnvironment strips an inherited one when
// no profile is selected, and the child then reads the home default even where
// this process's CLAUDE_CONFIG_DIR names another directory. The home is this
// process's; the child inherits it unchanged. A missing or unparsable file is
// an empty document; Claude Code cannot read a TTL decision out of a file
// nobody can parse either.
func claudeLaunchSettings(env []string) map[string]any {
	dir := ""
	for _, kv := range env {
		if name, value, ok := strings.Cut(kv, "="); ok && name == "CLAUDE_CONFIG_DIR" {
			dir = strings.TrimSpace(value)
		}
	}
	if dir == "" {
		resolved, err := homeClaudeConfigDir()
		if err != nil {
			return nil
		}
		dir = resolved
	}
	file, err := readClaudeConfigFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return nil
	}
	return file.value
}

// withClaudeCacheTTL appends CLAUDE_CODE_PROMPT_CACHE_TTL=1h to a Claude Code
// child environment unless the user already decided: either env key present
// (any value, including empty), or settings (the settings.json the child will
// read) recording one. It checks presence rather than calling upsertEnv, which
// would overwrite an inherited value. The key is deliberately not in
// claudeRoutingEnvKeys, so claudeDirect keeps a user's own value.
func withClaudeCacheTTL(env []string, settings map[string]any) []string {
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == claudePromptCacheTTLEnv || name == claudeForcePromptCaching5mEnv {
			return env
		}
	}
	settingsEnv, _ := settings["env"].(map[string]any)
	if claudeCacheTTLDecided(settings, settingsEnv) {
		return env
	}
	// The full slice expression forces a copy, so the caller's backing array
	// is never written through.
	return append(env[:len(env):len(env)], claudePromptCacheTTLEnv+"="+claudeRoutedPromptCacheTTL)
}

// claudeInvocation is the folder that Claude Code runs in and its words, without the name of an account before them. The runner that
// comes back knows where the chats of the launch begin.
func (r srRunner) claudeInvocation(ctx context.Context, args []string, baseURL string) (srRunner, string, []string, error) {
	store := claude.DefaultStore()
	configDir, launchArgs, name, err := proxyClaudeInvocation(store, args, func(word string) string { return boxClaudeAccount(ctx, word) })
	if err != nil {
		return r, "", nil, err
	}
	if configDir != "" {
		r.sayNotShared(store.PrepareSharedStateDir(configDir))
	}
	r.beginsOn = r.claudeWish(ctx, baseURL, name)
	return r, configDir, launchArgs, nil
}

// proxyClaudeInvocation reads `[run] [<name>] <claude's own words>`. An account that a box has, and that has no folder here, gets the
// folder of a launch without a name.
func proxyClaudeInvocation(store claude.Store, args []string, onABox func(word string) string) (configDir string, launchArgs []string, account string, err error) {
	name, launchArgs, named := "", args, false
	run := len(args) > 0 && args[0] == "run"
	if run {
		launchArgs = args[1:]
	}
	if len(launchArgs) > 0 && !strings.HasPrefix(launchArgs[0], "-") {
		name, launchArgs, named = launchArgs[0], launchArgs[1:], true
	}
	if !named {
		if name = store.ActiveProfile(); name == "" {
			return "", launchArgs, "", nil
		}
	}
	profile, found, err := store.MatchProfile(name)
	if err != nil {
		return "", nil, "", err
	}
	if !found {
		if named && onABox != nil {
			account = onABox(name)
		}
		if account == "" {
			return "", nil, "", fmt.Errorf("profile %q not found", name)
		}
		configDir, _, _, err = proxyClaudeInvocation(store, nil, nil)
		return configDir, launchArgs, account, err
	}
	if err := setActiveForLaunch(store, profile.Name); err != nil {
		return "", nil, "", err
	}
	if named {
		account = profile.Name
	}
	return store.ClaudeConfigDir(profile.Name), launchArgs, account, nil
}

// boxClaudeAccount is the one Claude account of the boxes that a word names, whole or in part as MatchProfile reads it, and "" for
// none. The daemon knows them by heart, so no box is asked.
func boxClaudeAccount(ctx context.Context, word string) (found string) {
	if word = strings.ToLower(strings.TrimSpace(word)); word == "" || !knowsABox() {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, claudeWishBudget)
	defer cancel()
	names, _ := daemonPeerAccountNames(ctx)
	for _, name := range names {
		if strings.EqualFold(name, word) {
			return name
		}
		if strings.Contains(strings.ToLower(name), word) && name != found {
			if found != "" {
				return ""
			}
			found = name
		}
	}
	return found
}

// claudeWishBudget is how long a launch waits for what this machine's daemon knows by heart.
const claudeWishBudget = 2 * time.Second

// claudeWish is the account that the chats of `sr claude <name>` begin on, "" for whichever the pool chooses. Where the daemon knows
// already that it takes none now, one line says why they begin elsewhere. The wish goes along all the same, since the account may take
// the next chat. The page asks no box and no provider, so a launch costs no request more.
func (r srRunner) claudeWish(ctx context.Context, baseURL, name string) string {
	if name == "" || !validClaudeProxyAccountID(name) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, claudeWishBudget)
	defer cancel()
	why := func(format string, args ...any) {
		fmt.Fprintf(r.errOut, "%s: %s, so chats begin in the pool.\n", r.programOrSubrouter(), fmt.Sprintf(format, args...))
	}
	missing := func() string {
		why("the pool has no account %s", name)
		return ""
	}
	if server, hosted, err := r.launchServer(); err == nil && hosted && baseURL != localBaseURL() {
		inventory, err := r.fetchServerAccounts(ctx, server)
		if err != nil {
			return name // it goes by the name itself
		}
		for _, account := range claudeSubscriptions(inventory) {
			if strings.EqualFold(account.ID, name) || strings.EqualFold(account.Label, name) {
				return strings.TrimSpace(account.ID)
			}
		}
		return missing()
	}
	var known proxy.BudgetReport
	if available, err := r.daemonPage(ctx, proxy.BudgetPath+"?snapshot=1", &known); err != nil || !available {
		return name
	}
	var it *proxy.BudgetedEntry
	for i, entry := range known.Accounts {
		if entry.Provider == accounts.ProviderClaude && strings.EqualFold(entry.ID, name) && (it == nil || !it.TakesChats) {
			it = &known.Accounts[i]
			if away := known.UnreadPeers[entry.Pool]; away != "" {
				it.TakesChats, it.Why = false, "it is on "+entry.Pool+", which does not answer: "+away
			}
		}
	}
	if it != nil {
		if !it.TakesChats {
			why("%s takes no new chats now (%s)", it.ID, it.Why)
		}
		return it.ID
	}
	if profile, ok := claude.DefaultStore().FindProfile(name); ok && profile.MovingTo != "" {
		why("%s is on its way to %s", name, profile.MovingTo)
		return name
	}
	here, _ := daemonAccountNames(ctx)
	if slices.Contains(here, name) || boxClaudeAccount(ctx, name) == name {
		why("%s is for pinned chats alone (%s claude proxy --account %s)", name, r.programOrSubrouter(), name)
		return name
	}
	return missing()
}

func claudeSettingsChildEnvironment(environ []string, baseURL, configDir string) []string {
	environ = envWithoutSubrouterControl(environ)
	env := envWithout(environ, claudeRoutingEnvKeys)
	env = directPlainHTTPEnvironment(env, baseURL)
	if baseURL != "" {
		// Routed: Claude Code sees a non-Anthropic base URL and would turn tool
		// search off. A direct profile launch (no base URL) talks to Anthropic
		// itself, where Claude Code decides on its own.
		env = withClaudeToolSearch(env)
	}
	if configDir != "" {
		env = upsertEnv(env, "CLAUDE_CONFIG_DIR", configDir)
		env = upsertEnv(env, "CLAUDE_CODE_CONFIG_DIR", configDir)
	}
	return env
}

// withClaudeToolSearch appends ENABLE_TOOL_SEARCH=true to a routed Claude Code
// child environment unless the key is already there with any value, even
// empty (the rule withClaudeCacheTTL uses; claudeToolSearchEnv says why the
// key exists). The key goes in the environment, not in the private --settings
// file: Claude Code applies every settings file's env over its environment, so
// a value in the user's or the profile's settings.json still wins, while one
// in the --settings file would outrank theirs. Like the TTL it is not in
// claudeRoutingEnvKeys, so claudeDirect keeps a user's own value.
func withClaudeToolSearch(env []string) []string {
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); name == claudeToolSearchEnv {
			return env
		}
	}
	// The full slice expression forces a copy, so the caller's backing array
	// is never written through.
	return append(env[:len(env):len(env)], claudeToolSearchEnv+"="+claudeRoutedToolSearch)
}

// run is a command about the profiles. srRunner.claude has launched, or refused,
// every other word before.
func (r claudeRunner) run(ctx context.Context, args []string) error {
	switch args[0] {
	case "add", "addr", "login":
		// Before the browser: a sign-in could not be written into the list.
		if _, err := r.store.ProfileInventoryCount(); err != nil {
			return err
		}
	default:
		if err := r.store.ProfilesUnknown(); err != nil {
			return err
		}
	}
	switch args[0] {
	case "add":
		// Upstream #305: `add` mints a one-year setup token; `--oauth` is the
		// browser OAuth login, the same as `addr`.
		options, err := parseClaudeAddArgs(args[1:])
		if err != nil {
			return err
		}
		if options, err = r.confirmNewProfileName(ctx, options); err != nil {
			return err
		}
		if options.oauth {
			return r.addOAuth(ctx, options.name)
		}
		return r.addSetupToken(ctx, options)
	case "addr", "login":
		// `addr` ("add refresh") is the browser OAuth login with a refresh
		// token, the name inferred from the email when omitted. `login` is
		// upstream's spelling of the same thing.
		options, err := parseClaudeAddArgs(args[1:])
		if err != nil {
			return err
		}
		if options.token != "" || options.tokenFromStdin || options.setupToken {
			return fmt.Errorf("sr claude %s is the browser OAuth login and takes no setup token; "+
				"a setup token is 'sr claude add <name>'", args[0])
		}
		options.oauth = true
		if options, err = r.confirmNewProfileName(ctx, options); err != nil {
			return err
		}
		return r.addOAuth(ctx, options.name)
	case "list":
		return r.list(ctx)
	case "switch":
		if len(args) < 2 {
			return r.defaultInteractive(ctx)
		}
		return r.switchProfile(args[1])
	case "remove":
		rest, server, hasServer, err := takeClaudeServerFlag(args[1:])
		if err != nil {
			return err
		}
		// One name, trimmed before it is matched or sent: the server compares
		// confirm as sent, and a blank name is a fragment of every profile's.
		if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
			return errors.New(usageOf("sr", "claude remove"))
		}
		name := strings.TrimSpace(rest[0])
		if hasServer {
			if r.removeFromServer == nil {
				return fmt.Errorf("unknown flag: --server")
			}
			return r.removeFromServer(ctx, name, server)
		}
		return r.remove(ctx, name)
	case "rename":
		if len(args) != 3 || strings.HasPrefix(args[1], "-") || strings.HasPrefix(args[2], "-") {
			return fmt.Errorf("usage: sr claude rename <old> <new>")
		}
		if r.renameProfile == nil {
			return fmt.Errorf("rename is not available")
		}
		return r.renameProfile(ctx, args[1], args[2])
	case "move":
		if r.moveToServer == nil {
			return fmt.Errorf("server move is not available")
		}
		const moveUsage = "usage: sr claude move <name> [<server>]\n       sr claude move <name> --cancel [--force]"
		var positional []string
		cancel, force := false, false
		for _, arg := range args[1:] {
			switch {
			case arg == "--copy":
				return fmt.Errorf("sr claude move never keeps a local copy; 'sr claude push <name> --copy' " +
					"copies a setup token, and a refresh-token profile cannot be copied")
			case arg == "--cancel":
				cancel = true
			case arg == "--force":
				force = true
			case strings.HasPrefix(arg, "-"):
				return fmt.Errorf("unknown option %q\n%s", arg, moveUsage)
			default:
				positional = append(positional, arg)
			}
		}
		if cancel {
			if len(positional) != 1 {
				return errors.New(moveUsage)
			}
			if r.cancelMove == nil {
				return fmt.Errorf("server move is not available")
			}
			return r.cancelMove(ctx, positional[0], force)
		}
		if force || len(positional) < 1 || len(positional) > 2 {
			return errors.New(moveUsage)
		}
		server := ""
		if len(positional) == 2 {
			server = positional[1]
		}
		return r.moveToServer(ctx, positional[0], server)
	case "env":
		if len(args) > 2 {
			return errors.New(claudeEnvUsage)
		}
		selector := ""
		if len(args) == 2 {
			if strings.HasPrefix(args[1], "-") {
				return fmt.Errorf("unknown option %q\n%s", args[1], claudeEnvUsage)
			}
			// An empty name is an unset shell variable, not "the active
			// profile": `sr claude env "$acct"` must not export the account
			// serving you when $acct is empty.
			if strings.TrimSpace(args[1]) == "" {
				return fmt.Errorf("profile name is empty\n%s", claudeEnvUsage)
			}
			selector = args[1]
		}
		return r.env(selector)
	case "pick":
		if r.pick == nil {
			return fmt.Errorf("pick is not available")
		}
		return r.pick(ctx)
	case "first":
		if r.first == nil {
			return fmt.Errorf("first is not available")
		}
		return r.first(ctx, args[1:])
	case "reset":
		if r.reset == nil {
			return fmt.Errorf("reset is not available")
		}
		return r.reset(ctx, args[1:])
	case "push":
		if r.pushToServer == nil {
			return fmt.Errorf("server push is not available")
		}
		const usage = "usage: sr claude push [name] [<server>] [--copy]"
		var positional []string
		copyOnly := false
		for _, arg := range args[1:] {
			switch {
			case arg == "--copy":
				copyOnly = true
			case strings.HasPrefix(arg, "-"):
				return fmt.Errorf("unknown option %q\n%s", arg, usage)
			default:
				positional = append(positional, arg)
			}
		}
		if len(positional) > 2 {
			return errors.New(usage)
		}
		name, server := "", ""
		if len(positional) > 0 {
			name = positional[0]
		}
		if len(positional) == 2 {
			server = positional[1]
		}
		if name == "" {
			var err error
			if name, err = r.loginToPush(readerIsTerminal(r.in)); err != nil || name == "" {
				return err
			}
		}
		return r.pushToServer(ctx, name, server, copyOnly)
	default:
		return unknownCommand("sr", index["claude"], args[0])
	}
}

// loginToPush is the login that `sr claude push` without a name sends: the only one there is,
// or the one that a person at a terminal chooses, "" for none. The active one is the daemon's
// choice of a moment, and a login that has left this machine cannot be called back (the owner's
// session, 2026-12-29), so without a terminal nothing is sent.
func (r claudeRunner) loginToPush(terminal bool) (string, error) {
	var names []string
	for _, profile := range r.store.ListProfiles() {
		names = append(names, profile.Name)
	}
	switch {
	case len(names) == 0:
		return "", errors.New("no Claude login on this machine (sr add claude)")
	case len(names) == 1:
		return names[0], nil
	case !terminal:
		return "", fmt.Errorf("nothing was sent, since this machine has %d Claude logins: %s. Name one: sr claude push <name>", len(names), strings.Join(names, ", "))
	}
	for i, name := range names {
		fmt.Fprintf(r.out, "  %d) %s\n", i+1, name)
	}
	answer, err := promptLine(r.out, bufio.NewReader(r.in), "Which login goes to the server? (# or name, Enter for none): ")
	if err != nil {
		return "", err
	}
	answer = strings.TrimSpace(answer)
	if at, isNumber, err := parsePickerNumber(answer, len(names)); err != nil {
		return "", err
	} else if isNumber {
		return names[at], nil
	}
	if answer == "" {
		fmt.Fprintln(r.out, "Nothing was sent.")
	}
	return answer, nil
}

// removeClaudeAt removes the login from the box that the environment names, or from the one that --server does.
func (r srRunner) removeClaudeAt(ctx context.Context, server srServerConfig, args []string) error {
	if _, _, named, err := takeClaudeServerFlag(args); err == nil && !named {
		args = append(slices.Clone(args), "--server", server.Name)
	}
	return r.claude(ctx, append([]string{"remove"}, args...))
}

// takeClaudeServerFlag reads `--server <server>` / `--server=<server>` out of a
// `sr claude remove` tail. A bare `--server` is an error rather than a name.
func takeClaudeServerFlag(args []string) (rest []string, server string, hasServer bool, err error) {
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--server":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return nil, "", false, errors.New("--server needs the name of a box")
			}
			server, hasServer = args[i+1], true
			i++
		case strings.HasPrefix(arg, "--server="):
			server, hasServer = strings.TrimPrefix(arg, "--server="), true
			if strings.TrimSpace(server) == "" {
				return nil, "", false, errors.New("--server needs the name of a box")
			}
		case strings.HasPrefix(arg, "-"):
			return nil, "", false, fmt.Errorf("unknown option %q\n%s", arg, usageOf("sr", "claude remove"))
		default:
			rest = append(rest, arg)
		}
	}
	return rest, server, hasServer, nil
}

// existingClaudeProfile finds the profile an add or login re-authenticates:
// the exact name, else the one profile whose name differs only in case. A
// server matches Claude names case-insensitively (its own account-import does),
// so `Main` re-auths `main` rather than minting a case twin that would share
// its credential there.
func existingClaudeProfile(store claude.Store, name string) (string, bool) {
	if profile, ok := store.FindProfile(name); ok {
		return profile.Name, true
	}
	for _, profile := range store.ListProfiles() {
		if strings.EqualFold(profile.Name, name) {
			return profile.Name, true
		}
	}
	return "", false
}

type claudeAddOptions struct {
	name           string
	token          string
	tokenFromStdin bool
	// oauth selects the browser OAuth login (`--oauth`/`--login`, or the
	// `addr`/`login` verbs). Upstream #305 made the one-year setup token the
	// default for `add` (owner decision, 2026-09 merge).
	oauth bool
	// setupToken records an explicit --setup-token, so `addr`/`login` can
	// refuse it instead of silently running the OAuth login.
	setupToken bool
	// isNew (--new) says the name is a new account, so a name one character
	// from an existing one is not asked about (confirmNewProfileName).
	isNew bool
}

// parseClaudeAddArgs accepts `[name] [--token TOKEN|-] [--oauth|--setup-token]`
// in any order (upstream). A bare `-` after --token reads the token from stdin
// so scripts never place it on a command line.
func parseClaudeAddArgs(args []string) (claudeAddOptions, error) {
	var options claudeAddOptions
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--oauth", arg == "--login":
			options.oauth = true
		case arg == "--setup-token":
			options.oauth = false
			options.setupToken = true
		case arg == "--new":
			options.isNew = true
		case arg == "--token":
			if i+1 >= len(args) {
				return options, fmt.Errorf("usage: sr add claude <name> --token <token|->")
			}
			i++
			if err := options.setToken(args[i]); err != nil {
				return options, err
			}
		case strings.HasPrefix(arg, "--token="):
			if err := options.setToken(strings.TrimPrefix(arg, "--token=")); err != nil {
				return options, err
			}
		case strings.HasPrefix(arg, "-"):
			return options, fmt.Errorf("unknown option %q\n%s", arg, usageOf("sr", "claude add"))
		default:
			if options.name != "" {
				return options, fmt.Errorf("usage: sr add claude <name> [--token <token|->] [--oauth]")
			}
			options.name = arg
		}
	}
	if options.oauth && (options.token != "" || options.tokenFromStdin) {
		return options, fmt.Errorf("--oauth and --token are mutually exclusive")
	}
	return options, nil
}

func (o *claudeAddOptions) setToken(value string) error {
	if o.token != "" || o.tokenFromStdin {
		return fmt.Errorf("--token was given twice")
	}
	if value == "-" {
		o.tokenFromStdin = true
		return nil
	}
	o.token = strings.TrimSpace(value)
	if o.token == "" {
		return fmt.Errorf("--token requires a value or - for stdin")
	}
	return nil
}

// addSetupToken is `sr add claude <name>` (upstream #305's default): obtain a
// one-year Claude setup token (by running `claude setup-token`, or from
// --token), prove it against Anthropic, and store it as a refresh-less
// credential with its expiry recorded. Nothing here depends on Claude Code
// writing a credential file, so the profile directory is written by Subrouter
// alone.
func (r claudeRunner) addSetupToken(ctx context.Context, options claudeAddOptions) error {
	name := strings.TrimSpace(options.name)
	if name == "" {
		return fmt.Errorf("a profile name is required: use 'sr add claude <email-or-name>' " +
			"(or 'sr claude addr' for a browser login named after its email)")
	}
	if err := claude.ValidateProfileNameAllowEmail(name); err != nil {
		return err
	}
	// An existing profile is re-keyed in place under the spelling it already
	// has, rather than gaining a case twin (see existingClaudeProfile).
	if existing, ok := existingClaudeProfile(r.store, name); ok {
		name = existing
	}
	token := options.token
	switch {
	case options.tokenFromStdin:
		line, err := bufio.NewReader(r.in).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		token = strings.TrimSpace(line)
	case token == "":
		minted, err := r.mintSetupToken(ctx)
		if err != nil {
			return err
		}
		token = minted
	}
	if err := claude.ValidateSetupToken(token); err != nil {
		return err
	}
	issuedAt := time.Now()
	if r.now != nil {
		issuedAt = r.now()
	}
	verify := r.verifyToken
	if verify == nil {
		verify = func(ctx context.Context, token string) error { return verifyClaudeSetupToken(ctx, r.client, token) }
	}
	fmt.Fprintln(r.out, "Verifying the token with Anthropic...")
	err := verify(ctx, token)
	if errors.Is(err, claude.ErrSetupTokenUnchecked) {
		fmt.Fprintf(r.out, "%v.\nThe token is added all the same, and its first turn shows whether it works.\n", err)
	} else if err != nil {
		if errors.Is(err, claude.ErrSetupTokenRejected) {
			return fmt.Errorf("%w; mint a fresh one with 'claude setup-token' and retry", err)
		}
		return fmt.Errorf("could not verify the Claude setup token: %w", err)
	}

	credential := claude.SetupTokenCredential(token, issuedAt)
	expiresAt, _ := credential.ExpiresAtTime()

	if r.ephemeral {
		if r.pushAfterAdd == nil {
			return fmt.Errorf("hosted Claude upload is unavailable")
		}
		if err := r.store.ImportProfileCredential(name, credential); err != nil {
			return err
		}
		if err := r.pushAfterAdd(ctx, name); err != nil {
			return fmt.Errorf("upload Claude credential: %w", err)
		}
		fmt.Fprintf(r.out, "\nAdded Claude account %q to hosted cmux (setup token, expires %s).\n", name, formatSetupTokenExpiry(expiresAt, issuedAt))
		fmt.Fprintln(r.out, "Local Claude auth was left unchanged.")
		return nil
	}

	imported := false
	if _, err := r.mutateProfileInventory(ctx, func() (bool, error) {
		err := r.store.ImportProfileCredential(name, credential)
		imported = err == nil
		return imported, err
	}); err != nil {
		if imported {
			// The credential is durably registered; a publication teardown
			// failure must not delete a profile a worker can already observe.
			return fmt.Errorf("register Claude profile committed before publication teardown failed: %w", err)
		}
		return err
	}

	fmt.Fprintf(r.out, "\nAdded Claude profile %q from a setup token.\n", name)
	fmt.Fprintf(r.out, "Expires %s. Re-run 'sr add claude %s' before then; setup tokens do not renew.\n", formatSetupTokenExpiry(expiresAt, issuedAt), name)
	// Upstream's automatic copy to the server that a command is for. A setup token has no
	// refresh token, so the copies cannot race -- which is the whole reason
	// this copy is kept while an OAuth add never uploads (addOAuth).
	if r.pushAfterAdd != nil {
		if err := r.pushAfterAdd(ctx, name); err != nil {
			fmt.Fprintf(r.errOut, "warning: server upload failed (profile stays local-only): %v\n", err)
			fmt.Fprintf(r.errOut, "Retry with: sr claude push %s\n", name)
		}
	}
	fmt.Fprintf(r.out, "\n  sr claude switch %s\n", name)
	fmt.Fprintf(r.out, "  sr claude run %s\n", name)
	return nil
}

// mintSetupToken runs `claude setup-token` attached to the user's terminal and
// captures the token Claude prints. The prompt remains as a fallback for CLI
// versions that do not print a machine-detectable token.
func (r claudeRunner) mintSetupToken(ctx context.Context) (string, error) {
	claudePath, ok := claude.DetectCLI()
	if !ok {
		return "", fmt.Errorf("Claude CLI not found. Install from https://claude.ai/download, or pass --token <token> from a machine that has it")
	}
	// A scratch config dir keeps the mint away from the user's own Claude
	// login and skips the first-run wizard; setup-token itself writes nothing.
	scratchDir, err := os.MkdirTemp("", "sr-claude-setup-token-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratchDir)
	if err := prepareClaudeLoginFastPath(scratchDir); err != nil {
		fmt.Fprintf(r.errOut, "Warning: could not pre-seed the Claude scratch config: %s\n", err)
	}
	fmt.Fprintln(r.out, "Starting 'claude setup-token'...")
	fmt.Fprintln(r.out, "Complete the browser login. Claude prints a token valid for one year; paste it at the prompt that follows.")
	fmt.Fprintln(r.out)
	cmd := exec.CommandContext(ctx, claudePath, "setup-token")
	cmd.Dir = scratchDir
	cmd.Stdin = r.in
	var transcript bytes.Buffer
	cmd.Stdout = io.MultiWriter(r.out, &transcript)
	cmd.Stderr = io.MultiWriter(r.errOut, &transcript)
	cmd.Env = claude.EnvForConfigDir(scratchDir)
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("claude setup-token did not complete: %w", err)
	}
	r.restoreTerminal()
	if token := claudeSetupTokenPattern.FindString(transcript.String()); token != "" {
		return token, nil
	}
	fmt.Fprintln(r.out)
	reader := bufio.NewReader(r.in)
	token, err := promptSecret(r.out, reader, r.in, "Paste the token printed above (sk-ant-oat01-...): ")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(token), nil
}

// formatSetupTokenExpiry renders "2027-09-02 (in 365 days)". Days are rounded
// so a token minted seconds ago reads as one year, not 364 days.
func formatSetupTokenExpiry(expiresAt, now time.Time) string {
	days := int(math.Round(expiresAt.Sub(now).Hours() / 24))
	switch {
	case days < 0:
		return expiresAt.UTC().Format("2006-01-02") + " (expired)"
	case days == 0:
		return expiresAt.UTC().Format("2006-01-02") + " (today)"
	case days == 1:
		return expiresAt.UTC().Format("2006-01-02") + " (in 1 day)"
	default:
		return fmt.Sprintf("%s (in %d days)", expiresAt.UTC().Format("2006-01-02"), days)
	}
}

// addOAuth is the browser OAuth login -- `sr claude addr`, `sr claude login`,
// `sr add claude --oauth`. Claude Code writes a refreshable credential into the
// profile directory and Subrouter adopts it.
//
// It NEVER copies. Upstream copied the new profile to its default server
// afterwards, which leaves one refresh-token chain in two places: Anthropic
// rotates the refresh token on every refresh, the second refresher holds a
// rotated-away token, and that copy is dead for good (seven-alpha and
// ten-alpha were lost exactly this way). The credential reaches a server only
// by a move, which removes the local copy once the server can use it: `sr
// claude move`, or settleOAuthAdd when a server already holds the name.
func (r claudeRunner) addOAuth(ctx context.Context, name string) error {
	claudePath, ok := claude.DetectCLI()
	if !ok {
		return fmt.Errorf("Claude CLI not found. Install from https://claude.ai/download")
	}

	// The browser step gets a folder of its own, so one that fails touches no
	// login that is there, and one that ends is an import like any other.
	if existing, ok := existingClaudeProfile(r.store, name); ok {
		name = existing
		fmt.Fprintf(r.out, "Profile %q already exists -- signing in to it again.\n", name)
	} else if name != "" {
		if err := claude.ValidateProfileNameAllowEmail(name); err != nil {
			return err
		}
	}
	instancePath, tempDir, err := r.store.CreateTempInstance()
	if err != nil {
		return err
	}
	claudeConfigDir := r.store.PreferredInstancePath(instancePath)
	if err := prepareClaudeLoginFastPath(claudeConfigDir); err != nil {
		fmt.Fprintf(r.errOut, "Warning: could not pre-seed the login fast path: %s\n", err)
	}

	discard := func(loginErr error) error {
		return errors.Join(loginErr, r.store.CleanupInstance(tempDir))
	}
	landed := func(credential *claude.CredentialInfo) bool {
		return credential != nil && credential.AccessToken != ""
	}

	// The bare `claude` TUI needs a controlling terminal. Without one it
	// silently degrades into `--print` mode and dies on the empty prompt, so
	// `sr add claude` only ever worked when a human typed it into a terminal.
	// `claude auth login` is the same OAuth flow without the TUI, which makes
	// the command usable from a script, an agent, or a non-interactive SSH
	// session. Older Claude builds lack the subcommand and keep the TUI path.
	if claudeSupportsAuthLogin(ctx, claudePath) {
		if err := r.runClaudeAuthLogin(ctx, claudePath, claudeConfigDir); err != nil {
			return discard(fmt.Errorf("Claude login did not complete: %w", err))
		}
	} else {
		fmt.Fprintln(r.out, "Starting Claude Code...")
		fmt.Fprintln(r.out, "Complete the OAuth login in your browser; Claude closes automatically once the login lands.")
		fmt.Fprintln(r.out)

		// Passing "/login" as the initial prompt triggers the login flow; with
		// forceLoginMethod seeded, Claude opens the browser directly.
		cmd := exec.CommandContext(ctx, claudePath, "/login")
		cmd.Dir = claudeConfigDir
		cmd.Stdin = r.in
		cmd.Stdout = r.out
		cmd.Stderr = r.errOut
		cmd.Env = claude.EnvForConfigDir(claudeConfigDir)
		exitErr, autoClosed := r.runClaudeUntilCredential(ctx, cmd, claudeConfigDir, landed)
		if exitErr != nil && !autoClosed {
			return discard(fmt.Errorf("Claude login did not complete: %w", exitErr))
		}
	}

	// The verdict is the credential in the folder, never `claude auth status`:
	// a claude that saves the login to another store answers logged in all the
	// same, as the claude-route shim did from its placeholder token (PATCHES §73).
	var credential *claude.CredentialInfo
	reading, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	err = fsutil.Until(reading, func() (err error) {
		credential, err = r.store.ReadCredential(ctx, claudeConfigDir)
		return err
	})
	if err != nil {
		return fmt.Errorf("could not read the new login to confirm it: %w. Nothing was changed, and %s was kept, since the login may be in it", err, claudeConfigDir)
	}
	if !landed(credential) {
		return discard(fmt.Errorf("login finished but was saved outside this profile's credential store (%s). The usual cause is CLAUDE_SECURESTORAGE_CONFIG_DIR in the environment, or a claude wrapper on PATH (%s) that sets it", claudeConfigDir, claudePath))
	}
	// auth status only names the account and its plan.
	status, _ := claude.AuthStatusForPath(ctx, claudePath, claudeConfigDir)
	if status == nil || !status.LoggedIn {
		if name == "" {
			return discard(errors.New("login landed, but 'claude auth status' could not name the account; run 'sr claude addr <name>'"))
		}
		status = &claude.AuthStatus{}
	}
	profileName := cmp.Or(name, status.Email, "default")
	if existing, ok := existingClaudeProfile(r.store, profileName); ok {
		profileName = existing
	}
	owner := claude.LoginOwner{Email: status.Email, Organization: status.OrgID}
	if err := r.confirmSameAccount(ctx, profileName, owner); err != nil {
		return discard(err)
	}
	// The login is made and its only copy is here, so a Ctrl-C no longer counts.
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claudeProfileReconcileTimeout)
	defer cancel()
	_, known := r.store.FindProfile(profileName)
	stored, err := r.mutateProfileInventory(storeCtx, func() (bool, error) {
		store := func() error { return r.store.RegisterProfile(profileName, tempDir) }
		if known {
			store = func() error { return r.store.ImportProfileCredential(profileName, *credential) }
		}
		err := store()
		return err == nil, err
	})
	switch {
	case err != nil && stored:
		return fmt.Errorf("the new login of %q is stored, and a running daemon may not have heard of it: %w", profileName, err)
	case err != nil:
		return fmt.Errorf("the new login of %q could not be stored: %w. It was kept in %s, and nothing else was changed", profileName, err, claudeConfigDir)
	}
	if err := r.store.NoteLoginOwner(storeCtx, profileName, credential.Version(), owner); err != nil {
		fmt.Fprintf(r.errOut, "Warning: whose login %q is could not be written down, so the next sign-in to it asks you: %v\n", profileName, err)
	}
	if known {
		if err := r.store.CleanupInstance(tempDir); err != nil {
			fmt.Fprintf(r.errOut, "Warning: a second copy of this login could not be deleted from %s: %v\n", claudeConfigDir, err)
		}
	} else if err := r.store.HoldProfileRefresh(storeCtx, profileName, func() error { return r.store.TakeLogin(storeCtx, profileName) }); err != nil {
		fmt.Fprintf(r.errOut, "Warning: the login is still in the Keychain, and the first turn moves it into its file: %v\n", err)
	}

	plan := ""
	if status.SubscriptionType != "" {
		plan = " [" + status.SubscriptionType + "]"
	}
	email := ""
	if status.Email != "" {
		email = " (" + status.Email + ")"
	}
	if r.ephemeral {
		if r.pushAfterAdd == nil {
			return fmt.Errorf("hosted Claude upload is unavailable")
		}
		if err := r.pushAfterAdd(ctx, profileName); err != nil {
			return fmt.Errorf("upload Claude credential: %w", err)
		}
		fmt.Fprintf(r.out, "\nAdded Claude account %q to hosted cmux.%s%s\n", profileName, email, plan)
		fmt.Fprintln(r.out, "Local Claude auth was left unchanged.")
		return nil
	}

	fmt.Fprintf(r.out, "\nAdded Claude profile %q.%s%s\n", profileName, email, plan)
	// What it prints names servers, so a machine without a box does not run it
	// (PATCHES 17).
	if r.settleOAuthAdd != nil && knowsABox() {
		moved, err := r.settleOAuthAdd(ctx, profileName)
		if err != nil || moved {
			return err
		}
	}
	file := filepath.Join(r.store.ClaudeConfigDir(profileName), ".credentials.json")
	if _, err := os.Stat(file); err == nil && runtime.GOOS == "darwin" {
		fmt.Fprintf(r.out, "This login is in a private file, %s, and not in the Keychain.\n", file)
	}
	fmt.Fprintf(r.out, "\n  sr claude switch %s\n", profileName)
	fmt.Fprintf(r.out, "  sr claude run %s\n", profileName)
	return nil
}

// prepareClaudeLoginFastPath has Claude Code begin the browser sign-in at once in
// a new folder: without its first-run wizard, and without asking whether the
// account is one of claude.ai. The user's MCP servers are in the folder's
// .claude.json already, and stay.
func prepareClaudeLoginFastPath(configDir string) error {
	state, err := readClaudeConfigFile(filepath.Join(configDir, ".claude.json"))
	if err != nil {
		return err
	}
	state.value["hasCompletedOnboarding"] = true
	settings := claudeConfigFile{path: filepath.Join(configDir, "settings.json"), value: map[string]any{"forceLoginMethod": "claudeai"}}
	return errors.Join(state.write(), settings.write())
}

func (r claudeRunner) list(ctx context.Context) error {
	displayClaudeProfiles(r.out, r.fetchInfos(ctx), false)
	return nil
}

func (r claudeRunner) defaultInteractive(ctx context.Context) error {
	profiles := r.store.ListProfiles()
	if len(profiles) == 0 {
		fmt.Fprintln(r.out, "No Claude profiles. Run 'sr add claude' to create one.")
		return nil
	}
	infos := r.fetchInfos(ctx)
	displayClaudeProfiles(r.out, infos, true)
	reader := bufio.NewReader(r.in)
	answer, err := promptLine(r.out, reader, "Switch to (#): ")
	if err != nil {
		return err
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return nil
	}
	if idx, isNumber, err := parsePickerNumber(answer, len(infos)); err != nil {
		return err
	} else if isNumber {
		return r.switchProfile(infos[idx].Name)
	}
	return r.switchProfile(answer)
}

func (r claudeRunner) fetchInfos(ctx context.Context) []claude.ProfileInfo {
	profiles := r.store.ListProfiles()
	active := r.store.ActiveProfile()
	claudePath, _ := claude.DetectCLI()
	infos := make([]claude.ProfileInfo, len(profiles))
	var wg sync.WaitGroup
	for i, profile := range profiles {
		i, profile := i, profile
		infos[i] = claude.ProfileInfo{Name: profile.Name, Active: profile.Name == active, CreatedAt: profile.CreatedAt}
		wg.Add(1)
		go func() {
			defer wg.Done()
			claudeConfigDir := r.store.ClaudeConfigDir(profile.Name)
			if elsewhere, err := profilePointsElsewhere(claudeConfigDir); elsewhere || err != nil {
				infos[i].Error = cmp.Or(err, fmt.Errorf("%s points Claude Code at another machine by plain http; take %s out of it", filepath.Join(claudeConfigDir, "settings.json"), elsewhereKeys))
				return
			}
			var auth *claude.AuthStatus
			var credential *claude.CredentialInfo
			var authErr, credentialErr error
			var inner sync.WaitGroup
			inner.Add(2)
			go func() {
				defer inner.Done()
				auth, authErr = claude.AuthStatusForPath(ctx, claudePath, claudeConfigDir)
			}()
			go func() {
				defer inner.Done()
				credential, credentialErr = r.store.ReadCredential(ctx, claudeConfigDir)
			}()
			inner.Wait()
			if authErr != nil {
				infos[i].Error = authErr
				return
			}
			if credentialErr != nil {
				infos[i].Error = credentialErr
				return
			}
			infos[i].Auth = auth
			infos[i].Credential = credential
			if credential != nil && credential.AccessToken != "" {
				usage, err := claude.FetchUsage(ctx, r.client, credential.AccessToken)
				if err == nil {
					infos[i].Usage = usage
				}
			}
		}()
	}
	wg.Wait()
	return infos
}

func (r claudeRunner) switchProfile(selector string) error {
	profile, ok, err := r.store.MatchProfile(selector)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no profile matching %q", selector)
	}
	if err := r.store.SetActiveProfile(profile.Name); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Active Claude profile: %s\n", profile.Name)
	configDir := r.store.ClaudeConfigDir(profile.Name)
	if elsewhere, err := profilePointsElsewhere(configDir); err != nil || elsewhere {
		if elsewhere {
			fmt.Fprintf(r.out, "\nIts settings.json points Claude Code at another machine. Take ANTHROPIC_BASE_URL out of %s first.\n", filepath.Join(configDir, "settings.json"))
		}
		return err
	}
	fmt.Fprintf(r.out, "\n  export CLAUDE_CONFIG_DIR=%s\n", configDir)
	fmt.Fprintln(r.out, "\nOr add to shell rc: eval \"$(sr claude env)\"")
	return nil
}

// remove is local `sr claude remove <name>`: the profile whose whole name is
// selector, in any case, and never one a fragment reaches.
func (r claudeRunner) remove(ctx context.Context, selector string) error {
	name, ok := wholeNameClaudeProfile(r.store.ListProfiles(), selector)
	if !ok {
		return claudeRemovalMiss(r.store.ListProfiles(), selector)
	}
	if err := r.removeProfileInventory(ctx, name); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Removed Claude profile: %s\n", name)
	return nil
}

func (r claudeRunner) mutateProfileInventory(ctx context.Context, mutate func() (bool, error)) (committed bool, err error) {
	trackedMutate := func() (bool, error) {
		committed, err = mutate()
		return committed, err
	}
	if r.mutateProfileInventoryForTest != nil {
		err = r.mutateProfileInventoryForTest(ctx, trackedMutate)
		return committed, err
	}
	if r.ephemeral {
		return trackedMutate()
	}
	err = proxy.PublishAccountDiskMutation(ctx, r.store.Dir, trackedMutate)
	return committed, err
}

func (r claudeRunner) removeProfileInventory(ctx context.Context, name string) error {
	_, err := r.mutateProfileInventory(ctx, func() (bool, error) {
		removed, err := r.store.RemoveProfile(name)
		if err != nil {
			return removed, err
		}
		if !removed {
			return false, fmt.Errorf("profile %q not found", name)
		}
		return true, nil
	})
	return err
}

const claudeEnvUsage = "usage: sr claude env [name]"

// env prints the CLAUDE_CONFIG_DIR export for the named profile, or for the
// active profile when no name is given. It used to take no argument and ignore
// any it was handed, so `sr claude env seven-alpha` printed the ACTIVE
// profile's directory (main's, on 2026-08-28, for seven-alpha and ten-alpha
// alike), and a re-auth pointed there overwrote the account serving you
// (PATCHES §36).
//
// The name resolves as `sr claude addr <name>` resolves it (existingClaudeProfile:
// the exact name, else the one that differs only in case), not by the fragment
// matching of `run` and `switch`. The output decides where a sign-in writes, so
// a name that is not a profile must not land on one that merely contains it:
// `sr claude env seven` for a new account "seven" would export seven-alpha's
// directory and the login would overwrite it. Anything else is an error that
// prints nothing, so `eval "$(sr claude env typo)"` exports nothing. Naming a
// profile does not make it the active one.
func (r claudeRunner) env(selector string) error {
	name := r.store.ActiveProfile()
	if selector != "" {
		found, ok := existingClaudeProfile(r.store, strings.TrimSpace(selector))
		if !ok {
			if profile, fragment, _ := r.store.MatchProfile(selector); fragment {
				return fmt.Errorf("profile %q not found (did you mean %q? env takes a profile's full name)", selector, profile.Name)
			}
			return fmt.Errorf("profile %q not found", selector)
		}
		name = found
	}
	if name == "" {
		return nil
	}
	configDir := r.store.ClaudeConfigDir(name)
	if elsewhere, err := profilePointsElsewhere(configDir); err != nil {
		return err
	} else if elsewhere {
		return fmt.Errorf("profile %q points Claude Code at another machine: take %s out of %s first", name, elsewhereKeys, filepath.Join(configDir, "settings.json"))
	}
	fmt.Fprintf(r.out, "export CLAUDE_CONFIG_DIR=%s\n", configDir)
	return nil
}

// runClaudeUntilCredential runs the interactive Claude login and polls for the
// OAuth credential landing in the profile's config dir. As soon as it appears,
// the Claude process is closed automatically so the user does not have to exit
// by hand. Returns the process exit error and whether we initiated the close
// (in which case a non-nil exit error is expected and not a failure).
// claudeSupportsAuthLogin reports whether the installed Claude CLI exposes the
// non-TUI `claude auth login` command. The probe is a --help run, so it needs
// no terminal of its own and cannot start a login.
func claudeSupportsAuthLogin(ctx context.Context, claudePath string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, claudePath, "auth", "login", "--help").Run() == nil
}

// runClaudeAuthLogin drives the OAuth login for one profile's config directory.
// Claude prints an authorization URL and opens a browser, then waits on stdin
// for the code the callback page hands back. A browser on this machine ends the
// sign-in by itself, and from any other the code has to come, so stdin stays
// connected to whoever is driving the login.
func (r claudeRunner) runClaudeAuthLogin(ctx context.Context, claudePath, claudeConfigDir string) error {
	fmt.Fprintln(r.out, "Sign in in the browser. If it shows you a code at the end, paste that here and press Return.")
	fmt.Fprintln(r.out)

	cmd := exec.CommandContext(ctx, claudePath, "auth", "login", "--claudeai")
	cmd.Stdin = r.in
	// Claude Code turns the terminal's own echo off and draws what is typed by itself, but only on a terminal. With a pipe for its
	// words a pasted code could not be seen, nor that Return had sent it.
	// 2026-12-31, the owner: "I should see the code that I'm pasting and when I press return make it clear that I pasted a code in!"
	cmd.Stdout = r.out
	if !writerIsTerminal(r.out) {
		cmd.Stdout = &claudeLoginURLEcho{out: r.out}
	}
	cmd.Stderr = r.errOut
	// EnvForConfigDir (upstream) also strips inherited Claude routing selectors
	// and SUBROUTER_* variables, so an exported ANTHROPIC_BASE_URL or a stale
	// CLAUDE_CODE_OAUTH_TOKEN cannot redirect or shadow the login.
	cmd.Dir = claudeConfigDir
	cmd.Env = claude.EnvForConfigDir(claudeConfigDir)
	return cmd.Run()
}

// claudeLoginURLPattern matches the authorization URL Claude prints. The URL is
// terminated by the OSC-8 hyperlink escape around it (ESC or BEL), and both
// bytes are excluded so the match stops at the end of the first URL rather than
// running into the copy Claude emits as the link text.
var claudeLoginURLPattern = regexp.MustCompile(`https://[^\s\x1b\x07\\]*oauth/authorize\?[^\s\x1b\x07\\]+`)

// claudeLoginURLEcho forwards Claude's login output untouched and, the first
// time an authorization URL goes by, repeats it on a clean line of its own.
// Claude wraps that URL in OSC-8 hyperlink escapes and emits it twice, back to
// back, which a terminal renders as one link but which is unreadable once the
// output is captured to a file — which is exactly what a script or an agent
// driving this command does.
type claudeLoginURLEcho struct {
	out     io.Writer
	buf     []byte
	printed bool
}

func (w *claudeLoginURLEcho) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	if w.printed {
		return n, err
	}
	// A single write can split the URL, so match against the accumulated
	// stream rather than this chunk alone.
	w.buf = append(w.buf, p...)
	if match := claudeLoginURLPattern.Find(w.buf); match != nil {
		url := string(match)
		if i := strings.Index(url[len("https://"):], "https://"); i >= 0 {
			url = url[:len("https://")+i]
		}
		w.printed = true
		w.buf = nil
		fmt.Fprintf(w.out, "\nLogin URL: %s\n\n", url)
		return n, err
	}
	if len(w.buf) > 1<<15 {
		w.buf = w.buf[len(w.buf)-(1<<14):]
	}
	return n, err
}

func (r claudeRunner) runClaudeUntilCredential(ctx context.Context, cmd *exec.Cmd, claudeConfigDir string, landed func(*claude.CredentialInfo) bool) (error, bool) {
	if err := cmd.Start(); err != nil {
		return err, false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err, false
		case <-ctx.Done():
			err := closeInteractiveProcess(cmd, done)
			return err, true
		case <-ticker.C:
			credential, _ := r.store.ReadCredential(ctx, claudeConfigDir)
			if !landed(credential) {
				continue
			}
			fmt.Fprintln(r.errOut, "\nLogin detected; closing Claude...")
			err := closeInteractiveProcess(cmd, done)
			r.restoreTerminal()
			return err, true
		}
	}
}

// closeInteractiveProcess ends an interactive TUI process: SIGINT twice (Claude
// requires a double Ctrl-C), then SIGTERM, then SIGKILL, waiting briefly after
// each signal.
func closeInteractiveProcess(cmd *exec.Cmd, done <-chan error) error {
	if cmd.Process == nil {
		return <-done
	}
	for i := 0; i < 2; i++ {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-done:
			return err
		case <-time.After(750 * time.Millisecond):
		}
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
	}
	_ = cmd.Process.Kill()
	return <-done
}

// restoreTerminal best-effort resets the controlling terminal in case the
// closed TUI left it in raw mode.
func (r claudeRunner) restoreTerminal() {
	stdin, ok := r.in.(*os.File)
	if !ok {
		return
	}
	cmd := exec.Command("stty", "sane")
	cmd.Stdin = stdin
	_ = cmd.Run()
}

// setActiveForLaunch makes the launched profile the active one. A list that
// cannot be read keeps nobody from working on a login that is there.
func setActiveForLaunch(store claude.Store, name string) error {
	if store.ProfileListError() != nil {
		return nil
	}
	return store.SetActiveProfile(name)
}

func managedClaudeLaunchArgs(args []string, settingsPath string) ([]string, error) {
	// Managed settings would go before the route. The caller's --settings are in
	// the file already (withClaudeCLISettings).
	return claudeLaunchArgs(args, settingsPath, "--settings", "--managed-settings")
}

// claudeLaunchArgs puts --settings in front of args, without the options in
// dropped, each of which has a value. After `--` nothing is an option.
func claudeLaunchArgs(args []string, settingsPath string, dropped ...string) ([]string, error) {
	clean := []string{"--settings", settingsPath}
	for i := 0; i < len(args); i++ {
		name, value, joined := strings.Cut(args[i], "=")
		if name == "--" && !joined {
			return append(clean, args[i:]...), nil
		}
		if !slices.Contains(dropped, name) {
			clean = append(clean, args[i])
			continue
		}
		if !joined && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
			value = args[i]
		}
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("%s requires a value", name)
		}
	}
	return clean, nil
}

func isolatedClaudeSettingSourcesArgs(args []string) ([]string, error) {
	clean := make([]string, 0, len(args)+2)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			clean = append(clean, args[i:]...)
			break
		}
		switch {
		case arg == "--setting-sources":
			if i+1 >= len(args) || args[i+1] == "--" {
				return nil, fmt.Errorf("%s requires a value", arg)
			}
			i++
		case strings.HasPrefix(arg, "--setting-sources="):
			// Drop caller-selected persisted sources. Direct mode must not reload a
			// config selector or provider route after its environment is scrubbed.
		default:
			clean = append(clean, arg)
		}
	}
	return append([]string{"--setting-sources", ""}, clean...), nil
}

// elsewhereKeys are what sent a profile to another machine. Either one alone does.
const elsewhereKeys = "ANTHROPIC_BASE_URL and " + managedClaudeServerURLEnv

// profilePointsElsewhere reports a profile whose settings.json has Claude Code go to another machine by plain http, as builds until
// December 2026 could have it. An agent runs on this machine's daemon.
func profilePointsElsewhere(configDir string) (bool, error) {
	env, err := managedClaudeEnv(configDir)
	parsed, _ := url.Parse(strings.TrimSpace(env["ANTHROPIC_BASE_URL"]))
	return strings.TrimSpace(env[managedClaudeServerURLEnv]) != "" ||
		parsed != nil && strings.EqualFold(parsed.Scheme, "http") && !isLoopbackServerHost(parsed.Hostname()), err
}

// managedClaudeEnv is the env of a profile's settings.json, nil without the file.
func managedClaudeEnv(configDir string) (map[string]string, error) {
	body, err := os.ReadFile(filepath.Join(configDir, "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read managed Claude settings: %w", err)
	}
	var settings struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		return nil, fmt.Errorf("parse managed Claude settings: %w", err)
	}
	return settings.Env, nil
}

// claudeProxySessionKeyEnv names one conversation that runs as many short
// Claude processes (a caller that starts a fresh `claude -p` per turn). The
// proxy sends it as X-Subrouter-Session, which outranks each process's own
// X-Claude-Code-Session-Id, so the server keeps the conversation on one
// sticky account and its prompt cache stays readable across processes.
const claudeProxySessionKeyEnv = "SUBROUTER_SESSION_KEY"

var claudeProxySessionKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// claudeProxySessionKey is the caller's session key, or "" when unset or not
// a plain token (it becomes a header line).
func claudeProxySessionKey() string {
	key := strings.TrimSpace(os.Getenv(claudeProxySessionKeyEnv))
	if !claudeProxySessionKeyPattern.MatchString(key) {
		return ""
	}
	return key
}

// proxyClaudeLaunchSettings has accountID as a pin, which no turn leaves, beginsOn as the account that each chat begins on, and waits as
// the header of takeRetryFlags.
func proxyClaudeLaunchSettings(baseURL, proxyToken, configDir, accountID, beginsOn, waits string) ([]byte, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID != "" && !validClaudeProxyAccountID(accountID) {
		return nil, fmt.Errorf("encode Claude proxy launch settings: invalid forced account ID")
	}
	baseURL = strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
	customHeaders := "X-Subrouter-Agent: claude" + waits
	if client := srClientName(); client != "" {
		customHeaders += "\n" + clientNameHeader + ": " + client
	}
	if version := srClientVersion(); version != "" {
		customHeaders += "\n" + clientVersionHeader + ": " + version
	}
	if accountID != "" {
		customHeaders += "\nX-Subrouter-Account-ID: " + accountID
	} else {
		customHeaders += claudeWishHeader(beginsOn)
	}
	if key := claudeProxySessionKey(); key != "" {
		customHeaders += "\nX-Subrouter-Session: " + key
	}
	return claudeLaunchSettingsJSON(configDir, map[string]string{
		"ANTHROPIC_BASE_URL":       baseURL,
		"ANTHROPIC_AUTH_TOKEN":     proxyToken,
		"ANTHROPIC_CUSTOM_HEADERS": customHeaders,
		// Claude fetches /v1/models through this same authenticated route on
		// startup. Keep discovery, cache, and picker policy in the client;
		// Anthropic owns the model list, including models released after sr.
		"CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "1",
	})
}

// claudeWishHeader has the daemon begin each chat of the launch, and each of their subagents, on the account.
func claudeWishHeader(beginsOn string) string {
	if beginsOn == "" {
		return ""
	}
	return "\nX-Subrouter-Preferred-Account-ID: " + beginsOn
}

func claudeLaunchSettingsJSON(configDir string, env map[string]string) ([]byte, error) {
	// Claude merges --settings with the selected CLAUDE_CONFIG_DIR settings.
	// Empty strings are Claude's own neutral value for provider-selection flags:
	// its provider overlay clears every flag before enabling one. Clear every
	// known routing value here as well so a reused profile cannot retain a
	// Bedrock, Vertex, gateway, or other alternate-provider route underneath the
	// private launch settings. Intended Subrouter values are applied last.
	authoritative := make(map[string]string, len(claudeRoutingEnvKeys)+len(env))
	for _, key := range claudeRoutingEnvKeys {
		// An explicitly empty CLAUDE_CONFIG_DIR is not the default directory:
		// Claude treats it as the current working directory. An explicitly set
		// ~/.claude also selects a separate Keychain namespace on macOS. For a
		// normal direct login, leave both selectors absent after scrubbing the
		// child environment; managed profiles pass a non-empty directory below.
		// Whether an empty profile or folder of Anthropic's own counts as none is
		// not known, so those two are only taken out of the environment.
		if configDir == "" && (key == "CLAUDE_CONFIG_DIR" || key == "CLAUDE_CODE_CONFIG_DIR") ||
			key == "ANTHROPIC_PROFILE" || key == "ANTHROPIC_CONFIG_DIR" {
			continue
		}
		authoritative[key] = ""
	}
	if configDir != "" {
		// Keep Claude's dynamically consulted config selectors pinned to the same
		// durable profile selected for the child process. Clearing them would route
		// later session reads and writes back to the user's default profile.
		authoritative["CLAUDE_CONFIG_DIR"] = configDir
		authoritative["CLAUDE_CODE_CONFIG_DIR"] = configDir
		// Claude Code reads an empty one as the bare `Claude Code-credentials`
		// item, the user's own login, whatever CLAUDE_CONFIG_DIR says. The
		// profile's directory names the item CLAUDE_CONFIG_DIR alone would.
		// With no configDir, empty and absent are the same default store.
		authoritative["CLAUDE_SECURESTORAGE_CONFIG_DIR"] = configDir
	}
	for key, value := range env {
		authoritative[key] = value
	}
	override, err := json.Marshal(map[string]any{"env": authoritative})
	if err != nil {
		return nil, fmt.Errorf("encode managed Claude launch settings: %w", err)
	}
	return override, nil
}

// claudeAWS launches Claude Code in Amazon Bedrock gateway mode, routed through
// this machine's daemon and its /bedrock endpoint. The daemon holds the AWS
// credentials and SigV4-signs each request, so teammates need no AWS access.
// All flags after an optional --model are passed through to Claude Code
// unchanged. --model accepts a friendly alias (fable, opus, sonnet, haiku), a
// first-party claude-* id, or a full Bedrock model id / inference profile; it
// defaults to the newest Fable.
func (r srRunner) claudeAWS(ctx context.Context, args []string) error {
	server, ok, err := r.launchServer()
	if err != nil {
		return err
	}
	if !ok {
		server = srServerConfig{Name: "local", URL: codexProxyRootURL(localBaseURL())}
	}
	protectedServer := server
	if strings.TrimSpace(protectedServer.TenantKey) == "" {
		protectedServer.TenantKey = "protected-bedrock-request"
	}
	secureRoot, err := secureTenantServerURL(ctx, server.URL, protectedServer)
	if err != nil {
		return err
	}
	baseURL := strings.TrimRight(secureRoot, "/") + "/bedrock"

	model := "fable"
	region := "us-east-1"
	passthrough := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--model", "-m":
			if i+1 >= len(args) {
				return fmt.Errorf("--model requires a value")
			}
			model = args[i+1]
			i++
		case "--aws-region":
			if i+1 >= len(args) {
				return fmt.Errorf("--aws-region requires a value")
			}
			region = args[i+1]
			i++
		default:
			passthrough = append(passthrough, args[i])
		}
	}

	claudePath, ok := claude.DetectCLI()
	if !ok {
		return fmt.Errorf("Claude CLI not found. Install from https://claude.ai/download")
	}
	cmd := exec.CommandContext(ctx, claudePath, passthrough...)
	cmd.Stdin = r.in
	cmd.Stdout = r.out
	cmd.Stderr = r.errOut
	gatewayToken := cmp.Or(strings.TrimSpace(os.Getenv("SUBROUTER_BEDROCK_GATEWAY_TOKEN")), clientTokenFor(server.URL))
	env := claudeAWSChildEnvironment(os.Environ(), baseURL, region, model, gatewayToken)
	cmd.Env = directPlainHTTPEnvironment(env, baseURL)
	return cmd.Run()
}

func claudeAWSChildEnvironment(environ []string, baseURL, region, model, gatewayToken string) []string {
	id, suffix := models.Bedrock(model)
	small, _ := models.Bedrock(models.Haiku)
	env := envWithoutSubrouterControl(environ)
	env = envWithout(env, claudeRoutingEnvKeys)
	env = envWithoutPrefix(env, "AWS_")
	env = append(env,
		"CLAUDE_CODE_USE_BEDROCK=1",
		"CLAUDE_CODE_SKIP_BEDROCK_AUTH=1",
		"ANTHROPIC_BEDROCK_BASE_URL="+baseURL,
		"AWS_REGION="+region,
		"AWS_DEFAULT_REGION="+region,
		"ANTHROPIC_MODEL="+id+suffix,
		"ANTHROPIC_SMALL_FAST_MODEL="+small,
	)
	if gatewayToken != "" {
		env = append(env, "ANTHROPIC_AUTH_TOKEN="+gatewayToken)
	}
	return env
}

// claudeDirect launches Claude Code straight against Anthropic on the user's own
// claude.ai login, guaranteeing subrouter (and any Bedrock/Vertex/Mantle
// gateway) is not used. It strips every routing/gateway env var plus
// ANTHROPIC_API_KEY (which would otherwise override the claude.ai login and bill
// pay-per-token), so the run cannot be silently pointed at a proxy or API key,
// then passes all flags through unchanged. Direct mode leaves both config
// selectors absent, which is Claude's only login-preserving spelling of the
// normal config/Keychain identity on macOS.
func (r srRunner) claudeDirect(ctx context.Context, args []string) error {
	claudePath, ok := claude.DetectCLI()
	if !ok {
		return fmt.Errorf("Claude CLI not found. Install from https://claude.ai/download")
	}
	settingsBody, err := claudeLaunchSettingsJSON("", nil)
	if err != nil {
		return err
	}
	settingsBody, err = withClaudeCLISettings(settingsBody, args)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, claudePath)
	settingsArg, cleanupSettings, err := attachClaudeLaunchSettings(cmd, keepClaudeTranscripts(settingsBody, ""))
	if err != nil {
		return err
	}
	defer cleanupSettings()
	launchArgs, err := managedClaudeLaunchArgs(args, settingsArg)
	if err != nil {
		return err
	}
	if launchArgs, err = isolatedClaudeSettingSourcesArgs(launchArgs); err != nil {
		return err
	}
	cmd.Args = append([]string{claudePath}, launchArgs...)
	cmd.Stdin = r.in
	cmd.Stdout = r.out
	cmd.Stderr = r.errOut
	cmd.Env = envWithout(envWithoutSubrouterControl(os.Environ()), claudeRoutingEnvKeys)
	return cmd.Run()
}

// claudeRoutingEnvKeys is shared with managed login/auth-status launches so
// every Claude child applies the same routing boundary.
var claudeRoutingEnvKeys = claude.RoutingEnvKeys()

// envWithout returns environ with the named keys removed (case-insensitive).
func envWithout(environ []string, keys []string) []string {
	drop := make(map[string]bool, len(keys))
	for _, k := range keys {
		drop[strings.ToLower(k)] = true
	}
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if drop[strings.ToLower(name)] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// envWithoutSubrouterControl prevents a vendor child from inheriting either
// control-plane credentials or paths that locate credential-bearing files.
// Launch-specific short-lived capabilities are added only after this scrub.
func envWithoutSubrouterControl(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, item := range environ {
		name := item
		if before, _, ok := strings.Cut(item, "="); ok {
			name = before
		}
		upper := strings.ToUpper(strings.TrimSpace(name))
		if strings.HasPrefix(upper, "SUBROUTER_") {
			continue
		}
		out = append(out, item)
	}
	return out
}

func envWithoutPrefix(environ []string, prefix string) []string {
	prefix = strings.ToUpper(strings.TrimSpace(prefix))
	out := make([]string, 0, len(environ))
	for _, item := range environ {
		name := item
		if before, _, ok := strings.Cut(item, "="); ok {
			name = before
		}
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(name)), prefix) {
			continue
		}
		out = append(out, item)
	}
	return out
}

type claudeRow struct {
	label    string
	used     float64
	resetsIn string
}

func displayClaudeProfiles(out io.Writer, infos []claude.ProfileInfo, numbered bool) {
	if len(infos) == 0 {
		fmt.Fprintln(out, "No Claude profiles. Run 'sr add claude' to create one.")
		return
	}
	colored := colorEnabled(out)
	width := 0
	for _, info := range infos {
		for _, row := range collectClaudeRows(info) {
			width = max(width, len(row.label))
		}
	}
	fmt.Fprintln(out)
	for i, info := range infos {
		prefix := ""
		if numbered {
			prefix = fmt.Sprintf("%d) ", i+1)
		}
		active := ""
		if info.Active {
			active = " " + style(colored, ansiCyan, "(active)")
		}
		if info.Error != nil {
			fmt.Fprintf(out, "%s%s%s\n", style(colored, ansiDim, prefix), style(colored, ansiBold+ansiWhite, info.Name), active)
			fmt.Fprintf(out, "  %s\n\n", style(colored, ansiRed, "Error: "+info.Error.Error()))
			continue
		}
		tokenLine := setupTokenStatusLine(info, colored, time.Now())
		if info.Auth == nil || !info.Auth.LoggedIn {
			fmt.Fprintf(out, "%s%s%s\n", style(colored, ansiDim, prefix), style(colored, ansiBold+ansiWhite, info.Name), active)
			if tokenLine != "" {
				// A setup-token profile needs no Claude Code login state; the
				// stored credential and its expiry are the whole story.
				fmt.Fprintln(out, "  "+tokenLine)
			} else if info.Auth == nil && info.Credential != nil && info.Credential.AccessToken != "" {
				fmt.Fprintln(out, "  "+style(colored, ansiDim, "logged in. Its email and plan are not known, since Claude Code does not answer here"))
			} else {
				fmt.Fprintln(out, "  "+style(colored, ansiDim, "not logged in"))
			}
			fmt.Fprintln(out)
			continue
		}
		plan := ""
		if info.Auth.SubscriptionType != "" {
			plan = " " + style(colored, ansiDim, "["+info.Auth.SubscriptionType+"]")
		}
		fmt.Fprintf(out, "%s%s%s%s\n", style(colored, ansiDim, prefix), style(colored, ansiBold+ansiWhite, info.Name), plan, active)
		if tokenLine != "" {
			fmt.Fprintln(out, "  "+tokenLine)
		}
		rows := collectClaudeRows(info)
		if len(rows) == 0 && tokenLine != "" {
			// A setup token has no profile scope, so the usage endpoint and the
			// email lookup have nothing to add beyond the token line.
			fmt.Fprintln(out)
			continue
		}
		if len(rows) == 0 {
			detail := info.Auth.Email
			if detail == "" {
				detail = "unknown"
			}
			if info.Auth.OrgName != "" {
				detail += " (" + info.Auth.OrgName + ")"
			}
			fmt.Fprintf(out, "  %s\n\n", style(colored, ansiDim, detail))
			continue
		}
		for _, row := range rows {
			fmt.Fprintf(out, "  %s: %s %s", style(colored, ansiDim, pad(row.label, width)), renderBar(row.used, colored), style(colored, usageColor(row.used), formatPercentLeft(row.used)+" left"))
			if row.resetsIn != "" {
				fmt.Fprintf(out, " %s", style(colored, ansiDim, "resets in "+row.resetsIn))
			}
			fmt.Fprintln(out)
		}
		fmt.Fprintln(out)
	}
}

// setupTokenStatusLine describes a long-lived (setup token) credential and
// when it stops working. It returns "" for refreshable OAuth profiles.
func setupTokenStatusLine(info claude.ProfileInfo, colored bool, now time.Time) string {
	if !info.Credential.LongLived() {
		return ""
	}
	expiresAt, ok := info.Credential.ExpiresAtTime()
	if !ok {
		return style(colored, ansiDim, "setup token, expiry unknown")
	}
	remaining := expiresAt.Sub(now)
	switch {
	case remaining <= 0:
		return style(colored, ansiRed, "setup token expired "+expiresAt.UTC().Format("2006-01-02")+" (re-add with: sr add claude "+info.Name+")")
	case remaining <= claude.SetupTokenExpiryWarning:
		return style(colored, ansiYellow, "setup token expires "+formatSetupTokenExpiry(expiresAt, now)+" (re-add with: sr add claude "+info.Name+")")
	default:
		return style(colored, ansiDim, "setup token, expires "+formatSetupTokenExpiry(expiresAt, now))
	}
}

func collectClaudeRows(info claude.ProfileInfo) []claudeRow {
	if info.Usage == nil {
		return nil
	}
	var rows []claudeRow
	add := func(label string, limit *claude.RateLimit) {
		if limit == nil || limit.Utilization == nil {
			return
		}
		rows = append(rows, claudeRow{label: label, used: *limit.Utilization, resetsIn: formatResetTime(limit.ResetsAt)})
	}
	add("5h limit", info.Usage.FiveHour)
	add("7d limit", info.Usage.SevenDay)
	limits := info.Usage.ModelLimits()
	for _, family := range models.Families() {
		add(family.Title+" (weekly)", limits[family.Name])
	}
	if info.Usage.ExtraUsage != nil && info.Usage.ExtraUsage.IsEnabled && info.Usage.ExtraUsage.Utilization != nil {
		rows = append(rows, claudeRow{label: "Extra usage", used: *info.Usage.ExtraUsage.Utilization})
	}
	return rows
}

func formatResetTime(value string) string {
	if value == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return ""
	}
	seconds := int64(time.Until(t).Seconds())
	if seconds < 0 {
		seconds = 0
	}
	return formatDuration(seconds)
}

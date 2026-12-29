package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/session"
)

const defaultCodexBaseURL = "http://127.0.0.1:31415/v1"

const (
	subrouterCodexLauncherEnv      = "SUBROUTER_CODEX_LAUNCHER"
	subrouterCodexResumeCommandEnv = "SUBROUTER_CODEX_RESUME_COMMAND"
)

// ambientProxyEnvKeys covers the conventional upper- and lower-case spellings
// used by HTTP clients. envWithout compares names case-insensitively, so one
// entry per variable is sufficient.
var ambientProxyEnvKeys = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"}

func codex(args []string) error {
	bin := envOrDefault("SUBROUTER_CODEX_BIN", "codex")
	// --account comes first so launcher flags after its `--` still apply.
	accountOptions, args, err := takeCodexAccountFlag(args)
	if err != nil {
		return err
	}
	// Upstream's --no-goal-resume is taken and does nothing: what it turned off is
	// not in this fork, and a script that has it still gets its Codex.
	own := slices.Index(args, "--")
	if own < 0 {
		own = len(args)
	}
	args = append(slices.DeleteFunc(slices.Clone(args[:own]), func(arg string) bool { return arg == "--no-goal-resume" }), args[own:]...)
	args, waits, err := takeRetryFlags(args)
	if err != nil {
		return err
	}
	if own := slices.Index(args, persistCapacityFlag); own >= 0 && !slices.Contains(args[:own], "--") {
		args, waits = slices.Delete(slices.Clone(args), own, own+1), append(waits, [2]string{proxy.CapacityRetryHeader, "persist"})
	}
	if !codexInvocationUsesSubrouter(args) {
		if accountOptions.requested() {
			fmt.Fprintf(os.Stderr, "%s: --account ignored; this Codex command does not route model traffic\n", programBase())
		}
		return runCodexCommand(
			bin,
			args,
			envWithout(envWithoutSubrouterControl(os.Environ()), []string{
				subrouterCodexLauncherEnv,
				subrouterCodexResumeCommandEnv,
				"SUBROUTER_CODEX_DUMMY_API_KEY",
			}),
		)
	}
	baseURL, localTarget, err := codexTarget(os.Stderr)
	if err != nil {
		return err
	}
	settings := codexLaunchSettings(os.Stderr)
	var localRelayTransport *http.Transport
	if localTarget {
		localRelayTransport, err = nativeProxyRelayTransport(codexProxyRootURL(baseURL))
		if err != nil {
			return fmt.Errorf("secure local Codex relay transport: %w", err)
		}
	}
	localProxyToken := clientTokenFor(baseURL)
	userEmailRaw := os.Getenv("SUBROUTER_CODEX_USER_EMAIL")
	accountID := session.NormalizeAccountID(os.Getenv("SUBROUTER_CODEX_ACCOUNT_ID"))
	if accountOptions.requested() {
		if !localTarget {
			return fmt.Errorf("--account picks only from this machine's daemon, and this launch goes to %s; set SUBROUTER_CODEX_ACCOUNT_ID to pin an account instead", redactedServerURL(baseURL))
		}
		pinned, chosen, pickErr := resolveCodexLaunchAccount(context.Background(), localDaemon(), accountOptions, os.Stdin, os.Stderr)
		if pickErr != nil {
			return pickErr
		}
		if !chosen {
			return nil
		}
		accountID = session.NormalizeAccountID(pinned)
	}
	userEmail := ""
	if strings.TrimSpace(userEmailRaw) != "" {
		userEmail = session.NormalizeUserEmail(userEmailRaw)
		if userEmail == "" {
			return fmt.Errorf("SUBROUTER_CODEX_USER_EMAIL must be a valid email address; use SUBROUTER_CODEX_ACCOUNT_ID to force an account such as team-codex-1")
		}
	}
	childBaseURL := baseURL
	childProxyToken := localProxyToken
	childUserEmail := userEmail
	childAccountID := accountID
	// The relay ends with this command, and the server that `remote-control start`
	// leaves behind goes on: it gets the daemon's own address.
	if localTarget && codexSubcommand(args) != "remote-control" {
		upstreamToken := strings.TrimSpace(localProxyToken)
		if upstreamToken == "" {
			upstreamToken = "subrouter"
		}
		relay, err := startProxyRelay(
			codexProxyRootURL(baseURL), "v1", "codex", "", upstreamToken,
			accountID, userEmail, codexModelArg(args), localRelayTransport,
		)
		if err != nil {
			return fmt.Errorf("start local Codex proxy relay: %w", err)
		}
		defer relay.Close()
		childBaseURL = relay.URL() + "/v1"
		childProxyToken = relay.Credential()
		childUserEmail = ""
		childAccountID = ""
	}

	sharedHome := ""
	if settings.CodexSharedDaemon != "off" && len(waits) == 0 && codexSharedDaemonEligible(args, localTarget, userEmail, accountID) {
		if sharedHome, err = prepareCodexSharedHomeForLaunch(baseURL); err != nil {
			fmt.Fprintf(os.Stderr, "subrouter: cannot prepare the shared Codex home, starting Codex without its background server: %v\n", err)
			sharedHome = ""
		}
	}
	childArgs := codexArgsWithLocalProxyToken(
		args,
		childBaseURL,
		childUserEmail,
		childAccountID,
		childProxyToken,
	)
	if sharedHome != "" {
		// The provider lives in the shared home's config; any -c here would
		// make Codex skip its background server again.
		childArgs = sanitizeCodexRoutingArgs(args)
	}
	for _, header := range waits {
		childArgs = appendCodexConfigBeforeTerminator(childArgs, []string{"-c", fmt.Sprintf("model_providers.subrouter.http_headers.%s=%q", header[0], header[1])})
	}
	// Only Codex's notify hook knows the id of the chat. A launch on the shared home has the hook from the home's config.
	runsChat, storeDir, hooked := codexInvocationRunsChat(args), accounts.DefaultCodexStore().StoreDir(), false
	launch := launchNote{ID: newLaunchID(), Agent: "codex", Pinned: accountID != "", AccountID: accountID, Cwd: codexCdArg(args)}
	if localTarget {
		launch.Server = "local"
	}
	if sharedHome != "" {
		launch.ID = sharedLaunchID(launch.Cwd) + "-" + launch.ID
	} else if notifyArgs := codexSessionNotifyConfigArgs(args, launch.ID, storeDir); runsChat && notifyArgs != nil {
		childArgs, hooked = appendCodexConfigBeforeTerminator(childArgs, notifyArgs), true
	}
	childEnv := directPlainHTTPEnvironment(codexChildEnv(os.Environ(), childProxyToken, programBase()), childBaseURL)
	if sharedHome != "" {
		childEnv = upsertEnv(childEnv, "CODEX_HOME", sharedHome)
	}
	if !runsChat {
		return runCodexCommand(bin, childArgs, childEnv)
	}
	running := launch.begin(storeDir)
	runErr := runCodexCommand(bin, childArgs, childEnv)
	// Codex does not wait for its hook, so an `exec` of one turn can end before it.
	command := codexSubcommand(args)
	for wait := 0; wait < 10 && hooked && runErr == nil && (command == "exec" || command == "e") && readChatNote(chatNoteFile(storeDir, launch.ID)).Chat == ""; wait++ {
		time.Sleep(100 * time.Millisecond)
	}
	launcher := trustedCodexLauncher(programBase())
	srRunner{program: launcher}.sayChatEnded(os.Stderr, running, runErr, launcher+" codex resume")
	return runErr
}

const (
	retryIntervalFlag   = "--retry-interval"
	retryMaxWaitFlag    = "--retry-max-wait"
	persistCapacityFlag = "--persist-capacity"
)

// takeRetryFlags takes the words out of a launch that say how its turns wait at their account while the provider has no room for them, but
// none behind --, and returns the header that says so to the daemon, or none.
func takeRetryFlags(args []string) (rest []string, header [][2]string, err error) {
	var said []string
	for i := 0; i < len(args); i++ {
		name, value, joined := strings.Cut(args[i], "=")
		if args[i] == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if name != retryIntervalFlag && name != retryMaxWaitFlag {
			rest = append(rest, args[i])
			continue
		}
		if !joined && i+1 < len(args) {
			i++
			value = args[i]
		}
		key, least := "interval", proxy.LeastRetryPause
		if name == retryMaxWaitFlag {
			key, least = "max-wait", time.Second
		}
		long, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil || long < least || long > proxy.MostRetryWait {
			return nil, nil, fmt.Errorf("%s takes a time from %s to %s, such as 2s or 20m, and not %q", name, least, config.Span{Duration: proxy.MostRetryWait}, value)
		}
		said = append(said, key+"="+long.String())
	}
	if len(said) > 0 {
		header = append(header, [2]string{proxy.RetryHeader, strings.Join(said, ",")})
	}
	return rest, header, nil
}

// codexLaunchSettings is config.json as a launch goes by it. Upstream's sr read two of its settings in the shell of each launch, where no
// daemon saw them. What stands there is taken into the file once, and then the file has the word.
func codexLaunchSettings(out io.Writer) config.Settings {
	settings, _, _, _ := config.Load(daemonFolder())
	for name, said := range map[string]string{"SUBROUTER_CODEX_SHARED_DAEMON": settings.CodexSharedDaemon, "SUBROUTER_CODEX_CHATGPT_AUTH": settings.CodexChatGPTAuth} {
		value := strings.TrimSpace(os.Getenv(name))
		if value == "" || said != "" {
			continue
		}
		take := func(settings *config.Settings) error {
			_, err := oldPlaces{}.take(settings, &begun{}, name, movedTo[name], value)
			return err
		}
		_ = take(&settings)
		if err := changeSettings(movedTo[name], take); err != nil {
			fmt.Fprintf(out, "subrouter: %s counts for this launch and could not be written into config.json: %v\n", name, err)
			continue
		}
		fmt.Fprintf(out, "subrouter: %s=%s of this shell is %s in config.json now, and only that counts from here on\n", name, value, movedTo[name])
	}
	return settings
}

// codexInvocationRunsChat reports whether a launch runs an agent.
func codexInvocationRunsChat(args []string) bool {
	switch codexSubcommand(args) {
	case "", "exec", "e", "resume", "fork":
		return true
	default:
		return false
	}
}

// codexSessionNotifyConfigArgs points Codex's notify hook at sr, which learns
// the chat's id by it. A user's own notify program wins: Codex has one notify
// slot, so sr stays out of it.
func codexSessionNotifyConfigArgs(args []string, launchID, storeDir string) []string {
	if codexArgsConfigureNotify(args) || codexHomeConfiguresNotify() {
		return nil
	}
	executable, err := sessionHookExecutable()
	if err != nil {
		return nil
	}
	command := []string{executable, sessionNotifyCommand, "--launch", launchID, "--store-dir", storeDir}
	for i, word := range command {
		command[i] = tomlBasicString(word)
	}
	return []string{"-c", "notify=[" + strings.Join(command, ",") + "]"}
}

// tomlBasicString quotes a value as a TOML basic string. strconv.Quote is
// close but emits Go-only escapes (\x, \a, \v) that TOML rejects.
func tomlBasicString(value string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, char := range value {
		switch {
		case char == '"':
			out.WriteString(`\"`)
		case char == '\\':
			out.WriteString(`\\`)
		case char < 0x20 || char == 0x7f:
			fmt.Fprintf(&out, `\u%04X`, char)
		default:
			out.WriteRune(char)
		}
	}
	out.WriteByte('"')
	return out.String()
}

func codexArgsConfigureNotify(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		value := ""
		switch {
		case (arg == "-c" || arg == "--config") && i+1 < len(args):
			value = args[i+1]
			i++
		case strings.HasPrefix(arg, "--config="):
			value = strings.TrimPrefix(arg, "--config=")
		case strings.HasPrefix(arg, "-c") && len(arg) > 2:
			value = arg[2:]
		}
		if key, _, ok := strings.Cut(value, "="); ok && strings.TrimSpace(key) == "notify" {
			return true
		}
	}
	return false
}

func codexHomeConfiguresNotify() bool {
	home := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		home = filepath.Join(userHome, ".codex")
	}
	body, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		return false
	}
	var config map[string]any
	_ = toml.Unmarshal(body, &config)
	return config["notify"] != nil
}

// codexTarget is where a Codex launch goes, and whether that is this machine's own daemon, which is started first when it does not
// run: SUBROUTER_CODEX_BASE_URL when that is set, the hosted cmux while credentials are stored there, and else the daemon, which
// takes each chat to the box that serves it. SUBROUTER_CODEX_SERVER can name this machine. SUBROUTER_SERVER is for account
// commands and changes no Codex launch (PATCHES §29.5).
func codexTarget(warn io.Writer) (baseURL string, own bool, err error) {
	if shared, ok := sharedServer(strings.TrimSpace(os.Getenv("SUBROUTER_CODEX_SERVER"))); ok && strings.TrimSpace(os.Getenv("SUBROUTER_CODEX_BASE_URL")) == "" {
		baseURL, err = codexBaseURLForServer(shared)
		return baseURL, false, err
	}
	stored, err := cloudModeConfig()
	if err != nil {
		return "", false, fmt.Errorf("load cmux.com login: %w", err)
	}
	source, local := stored.EffectiveCredentialSource(), localBaseURL()
	if source == broker.CredentialSourceTeam && !stored.Ready() {
		return "", false, fmt.Errorf("team credential storage requires login and a selected team; run '%s login'", programBase())
	}
	if given := strings.TrimSpace(os.Getenv("SUBROUTER_CODEX_BASE_URL")); given != "" {
		if source == broker.CredentialSourceTeam {
			return "", false, fmt.Errorf("team credentials may only be sent through the local daemon at %s; unset SUBROUTER_CODEX_BASE_URL", local)
		}
		if baseURL, err = secureTenantProxyURL(context.Background(), given, "protected-codex-credential"); err != nil || !sameEndpoint(baseURL, local) {
			return baseURL, false, err
		}
		local = baseURL
	} else if named := strings.TrimSpace(os.Getenv("SUBROUTER_CODEX_SERVER")); isLocalServerName(named) {
		if named == "" && source == broker.CredentialSourceHosted {
			baseURL, err = codexBaseURLForServer(hostedServer(stored))
			return baseURL, false, err
		}
		own = true
	} else {
		return "", false, launchGoesToNoBox(named)
	}
	if !ensureLocalHealthy(context.Background(), fallbackHTTPClient(), local, defaultDaemonStarter(), warn) {
		return "", false, fmt.Errorf("local proxy is unavailable; run '%s doctor'", programBase())
	}
	return local, own, nil
}

func directPlainHTTPEnvironment(environ []string, baseURL string) []string {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || !strings.EqualFold(parsed.Scheme, "http") {
		return environ
	}
	return envWithout(environ, ambientProxyEnvKeys)
}

func runCodexCommand(bin string, args, env []string) error {
	cmd := exec.CommandContext(context.Background(), bin, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = env
	return cmd.Run()
}

func codexChildEnv(environ []string, localProxyToken, launcher string) []string {
	environ = envWithoutSubrouterControl(environ)
	launcher = trustedCodexLauncher(launcher)
	environ = upsertEnv(environ, subrouterCodexLauncherEnv, launcher+" codex")
	environ = upsertEnv(environ, subrouterCodexResumeCommandEnv, launcher+" codex resume")
	if localProxyToken != "" {
		environ = upsertEnv(
			environ,
			"SUBROUTER_CODEX_DUMMY_API_KEY",
			localProxyToken,
		)
	}
	return environ
}

func trustedCodexLauncher(launcher string) string {
	switch strings.TrimSpace(launcher) {
	case "sr":
		return "sr"
	case "subrouter":
		return "subrouter"
	case "cx":
		return "cx"
	default:
		return "sr"
	}
}

func codexBaseURLForServer(server srServerConfig) (string, error) {
	root, err := serverProxyRootURL(server)
	if err != nil {
		return "", err
	}
	return root + "/v1", nil
}

// serverProxyRootURL is the data-plane root for a server entry: the bare URL,
// or the tenant-scoped /t/<key> root when the entry carries a tenant key.
func serverProxyRootURL(server srServerConfig) (string, error) {
	root := canonicalServerProxyRootURL(server)
	return secureTenantServerURL(context.Background(), root, server)
}

func canonicalServerProxyRootURL(server srServerConfig) string {
	root := codexProxyRootURL(server.URL)
	if key := strings.TrimSpace(server.TenantKey); key != "" {
		root += "/t/" + key
	}
	return root
}

func codexArgsWithLocalProxyToken(
	args []string,
	baseURL string,
	userEmail string,
	accountID string,
	localProxyToken string,
) []string {
	if !codexInvocationUsesSubrouter(args) {
		return append([]string(nil), args...)
	}
	args = sanitizeCodexRoutingArgs(args)
	model := codexModelArg(args)
	configArgs := codexConfigArgs(
		baseURL,
		userEmail,
		accountID,
		model,
		localProxyToken != "",
	)
	return appendCodexConfigBeforeTerminator(args, configArgs)
}

// appendCodexConfigBeforeTerminator keeps the launcher's authoritative block
// after every real CLI override so Codex's last-value-wins merge cannot be
// superseded by an equivalent parent-table spelling. Arguments after -- are
// positional data and remain last and untouched.
func appendCodexConfigBeforeTerminator(args, configArgs []string) []string {
	insertAt := len(args)
	for i, arg := range args {
		if arg == "--" {
			insertAt = i
			break
		}
	}
	out := make([]string, 0, len(args)+len(configArgs))
	out = append(out, args[:insertAt]...)
	out = append(out, configArgs...)
	out = append(out, args[insertAt:]...)
	return out
}

// sanitizeCodexRoutingArgs removes routing settings owned by the sr codex
// launcher before appending its authoritative provider block. This prevents a
// shell shim, saved resume command, or copied older invocation from placing a
// stale Subrouter URL after the current one and silently winning by argument
// order. Direct Codex remains available by invoking codex without sr.
func sanitizeCodexRoutingArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return append(append(out, arg), args[i+1:]...)
		}
		switch {
		case arg == "--oss":
			continue
		case arg == "--local-provider":
			if i+1 < len(args) {
				i++
			}
			continue
		case strings.HasPrefix(arg, "--local-provider="):
			continue
		case arg == "-c" || arg == "--config":
			if i+1 < len(args) && isSubrouterOwnedCodexConfig(args[i+1]) {
				i++
				continue
			}
		case strings.HasPrefix(arg, "-c") && len(arg) > len("-c"):
			assignment := strings.TrimPrefix(strings.TrimPrefix(arg, "-c"), "=")
			if isSubrouterOwnedCodexConfig(assignment) {
				continue
			}
		case strings.HasPrefix(arg, "--config="):
			if isSubrouterOwnedCodexConfig(strings.TrimPrefix(arg, "--config=")) {
				continue
			}
		}
		out = append(out, arg)
	}
	return out
}

func isSubrouterOwnedCodexConfig(assignment string) bool {
	key, value, ok := strings.Cut(strings.TrimSpace(assignment), "=")
	if !ok {
		return false
	}
	// Codex override paths are split on literal dots; quoted segments are not
	// unquoted as TOML keys. For example, model_providers."subrouter" creates
	// a different path and cannot replace model_providers.subrouter.
	key = strings.TrimSpace(key)
	if key == "model_providers" && inlineTableOwnsSubrouter(value) {
		return true
	}
	switch key {
	case "model_provider",
		"openai_base_url",
		"chatgpt_base_url",
		"experimental_realtime_ws_base_url",
		"experimental_realtime_webrtc_call_base_url",
		"model_providers.subrouter":
		return true
	default:
		return strings.HasPrefix(key, "model_providers.subrouter.")
	}
}

// inlineTableOwnsSubrouter reports a -c value that is a table with subrouter in
// it. What is no TOML is a word to Codex, and no table.
func inlineTableOwnsSubrouter(value string) bool {
	var setting struct{ Table map[string]any }
	_, err := toml.Decode("table = "+value, &setting)
	return err == nil && setting.Table["subrouter"] != nil
}

func codexConfigArgs(
	baseURL string,
	userEmail string,
	accountID string,
	model string,
	forceAuthenticatedProvider bool,
) []string {
	authConfig := "model_providers.subrouter." + codexSubrouterProviderAuth(baseURL, accountID, forceAuthenticatedProvider)
	return []string{
		"-c", `model_provider="subrouter"`,
		"-c", `model_providers.subrouter.name="Subrouter"`,
		"-c", "model_providers.subrouter.base_url=" + strconv.Quote(baseURL),
		"-c", authConfig,
		"-c", `model_providers.subrouter.wire_api="responses"`,
		"-c", `model_providers.subrouter.supports_websockets=true`,
		"-c", `model_providers.subrouter.http_headers=` + codexSubrouterHeaders(userEmail, accountID, model),
		// Codex voice dials its sideband WebSocket from the realtime ws base, not
		// the provider base_url, so without these it bypasses sr entirely.
		"-c", "experimental_realtime_ws_base_url=" + strconv.Quote(codexRealtimeWSBaseURL(baseURL)),
		"-c", "experimental_realtime_webrtc_call_base_url=" + strconv.Quote(codexRealtimeCallBaseURL(baseURL)),
		// A final whole-table override removes unknown leaves inherited through a
		// parent model_providers table; leaf overrides alone do not replace them.
		"-c", `model_providers.subrouter=` + codexSubrouterProviderTable(baseURL, userEmail, accountID, model, forceAuthenticatedProvider),
	}
}

// codexRealtimeWSBaseURL is the base Codex appends /<call-id> to for the voice
// sideband. Codex rewrites only a bare "/v1" path to "/v1/live" and keeps any
// other path as is, so a tenant root (/t/<key>/v1) needs the explicit /live.
func codexRealtimeWSBaseURL(baseURL string) string {
	return codexProxyRootURL(baseURL) + "/v1/live"
}

// codexRealtimeCallBaseURL is the base Codex POSTs <base>/live to for voice
// setup. It must be set alongside the ws base, which otherwise doubles as the
// setup base and would yield /v1/live/live.
func codexRealtimeCallBaseURL(baseURL string) string {
	return codexProxyRootURL(baseURL) + "/v1"
}

// codexSubrouterProviderAuth is how the Codex child authenticates to the
// Subrouter provider: with a word that means nothing. ~/.codex is the human's
// own login (PATCHES §22), so no launch sends its access token to a router, and
// no answer of a router makes the child refresh it.
//
// codex_chatgpt_auth allows it for a launch that names its account: Codex fetches
// the provider's list of models only with such a login, and the router serves the
// list of that account, so what only its plan has is offered (upstream #616). The
// login goes to this machine or the tailnet alone, and only one renewed within the
// week, since Codex would renew an older one after the launch.
func codexSubrouterProviderAuth(baseURL, accountID string, forceAuthenticatedProvider bool) string {
	if forceAuthenticatedProvider {
		return `env_key="SUBROUTER_CODEX_DUMMY_API_KEY"`
	}
	if accountID != "" && codexLoginMayGoTo(baseURL) {
		settings, _, _, _ := config.Load(daemonFolder())
		login, found, err := accounts.ReadActiveCodexAuth()
		renewed, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(login.LastRefresh))
		if settings.CodexChatGPTAuth == "on" && found && err == nil && login.Tokens != nil && login.RefreshFailure == nil &&
			login.Tokens.AccessToken != "" && login.Tokens.RefreshToken != "" && time.Since(renewed) < 7*24*time.Hour {
			return `requires_openai_auth=true`
		}
	}
	return `experimental_bearer_token="subrouter"`
}

// codexLoginMayGoTo is this machine and an address of Tailscale. A name of one word is neither: a search domain of the local network could
// make it any machine.
func codexLoginMayGoTo(baseURL string) bool {
	parsed, err := url.Parse(baseURL)
	return err == nil && (loopbackEndpoint(baseURL) || config.TailscaleAddress(parsed.Hostname()) || strings.HasSuffix(strings.ToLower(parsed.Hostname()), ".ts.net"))
}

func codexSubrouterProviderTable(baseURL, userEmail, accountID, model string, forceAuthenticatedProvider bool) string {
	auth := codexSubrouterProviderAuth(baseURL, accountID, forceAuthenticatedProvider)
	return `{name="Subrouter",base_url=` + strconv.Quote(baseURL) + `,` + auth + `,wire_api="responses",supports_websockets=true,http_headers=` + codexSubrouterHeaders(userEmail, accountID, model) + `}`
}

func codexSubrouterHeaders(userEmail, accountID, model string) string {
	headers := []string{
		`"X-Subrouter-Agent"="codex"`,
	}
	if client := srClientName(); client != "" {
		headers = append(headers, `"`+clientNameHeader+`"=`+strconv.Quote(client))
	}
	if version := srClientVersion(); version != "" {
		headers = append(headers, `"`+clientVersionHeader+`"=`+strconv.Quote(version))
	}
	if userEmail != "" {
		headers = append(headers, `"X-Subrouter-User-Email"=`+strconv.Quote(userEmail))
	}
	if accountID != "" {
		headers = append(headers, `"X-Subrouter-Account-ID"=`+strconv.Quote(accountID))
	}
	if model != "" {
		headers = append(headers, `"X-Subrouter-Model"=`+strconv.Quote(model))
	}
	return "{" + strings.Join(headers, ",") + "}"
}

func codexModelArg(args []string) string {
	model := ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == "-m" || arg == "--model":
			if i+1 < len(args) {
				model = session.NormalizeModel(args[i+1])
				i++
			}
		case strings.HasPrefix(arg, "--model="):
			model = session.NormalizeModel(strings.TrimPrefix(arg, "--model="))
		case strings.HasPrefix(arg, "-m"):
			model = session.NormalizeModel(strings.TrimPrefix(arg[len("-m"):], "="))
		}
	}
	return model
}

func isSubrouterRoutedCodexCommand(command string) bool {
	switch command {
	case "exec", "e", "review", "resume", "fork", "app-server":
		return true
	default:
		return false
	}
}

func codexInvocationUsesSubrouter(args []string) bool {
	if codexUtilityFlagBeforeTerminator(args) {
		return false
	}
	command, commandIndex := codexSubcommandAt(args)
	if command == "" {
		return true
	}
	if command != "remote-control" {
		return isSubrouterRoutedCodexCommand(command)
	}
	// Only the app-server-creating operation sends model traffic. The other
	// remote-control operations manage that local process and must remain usable
	// even when the selected Subrouter server is unavailable.
	for i := commandIndex + 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "-c" || arg == "--config" || arg == "--enable" || arg == "--disable" {
			i++
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			return arg == "start"
		}
	}
	return false
}

func codexUtilityFlagBeforeTerminator(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		switch arg {
		case "--help", "-h", "--version", "-V":
			return true
		}
	}
	return false
}

// codexSubcommand finds a documented Codex subcommand after global options.
// The first non-option positional argument is otherwise the interactive
// prompt, so scanning must stop there instead of searching arbitrary prompt
// words for a command name.
func codexSubcommand(args []string) string {
	command, _ := codexSubcommandAt(args)
	return command
}

func codexSubcommandAt(args []string) (string, int) {
	if i := codexFirstPositionalAt(args); i >= 0 && isKnownCodexCommand(args[i]) {
		return args[i], i
	}
	return "", -1
}

// codexFirstPositionalAt is the index of the first argument the launcher
// reads as a subcommand or the prompt, after the global options it skips, or
// -1 at `--` or the end.
func codexFirstPositionalAt(args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return -1
		}
		if strings.HasPrefix(arg, "-") {
			if isCodexImageOption(arg) {
				if arg == "-i" || arg == "--image" {
					i++
					for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
						i++
					}
				}
				continue
			}
			if codexGlobalOptionTakesValue(arg) && !strings.Contains(arg, "=") {
				i++
			}
			continue
		}
		return i
	}
	return -1
}

func isCodexImageOption(arg string) bool {
	return arg == "-i" || arg == "--image" ||
		strings.HasPrefix(arg, "-i=") || strings.HasPrefix(arg, "--image=") ||
		(strings.HasPrefix(arg, "-i") && len(arg) > len("-i"))
}

func codexGlobalOptionTakesValue(arg string) bool {
	switch arg {
	case "-c", "--config",
		"--enable", "--disable",
		"--remote", "--remote-auth-token-env",
		"-m", "--model",
		"--local-provider",
		"-p", "--profile",
		"-s", "--sandbox",
		"-C", "--cd",
		"--add-dir",
		"-a", "--ask-for-approval":
		return true
	default:
		return false
	}
}

func isKnownCodexCommand(command string) bool {
	switch command {
	case "agents", "exec", "e", "review", "login", "logout", "mcp", "plugin",
		"mcp-server", "app-server", "remote-control", "app", "completion", "update",
		"doctor", "sandbox", "debug", "apply", "a", "resume", "queue", "archive",
		"delete", "migrate-rollouts", "unarchive", "fork", "cloud", "exec-server",
		"features", "help":
		return true
	default:
		return false
	}
}

func envOrDefault(key string, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func upsertEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, item := range env {
		if strings.HasPrefix(item, prefix) {
			out := append([]string(nil), env...)
			out[i] = prefix + value
			return out
		}
	}
	return append(env, prefix+value)
}

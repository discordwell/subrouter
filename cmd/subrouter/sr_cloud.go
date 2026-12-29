package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/stackauth"
)

// srCloudLoginPollInterval is how long sr login waits between cmux.com
// approval polls.
const srCloudLoginPollInterval = 2 * time.Second

func (r srRunner) cloudLogin(ctx context.Context, args []string) error {
	flags := optionsOf("login")
	baseURL := flags.String("base-url", "", "")
	hostedURL := flags.String("hosted-url", "", "")
	teamSelector := flags.String("team", "", "")
	noBrowser := flags.Bool("no-browser", false, "")
	// Flags parse anywhere (upstream's parseFlagsNoPositionals, #380), but the
	// positionals are inspected here rather than refused there, so the
	// provider hint below is still reached.
	positional, err := parseFlagsAnywhere(flags, args)
	if err != nil {
		return err
	}
	// `sr login` takes no account, and it used to ignore one silently -- so
	// `sr login claude main` started the cmux.com sign-in, which rewrites
	// cloud.json, when the operator wanted a Claude re-auth. Refuse before
	// anything is read or opened.
	if len(positional) > 0 {
		program := r.programOrSubrouter()
		if provider := providerOf(positional[0]); provider != "" {
			verb := "login"
			if provider == "codex" { // sr codex login is Codex's own
				verb = "add"
			}
			return fmt.Errorf("`%s login` signs this machine in to cmux.com and takes no account; to sign in an account use `%s`",
				program, strings.Join(append([]string{program, provider, verb}, positional[1:]...), " "))
		}
		return fmt.Errorf("unexpected arguments: %s", strings.Join(positional, " "))
	}

	path, err := broker.DefaultConfigPath()
	if err != nil {
		return err
	}
	config, recovered, err := loadCloudConfigForLogin(path)
	if err != nil {
		return err
	}
	if recovered {
		fmt.Fprintf(
			r.errOut,
			"warning: replacing an unreadable cmux.com config after login succeeds\n",
		)
	}
	if strings.TrimSpace(*baseURL) != "" {
		config.BaseURL = *baseURL
	}
	httpClient := r.client
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	publicConfig, err := stackauth.FetchPublicConfig(ctx, httpClient, config.BaseURL)
	if err != nil {
		return fmt.Errorf("load hosted login configuration: %w", err)
	}
	if strings.TrimSpace(publicConfig.Subrouter.ExchangeURL) == "" {
		return hostedExchangeLoginError(errors.New("cmux.com does not advertise hosted Subrouter"))
	}
	if override := strings.TrimRight(strings.TrimSpace(*hostedURL), "/"); override != "" {
		publicConfig.Subrouter.URL = override
		if err := publicConfig.Validate(); err != nil {
			return fmt.Errorf("invalid hosted Subrouter override: %w", err)
		}
	}
	stackClient := stackauth.Client{
		APIURL: publicConfig.Auth.APIURL, ProjectID: publicConfig.Auth.ProjectID,
		PublishableClientKey: publicConfig.Auth.PublishableClientKey,
		HTTPClient:           httpClient,
	}
	start, err := stackClient.StartCLI(ctx, 15*time.Minute)
	if err != nil {
		return fmt.Errorf("start cmux.com login: %w", err)
	}

	verificationURL, err := cliVerificationURL(publicConfig.Auth.ConfirmURL, start.LoginCode)
	if err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Approve Subrouter at:\n  %s\n", verificationURL)
	if !*noBrowser {
		openBrowser(verificationURL)
	}
	expires := time.Until(start.ExpiresAt)
	if expires <= 0 {
		return fmt.Errorf("login expired before approval")
	}
	deadline := time.NewTimer(expires)
	defer deadline.Stop()

	pollInterval := r.cloudLoginPollInterval
	if pollInterval <= 0 {
		pollInterval = srCloudLoginPollInterval
	}
	var refreshToken string
	for {
		poll, pollErr := stackClient.PollCLI(ctx, start.PollingCode)
		if pollErr != nil && !stackauth.Retryable(pollErr) {
			return fmt.Errorf("poll cmux.com login: %w", pollErr)
		}
		if pollErr == nil {
			switch poll.Status {
			case "waiting":
			case "success":
				if poll.RefreshToken == "" {
					return fmt.Errorf("cmux.com approved login without a refresh token")
				}
				refreshToken = poll.RefreshToken
			case "expired", "used":
				return fmt.Errorf("login %s", poll.Status)
			default:
				return fmt.Errorf("login returned unexpected status %q", poll.Status)
			}
		}
		if refreshToken != "" {
			break
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-deadline.C:
			timer.Stop()
			return fmt.Errorf("login expired before approval")
		case <-timer.C:
		}
	}

	tokens, err := stackClient.Refresh(ctx, refreshToken)
	if err != nil {
		return fmt.Errorf("open Stack session: %w", err)
	}
	claims, err := stackauth.ParseClaimsUnverified(tokens.AccessToken)
	if err != nil {
		return err
	}
	stackTeams, err := stackClient.ListTeams(ctx, tokens.AccessToken)
	if err != nil {
		return fmt.Errorf("list Stack teams: %w", err)
	}
	selector := strings.TrimSpace(*teamSelector)
	if selector == "" {
		selector = claims.SelectedTeamID
	}
	team, err := matchNativeStackTeam(stackTeams, selector)
	if err != nil {
		return err
	}
	if claims.SelectedTeamID != team.ID {
		if err := stackClient.SelectTeam(ctx, tokens.AccessToken, team.ID); err != nil {
			return fmt.Errorf("select Stack team: %w", err)
		}
		tokens, err = stackClient.Refresh(ctx, tokens.RefreshToken)
		if err != nil {
			return fmt.Errorf("refresh selected Stack team: %w", err)
		}
		claims, err = stackauth.ParseClaimsUnverified(tokens.AccessToken)
		if err != nil {
			return err
		}
		if claims.SelectedTeamID != team.ID {
			return fmt.Errorf("Stack Auth did not select team %s", team.ID)
		}
	}
	exchange, err := stackauth.ExchangeTenant(
		ctx,
		httpClient,
		publicConfig.Subrouter.ExchangeURL,
		tokens.AccessToken,
		tokens.RefreshToken,
		team.ID,
		team.DisplayName,
	)
	if err != nil {
		return hostedExchangeLoginError(err)
	}
	config.AccessToken = tokens.AccessToken
	config.RefreshToken = tokens.RefreshToken
	config.TeamID = team.ID
	config.TeamName = team.DisplayName
	config.CredentialSource = broker.CredentialSourceHosted
	config.HostedURL = publicConfig.Subrouter.URL
	config.HostedExchangeURL = publicConfig.Subrouter.ExchangeURL
	config.TenantKey = exchange.TenantKey
	config.TenantCapabilities = append([]string(nil), exchange.Capabilities...)
	config.StackAPIURL = publicConfig.Auth.APIURL
	config.StackProjectID = publicConfig.Auth.ProjectID
	config.StackPublishable = publicConfig.Auth.PublishableClientKey
	if err := broker.SaveConfig(path, config); err != nil {
		return err
	}
	if err := r.configureHostedCMUX(config); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Logged in to cmux.com team %s (%s).\n", team.DisplayName, team.ID)
	fmt.Fprintln(r.out, "Remote: cmux (hosted)")
	return nil
}

func hostedExchangeLoginError(err error) error {
	return fmt.Errorf(
		"hosted cmux.com tenant exchange failed: %w",
		err,
	)
}

func cliVerificationURL(baseURL, loginCode string) (string, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid CLI confirmation URL: %w", err)
	}
	query := parsed.Query()
	query.Set("login_code", loginCode)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

func matchNativeStackTeam(teams []stackauth.Team, selector string) (stackauth.Team, error) {
	if len(teams) == 0 {
		return stackauth.Team{}, fmt.Errorf("your Stack account has no teams")
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		if len(teams) == 1 {
			return teams[0], nil
		}
		available := make([]string, 0, len(teams))
		for _, team := range teams {
			available = append(
				available,
				fmt.Sprintf("%s (%s)", team.DisplayName, team.ID),
			)
		}
		sort.Strings(available)
		return stackauth.Team{}, fmt.Errorf(
			"multiple Stack teams are available: %s; rerun 'sr login --team <id-or-name>'",
			strings.Join(available, ", "),
		)
	}
	for _, team := range teams {
		if team.ID == selector || strings.EqualFold(team.DisplayName, selector) {
			return team, nil
		}
	}
	lower := strings.ToLower(selector)
	var matches []stackauth.Team
	for _, team := range teams {
		if strings.Contains(strings.ToLower(team.ID), lower) ||
			strings.Contains(strings.ToLower(team.DisplayName), lower) {
			matches = append(matches, team)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) == 0 {
		return stackauth.Team{}, fmt.Errorf("team %q not found", selector)
	}
	return stackauth.Team{}, fmt.Errorf("team %q is ambiguous", selector)
}

func (r srRunner) configureHostedCMUX(config broker.Config) error {
	path, err := writeCodexConfigForServer(hostedServer(config))
	if err == nil {
		fmt.Fprintf(r.out, "Codex config: %s\n", path)
	}
	return err
}

func cloudModeConfig() (broker.Config, error) {
	path, err := broker.DefaultConfigPath()
	if err != nil {
		return broker.Config{}, err
	}
	config, err := broker.LoadConfig(path)
	// Where nobody chose, credentials stay on this machine, as `sr setup` has it. The old default asks a box first.
	if err == nil && config.CredentialSource == "" && !config.Ready() && !knowsABox() {
		config.CredentialSource = broker.CredentialSourceLocal
	}
	return config, mendCloudConfig(path, err)
}

// mendCloudConfig says of an error in cloud.json what gets past it.
func mendCloudConfig(path string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("the cmux.com config %s: %w. `sr storage local` puts that file right and keeps the logins on this machine, and `sr login` signs in at cmux.com anew", path, err)
}

// saveCredentialSource writes cloud.json, but begins none that would only say what a machine without one does anyway: a build
// from before config.json does not start on a cloud.json that says `local` and has no token.
func saveCredentialSource(path string, config broker.Config) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) && config.CredentialSource == broker.CredentialSourceLocal {
		if without, err := cloudModeConfig(); err == nil && without.CredentialSource == broker.CredentialSourceLocal {
			return nil
		}
	}
	return broker.SaveConfig(path, config)
}

// loadCloudConfigForLogin loads the cloud config for the commands that are
// allowed to replace an unusable one. Recovery must never rotate the local
// proxy secret behind the daemon's clients: a config that parses still holds
// the token the daemon is enforcing, even when Validate rejects it (every
// tightening of Validate turns yesterday's valid config into "corrupt"), so
// that token is carried into the recovered config. Only a config that does not
// parse at all has nothing to keep — its original bytes are backed up first,
// because they may hold the only copy of the secret every client config on the
// machine still references.
func loadCloudConfigForLogin(path string) (broker.Config, bool, error) {
	config, err := broker.LoadConfig(path)
	if err == nil {
		return config, false, nil
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		return broker.Config{}, false, err
	}
	if !info.Mode().IsRegular() {
		return broker.Config{}, false, err
	}
	recovered := broker.Config{
		Version: 1,
		BaseURL: broker.DefaultBaseURL,
	}
	raw, rawErr := broker.LoadConfigRaw(path)
	if rawErr == nil {
		recovered.LocalProxyToken = raw.LocalProxyToken
		// The recorded credential source survives recovery only when it is one
		// of the known values and the recovered config remains valid with it.
		// An unknown value must not be carried (it is exactly what Validate
		// rejected), and "hosted" alone fails validation without its tenant
		// key, so it is dropped rather than wedging every later SaveConfig.
		switch raw.CredentialSource {
		case broker.CredentialSourceTeam, broker.CredentialSourceLocal,
			broker.CredentialSourceLegacy, broker.CredentialSourceHosted:
			candidate := recovered
			candidate.CredentialSource = raw.CredentialSource
			if candidate.Validate() == nil {
				recovered = candidate
			}
		}
		// The proxy secret is carried, but the login/team fields are not: a
		// command that saves this recovery overwrites the only copy of them.
		// Preserve the original bytes so a session is recoverable by hand.
		if backupPath, ok := backUpRecoveredConfig(path); ok {
			fmt.Fprintf(
				os.Stderr,
				"warning: the cmux.com config %s no longer passes validation; the local proxy\n"+
					"secret was carried forward and the original file was copied to %s.\n",
				path,
				backupPath,
			)
		}
		return recovered, true, nil
	}
	backupPath, backedUp := backUpRecoveredConfig(path)
	saved := "Its original bytes could NOT be backed up — if this file held the local\nproxy secret, note it now before any command rewrites the file."
	if backedUp {
		saved = fmt.Sprintf("Its original bytes were saved to %s.", backupPath)
	}
	fmt.Fprintf(
		os.Stderr,
		"WARNING: the cmux.com config %s does not parse.\n%s\n"+
			"Commands that rewrite this file begin it anew.\n",
		path,
		saved,
	)
	return recovered, true, nil
}

// backUpRecoveredConfig copies the current bytes of path to path+".corrupt"
// before a recovery flow overwrites them, returning the backup path and
// whether the copy actually landed. Failures are reported on stderr but never
// block recovery: the backup is evidence preservation, not a gate.
func backUpRecoveredConfig(path string) (string, bool) {
	backupPath := path + ".corrupt"
	body, readErr := os.ReadFile(path)
	if readErr != nil {
		fmt.Fprintf(
			os.Stderr,
			"WARNING: could not read %s to back it up before recovery: %v\n",
			path,
			readErr,
		)
		return backupPath, false
	}
	if writeErr := os.WriteFile(backupPath, body, 0o600); writeErr != nil {
		fmt.Fprintf(
			os.Stderr,
			"WARNING: could not back up %s to %s: %v\n",
			path,
			backupPath,
			writeErr,
		)
		return backupPath, false
	}
	return backupPath, true
}

// resolveSetupCredentialSource picks the storage a setup run will use. An
// explicit --storage always wins; an already-configured machine keeps whatever
// it recorded; and a machine that has never been set up keeps its credentials on
// itself. Defaulting a first run to a remote vault would upload OAuth refresh
// tokens before the user has approved anything, and no later command can call
// those back, so handing them over has to be asked for by name with
// --storage hosted or 'sr login'.
func resolveSetupCredentialSource(config broker.Config, storage string) (broker.CredentialSource, error) {
	if strings.TrimSpace(storage) != "" {
		source, err := parseCredentialSource(storage, false)
		if err != nil {
			return source, err
		}
		return source, nil
	}
	if config.CredentialSource == "" && !config.Ready() {
		return broker.CredentialSourceLocal, nil
	}
	return config.EffectiveCredentialSource(), nil
}

func (r srRunner) cloudSetup(ctx context.Context, args []string) error {
	flags := optionsOf("setup")
	noLogin := flags.Bool("no-login", false, "")
	noInstall := flags.Bool("no-install", false, "")
	storage := flags.String("storage", "", "")
	// Forwarded to runSetup, which owns the review screen. Declared here too
	// because this flag set parses first and rejects anything it does not know.
	planOnly := flags.Bool("plan", false, "")
	assumeYes := flags.Bool("yes", false, "")
	noBackground := flags.Bool("no-background", false, "")
	noConfig := flags.Bool("no-config", false, "")
	if err := parseFlagsNoPositionals(flags, args); err != nil {
		return err
	}
	forwarded := []string{}
	for flagName, enabled := range map[string]*bool{
		"--plan": planOnly, "--yes": assumeYes,
		"--no-background": noBackground, "--no-config": noConfig,
	} {
		if *enabled {
			forwarded = append(forwarded, flagName)
		}
	}
	sort.Strings(forwarded)

	// Reading the config before the --plan return is safe because
	// loadCloudConfigForLogin never touches cloud.json itself — on a broken
	// config it writes only the cloud.json.corrupt evidence copy, which
	// preserves bytes rather than changing state. Resolving the credential
	// source here rather than after it is what lets --plan preview --storage,
	// which it used to parse and then discard.
	path, err := broker.DefaultConfigPath()
	if err != nil {
		return err
	}
	config, recovered, err := loadCloudConfigForLogin(path)
	if err != nil {
		return err
	}
	if recovered && !*planOnly {
		fmt.Fprintln(
			r.errOut,
			"warning: replacing an unreadable cmux.com config during setup",
		)
	}
	source, err := resolveSetupCredentialSource(config, *storage)
	if err != nil {
		return err
	}

	// `--plan` promises to change nothing, so it renders the resolved plan and
	// stops short of the login and config writes below.
	if *planOnly {
		return runSetup(ctx, r.store, forwarded, source, r.out)
	}

	if source == broker.CredentialSourceHosted && !*noLogin && !config.HostedReady() {
		fmt.Fprintln(r.out, "First, sign in to cmux.com.")
		if err := r.cloudLogin(ctx, nil); err != nil {
			return err
		}
		config, err = cloudModeConfig()
		if err != nil {
			return err
		}
	}
	if source == broker.CredentialSourceHosted && !config.HostedReady() {
		return fmt.Errorf("hosted cmux requires login and a selected team; run 'sr login'")
	}
	config.CredentialSource = source
	if err := saveCredentialSource(path, config); err != nil {
		return err
	}
	if err := beginWithToken(); err != nil {
		return err
	}
	setupArgs := append([]string{}, forwarded...)
	if *noInstall {
		setupArgs = append(setupArgs, "--no-install")
	}
	return runSetup(ctx, r.store, setupArgs, source, r.out)
}

// cloudLogout is `sr logout`: it revokes this machine's cmux.com session.
func (r srRunner) cloudLogout(ctx context.Context) error {
	path, err := broker.DefaultConfigPath()
	if err != nil {
		return err
	}
	config, recovered, err := loadCloudConfigForLogin(path)
	if err != nil {
		return err
	}
	if recovered {
		fmt.Fprintln(
			r.errOut,
			"warning: the unreadable cmux.com session could not be revoked and will be replaced locally",
		)
	}
	if source := config.EffectiveCredentialSource(); !recovered && !config.LoggedIn() && config.TenantKey == "" &&
		source != broker.CredentialSourceHosted && source != broker.CredentialSourceTeam {
		fmt.Fprintln(r.out, "Nobody is signed in to cmux.com on this machine. Nothing was changed.")
		return nil
	}
	if config.LoggedIn() {
		if config.StackProjectID != "" && config.StackPublishable != "" {
			client := nativeStackClient(config, r.client)
			tokens, refreshErr := client.Refresh(ctx, config.RefreshToken)
			if refreshErr == nil {
				config.AccessToken = tokens.AccessToken
				config.RefreshToken = tokens.RefreshToken
				// Stack rotates refresh tokens. Persist the new token before
				// attempting another request so a transient sign-out failure
				// remains retryable.
				if err := broker.SaveConfig(path, config); err != nil {
					return fmt.Errorf(
						"persist refreshed Stack session before logout: %w",
						err,
					)
				}
				if err := client.SignOut(
					ctx, config.AccessToken, config.RefreshToken,
				); err != nil {
					if !stackSessionGone(err) {
						return fmt.Errorf(
							"could not revoke the Stack session; refreshed local credentials were kept so logout can be retried: %w",
							err,
						)
					}
					fmt.Fprintln(
						r.errOut,
						"warning: the Stack session was already expired or revoked; clearing local credentials",
					)
				}
			} else if stackRefreshTokenInvalid(refreshErr) {
				// An invalid refresh token cannot authorize any new access
				// token. There is no usable remote session left to revoke.
				fmt.Fprintln(
					r.errOut,
					"warning: the Stack session was already expired or revoked; clearing local credentials",
				)
			} else {
				return fmt.Errorf(
					"could not refresh the Stack session for revocation; local credentials were kept so logout can be retried: %w",
					refreshErr,
				)
			}
		} else {
			fmt.Fprintln(
				r.errOut,
				"warning: this legacy session cannot be revoked because its retired auth endpoint no longer exists",
			)
		}
	}
	// Before the session goes from cloud.json: with it, a second logout finishes what this one could not.
	codexPath, err := writeCodexConfigForLocal()
	if err != nil {
		return fmt.Errorf("logout incomplete: the Codex config still names the hosted remote; rerun 'sr logout': %w", err)
	}
	fmt.Fprintf(r.out, "Codex config: %s\n", codexPath)
	borrowed := config.TeamModeReady()
	config.AccessToken = ""
	config.RefreshToken = ""
	config.TeamID = ""
	config.TeamName = ""
	config.HostedURL = ""
	config.HostedExchangeURL = ""
	config.TenantKey = ""
	config.TenantCapabilities = nil
	config.CredentialSource = broker.CredentialSourceLocal
	if err := saveCredentialSource(path, config); err != nil {
		return err
	}
	if err := r.printCredentialSource(config); err != nil {
		return err
	}
	if borrowed {
		if err := restartInstalledDaemon(); err != nil {
			return err
		}
	}
	fmt.Fprintln(r.out, "Logged out of cmux.com. Credential storage is now local.")
	return nil
}

func stackRefreshTokenInvalid(err error) bool {
	status, ok := stackauth.HTTPStatus(err)
	if ok && status == http.StatusUnauthorized {
		return true
	}
	switch strings.ToUpper(stackauth.HTTPErrorCode(err)) {
	case "INVALID_GRANT",
		"REFRESH_TOKEN_EXPIRED",
		"REFRESH_TOKEN_INVALID",
		"REFRESH_TOKEN_NOT_FOUND",
		"REFRESH_TOKEN_REUSED":
		return true
	default:
		return false
	}
}

func stackSessionGone(err error) bool {
	status, ok := stackauth.HTTPStatus(err)
	return ok && (status == http.StatusUnauthorized ||
		status == http.StatusNotFound)
}

func (r srRunner) cloudTeam(ctx context.Context, args []string) error {
	if len(args) == 0 {
		args = []string{"current"}
	}
	config, path, _, err := loadCloudClient(false)
	if err != nil {
		return err
	}
	if args[0] == "current" {
		if config.TeamID == "" {
			return fmt.Errorf("no team selected; run 'sr team list' then 'sr team use <team>'")
		}
		fmt.Fprintf(r.out, "%s (%s)\n", config.TeamName, config.TeamID)
		return nil
	}
	if config.StackProjectID == "" || config.StackPublishable == "" {
		return fmt.Errorf("this login predates native Stack Auth; run 'sr login' again")
	}
	client := nativeStackClient(config, r.client)
	tokens, err := client.Refresh(ctx, config.RefreshToken)
	if err != nil {
		return fmt.Errorf("refresh Stack session: %w", err)
	}
	config.AccessToken = tokens.AccessToken
	config.RefreshToken = tokens.RefreshToken
	if err := broker.SaveConfig(path, config); err != nil {
		return fmt.Errorf("persist refreshed Stack session: %w", err)
	}
	stackTeams, err := client.ListTeams(ctx, tokens.AccessToken)
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		for _, team := range stackTeams {
			marker := " "
			if team.ID == config.TeamID {
				marker = "*"
			}
			fmt.Fprintf(r.out, "%s %-28s %s\n", marker, team.DisplayName, team.ID)
		}
		return nil
	case "use":
		if len(args) != 2 {
			return r.usageError("team use")
		}
		team, err := matchNativeStackTeam(stackTeams, args[1])
		if err != nil {
			return err
		}
		if err := client.SelectTeam(ctx, tokens.AccessToken, team.ID); err != nil {
			return err
		}
		tokens, err = client.Refresh(ctx, tokens.RefreshToken)
		if err != nil {
			return err
		}
		exchange, err := stackauth.ExchangeTenant(
			ctx, r.client, hostedExchangeURL(config), tokens.AccessToken,
			tokens.RefreshToken,
			team.ID, team.DisplayName,
		)
		if err != nil {
			return err
		}
		config.AccessToken = tokens.AccessToken
		config.RefreshToken = tokens.RefreshToken
		config.TeamID = team.ID
		config.TeamName = team.DisplayName
		config.TenantKey = exchange.TenantKey
		config.TenantCapabilities = append([]string(nil), exchange.Capabilities...)
		config.CredentialSource = broker.CredentialSourceHosted
		if err := broker.SaveConfig(path, config); err != nil {
			return err
		}
		if err := r.configureHostedCMUX(config); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "Using %s (%s).\n", team.DisplayName, team.ID)
		return nil
	default:
		return fmt.Errorf("unknown team command %q; use list, current, or use", args[0])
	}
}

func hostedExchangeURL(config broker.Config) string {
	if value := strings.TrimSpace(config.HostedExchangeURL); value != "" {
		return value
	}
	return strings.TrimRight(config.BaseURL, "/") + "/api/subrouter/exchange"
}

func nativeStackClient(config broker.Config, httpClient *http.Client) stackauth.Client {
	return stackauth.Client{
		APIURL: config.StackAPIURL, ProjectID: config.StackProjectID,
		PublishableClientKey: config.StackPublishable, HTTPClient: httpClient,
	}
}

func parseCredentialSource(raw string, allowLegacy bool) (broker.CredentialSource, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hosted", "cmux", "cloud":
		return broker.CredentialSourceHosted, nil
	case "team", "shared", "cmux-local", "local-egress":
		return broker.CredentialSourceTeam, nil
	case "local", "device", "machine":
		return broker.CredentialSourceLocal, nil
	case "legacy", "server", "remote":
		if allowLegacy {
			return broker.CredentialSourceLegacy, nil
		}
	}
	if allowLegacy {
		return "", fmt.Errorf("credential storage must be hosted, team, local, or legacy")
	}
	return "", fmt.Errorf("credential storage must be hosted, team, or local")
}

func (r srRunner) cloudStorage(args []string) error {
	if len(args) > 0 && args[0] == "use" {
		args = args[1:]
	}
	if len(args) == 0 || args[0] == "current" || args[0] == "status" {
		config, err := cloudModeConfig()
		if err != nil {
			return err
		}
		return r.printCredentialSource(config)
	}
	if len(args) != 1 {
		return r.usageError("storage")
	}
	source, err := parseCredentialSource(args[0], true)
	if err != nil {
		return err
	}
	path, err := broker.DefaultConfigPath()
	if err != nil {
		return err
	}
	config, err := cloudModeConfig()
	broken := err != nil
	if broken {
		if source == broker.CredentialSourceHosted {
			return err
		}
		var recovered bool
		config, recovered, err = loadCloudConfigForLogin(path)
		if err != nil {
			return err
		}
		if recovered {
			fmt.Fprintln(
				r.errOut,
				"warning: replacing an unreadable cmux.com config with local credential storage",
			)
		}
	}
	if source == broker.CredentialSourceHosted {
		candidate := config
		candidate.CredentialSource = source
		if !candidate.HostedReady() {
			return fmt.Errorf("hosted cmux requires login and a selected team; run 'sr login'")
		}
	}
	if source == broker.CredentialSourceTeam {
		candidate := config
		candidate.CredentialSource = source
		if !candidate.TeamModeReady() {
			return fmt.Errorf("cmux local egress requires login and a hosted tenant; run 'sr login'")
		}
	}
	borrowed := config.TeamModeReady()
	config.CredentialSource = source
	if err := saveCredentialSource(path, config); err != nil {
		return err
	}
	if err := r.printCredentialSource(config); err != nil {
		return err
	}
	if !broken && borrowed == config.TeamModeReady() {
		return nil // the daemon reads nothing else of this, and a restart cuts the agents that run
	}
	return restartInstalledDaemon()
}

func (r srRunner) printCredentialSource(config broker.Config) error {
	switch config.EffectiveCredentialSource() {
	case broker.CredentialSourceTeam:
		if !config.TeamModeReady() {
			return fmt.Errorf("team credential storage requires login and a hosted tenant; run 'sr login'")
		}
		fmt.Fprintf(
			r.out,
			"Credential storage: team (%s, %s)\n",
			config.TeamName,
			config.TeamID,
		)
	case broker.CredentialSourceLocal:
		fmt.Fprintf(r.out, "Credential storage: local (%s)\n", r.store.StoreDir())
	case broker.CredentialSourceLegacy:
		fmt.Fprintln(r.out, "Credential storage: legacy remote server")
	case broker.CredentialSourceHosted:
		if !config.HostedReady() {
			return fmt.Errorf("hosted Subrouter requires login; run 'sr login'")
		}
		fmt.Fprintf(
			r.out,
			"Credential storage: hosted cmux (%s, %s)\n",
			config.TeamName,
			config.TeamID,
		)
	default:
		return fmt.Errorf("unknown credential storage %q", config.CredentialSource)
	}
	return nil
}

func (r srRunner) cloudStatus(ctx context.Context) error {
	config, _, client, err := loadCloudClient(true)
	if err != nil {
		return err
	}
	if !config.TeamModeReady() && !config.HostedReady() {
		return fmt.Errorf("credential storage is %s; run 'sr login' to use hosted cmux", config.EffectiveCredentialSource())
	}
	if err := r.printCredentialSource(config); err != nil {
		return err
	}
	if config.HostedTenantReady() {
		rows, err := hostedUsageRows(ctx, client)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			fmt.Fprintln(r.out, "No shared accounts.")
			fmt.Fprintf(r.out, "Run '%s add codex' to add one.\n", r.programOrSubrouter())
			return nil
		}
		fmt.Fprintln(r.out)
		displayUsageRowsPerGroup(r.out, r.programOrSubrouter(), rows)
		return nil
	}
	items, err := client.ListAccounts(ctx)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		fmt.Fprintln(r.out, "No shared accounts.")
		return nil
	}
	fmt.Fprintln(r.out, "\nShared accounts")
	for _, item := range items {
		status := "ready"
		if item.Health != nil && !item.Health.OK {
			status = "NEEDS REPAIR"
		}
		fmt.Fprintf(
			r.out,
			"%-20s %-32s %s\n",
			item.Kind,
			item.Label,
			status,
		)
	}
	return nil
}

func hostedUsageRows(ctx context.Context, client *broker.Client) ([]srUsageRow, error) {
	var statuses []proxy.AccountUsageStatus
	if err := client.UsageStatus(ctx, &statuses); err != nil {
		return nil, err
	}
	return usageRowsFromHostedStatuses(statuses), nil
}

func usageRowsFromHostedStatuses(statuses []proxy.AccountUsageStatus) []srUsageRow {
	rows := usageRowsFromServerUsageStatuses(statuses)
	for i := range rows {
		rows[i].hostedAccount = true
	}
	return rows
}

func (r srRunner) cloudAccount(ctx context.Context, args []string) error {
	if len(args) == 0 {
		args = []string{"list"}
	}
	_, _, client, err := loadCloudClient(true)
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		items, err := client.ListAccounts(ctx)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			fmt.Fprintln(r.out, "No shared accounts.")
			return nil
		}
		for _, item := range items {
			status := "ready"
			if item.Health != nil && !item.Health.OK {
				status = "NEEDS REPAIR"
			}
			fmt.Fprintf(
				r.out,
				"%-20s %-32s %-14s %s\n",
				item.Kind,
				item.Label,
				status,
				item.ID,
			)
		}
		return nil
	case "import":
		return r.cloudAccountImport(ctx, client, args[1:])
	case "remove":
		if len(args) != 2 {
			return r.usageError("account remove")
		}
		if err := client.DeleteAccount(ctx, args[1]); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "Removed shared account %s.\n", args[1])
		return nil
	case "add":
		return r.cloudAccountAdd(ctx, client, args[1:])
	case "repair":
		return r.cloudAccountRepair(ctx, client, args[1:])
	default:
		return fmt.Errorf("unknown account command %q; use list, import, remove, or repair", args[0])
	}
}

// What the account commands do while cmux.com keeps the credentials.

func teamPage(r srRunner, ctx context.Context, _ []string) error { return r.cloudStatus(ctx) }

func teamStatus(r srRunner, ctx context.Context, args []string) error {
	opts, err := r.parseStatusArgs(args)
	switch {
	case err != nil:
		return err
	case opts.account != "" || opts.why:
		return r.status(ctx, opts)
	case opts.json:
		return r.cloudStatusJSON(ctx)
	}
	return r.cloudStatus(ctx)
}

func teamList(r srRunner, ctx context.Context, args []string) error {
	showIDs, err := r.accountListIDs(args)
	if err != nil {
		return err
	}
	if showIDs {
		return r.cloudAccount(ctx, []string{"list"})
	}
	return r.cloudStatus(ctx)
}

// teamAdd adds an account of provider, or asks which where that is blank and nobody typed one.
func teamAdd(provider string) action {
	return func(r srRunner, ctx context.Context, args []string) error {
		_, _, client, err := loadCloudClient(true)
		if err != nil {
			return err
		}
		if provider != "" {
			args = append([]string{provider}, args...)
		} else if len(args) == 0 {
			chosen, err := r.promptProvider()
			if err != nil {
				return err
			}
			args = []string{chosen}
		}
		return r.cloudAccountAdd(ctx, client, args)
	}
}

func teamAddKey(r srRunner, ctx context.Context, args []string) error {
	provider, err := parseAddKeyProviderArgs(args)
	if err != nil {
		return err
	}
	if provider != accounts.ProviderCodex {
		return fmt.Errorf("hosted credential storage does not support %s API keys; use 'sr storage local' or a self-hosted remote", provider)
	}
	return teamAdd("openai-key")(r, ctx, nil)
}

func teamImport(r srRunner, ctx context.Context, args []string) error {
	_, _, client, err := loadCloudClient(true)
	if err != nil {
		return err
	}
	return r.cloudAccountImport(ctx, client, args)
}

func teamChooses(srRunner, context.Context, []string) error {
	return errors.New("hosted cmux selects an account per request; use 'sr account list' or switch with 'sr storage local'")
}

func noTeamKimi(srRunner, context.Context, []string) error {
	return errors.New("hosted Kimi profile management is not available yet; use 'sr storage local' or a box of your own")
}

func (r srRunner) cloudAccountAdd(
	ctx context.Context,
	client *broker.Client,
	args []string,
) error {
	if len(args) == 0 {
		return r.usageError("account add")
	}
	if client.Config.HostedReady() {
		return r.hostedAccountAdd(ctx, client, args)
	}
	if args[0] == "codex" {
		deviceAuth, expectedEmail, err := r.parseCodexAddArgs(args[1:])
		if err != nil {
			return err
		}
		if err := r.hostedCodexAdd(ctx, client, deviceAuth, expectedEmail); err != nil {
			return err
		}
		return restartInstalledDaemon()
	}
	if args[0] == "anthropic-key" {
		reader := bufio.NewReader(r.in)
		label, err := promptLine(r.out, reader, "Label (e.g. work, personal): ")
		if err != nil {
			return err
		}
		key, err := promptSecret(
			r.out,
			reader,
			r.in,
			"Anthropic API key (sk-ant-...): ",
		)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(strings.TrimSpace(key), "sk-ant-") {
			return fmt.Errorf("Anthropic API key must start with sk-ant-")
		}
		if _, err := client.UploadAccount(ctx, broker.AccountUpload{
			"provider": "anthropic-apikey",
			"label":    label,
			"apiKey":   strings.TrimSpace(key),
		}); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "Added shared Anthropic API key: %s\n", label)
		return restartInstalledDaemon()
	}
	before, err := localAccountUploads(ctx, r.store)
	if err != nil {
		return err
	}
	beforeKeys := make(map[string]bool, len(before))
	for _, upload := range before {
		beforeKeys[sharedAccountKey(upload.kind, upload.label)] = true
	}
	switch args[0] {
	case "claude":
		if err := r.claude(ctx, append([]string{"add"}, args[1:]...)); err != nil {
			return err
		}
	case "openai-key":
		if err := r.addKey(ctx, nil); err != nil {
			return err
		}
	default:
		return fmt.Errorf(
			"unknown provider %q; use codex, claude, openai-key, or anthropic-key",
			args[0],
		)
	}
	after, err := localAccountUploads(ctx, r.store)
	if err != nil {
		return err
	}
	var added []localAccountUpload
	for _, upload := range after {
		if !beforeKeys[sharedAccountKey(upload.kind, upload.label)] {
			added = append(added, upload)
		}
	}
	if len(added) == 0 {
		return fmt.Errorf(
			"authentication completed but no new local credential was found; use 'sr account repair' for an existing shared account",
		)
	}
	if len(added) != 1 {
		return fmt.Errorf(
			"authentication created %d credentials; upload one canary with 'sr account import --only <label>'",
			len(added),
		)
	}
	selector := added[0].kind + ":" + added[0].label
	return r.cloudAccountImport(ctx, client, []string{"--only", selector})
}

func (r srRunner) hostedAccountAdd(
	ctx context.Context,
	client *broker.Client,
	args []string,
) error {
	switch args[0] {
	case "codex":
		deviceAuth, expectedEmail, err := r.parseCodexAddArgs(args[1:])
		if err != nil {
			return err
		}
		return r.hostedCodexAdd(ctx, client, deviceAuth, expectedEmail)
	case "claude":
		options, err := parseClaudeAddArgs(args[1:])
		if err != nil {
			return fmt.Errorf("usage: %s add claude [name] [--token <token|->] [--oauth]: %w", r.programOrSubrouter(), err)
		}
		return r.hostedClaudeAdd(ctx, client, options)
	case "openai-key", "anthropic-key":
		if len(args) != 1 {
			return fmt.Errorf("usage: %s add %s", r.programOrSubrouter(), args[0])
		}
		return r.hostedAPIKeyAdd(ctx, client, args[0])
	case "grok", "xai":
		return fmt.Errorf("hosted Grok subscription accounts are not supported yet; use 'sr storage local' and then 'sr add grok'")
	default:
		return fmt.Errorf(
			"unknown provider %q; use codex, claude, openai-key, or anthropic-key",
			args[0],
		)
	}
}

func (r srRunner) hostedCodexAdd(
	ctx context.Context,
	client *broker.Client,
	deviceAuth bool,
	expectedEmail string,
) error {
	upload, added, err := r.isolatedCodexAccountUpload(ctx, client, deviceAuth, expectedEmail)
	if err != nil {
		return err
	}
	if _, err := client.UploadAccount(ctx, upload); err != nil {
		return err
	}
	// Team and hosted storage do not say whether they already held this
	// account, so the report never says "signed in again" here.
	r.reportCodexAdd(added)
	return nil
}

// isolatedCodexAccountUpload signs in through the isolated login and builds
// the upload for team or hosted storage, with the report of the add. A
// non-empty expectedEmail pins the login by its email or OAuth identifier
// (codexLoginIsPinned): this machine's records say nothing about who is in
// that pool.
func (r srRunner) isolatedCodexAccountUpload(
	ctx context.Context,
	client *broker.Client,
	deviceAuth bool,
	expectedEmail string,
) (broker.AccountUpload, codexAdded, error) {
	auth, email, err := r.isolatedCodexLogin(ctx, deviceAuth, "")
	if err != nil {
		return nil, codexAdded{}, err
	}
	if expectedEmail != "" && !codexLoginIsPinned(auth, email, expectedEmail) {
		return nil, codexAdded{}, fmt.Errorf("logged in as %s, expected %s; no account was uploaded", email, expectedEmail)
	}
	identifier, err := accounts.CodexOAuthIdentifier(auth)
	if err != nil {
		return nil, codexAdded{}, err
	}
	return broker.AccountUpload{
		"provider":              "codex",
		"accountId":             identifier,
		"label":                 email,
		"oauthCredentialOrigin": string(accounts.CodexOAuthOriginIsolatedServerLogin),
		"tokens": map[string]any{
			"accessToken":  auth.Tokens.AccessToken,
			"refreshToken": auth.Tokens.RefreshToken,
			"idToken":      auth.Tokens.IDToken,
			"accountID":    accounts.ExtractChatGPTAccountID(auth),
		},
	}, newCodexAdded(auth, email, sharedCodexPool(client)), nil
}

// isolatedCodexLogin is the one pool login (§23 decision 1): `codex login` in
// a throwaway CODEX_HOME, so ~/.codex/auth.json is never rewritten -- swapping
// it mid-session makes running Codex clients fail with "logged out or signed
// in to another account". It returns only a complete OAuth login (access,
// refresh and ID token), which every pool, local or server, requires.
// forServer names the server the login is for, or is empty.
func (r srRunner) isolatedCodexLogin(
	ctx context.Context,
	deviceAuth bool,
	forServer string,
) (accounts.CodexAuthFile, string, error) {
	lock, err := accounts.AcquireActiveCodexAuthLock(func() {
		fmt.Fprintf(r.out, "Another %s add/login is in progress; waiting...\n", r.programOrSubrouter())
	})
	if err != nil {
		return accounts.CodexAuthFile{}, "", fmt.Errorf("lock isolated Codex login: %w", err)
	}
	defer func() { _ = lock.Close() }()

	loginHome, err := os.MkdirTemp("", "sr-hosted-codex-*")
	if err != nil {
		return accounts.CodexAuthFile{}, "", err
	}
	defer os.RemoveAll(loginHome)

	loginArgs := []string{"login"}
	if deviceAuth {
		loginArgs = append(loginArgs, "--device-auth")
	}
	if forServer != "" {
		fmt.Fprintf(r.out, "Opening isolated Codex OAuth login for server %s...\n", forServer)
	} else {
		fmt.Fprintln(r.out, "Opening isolated Codex OAuth login...")
	}
	if err := r.commandRunner().RunWithEnv(
		ctx,
		"codex",
		loginArgs,
		[]string{"CODEX_HOME=" + loginHome},
		r.in,
		r.out,
		r.errOut,
	); err != nil {
		return accounts.CodexAuthFile{}, "", fmt.Errorf("codex login failed: %w", err)
	}
	auth, ok, err := accounts.ReadCodexAuthFile(filepath.Join(loginHome, "auth.json"))
	if err != nil {
		return accounts.CodexAuthFile{}, "", err
	}
	if !ok || auth.Tokens == nil || auth.Tokens.AccessToken == "" ||
		auth.Tokens.RefreshToken == "" || auth.Tokens.IDToken == "" {
		return accounts.CodexAuthFile{}, "", fmt.Errorf("codex login did not write complete OAuth auth")
	}
	email, err := accounts.ExtractEmailFromJWT(auth.Tokens.IDToken)
	if err != nil || strings.TrimSpace(email) == "" {
		return accounts.CodexAuthFile{}, "", fmt.Errorf("could not extract email from logged-in auth")
	}
	if err := lock.Close(); err != nil {
		return accounts.CodexAuthFile{}, "", err
	}
	return auth, email, nil
}

func (r srRunner) hostedClaudeAdd(
	ctx context.Context,
	client *broker.Client,
	options claudeAddOptions,
) error {
	root, err := os.MkdirTemp("", "sr-hosted-claude-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	store := agentclaude.Store{Dir: filepath.Join(root, "store")}
	runner := claudeRunner{
		store:     store,
		in:        r.in,
		out:       r.out,
		errOut:    r.errOut,
		client:    r.client,
		ephemeral: true,
		pushAfterAdd: func(ctx context.Context, profileName string) error {
			profile, ok := store.FindProfile(profileName)
			if !ok {
				return fmt.Errorf("temporary Claude profile %q was not found", profileName)
			}
			credential, err := store.ReadCredential(ctx, store.ClaudeConfigDir(profile.Name))
			if err != nil {
				return err
			}
			if credential == nil {
				return fmt.Errorf("Claude login wrote no credential")
			}
			upload, ok := claudeAccountUpload(profileName, credential)
			if !ok {
				return fmt.Errorf("Claude login wrote an incomplete credential")
			}
			_, err = client.UploadAccount(ctx, upload.body)
			return err
		},
	}
	// Hosted onboarding exists to upload: both arms take the ephemeral branch,
	// which always runs pushAfterAdd and keeps no local profile, so nothing is
	// left in two places. A setup token is the default (upstream #305, owner
	// decision 4); --oauth selects the browser login.
	if options.oauth {
		return runner.addOAuth(ctx, options.name)
	}
	return runner.addSetupToken(ctx, options)
}

func (r srRunner) hostedAPIKeyAdd(
	ctx context.Context,
	client *broker.Client,
	provider string,
) error {
	reader := bufio.NewReader(r.in)
	label, err := promptLine(r.out, reader, "Label (e.g. work, personal): ")
	if err != nil {
		return err
	}
	prompt := "OpenAI API key (sk-...): "
	prefix := "sk-"
	wireProvider := "openai-apikey"
	displayProvider := "OpenAI"
	if provider == "anthropic-key" {
		prompt = "Anthropic API key (sk-ant-...): "
		prefix = "sk-ant-"
		wireProvider = "anthropic-apikey"
		displayProvider = "Anthropic"
	}
	key, err := promptSecret(r.out, reader, r.in, prompt)
	if err != nil {
		return err
	}
	key = strings.TrimSpace(key)
	if err := validateCloudAPIKey(wireProvider, displayProvider, prefix, key); err != nil {
		return err
	}
	if _, err := client.UploadAccount(ctx, broker.AccountUpload{
		"provider": wireProvider,
		"label":    label,
		"apiKey":   key,
	}); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Added %s API key %s to hosted cmux.\n", displayProvider, label)
	return nil
}

func (r srRunner) cloudAccountRepair(
	ctx context.Context,
	client *broker.Client,
	args []string,
) error {
	flags := optionsOf("account repair")
	deviceAuth := flags.Bool("device-auth", false, "")
	positional, err := parseFlagsAnywhere(flags, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return r.usageError("account repair")
	}
	accountID := positional[0]
	shared, err := client.ListAccounts(ctx)
	if err != nil {
		return err
	}
	var target *broker.SharedAccount
	for i := range shared {
		if shared[i].ID == accountID {
			target = &shared[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("shared account %q not found", accountID)
	}
	if target.Kind == "codex" {
		replacement, added, err := r.isolatedCodexAccountUpload(ctx, client, *deviceAuth, "")
		if err != nil {
			return err
		}
		// The server owns the encrypted credential and validates the complete
		// owner. Its display email may be older than this login's email.
		replacement["accountId"] = target.ID
		replacement["label"] = target.Label
		if _, err := client.RepairAccount(ctx, accountID, replacement); err != nil {
			return err
		}
		added.again = true
		r.reportCodexAdd(added)
		return restartInstalledDaemon()
	}
	local, err := localAccountUploads(ctx, r.store)
	if err != nil {
		return err
	}
	var matches []localAccountUpload
	for _, candidate := range local {
		if sharedAccountKey(candidate.kind, candidate.label) ==
			sharedAccountKey(target.Kind, target.Label) {
			matches = append(matches, candidate)
		}
	}
	replacement, err := replacementUploadForSharedAccount(
		target,
		matches,
		r.in,
		r.out,
	)
	if err != nil {
		return err
	}
	if _, err := client.RepairAccount(
		ctx,
		accountID,
		replacement,
	); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Repaired shared account %s (%s).\n", target.Label, accountID)
	return restartInstalledDaemon()
}

func replacementUploadForSharedAccount(
	target *broker.SharedAccount,
	matches []localAccountUpload,
	in io.Reader,
	out io.Writer,
) (broker.AccountUpload, error) {
	if len(matches) > 1 {
		return nil, fmt.Errorf(
			"multiple local credentials match %s; remove the duplicate before repair",
			target.Label,
		)
	}
	if len(matches) == 1 {
		return matches[0].body, nil
	}

	prefix := ""
	switch target.Kind {
	case "anthropic-apikey":
		prefix = "sk-ant-"
	case "openai-apikey":
		prefix = "sk-"
	default:
		return nil, fmt.Errorf(
			"no matching local credential for %s; authenticate it locally first",
			target.Label,
		)
	}
	reader := bufio.NewReader(in)
	key, err := promptSecret(
		out,
		reader,
		in,
		fmt.Sprintf("Replacement API key for %s: ", target.Label),
	)
	if err != nil {
		return nil, err
	}
	key = strings.TrimSpace(key)
	if err := validateCloudAPIKey(target.Kind, target.Kind, prefix, key); err != nil {
		return nil, err
	}
	return broker.AccountUpload{
		"provider": target.Kind,
		"label":    target.Label,
		"apiKey":   key,
	}, nil
}

func validateCloudAPIKey(provider, displayProvider, prefix, key string) error {
	if !strings.HasPrefix(key, prefix) {
		return fmt.Errorf("%s API key must start with %s", displayProvider, prefix)
	}
	if provider == "openai-apikey" && strings.HasPrefix(key, "sk-ant-") {
		return errors.New("OpenAI API key cannot use the Anthropic sk-ant- prefix")
	}
	return nil
}

func (r srRunner) cloudAccountImport(
	ctx context.Context,
	client *broker.Client,
	args []string,
) error {
	flags := optionsOf("account import")
	all := flags.Bool("all", false, "")
	only := flags.String("only", "", "")
	dryRun := flags.Bool("dry-run", false, "")
	yes := flags.Bool("yes", false, "")
	if err := parseFlagsNoPositionals(flags, args); err != nil {
		return err
	}
	if *all == (strings.TrimSpace(*only) != "") {
		return r.usageError("account import")
	}

	uploads, err := localAccountUploads(ctx, r.store)
	if err != nil {
		return err
	}
	if !*all {
		uploads, err = selectLocalAccountUpload(uploads, *only)
		if err != nil {
			return err
		}
	}
	existing, err := client.ListAccounts(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, item := range existing {
		seen[sharedAccountKey(item.Kind, item.Label)] = true
	}
	pending := make([]localAccountUpload, 0, len(uploads))
	for _, upload := range uploads {
		upload.there = seen[sharedAccountKey(upload.kind, upload.label)]
		if !upload.there || upload.leaving {
			pending = append(pending, upload)
		}
	}
	sort.Slice(pending, func(i, j int) bool {
		if pending[i].kind == pending[j].kind {
			return pending[i].label < pending[j].label
		}
		return pending[i].kind < pending[j].kind
	})
	if len(pending) == 0 {
		fmt.Fprintln(r.out, "All local accounts are already shared.")
		return nil
	}
	for _, upload := range pending {
		fmt.Fprintf(r.out, "%-20s %s\n", upload.kind, upload.label)
	}
	if *dryRun {
		fmt.Fprintf(r.out, "\n%d account(s) would be uploaded.\n", len(pending))
		return nil
	}
	if *all && !*yes {
		return fmt.Errorf(
			"bulk import requires --yes after reviewing 'sr account import --all --dry-run'",
		)
	}
	uploaded, moved := 0, 0
	for _, upload := range pending {
		if upload.moves {
			if err := r.moveClaudeToVault(ctx, client, upload); err != nil {
				return err
			}
			uploaded, moved = uploaded+1, moved+1
			fmt.Fprintf(r.out, "moved %-20s %s\n", upload.kind, upload.label)
			continue
		}
		if _, err := client.UploadAccount(ctx, upload.body); err != nil {
			return fmt.Errorf("upload %s %s: %w", upload.kind, upload.label, err)
		}
		uploaded++
		fmt.Fprintf(r.out, "uploaded %-20s %s\n", upload.kind, upload.label)
		switch upload.kind {
		case "claude": // a setup token, which is good in two places
			if err := r.routeClaudeConfigDirThroughHosted(upload.configDir); err != nil {
				return fmt.Errorf("Claude credential uploaded, but local proxy routing failed: %w", err)
			}
		case "codex":
			// Hand over ownership as well as the bytes. The provider rotates the
			// refresh token on every use, so leaving a refreshable local copy makes
			// this machine and the vault invalidate each other's chain. The record
			// is kept for rollback, just where the daemon will not refresh it.
			path, ok, err := r.store.MigrateStoredAway(upload.label)
			if err != nil {
				return fmt.Errorf("hand over %s: %w", upload.label, err)
			}
			if ok {
				moved++
				fmt.Fprintf(r.out, "  local copy kept as a record at %s\n", path)
			}
		}
	}
	fmt.Fprintf(
		r.out,
		"\nUploaded %d shared account(s), and %d of them moved: the vault renews those now, and this machine no longer has them. The records of Codex logins remain in %s.\n",
		uploaded,
		moved,
		filepath.Join(r.store.StoreDir(), accounts.MigratedDirName),
	)
	return restartInstalledDaemon()
}

// moveClaudeToVault hands a Claude login with a refresh token to the vault. Such a token is good once, so one place alone may hold
// it. As in `sr claude move`, the profile is marked before anything is sent, and from then on this machine does not renew it. An
// import that broke off is finished by the next one.
func (r srRunner) moveClaudeToVault(ctx context.Context, client *broker.Client, upload localAccountUpload) error {
	store, name := agentclaude.DefaultStore(), upload.label
	again := fmt.Sprintf("it is marked as moving, so nothing here renews it; run `%s account import --only claude:%s` again", r.programOrSubrouter(), name)
	return proxy.WithAccountDiskMutationPublication(ctx, store.Dir, func(publish func() error) error {
		return store.HoldProfileRefresh(ctx, name, func() error {
			if err := errors.Join(store.TakeLogin(ctx, name), publish()); err != nil {
				return fmt.Errorf("move Claude %s: nothing was uploaded: %w", name, err)
			}
			login, err := store.ReadCredential(ctx, store.ClaudeConfigDir(name))
			if err != nil {
				return fmt.Errorf("move Claude %s: nothing was uploaded: %w", name, err)
			}
			current, ok := claudeAccountUpload(name, login)
			if !ok {
				return fmt.Errorf("move Claude %s: nothing was uploaded: it holds no usable login", name)
			}
			if err := store.MarkProfileMoving(name, hostedServerName, ""); err != nil {
				return fmt.Errorf("move Claude %s: nothing was uploaded: %w", name, err)
			}
			if !upload.there {
				if _, err := client.UploadAccount(ctx, current.body); err != nil {
					if held, listErr := client.ListAccounts(ctx); listErr == nil && !slices.ContainsFunc(held, func(a broker.SharedAccount) bool {
						return sharedAccountKey(a.Kind, a.Label) == sharedAccountKey("claude", name)
					}) {
						return errors.Join(fmt.Errorf("upload claude %s, which stays here: %w", name, err), store.ClearProfileMoving(name))
					}
					return fmt.Errorf("upload claude %s: %w; %s", name, err, again)
				}
			}
			// On its own clock: the vault has the login, and a Ctrl-C must not leave two holders.
			removing, cancel := context.WithTimeout(context.WithoutCancel(ctx), claudeProfileReconcileTimeout)
			defer cancel()
			if _, err := store.RemoveProfileIfCredentialContext(removing, name, *login); err != nil && !errors.Is(err, agentclaude.ErrProfileRegistryWriteCommitted) {
				return fmt.Errorf("Claude %s is uploaded, and the copy here could not be removed: %w; %s", name, err, again)
			}
			return nil
		})
	})
}

// routeClaudeConfigDirThroughHosted points a profile's own settings at the hosted cmux.
func (r srRunner) routeClaudeConfigDirThroughHosted(configDir string) error {
	stored, err := cloudModeConfig()
	if err != nil {
		return err
	}
	if stored.HostedURL == "" || stored.TenantKey == "" {
		return errors.New("this machine has no hosted cmux pool; run 'sr login'")
	}
	return writeClaudeProxyEnvForHosted(configDir, hostedServer(stored), true)
}

type localAccountUpload struct {
	kind      string
	label     string
	configDir string
	body      broker.AccountUpload
	moves     bool // a Claude login with a refresh token: moved, and never copied
	leaving   bool // an import that broke off had begun with it
	there     bool // the vault lists it
}

func selectLocalAccountUpload(
	uploads []localAccountUpload,
	selector string,
) ([]localAccountUpload, error) {
	selector = strings.ToLower(strings.TrimSpace(selector))
	if selector == "" {
		return nil, fmt.Errorf("account selector cannot be empty")
	}
	var exact []localAccountUpload
	var partial []localAccountUpload
	for _, upload := range uploads {
		label := strings.ToLower(strings.TrimSpace(upload.label))
		composite := strings.ToLower(strings.TrimSpace(upload.kind)) + ":" + label
		switch {
		case selector == label || selector == composite:
			exact = append(exact, upload)
		case strings.Contains(label, selector) || strings.Contains(composite, selector):
			partial = append(partial, upload)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = partial
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("local account %q not found (your own logins in ~/.claude and ~/.codex are never shared)", selector)
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf(
			"local account %q is ambiguous; use kind:label to select exactly one credential",
			selector,
		)
	}
	return matches, nil
}

func localAccountUploads(
	ctx context.Context,
	codexStore accounts.CodexStore,
) ([]localAccountUpload, error) {
	var out []localAccountUpload
	stored, err := codexStore.ListStoredStrict()
	if err != nil {
		return nil, err
	}
	for _, item := range stored {
		label := item.Email
		if item.IsAPIKey() {
			if item.Auth.OpenAIAPIKey == "" {
				continue
			}
			var cloudProvider string
			switch item.ProviderOrDefault() {
			case accounts.ProviderCodex:
				cloudProvider = "openai-apikey"
			case accounts.ProviderClaude:
				cloudProvider = "anthropic-apikey"
			default:
				// The team vault does not proxy Kimi or Z.AI yet. Keeping
				// those credentials local is safer than mislabeling them.
				continue
			}
			out = append(out, localAccountUpload{
				kind:  cloudProvider,
				label: label,
				body: broker.AccountUpload{
					"provider": cloudProvider,
					"label":    label,
					"apiKey":   item.Auth.OpenAIAPIKey,
				},
			})
			continue
		}
		if item.Auth.Tokens == nil ||
			item.Auth.Tokens.AccessToken == "" ||
			item.Auth.Tokens.RefreshToken == "" ||
			item.Auth.Tokens.IDToken == "" {
			continue
		}
		if item.OAuthCredentialOrigin != accounts.CodexOAuthOriginIsolatedServerLogin {
			continue
		}
		out = append(out, localAccountUpload{
			kind:  "codex",
			label: label,
			body: broker.AccountUpload{
				"provider":              "codex",
				"label":                 label,
				"oauthCredentialOrigin": string(item.OAuthCredentialOrigin),
				"tokens": map[string]any{
					"accessToken":  item.Auth.Tokens.AccessToken,
					"refreshToken": item.Auth.Tokens.RefreshToken,
					"idToken":      item.Auth.Tokens.IDToken,
					"accountID":    item.Auth.Tokens.AccountID,
				},
			},
		})
	}

	claudeStore := agentclaude.DefaultStore()
	if err := claudeStore.ProfilesUnknown(); err != nil {
		return nil, err
	}
	// The person's own logins, in ~/.claude and ~/.codex, are never among them: the vault would renew one, and plain `claude` or
	// `codex` would be signed out.
	for _, profile := range claudeStore.ListProfiles() {
		configDir := claudeStore.ClaudeConfigDir(profile.Name)
		credential, err := claudeStore.ReadCredential(ctx, configDir)
		if err != nil || credential == nil || profile.MovingTo != "" && profile.MovingTo != hostedServerName {
			continue
		}
		if upload, ok := claudeAccountUpload(profile.Name, credential); ok {
			upload.configDir, upload.moves, upload.leaving = configDir, credential.RefreshToken != "", profile.MovingTo != ""
			out = append(out, upload)
		}
	}
	return out, nil
}

func claudeAccountUpload(
	label string,
	credential *agentclaude.CredentialInfo,
) (localAccountUpload, bool) {
	if credential == nil || credential.Validate() != nil {
		return localAccountUpload{}, false
	}
	expiresAt := credential.ExpiresAt
	if expiresAt <= 0 {
		// Unknown expiry is treated as immediately stale so the central broker
		// refreshes before issuing its first lease.
		expiresAt = time.Now().UnixMilli()
	}
	return localAccountUpload{
		kind:  "claude",
		label: label,
		body: broker.AccountUpload{
			"provider": "claude",
			"label":    label,
			"claudeAiOauth": map[string]any{
				"accessToken":      credential.AccessToken,
				"refreshToken":     credential.RefreshToken,
				"expiresAt":        expiresAt,
				"subscriptionType": credential.SubscriptionType,
				"rateLimitTier":    credential.RateLimitTier,
				"scopes":           credential.Scopes,
			},
		},
	}, true
}

func sharedAccountKey(kind, label string) string {
	return strings.ToLower(strings.TrimSpace(kind)) + "\x00" +
		strings.ToLower(strings.TrimSpace(label))
}

func loadCloudClient(requireTeam bool) (broker.Config, string, *broker.Client, error) {
	path, err := broker.DefaultConfigPath()
	if err != nil {
		return broker.Config{}, "", nil, err
	}
	config, err := broker.LoadConfig(path)
	if err != nil {
		return broker.Config{}, "", nil, err
	}
	if !config.LoggedIn() {
		return broker.Config{}, "", nil, fmt.Errorf("not logged in; run 'sr login'")
	}
	if requireTeam && config.TeamID == "" {
		return broker.Config{}, "", nil, fmt.Errorf("no team selected; run 'sr team use <team>'")
	}
	return config, path, broker.NewClient(config), nil
}

func openBrowser(target string) {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", target)
	case "linux":
		command = exec.Command("xdg-open", target)
	default:
		return
	}
	_ = command.Start()
}

func restartInstalledDaemon() error {
	controller, err := newServiceController()
	return restartInstalledDaemonWith(controller, err)
}

func restartInstalledDaemonWith(controller serviceController, controllerErr error) error {
	if controllerErr != nil || controller == nil || !controller.installed() {
		return nil
	}
	if err := controller.restart(); err != nil {
		return fmt.Errorf("restart local daemon: %w", err)
	}
	return nil
}

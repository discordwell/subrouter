package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/buildversion"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/storepath"
)

// runCleanup takes Subrouter off this machine: Claude Code and Codex first, or they would go on asking a daemon that is gone, and then
// the service. Logins stay unless --purge is given, since a lost one means signing in again.
func runCleanup(store accounts.CodexStore, args []string, out io.Writer) error {
	flags := optionsOf("cleanup")
	var yes, purge bool
	var name string
	flags.BoolVar(&yes, "yes", false, "")
	flags.BoolVar(&purge, "purge", false, "")
	flags.StringVar(&name, "service", "", "")
	if err := parseFlagsNoPositionals(flags, args); err != nil {
		return err
	}
	if name != "" {
		server, err := serverNamed(name)
		if err != nil {
			return err
		}
		return runCleanupWith(server, true, store, yes, purge, out)
	}
	controller, err := thisService()
	if err != nil { // no service manager here, and so no service
		controller = nil
	}
	return runCleanupWith(controller, false, store, yes, purge, out)
}

// runCleanupWith is runCleanup with an injected controller so tests do not
// depend on what this machine happens to have installed. named says that a
// person named this service: then it is about that one and its state folder,
// and about nothing of the person's own.
func runCleanupWith(controller service, named bool, store accounts.CodexStore, yes, purge bool, out io.Writer) error {
	plan, server := []string{}, asServer(controller)
	others := slices.DeleteFunc(serversServices(), func(one *systemd) bool { return !one.installed() || server != nil && one.name == server.name })
	comesHere := func(address string) bool {
		if named {
			return server.opens(address)
		}
		return !slices.ContainsFunc(others, func(one *systemd) bool { return one.opens(address) })
	}
	if names := clientsHere(comesHere); len(names) > 0 {
		plan = append(plan, "have "+strings.Join(names, " and ")+" go their own way again, on the login of their own")
	}
	installed, auto := controller != nil && controller.installed(), autoOf(controller)
	if auto.installed() {
		plan = append(plan, "end what brings each release by itself (sr update --auto)")
	}
	if installed {
		plan = append(plan, fmt.Sprintf("stop and remove %s", controller.describe()))
	}
	state, folders := storepath.StateDir(), []string{}
	cloudPath, err := broker.DefaultConfigPath()
	if err != nil {
		return err
	}
	if named {
		state, cloudPath = server.home, ""
	}
	if purge {
		if named {
			folders, err = purgedFolders(state, systemdDefaultPath(server.name))
			for _, other := range others {
				if other.home == state {
					err = fmt.Errorf("%s keeps its logins in %s too, so nothing was deleted", other.describe(), state)
				}
			}
		} else {
			folders, err = purgedFolders(state, storepath.LegacyCodexDir(), store.StoreDir())
		}
		if err != nil {
			return err
		}
		for _, folder := range folders {
			plan = append(plan, "delete "+folder+" with all that is in it: every login, the settings with their tokens, and the records")
		}
		if _, err := os.Lstat(cloudPath); err == nil {
			plan = append(plan, fmt.Sprintf("revoke and delete the cmux.com session in %s", cloudPath))
		}
	}
	if len(plan) == 0 {
		fmt.Fprintln(out, "nothing to clean up")
	} else {
		fmt.Fprintln(out, "cleanup will:")
	}
	for _, step := range plan {
		fmt.Fprintf(out, "  - %s\n", step)
	}
	if !named {
		for _, other := range others {
			fmt.Fprintf(out, "%s stays. To take it away: sudo %s cleanup --service %s\n", other.describe(), programBase(), other.name)
		}
		if server != nil && purge {
			fmt.Fprintf(out, "%s stays, with the logins of %s. To delete it: sudo %s cleanup --service %s --purge\n", server.home, server.describe(), programBase(), server.name)
		}
	}
	if len(plan) == 0 {
		return nil
	}
	if all, _ := readHosts(); !named {
		for _, h := range all.Hosts {
			fmt.Fprintf(out, "%s uses this pool. To take it away there first: %s host detach %[1]s\n", h.Host, programBase())
		}
	}
	if !yes {
		fmt.Fprintf(out, "\nre-run with --yes to proceed\n")
		return nil
	}
	if named && os.Geteuid() != 0 {
		return errors.New("the service of a server is root's to take away; use sudo. Nothing was changed")
	}

	if err := takeClientsBack(comesHere, func(said string) { fmt.Fprintln(out, said) }); err != nil {
		return fmt.Errorf("the daemon was left alone, since a client still needs it: %w", err)
	}
	if err := auto.stop(); err != nil {
		return err
	}
	if installed {
		description := controller.describe()
		if err := controller.stop(); err != nil {
			// A daemon that is already stopped is not a failure worth aborting on.
			fmt.Fprintf(out, "warning: stop %s: %v\n", description, err)
		}
		if err := controller.remove(); err != nil {
			return err
		}
		fmt.Fprintf(out, "removed %s\n", description)
	}
	if !purge {
		return nil
	}
	if !named {
		if err := endCloudSession(cloudPath, out); err != nil {
			return err
		}
	}
	settings, _, _, _ := config.Load(state)
	if logins := claude.DefaultStore(); runtime.GOOS == "darwin" { // one of a build before may lie in the Keychain
		for _, profile := range logins.ListProfiles() {
			if _, err := logins.RemoveProfile(profile.Name); err != nil {
				fmt.Fprintf(out, "warning: the Keychain may still hold the login of %s: %v\n", profile.Name, err)
			}
		}
	}
	for _, folder := range folders {
		if err := os.RemoveAll(folder); err != nil {
			return err
		}
		fmt.Fprintf(out, "deleted %s\n", folder)
	}
	for _, box := range settings.Boxes {
		fmt.Fprintf(out, "the tokens that %s gave this machine stay good there until they are revoked: subrouter token list and subrouter token revoke, there\n", box.Name)
	}
	return nil
}

// clientsHere names the clients whose settings send them to this daemon, and one that a cleanup before left half done.
func clientsHere(comesHere func(address string) bool) (names []string) {
	if dir, err := defaultClaudeConfigDir(); err == nil {
		file, _ := readClaudeConfigFile(filepath.Join(dir, "settings.json"))
		if env, _ := file.value["env"].(map[string]any); claudeComes(env, comesHere) {
			names = append(names, "Claude Code")
		}
	}
	if path, err := defaultCodexConfigPath(); err == nil {
		if body, err := os.ReadFile(path); err == nil && codexComes(topLevelTomlStrings(string(body)), comesHere) {
			names = append(names, "Codex")
		}
	}
	return names
}

// purgedFolders is where a login can lie. Whole folders, and no list of what is in them: a provider that somebody adds has its login
// in there too, and once three kinds stayed on a machine that was given away.
func purgedFolders(all ...string) (folders []string, err error) {
	home, _ := os.UserHomeDir()
	for _, folder := range all {
		folder, err := filepath.Abs(folder)
		if err != nil {
			return nil, err
		}
		if inside, err := filepath.Rel(folder, home); err == nil && !strings.HasPrefix(inside, "..") {
			return nil, fmt.Errorf("the state folder is %s, which has your home folder in it, so nothing was deleted. Look at SUBROUTER_STATE_DIR", folder)
		}
		if _, err := os.Lstat(folder); err != nil || slices.ContainsFunc(folders, func(outer string) bool { return strings.HasPrefix(folder+"/", outer+"/") }) {
			continue
		}
		folders = append(folders, folder)
	}
	return folders, nil
}

// endCloudSession revokes the login to cmux.com, which would stay good without the file, and deletes it.
func endCloudSession(path string, out io.Writer) error {
	if session, err := broker.LoadConfig(path); err == nil && session.LoggedIn() {
		if session.StackProjectID == "" || session.StackPublishable == "" {
			fmt.Fprintln(out, "warning: this legacy session cannot be revoked because its retired auth endpoint no longer exists; revoke it in the cmux.com dashboard")
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := nativeStackClient(session, nil).SignOut(ctx, session.AccessToken, session.RefreshToken); err != nil {
				return fmt.Errorf("revoke cmux.com session before purge: %w", err)
			}
		}
	}
	return broker.DeleteConfig(path)
}

// doctorCheck is one diagnosed condition. Status is "ok", "warn" or "fail".
type doctorCheck struct {
	status string
	title  string
	detail string
}

// runDoctor reports whether traffic can actually flow, in the order a failure
// would bite: daemon installed, daemon healthy, configured server healthy,
// accounts present. It exits non-zero when something is broken so it can gate
// scripts.
func runDoctor(ctx context.Context, store accounts.CodexStore, out io.Writer) error {
	controller, err := thisService()
	return runDoctorWith(ctx, controller, err, store, out)
}

// runDoctorWith is runDoctor with an injected controller, so tests exercise the
// reporting logic rather than this machine's launchd state.
func runDoctorWith(ctx context.Context, controller service, controllerErr error, store accounts.CodexStore, out io.Writer) error {
	checks := []doctorCheck{}
	// First, because it explains every other line here (PATCHES §47): from a
	// shell whose macOS login session has ended the daemon still answers, so
	// nothing below would fail, while every Keychain, TLS and launchd step sr
	// takes from this shell does.
	trouble := loginSessionTrouble()
	if trouble != "" {
		checks = append(checks, doctorCheck{"fail", "login session", trouble +
			" Until then sr runs only help, status, doctor, a few listings and `claude|codex reset`, and refuses the rest (exit 2)."})
	}
	client := fallbackHTTPClient()
	local := localBaseURL()
	cloudConfig, cloudConfigErr := cloudModeConfig()
	source := cloudConfig.EffectiveCredentialSource()
	teamReady := cloudConfigErr == nil && cloudConfig.TeamModeReady()

	switch {
	case cloudConfigErr != nil:
		checks = append(checks, doctorCheck{"fail", "credential storage", cloudConfigErr.Error()})
	case source == broker.CredentialSourceTeam && !cloudConfig.LoggedIn():
		checks = append(checks, doctorCheck{"fail", "team vault", fmt.Sprintf("not signed in; run '%s login'", programBase())})
	case source == broker.CredentialSourceTeam && cloudConfig.TeamID == "":
		checks = append(checks, doctorCheck{"fail", "team vault", fmt.Sprintf("no team selected; run '%s team use <team>'", programBase())})
	case source == broker.CredentialSourceTeam:
		checks = append(checks, doctorCheck{"ok", "team vault", fmt.Sprintf("%s (%s)", cloudConfig.TeamName, cloudConfig.TeamID)})
	case source == broker.CredentialSourceLocal:
		checks = append(checks, doctorCheck{"ok", "credential storage", fmt.Sprintf("local (%s)", store.StoreDir())})
	default:
		checks = append(checks, doctorCheck{"ok", "credential storage", fmt.Sprintf("local (%s), and what its boxes have", store.StoreDir())})
	}

	err := controllerErr
	switch {
	case err != nil:
		checks = append(checks, doctorCheck{"warn", "supervisor", err.Error()})
	case !controller.installed():
		checks = append(checks, doctorCheck{"warn", "daemon installed", fmt.Sprintf("no local daemon; run '%s setup'", programBase())})
	default:
		checks = append(checks, doctorCheck{"ok", "daemon installed", controller.describe()})
	}
	for _, line := range upstreamsUpdaters() {
		checks = append(checks, doctorCheck{"warn", "updates", line})
	}

	localOK := serverHealthy(ctx, client, local)
	if localOK {
		checks = append(checks, doctorCheck{"ok", "local daemon", local})
	} else if source == broker.CredentialSourceTeam ||
		source == broker.CredentialSourceLocal {
		checks = append(checks, doctorCheck{"fail", "local daemon", fmt.Sprintf("%s is not answering; run '%s daemon start'", local, programBase())})
	} else {
		checks = append(checks, doctorCheck{"warn", "local daemon", fmt.Sprintf("%s is not answering; run '%s daemon start'", local, programBase())})
	}
	if localOK && strings.TrimSpace(os.Getenv("SUBROUTER_LOCAL_BASE_URL")) == "" && runtime.GOOS != "windows" {
		if path := controlSockHere(); path != "" {
			checks = append(checks, doctorCheck{"ok", "commands", path})
		} else {
			checks = append(checks, doctorCheck{"warn", "commands", "the daemon answers no " + controlSockName + "; it is of a build from before it, or its log says why"})
		}
	}
	if report, available, err := fetchSettings(srRunner{store: store, client: client}, ctx, true); err == nil && available {
		if note := begunNote(report); note != "" {
			checks = append(checks, doctorCheck{"ok", "settings", note})
		}
		for _, note := range settingsNotes(untilActed(report), programBase()) {
			checks = append(checks, doctorCheck{"warn", "settings", note})
		}
		if own := buildversion.Version(); report.Version != "" && report.Version != own {
			file, _ := os.Executable()
			checks = append(checks, doctorCheck{"warn", "version", fmt.Sprintf("this command is %s (%s), and the daemon runs %s (%s). Use one build for both, or a command may ask for what the other does not have",
				own, file, report.Version, cmp.Or(report.Program, "started by hand"))})
		}
		now := supervisorNow(ctx, report)
		if old := now.old(report); old != nil {
			checks = append(checks, doctorCheck{map[bool]string{true: "warn", false: "ok"}[old.NeedsRenewal], "supervisor", old.Note})
		}
		if words := now.onTrial(); words != "" {
			checks = append(checks, doctorCheck{"ok", "new build", words})
		}
	}
	if managed, err := agentkimi.DefaultStore().AccountInventoryIDs(ctx); err == nil && len(managed) > 0 {
		checks = append(checks, doctorCheck{"ok", "kimi", "plain kimi goes by its own login, and sr kimi by the pool"})
	} else if _, own, err := agentkimi.DefaultStore().ReadLocalCredential(time.Now()); err == nil && own {
		checks = append(checks, doctorCheck{"ok", "kimi", fmt.Sprintf("plain kimi goes by its own login. For an account of the pool: %s kimi login <label>", programBase())})
	}
	if clientToken() == "" && localTenantRegistry().HasTenants() {
		checks = append(checks, doctorCheck{"warn", "tenants", tenantsAskForToken(programBase())})
	}
	if teamReady {
		if localOK {
			checks = append(checks, doctorCheck{"ok", "provider egress", "this machine via the local daemon"})
		} else {
			checks = append(checks, doctorCheck{"fail", "provider egress", "local daemon required for team leases is not answering"})
		}
		shared, listErr := broker.NewClient(cloudConfig).ListAccounts(ctx)
		switch {
		case listErr != nil:
			checks = append(checks, doctorCheck{"fail", "shared accounts", listErr.Error()})
		case len(shared) == 0:
			checks = append(checks, doctorCheck{"fail", "shared accounts", fmt.Sprintf("none; start with '%s account import --only <label> --dry-run'", programBase())})
		default:
			ready := 0
			for _, item := range shared {
				if item.Health == nil || item.Health.OK {
					ready++
				}
			}
			if ready == 0 {
				checks = append(checks, doctorCheck{"fail", "shared accounts", fmt.Sprintf("%d require repair", len(shared))})
			} else if ready < len(shared) {
				checks = append(checks, doctorCheck{"warn", "shared accounts", fmt.Sprintf("%d ready, %d require repair", ready, len(shared)-ready)})
			} else {
				checks = append(checks, doctorCheck{"ok", "shared accounts", fmt.Sprintf("%d available", ready)})
			}
		}
	} else {
		if source == broker.CredentialSourceLocal {
			if localOK {
				checks = append(checks, doctorCheck{"ok", "provider egress", "this machine via the local daemon"})
			} else {
				checks = append(checks, doctorCheck{"fail", "provider egress", "local daemon required for local credential storage is not answering"})
			}
		} else {
			configured, configuredErr := defaultCodexBaseURLForHealth()
			if configuredErr != nil {
				checks = append(checks, doctorCheck{"warn", "configured server", configuredErr.Error()})
			} else if configured == "" || sameEndpoint(configured, local) {
				checks = append(checks, doctorCheck{"ok", "configured server", "local"})
			} else if serverHealthy(ctx, client, configured) {
				checks = append(checks, doctorCheck{"ok", "configured server", configured})
			} else {
				checks = append(checks, doctorCheck{"fail", "configured server", configured + " does not answer"})
			}
		}

		checks = append(checks, remoteAccountImportChecks(ctx, store, client)...)
		if source == broker.CredentialSourceLocal {
			checks = append(checks, codexIsolationDoctorChecks(store, programBase())...)
		} else if source == broker.CredentialSourceLegacy && localCodexStoreServesLegacy(store) {
			checks = append(checks, codexIsolationDoctorChecks(store, programBase())...)
		}

		checks = append(checks, accountsDoctorCheck(ctx))
		if trouble == "" { // else no Keychain answers here, whatever it does elsewhere
			if waiting := claude.DefaultStoreForReadOnlyInspection().InSilentKeychain(ctx); len(waiting) > 0 {
				checks = append(checks, doctorCheck{"warn", "Keychain", fmt.Sprintf("it does not answer, and the login of %s is in it. Its chats go to another account, or wait where there is none. "+
					"Open the Keychain: `security unlock-keychain` asks for its password. Then they go on by themselves", strings.Join(waiting, ", "))})
			}
		}
	}

	// Claude Code's own settings.json, the file setup writes: the first-party
	// socket recipe there sends every prompt as cleartext HTTP to
	// api.anthropic.com instead of through the pool (PATCHES §36).
	if claudeDir, dirErr := defaultClaudeConfigDir(); dirErr != nil {
		checks = append(checks, doctorCheck{"warn", "Claude settings", fmt.Sprintf("%v; the socket-recipe check did not run", dirErr)})
	} else {
		checks = append(checks, claudeSettingsDoctorCheck(ctx, filepath.Join(claudeDir, "settings.json"), codexProxyRootURL(local)))
	}

	failed := false
	for _, check := range checks {
		fmt.Fprintf(out, "%s  %-20s %s\n", doctorMark(check.status), check.title, check.detail)
		if check.status == "fail" {
			failed = true
		}
	}
	if failed {
		return errors.New("doctor found a blocking problem")
	}
	return nil
}

// accountsDoctorCheck counts what this machine can serve anybody with. One login of any provider is a pool.
func accountsDoctorCheck(ctx context.Context) doctorCheck {
	clients, others, err := findClients(ctx, serverHere(ctx))
	if err != nil {
		return doctorCheck{"fail", "accounts", err.Error()}
	}
	var said []string
	for _, c := range clients {
		if c.accounts > 0 {
			said = append(said, fmt.Sprintf("%d for %s", c.accounts, c.name))
		}
	}
	for _, provider := range slices.Sorted(maps.Keys(others)) {
		said = append(said, fmt.Sprintf("%d for %s", others[provider], provider))
	}
	if len(said) == 0 {
		return doctorCheck{"fail", "accounts", fmt.Sprintf("none stored; run '%s setup'", programBase())}
	}
	return doctorCheck{"ok", "accounts", strings.Join(said, ", ")}
}

// remoteAccountImportChecks runs the same preflight `sr add` runs, so doctor
// reports a server that cannot accept accounts before someone discovers it
// halfway through an OAuth login. Both sides can drift: the client entry can
// lack a credential, and the server can be configured without one.
func remoteAccountImportChecks(
	ctx context.Context,
	store accounts.CodexStore,
	client *http.Client,
) []doctorCheck {
	runner := srRunner{store: store, client: client, out: io.Discard, errOut: io.Discard}
	server, ok, err := runner.selectedRemoteServer()
	if err != nil {
		return []doctorCheck{{"warn", "server account import", err.Error()}}
	}
	if !ok {
		return nil
	}
	if err := runner.ensureServerAccountImportAvailable(ctx, server); err != nil {
		return []doctorCheck{{"fail", "server account import", err.Error()}}
	}
	return []doctorCheck{{"ok", "server account import", server.Name}}
}

func doctorMark(status string) string {
	switch status {
	case "ok":
		return "ok  "
	case "warn":
		return "warn"
	default:
		return "FAIL"
	}
}

// programBase is the invoked binary name, so help text matches how the user
// actually called it (sr, cx or subrouter).
func programBase() string {
	base := filepath.Base(os.Args[0])
	if strings.TrimSpace(base) == "" || base == "." {
		return "sr"
	}
	return base
}

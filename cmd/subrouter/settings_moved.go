package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/proxy"
)

// Until December 2026 the settings stood in the service's flags and environment, in cloud.json and in files beside it, and the last
// release and upstream's program still write them there. A machine without config.json gets one from them, once, from whoever comes
// first: serve, a supervisor, an installer or sr config (oldPlaces.begin). After that nobody goes by them, and they stay as they were,
// so the build before finds all of it again.

// movedTo is what each of them is called in config.json, or whose row it is in access-tokens.json.
var movedTo = map[string]string{
	"--addr": "listen", "--public-addr": "public_listen", "--public-admin": "public_admin", "SUBROUTER_PUBLIC_ADMIN": "public_admin",
	"--unix-socket": "claude_socket", "SUBROUTER_CLAUDE_SOCKET": "claude_socket",
	"--tailscale-auth-users": "tailscale_access.users", "--tailscale-auth-tags": "tailscale_access.tags",
	"SUBROUTER_PROXY_TOKEN": "token", "SUBROUTER_PROXY_TOKEN_FILE": "token", "cloud.json": "token",
	"--admin-token": sharedAdmin, "SUBROUTER_ADMIN_TOKEN": sharedAdmin, "SUBROUTER_ADMIN_TOKEN_FILE": sharedAdmin,
	"--account-import-token": sharedImport, "SUBROUTER_ACCOUNT_IMPORT_TOKEN": sharedImport, "SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE": sharedImport,
	"SUBROUTER_IDENTITY_ACCOUNT": "identity", "SUBROUTER_CLAUDE_CODE_VERSION": "claude_code_version", "SUBROUTER_LOG_LEVEL": "log_level",
	"SUBROUTER_AUTO_RESET": "claim_resets", "SUBROUTER_SELF_START_WEEK": "start_codex_weeks", "GOMEMLIMIT": "memory",
	serversFile: "boxes", oldSessions: "sessions.json",
}

// A secret that several callers had becomes an access token with a name, an end and the right that it had.
const (
	sharedProxy, sharedAdmin, sharedImport = "shared-proxy", "shared-admin", "shared-import"

	serversFile = "codex/servers.json"
	oldSessions = "~/.subrouter/sessions.json"
)

const (
	asABox    = "another machine is a box now: sr box add"
	noGoogle  = "Google allows this login in its own program alone: sr naked agy"
	fixedNow  = "it goes as it did by default, and nothing sets it any more"
	theirWait = "how long a turn waits for a busy provider, and when it goes to another account, is no setting any more"
	itsTrial  = "a new build is on trial with all turns, and the one before comes back by itself"
)

// movedAway is what a person does about the others.
var movedAway = map[string]string{
	"--tailscale-auth":      "it let every machine of the tailnet command this one, and has to name somebody now: sr config set tailscale_access.users <login>",
	"SUBROUTER_REMOTE_POOL": asABox, "SUBROUTER_REMOTE_POOLS_FILE": asABox, "SUBROUTER_PEER_TAILNET": asABox, "SUBROUTER_SHARED_CLIENTS": asABox, "peers.json": asABox,
	"SUBROUTER_RESERVED_ACCOUNTS": "sr config set accounts.<name>.keep <share>", "SUBROUTER_PIN_ONLY_ACCOUNTS": "sr config set accounts.<name>.pinned_only true",
}

// goneSince is what holds in the place of those that nothing sets any more. Nobody has to do anything about them.
var goneSince = map[string]string{
	"admission.json": "sr config shows how many turns run at once on an account",
	// Upstream's.
	"--reset-credit-interval": fixedNow, "SUBROUTER_FABLE_CACHE_1H_OFF": fixedNow,
	"--min-new-session-headroom": "each new chat goes where most of a week would be lost",
	"--antigravity-upstream":     noGoogle, "--antigravity-local-credential": noGoogle, "SUBROUTER_ANTIGRAVITY_CLIENT_ID": noGoogle, "SUBROUTER_ANTIGRAVITY_CLIENT_SECRET": noGoogle,
	"--local-data-socket": "commands go over control.sock in the state folder",
	"--release-state":     itsTrial, "SUBROUTER_RELEASE_STATE": itsTrial,
	"--upgrade-inhibit-file":            "no update comes by itself, so no file holds one back",
	"SUBROUTER_SHADOW_HEALTH_KEY_FILE":  itsTrial,
	"SUBROUTER_HOST_ID":                 "a login lies on one machine alone, and no name claims it",
	"SUBROUTER_CODEX_OVERLOAD_FAILOVER": theirWait, "SUBROUTER_CODEX_OVERLOAD_FAILOVER_MAX_INPUT": theirWait, "SUBROUTER_CODEX_OVERLOAD_MARK_TTL": theirWait, "SUBROUTER_CODEX_OVERLOAD_MAX_ACCOUNTS": theirWait,
	"SUBROUTER_CODEX_CAPACITY_RETRY_MAX_WAIT": theirWait, "SUBROUTER_CODEX_CAPACITY_RETRY_INTERVAL": theirWait,
	"SUBROUTER_CLAUDE_OVERLOAD_REROUTE": theirWait, "SUBROUTER_CLAUDE_OVERLOAD_MAX_WAIT": theirWait, "SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL": theirWait,
}

// isMoved reports a flag or a variable of a service that a build of now does not read, since config.json has its setting or nothing has.
// A server of tenants goes on reading its tokens there.
func (o oldPlaces) isMoved(name string) bool {
	return wasSetting(name) && !(o.tenants() && isToken(name))
}

func wasSetting(name string) bool {
	return movedTo[name]+movedAway[name]+goneSince[name] != "" || name == "SUBROUTER_TAILSCALE_AUTH"
}

func isToken(name string) bool { return strings.Contains(strings.ToLower(name), "token") }

// oldPlaces is where a daemon had its settings: the flags that it is started with, its environment, and the files beside it.
type oldPlaces struct {
	flags, env            map[string]string
	words                 []string // what a service has serve start with
	stateDir, cloudConfig string
	unread                string // a file of the service that nobody can read
}

// say is each of them that still says something, by its name.
func (o oldPlaces) say() map[string]string {
	says := map[string]string{}
	for _, name := range slices.Concat(slices.Collect(maps.Keys(movedTo)), slices.Collect(maps.Keys(movedAway)), slices.Collect(maps.Keys(goneSince))) {
		value := o.env[name]
		if flag, isFlag := strings.CutPrefix(name, "--"); isFlag {
			value = o.flags[flag]
		}
		if value = strings.TrimSpace(value); value != "" {
			says[name] = value
		}
	}
	if says["--addr"] == config.DefaultListen {
		delete(says, "--addr")
	}
	delete(says, "--tailscale-auth")
	if !o.overTailscale() {
		delete(says, "--tailscale-auth-users")
		delete(says, "--tailscale-auth-tags")
	} else if says["--tailscale-auth-users"]+says["--tailscale-auth-tags"] == "" {
		says["--tailscale-auth"] = "for everybody"
	}
	if name := "--antigravity-local-credential"; says[name] == "true" || says[name] == "false" {
		delete(says, name)
	}
	if o.tenants() { // it has its tokens there (readSecrets)
		maps.DeleteFunc(says, func(name, _ string) bool { return isToken(name) })
	}
	if cloud, err := broker.LoadConfigRaw(o.cloudConfig); err == nil {
		cloud.CredentialSource = broker.CredentialSource(cmp.Or(o.flags["cloud-credential-source"], string(cloud.CredentialSource)))
		if cloud.EffectiveCredentialSource() == broker.CredentialSourceLocal || cloud.TeamModeReady() { // else it stood there and nobody was asked for it
			says["cloud.json"] = cloud.LocalProxyToken
		}
		if says["cloud.json"] == "" {
			delete(says, "cloud.json")
		}
	}
	for _, name := range []string{"admission.json", "peers.json", serversFile} {
		if exists(filepath.Join(o.stateDir, name)) {
			says[name] = filepath.Join(o.stateDir, name)
		}
	}
	// Until December 2026 the chats' places stood there whatever the state folder was, unless --sessions said otherwise.
	if home, err := os.UserHomeDir(); err == nil && o.env["SUBROUTER_STATE_DIR"] != "" && o.sessions() == filepath.Join(o.stateDir, "sessions.json") {
		if old := filepath.Join(home, ".subrouter", "sessions.json"); exists(old) && !exists(o.sessions()) {
			says[oldSessions] = old
		}
	}
	return says
}

// overTailscale reports a daemon that knew its administrators by their Tailscale identity.
func (o oldPlaces) overTailscale() bool {
	return truthy(cmp.Or(o.flags["tailscale-auth"], o.env["SUBROUTER_TAILSCALE_AUTH"]))
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// sessions is the file of the chats' places. The access tokens lie beside it.
func (o oldPlaces) sessions() string {
	return cmp.Or(o.flags["sessions"], filepath.Join(o.stateDir, "sessions.json"))
}

func (o oldPlaces) tokens() accesstoken.Store {
	return accesstoken.Store{Path: accesstoken.PathIn(filepath.Dir(o.sessions()))}
}

// tenants reports a server that others have their own accounts on.
func (o oldPlaces) tenants() bool { return truthy(o.flags["multi-tenant"]) }

// begun is what became of the settings from before, as it stays beside config.json for sr status and sr config.
type begun struct {
	At    time.Time `json:"at"`
	Taken []string  `json:"taken,omitempty"`     // each setting and its place
	Left  []string  `json:"not_taken,omitempty"` // what a person has to look at, a sentence each
	Gone  []string  `json:"gone,omitempty"`      // what has nothing to do any more
	Until string    `json:"until,omitempty"`     // the day on which its tokens end
	rows  []accesstoken.Token
}

func (b *begun) has(role accesstoken.Role) bool {
	return slices.ContainsFunc(b.rows, func(row accesstoken.Token) bool { return row.Role == role })
}

const begunFile = "config.begun.json"

var errBegun = errors.New("somebody else began it")

// silent reports a machine that has the file already, or whose old places say nothing.
func (o oldPlaces) silent() bool {
	return config.Exists(o.stateDir) || len(o.say()) == 0 && o.unread == ""
}

// into puts what the old places say into settings, and writes nothing.
func (o oldPlaces) into(settings *config.Settings) (b begun) {
	b.At = time.Now().UTC()
	says := o.say()
	names := slices.Sorted(maps.Keys(says))
	isAddress := func(name string) bool { return movedTo[name] == "listen" || movedTo[name] == "public_listen" }
	for _, addresses := range []bool{false, true} { // last, since the tokens decide who may reach them
		for _, name := range names {
			if isAddress(name) != addresses {
				continue
			}
			if gone := goneSince[name]; gone != "" {
				b.Gone = append(b.Gone, name+" ("+gone+")")
			} else if movedTo[name] == "" {
				b.Left = append(b.Left, name+": "+movedAway[name])
			} else if err := o.take(settings, &b, name, movedTo[name], says[name]); err != nil {
				b.Left = append(b.Left, fmt.Sprintf("%s: %v", name, err))
			} else {
				b.Taken = append(b.Taken, movedTo[name]+" from "+name)
			}
		}
	}
	// Who used one secret for several of them has all its rights in an administrator's. Of two rows with one secret the first stays (Keep).
	slices.SortStableFunc(b.rows, func(one, other accesstoken.Token) int {
		rank := []accesstoken.Role{accesstoken.RoleAdmin, accesstoken.RoleMembership, accesstoken.RoleImport}
		return cmp.Compare(slices.Index(rank, one.Role), slices.Index(rank, other.Role))
	})
	return b
}

// begin writes a first config.json from what the old places say (into), where they say something and there is none. The tokens and the
// chats' places come first: whoever finds the file asks the old places no more.
func (o oldPlaces) begin() (b begun, err error) {
	if o.silent() {
		return begun{}, nil
	}
	err = config.Change(o.stateDir, "", func(settings *config.Settings) error {
		if config.Exists(o.stateDir) {
			return errBegun
		}
		if b = o.into(settings); len(b.rows) > 0 {
			if err := os.MkdirAll(filepath.Dir(o.sessions()), 0o700); err != nil {
				return err
			}
			if err := o.tokens().Keep(b.rows); err != nil {
				return err
			}
		}
		if from := o.say()[oldSessions]; from != "" {
			for _, name := range []string{"sessions.json", "token-usage.jsonl", "azure-codex-pins.json"} {
				body, err := os.ReadFile(filepath.Join(filepath.Dir(from), name))
				if err == nil {
					err = fsutil.WriteFileAtomic(filepath.Join(filepath.Dir(o.sessions()), name), body, 0o600)
				}
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
		}
		return nil
	})
	if errors.Is(err, errBegun) {
		return begun{}, nil
	}
	if err == nil { // last, so that whatever changes the settings or the tokens is newer (begunIn). Without it the log alone has the words
		body, _ := json.MarshalIndent(b, "", "  ")
		_ = fsutil.WriteFileAtomic(filepath.Join(o.stateDir, begunFile), append(body, '\n'), 0o600)
	}
	b.Left = append(b.Left, upstreamsUpdaters()...) // no setting, so it is said here and by sr doctor, and not kept for a week
	return b, err
}

// upstreamsUpdaters says of each job that upstream's scripts left here to bring its releases, a Mac's daily one and a server's timer, how
// a person stops it. This program ends none by itself.
func upstreamsUpdaters() (said []string) {
	const agent, timer = "ai.manaflow.subrouter-cli-autoupdate", "subrouter-autoupdate.timer"
	home, _ := os.UserHomeDir()
	for _, job := range [][3]string{
		{agent, launchAgentPath(home, agent), "launchctl bootout gui/$(id -u)/" + agent + "; rm ~/Library/LaunchAgents/" + agent + ".plist"},
		{timer, filepath.Join(systemdEtcDir, "systemd", "system", "timers.target.wants", timer), "sudo systemctl disable --now " + timer},
	} {
		if exists(job[1]) {
			said = append(said, fmt.Sprintf("Upstream's updater runs here (%s), and puts upstream's program in the place of this one once there is a newer release of that. To stop it: %s", job[0], job[2]))
		}
	}
	return said
}

// take puts one of them into settings, or into the rows. An error says no value, since that may be a token.
func (o oldPlaces) take(settings *config.Settings, b *begun, name, key, value string) error {
	role := map[string]accesstoken.Role{"token": accesstoken.RoleMembership, sharedAdmin: accesstoken.RoleAdmin, sharedImport: accesstoken.RoleImport}[key]
	if strings.HasSuffix(name, "_FILE") {
		secret, err := readSecretFile(value, name)
		if err != nil { // what it closed stays closed
			b.rows = append(b.rows, o.nobody(b.At, role))
			if key != "token" {
				return fmt.Errorf("%w. In its place: subrouter token mint <name> --role %s", err, role)
			}
			settings.Token = config.Secret(rand.Text())
			return fmt.Errorf("%w. Until it is here, whoever shows it is refused: sr config set token --from <file>", err)
		}
		value = secret
	}
	if role != "" { // config.json's token is asked of this machine's programs alone, and others showed it too
		name := key
		if key == "token" {
			name = sharedProxy
		}
		row := o.tokens().Shared(name, role, value, b.At.Add(defaultTokenExpiry))
		b.rows, b.Until = append(b.rows, row), row.ExpiresAt.Local().Format("Jan 2")
	}
	switch key {
	case sharedAdmin, sharedImport:
		return nil
	case "boxes":
		var left []string
		settings.Boxes, left = boxesFrom(value)
		b.Left = append(b.Left, left...)
		return nil
	case "sessions.json": // begin copies it
		return nil
	case "public_admin", "claim_resets", "start_codex_weeks": // a word such as shadow was no yes
		value = fmt.Sprint(truthy(value))
	}
	next := *settings
	if err := config.Set(&next, key, &value); err != nil {
		return err
	}
	switch key {
	case "listen":
		o.forOthers(b, name, value)
	case "public_listen":
		if err := reachable(filepath.Dir(o.sessions()), *settings, next); err != nil && !b.has(accesstoken.RoleMembership) {
			return fmt.Errorf("%s stays closed. %w. Then: sr config set %s %[1]s", value, err, key)
		}
	}
	*settings = next
	return nil
}

// nobody is a row that was never good. It says that there was a token of that role, so that nobody gets in for the lack of one.
func (o oldPlaces) nobody(at time.Time, role accesstoken.Role) accesstoken.Token {
	row := o.tokens().Shared("nobody", role, rand.Text(), at)
	row.Revoked, row.RevokedAt = true, &at
	return row
}

// forOthers says what an address that other machines reach asks of them now. Upstream gave turns there to everybody unless there was a
// token for them, and without an administrator's token commands too. Here they show one, and commands are closed (administrationIsOpen).
func (o oldPlaces) forOthers(b *begun, name, address string) {
	if !bindAddrRequiresAdminToken(address) || o.tenants() {
		return
	}
	known := accesstoken.NewChecker(o.tokens().Path, nil)
	if !b.has(accesstoken.RoleAdmin) && !b.has(accesstoken.RoleImport) && !known.EverHadAdmin() {
		b.rows = append(b.rows, o.nobody(b.At, accesstoken.RoleAdmin))
		if !o.overTailscale() { // that mechanism let in whom it knew alone
			b.Left = append(b.Left, name+": whoever reached "+address+" could command this daemon, and nobody can now. For an administrator on another machine: subrouter token mint <name> --role admin")
		}
	}
	if counts, _ := known.Summary(); !b.has(accesstoken.RoleMembership) && counts.Active == 0 && !truthy(o.flags["allow-unauthenticated-proxy"]) {
		b.Left = append(b.Left, name+": whoever reached "+address+" was served, and a caller from another machine shows a token now. For each: subrouter token mint <name> --role membership. To serve everybody there as before: --allow-unauthenticated-proxy")
	}
}

// boxesFrom are the servers that sr had on a list of its own. A command goes to one as to a box. For its turns a box needs a token of
// this machine, which nobody had to have before.
func boxesFrom(path string) (boxes []config.Box, left []string) {
	var list struct {
		Servers []struct{ Name, URL, AdminToken, AccountImportToken, TenantKey, SSHHost string }
		Default string
	}
	body, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(body, &list) != nil { // the decoder's words can quote a token
		return nil, []string{serversFile + " cannot be read, so no box was made of what stands there: sr box add"}
	}
	for _, server := range list.Servers {
		address := codexProxyRootURL(server.URL)
		if strings.TrimSpace(server.URL) == "" || isLocalServerName(server.Name) {
			continue
		}
		is := fmt.Sprintf("%s: %s (%s)", serversFile, server.Name, redactedURL(address))
		if server.TenantKey != "" {
			left = append(left, is+" is a tenant's place on somebody's server, and no box. Codex and Claude Code are pointed at it themselves: README, Multi-tenant mode")
			continue
		}
		box := config.Box{Name: server.Name, Address: address, AdminToken: config.Secret(cmp.Or(strings.TrimSpace(server.AdminToken), strings.TrimSpace(server.AccountImportToken))), SSH: server.SSHHost}
		with := config.Default()
		if with.Boxes = append(slices.Clone(boxes), box); len(config.Check(with)) > 0 {
			left = append(left, is+" is no box yet: "+strings.Join(config.Check(with), "; ")+". On Tailscale by its number: sr box add "+server.Name+" --address http://<100.x.y.z:port>")
			continue
		}
		boxes = append(boxes, box)
		if strings.EqualFold(server.Name, list.Default) {
			left = append(left, is+" served sr codex and sr claude here, and this machine's own daemon does now. It uses that one's accounts too once it has a token there: subrouter token mint <this machine> --role peer, there, and then sr box add "+server.Name+" --token-file <file|->")
		}
	}
	return boxes, left
}

// beginSaying is begin for a daemon, which has its log to say it in, and whether it began the file.
func (o oldPlaces) beginSaying() bool {
	b, err := o.begin()
	if err != nil {
		slog.Error("config.json cannot be written, so this start goes without the settings from before", "do", "mend that, and restart the daemon", "error", err)
	}
	if b.At.IsZero() || err != nil {
		return false
	}
	level, words := slog.LevelInfo, []any{"taken", strings.Join(b.Taken, ", ")}
	if b.Until != "" {
		words = append(words, "its tokens end", b.Until)
	}
	if len(b.Gone) > 0 {
		words = append(words, "gone", strings.Join(b.Gone, ", "))
	}
	if len(b.Left) > 0 {
		level, words = slog.LevelWarn, append(words, "to do", strings.Join(b.Left, "; "))
	}
	slog.Log(context.Background(), level, "config.json is begun with the settings from before", words...)
	return true
}

// beginTelling is begin for a command, which a person reads. A daemon that starts has its environment, and a command only the file that
// it comes from: where nobody can read that, a first config.json would keep the daemon from ever looking there.
func (o oldPlaces) beginTelling(out io.Writer) error {
	if o.unread != "" && !config.Exists(o.stateDir) {
		return fmt.Errorf("%s cannot be read, and the daemon's settings stand there. Nothing was changed: start the daemon first, which takes them over, or do this as root", o.unread)
	}
	b, err := o.begin()
	if len(b.Taken) > 0 {
		fmt.Fprintf(out, "%s has these settings of before now: %s\n", config.PathIn(o.stateDir), strings.Join(b.Taken, ", "))
	}
	tellLeft(out, b.Left)
	return err
}

// tellLeft is read by a script too: a deploy to a laptop refuses a build that would leave its boxes behind (laptop-deploy-lib.sh, not_moved).
func tellLeft(out io.Writer, left []string) {
	for _, one := range left {
		fmt.Fprintln(out, "To do: "+one)
	}
}

// begunIn is what became of the settings from before, for a week. Somebody who has changed the settings or the tokens since has acted.
func begunIn(stateDir, tokens string) *proxy.Begun {
	var b begun
	path := filepath.Join(stateDir, begunFile)
	body, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(body, &b) != nil || time.Since(b.At) > 7*24*time.Hour {
		return nil
	}
	acted := slices.ContainsFunc([]string{config.PathIn(stateDir), tokens}, func(changed string) bool {
		since, err := os.Stat(path)
		last, errLast := os.Stat(changed)
		return err == nil && errLast == nil && last.ModTime().After(since.ModTime())
	})
	return &proxy.Begun{At: b.At, Taken: b.Taken, Left: b.Left, Gone: b.Gone, Until: b.Until, Acted: acted}
}

// flagWord is a flag as a command line has it.
type flagWord struct {
	name, value string
	words       []string // one, or two where the value stands behind it
}

// splitWords reads a command line for a parser that knows some of its flags. A build has other flags than the one before it, and a
// service file goes on naming those of the build that wrote it. The parser would end at the first that it does not know, and stop
// reading at the first word that belongs to none, so those are taken out: each unknown flag with what stands behind it.
func splitWords(words []string, parser *flag.FlagSet) (known []flagWord, unknown map[string]string) {
	unknown = map[string]string{}
	before := "the command"
	for len(words) > 0 {
		word := words[0]
		words = words[1:]
		if word == "--" {
			continue
		}
		if !strings.HasPrefix(word, "-") {
			unknown["a word behind "+before] = "" // what it is may be a secret
			continue
		}
		name, value, joined := strings.Cut(strings.TrimLeft(word, "-"), "=")
		one, its := flagWord{name, value, []string{word}}, parser.Lookup(name)
		before = "--" + name
		if !joined {
			one.value = "true"
			alone := its == nil && (len(words) == 0 || strings.HasPrefix(words[0], "-")) || name == "h" || name == "help"
			if its != nil {
				toggle, is := its.Value.(interface{ IsBoolFlag() bool })
				alone = is && toggle.IsBoolFlag()
			}
			if !alone && len(words) > 0 {
				one.value, one.words, words = words[0], append(one.words, words[0]), words[1:]
			}
		}
		if its != nil || name == "h" || name == "help" {
			known = append(known, one)
		} else {
			unknown[before] = one.value
		}
	}
	return known, unknown
}

// flagsIn is the flags of a command line, each with what stands behind it, or true.
func flagsIn(words []string) map[string]string {
	flags := map[string]string{}
	_, all := splitWords(words, flag.NewFlagSet("", flag.ContinueOnError))
	for word, value := range all {
		if name, isFlag := strings.CutPrefix(word, "--"); isFlag {
			flags[name] = value
		}
	}
	return flags
}

// servesWith is the part of a service's command line that serve gets, itself or through a supervisor.
func servesWith(words []string) []string {
	for _, begins := range []string{"--", "serve"} {
		if i := slices.Index(words, begins); i >= 0 {
			return words[i+1:]
		}
	}
	return nil
}

// notKnown names what stands on this daemon's command line and is neither a flag of this build nor a setting from before.
func (w *worker) notKnown() (words []string) {
	for word := range w.unknown {
		if !wasSetting(word) {
			words = append(words, word)
		}
	}
	slices.Sort(words)
	return words
}

// ownPlaces are those of the daemon that starts here.
func (w *worker) ownPlaces(stateDir string) oldPlaces {
	own := oldPlaces{flags: maps.Clone(w.given), env: environment(), stateDir: stateDir, cloudConfig: *w.cloudConfigPath}
	for word, value := range w.unknown {
		if name, isFlag := strings.CutPrefix(word, "--"); isFlag {
			own.flags[name] = value
		}
	}
	own.flags["sessions"] = *w.sessionPath
	if w.handed != nil {
		delete(own.flags, "addr") // the supervisor's own line to it
	} else if w.supervised {
		own.flags["addr"] = w.opened.listen // its own is a socket of the supervisor's
		delete(own.env, claudeSocketEnv)    // and this is the supervisor's (claudeSocketEnv)
	}
	return own
}

func environment() map[string]string {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		env[name] = value
	}
	return env
}

// placesIn are those of the daemon that has its files in stateDir: its service's, if one of this machine's does.
func placesIn(stateDir string) oldPlaces {
	for _, s := range servicesHere() {
		if places := s.places(); filepath.Clean(places.stateDir) == filepath.Clean(stateDir) {
			return places
		}
	}
	return oldPlaces{stateDir: stateDir}
}

// besideTheFile is what the service still says against the file and a person has to hear of: an address that stays open, and
// claims that somebody turned off, or on, where nobody reads it any more. A claim cannot be taken back.
func (w *worker) besideTheFile(file config.Settings) (problems []string) {
	if w.publicHanded && w.opened.public != file.PublicListen {
		problems = append(problems, "public_listen does not say "+w.opened.public+", and that address is served all the same, since the service opens it (--public-addr). Take it out there to close it")
	}
	if raw := strings.TrimSpace(os.Getenv("SUBROUTER_AUTO_RESET")); raw != "" && (raw == "1") != w.claimsResets(file) {
		problems = append(problems, fmt.Sprintf("claim_resets counts, which is %t: SUBROUTER_AUTO_RESET says something else, and nobody reads it any more", w.claimsResets(file)))
	}
	return problems
}

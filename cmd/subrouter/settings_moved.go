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
	"net/url"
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
	"SUBROUTER_AUTO_RESET": "claim_resets", "SUBROUTER_SELF_START_WEEK": "start_codex_weeks", "SUBROUTER_FABLE_RESERVATION": "spare_scarce_models", "GOMEMLIMIT": "memory",
	"SUBROUTER_RESERVED_ACCOUNTS": "accounts.<name>.keep", "SUBROUTER_PIN_ONLY_ACCOUNTS": "accounts.<name>.pinned_only", "SUBROUTER_IDENTITY_ONLY": "accounts.<name>.pinned_only",
	admissionFile: "turns_per_account", "SUBROUTER_REMOTE_POOLS_FILE": "boxes", "SUBROUTER_REMOTE_POOL": "boxes", serversFile: "boxes", oldSessions: "sessions.json",
	"SUBROUTER_CODEX_OVERLOAD_FAILOVER": "codex_moves_at_capacity", "SUBROUTER_CODEX_OVERLOAD_FAILOVER_MAX_INPUT": "capacity_keeps_over",
	"SUBROUTER_CODEX_OVERLOAD_MAX_ACCOUNTS": "capacity_accounts", "SUBROUTER_CODEX_OVERLOAD_MARK_TTL": "capacity_mark",
	"SUBROUTER_CODEX_CAPACITY_RETRY_MAX_WAIT": "capacity_wait", "SUBROUTER_CODEX_CAPACITY_RETRY_INTERVAL": "capacity_pause",
	"SUBROUTER_CODEX_CAPACITY_RETRY": "capacity_pause", "SUBROUTER_CODEX_CAPACITY_RETRY_BUDGET": "capacity_wait",
	"SUBROUTER_CLAUDE_OVERLOAD_MAX_WAIT": "overload_wait", "SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL": "overload_pause",
	"SUBROUTER_CODEX_CAPACITY_RETRY_HEADER": "clients_choose_waits", "SUBROUTER_CLAUDE_OVERLOAD_RETRY_HEADER": "clients_choose_waits",
	"SUBROUTER_HOST_ID":            "host_id",
	"SUBROUTER_FABLE_CACHE_1H_OFF": "bedrock_hour_cache", "SUBROUTER_CODEX_SHARED_DAEMON": "codex_shared_daemon", "SUBROUTER_CODEX_CHATGPT_AUTH": "codex_chatgpt_auth",
}

// A secret that several callers had becomes an access token with a name, an end and the right that it had.
const (
	sharedProxy, sharedAdmin, sharedImport = "shared-proxy", "shared-admin", "shared-import"

	admissionFile = "admission.json"
	serversFile   = "codex/servers.json"
	oldSessions   = "~/.subrouter/sessions.json"
)

const (
	asABox    = "another machine is a box now: sr box add"
	noGoogle  = "Google allows this login in its own program alone: sr naked agy"
	fixedNow  = "it goes as it did by default, and nothing sets it any more"
	noAnswer  = "how long a turn waits for a provider or a box that does not answer is no setting any more"
	useResets = "sr config set claim_resets true has the daemon use saved resets by itself, Claude's too"
	itsTrial  = "a new build is on trial with all turns, and the one before comes back by itself"
)

// movedAway is what a person does about the others.
var movedAway = map[string]string{
	"--tailscale-auth":                      "it let every machine of the tailnet command this one, and has to name somebody now: sr config set tailscale_access.users <login>",
	"SUBROUTER_SHARED_CLIENTS":              asABox,
	"SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET": useResets,
	"SUBROUTER_AUTO_RESET_NEAR_EMPTY":       "sr config set claim_under <share> says how much of a limit may be left when a saved reset is used, 0.2 at most",
	"SUBROUTER_PACED_ALLOWANCE":             "sr config set most_chats_per_account <number>", "SUBROUTER_PACED_SESSION_CEILING": "sr config set most_chats_per_account <number>",
}

// goneSince is what holds in the place of those that nothing sets any more. Nobody has to do anything about them.
var goneSince = map[string]string{
	"SUBROUTER_ALLOW_LOOPBACK_PROXY": "no program on this machine is asked for a token",
	"SUBROUTER_HOLD_DEADLINE":        noAnswer, "--hold-deadline": noAnswer, "SUBROUTER_HOLD_MAX_REQUESTS": noAnswer, "--hold-max-requests": noAnswer, "SUBROUTER_HOLD_MAX_BYTES": noAnswer, "--hold-max-bytes": noAnswer,
	"SUBROUTER_PEER_DOWN_GRACE": noAnswer, "SUBROUTER_OUTAGE_SPILL_RATE": noAnswer, "SUBROUTER_OUTAGE_SPILL_BURST": noAnswer, "SUBROUTER_STICKY_DNS_MAX_AGE": noAnswer, "SUBROUTER_CLIENT_RETRY_AFTER_MAX": noAnswer,
	"SUBROUTER_STRANDED_GIVE_UP": "chat_stays_warm says how long a chat waits for its account",
	"SUBROUTER_RESET_LOADING":    fixedNow, "SUBROUTER_AUTO_RESET_WORTH": fixedNow, "SUBROUTER_RESET_HOLD_PRIORITY": fixedNow, "SUBROUTER_READ_CODEX_RESET_EXPIRY": fixedNow, "SUBROUTER_USAGE_HISTORY": fixedNow,
	"SUBROUTER_FABLE_SPENT_PREFERENCE": fixedNow, "SUBROUTER_START_UNSTARTED_WEEK": fixedNow, "SUBROUTER_SELF_START_MODEL": fixedNow, "SUBROUTER_PACE_WASTE_THRESHOLD": fixedNow,
	"SUBROUTER_RELEASE_RESERVE_FINAL_DAY": fixedNow, "SUBROUTER_ENDGAME_MEASURED_INPUTS": fixedNow,
	"--allow-unauthenticated-admin": "whoever commands this daemon from another machine shows a token",
	// Upstream's.
	"--reset-credit-interval":    fixedNow,
	"--min-new-session-headroom": "each new chat goes where most of a week would be lost",
	"--antigravity-upstream":     noGoogle, "--antigravity-local-credential": noGoogle, "SUBROUTER_ANTIGRAVITY_CLIENT_ID": noGoogle, "SUBROUTER_ANTIGRAVITY_CLIENT_SECRET": noGoogle,
	"--local-data-socket": "commands go over control.sock in the state folder",
	"--release-state":     itsTrial, "SUBROUTER_RELEASE_STATE": itsTrial,
	"SUBROUTER_NO_AUTO_UPDATE":          "no update comes by itself",
	"--upgrade-inhibit-file":            "no update comes by itself, so no file holds one back",
	"SUBROUTER_SHADOW_HEALTH_KEY_FILE":  itsTrial,
	"SUBROUTER_CLAUDE_OVERLOAD_REROUTE": "a turn stays at its account while Anthropic is overloaded, since every other one meets the same",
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
	if says["SUBROUTER_REMOTE_POOLS_FILE"] != "" {
		delete(says, "SUBROUTER_REMOTE_POOL")
	}
	if says["SUBROUTER_IDENTITY_ACCOUNT"] == "" || !truthy(says["SUBROUTER_IDENTITY_ONLY"]) {
		delete(says, "SUBROUTER_IDENTITY_ONLY")
	}
	if !truthy(says["SUBROUTER_ALLOW_LOOPBACK_PROXY"]) {
		delete(says, "SUBROUTER_ALLOW_LOOPBACK_PROXY")
	}
	const atFailover, nearEmpty = "SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET", "SUBROUTER_AUTO_RESET_NEAR_EMPTY"
	claims := truthy(says["SUBROUTER_AUTO_RESET"]) // which turned the other off
	if claims || !truthy(says[atFailover]) {
		delete(says, atFailover)
	}
	if !claims || says[nearEmpty] != "0" {
		delete(says, nearEmpty)
	}
	if truthy(says["SUBROUTER_PACED_ALLOWANCE"]) {
		delete(says, "SUBROUTER_PACED_ALLOWANCE")
	}
	for _, name := range []string{admissionFile, serversFile} {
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
			} else if keys, err := o.take(settings, &b, name, movedTo[name], says[name]); err != nil {
				b.Left = append(b.Left, fmt.Sprintf("%s: %v", name, err))
			} else {
				for _, key := range keys {
					b.Taken = append(b.Taken, key+" from "+name)
				}
			}
		}
	}
	// Who used one secret for several of them has all its rights in an administrator's. Of two rows with one secret the first stays (Keep).
	slices.SortStableFunc(b.rows, func(one, other accesstoken.Token) int {
		rank := []accesstoken.Role{accesstoken.RoleAdmin, accesstoken.RolePeer, accesstoken.RoleImport}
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

// otherAddress is what serve was told to open, "" for the usual one.
func (o oldPlaces) otherAddress() string {
	if o.flags["addr"] == config.DefaultListen {
		return ""
	}
	return o.flags["addr"]
}

// othersCome reports a daemon that other machines reach.
func (o oldPlaces) othersCome() bool {
	return bindAddrRequiresAdminToken(o.flags["addr"]) || o.flags["public-addr"] != ""
}

// keepGiven has the tokens that an installer is told count on a machine that has config.json, by the name and the right that each had in
// the environment file. One that is new there takes the place of the one before.
func (o oldPlaces) keepGiven(tokens map[string]string) error {
	settings, _, _, err := config.Load(o.stateDir)
	if err != nil || len(tokens) == 0 {
		return err
	}
	b, store := (oldPlaces{flags: o.flags, env: tokens, stateDir: o.stateDir}).into(&settings), o.tokens()
	known, err := store.List()
	if err != nil {
		return err
	}
	for _, row := range b.rows {
		if slices.ContainsFunc(known, func(t accesstoken.Token) bool { return t.Hash == row.Hash }) {
			continue
		}
		if slices.ContainsFunc(known, func(t accesstoken.Token) bool { return t.Name == row.Name && !t.Revoked }) {
			if _, err := store.Revoke(row.Name); err != nil {
				return err
			}
		}
		if err := store.Keep([]accesstoken.Token{row}); err != nil {
			return err
		}
	}
	if tokens["SUBROUTER_PROXY_TOKEN"] == "" {
		return nil
	}
	return config.Change(o.stateDir, "token", func(now *config.Settings) error { now.Token = settings.Token; return nil })
}

// take puts one of them into settings, or into the rows, and says what it is there. An error says no value, since that may be a token.
func (o oldPlaces) take(settings *config.Settings, b *begun, name, key, value string) (keys []string, err error) {
	// Who showed the shared token for turns named accounts with it and read the pool's meters, as a box's laptop does.
	role := map[string]accesstoken.Role{"token": accesstoken.RolePeer, sharedAdmin: accesstoken.RoleAdmin, sharedImport: accesstoken.RoleImport}[key]
	if strings.HasSuffix(name, "_FILE") && role != "" {
		secret, err := readSecretFile(value, name)
		if err != nil { // what it closed stays closed
			b.rows = append(b.rows, o.nobody(b.At, role))
			if key != "token" {
				return nil, fmt.Errorf("%w. In its place: subrouter token mint <name> --role %s", err, role)
			}
			settings.Token = config.Secret(rand.Text())
			return nil, fmt.Errorf("%w. Until it is here, whoever shows it is refused: sr config set token --from <file>", err)
		}
		value = secret
	}
	if role != "" && (key != "token" || o.othersCome()) { // config.json's token is asked of this machine's programs alone, and has no end
		name := key
		if key == "token" {
			name = sharedProxy
		}
		row := o.tokens().Shared(name, role, value, b.At.Add(defaultTokenExpiry))
		b.rows, b.Until = append(b.rows, row), row.ExpiresAt.Local().Format("Jan 2")
		keys = append(keys, name)
	}
	next := *settings
	next.Accounts = maps.Clone(settings.Accounts)
	set := func(key, value string) error {
		err := config.Set(&next, key, &value)
		if err == nil {
			keys = append(keys, key)
		}
		return err
	}
	switch key {
	case sharedAdmin, sharedImport:
		return keys, nil
	case "token":
		if truthy(o.env["SUBROUTER_ALLOW_LOOPBACK_PROXY"]) {
			return keys, nil
		}
		keys = nil
	case "boxes":
		boxes, shared := settings.Boxes, len(settings.SharedServers)
		b.Left = append(b.Left, o.boxesFrom(name, value, settings)...)
		if !slices.Equal(boxes, settings.Boxes) {
			keys = append(keys, key)
		}
		if len(settings.SharedServers) > shared {
			keys = append(keys, "shared_servers")
		}
		return keys, nil
	case "sessions.json": // begin copies it
		return []string{key}, nil
	case "public_admin", "claim_resets", "start_codex_weeks": // a word such as shadow was no yes
		value = fmt.Sprint(truthy(value))
	case "spare_scarce_models":
		value = map[bool]string{true: "on", false: "off"}[truthy(value)]
	case "turns_per_account":
		left, queues, err := turnsFrom(value, set)
		if err != nil {
			return nil, err
		}
		if *settings = next; left != "" {
			b.Left = append(b.Left, name+": "+left)
		}
		if queues {
			b.Gone = append(b.Gone, name+", its queues (how many turns wait for an account is no setting any more)")
		}
		return keys, nil
	case "accounts.<name>.keep", "accounts.<name>.pinned_only":
		var wrong []string
		if name == "SUBROUTER_IDENTITY_ONLY" {
			value = o.env["SUBROUTER_IDENTITY_ACCOUNT"]
		}
		for account := range strings.SplitSeq(value, ",") {
			account, share, given := strings.Cut(account, "=")
			if account = strings.TrimSpace(account); account == "" {
				continue
			}
			to := "true"
			if strings.HasSuffix(key, ".keep") {
				if to = "0.05"; given { // what was kept where nobody said how much
					to = strings.TrimSpace(share)
				}
			}
			if err := set(strings.Replace(key, "<name>", account, 1), to); err != nil {
				wrong = append(wrong, err.Error())
			}
		}
		*settings = next
		if len(wrong) > 0 {
			b.Left = append(b.Left, name+": "+strings.Join(wrong, "; ")+". sr config set "+key+" <value>")
		}
		return keys, nil
	case "codex_moves_at_capacity", "codex_shared_daemon", "codex_chatgpt_auth", "bedrock_hour_cache", "clients_choose_waits":
		value = map[bool]string{true: "on", false: "off"}[truthy(value) != strings.HasSuffix(name, "_OFF")]
	case "capacity_wait", "capacity_keeps_over", "overload_wait": // 0 was for no limit
		if at := slices.IndexFunc(config.Numbers, func(number config.Number) bool { return number.Key == key }); value == "0" || value == "0s" {
			value = fmt.Sprint(config.Numbers[at].High)
		}
	}
	if name == "SUBROUTER_CODEX_CAPACITY_RETRY" { // persist was a try each second, and any other word changed nothing
		if !strings.EqualFold(value, "persist") {
			return nil, nil
		}
		value = "1s"
	}
	if err := set(key, value); err != nil {
		return nil, err
	}
	switch key {
	case "listen":
		o.forOthers(b, name, value)
	case "public_listen":
		if err := reachable(filepath.Dir(o.sessions()), *settings, next); err != nil && !b.has(accesstoken.RolePeer) {
			return nil, fmt.Errorf("%s stays closed. %w. Then: sr config set %s %[1]s", value, err, key)
		}
	}
	*settings = next
	return keys, nil
}

// turnsFrom sets how many turns run at once by the file that said so until December 2026. A limit there rose by itself up to tune.max,
// 24 where nobody said another, unless tune.on was false. queues is a file that said how many wait, too.
func turnsFrom(path string, set func(key, value string) error) (left string, queues bool, err error) {
	var file struct {
		Queue      *int           `json:"queue"`
		Spill      *int           `json:"spill_queue"`
		Closed     *int           `json:"closed_queue"`
		Limit      int            `json:"limit"`
		PerModel   map[string]int `json:"per_model"`
		PerAccount map[string]int `json:"per_account"`
		Tune       struct {
			On  *bool `json:"on"`
			Max int   `json:"max"`
		} `json:"tune"`
	}
	body, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(body, &file) != nil {
		return "", false, errors.New("it cannot be read, so the usual number of turns runs at once on an account: sr config set turns_per_account <number>")
	}
	most := file.Limit
	if on := file.Tune.On; (on == nil || *on) && (file.Limit > 0 || file.Tune.Max > 0) {
		most = max(file.Limit, cmp.Or(file.Tune.Max, 24))
	}
	if most > 0 {
		if err := set("turns_per_account", fmt.Sprint(most)); err != nil {
			return "", false, err
		}
	}
	for _, account := range slices.Sorted(maps.Keys(file.PerAccount)) {
		if err := set("accounts."+strings.TrimSpace(account)+".turns", fmt.Sprint(file.PerAccount[account])); err != nil {
			return "", false, err
		}
	}
	if len(file.PerModel) > 0 {
		left = "no model has a number of its own any more: sr config set turns_per_account <number>, or accounts.<name>.turns"
	}
	return left, file.Queue != nil || file.Spill != nil || file.Closed != nil, nil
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
	if counts, _ := known.Summary(); !b.has(accesstoken.RolePeer) && counts.Active == 0 && !truthy(o.flags["allow-unauthenticated-proxy"]) {
		b.Left = append(b.Left, name+": whoever reached "+address+" was served, and a caller from another machine shows a token now. For each: subrouter token mint <name> --role membership. To serve everybody there as before: --allow-unauthenticated-proxy")
	}
}

// boxesFrom adds to boxes those of one of the old places: a file of peers, a single one, or the servers that sr had on a list of its own.
func (o oldPlaces) boxesFrom(name, value string, settings *config.Settings) (left []string) {
	if name == serversFile {
		return withServers(value, settings)
	}
	const again = ": sr box add <name> --address <https://host:port> --pin <sha256> --token-file <file|->"
	key, _ := os.ReadFile(filepath.Join(o.stateDir, "codex", "remote.key"))
	if len(strings.TrimSpace(string(key))) < 16 {
		return []string{name + " was not used, for want of codex/remote.key, and is not now. To use such a box" + again}
	}
	type peer struct{ Name, URL, Token, Fingerprint, Allow string }
	peers := []peer{{"", value, o.env["SUBROUTER_REMOTE_POOL_TOKEN"], o.env["SUBROUTER_REMOTE_POOL_FINGERPRINT"], o.env["SUBROUTER_REMOTE_POOL_ALLOW"]}}
	if name == "SUBROUTER_REMOTE_POOLS_FILE" {
		var file struct{ Peers []peer }
		body, err := os.ReadFile(value)
		if err != nil || json.Unmarshal(body, &file) != nil { // the decoder's words can quote a token
			return []string{name + " names a file that cannot be read, so no turn goes to its boxes" + again}
		}
		peers = file.Peers
	}
	for _, one := range peers {
		box := config.Box{Name: one.Name, Address: codexProxyRootURL(one.URL), Pin: strings.ToLower(strings.TrimSpace(one.Fingerprint)), Token: config.Secret(strings.TrimSpace(one.Token))}
		near := box.Name
		if at, err := url.Parse(box.Address); box.Name == "" && err == nil {
			box.Name, near = at.Hostname(), at.Host
		}
		for entry := range strings.SplitSeq(o.env["SUBROUTER_PEER_TAILNET"], ",") {
			if to, ip, _ := strings.Cut(entry, "="); strings.EqualFold(strings.TrimSpace(to), near) {
				box.Near = strings.TrimSpace(ip)
			}
		}
		with := config.Default()
		with.Boxes = append(slices.Clone(settings.Boxes), box)
		problems := config.Check(with)
		switch allow := strings.TrimSpace(one.Allow); {
		case allow != "" && allow != "*":
			left = append(left, fmt.Sprintf("%s: %s was for callers from %s alone, and every caller of this daemon would use it now. If that is right%s", name, box.Name, allow, again))
		case box.Token == "":
			left = append(left, fmt.Sprintf("%s: %s has no token there, and gets no turn without one. There: subrouter token mint <this machine> --role peer. Then here%s", name, box.Name, again))
		case len(problems) > 0:
			left = append(left, fmt.Sprintf("%s: %s is no box yet: %s%s", name, box.Name, strings.Join(problems, "; "), again))
		default:
			settings.Boxes = with.Boxes
		}
	}
	return left
}

// withServers adds the servers of sr's own list. A command goes to one as to a box. For its turns a box needs a token of this machine,
// which nobody had to have before.
func withServers(path string, settings *config.Settings) (left []string) {
	var list struct {
		Servers []struct{ Name, URL, AdminToken, AccountImportToken, TenantKey, SSHHost string }
		Default string
	}
	body, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(body, &list) != nil { // the decoder's words can quote a token
		return []string{serversFile + " cannot be read, so no box was made of what stands there: sr box add"}
	}
	for _, server := range list.Servers {
		address := codexProxyRootURL(server.URL)
		if strings.TrimSpace(server.URL) == "" || isLocalServerName(server.Name) {
			continue
		}
		is := fmt.Sprintf("%s: %s (%s)", serversFile, server.Name, redactedURL(address))
		if server.TenantKey != "" {
			with := config.Default()
			with.SharedServers = append(slices.Clone(settings.SharedServers), config.SharedServer{Name: server.Name, Address: address, Key: config.Secret(server.TenantKey)})
			if wrong := config.Check(with); len(wrong) > 0 {
				left = append(left, is+" is a tenant's place that cannot be used so: "+strings.Join(wrong, "; ")+". sr server add "+server.Name+" --url <url> --tenant-key <key>")
				continue
			}
			if settings.SharedServers = with.SharedServers; strings.EqualFold(server.Name, list.Default) {
				settings.WorksOn = server.Name
			}
			continue
		}
		box := config.Box{Name: server.Name, Address: address, AdminToken: config.Secret(cmp.Or(strings.TrimSpace(server.AdminToken), strings.TrimSpace(server.AccountImportToken))), SSH: server.SSHHost}
		if i := slices.IndexFunc(settings.Boxes, func(b config.Box) bool { return strings.EqualFold(b.Name, box.Name) }); i >= 0 {
			all := slices.Clone(settings.Boxes)
			settings.Boxes = all
			all[i].SSH = box.SSH
			if all[i].Address != box.Address { // turns go there, and that address takes no shared token for a command
				left = append(left, fmt.Sprintf("%s is the box that turns go to at %s, which takes commands from a named administrator alone. There: subrouter token mint <this machine> --role admin. Then here: sr box add %s --admin-token-file <file|->", is, redactedURL(all[i].Address), box.Name))
				continue
			}
			all[i].AdminToken = box.AdminToken
			continue
		}
		with := config.Default()
		if with.Boxes = append(slices.Clone(settings.Boxes), box); len(config.Check(with)) > 0 {
			left = append(left, is+" is no box yet: "+strings.Join(config.Check(with), "; ")+". On Tailscale by its number: sr box add "+server.Name+" --address http://<100.x.y.z:port>")
			continue
		}
		settings.Boxes = with.Boxes
		if strings.EqualFold(server.Name, list.Default) {
			left = append(left, is+" served sr codex and sr claude here, and this machine's own daemon does now. It uses that one's accounts too once it has a token there: subrouter token mint <this machine> --role peer, there, and then sr box add "+server.Name+" --token-file <file|->")
		}
	}
	return left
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
	if raw := strings.TrimSpace(os.Getenv("SUBROUTER_AUTO_RESET")); raw != "" && (raw == "1") != (w.claimsResets(file) == proxy.AutoResetReal) {
		problems = append(problems, fmt.Sprintf("claim_resets counts, which is %t: SUBROUTER_AUTO_RESET says something else, and nobody reads it any more", file.ClaimResets != nil && *file.ClaimResets))
	}
	if file.HostID != "" && file.Host() == "" {
		problems = append(problems, "host_id was set on another machine, so it does not count here, and a Codex login that a host has claimed is not renewed. If this machine is that host now: sr config set host_id <name>")
	}
	return problems
}

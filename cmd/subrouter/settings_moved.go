package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
)

// Until December 2026 the settings stood in the service's flags and environment, in cloud.json and in files beside it, and the last
// release and upstream's program still write them there. A machine without config.json gets one from them, once, from whoever comes
// first: serve, a supervisor, an installer or sr config (oldPlaces.begin). After that nobody goes by them.

// movedTo is what each of them is called in config.json.
var movedTo = map[string]string{
	"--addr": "listen", "--public-addr": "public_listen", "--public-admin": "public_admin", "SUBROUTER_PUBLIC_ADMIN": "public_admin",
	"--unix-socket": "claude_socket", "SUBROUTER_CLAUDE_SOCKET": "claude_socket",
	"--tailscale-auth-users": "tailscale_access.users", "--tailscale-auth-tags": "tailscale_access.tags",
	"SUBROUTER_PROXY_TOKEN": "token", "SUBROUTER_PROXY_TOKEN_FILE": "token", "cloud.json": "token",
	"SUBROUTER_IDENTITY_ACCOUNT": "identity", "SUBROUTER_CLAUDE_CODE_VERSION": "claude_code_version", "SUBROUTER_LOG_LEVEL": "log_level",
	"SUBROUTER_AUTO_RESET": "claim_resets", "SUBROUTER_SELF_START_WEEK": "start_codex_weeks", "GOMEMLIMIT": "memory",
}

const (
	eachItsOwn = "a shared token opens nothing any more. Each administrator gets a token of their own: subrouter token mint <name> --role admin"
	asABox     = "another machine is a box now: sr box add"
)

// movedAway is what a person does about the others.
var movedAway = map[string]string{
	"--admin-token": eachItsOwn, "SUBROUTER_ADMIN_TOKEN": eachItsOwn, "SUBROUTER_ADMIN_TOKEN_FILE": eachItsOwn,
	"--account-import-token": eachItsOwn, "SUBROUTER_ACCOUNT_IMPORT_TOKEN": eachItsOwn, "SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE": eachItsOwn,
	"SUBROUTER_REMOTE_POOL": asABox, "SUBROUTER_REMOTE_POOLS_FILE": asABox, "SUBROUTER_PEER_TAILNET": asABox, "SUBROUTER_SHARED_CLIENTS": asABox,
	"peers.json": asABox, "codex/servers.json": asABox,
	"SUBROUTER_RESERVED_ACCOUNTS": "sr config set accounts.<name>.keep <share>", "SUBROUTER_PIN_ONLY_ACCOUNTS": "sr config set accounts.<name>.pinned_only true",
	"admission.json": "sr config shows how many turns run at once on an account",
}

// isMoved reports a variable of a service that a build of now does not read, since config.json has its setting or nothing has.
func isMoved(name string) bool {
	return movedTo[name] != "" || movedAway[name] != "" || name == "SUBROUTER_TAILSCALE_AUTH"
}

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
	names := slices.Concat(slices.Collect(maps.Keys(movedTo)), slices.Collect(maps.Keys(movedAway)))
	for _, name := range names {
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
	if !truthy(cmp.Or(o.flags["tailscale-auth"], o.env["SUBROUTER_TAILSCALE_AUTH"])) {
		delete(says, "--tailscale-auth-users")
		delete(says, "--tailscale-auth-tags")
	}
	if o.tenants() { // it has its tokens there (readSecrets)
		maps.DeleteFunc(says, func(name, _ string) bool { return strings.Contains(strings.ToLower(name), "token") })
	}
	if cloud, err := broker.LoadConfigRaw(o.cloudConfig); err == nil && cloud.LocalProxyToken != "" {
		says["cloud.json"] = cloud.LocalProxyToken
	}
	for _, name := range []string{"admission.json", "peers.json", "codex/servers.json"} {
		if _, err := os.Stat(filepath.Join(o.stateDir, name)); err == nil {
			says[name] = name
		}
	}
	return says
}

// tenants reports a server that others have their own accounts on.
func (o oldPlaces) tenants() bool { return truthy(o.flags["multi-tenant"]) }

var errBegun = errors.New("somebody else began it")

// silent reports a machine that has the file already, or whose old places say nothing.
func (o oldPlaces) silent() bool {
	return config.Exists(o.stateDir) || len(o.say()) == 0 && o.unread == ""
}

// into puts what the old places say into settings. taken are the keys that it has from them, and left is what a person has to look at,
// a sentence each.
func (o oldPlaces) into(settings *config.Settings) (taken, left []string) {
	if o.unread != "" {
		left = append(left, o.unread+" cannot be read, so nothing of it was taken over")
	}
	says := o.say()
	for _, name := range slices.Sorted(maps.Keys(says)) {
		key, value := movedTo[name], says[name]
		if key == "" {
			left = append(left, name+": "+movedAway[name])
			continue
		}
		if err := o.take(settings, name, key, value); err != nil {
			left = append(left, fmt.Sprintf("%s: %v", name, err))
		} else if !slices.Contains(taken, key) {
			taken = append(taken, key)
		}
	}
	return taken, left
}

// begin writes a first config.json from what the old places say (into), where they say something and there is none.
func (o oldPlaces) begin() (taken, left []string, err error) {
	if o.silent() {
		return nil, nil, nil
	}
	err = config.Change(o.stateDir, "", func(settings *config.Settings) error {
		if config.Exists(o.stateDir) {
			return errBegun
		}
		taken, left = o.into(settings)
		return nil
	})
	if errors.Is(err, errBegun) {
		return nil, nil, nil
	}
	return taken, left, err
}

// take puts one of them into settings. An error says no value, since that may be a token.
func (o oldPlaces) take(settings *config.Settings, name, key, value string) error {
	switch key {
	case "token":
		if strings.HasSuffix(name, "_FILE") {
			secret, err := readSecretFile(value, name)
			if err != nil {
				return err
			}
			value = secret
		}
	case "public_admin", "claim_resets", "start_codex_weeks": // a word such as shadow was no yes
		value = fmt.Sprint(truthy(value))
	}
	next := *settings
	if err := config.Set(&next, key, &value); err != nil {
		return err
	}
	if key == "listen" || key == "public_listen" {
		if err := reachable(o.stateDir, *settings, next); err != nil && !(o.tenants() && key == "listen") {
			if _, port, split := net.SplitHostPort(value); key == "listen" && split == nil {
				settings.Listen = net.JoinHostPort("127.0.0.1", port)
			}
			return fmt.Errorf("only this machine is served, and not %s. %w. Then: sr config set %s %[1]s", value, err, key)
		}
	}
	*settings = next
	return nil
}

// beginSaying is begin for a daemon, which has its log to say it in.
func (o oldPlaces) beginSaying() {
	taken, left, err := o.begin()
	if err != nil {
		slog.Error("config.json cannot be written, so this start goes without the settings from before", "do", "mend that, and restart the daemon", "error", err)
		return
	}
	if len(taken) > 0 {
		slog.Info("config.json is begun with settings that stood elsewhere until now", "taken over", strings.Join(taken, " "))
	}
	for _, one := range left {
		slog.Warn("a setting from before was not taken over", "do", one)
	}
}

// beginTelling is begin for a command, which a person reads.
func (o oldPlaces) beginTelling(out io.Writer) error {
	taken, left, err := o.begin()
	if len(taken) > 0 {
		fmt.Fprintf(out, "%s has these settings of before now: %s\n", config.PathIn(o.stateDir), strings.Join(taken, ", "))
	}
	tellLeft(out, left)
	return err
}

// tellLeft is read by a script too: a deploy to a laptop refuses a build that would leave its boxes behind (laptop-deploy-lib.sh, not_moved).
func tellLeft(out io.Writer, left []string) {
	for _, one := range left {
		fmt.Fprintln(out, "Not taken over: "+one)
	}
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
		if movedTo[word] == "" && movedAway[word] == "" && word != "--tailscale-auth" {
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
	if raw := strings.TrimSpace(os.Getenv("SUBROUTER_AUTO_RESET")); raw != "" && (raw == "1") != file.ClaimResets {
		problems = append(problems, fmt.Sprintf("claim_resets counts, which is %t: SUBROUTER_AUTO_RESET says something else, and nobody reads it any more", file.ClaimResets))
	}
	return problems
}

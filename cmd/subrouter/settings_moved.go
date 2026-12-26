package main

import (
	"cmp"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
)

// Where the settings stood until December 2026. Nothing here is read: a unit or a plist may still name them, and serve says so once.
// A machine that has them and no config.json is not begun anew by anybody: not by serve, an installer or sr (notWithLess).
var (
	movedFlags     = []string{"unix-socket", "tailscale-auth-users", "tailscale-auth-tags"}
	movedBoolFlags = []string{"public-admin", "tailscale-auth"}
	movedVariables = strings.Fields(`GOMEMLIMIT CLAUDE_SOCKET IDENTITY_ACCOUNT CLAUDE_CODE_VERSION LOG_LEVEL PUBLIC_ADMIN TAILSCALE_AUTH AUTO_RESET
		SELF_START_WEEK RESERVED_ACCOUNTS PIN_ONLY_ACCOUNTS PEER_TAILNET SHARED_CLIENTS REMOTE_POOLS_FILE REMOTE_POOL
		PROXY_TOKEN PROXY_TOKEN_FILE ADMIN_TOKEN ADMIN_TOKEN_FILE ACCOUNT_IMPORT_TOKEN ACCOUNT_IMPORT_TOKEN_FILE`)
)

func acceptMovedFlags(flags *flag.FlagSet) {
	for _, name := range movedFlags {
		flags.String(name, "", "in config.json now")
	}
	for _, name := range movedBoolFlags {
		flags.Bool(name, false, "in config.json now")
	}
}

// oldPlaces is where a daemon had its settings: the flags that it is started with, its environment, and the files beside it.
type oldPlaces struct {
	flags, env            map[string]string
	stateDir, cloudConfig string
	unread                string // a file of the service that nobody can read
}

// notWithLess refuses to go on, or to begin a config.json, where one of them still says something that would be lost.
func (o oldPlaces) notWithLess() error {
	places := o.say()
	if len(places) == 0 || config.Exists(o.stateDir) {
		return nil
	}
	return fmt.Errorf("this machine has no config.json, and its settings stand in places that this build does not read (%s). Nothing here goes on with less than it had: run `sr config import --write` with the build before this one, and then this one",
		strings.Join(places, ", "))
}

// say names each of them that still says something.
func (o oldPlaces) say() (places []string) {
	_, tenants := o.flags["multi-tenant"] // a server of tenants has its tokens there (readSecrets)
	if address := o.flags["addr"]; address != "" && address != config.DefaultListen {
		places = append(places, "--addr")
	}
	for _, name := range append(slices.Concat(movedFlags, movedBoolFlags), "public-addr", "admin-token", "account-import-token") {
		if _, given := o.flags[name]; given && !(tenants && strings.HasSuffix(name, "-token")) {
			places = append(places, "--"+name)
		}
	}
	for _, name := range movedVariables {
		if name != "GOMEMLIMIT" {
			name = "SUBROUTER_" + name
		}
		if strings.TrimSpace(o.env[name]) != "" && !(tenants && strings.Contains(name, "_TOKEN")) {
			places = append(places, name)
		}
	}
	if o.unread != "" {
		places = append(places, o.unread)
	}
	if cloud, err := broker.LoadConfigRaw(o.cloudConfig); err == nil && cloud.LocalProxyToken != "" {
		places = append(places, "cloud.json")
	}
	for _, name := range []string{"admission.json", "peers.json", "codex/servers.json"} {
		if _, err := os.Stat(filepath.Join(o.stateDir, name)); err == nil {
			places = append(places, name)
		}
	}
	return places
}

// flagsIn is the flags of a command line, each with what stands behind it.
func flagsIn(words []string) map[string]string {
	flags := map[string]string{}
	for i, word := range words {
		if name, value, joined := strings.Cut(strings.TrimLeft(word, "-"), "="); strings.HasPrefix(word, "-") {
			if !joined && i+1 < len(words) {
				value = words[i+1]
			}
			flags[name] = value
		}
	}
	return flags
}

// ownPlaces are those of the daemon that starts here.
func (w *worker) ownPlaces(stateDir string) oldPlaces {
	own := oldPlaces{flags: w.given, env: map[string]string{}, stateDir: stateDir, cloudConfig: *w.cloudConfigPath}
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		own.env[name] = value
	}
	if w.handed != nil {
		delete(own.flags, "addr") // the supervisor's own line to it
	} else if w.supervised {
		own.flags["addr"] = w.opened.listen // its own is a socket of the supervisor's
		delete(own.env, claudeSocketEnv)    // and this is the supervisor's (claudeSocketEnv)
	}
	return own
}

// placesIn are those of this machine's daemon that has its files in stateDir: its service's, if it has one.
func placesIn(stateDir string) oldPlaces {
	unit := systemdPlaces(systemdConfig{ServiceName: defaultSystemdServiceName})
	unit.stateDir = cmp.Or(unit.env["SUBROUTER_STATE_DIR"], systemdServiceHome)
	unit.flags["addr"] = unit.env["SUBROUTER_ADDR"]
	for _, service := range []oldPlaces{ownLaunchAgentPlaces(), unit} {
		if filepath.Clean(service.stateDir) == filepath.Clean(stateDir) {
			return service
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

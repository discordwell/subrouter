package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// Where the settings stood before config.json: flags of serve, variables of a plist, of worker-config.json and of
// /etc/default/subrouter, and four files. A machine without config.json is read from here. On one that has it they are only
// compared, so that whoever changed the wrong place hears of it. Nothing here writes, and the file goes when every machine
// has config.json.

// oldSettings is what these places say. stands has the name of the place of each setting that one of them gives, by its key
// in config.json.
type oldSettings struct {
	config.Settings
	stands   map[string]string
	problems []string
}

// sharedTokens are the variables of the tokens that have no name. Each has a form with _FILE.
var sharedTokens = []string{"SUBROUTER_PROXY_TOKEN", "SUBROUTER_ADMIN_TOKEN", "SUBROUTER_ACCOUNT_IMPORT_TOKEN"}

func (w *worker) oldSettings() (oldSettings, error) {
	old := oldSettings{Settings: config.Default(), stands: map[string]string{}}
	old.StartCodexWeeks = true // on today, and off by default in the file
	env := func(name string) string { return strings.TrimSpace(os.Getenv(name)) }
	text := func(key string, into *string, flag, flagValue, variable string) {
		switch {
		case flagValue != "":
			*into, old.stands[key] = flagValue, flag
		case variable != "" && env(variable) != "":
			*into, old.stands[key] = env(variable), variable
		}
	}
	w.openedBefore.listen, w.openedBefore.public = *w.addr, strings.TrimSpace(*w.publicAddr)
	if w.supervised = env(inheritedListenerFDEnv) != ""; w.supervised {
		supervisor, err := supervisorOf(parentArgs)
		if err != nil {
			w.untold, old.Listen = err.Error(), "" // and no address is named in its place
			old.problems = append(old.problems, "the address that the supervisor opens cannot be told: "+w.untold)
		}
		w.openedBefore.listen, w.supervisorSocket = supervisor.Addr, supervisor.ControlSocket
	}
	if w.given["addr"] {
		text("listen", &old.Listen, "--addr", w.openedBefore.listen, "")
	}
	text("public_listen", &old.PublicListen, "--public-addr", strings.TrimSpace(*w.publicAddr), "")
	text("claude_socket", &old.ClaudeSocket, "--unix-socket", strings.TrimSpace(*w.claudeSocketFlag), "SUBROUTER_CLAUDE_SOCKET")
	text("identity", &old.Identity, "", "", "SUBROUTER_IDENTITY_ACCOUNT")
	text("claude_code_version", &old.ClaudeCodeVersion, "", "", "SUBROUTER_CLAUDE_CODE_VERSION")
	text("log_level", &old.LogLevel, "", "", "SUBROUTER_LOG_LEVEL")

	if old.PublicAdmin = publicAdminRequested(*w.publicAdminFlag, w.given["public-admin"], os.Getenv); w.given["public-admin"] {
		old.stands["public_admin"] = "--public-admin"
	} else if env("SUBROUTER_PUBLIC_ADMIN") != "" {
		old.stands["public_admin"] = publicAdminEnv
	}
	if *w.tailscaleAuth || envTrue("SUBROUTER_TAILSCALE_AUTH") {
		old.TailscaleAccess = config.Access{Users: splitAndTrim(*w.tailscaleAuthUsers), Tags: splitAndTrim(*w.tailscaleAuthTags)}
		old.stands["tailscale_access"] = "--tailscale-auth"
		if err := tailnetAllowlistRefusal(old.TailscaleAccess.Users, old.TailscaleAccess.Tags); err != nil {
			return old, err
		}
	}
	if cloud, err := broker.LoadConfig(*w.cloudConfigPath); err == nil { // readProxyToken says what is wrong with it
		if old.Token = config.Secret(cloudServerProxyToken(cloud)); old.Token != "" {
			old.stands["token"] = "cloud.json"
		}
	}
	// PATCHES §93: 0 is off, shadow (and unset) decides and logs what a claim would be and claims nothing, 1 claims. A typo
	// never picks a side.
	if raw := env("SUBROUTER_AUTO_RESET"); raw != "" {
		old.stands["claim_resets"] = "SUBROUTER_AUTO_RESET"
		if !slices.Contains([]string{"shadow", "0", "1"}, raw) {
			return old, fmt.Errorf("SUBROUTER_AUTO_RESET=%q: want shadow (the default), 0 or 1", raw)
		}
		old.ClaimResets, old.ClaimsOff = raw == "1", raw == "0"
	}
	// PATCHES §90: the daemon sends one tiny Codex turn itself on each of its own accounts whose weekly window has not started.
	if raw := env("SUBROUTER_SELF_START_WEEK"); raw != "" {
		old.stands["start_codex_weeks"] = "SUBROUTER_SELF_START_WEEK"
		switch strings.ToLower(raw) {
		case "1", "true", "yes", "on":
		case "0", "false", "no", "off":
			old.StartCodexWeeks = false
		default:
			return old, fmt.Errorf("SUBROUTER_SELF_START_WEEK=%q: want 1 (the default) or 0", raw)
		}
	}
	// They are no settings, and yet a first config.json would switch them off.
	var shared []string
	for _, name := range sharedTokens {
		if env(name) != "" || env(name+"_FILE") != "" {
			shared = append(shared, name)
		}
	}
	if *w.adminToken != "" {
		shared = append(shared, "--admin-token")
	}
	if *w.accountImportToken != "" {
		shared = append(shared, "--account-import-token")
	}
	if len(shared) > 0 {
		old.stands["shared tokens"] = strings.Join(shared, ", ")
	}
	if limit, err := config.ParseSize(os.Getenv("GOMEMLIMIT")); err == nil {
		old.Memory, old.stands["memory"] = limit, "GOMEMLIMIT"
	}

	account := func(name string, change func(*config.Account)) {
		if old.Accounts == nil {
			old.Accounts = map[string]config.Account{}
		}
		a := old.Accounts[name]
		change(&a)
		old.Accounts[name] = a
	}
	var accountPlaces []string
	keeps, problems := accountReserves(env("SUBROUTER_RESERVED_ACCOUNTS"))
	for _, problem := range problems {
		old.problems = append(old.problems, "SUBROUTER_RESERVED_ACCOUNTS is malformed; starting without that holdout: "+problem)
	}
	for name, keep := range keeps {
		account(name, func(a *config.Account) { a.Keep = keep })
	}
	if len(keeps) > 0 {
		accountPlaces = append(accountPlaces, "SUBROUTER_RESERVED_ACCOUNTS")
	}
	pinned := pinOnlyAccounts(env("SUBROUTER_PIN_ONLY_ACCOUNTS"))
	for _, name := range pinned {
		account(name, func(a *config.Account) { a.PinnedOnly = true })
	}
	if len(pinned) > 0 {
		accountPlaces = append(accountPlaces, "SUBROUTER_PIN_ONLY_ACCOUNTS")
	}
	stateDir := filepath.Dir(*w.sessionPath)
	if turns, own, found := proxy.TurnsIn(filepath.Join(stateDir, "admission.json")); found {
		old.Turns, old.stands["turns"] = turns, "admission.json"
		for name, turns := range own {
			account(name, func(a *config.Account) { a.Turns = turns })
		}
		if len(own) > 0 {
			accountPlaces = append(accountPlaces, "admission.json")
		}
	}
	if len(accountPlaces) > 0 {
		old.stands["accounts"] = strings.Join(accountPlaces, ", ")
	}
	old.Boxes, old.stands["boxes"] = oldBoxes(stateDir)
	if old.stands["boxes"] == "" {
		delete(old.stands, "boxes")
	}
	return old, nil
}

// oldBoxes is the peers file, with what stands about each of its peers in SUBROUTER_PEER_TAILNET, SUBROUTER_SHARED_CLIENTS
// and servers.json.
func oldBoxes(stateDir string) (boxes []config.Box, places string) {
	path := daemonPeersFile(stateDir)
	if path == "" || !remoteUnlocked() {
		return nil, ""
	}
	file, err := proxy.ReadRemotePeersFile(path)
	if err != nil {
		return nil, ""
	}
	near := map[string]string{}
	for pair := range strings.SplitSeq(os.Getenv(peerTailnetEnv), ",") {
		if name, address, ok := strings.Cut(pair, "="); ok {
			near[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(address)
		}
	}
	var shares []string
	for name := range strings.SplitSeq(os.Getenv(sharedClientsEnv), ",") {
		shares = append(shares, strings.ToLower(strings.TrimSpace(name)))
	}
	servers, _ := defaultSRServerStore(accounts.DefaultCodexStoreForReadOnlyInspection()).load()
	for _, peer := range file.Peers {
		name := strings.ToLower(strings.TrimSpace(peer.Name))
		box := config.Box{Name: strings.TrimSpace(peer.Name), Address: strings.TrimSpace(peer.URL), Pin: strings.ToLower(strings.TrimSpace(peer.Fingerprint)),
			Token: config.Secret(strings.TrimSpace(peer.Token)), Near: near[name], SharesClients: slices.Contains(shares, name)}
		for _, server := range servers.Servers {
			if strings.EqualFold(server.Name, name) {
				box.AdminToken = config.Secret(server.AdminToken)
			}
		}
		boxes = append(boxes, box)
	}
	return boxes, filepath.Base(path)
}

// disagreements names each old place that says something else than the file, and never what it says.
func (old oldSettings) disagreements(file config.Settings) (all []string) {
	was, now := reflect.ValueOf(old.Settings), reflect.ValueOf(file)
	for i := range was.NumField() {
		key, _, _ := strings.Cut(was.Type().Field(i).Tag.Get("json"), ",")
		if place := old.stands[key]; place != "" && !reflect.DeepEqual(was.Field(i).Interface(), now.Field(i).Interface()) {
			all = append(all, place+" says something else than "+key)
		}
	}
	return all
}

// defaultAccountReserve is the weekly holdout applied to an account named in
// SUBROUTER_RESERVED_ACCOUNTS without its own fraction. Small on purpose: it
// only has to be enough to ask the pool why it is empty.
const defaultAccountReserve = 0.05

// accountReserves parses SUBROUTER_RESERVED_ACCOUNTS: a comma-separated list of
// account IDs, each optionally "id=fraction" to override defaultAccountReserve.
//
//	SUBROUTER_RESERVED_ACCOUNTS="main,owner@example.com"
//	SUBROUTER_RESERVED_ACCOUNTS="main=0.10,owner@example.com"
//
// Per-account rather than a single global name because the reserve is personal:
// each operator holds back their own account, and a daemon shared between
// people carries one entry each.
//
// FAILS OPEN, and that is not a style choice. This first refused to start on a
// malformed entry, which made a typo here produce ConnectionRefused --
// indistinguishable from the dead daemon the reserve exists to keep you out
// of, and unfixable without the tooling that just died with it. A daemon that
// is up with one holdout missing is strictly recoverable; a daemon that will
// not boot because of a comma is the failure mode itself. Bad entries are
// dropped and returned as problems for the caller to log loudly, so the
// degradation is noisy rather than silent.
func accountReserves(raw string) (map[string]float64, []string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	reserves := map[string]float64{}
	var problems []string
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		id, fraction := entry, defaultAccountReserve
		if name, value, ok := strings.Cut(entry, "="); ok {
			id = strings.TrimSpace(name)
			parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil {
				problems = append(problems, fmt.Sprintf("entry %q: %v; no holdout applied to it", entry, err))
				continue
			}
			fraction = parsed
		}
		if id == "" {
			problems = append(problems, fmt.Sprintf("entry %q has no account id; ignored", entry))
			continue
		}
		// A reserve at or above 1 would hold back the entire account, which is
		// removing it from the pool by a confusing route rather than reserving
		// anything.
		if fraction <= 0 || fraction >= 1 {
			problems = append(problems, fmt.Sprintf("entry %q: reserve must be between 0 and 1, got %v; no holdout applied to it", entry, fraction))
			continue
		}
		reserves[id] = fraction
	}
	return reserves, problems
}

// pinOnlyAccounts parses SUBROUTER_PIN_ONLY_ACCOUNTS (PATCHES §98): a
// comma-separated list of the account IDs this daemon holds that take pinned
// sessions only. Unset or empty lists none, and nothing changes.
//
// 2026-11-23 owner: an account listed here takes pinned sessions only (the meter test).
func pinOnlyAccounts(raw string) []string {
	var ids []string
	for _, entry := range strings.Split(raw, ",") {
		if id := strings.TrimSpace(entry); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

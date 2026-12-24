package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/discordwell/subrouter/internal/accesstoken"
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
	// unread is what the four files say and nobody can read, and lost what counts today and has no place in config.json: both for
	// the import alone.
	unread, lost []string
	// sharedGate is what SUBROUTER_PROXY_TOKEN holds, which keeps out who does not show it, on this machine too.
	sharedGate string
}

// sharedTokens are the variables of the tokens that have no name. Each has a form with _FILE.
var sharedTokens = []string{"SUBROUTER_PROXY_TOKEN", "SUBROUTER_ADMIN_TOKEN", "SUBROUTER_ACCOUNT_IMPORT_TOKEN"}

// oldSettings reads the flags and variables of this process, which stay as they are while it runs, and the files beside them.
func (w *worker) oldSettings() (old oldSettings, err error) {
	w.oldFixed, err = w.oldFlags()
	return w.oldFiles(), err
}

func (w *worker) oldFlags() (oldSettings, error) {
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
	// PATCHES §93: 0 is off, shadow (and unset) decides and logs what a claim would be and claims nothing, 1 claims. A typo
	// never picks a side.
	if raw := env("SUBROUTER_AUTO_RESET"); raw != "" {
		old.stands["claim_resets"] = "SUBROUTER_AUTO_RESET"
		if !slices.Contains([]string{"shadow", "0", "1"}, raw) {
			return old, fmt.Errorf("SUBROUTER_AUTO_RESET=%q: want shadow (the default), 0 or 1", raw)
		}
		if old.ClaimResets, old.ClaimsOff = raw == "1", raw == "0"; old.ClaimsOff {
			old.lost = append(old.lost, "SUBROUTER_AUTO_RESET=0: the daemon will claim no reset either, but say in its log which it would")
		}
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
	old.sharedGate, _ = secretFromEnvironment("SUBROUTER_PROXY_TOKEN", "SUBROUTER_PROXY_TOKEN_FILE") // readProxyToken stops the start for its error
	if *w.adminToken != "" {
		shared = append(shared, "--admin-token")
	}
	if *w.accountImportToken != "" {
		shared = append(shared, "--account-import-token")
	}
	if len(shared) > 0 {
		old.stands["shared tokens"] = strings.Join(shared, ", ")
		old.lost = append(old.lost, old.stands["shared tokens"]+": a shared token opens nothing any more. Each caller from elsewhere needs its own (subrouter token mint)")
	}
	if limit, err := config.ParseSize(os.Getenv("GOMEMLIMIT")); err == nil {
		old.Memory, old.stands["memory"] = limit, "GOMEMLIMIT"
	}

	var accountPlaces []string
	keeps, problems := accountReserves(env("SUBROUTER_RESERVED_ACCOUNTS"))
	for _, problem := range problems {
		old.problems = append(old.problems, "SUBROUTER_RESERVED_ACCOUNTS is malformed; starting without that holdout: "+problem)
	}
	for name, keep := range keeps {
		old.account(name, func(a *config.Account) { a.Keep = keep })
	}
	if len(keeps) > 0 {
		accountPlaces = append(accountPlaces, "SUBROUTER_RESERVED_ACCOUNTS")
	}
	pinned := pinOnlyAccounts(env("SUBROUTER_PIN_ONLY_ACCOUNTS"))
	for _, name := range pinned {
		old.account(name, func(a *config.Account) { a.PinnedOnly = true })
	}
	if len(pinned) > 0 {
		accountPlaces = append(accountPlaces, "SUBROUTER_PIN_ONLY_ACCOUNTS")
	}
	if len(accountPlaces) > 0 {
		old.stands["accounts"] = strings.Join(accountPlaces, ", ")
	}
	return old, nil
}

func (old *oldSettings) account(name string, change func(*config.Account)) {
	if old.Accounts == nil {
		old.Accounts = map[string]config.Account{}
	}
	a := old.Accounts[name]
	change(&a)
	old.Accounts[name] = a
}

// oldFiles is oldFixed with what the four files say now.
func (w *worker) oldFiles() oldSettings {
	old := w.oldFixed
	old.stands, old.Accounts, old.lost = maps.Clone(old.stands), maps.Clone(old.Accounts), slices.Clone(old.lost)
	if cloud, err := broker.LoadConfig(*w.cloudConfigPath); err != nil { // readProxyToken stops the start for it
		old.unread = append(old.unread, "cloud.json: "+err.Error())
	} else if old.Token = config.Secret(cloudServerProxyToken(cloud)); old.Token != "" {
		old.stands["token"] = "cloud.json"
		if old.sharedGate != "" && old.sharedGate != string(old.Token) {
			old.unread = append(old.unread, "SUBROUTER_PROXY_TOKEN and localProxyToken in cloud.json are two secrets, and config.json has room for one: programs that show the other would get no turns. Make them the same first")
		}
	} else if old.sharedGate != "" && servesThisMachine(old.Settings) {
		old.unread = append(old.unread, "SUBROUTER_PROXY_TOKEN: programs on this machine get turns only with it, and with config.json they would get them with nothing. First take it out of the service, if they may, or put the same secret into cloud.json as localProxyToken: then it becomes the token of this machine")
	}
	stateDir := filepath.Dir(*w.sessionPath)
	turns, own, rest, err := proxy.TurnsIn(filepath.Join(stateDir, "admission.json"))
	switch {
	case err == nil:
		old.Turns, old.stands["turns"] = turns, "admission.json"
		for name, turns := range own {
			old.account(name, func(a *config.Account) { a.Turns = turns })
		}
		if len(own) > 0 {
			old.stands["accounts"] = strings.TrimPrefix(old.stands["accounts"]+", admission.json", ", ")
		}
		if len(rest) > 0 {
			old.lost = append(old.lost, "admission.json: "+strings.Join(rest, ", ")+" go back to the default")
		}
	case !errors.Is(err, fs.ErrNotExist):
		old.unread = append(old.unread, "admission.json: "+err.Error())
	}
	old.readBoxes(stateDir)
	return old
}

// servesThisMachine reports an address or a socket where a caller comes from this machine, and `token` alone asks him for one.
func servesThisMachine(s config.Settings) bool {
	host, _, _ := net.SplitHostPort(s.Listen)
	ip := net.ParseIP(host)
	return s.ClaudeSocket != "" || host == "" || strings.EqualFold(host, "localhost") || ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// readBoxes takes the boxes from the peers file, with what stands about each of them in SUBROUTER_PEER_TAILNET,
// SUBROUTER_SHARED_CLIENTS and servers.json. A server that is no peer is a box for commands alone: it has no token for turns.
func (old *oldSettings) readBoxes(stateDir string) {
	if !remoteUnlocked() {
		return
	}
	named := func(variable string) map[string]string { // name=value, or a name alone
		all := map[string]string{}
		for entry := range strings.SplitSeq(os.Getenv(variable), ",") {
			name, value, _ := strings.Cut(entry, "=")
			all[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(value)
		}
		return all
	}
	near, shares := named(peerTailnetEnv), named(sharedClientsEnv)
	var places []string
	peersFile := "the peers file"
	if path := daemonPeersFile(stateDir); path != "" {
		peersFile = filepath.Base(path)
		file, err := proxy.ReadRemotePeersFile(path)
		if err != nil {
			old.unread = append(old.unread, err.Error())
		} else {
			places = append(places, filepath.Base(path))
		}
		for _, peer := range file.Peers {
			name := strings.TrimSpace(peer.Name)
			_, sharing := shares[strings.ToLower(name)]
			old.Boxes = append(old.Boxes, config.Box{Name: name, Address: strings.TrimSpace(peer.URL), Pin: strings.ToLower(strings.TrimSpace(peer.Fingerprint)),
				Token: config.Secret(strings.TrimSpace(peer.Token)), Near: near[strings.ToLower(name)], SharesClients: sharing})
			if strings.TrimSpace(peer.Token) == "" {
				old.unread = append(old.unread, name+" has no token in "+filepath.Base(path)+", and turns go only to a box that has one")
			}
			if strings.TrimSpace(peer.Allow) != "" {
				old.unread = append(old.unread, "allow of "+name+" in "+filepath.Base(path)+" says who may spend that box, and config.json has no such list: everybody with a token for turns here could. If that is right, take it out there first")
			}
		}
	} else if strings.TrimSpace(os.Getenv("SUBROUTER_REMOTE_POOL")) != "" {
		old.unread = append(old.unread, "SUBROUTER_REMOTE_POOL is a box without a name: add it with sr box add")
	}
	var servers struct {
		Servers []oldServer `json:"servers"`
		Default string      `json:"default"`
	}
	body, err := os.ReadFile(filepath.Join(accounts.DefaultCodexStoreForReadOnlyInspection().StoreDir(), "servers.json"))
	if err == nil {
		err = json.Unmarshal(body, &servers)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		old.unread = append(old.unread, "servers.json cannot be read") // the decoder's words can quote a token
	}
	for _, server := range servers.Servers {
		if isLocalServerName(server.Name) || strings.EqualFold(server.Name, hostedServerName) || strings.TrimSpace(server.URL) == "" {
			continue
		}
		place := server.Name + " in servers.json"
		public, pin := strings.TrimRight(strings.TrimSpace(server.PublicURL), "/"), strings.ToLower(strings.TrimSpace(server.Fingerprint))
		private := strings.TrimRight(strings.TrimSpace(server.URL), "/")
		i := slices.IndexFunc(old.Boxes, func(b config.Box) bool { return strings.EqualFold(b.Name, server.Name) })
		known := i >= 0
		if !known {
			box := config.Box{Name: server.Name, Address: private}
			if public != "" {
				box.Address, box.Pin = public, pin
			}
			old.Boxes, i = append(old.Boxes, box), len(old.Boxes)
		}
		box := &old.Boxes[i]
		at := hostOf(private)
		sameHost := at != "" && (at == hostOf(box.Address) || at == box.Near)
		near := !sameHost && box.Near == "" && config.TailscaleAddress(at)
		switch {
		case known && (public != "" && public != strings.TrimRight(box.Address, "/") || pin != "" && pin != box.Pin || public+pin == "" && !sameHost && !near):
			// A token was minted on one box, and the peers file has another one under the name. The name alone joins them only where
			// the entry says no other address than the box's own or a Tailscale one.
			old.unread = append(old.unread, place+" has another address or fingerprint than the box of that name in "+peersFile+", so its admin token was not joined to that box. Make them the same, or take the wrong entry out")
			continue
		case known && public+pin == "":
			old.lost = append(old.lost, place+" has a private address alone ("+private+") and is taken for the box of that name in "+peersFile+": its admin token goes to "+box.Address)
		case !sameHost && !near:
			old.lost = append(old.lost, place+": its url "+private+" is not taken over")
		}
		if near {
			box.Near = at
		}
		admin, second := strings.TrimSpace(server.PublicAdminToken), strings.TrimSpace(server.AdminToken)
		if admin == "" || second == "" {
			admin, second = admin+second, ""
		}
		switch {
		case second != "" && second != admin:
			old.unread = append(old.unread, place+" has two admin tokens, and the record of a box has one: take adminToken or publicAdminToken out")
		case admin != "" && !strings.HasPrefix(admin, accesstoken.Prefix):
			// The box would refuse it at its public address, where it would go across the internet at each look.
			old.unread = append(old.unread, place+" has a shared admin token, and a box takes commands from a named one alone (srk_...): subrouter token mint <this machine> --role admin, there")
		default:
			box.AdminToken = config.Secret(admin)
		}
		if other := server.withoutPlace(); len(other) > 0 {
			old.lost = append(old.lost, place+": "+strings.Join(other, ", ")+" is not taken over")
		}
	}
	if len(servers.Servers) > 0 {
		places = append(places, "servers.json")
	}
	if servers.Default != "" {
		old.lost = append(old.lost, "the default server in servers.json, "+servers.Default+": a command without the name of a box acts on this machine from then on")
	}
	if len(places) > 0 {
		old.stands["boxes"] = strings.Join(places, ", ")
	}
}

func hostOf(address string) string {
	if at, err := url.Parse(address); err == nil {
		return at.Hostname()
	}
	return ""
}

// oldServer is an entry of servers.json, where sr had the boxes that it gave commands to.
type oldServer struct {
	Name             string `json:"name"`
	URL              string `json:"url"`
	AdminToken       string `json:"adminToken"`
	PublicURL        string `json:"publicUrl"`
	Fingerprint      string `json:"fingerprint"`
	PublicAdminToken string `json:"publicAdminToken"`

	AccountImportToken string `json:"accountImportToken"`
	ProxyToken         string `json:"proxyToken"`
	TenantKey          string `json:"tenantKey"`
	TailscaleNodeID    string `json:"tailscaleNodeID"`
	SSHHost            string `json:"sshHost"`
	GCPInstance        string `json:"gcpInstance"`
}

// withoutPlace names what an entry holds and the record of a box does not.
func (s oldServer) withoutPlace() (names []string) {
	for name, value := range map[string]string{"accountImportToken": s.AccountImportToken, "proxyToken": s.ProxyToken, "tenantKey": s.TenantKey,
		"tailscaleNodeID": s.TailscaleNodeID, "sshHost": s.SSHHost, "gcpInstance": s.GCPInstance} {
		if strings.TrimSpace(value) != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// disagreements names each old place that says something else than the file, and never what it says.
func (old oldSettings) disagreements(file config.Settings) (all []string) {
	for _, key := range config.Differ(old.Settings, file) {
		if place := old.stands[key]; place != "" {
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

package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agentrun"
	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/agents/grok"
	"github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/selectacct"
)

// client is an agent program of this person that Subrouter can serve.
type client struct {
	cli      agentrun.CLI
	name     string
	provider accounts.Provider
	file     string   // its settings, as a person finds them
	signIn   []string // the command that signs in to one account more
	program  string   // "" where it is not installed
	accounts int      // that can serve it here
	route    route
	why      string // for one that goes elsewhere
}

// route is where the settings of a client send it.
type route int

const (
	itsOwnWay route = iota
	throughUs
	elsewhere
)

// lookAtClients adds what each client still needs. A run is about the client that was named, else about those that come here already,
// else about all: whoever chose one is not asked for the other again.
func (s *setup) lookAtClients(ctx context.Context, cloud broker.Config, source broker.CredentialSource) error {
	s.server = serverHere(ctx)
	found, others, err := findClients(ctx, s.server)
	if err != nil {
		return err
	}
	if s.server != nil {
		s.notes = append(s.notes, fmt.Sprintf("The Subrouter that runs on this machine is a server's (%s). It reads the logins in %s, and none of yours.", s.server.describe(), s.server.places().stateDir))
	}
	if source == broker.CredentialSourceHosted || source == broker.CredentialSourceTeam {
		if !cloud.TeamModeReady() {
			s.notes = append(s.notes, "Claude Code and Codex stay as they are: cmux.com answers for this machine, and `"+s.word()+" login` says how.")
			return nil
		}
		shared, err := broker.NewClient(cloud).ListAccounts(ctx)
		if err != nil {
			return fmt.Errorf("list the team's accounts: %w", err)
		}
		for _, c := range found {
			c.accounts = len(shared)
		}
	}
	about := slices.DeleteFunc(slices.Clone(found), func(c *client) bool { return c.route != throughUs })
	if s.o.only != "" {
		about = slices.DeleteFunc(slices.Clone(found), func(c *client) bool { return string(c.cli) != s.o.only })
	} else if len(about) == 0 {
		about = found
	}
	installed := 0
	for _, c := range found {
		if c.program != "" {
			installed++
		}
		switch {
		case c.program == "" && slices.Contains(about, c) && (s.o.only != "" || c.accounts > 0):
			s.notes = append(s.notes, c.name+" is not installed here.")
		case c.program == "":
		case !slices.Contains(about, c):
			if c.route == itsOwnWay && s.o.only == "" {
				s.notes = append(s.notes, fmt.Sprintf("%s goes its own way. To send it here too: %s setup %s", c.name, s.word(), c.cli))
			}
		default:
			s.lookAtClient(c)
		}
	}
	for _, provider := range slices.Sorted(maps.Keys(others)) {
		if _, door, known := providers.Find(provider); known {
			s.ends = append(s.ends, fmt.Sprintf("What you have of %s answers at %s/%s.", provider, codexProxyRootURL(localBaseURL()), door.Path))
		}
	}
	if installed == 0 && len(others) == 0 && s.o.only == "" && !s.runs {
		return errors.New("neither Claude Code nor Codex is installed here, and nothing of another provider is stored, so there is nothing that Subrouter could answer. Install one of them, and then run this again. Nothing was changed")
	}
	return nil
}

func (s *setup) lookAtClient(c *client) {
	if c.route == elsewhere {
		s.notes = append(s.notes, c.name+" stays as it is: "+c.why)
		return
	}
	how, where := s.signIn(c), "here"
	if s.server != nil {
		where = "there"
	}
	if c.accounts == 0 && (s.o.yes || s.o.noLogin || s.server != nil) {
		s.notes = append(s.notes, fmt.Sprintf("%s stays as it is: no account of it is %s yet. First: %s. Then: %s setup %s", c.name, where, how, s.word(), c.cli))
		return
	}
	if token := tokenHere(); token != "" && c.cli == agentrun.Codex {
		cloud, _ := broker.LoadConfigRaw("")
		if token != cloud.LocalProxyToken {
			s.notes = append(s.notes, fmt.Sprintf("Codex stays as it is: programs here have to show the token of config.json, and plain codex has none to show. %[1]s codex shows it. Or do without the token: %[1]s config unset token, then %[1]s setup codex", s.word()))
			return
		}
		// The setup of a build before made it, and nobody asked for it.
		s.add("ask the programs on this computer for no token any more, since plain codex has none to show", func(context.Context) error {
			return changeSettings("token", func(settings *config.Settings) error { settings.Token = ""; return nil })
		})
	}
	if c.accounts == 0 {
		s.add("open your browser to sign in to "+c.name+"; the login that it has stays as it is", func(ctx context.Context) error {
			runner := s.r
			runner.store = accounts.DefaultCodexStore()
			if err := runner.run(ctx, c.signIn); err != nil {
				return fmt.Errorf("%w\n%s was not changed. When you have signed in (%s): %s setup %s", err, c.name, how, s.word(), c.cli)
			}
			return nil
		})
	}
	switch {
	case s.o.noBackground:
		s.steps = append(s.steps, setupStep{"have " + c.name + " answer one short message through it", func(ctx context.Context) error { return s.prove(ctx, c, false) }})
	case c.route == throughUs:
		s.steps = append(s.steps, setupStep{"have " + c.name + " answer one short message through it", func(ctx context.Context) error { return s.prove(ctx, c, true) }})
	default:
		s.add(fmt.Sprintf("have %s answer one short message through it, and then send %[1]s there from now on (%s)", c.name, c.file), func(ctx context.Context) error { return s.prove(ctx, c, true) })
	}
}

// tokenHere is what the daemon asks this machine's programs for, or will once it has taken over the settings from before.
func tokenHere() string {
	if config.Exists(storepath.StateDir()) {
		return clientToken()
	}
	cloud, _ := broker.LoadConfigRaw("")
	return cloud.LocalProxyToken
}

// signIn is what somebody types to sign in to one account more of a client, or to one again.
func (s *setup) signIn(c *client, name ...string) string {
	sr := s.word()
	if s.server != nil {
		sr = s.server.sr()
	}
	return strings.Join(slices.Concat([]string{sr}, c.signIn, name), " ")
}

// serverHere is the service of a server, where its daemon is the one that this person's programs ask. It has a user and a folder of its
// own, so it never sees what this person signs in to.
func serverHere(ctx context.Context) *systemd {
	service, _ := thisService()
	server := asServer(service)
	if server == nil || filepath.Clean(server.places().stateDir) == filepath.Clean(storepath.StateDir()) ||
		!server.opens(hostOf(localBaseURL())) || !serverHealthy(ctx, fallbackHTTPClient(), localBaseURL()) {
		return nil
	}
	return server
}

// loginsOf counts what a server's daemon has, by its own word, since nobody else may look into its folder.
func loginsOf(ctx context.Context, server *systemd) (map[accounts.Provider]int, error) {
	rows, known, err := srRunner{}.fetchServerUsageStatusesAt(ctx, localDaemon(), usageStatusSnapshotRoute)
	if err != nil || !known {
		return nil, fmt.Errorf("the Subrouter that runs on this machine is a server's (%s), and does not say which accounts it has: %w", server.describe(), cmp.Or(err, errors.New("its build is too old")))
	}
	counts := map[accounts.Provider]int{}
	for _, row := range rows {
		counts[row.Provider]++
	}
	return counts, nil
}

// loginsHere counts what this person has stored.
func loginsHere(ctx context.Context) (map[accounts.Provider]int, error) {
	profiles := claude.DefaultStoreForReadOnlyInspection()
	if err := profiles.ProfilesUnknown(); err != nil {
		return nil, err
	}
	stored, err := accounts.DefaultCodexStoreForReadOnlyInspection().ListStored()
	if err != nil {
		return nil, err
	}
	counts := map[accounts.Provider]int{accounts.ProviderClaude: len(profiles.ListProfiles())}
	for _, account := range stored {
		counts[account.ProviderOrDefault()]++
	}
	if n, err := kimi.DefaultStore().ForServing().AccountInventoryCount(ctx); err == nil && n > 0 {
		counts[accounts.ProviderKimi] += n
	}
	if all, err := grok.DefaultStore().ListAccounts(ctx); err == nil && len(all) > 0 {
		counts[accounts.ProviderGrok] += len(all)
	}
	return counts, nil
}

// findClients is both clients as they stand, and how many keys and logins of each other provider the daemon has. It writes nothing.
func findClients(ctx context.Context, server *systemd) (clients []*client, others map[accounts.Provider]int, err error) {
	var counts map[accounts.Provider]int
	if server != nil {
		counts, err = loginsOf(ctx, server)
	} else {
		counts, err = loginsHere(ctx)
	}
	if err != nil {
		return nil, nil, err
	}
	if counts[accounts.ProviderClaude] == 0 {
		counts[accounts.ProviderClaude] = daemonArmedRemotePeers(ctx, accounts.DefaultCodexStoreForReadOnlyInspection())
	}
	c := &client{cli: agentrun.Claude, name: "Claude Code", provider: accounts.ProviderClaude, signIn: []string{"claude", "addr"}}
	if c.program, _ = claude.DetectCLI(); c.program != "" {
		dir, err := defaultClaudeConfigDir()
		if err != nil {
			return nil, nil, err
		}
		c.file = filepath.Join(dir, "settings.json")
		c.route, c.why = claudeRoute(c.file)
	}
	x := &client{cli: agentrun.Codex, name: "Codex", provider: accounts.ProviderCodex, signIn: []string{"codex", "add"}}
	if browserless() || server != nil {
		x.signIn = append(x.signIn, "--device-auth") // the page that it opens would come back to the machine with the browser
	}
	if x.program, _ = exec.LookPath(envOrDefault("SUBROUTER_CODEX_BIN", "codex")); x.program != "" {
		if x.file, err = defaultCodexConfigPath(); err != nil {
			return nil, nil, err
		}
		x.route, x.why = codexRoute(x.file)
	}
	clients = []*client{c, x}
	for _, one := range clients {
		one.accounts = counts[one.provider]
		delete(counts, one.provider)
		if filepath.Dir(one.program) == routeShims() {
			one.route, one.why = elsewhere, "claude-route decides at each start where it goes"
		}
	}
	return clients, counts, nil
}

// browserless reports a shell with no browser on the same machine.
func browserless() bool {
	return os.Getenv("SSH_CONNECTION") != "" || runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
}

const oneShortMessage = "This is a test of the connection. Answer with the one word ready, and do nothing else."

// prove has the client itself answer once through the daemon. Only an answer that the daemon served sends the client there, so a pool
// that cannot serve it never costs the person their client.
func (s *setup) prove(ctx context.Context, c *client, point bool) error {
	s.say("Asking " + c.name + " for one short answer ...")
	account, why := s.oneAnswer(ctx, c)
	if ctx.Err() != nil {
		return errors.New("stopped. " + c.name + " was not changed")
	}
	if why != "" {
		s.failed = true
		after := fmt.Sprintf("%s was not changed, so it works as before. When that is mended: %s setup %s", c.file, s.word(), c.cli)
		if c.route == throughUs {
			after = fmt.Sprintf("It goes through Subrouter, so it gets none until that is mended. Then: %s setup. To do without Subrouter: %[1]s cleanup", s.word())
		}
		s.say(fmt.Sprintf("%s got no answer through Subrouter: %s", c.name, why), after)
		return nil
	}
	if !point {
		s.say(fmt.Sprintf("%s answered, on %s. While this stays open: %s %s", c.name, account, s.word(), c.cli))
		return nil
	}
	write := writeClaudeProxyEnvForLocal
	if c.cli == agentrun.Codex {
		write = writeCodexConfigForLocal
	}
	if _, err := write(); err != nil {
		return fmt.Errorf("%s answered, and its settings could not be written: %w", c.name, err)
	}
	s.say(fmt.Sprintf("%s answered, on %s. It goes through Subrouter from now on.", c.name, account))
	if c.route == itsOwnWay {
		open := "One that is open goes over with its next message."
		if c.cli == agentrun.Codex {
			open = "One that is open goes over when you start it again."
			if exec.CommandContext(ctx, c.program, "login", "status").Run() != nil {
				open += " It may ask you to sign in once, for itself."
			}
		}
		s.say(open)
	}
	if len(s.ends) == 0 || !strings.HasPrefix(s.ends[0], "\n") {
		more := s.word() + " claude addr, " + s.word() + " codex add"
		if s.server != nil {
			more = s.signIn(c)
		}
		s.ends = append([]string{fmt.Sprintf("\nDone.\n  %[1]s status    your accounts\n  %[2]s    one account more\n  %[1]s cleanup   take it all away again", s.word(), more)}, s.ends...)
	}
	return nil
}

// oneAnswer returns the account that answered, or why none did.
func (s *setup) oneAnswer(ctx context.Context, c *client) (account, why string) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	folder, err := os.MkdirTemp("", "subrouter-setup-")
	if err != nil {
		return "", err.Error()
	}
	defer os.RemoveAll(folder)
	root := codexProxyRootURL(localBaseURL())
	var words []string
	if c.cli == agentrun.Codex {
		for _, key := range codexRoutingConfigKeys {
			words = append(words, "-c", key+"="+strconv.Quote(codexRoutes(root)[key]))
		}
	} else {
		if err := writeClaudeProxyEnv(folder, root, clientToken()); err != nil {
			return "", err.Error()
		}
		words = []string{"--model", "haiku", "--settings", filepath.Join(folder, "settings.json")}
	}
	child := exec.CommandContext(ctx, c.program, agentrun.Words(c.cli, oneShortMessage, words...)...)
	child.Dir = folder
	result := agentrun.Once(ctx, c.cli, child, func() string { return s.nobodyFor(ctx, c) })
	if result.Status != agentrun.Done {
		return "", cmp.Or(s.nobodyFor(context.WithoutCancel(ctx), c), result.Error)
	}
	if account = s.r.agentAccount(ctx, c.cli, result.Conversation); account != "" {
		return account, ""
	}
	why = "it answered, and not by way of Subrouter"
	for _, name := range append(claude.RoutingEnvKeys(), "OPENAI_API_KEY", "OPENAI_BASE_URL") {
		if os.Getenv(name) != "" {
			why += ", since this shell sets " + name
			break
		}
	}
	return "", why
}

// nobodyFor says why no account can answer a client now, and "" while one can, or a box may, or nobody knows.
func (s *setup) nobodyFor(ctx context.Context, c *client) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, known, err := s.r.fetchServerUsageStatusesAt(ctx, localDaemon(), usageStatusSnapshotRoute)
	if err != nil || !known || knowsABox() {
		return ""
	}
	var free time.Time // when the first one comes back, as far as anybody knows
	var dead []string
	all, full := 0, 0
	for _, row := range rows {
		if row.Provider != c.provider {
			continue
		}
		all++
		if row.LoginUnusable != "" || !row.RevokedSince.IsZero() || row.Serving != nil && !*row.Serving {
			dead = append(dead, chatPlaceName(&row, row.ID, ""))
			continue
		}
		until := time.Time{}
		for _, window := range row.Windows {
			if window.Feature == "" && window.ExtraUsage == nil && window.UsedPercent >= 100 && window.ResetAt.After(until) {
				until = window.ResetAt
			}
		}
		spent := until.After(time.Now())
		if !spent && takesAShortTurn(row) {
			return ""
		}
		if full++; spent && (free.IsZero() || until.Before(free)) {
			free = until
		}
	}
	switch {
	case all == 0:
		return ""
	case !free.IsZero():
		return "each account is at its limit, the first one until " + clockWords(free, time.Now()) + "."
	case full > 0:
		return "each account is at its limit. " + s.word() + " status says until when."
	}
	return fmt.Sprintf("the login of %s does not work any more. Sign in to it again: %s", strings.Join(dead, ", "), s.signIn(c, dead[0]))
}

// takesAShortTurn is the daemon's own word on whether the account can serve a model that has no limit of its own.
func takesAShortTurn(row proxy.AccountUsageStatus) bool {
	if row.Normalized == nil {
		return true // nobody knows
	}
	if other := row.Normalized.Pools[selectacct.ModelKey(models.SmallPool)]; other != nil {
		return other.Usable
	}
	return row.Normalized.Usable
}

// claudeRoute reads where Claude Code's settings send it.
func claudeRoute(path string) (route, string) {
	file, err := readClaudeConfigFile(path)
	if err != nil {
		return elsewhere, "its settings cannot be read. " + err.Error()
	}
	env, _ := file.value["env"].(map[string]any)
	if ownClaudeEnv(env) {
		return throughUs, ""
	}
	if halfTakenBack(env) {
		return itsOwnWay, ""
	}
	for _, key := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		if value, _ := env[key].(string); value != "" {
			return elsewhere, key + " in " + path + " sends it elsewhere"
		}
	}
	if _, helper := file.value["apiKeyHelper"]; helper {
		return elsewhere, "apiKeyHelper in " + path + " gives it a key of its own"
	}
	return itsOwnWay, ""
}

// ownClaudeEnv reports the settings that writeClaudeProxyEnv writes for a daemon on this machine, on whatever port, or those of a launch by
// socket, which belong in no file (PATCHES §36).
func ownClaudeEnv(env map[string]any) bool {
	if claudeSettingsUnixSocket(env) != "" {
		return true
	}
	base, _ := env["ANTHROPIC_BASE_URL"].(string)
	headers, _ := env["ANTHROPIC_CUSTOM_HEADERS"].(string)
	return loopbackEndpoint(base) && (strings.HasPrefix(headers, claudeAgentHeader) || claudeBaseURLAddresses(base, codexProxyRootURL(localBaseURL())))
}

// halfTakenBack reports what takeClaudeBack writes first. A cleanup that was cut off leaves it, and the next one or setup goes on from there.
func halfTakenBack(env map[string]any) bool {
	return env["ANTHROPIC_BASE_URL"] == anthropicItself && env["ANTHROPIC_AUTH_TOKEN"] == "" && env["ANTHROPIC_CUSTOM_HEADERS"] == ""
}

const anthropicItself = "https://api.anthropic.com"

// claudeComes and codexComes report a client that Subrouter sent here, and that comesHere says of its address.
func claudeComes(env map[string]any, comesHere func(address string) bool) bool {
	base, _ := env["ANTHROPIC_BASE_URL"].(string)
	return (ownClaudeEnv(env) || halfTakenBack(env)) && comesHere(hostOf(base))
}

func codexComes(values map[string]string, comesHere func(address string) bool) bool {
	return ownCodexRoutes(values) && comesHere(hostOf(values["openai_base_url"]))
}

// hostOf is the host and port of an address, "" where it has none.
func hostOf(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return parsed.Host
}

// codexRoute reads where Codex's settings send it. The keys that setup writes stand before the first table.
func codexRoute(path string) (route, string) {
	body, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return elsewhere, "its settings cannot be read. " + err.Error()
	}
	values := topLevelTomlStrings(string(body))
	if provider := values["model_provider"]; provider != "" && provider != "openai" {
		return elsewhere, "model_provider in " + path + " sends it to " + provider
	}
	if ownCodexRoutes(values) {
		return throughUs, ""
	}
	for _, key := range codexRoutingConfigKeys {
		if value := values[key]; value != "" && !loopbackEndpoint(value) {
			return elsewhere, key + " in " + path + " sends it elsewhere"
		}
	}
	return itsOwnWay, ""
}

func ownCodexRoutes(values map[string]string) bool {
	return !slices.ContainsFunc(codexRoutingConfigKeys, func(key string) bool { return !loopbackEndpoint(values[key]) })
}

// openClaudeReads is how long an open Claude Code may take to read its settings again.
var openClaudeReads = 4 * time.Second

// takeClientsBack has the clients that come here go their own way again, and says so. What the person changed in the files since stays.
func takeClientsBack(comesHere func(address string) bool, say func(string)) error {
	var errs []error
	if dir, err := defaultClaudeConfigDir(); err != nil {
		errs = append(errs, err)
	} else if back, err := takeClaudeBack(filepath.Join(dir, "settings.json"), comesHere, say); err != nil {
		errs = append(errs, fmt.Errorf("Claude Code: %w", err))
	} else if back {
		say("Claude Code goes its own way again, one that is open too")
	}
	if path, err := defaultCodexConfigPath(); err != nil {
		errs = append(errs, err)
	} else if back, err := takeCodexBack(path, comesHere); err != nil {
		errs = append(errs, fmt.Errorf("Codex: %w", err))
	} else if back {
		say("Codex goes its own way again. Start an open one again, since it still asks this computer")
	}
	return errors.Join(errs...)
}

func takeClaudeBack(path string, comesHere func(string) bool, say func(string)) (bool, error) {
	file, err := readClaudeConfigFile(path)
	if err != nil {
		return false, err
	}
	env, _ := file.value["env"].(map[string]any)
	if !claudeComes(env, comesHere) {
		return false, nil
	}
	// An open Claude Code takes new values from its file, and goes on with those that only vanish. So the file names Anthropic first.
	env["ANTHROPIC_BASE_URL"], env["ANTHROPIC_AUTH_TOKEN"], env["ANTHROPIC_CUSTOM_HEADERS"] = anthropicItself, "", ""
	file.noCopy = true
	if err := file.write(); err != nil {
		return false, err
	}
	say(fmt.Sprintf("Waiting %s, in which a Claude Code that is open reads its settings ...", openClaudeReads))
	time.Sleep(openClaudeReads)
	if file, err = readClaudeConfigFile(path); err != nil {
		return false, err
	}
	file.noCopy = true
	env, _ = file.value["env"].(map[string]any)
	for _, key := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_CUSTOM_HEADERS", claudeUnixSocketEnv} {
		delete(env, key)
	}
	if env[claudePromptCacheTTLEnv] == claudeRoutedPromptCacheTTL {
		delete(env, claudePromptCacheTTLEnv)
	}
	if len(env) == 0 {
		delete(file.value, "env")
	}
	var before map[string]any
	copied, copyErr := os.ReadFile(path + ".bak")
	if copyErr == nil && json.Unmarshal(copied, &before) == nil && reflect.DeepEqual(before, file.value) {
		return true, putCopyBack(path, copied)
	}
	if len(file.value) == 0 && copyErr != nil {
		return true, os.Remove(path) // there was none
	}
	return true, file.write()
}

func takeCodexBack(path string, comesHere func(string) bool) (bool, error) {
	body, err := os.ReadFile(path)
	if err != nil || !codexComes(topLevelTomlStrings(string(body)), comesHere) {
		return false, nil
	}
	var out bytes.Buffer
	top := true
	for _, line := range splitLinesKeepingEndings(string(body)) {
		top = top && !isTomlTableHeader(strings.TrimSpace(line))
		if key, ok := tomlBareAssignmentKey(line); top && ok && slices.Contains(codexRoutingConfigKeys, key) {
			continue
		}
		out.WriteString(line)
	}
	copied, copyErr := os.ReadFile(path + ".bak")
	switch {
	case copyErr == nil && strings.TrimSpace(string(copied)) == strings.TrimSpace(out.String()):
		return true, putCopyBack(path, copied)
	case out.Len() == 0 && copyErr != nil:
		return true, os.Remove(path) // there was none
	}
	return true, replaceUserConfig(path, nil, out.Bytes())
}

// putCopyBack makes a settings file again what the person had, byte for byte, and takes the copy away. A file that is a link stays one.
func putCopyBack(path string, copied []byte) error {
	if err := replaceUserConfig(path, nil, copied); err != nil {
		return err
	}
	return os.Remove(path + ".bak")
}

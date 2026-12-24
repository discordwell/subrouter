package main

// Tab completion (PATCHES §136). The owner asked for it on 2026-12-19 with
// "did you mean", wanting "just a little convenient not a huge thing": no new
// dependency, no state file, no setting.
//
// `sr completion zsh|bash` prints a script that is a thin shim, as cobra's
// are: it asks the hidden `sr __complete <words so far…>` what to offer and
// offers what that prints. __complete answers from the tables the dispatch
// reads, behind the filters "did you mean" uses (sr_grammar.go): no word a
// help this machine shows does not name, so no alias or internal verb, and on
// a machine with no remote.key no server, remote command or --server (PATCHES
// 17). So the candidates cannot drift from what the program accepts.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/proxy"
)

// completeCommand is the hidden command a completion script calls. No help
// names it, and no completion offers it.
const completeCommand = "__complete"

var completionShells = []string{"bash", "zsh"}

func completionUsage(program string) string {
	return "usage: " + program + " completion zsh|bash"
}

// completionProgramPattern is a program name a script can register for and
// call without quoting.
var completionProgramPattern = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)

// completionCommand is `<program> completion <shell>`: the script for the
// program typed on out, and nothing else.
func completionCommand(program string, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		_, err := fmt.Fprintln(out, completionUsage(program))
		return err
	}
	if len(args) != 1 || !slices.Contains(completionShells, args[0]) {
		return errors.New(completionUsage(program))
	}
	if !completionProgramPattern.MatchString(program) {
		return fmt.Errorf("a completion script registers for the program's name, and %q is not one a shell can call unquoted", program)
	}
	script := zshCompletionScript
	if args[0] == "bash" {
		script = bashCompletionScript
	}
	function := "_" + strings.NewReplacer(".", "_", "+", "_", "-", "_").Replace(program)
	_, err := io.WriteString(out, strings.NewReplacer("PROGRAM", program, "FUNCTION", function).Replace(script))
	return err
}

// zshCompletionScript is cobra's layout: the #compdef line and the trailing
// funcstack test make one file work both autoloaded from $fpath and sourced.
const zshCompletionScript = `#compdef PROGRAM
compdef FUNCTION PROGRAM

# zsh completion for PROGRAM, written by "PROGRAM completion zsh". It asks
# "PROGRAM __complete" what to offer, so it stays in step with PROGRAM itself.
# Save it as FUNCTION in a directory on $fpath, or source it after compinit.

FUNCTION() {
  local line
  local -a candidates
  for line in "${(@f)$(PROGRAM __complete "${(@Q)words[2,CURRENT]}" 2>/dev/null)}"; do
    [[ -n $line ]] && candidates+=("${line%%$'\t'*}")
  done
  (( ${#candidates} )) && compadd -- "${candidates[@]}"
}

if [ "$funcstack[1]" = "FUNCTION" ]; then
  FUNCTION "$@"
fi
`

const bashCompletionScript = `# bash completion for PROGRAM, written by "PROGRAM completion bash". It asks
# "PROGRAM __complete" what to offer, so it stays in step with PROGRAM itself.
# Save it as PROGRAM under bash-completion's completions directory
# (~/.local/share/bash-completion/completions), or source it from ~/.bashrc.

FUNCTION() {
    local line
    COMPREPLY=()
    while IFS= read -r line; do
        line=${line%%$'\t'*}
        [[ -n $line ]] && COMPREPLY+=("$line")
    done < <(PROGRAM __complete "${COMP_WORDS[@]:1:COMP_CWORD}" 2>/dev/null)
}

complete -F FUNCTION PROGRAM
`

// runComplete is `<program> __complete <words…>`: args are the words typed
// after the program, the last the one being completed (empty at a new word).
// It prints the candidates that start with that word, one per line. It must
// be boring: it never prompts, writes a file, starts the daemon or opens the
// Keychain, prints nothing but candidates, and always succeeds; an error, or
// a position it does not know, offers nothing.
func runComplete(args []string, out io.Writer) {
	defer func() { _ = recover() }()
	// A refused remote.key would be explained on stderr (resolveRemoteGate).
	resolveRemoteGateQuietly()
	if len(args) == 0 {
		args = []string{""}
	}
	partial := args[len(args)-1]
	var lines strings.Builder
	for _, candidate := range completionCandidates(args[:len(args)-1], partial) {
		if strings.HasPrefix(candidate, partial) && candidate != "" && !strings.ContainsAny(candidate, " \t\r\n") {
			lines.WriteString(candidate + "\n")
		}
	}
	_, _ = io.WriteString(out, lines.String())
}

// completionKind is what the word being completed names.
type completionKind int

const (
	completeNothing completionKind = iota
	completeCommands
	completeClaudeVerbs
	completeCodexVerbs
	completeShells
	completeAddWords
	completeAddrWords
	completeAgentWords
	completeClaudeAccounts
	completeCodexAccounts
	completeAccounts
	completeServers
)

// completionPosition is the word after a folded command: what it names, and
// the options that command takes, offered for a word that starts with "-".
type completionPosition struct {
	kind    completionKind
	options []string
}

// Options offered at a word that starts with "-": the add options and
// --server.
var (
	codexAddFlags   = []string{"--device-auth", "--email"}
	claudeAddFlags  = []string{"--new", "--oauth", "--setup-token", "--token"}
	claudeAddrFlags = []string{"--new"}
	serverFlags     = []string{"--server"}
	firstFlags      = []string{"--until", "--off"}
)

// claudeAccountVerbs are the `sr claude` verbs whose first argument is a
// Claude profile, each with the name its help line shows. A verb whose name
// this machine's help does not show takes nothing here: move and push reach
// only a server, so a keyless machine refuses them as typos (PATCHES 17).
var claudeAccountVerbs = map[string]string{
	"addr": "addr", "login": "login", "remove": "remove", "rm": "remove",
	"rename": "rename", "env": "env", "reset": "reset", "first": "first", "switch": "switch",
	"use": "switch", "run": "run", "move": "move", "push": "push", "upload": "push",
}

// claudeAccountVerbOptions are the options offered after a Claude verb, by
// the name its help line shows.
var claudeAccountVerbOptions = map[string][]string{
	"addr": claudeAddrFlags, "login": claudeAddrFlags,
	"remove": serverFlags, "reset": serverFlags, "first": firstFlags,
}

// codexAccountArgumentVerbs are the bare Codex account commands whose
// argument is a Codex account (sr remove <account>, sr g [email]).
var codexAccountArgumentVerbs = map[string]bool{
	"remove": true, "rm": true, "switch": true, "use": true, "trace": true, "reset": true,
	"g": true, "gui": true, "gui-switch": true, "gui-use": true,
}

// completionValueOptions take the next word as their value, as
// firstPositional reads them.
var completionValueOptions = []string{"--server", "--email", "--token", "--until"}

// completionOptionRefusals are the options a parser refuses beside one
// already typed: --oauth (or its --login) and --token together.
var completionOptionRefusals = map[string][]string{
	"--oauth": {"--token"}, "--login": {"--token"}, "--token": {"--oauth", "--login"},
}

// endsWithUnknownOption reports typed ending in an option none of the tables
// above holds, and not as a value (--token -). The next word may be that
// option's value (codex -m, claude --account), a position a completion cannot
// know.
func endsWithUnknownOption(typed []string) bool {
	n := len(typed)
	if n == 0 || !strings.HasPrefix(typed[n-1], "-") || strings.Contains(typed[n-1], "=") ||
		(n > 1 && slices.Contains(completionValueOptions, typed[n-2])) {
		return false
	}
	for _, options := range [][]string{codexAddFlags, claudeAddFlags, claudeAddrFlags, serverFlags, firstFlags} {
		if slices.Contains(options, typed[n-1]) {
			return false
		}
	}
	return true
}

func completionCandidates(typed []string, partial string) []string {
	// After --, every word is the launched CLI's; after an option this does
	// not know, the word may be its value. Under claude or codex, an option
	// before the verb makes the words after it the launched CLI's: the
	// dispatch launches with them, or refuses an account verb after them.
	launchOption := len(typed) > 1 && (typed[0] == "claude" || typed[0] == "codex") && strings.HasPrefix(typed[1], "-")
	if slices.Contains(typed, "--") || endsWithUnknownOption(typed) || launchOption {
		return nil
	}
	if n := len(typed); n > 0 && slices.Contains(completionValueOptions, typed[n-1]) {
		switch typed[n-1] {
		case "--server":
			return completionServerNames()
		case "--email":
			if position, ok := completionPositionOf(typed[:n-1]); ok && slices.Contains(position.options, "--email") {
				return completionAccountNames(completeCodexAccounts)
			}
		}
		return nil
	}
	position, ok := completionPositionOf(typed)
	if !ok {
		return nil
	}
	// The options typed, --opt=value as --opt.
	given := map[string]bool{}
	for _, word := range typed {
		if strings.HasPrefix(word, "-") {
			given[strings.SplitN(word, "=", 2)[0]] = true
		}
	}
	if strings.HasPrefix(partial, "-") {
		var options []string
		for _, option := range position.options {
			refused := slices.ContainsFunc(completionOptionRefusals[option], func(other string) bool { return given[other] })
			if !given[option] && !refused && (option != "--server" || remoteUnlocked()) {
				options = append(options, option)
			}
		}
		return options
	}
	switch position.kind {
	case completeCommands:
		return programCommandWords()
	case completeClaudeVerbs:
		return claudeVerbWords()
	case completeCodexVerbs:
		return codexAccountVerbNames()
	case completeShells:
		return completionShells
	case completeAddWords:
		return shownWordsAfter("sr add")
	case completeAddrWords:
		return shownWordsAfter("sr addr")
	case completeAgentWords:
		return shownWordsAfter("sr agent")
	case completeServers:
		return completionServerNames()
	case completeAccounts:
		return append(completionAccountNames(completeClaudeAccounts), completionAccountNames(completeCodexAccounts)...)
	case completeClaudeAccounts, completeCodexAccounts:
		// The names this machine and its daemon hold are not that server's,
		// a Codex add pinned by --email takes no second email, and --new
		// says the name is a new one, which no name listed here is.
		if given["--server"] || given["--email"] || given["--new"] {
			return nil
		}
		return completionAccountNames(position.kind)
	}
	return nil
}

// completionPositionOf is the position after typed: its words with the
// options and their values taken out, folded as the dispatch folds them. A
// spelling the fold refuses has no position.
func completionPositionOf(typed []string) (completionPosition, bool) {
	var words []string
	for i := 0; i < len(typed); i++ {
		switch word := typed[i]; {
		case slices.Contains(completionValueOptions, word):
			i++
		case strings.HasPrefix(word, "-"):
		default:
			words = append(words, word)
		}
	}
	folded, err := foldAccountGrammar("sr", words)
	if err != nil {
		return completionPosition{}, false
	}
	return completionPositionAfter(folded), true
}

// completionPositionAfter is the position after the folded words, read in
// the case the dispatch reads them: the command word and a Claude verb as
// typed, a Codex account word in any case. The fold has already made the
// words it moves canonical.
func completionPositionAfter(words []string) completionPosition {
	if len(words) == 0 {
		return completionPosition{kind: completeCommands}
	}
	verb, rest := words[0], words[1:]
	switch verb {
	case "completion":
		if len(rest) == 0 {
			return completionPosition{kind: completeShells}
		}
	case "addr":
		if len(rest) == 0 {
			return completionPosition{kind: completeAddrWords}
		}
	case "agent":
		if len(rest) == 0 {
			return completionPosition{kind: completeAgentWords}
		}
	case "status":
		if len(rest) == 0 {
			return completionPosition{kind: completeAccounts}
		}
	case "add":
		if len(rest) == 0 {
			return completionPosition{kind: completeAddWords}
		}
		kind, options := completeCodexAccounts, codexAddFlags
		switch rest[0] {
		case "codex":
		case "claude":
			kind, options = completeClaudeAccounts, claudeAddFlags
		default:
			return completionPosition{}
		}
		if len(rest) > 1 {
			kind = completeNothing
			// A positional email is the pin; --email beside it is refused.
			options = slices.DeleteFunc(slices.Clone(options), func(option string) bool { return option == "--email" })
		}
		return completionPosition{kind: kind, options: options}
	case "claude":
		if len(rest) == 0 {
			return completionPosition{kind: completeClaudeVerbs}
		}
		shown, ok := claudeAccountVerbs[rest[0]]
		if !ok || !slices.Contains(claudeVerbWords(), shown) {
			return completionPosition{}
		}
		position := completionPosition{options: claudeAccountVerbOptions[shown]}
		switch args := rest[1:]; {
		case len(args) == 0:
			position.kind = completeClaudeAccounts
		case len(args) == 1 && (shown == "move" || shown == "push"):
			position.kind = completeServers
		}
		return position
	case "codex":
		if len(rest) == 0 {
			return completionPosition{kind: completeCodexVerbs}
		}
		if verb := strings.ToLower(rest[0]); verb == "reset" || verb == "first" {
			position := completionPosition{options: claudeAccountVerbOptions[verb]}
			if len(rest) == 1 {
				position.kind = completeCodexAccounts
			}
			return position
		}
	default:
		if codexAccountArgumentVerbs[verb] && len(rest) == 0 {
			return completionPosition{kind: completeCodexAccounts}
		}
	}
	return completionPosition{}
}

// shownWordsAfter is the words this machine's help shows right after prefix
// (`sr add` -> codex, claude, grok), sorted.
func shownWordsAfter(prefix string) []string {
	shown := helpCommandWords(visibleUsageText("sr"), prefix)
	for word := range helpCommandWords(srRunner{}.helpText(), prefix) {
		shown[word] = true
	}
	words := make([]string, 0, len(shown))
	for word := range shown {
		words = append(words, word)
	}
	slices.Sort(words)
	return words
}

// completionServerNames is the configured servers, read from servers.json
// without the legacy store migration, and none without remote.key (PATCHES
// 17).
func completionServerNames() []string {
	if !remoteUnlocked() {
		return nil
	}
	file, err := defaultSRServerStore(accounts.DefaultCodexStoreForReadOnlyInspection()).load()
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(file.Servers))
	for _, server := range file.Servers {
		names = append(names, server.Name)
	}
	return names
}

// completionAccountNames is the Claude profiles or the Codex accounts this
// machine holds, by the name a command takes: a profile's name, a Codex
// account's login email and never its stored key (PATCHES §87). They are
// read from the on-disk registries, without the legacy store migration and
// without a credential, and from this machine's daemon when it answers in
// time (daemonAccountNames); on a machine with remote.key, also the names
// its daemon's peers hold (daemonPeerAccountNames, PATCHES 17).
func completionAccountNames(kind completionKind) []string {
	var names []string
	if kind == completeClaudeAccounts {
		for _, profile := range agentclaude.DefaultStoreForReadOnlyInspection().ListProfiles() {
			names = append(names, profile.Name)
		}
	} else if stored, err := accounts.DefaultCodexStoreForReadOnlyInspection().ListStoredReadOnly(); err == nil {
		for _, account := range stored {
			if account.ProviderOrDefault() == accounts.ProviderCodex && !account.IsAPIKey() {
				names = append(names, account.LoginEmail())
			}
		}
	}
	// One budget for both reads, which run at once.
	ctx, cancel := context.WithTimeout(context.Background(), completionDaemonBudget)
	defer cancel()
	var claude, codex, peerClaude, peerCodex []string
	var wg sync.WaitGroup
	wg.Go(func() { claude, codex = daemonAccountNames(ctx) })
	if remoteUnlocked() {
		wg.Go(func() { peerClaude, peerCodex = daemonPeerAccountNames(ctx) })
	}
	wg.Wait()
	if kind == completeClaudeAccounts {
		names = append(append(names, claude...), peerClaude...)
	} else {
		names = append(append(names, codex...), peerCodex...)
	}
	return uniqueSortedNames(names, kind == completeCodexAccounts)
}

// uniqueSortedNames sorts names and keeps one of each, ignoring case. A Codex
// name without an @ is a stored key standing in for a login with no email,
// and is left out.
func uniqueSortedNames(names []string, emailsOnly bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range names {
		name = strings.TrimSpace(name)
		lower := strings.ToLower(name)
		if name == "" || seen[lower] || (emailsOnly && !strings.Contains(name, "@")) {
			continue
		}
		seen[lower] = true
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// completionDaemonBudget bounds the one read of this machine's daemon a
// completion makes: a key press does not wait on a daemon that is slow.
const completionDaemonBudget = 300 * time.Millisecond

// daemonAccountNames is the Claude profiles and Codex login emails this
// machine's daemon serves, which may be a store other than the one on disk
// here (the systemd service's). It is GET /_subrouter/accounts, which the
// daemon answers its own machine with no credential: a listing of the accounts it
// has loaded that refreshes nothing and reaches no other machine
// (handleAccounts). /_subrouter/peers/usage-status is not read: it starts a
// read of each peer's usage, which can make the peer sweep its accounts.
func daemonAccountNames(ctx context.Context) (claude, codex []string) {
	var listed []struct {
		ID       string            `json:"id"`
		Provider accounts.Provider `json:"provider"`
		AuthMode accounts.AuthMode `json:"auth_mode"`
		Email    string            `json:"email"`
	}
	if !daemonGet(ctx, "/_subrouter/accounts", &listed) {
		return nil, nil
	}
	for _, account := range listed {
		switch {
		case account.Provider == accounts.ProviderClaude:
			claude = append(claude, account.ID)
		case account.Provider == accounts.ProviderCodex && account.AuthMode == accounts.AuthModeOAuth:
			codex = append(codex, account.Email)
		}
	}
	return claude, codex
}

// daemonPeerAccountNames is the Claude and Codex names this machine's
// daemon's peers hold, from the usage bodies its peer link last read
// (proxy.PeerAccountNamesPath): the route starts no read of a peer, reads no
// credential, and names a Codex account by its login email or label, never
// its stored key. A daemon from before the route answers 404, and nothing is
// added.
func daemonPeerAccountNames(ctx context.Context) (claude, codex []string) {
	var listed []proxy.PeerAccountName
	if !daemonGet(ctx, proxy.PeerAccountNamesPath, &listed) {
		return nil, nil
	}
	for _, account := range listed {
		switch account.Provider {
		case accounts.ProviderClaude:
			claude = append(claude, account.Name)
		case accounts.ProviderCodex:
			codex = append(codex, account.Name)
		}
	}
	return claude, codex
}

// daemonGet decodes a GET of path on this machine's daemon, with no credential, into into. Any failure, a daemon address off loopback,
// or no answer before ctx ends is false; nothing here starts the daemon.
func daemonGet(ctx context.Context, path string, into any) bool {
	base := localBaseURL()
	if !loopbackEndpoint(base) {
		return false
	}
	target, err := url.Parse(base)
	if err != nil {
		return false
	}
	target.Path, target.RawPath, target.RawQuery, target.Fragment = path, "", "", ""
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return false
	}
	client := localDaemon().requestClient
	if client == nil {
		client = &http.Client{
			Transport:     &http.Transport{DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false
	}
	return json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(into) == nil
}

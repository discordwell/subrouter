package main

// Tab completion. The owner asked for it on 2026-12-19 with "did you mean", wanting "just a little convenient not a huge thing": no
// new dependency, no state file, no setting.
//
// `sr completion zsh|bash` prints a script that is a thin shim, as cobra's are: it asks the hidden `sr __complete <words so far…>`
// what to offer and offers what that prints. __complete reads the table of commands (commands.go), as the dispatch does.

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

// completionProgramPattern is a program name a script can register for and
// call without quoting.
var completionProgramPattern = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)

// completionCommand is `<program> completion <shell>`: the script for the
// program typed on out, and nothing else.
func completionCommand(program string, args []string, out io.Writer) error {
	if len(args) != 1 || !slices.Contains(completionShells, args[0]) {
		return errors.New(usageOf(program, "completion"))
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

// completionCandidates is what may stand after the words typed: the next word of a command, a name in the place where the command
// takes one, or for a word that begins with a dash one of its options.
func completionCandidates(typed []string, partial string) []string {
	c, rest := find("sr", typed)
	if len(typed) > 0 && (c == nil || c.words == "@") {
		return nextWords(typed...) // sr addr, which is no command by itself
	}
	asOption := strings.HasPrefix(partial, "-")
	if len(typed) == 0 && !asOption {
		return nextWords()
	}
	if c.is(hidden) || c.gone != "" || c.is(launch) && len(rest) > 0 {
		return nil // what follows is the agent's
	}
	options, given, place := c.options(), map[string]bool{}, 0
	for i := 0; i < len(rest); i++ {
		word, value, valued := strings.Cut(rest[i], "=")
		if !strings.HasPrefix(word, "-") {
			place++
			continue
		}
		at := slices.IndexFunc(options, func(o option) bool { return o.name == word })
		if at < 0 {
			return nil // the next word may be its value, and behind -- all are somebody else's
		}
		given[word] = true
		if options[at].value == "" || valued && value != "" {
			continue
		}
		if i++; i == len(rest) {
			switch word {
			case "--server":
				return completionServerNames()
			case "--email":
				return completionAccountNames(accounts.ProviderCodex)
			}
			return nil
		}
	}
	if asOption {
		var offered []string
		for _, option := range options {
			if !given[option.name] && (option.name != "--email" || place == 0) {
				offered = append(offered, option.name)
			}
		}
		return offered
	}
	places := strings.Fields(c.args)
	if place == len(rest) && (place > 0 || !strings.Contains(c.args, "<account>") && !strings.Contains(c.args, "<email>")) {
		if next := nextWords(typed...); len(next) > 0 {
			return next
		}
	}
	if place >= len(places) {
		return nil
	}
	var offered []string
	for _, kind := range strings.Split(strings.Trim(places[place], "[]"), "|") {
		switch {
		case kind == "<box>":
			offered = append(offered, completionServerNames()...)
		case given["--server"] || given["--email"] || given["--new"]:
			// The names here are not that box's, one email is enough, and a new name is none that is there.
		case kind == "<email>":
			offered = append(offered, completionAccountNames(accounts.ProviderCodex)...)
		case kind == "<account>":
			provider, _, _ := strings.Cut(c.words, " ")
			switch providerOf(provider) {
			case "claude":
				offered = append(offered, completionAccountNames(accounts.ProviderClaude)...)
			case "codex":
				offered = append(offered, completionAccountNames(accounts.ProviderCodex)...)
			case "":
				offered = append(append(offered, completionAccountNames(accounts.ProviderClaude)...), completionAccountNames(accounts.ProviderCodex)...)
			}
		case !strings.HasPrefix(kind, "<"):
			offered = append(offered, kind)
		}
	}
	return offered
}

// completionServerNames is the boxes that this machine's daemon knows, when it answers in time.
func completionServerNames() (names []string) {
	ctx, cancel := context.WithTimeout(context.Background(), completionDaemonBudget)
	defer cancel()
	boxes, _ := srRunner{}.boxes(ctx)
	for _, box := range boxes {
		names = append(names, box.Name)
	}
	return names
}

// completionAccountNames is the Claude profiles or the Codex accounts this
// machine holds, by the name a command takes: a profile's name, a Codex
// account's login email and never its stored key (PATCHES §87). They are
// read from the on-disk registries, without the legacy store migration and
// without a credential, and from this machine's daemon when it answers in
// time (daemonAccountNames); also the names its
// boxes hold (daemonPeerAccountNames).
func completionAccountNames(provider accounts.Provider) []string {
	var names []string
	if provider == accounts.ProviderClaude {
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
	if knowsABox() {
		wg.Go(func() { peerClaude, peerCodex = daemonPeerAccountNames(ctx) })
	}
	wg.Wait()
	if provider == accounts.ProviderClaude {
		names = append(append(names, claude...), peerClaude...)
	} else {
		names = append(append(names, codex...), peerCodex...)
	}
	return uniqueSortedNames(names, provider == accounts.ProviderCodex)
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
	for _, account := range peerAccountNames(ctx) {
		switch account.Provider {
		case accounts.ProviderClaude:
			claude = append(claude, account.Name)
		case accounts.ProviderCodex:
			codex = append(codex, account.Name)
		}
	}
	return claude, codex
}

func peerAccountNames(ctx context.Context) (listed []proxy.PeerAccountName) {
	if !daemonGet(ctx, proxy.PeerAccountNamesPath, &listed) {
		return nil
	}
	return listed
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

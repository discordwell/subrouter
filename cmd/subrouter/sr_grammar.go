package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/agents/claude"
)

// The account grammar's one fold (PATCHES §22, §46.11, §136).
//
// Provider first always works: `sr <provider> <verb>`. Several verb-first
// spellings with a provider word mean the same command, and the owner's rule
// is to FOLD them into the form the dispatch reads, never to refuse them.
// foldAccountGrammar is the only place a provider word moves. runForProgram,
// srRunner.run (which is how `cx` reaches it) and the login-session gate all
// call it, so the three cannot disagree on what a spelling means.

// The Codex account verbs live in two tables: codexAddWords and
// codexBareAccountVerbs below, which fold out of `sr codex <verb>`, and
// codexAccountCommands (sr_codex_migrate.go), answered under `sr codex`
// itself. codexAccountVerbNames lists both. Every `sr` command is
// directSRCommands (main.go) and every Claude verb is
// claudeManagementSubcommands (serverfallback.go).

// codexAddWords fold `sr codex <word>` into `sr add codex`: the name, then its
// alias.
var codexAddWords = []string{"add", "addr"}

// codexBareAccountVerbs are the Codex account commands spelled bare (`sr
// list`), each a name and then its aliases. `sr codex <verb>` folds to the
// bare verb; so does `sr <verb> codex`, which used to read the provider word
// as an account selector.
var codexBareAccountVerbs = [][]string{
	{"list", "ls"}, {"remove", "rm"}, {"switch", "use"},
	{"pick"}, {"import"}, {"trace"}, {"usage"}, {"status"},
}

// isCodexBareAccountVerb reports whether word, lower-cased, is a name or an
// alias of codexBareAccountVerbs.
func isCodexBareAccountVerb(word string) bool {
	for _, verb := range codexBareAccountVerbs {
		if slices.Contains(verb, word) {
			return true
		}
	}
	return false
}

// codexAccountVerbNames is every Codex account command by its name, in the
// order the launcher's refusal lists them: add and the bare verbs, which fold
// out of `sr codex <verb>`, then codexAccountCommands. A verb added to either
// table is listed with no other edit.
func codexAccountVerbNames() []string {
	names := []string{codexAddWords[0]}
	for _, verb := range codexBareAccountVerbs {
		names = append(names, verb[0])
	}
	for _, command := range codexAccountCommands() {
		names = append(names, command.verb)
	}
	return names
}

// claudeVerbFirstVerbs fold `sr <verb> claude …` into `sr claude <verb> …`.
// Read bare, `sr remove claude work` took "claude" for a Codex account
// selector, matched it as a substring of a Codex login and removed that record.
var claudeVerbFirstVerbs = map[string]bool{
	"list": true, "ls": true, "remove": true, "rm": true, "switch": true, "use": true,
	"pick": true, "status": true,
}

// foldAccountGrammar rewrites a verb-first or provider-first spelling of an
// account command into the form the dispatch reads, on the lower-cased first
// two words:
//
//	codex add|addr …, addr codex|openai|chatgpt …  ->  add codex …
//	add openai|chatgpt …                           ->  add codex …
//	claude add …, add anthropic …                  ->  add claude …
//	addr claude|anthropic …                        ->  claude addr …
//	reset <provider> …                             ->  <provider> reset …
//	codex <bare verb> …                            ->  <bare verb> …
//	<bare verb> codex|openai|chatgpt …             ->  <bare verb> …
//	<claude verb> claude|anthropic …               ->  claude <claude verb> …
//	codex <email>, that word alone                 ->  <email>
//
// Every Codex add is the same browser OAuth login with a refresh token, so
// `addr` on Codex is `add`. Anything else is returned as it came. The fold is
// idempotent: it repeats until nothing moves (`codex list codex` takes two
// steps), and every step shortens the arguments or lands on a form no rule
// reads. It never changes the caller's slice.
//
// A spelling that names both providers is refused, never folded: each rule
// moves one provider's word, so applying both let the later word win, and
// `sr codex remove claude work` removed the Claude profile. The words it
// reads are those the rules move and the account slot of the form it folds
// to (accountSlotProviders). program names the command in the refusal.
func foldAccountGrammar(program string, args []string) ([]string, error) {
	typed := args
	named := map[string]bool{}
	for {
		next, provider, moved := foldAccountGrammarOnce(args)
		if !moved {
			break
		}
		named[provider] = true
		args = next
	}
	for _, provider := range accountSlotProviders(args) {
		named[provider] = true
	}
	if named["codex"] && named["claude"] {
		// A keyless machine has no --server (PATCHES 17), and the refusal
		// would echo it: the flag is a typo there, as it is in the spelling
		// that names one provider.
		if !remoteUnlocked() && hasServerFlag(typed) {
			return nil, errors.New("unknown flag: --server")
		}
		return nil, namesBothProvidersError(program, typed)
	}
	return args, nil
}

// foldAccountGrammarOnce applies the first rule that reads args, and says
// which provider's word it moved.
func foldAccountGrammarOnce(args []string) ([]string, string, bool) {
	if len(args) < 2 {
		return args, "", false
	}
	first, second := strings.ToLower(args[0]), strings.ToLower(args[1])
	rest := args[2:]
	with := func(head ...string) []string { return append(head, rest...) }
	switch {
	case first == "codex" && slices.Contains(codexAddWords, second),
		first == "addr" && codexProviderWords[second]:
		return with("add", "codex"), "codex", true
	case first == "add" && codexProviderWords[second] && (args[0] != "add" || args[1] != "codex"):
		// One provider word for every add, so team and hosted storage, which
		// read only "codex", take `sr add openai` as this machine's pool does.
		return with("add", "codex"), "codex", true
	case first == "add" && claudeProviderWords[second] && (args[0] != "add" || args[1] != "claude"):
		return with("add", "claude"), "claude", true
	case first == "claude" && second == "add":
		return with("add", "claude"), "claude", true
	case first == "addr" && claudeProviderWords[second]:
		return with("claude", "addr"), "claude", true
	case first == "reset" && claudeProviderWords[second]:
		return with("claude", "reset"), "claude", true
	case first == "reset" && codexProviderWords[second]:
		return with("codex", "reset"), "codex", true
	case first == "codex" && isCodexBareAccountVerb(second):
		return with(second), "codex", true
	case isCodexBareAccountVerb(first) && codexProviderWords[second]:
		return with(first), "codex", true
	case claudeVerbFirstVerbs[first] && claudeProviderWords[second]:
		return with("claude", first), "claude", true
	case first == "codex" && len(args) == 2 && isAccountSelectorWord(args[1]):
		// `sr <email>` is the account's own view; with any other word after
		// it, the email is part of a Codex prompt.
		return args[1:], "codex", true
	}
	return args, "", false
}

// isAccountSelectorWord reports a word `sr <word>` reads as an account: it
// names one with an @, and a prompt has a space or more words.
func isAccountSelectorWord(word string) bool {
	return strings.Contains(word, "@") && !strings.HasPrefix(word, "-") && !strings.ContainsAny(word, " \t\r\n")
}

// providerOf is the provider a provider word names, "codex" or "claude", or
// "" for any other word.
func providerOf(word string) string {
	switch lower := strings.ToLower(word); {
	case codexProviderWords[lower]:
		return "codex"
	case claudeProviderWords[lower]:
		return "claude"
	}
	return ""
}

// accountSlotProviders is the providers a folded account command names: its
// own (`add <provider>`, `claude <verb>`, `codex reset`) and a provider word
// in its account slot, right after a verb the fold reads, when an account
// follows it (`sr claude remove codex work`). Alone in the slot, or before an
// option, the word is the account's name: the Claude store refuses provider
// words only for new profiles, so an older one may be called codex. A bare
// Codex verb names no provider of its own, and a verb the fold does not read
// (help, move, push, rename) has no slot here.
func accountSlotProviders(args []string) []string {
	if len(args) < 2 {
		return nil
	}
	first, second := strings.ToLower(args[0]), strings.ToLower(args[1])
	own, slot := "", 2
	switch {
	case first == "add":
		own = providerOf(second)
	case first == "claude" && foldReadsVerb(second):
		own = "claude"
	case first == "codex" && foldReadsVerb(second):
		own = "codex"
	case isCodexBareAccountVerb(first):
		slot = 1
	default:
		return nil
	}
	if slot+1 < len(args) && !strings.HasPrefix(args[slot+1], "-") {
		return []string{own, providerOf(args[slot])}
	}
	return []string{own}
}

// foldReadsVerb reports a verb, lower-cased, that the fold reads beside a
// provider word: add, addr, reset and the bare verbs of either provider.
func foldReadsVerb(verb string) bool {
	return slices.Contains(codexAddWords, verb) || verb == "reset" || isCodexBareAccountVerb(verb) || claudeVerbFirstVerbs[verb]
}

// isCodexVerb reports whether word is a Codex account verb: the fold's or
// codexAccountCommands'. isClaudeVerb reports a `sr claude` verb.
func isCodexVerb(word string) bool {
	word = strings.ToLower(word)
	_, answered := lookupCodexAccountCommand(word)
	return slices.Contains(codexAddWords, word) || isCodexBareAccountVerb(word) || answered
}

func isClaudeVerb(word string) bool {
	_, ok := claudeManagementSubcommands[strings.ToLower(word)]
	return ok
}

// isClaudeCommandWord reports a verb `sr claude` dispatches: a Claude verb,
// or run and proxy, the two that launch and so are not
// claudeManagementSubcommands.
func isClaudeCommandWord(word string) bool {
	return isClaudeVerb(word) || word == "run" || word == "proxy"
}

// isClaudeCommandWordAsTyped is isClaudeCommandWord in the case the dispatch
// matches: exactly as typed.
func isClaudeCommandWordAsTyped(word string) bool {
	_, ok := claudeManagementSubcommands[word]
	return ok || word == "run" || word == "proxy"
}

// A "did you mean" offers only a command the dispatch would accept here
// (PATCHES §136): its candidates are the tables above, less every word no help
// text this machine shows names. That drops aliases (ls, rm, use), internal
// verbs (breadcrumbs, why) and, on a machine with no remote.key, every remote
// command and server-only Claude verb, which the shown help strips (PATCHES
// 17). A suggestion is only ever printed; nothing runs it.

// srCommandWords is every first word `sr` offers: directSRCommands, and codex,
// the launcher runForProgram dispatches before them.
func srCommandWords() []string {
	shown := helpCommandWords(visibleUsageText("sr"), "sr")
	for word := range helpCommandWords(srRunner{}.helpText(), "sr") {
		shown[word] = true
	}
	var words []string
	for word := range shown {
		if isDirectSRCommand(word) || word == "codex" {
			words = append(words, word)
		}
	}
	slices.Sort(words)
	return words
}

// programCommandWords is every first word `sr` and `subrouter` offer:
// srCommandWords, and completion, which runForProgram answers itself and
// srRunner.run (`cx`) does not, as the help they print names it.
func programCommandWords() []string {
	words := srCommandWords()
	if helpCommandWords(visibleUsageText("sr"), "sr")["completion"] {
		words = append(words, "completion")
	}
	slices.Sort(words)
	return words
}

// claudeVerbWords is every `sr claude` verb offered the same way.
func claudeVerbWords() []string {
	var words []string
	for word := range helpCommandWords(claudeHelpText(), "sr claude") {
		if isClaudeCommandWord(word) {
			words = append(words, word)
		}
	}
	slices.Sort(words)
	return words
}

// helpCommandWords is the words a help text shows right after prefix at the
// start of a line, each alternative of `a|b` on its own. A placeholder
// (<name>, [args]) or an option is no word.
func helpCommandWords(text, prefix string) map[string]bool {
	head := strings.Fields(prefix)
	words := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) <= len(head) || !slices.Equal(fields[:len(head)], head) {
			continue
		}
		for _, word := range strings.Split(fields[len(head)], "|") {
			if commandWordPattern.MatchString(word) {
				words[word] = true
			}
		}
	}
	return words
}

var commandWordPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// srHelpColumn is where srHelp's descriptions start, after "  sr " and a
// command of up to 19 more characters; a longer command has its description
// on the next line.
const srHelpColumn = 24

// helpForProgram is help text written for sr, as srHelp holds it, laid out
// for the program typed: each sr word becomes program, and each continuation
// line moves as far as the command lines did, so it stays under their text.
func helpForProgram(program, text string) string {
	if program == "sr" {
		return text
	}
	column := strings.Repeat(" ", srHelpColumn)
	moved := strings.Repeat(" ", srHelpColumn+len(program)-len("sr"))
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if rest, ok := strings.CutPrefix(line, column); ok {
			line = moved + rest
		}
		lines[i] = srWordPattern.ReplaceAllStringFunc(line, func(word string) string {
			return strings.Replace(word, "sr", program, 1)
		})
	}
	return strings.Join(lines, "\n")
}

// srWordPattern is the program's name in help text: sr as a word of its own.
var srWordPattern = regexp.MustCompile(`(^|[ (])sr\b`)

// refusalNear is the refusal of a mistyped command word, message, ending with
// the command it was likely meant to be: prefix and the one of candidates the
// word is a near miss of. It is nil when the word is an option or a near miss
// of no single candidate.
func refusalNear(message, word, prefix string, candidates []string) error {
	if strings.HasPrefix(word, "-") {
		return nil
	}
	command, ok := commandNearMiss(word, candidates)
	if !ok {
		return nil
	}
	return errors.New(message + didYouMean(prefix+command))
}

// unknownAccountCommand is srRunner's refusal of a first word it does not
// dispatch (`cx stauts`): the command it was likely meant to be, or the help.
func (r srRunner) unknownAccountCommand(word string) error {
	message := fmt.Sprintf("unknown account command %q", word)
	if refusal := refusalNear(message, word, r.programOrSubrouter()+" ", srCommandWords()); refusal != nil {
		return refusal
	}
	return fmt.Errorf("%s\n%s", message, r.helpText())
}

// claudeVerbTypo refuses `sr claude <word>` when word is a near miss of one
// Claude verb and no profile answers to it: one line and the verb it was
// likely meant to be, before any launch path starts the daemon (PATCHES
// §136). A word a profile answers to launches that profile, as before, and a
// word near no verb goes on as before. A verb in another case (`sr claude
// LIST`) is refused whatever profile answers to it: the dispatch matches
// verbs as typed, so it was a launch, of Claude, on whichever profile
// contains the word.
func (r srRunner) claudeVerbTypo(args []string) error {
	if len(args) == 0 || isClaudeCommandWordAsTyped(args[0]) || strings.ContainsAny(args[0], " \t\r\n") {
		return nil
	}
	program := r.programOrSubrouter()
	message := "unknown command: " + program + " claude " + args[0]
	refusal := refusalNear(message, args[0], program+" claude ", claudeVerbWords())
	if !strings.HasPrefix(args[0], "-") && isClaudeCommandWord(strings.ToLower(args[0])) {
		if refusal != nil {
			return refusal
		}
		// An alias, or a verb this machine's help does not show: no guess
		// to offer (PATCHES 17), and still no launch.
		return fmt.Errorf("%s\n%s", message, claudeHelpText())
	}
	if refusal == nil {
		return nil
	}
	if _, found, err := claude.DefaultStore().MatchProfile(args[0]); found || err != nil {
		return nil
	}
	return refusal
}

// codexVerbNearMiss is the Codex account verb a word under `sr codex` was
// likely meant to be, the one case where a guess changes what runs: the
// launcher would send the word to Codex as its prompt. So it is narrow: a word
// of two letters or more, one edit from exactly one account verb of three
// letters or more. The caller has ruled out an option and a word the real
// Codex CLI knows.
func codexVerbNearMiss(word string) (string, bool) {
	if len([]rune(word)) < 2 || strings.ContainsAny(word, " \t\r\n") {
		return "", false
	}
	var verbs []string
	for _, verb := range codexAccountVerbNames() {
		if len(verb) >= 3 {
			verbs = append(verbs, verb)
		}
	}
	closest := closestNames(word, verbs, func(distance, _ int) bool { return distance == 1 })
	if len(closest) != 1 {
		return "", false
	}
	return closest[0], true
}

// namesBothProvidersError refuses a spelling that names both providers and
// offers it under each provider that has its verb: typed without its
// provider words, and with the verb in lower case, the one case the dispatch
// reads every Claude verb in (`sr claude LIST` is refused; only add, which the
// fold reads, is taken in any case). A Codex add takes only an email, so it
// is offered only for one, or for none. With --server only
// reset takes the flag under both providers; any other verb's offer would be
// retired or refuse the flag, and offering just the provider whose form works
// would steer a removal to it, so such a spelling gets no offer.
func namesBothProvidersError(program string, typed []string) error {
	refusal := fmt.Sprintf("`%s %s` names two providers, Codex and Claude; name one", program, strings.Join(typed, " "))
	verb, end := "", len(typed)
	for i, word := range typed {
		if providerOf(word) != "" {
			continue
		}
		if verb != "" {
			end = i
			break
		}
		verb = word
	}
	if hasServerFlag(typed) && !strings.EqualFold(verb, "reset") {
		return errors.New(refusal)
	}
	command := strings.Join(append([]string{strings.ToLower(verb)}, typed[end:]...), " ")
	account := firstPositional(typed[end:])
	var offers []string
	if isCodexVerb(verb) && (!slices.Contains(codexAddWords, strings.ToLower(verb)) || account == "" || isBareEmail(account)) {
		offers = append(offers, "`"+program+" codex "+command+"`")
	}
	if isClaudeVerb(verb) {
		offers = append(offers, "`"+program+" claude "+command+"`")
	}
	return fmt.Errorf("%s: %s", refusal, strings.Join(offers, " or "))
}

// codexWordsWithNoCodexMeaning read as account commands (each is a `sr
// claude` verb) but are neither a Codex account command nor a word the real
// Codex CLI knows, so `sr codex <word>` would hand the word to Codex as its
// prompt.
var codexWordsWithNoCodexMeaning = map[string]bool{
	"rename": true, "move": true, "push": true, "upload": true, "env": true,
}

// codexLauncher runs `<program> codex …` (args[0] is "codex") once the fold
// has taken the account commands out: the Codex launcher, except for such a
// word or an account command after the launcher's own options, which get one
// line and the way to send the word as a prompt anyway. The word is the one
// the launcher would read first, after the options it skips
// (codexFirstPositionalAt). runForProgram (`sr`, `subrouter`) and
// srRunner.run (`cx`) both end here.
func codexLauncher(program string, args []string) error {
	launch := args[1:]
	i := codexFirstPositionalAt(launch)
	if i < 0 {
		return codex(launch)
	}
	word := launch[i]
	asPrompt := strings.Join(append(append([]string{program, "codex"}, launch[:i]...), "--", word), " ")
	switch {
	case codexWordsWithNoCodexMeaning[strings.ToLower(word)]:
		return fmt.Errorf("`%s codex %s` is not a Codex account command (those are: %s). To send \"%s\" to Codex as a prompt: %s",
			program, word, strings.Join(codexAccountVerbNames(), ", "), word, asPrompt)
	case isCodexVerb(word):
		// Only ever after options: the fold and the dispatch take `sr codex
		// <verb>` before the launcher is reached.
		return fmt.Errorf("`%s codex %s` puts Codex options before the account command %s; run it without them: %s. "+
			"To send \"%s\" to Codex as a prompt: %s", program, strings.Join(launch, " "), word,
			strings.Join(append([]string{program, "codex"}, launch[i:]...), " "), word, asPrompt)
	case i == 0 && !isKnownCodexCommand(word):
		// `sr codex ad <email>` was sent to Codex as the prompt "ad <email>".
		if verb, ok := codexVerbNearMiss(word); ok {
			return fmt.Errorf("%q is not a Codex account command%s\nTo send %q to Codex as a prompt: %s",
				word, didYouMean(program+" codex "+verb), word, asPrompt)
		}
	}
	return codex(launch)
}

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
)

// How a command line finds its row in the table (commands.go), and what a line is told that has none.

// run is also how internal/edge starts the program in its lab.
func run(args []string) error {
	return runForProgram("subrouter", args)
}

// runForProgram does what was typed after the program's name.
func runForProgram(program string, args []string) error {
	r := srRunner{program: program, in: os.Stdin, out: os.Stdout, errOut: os.Stderr, client: &http.Client{Timeout: 120 * time.Second}}
	return r.run(context.Background(), args)
}

// run does one command line. Every one comes through here.
func (r srRunner) run(ctx context.Context, args []string) error {
	program := r.programOrSubrouter()
	c, args, err := readLine(program, args)
	if err != nil {
		return err
	}
	passesOn := c.is(hidden) && c.is(launch) // to run again, for cx, or to what a shell, a hook or an agent of ours calls
	if !passesOn {
		if err := leaveCodexSharedHome(); err != nil {
			return err
		}
	}
	if c.run == nil || asksForHelp(c, args) {
		return r.printPage(ctx, c)
	}
	if !c.is(loggedOut) {
		if err := refuseInUnusableLoginSession(program, c.words); err != nil {
			return err
		}
	}
	// Not before the gate: to find the pool's own store may bring an older one over.
	if r.store.Dir == "" {
		if c.store != nil {
			r.store = c.store()
		} else if !passesOn && !c.is(quiet) {
			r.store = accounts.DefaultCodexStore()
		}
	}
	// The environment names the machine for this one command, before the storage that this machine is set to: a box takes what it
	// can do, and "local" keeps every command here. A shared server where this user works takes them without being named.
	_, shared := sharedServer(explicitServerTarget())
	if c.box != nil && (shared || explicitServerTarget() != "" && !explicitLocalServerTarget()) {
		server, ok, err := r.selectedRemoteServer()
		if err != nil {
			// A name that is no box ends the command: the accounts here are not the ones that it is for.
			return fmt.Errorf("%w; nothing was done. SUBROUTER_CODEX_SERVER=local before the command runs it on this machine", err)
		}
		if ok {
			return c.box(r, ctx, server, args)
		}
	}
	if c.team != nil && !shared && !explicitLocalServerTarget() {
		stored, err := cloudModeConfig()
		if err != nil {
			return fmt.Errorf("load credential storage: %w", err)
		}
		if source := stored.EffectiveCredentialSource(); source == broker.CredentialSourceTeam || source == broker.CredentialSourceHosted {
			return c.team(r, ctx, args)
		}
	}
	return c.run(r, ctx, args)
}

// readLine is the command that a line names and what stands after its words, or why the line is refused before anything is done.
func readLine(program string, typed []string) (*command, []string, error) {
	c, args := find(program, typed)
	switch {
	case c == nil:
		return nil, nil, unknownCommand(program, nil, typed[0])
	case c.gone != "":
		return nil, nil, goneError(strings.Join(append([]string{program}, typed[:len(typed)-len(args)]...), " "), c)
	}
	if err := namesBothProviders(program, typed, c, args); err != nil {
		return nil, nil, err
	}
	if len(args) > 0 && c.args == "" && !c.is(launch|ownFlags) && len(c.options()) == 0 && !asksForHelp(c, args) {
		return nil, nil, unknownCommand(program, c, args[0])
	}
	return c, args, nil
}

// find is the row whose words a line begins with, as many as fit, and what stands after them. Words are read as they are typed.
// Behind codex, and with a provider behind the verb, the case does not matter. Behind claude it does, but for add: there a word may
// be the name of a login (claudeVerbTypo).
func find(program string, typed []string) (*command, []string) {
	if len(typed) == 0 {
		if program == "sr" {
			return index[""], nil
		}
		return index["help"], nil
	}
	switch first := typed[0]; {
	case strings.Contains(first, "@"): // an account, by its email
		return index["@"], typed
	case strings.EqualFold(first, "codex") && len(typed) == 2 && isAccountSelectorWord(typed[1]): // the same, and no prompt
		return index["@"], typed[1:]
	case first == "--json" && len(typed) == 1: // upstream's, for the page that sr alone prints
		return index["status"], typed
	case program != "sr" && index["subrouter "+first] != nil: // sr accounts is the team's
		return index["subrouter "+first], typed[1:]
	}
	for n := min(3, len(typed)); n > 0; n-- {
		words := strings.Join(typed[:n], " ")
		if len(strings.Fields(words)) != n { // a blank word, or a prompt
			continue
		}
		if lower := strings.ToLower(words); n > 1 && (providerOf(typed[0]) == "codex" || providerOf(typed[1]) != "" || lower == "claude add") {
			words = lower
		}
		if c := index[words]; c != nil {
			return c, typed[n:]
		}
	}
	return nil, typed
}

// isAccountSelectorWord reports a word that names an account by its email. A prompt has a space or more words.
func isAccountSelectorWord(word string) bool {
	return strings.Contains(word, "@") && !strings.HasPrefix(word, "-") && !strings.ContainsAny(word, " \t\r\n")
}

// providerOf is the provider that a word names, in any case and by any of its names.
func providerOf(word string) string {
	for provider, names := range providerNames {
		if slices.Contains(names, strings.ToLower(word)) {
			return provider
		}
	}
	return ""
}

// asksForHelp is whether a line only wants the command explained: --help, -help or -h among the command's own words, or help right
// after them. `sr pick --help` used to pick, and `sr daemon stop --help` to stop the daemon. What stands behind --, or belongs to an
// agent, is not read, and Codex prints its own.
func asksForHelp(c *command, args []string) bool {
	if len(args) == 0 || c.is(hidden) || c.words == "codex" {
		return false
	}
	if args[0] == "help" && (!c.is(launch) || len(c.below()) > 0) {
		return true
	}
	if c.is(launch) {
		args = args[:1]
	}
	if end := slices.Index(args, "--"); end >= 0 {
		args = args[:end]
	}
	return slices.ContainsFunc(args, func(word string) bool { return word == "--help" || word == "-help" || word == "-h" })
}

// namesBothProviders refuses a line that names one provider for its command and the other where the account stands. The later word
// once won: `sr codex remove claude work` removed a Claude login. Alone in that place the word is a name, since a Claude login may
// be called codex, but a Codex account is never called claude.
func namesBothProviders(program string, typed []string, c *command, args []string) error {
	if !c.is(either) || len(args) == 0 {
		return nil
	}
	provider, verb, two := strings.Cut(c.words, " ")
	if !two {
		provider, verb = "codex", c.words
	}
	other := providerOf(args[0])
	alone := len(args) == 1 || strings.HasPrefix(args[1], "-")
	if other == "" || other == provider || alone && (two || other != "claude") {
		return nil
	}
	var offers []string
	for _, provider := range []string{"codex", "claude"} {
		if index[provider+" "+verb] != nil {
			offers = append(offers, "`"+strings.Join(append([]string{program, provider, verb}, args[1:]...), " ")+"`")
		}
	}
	return fmt.Errorf("`%s %s` names two providers; name one: %s", program, strings.Join(typed, " "), strings.Join(offers, " or "))
}

func goneError(typed string, c *command) error {
	return refusedCommand(fmt.Sprintf("`%s` is gone. Now: %s", typed, c.gone))
}

// unknownCommand refuses a word that is no command, with the one that it was likely meant to be. below is the command that it
// stands behind, nil for the first word.
func unknownCommand(program string, below *command, word string) error {
	message, before := fmt.Sprintf("unknown command %q", word), program+" "
	var known []string
	if below == nil {
		known = nextWords()
	} else {
		message = fmt.Sprintf("unknown command: %s %s %s", program, below.words, word)
		before = program + " " + below.words + " "
		for _, c := range below.below() {
			known = append(known, strings.TrimPrefix(c.words, below.words+" "))
		}
		if len(known) == 0 {
			message = fmt.Sprintf("%s %s takes no %q", program, below.words, word)
			if providerOf(word) == "codex" && isKnownCodexCommand(below.words) { // sr logout codex would end the session at cmux.com
				message += didYouMean(program + " codex " + below.words)
			}
			return errors.New(message)
		}
	}
	if meant, ok := commandNearMiss(word, known); ok && !strings.HasPrefix(word, "-") {
		return errors.New(message + didYouMean(before+meant))
	}
	if below != nil {
		return fmt.Errorf("%s. There are: %s", message, strings.Join(known, ", "))
	}
	for _, c := range rows() { // sr move, for sr claude move
		if strings.HasSuffix(c.words, " "+word) && c.shown() {
			return errors.New(message + didYouMean(before+c.words))
		}
	}
	return fmt.Errorf("%s. %s help all shows every one", message, program)
}

// rows is the table without its sections.
func rows() (all []*command) {
	for _, section := range table {
		for i := range section.rows {
			all = append(all, &section.rows[i])
		}
	}
	return all
}

// shown is whether help, Tab and suggestions bring a command up.
func (c *command) shown() bool {
	return !c.is(hidden) && c.gone == "" && (!c.is(needsBox) || knowsABox())
}

// below are the commands whose words begin with this one's.
func (c *command) below() (all []*command) {
	for _, row := range rows() {
		if c.words != "" && strings.HasPrefix(row.words, c.words+" ") && row.shown() {
			all = append(all, row)
		}
	}
	return all
}

// nextWords is what may stand right after these words of a command, each by the name that help shows.
func nextWords(before ...string) (next []string) {
	for _, c := range rows() {
		if !c.shown() || strings.HasPrefix(c.words, "subrouter ") {
			continue
		}
		for _, spelling := range append(c.turned(c.words), c.words) {
			words := strings.Fields(spelling)
			if n := len(before); len(words) > n && slices.Equal(words[:n], before) && !slices.Contains(next, words[n]) {
				next = append(next, words[n])
			}
		}
	}
	slices.Sort(next)
	return next
}

// claudeVerbTypo refuses `sr claude <word>` when no login here or on a box has that name, before any launch starts the daemon, and
// Claude with the word as its task: with the verb that it was likely meant to be, with what there is now for a word that is gone, or
// with the verbs that there are. A verb in another case is refused whatever login has that name.
func (r srRunner) claudeVerbTypo(ctx context.Context, args []string) error {
	if len(args) == 0 || index["claude "+args[0]] != nil || strings.HasPrefix(args[0], "-") || strings.ContainsAny(args[0], " \t\r\n") {
		return nil
	}
	program, word, lower := r.programOrSubrouter(), args[0], strings.ToLower(args[0])
	if c := index["claude "+lower]; c != nil {
		unknown := fmt.Sprintf("unknown command: %s claude %s", program, word)
		if c.shown() {
			unknown += didYouMean(program + " " + c.words)
		}
		return errors.New(unknown)
	}
	if _, found, err := claude.DefaultStore().MatchProfile(word); found || err != nil {
		return nil
	}
	if _, near := commandNearMiss(word, nextWords("claude")); !near {
		if boxClaudeAccount(ctx, word) != "" {
			return nil
		}
		if old := index[lower]; old != nil && old.gone != "" {
			return goneError(program+" claude "+word, old)
		}
	}
	return unknownCommand(program, index["claude"], word)
}

// codexLauncher starts Codex, except for a word that is no prompt: a command that stands behind Codex's options, a verb that
// only sr claude has, a word that is gone, or one letter from a verb. Codex would take it for its task, and that is a paid turn.
// Each gets one line, with the way to send the word all the same. The word is the one that the launcher itself would read first
// (codexFirstPositionalAt).
func codexLauncher(program string, args []string) error {
	i := codexFirstPositionalAt(args)
	if i < 0 {
		return codex(args)
	}
	word := args[i]
	lower := strings.ToLower(word)
	refuse := func(format string, said ...any) error {
		asPrompt := strings.Join(slices.Concat([]string{program, "codex"}, args[:i], []string{"--", word}), " ")
		return fmt.Errorf(format+"\nTo send %q to Codex as a prompt: %s", append(said, word, asPrompt)...)
	}
	switch claudes, old := index["claude "+lower], index[lower]; {
	case index["codex "+lower] != nil:
		return refuse("`%s codex %s` puts Codex's options before the command %s. Run it without them: %s", program, strings.Join(args, " "), lower,
			strings.Join(append([]string{program, "codex"}, args[i:]...), " "))
	case isKnownCodexCommand(word):
	case claudes != nil && !claudes.is(launch):
		return refuse("`%s codex %s` is no command. There are: %s", program, word, strings.Join(nextWords("codex"), ", "))
	case old != nil && old.gone != "":
		return refuse("%w", goneError(program+" codex "+word, old))
	case i == 0:
		if verb, ok := codexVerbNearMiss(word); ok { // or `sr codex ad <email>` is a prompt
			return refuse("%q is not a Codex account command%s", word, didYouMean(program+" codex "+verb))
		}
	}
	return codex(args)
}

// codexVerbNearMiss is the verb that a word under `sr codex` was likely meant to be, the one case where a guess changes what runs.
// So it is narrow: a word of two letters or more, one edit from exactly one verb of three letters or more.
func codexVerbNearMiss(word string) (string, bool) {
	if len([]rune(word)) < 2 || strings.ContainsAny(word, " \t\r\n") {
		return "", false
	}
	verbs := slices.DeleteFunc(nextWords("codex"), func(verb string) bool { return len(verb) < 3 })
	closest := closestNames(word, verbs, func(distance, _ int) bool { return distance == 1 })
	if len(closest) != 1 {
		return "", false
	}
	return closest[0], true
}

// option is one line of a command's page that begins with a dash.
type option struct{ name, value string }

var (
	optionLine = regexp.MustCompile(`(?m)^(-{1,2}[A-Za-z][a-z-]*)((?:\S| \S)*)  +\S`)
	serverLine = regexp.MustCompile(`(?m)^--server .*\n?`)
)

// explained is the rest of a command's page, without --server on a machine that knows no box.
func (c *command) explained() string {
	if knowsABox() {
		return c.more
	}
	return serverLine.ReplaceAllString(c.more, "")
}

func (c *command) options() (all []option) {
	for _, m := range optionLine.FindAllStringSubmatch(c.explained(), -1) {
		all = append(all, option{m[1], m[2]})
	}
	return all
}

// usageOf is the line that says how a command is typed. words are its row's.
func usageOf(program, words string) string {
	c := index[words]
	line := strings.TrimSpace(program + " " + strings.TrimPrefix(c.words, "subrouter "))
	if c.args != "" {
		line += " " + c.args
	}
	for _, option := range c.options() {
		if !strings.Contains(c.args, option.name) {
			line += " [" + option.name + option.value + "]"
		}
	}
	return "usage: " + line
}

func (r srRunner) usageError(words string) error {
	return errors.New(usageOf(r.programOrSubrouter(), words))
}

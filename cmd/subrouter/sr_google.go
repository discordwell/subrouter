package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/agentrun"
	"github.com/discordwell/subrouter/internal/agy"
)

// googleAdd has Google's own program sign an account in, in a folder of its own, and has sr choose it from then on. For an account that
// is there already it is a new sign-in.
func (r srRunner) googleAdd(_ context.Context, args []string) error {
	flags := optionsOf("google add")
	yes := flags.Bool("yes", false, "")
	names, err := parseFlagsAnywhere(flags, args)
	if err != nil {
		return askedWrongly(err)
	}
	if len(names) > 1 {
		return askedWrongly(r.usageError("google add"))
	}
	book := agy.Accounts()
	account := freeGoogleName(book)
	if len(names) == 1 {
		if account, err = agy.Named(names[0]); err != nil {
			return askedWrongly(err)
		}
	}
	known := book.Has(account)
	if !account.IsOwn() {
		switch err := agy.KeptApart(); {
		case errors.Is(err, agy.ErrNotHere):
			return fmt.Errorf("%w. Google's Antigravity CLI comes from antigravity.google/docs/install", err)
		case err != nil:
			return fmt.Errorf("%w, so nobody was signed in", err)
		}
		if !book.Asked && !*yes {
			if err := r.askForSeveral(); err != nil {
				return err
			}
		}
		if err := errors.Join(agy.Agree(), account.Link()); err != nil {
			return err
		}
	}
	fmt.Fprintf(r.out, "Google's program signs %s in. Choose the account for it on Google's page.\n\n", account)
	left := runAgy(account, "login")
	in, said := account.SignedIn()
	fmt.Fprintln(r.out)
	if !in {
		if !known {
			account.Unlink()
		}
		if said != "" {
			said = ": " + lastLineOf(said)
		}
		return fmt.Errorf("nobody signed in, so nothing was changed%s", said)
	}
	if known && left != nil { // the sign-in that was there before may be the one that Google has closed
		return fmt.Errorf("the sign-in did not end well, so %s stays as it was: %w", account, left)
	}
	if err := account.Keep(); err != nil {
		return err
	}
	ask := []string{account.String()}
	if !account.IsOwn() && agy.Own.Last().Old() {
		ask = append(ask, agy.Own.String())
	}
	askAgy(ask) // sr shows what each has left from now on
	program := r.programOrSubrouter()
	fmt.Fprintf(r.out, "%s is signed in. %[2]s gemini, %[2]s agent gemini and %[2]s image choose between %s from now on, and %[2]s shows what each has left.\n",
		account, program, wordsOr(agy.Accounts().Every()))
	if by := agy.Accounts().Stopped; by != "" {
		fmt.Fprintf(r.out, "Google has closed %s, so the accounts beside agy's own stand still until: %s google resume\n", by, program)
	}
	return nil
}

// askForSeveral asks once, before the first account beside agy's own.
func (r srRunner) askForSeveral() error {
	if !readerIsTerminal(r.in) {
		return errors.New("nothing was added. At a terminal it asks first, and --yes answers")
	}
	fmt.Fprint(r.out, "It is your own decision whether Google's terms allow you several accounts. Add another one? [y/N] ")
	answer, ended, err := readAnswerLine(r.in)
	if ended {
		fmt.Fprintln(r.out)
	}
	if err != nil {
		return err
	}
	if answer = strings.ToLower(asTyped(answer)); answer != "y" && answer != "yes" {
		return errors.New("nothing was added")
	}
	return nil
}

func freeGoogleName(book agy.Book) agy.Account {
	for n := 2; ; n++ {
		if a := agy.Account(fmt.Sprintf("google-%d", n)); !book.Has(a) {
			return a
		}
	}
}

func wordsOr(accounts []agy.Account) string {
	var names []string
	for _, a := range accounts {
		names = append(names, a.String())
	}
	if last := len(names) - 1; last > 0 {
		return strings.Join(names[:last], ", ") + " and " + names[last]
	}
	return names[0]
}

func lastLineOf(text string) string { return text[strings.LastIndex(text, "\n")+1:] }

func (r srRunner) googleRemove(_ context.Context, args []string) error {
	if len(args) != 1 {
		return askedWrongly(r.usageError("google remove"))
	}
	account, err := agy.Named(args[0])
	if err != nil {
		return askedWrongly(err)
	}
	book := agy.Accounts()
	switch {
	case account.IsOwn():
		return fmt.Errorf("agy is the login that Google's program has itself. To sign it out: %s agy logout", r.programOrSubrouter())
	case !book.Has(account):
		return fmt.Errorf("no Google account %s is here, only %s", account, wordsOr(book.Every()))
	case agy.Running()[account] > 0: // a program that runs would write a renewed login down again
		return fmt.Errorf("%d of its chats run now, so %s was not removed. End them first", agy.Running()[account], account)
	}
	if err := account.Remove(); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Removed %s and its login here. Its conversations stay in %s.\n", account, account.Folder())
	return nil
}

func (r srRunner) googleResume(_ context.Context, args []string) error {
	if len(args) != 0 {
		return askedWrongly(r.usageError("google resume"))
	}
	by, err := agy.GoOn()
	if err != nil {
		return err
	}
	if by == "" {
		fmt.Fprintln(r.out, "No account stands still.")
		return nil
	}
	book := agy.Accounts()
	fmt.Fprintf(r.out, "These take work again: %s.\n", wordsOr(book.Open()))
	for _, a := range book.Every() {
		if why, fix := book.Bars(a); why != "" {
			fmt.Fprintf(r.out, "%s. What mends it: %s\n", why, fix)
		}
	}
	return nil
}

// gemini starts Google's program on the account that the router would choose, or on that of the conversation that is named. Without
// another account beside agy's own, and for a command that is no chat, it is agy as it is.
func (r srRunner) gemini(_ context.Context, args []string) error {
	account, err := geminiAccount(args)
	var refusal *agentrun.Refusal
	if errors.As(err, &refusal) {
		if refusal.Fix != "" {
			err = fmt.Errorf("%w. What mends it: %s", err, refusal.Fix)
		}
		return codedFailure{err, refusal.Code}
	}
	if err != nil {
		return err
	}
	defer account.Chat()()
	if account != "" {
		defer account.Used()
		fmt.Fprintf(r.errOut, "On %s.\n", account)
	}
	return runAgy(account, args...)
}

func geminiAccount(args []string) (agy.Account, error) {
	if len(agy.Accounts().Further) == 0 || len(args) > 0 && (!strings.HasPrefix(args[0], "-") || slices.Contains([]string{"-h", "--help", "-help", "--version", "-version"}, args[0])) {
		return "", nil
	}
	if conversation, named := wordOf(args, "conversation", "resume", "r"); named {
		if account, found := agy.Of(conversation); found {
			return account, agentrun.GoogleGoesOn(account)
		}
		return "", nil // agy says itself that there is none
	}
	if _, goesOn := wordOf(args, "continue", "c"); goesOn {
		if dir, err := os.Getwd(); err == nil {
			if account, found := agy.LastIn(dir); found {
				return account, agentrun.GoogleGoesOn(account)
			}
		}
	}
	model, _ := wordOf(args, "model")
	if model == "" {
		model = "gemini" // it is what agy starts with
	}
	return agentrun.GoogleAccount(model)
}

// wordOf is what stands behind one of these options of agy's, which takes one dash or two, and a space or a sign of equality.
func wordOf(args []string, names ...string) (value string, there bool) {
	for i, arg := range args {
		if arg == "--" {
			break
		}
		name, value, joined := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		if !strings.HasPrefix(arg, "-") || !slices.Contains(names, name) {
			continue
		}
		if !joined && i+1 < len(args) {
			value = args[i+1]
		}
		return value, true
	}
	return "", false
}

// runAgy starts Google's program in the person's terminal, on one of the accounts.
func runAgy(account agy.Account, words ...string) error {
	return nakedIn(account.Env(os.Environ()), append([]string{agy.Program}, account.Words(words...)...))
}

// agyItself is Google's program as it is. Who signs in there again has opened a closed account.
func agyItself(_ srRunner, _ context.Context, args []string) error {
	err := runAgy(agy.Own, args...)
	if len(args) > 0 && args[0] == "login" && err == nil && agy.Accounts().Closed[agy.Own] != "" {
		return agy.Own.Keep()
	}
	return err
}

// askAgy is the process that a look leaves behind: it asks what is left on these accounts.
func askAgy(names []string) {
	apart := error(nil)
	if slices.ContainsFunc(names, func(name string) bool { return !agy.Account(name).IsOwn() }) {
		apart = agy.KeptApart()
	}
	done := make(chan struct{})
	for _, name := range names {
		go func() {
			if a := agy.Account(name); a.IsOwn() || apart == nil {
				_, _ = a.Ask()
			}
			done <- struct{}{}
		}()
	}
	for range names {
		<-done
	}
}

// startItself is this program again, as a process of its own that nobody waits for.
func startItself(words ...string) {
	self, err := os.Executable()
	if err != nil {
		return
	}
	child := exec.Command(self, words...)
	child.Dir = os.TempDir() // not in the folder of the person, who may want it gone
	agy.Apart(child)
	_ = child.Start()
}

package agentrun

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/agy"
	"github.com/discordwell/subrouter/internal/proxy"
)

// GoogleAccount is the account of Google's program on which a chat, a run or a picture with this model begins, as the router would
// choose it. Once every account is spent it is a Refusal with the time at which the first is back, and nobody asks Google before that.
// It is "", the login that agy has, as long as nobody has added an account, and where this agy does not keep accounts apart.
func GoogleAccount(model string) (agy.Account, error) {
	book := agy.Accounts()
	if len(book.Further) == 0 {
		return "", nil
	}
	if err := agy.KeptApart(); errors.Is(err, agy.ErrNotHere) {
		return "", notHere(err)
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "%v. So only the login that agy has itself is used.\n", err)
		return "", nil
	}
	open := book.Open()
	usage, err := figures(open, model)
	if err != nil {
		return "", err
	}
	if now := agy.Accounts(); len(now.Closed) > len(book.Closed) { // Google has just said so of one that was asked
		open = now.Open()
		maps.DeleteFunc(usage, func(a agy.Account, _ agy.Usage) bool { why, _ := now.Bars(a); return why != "" })
		book = now
	}
	if len(open) == 0 {
		return "", barred(book, agy.Own)
	}
	if len(usage) == 0 {
		return "", &Refusal{ExitOwner, "nobody is signed in to agy or to another Google account here", "agy login"}
	}
	chosen, err := proxy.PickGoogle(usage, model, time.Now())
	if err != nil {
		return "", err
	}
	if _, spent := usage[chosen].Spent(model); !spent {
		return chosen, chosen.Link()
	}
	// A spent account goes behind every other, so they all are.
	first, back := chosen, agy.Limit{}
	for a, u := range usage {
		if limit, is := u.Spent(model); is && !limit.BackAt.IsZero() && (back.BackAt.IsZero() || limit.BackAt.Before(back.BackAt)) {
			first, back = a, limit
		}
	}
	if back.ID == "" {
		back, _ = usage[chosen].Spent(model)
	}
	return "", &Refusal{ExitNoPool, "no Google account here has anything left. The first that is back is " + first.String() + ": " + geminiSpent(back), ""}
}

// figures is what each of these accounts has left, without those where nobody is signed in any more. It asks anew, all at once, where
// the last answer is too old to choose by, and never about a limit that is used up until a time that it knows.
func figures(accounts []agy.Account, model string) (map[agy.Account]agy.Usage, error) {
	var mu sync.Mutex
	var all sync.WaitGroup
	var missing error
	usage := map[agy.Account]agy.Usage{}
	for _, a := range accounts {
		all.Go(func() {
			u, err := a.Last(), error(nil)
			if limit, spent := u.Spent(model); u.Old() && !(spent && !limit.BackAt.IsZero()) {
				u, err = a.Ask()
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, agy.ErrNotHere):
				missing = notHere(err)
			case !errors.Is(err, agy.ErrSignedOut):
				usage[a] = u // without a new answer the old one, which counts for nothing once it is too old
			}
		})
	}
	all.Wait()
	return usage, missing
}

func notHere(err error) error {
	return &Refusal{ExitOwner, err.Error(), "install Google's Antigravity CLI (antigravity.google/docs/install), then agy login"}
}

// barred is the refusal of an account that takes nothing now, or nil.
func barred(book agy.Book, a agy.Account) error {
	if why, fix := book.Bars(a); why != "" {
		return &Refusal{ExitOwner, why, fix}
	}
	return nil
}

// GoogleGoesOn refuses a conversation that can't go on where it lies, in the folder of its account.
func GoogleGoesOn(a agy.Account) error {
	if err := barred(agy.Accounts(), a); err != nil || a.IsOwn() {
		return err
	}
	switch err := agy.KeptApart(); {
	case errors.Is(err, agy.ErrNotHere):
		return notHere(err)
	case err != nil:
		return &Refusal{ExitOwner, err.Error() + ", so a conversation of " + a.String() + " can't go on", "take another version of agy"}
	}
	return a.Link()
}

// googleServes refuses a turn on an account that could not answer now.
func googleServes(a agy.Account, model string) error {
	if err := GoogleGoesOn(a); err != nil {
		return err
	}
	if limit, is := a.Last().Spent(model); is && !limit.BackAt.IsZero() {
		return &Refusal{ExitNoPool, geminiSpent(limit), ""} // nobody asks again before that
	}
	usage, err := a.Ask()
	switch {
	case errors.Is(err, agy.ErrNotHere):
		return notHere(err)
	case errors.Is(err, agy.ErrClosed):
		return barred(agy.Accounts(), a)
	case errors.Is(err, agy.ErrSignedOut) && a.IsOwn():
		return &Refusal{ExitOwner, err.Error(), "agy login"}
	case errors.Is(err, agy.ErrSignedOut):
		return &Refusal{ExitOwner, "nobody is signed in to " + a.String() + " any more", "sr google add " + a.String()}
	}
	if limit, is := usage.Spent(model); is && err == nil { // without a new answer the old one has been looked at above
		return &Refusal{ExitNoPool, geminiSpent(limit), ""}
	}
	return nil
}

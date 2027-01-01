package agy

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/storepath"
)

// Account is a Google account of the person's: the login that agy has by itself, or a folder of agy's beside it with a login of its own.
// Google's program signs each of them in and alone reads what it writes there.
type Account string

// Own is the login that agy has by itself. An empty Account is the same one, from before there were others.
const Own Account = "agy"

const (
	// folderOption has agy keep its login, conversations and logs in another folder of ~/.gemini, and inFiles has it keep the login
	// there as a file, where a Keychain would have one for all folders. Google documents neither (1.6.7, docs/known-issues.md), so
	// KeptApart looks at each start whether they still do that.
	folderOption = "--app_data_dir="
	inFiles      = "AGY_CLI_FORCE_FILE_TOKEN_STORAGE"
	// inFilesByUs marks that inFiles was set here and not by the person.
	inFilesByUs = "SR_AGY_LOGIN_IN_FILE"

	loginFile = "antigravity-oauth-token"
	look      = "look" // the name of KeptApart's folder, which agy never makes
)

// carried is what Google's documents call the person's own in agy's folder. Each account has a link to it.
var carried = []string{"settings.json", "keybindings.json", "skills", "themes", "mcp"}

var (
	ErrMixed  = errors.New("this version of agy does not keep Google accounts apart (docs/known-issues.md)")
	ErrClosed = errors.New("Google has closed the account")
)

var goodName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// Named is the account of this name, which can lead nowhere out of ~/.gemini.
func Named(name string) (Account, error) {
	if !goodName.MatchString(name) || name == look {
		return "", fmt.Errorf("%q can't name an account: it takes small letters, digits and -, at most 32 of them", name)
	}
	return Account(name), nil
}

// IsOwn is whether this is agy's own login.
func (a Account) IsOwn() bool { return a == "" || a == Own }

func (a Account) String() string {
	if a.IsOwn() {
		return string(Own)
	}
	return string(a)
}

// Folder is where agy keeps what belongs to the account.
func (a Account) Folder() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.DevNull // nothing can be found or made below it, where "" would be the folder that somebody is in
	}
	return filepath.Join(home, ".gemini", a.folderName())
}

func (a Account) folderName() string {
	if a.IsOwn() {
		return "antigravity-cli"
	}
	return "antigravity-cli-" + string(a)
}

// Words are words for agy on this account.
func (a Account) Words(words ...string) []string {
	if a.IsOwn() {
		return words
	}
	return append([]string{folderOption + a.folderName()}, words...)
}

// Env is env for agy on this account. What another account needs is taken out again for agy's own login: an agent on one may start
// another on that, which would then look for its login in a file.
func (a Account) Env(env []string) []string {
	has := func(name string) bool {
		return slices.ContainsFunc(env, func(entry string) bool { return strings.HasPrefix(entry, name+"=") })
	}
	ours := has(inFilesByUs)
	persons := has(inFiles) && !ours
	env = slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return name == inFilesByUs || name == inFiles && (ours || !a.IsOwn())
	})
	switch {
	case a.IsOwn():
		return env
	case persons:
		return append(env, inFiles+"=true")
	}
	return append(env, inFiles+"=true", inFilesByUs+"=1")
}

// Link gives the account what the person has set for agy. Where agy has put a file of its own in the place of a link, that stays.
func (a Account) Link() error {
	if a.IsOwn() {
		return nil
	}
	if err := os.MkdirAll(a.Folder(), 0o700); err != nil {
		return err
	}
	for _, name := range carried {
		if _, err := os.Stat(filepath.Join(Own.Folder(), name)); err != nil {
			continue
		}
		if err := os.Symlink(filepath.Join("..", Own.folderName(), name), filepath.Join(a.Folder(), name)); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

// Unlink takes the links away again, and the folder if nothing else is in it.
func (a Account) Unlink() {
	for _, name := range carried {
		path := filepath.Join(a.Folder(), name)
		if to, err := os.Readlink(path); err == nil && to == filepath.Join("..", Own.folderName(), name) {
			_ = os.Remove(path)
		}
	}
	_ = os.Remove(a.Folder())
}

// Book is what is written down here of the person's Google accounts: their names and what Google said, and nothing of a login.
type Book struct {
	Further []Account          `json:"further,omitempty"` // the accounts beside agy's own, as they were added
	Asked   bool               `json:"asked,omitempty"`   // the person has said that they want several
	Closed  map[Account]string `json:"closed,omitempty"`  // Google's words, until the account is signed in again
	// Stopped is the account whose closing has all further ones stand still until the person says go on. It stands apart from that
	// account, or to remove the account would lift it.
	Stopped Account `json:"stopped,omitempty"`
	// Here is a word that this machine has drawn for itself. agy on two machines may be two Google accounts, and nothing here knows
	// whose a login is, so the IDs of the accounts have that word in them.
	Here string `json:"here,omitempty"`
}

// ID is the account's own among those of all machines.
func (b Book) ID(a Account) string {
	if b.Here == "" {
		return a.String()
	}
	return a.String() + "@" + b.Here
}

// drawHere gives this machine its word, once.
func drawHere() {
	if Accounts().Here == "" {
		word := make([]byte, 4)
		_, _ = rand.Read(word)
		_ = change(func(b *Book) { b.Here = cmp.Or(b.Here, hex.EncodeToString(word)) })
	}
}

func bookFile() string { return filepath.Join(storepath.StateDir(), "google-accounts.json") }

// Accounts is the book as it stands.
func Accounts() Book {
	book, _ := readBook()
	return book
}

func readBook() (b Book, err error) {
	body, err := os.ReadFile(bookFile())
	if errors.Is(err, os.ErrNotExist) {
		return Book{}, nil
	}
	if err == nil {
		err = json.Unmarshal(body, &b)
	}
	if err != nil {
		return Book{}, fmt.Errorf("the list of Google accounts can't be read: %w", err)
	}
	return b, nil
}

func change(how func(*Book)) error {
	lock, err := fsutil.LockFile(context.Background(), bookFile()+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	book, err := readBook()
	if err != nil {
		return err
	}
	if book.Closed == nil {
		book.Closed = map[Account]string{}
	}
	how(&book)
	body, err := json.Marshal(book)
	if err != nil {
		return err
	}
	return fsutil.ReplaceFile(bookFile(), body, 0o600)
}

// Agree writes down that the person wants several accounts, so that nobody asks again.
func Agree() error { return change(func(b *Book) { b.Asked = true }) }

// GoOn lifts the stop after a closed account, and says whose closing it was.
func GoOn() (by Account, err error) {
	err = change(func(b *Book) { by, b.Stopped = b.Stopped, "" })
	return by, err
}

// Every is every account, agy's own first.
func (b Book) Every() []Account { return append([]Account{Own}, b.Further...) }

// Has is whether the account is one of them.
func (b Book) Has(a Account) bool { return a.IsOwn() || slices.Contains(b.Further, a) }

// Bars is why an account takes nothing now, and what mends it. It is "" for one that takes work.
func (b Book) Bars(a Account) (why, fix string) {
	switch {
	case !b.Has(a):
		return a.String() + " is no longer one of the Google accounts here", "sr google add " + a.String()
	case b.Closed[Account(a.String())] != "":
		if fix = "sr google add " + a.String(); b.Stopped != "" {
			fix += " signs it in again, and sr google resume has the others go on"
		}
		return "Google has closed " + a.String() + ": " + b.Closed[Account(a.String())], fix
	case !a.IsOwn() && b.Stopped != "":
		return "Google has closed " + b.Stopped.String() + ", and the other accounts beside agy's own stand still since then", "sr google resume"
	}
	return "", ""
}

// Open is the accounts that take work now.
func (b Book) Open() (open []Account) {
	for _, a := range b.Every() {
		if why, _ := b.Bars(a); why == "" {
			open = append(open, a)
		}
	}
	return open
}

// Closing is what Google says in something of agy's when it has closed the account, or "".
func Closing(said string) string {
	for _, line := range strings.Split(said, "\n") {
		if small := strings.ToLower(line); strings.Contains(small, "tos_violation") || strings.Contains(small, "violation of terms of service") {
			words := []rune(strings.TrimSpace(line))
			return string(words[:min(len(words), 300)])
		}
	}
	return ""
}

// Close takes the account out with Google's words, and has every further one stand still.
func (a Account) Close(words string) error {
	return change(func(b *Book) {
		if b.Closed[Account(a.String())] = words; len(b.Further) > 0 {
			b.Stopped = Account(a.String())
		}
	})
}

// SignedIn is whether Google's program says that somebody is signed in there, and what it said otherwise. With an API key in the
// person's settings it says so where nobody is (1.6.7), so a further account needs its login file too. The file is not opened.
func (a Account) SignedIn() (yes bool, said string) {
	ctx, cancel := context.WithTimeout(context.Background(), Patience)
	defer cancel()
	answer, err := a.say(ctx, "login", "--status")
	if err == nil && !a.IsOwn() {
		if _, err = os.Stat(filepath.Join(a.Folder(), loginFile)); err != nil {
			answer = "agy has written no login for " + a.String() + ". Does it work with an API key (modelProvider in its settings)?"
		}
	}
	return err == nil, strings.TrimSpace(answer)
}

// Keep writes down an account that somebody has just signed in.
func (a Account) Keep() error {
	return change(func(b *Book) {
		if !b.Has(a) {
			b.Further = append(b.Further, a)
		}
		delete(b.Closed, Account(a.String()))
	})
}

// Remove takes a further account out: its login, the links and its figures. Its conversations stay. agy's own logout is not asked,
// since nobody knows whether that touches the Keychain too.
func (a Account) Remove() error {
	if err := os.Remove(filepath.Join(a.Folder(), loginFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	a.Unlink()
	_ = os.Remove(a.file())
	return change(func(b *Book) {
		b.Further = slices.DeleteFunc(b.Further, func(other Account) bool { return other == a })
		delete(b.Closed, a)
	})
}

// LoginFiles are the files in which agy keeps logins here. An agent has no business with them.
func LoginFiles() []string {
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(Own.Folder()), Own.folderName()+"*", loginFile))
	return files
}

// KeptApart asks agy for the login of a folder that nobody has signed in. Any other answer than that nobody has means that the option
// or the variable does nothing any more, and then each account would be agy's own login.
func KeptApart() error {
	ctx, cancel := context.WithTimeout(context.Background(), Patience)
	defer cancel()
	said, err := Account(look).say(ctx, "login", "--status")
	var ended *exec.ExitError
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return ErrNotHere
	case errors.As(err, &ended) && ended.ExitCode() == 1 && strings.Contains(said, notSignedIn):
		return nil
	}
	return ErrMixed
}

// Of is the account in whose folder a conversation lies.
func Of(conversation string) (Account, bool) {
	if conversation == "" || filepath.Base(conversation) != conversation {
		return "", false
	}
	for _, a := range folders() {
		if _, err := os.Stat(filepath.Join(a.Folder(), "conversations", conversation+".db")); err == nil {
			return a, true
		}
	}
	return "", false
}

// LastIn is the account of the last conversation that somebody had in dir, which agy's --continue goes on with. agy has one for each
// of its folders (cache/last_conversations.json, 1.6.7).
func LastIn(dir string) (last Account, found bool) {
	var when time.Time
	for _, a := range folders() {
		var of map[string]string
		body, _ := os.ReadFile(filepath.Join(a.Folder(), "cache", "last_conversations.json"))
		if json.Unmarshal(body, &of) != nil || of[dir] == "" {
			continue
		}
		for _, file := range []string{of[dir] + ".db", of[dir] + ".db-wal"} {
			if info, err := os.Stat(filepath.Join(a.Folder(), "conversations", file)); err == nil && info.ModTime().After(when) {
				last, found, when = a, true, info.ModTime()
			}
		}
	}
	return last, found
}

// folders is every account that has a folder of agy's, also one that was removed: its conversations are still there.
func folders() (all []Account) {
	found, _ := filepath.Glob(filepath.Join(filepath.Dir(Own.Folder()), Own.folderName()+"*"))
	for _, path := range found {
		if name, further := strings.CutPrefix(filepath.Base(path), Own.folderName()+"-"); further {
			if a, err := Named(name); err == nil {
				all = append(all, a)
			}
		} else if filepath.Base(path) == Own.folderName() {
			all = append(all, Own)
		}
	}
	return all
}

func chats() string { return filepath.Join(storepath.StateDir(), "agy-chats") }

// Chat writes down that this process has a chat, a run or a picture under way on the account, until ends is called. The file has the
// name of the process, and is held for as long as that lives: a number alone would count again once the system gives it to another.
func (a Account) Chat() (ends func()) {
	forgetChats()
	path := filepath.Join(chats(), fmt.Sprintf("%s.%d", a, os.Getpid()))
	held, err := fsutil.LockFile(context.Background(), path)
	if err != nil {
		return func() {} // then it is not counted
	}
	return func() {
		_ = held.Close()
		_ = os.Remove(path)
	}
}

// Running is how many chats, runs and pictures are under way, by account.
func Running() map[Account]int {
	count := map[Account]int{}
	files, _ := os.ReadDir(chats())
	for _, file := range files {
		name, _, _ := strings.Cut(file.Name(), ".")
		lock, err := fsutil.TryLockFile(filepath.Join(chats(), file.Name()))
		if errors.Is(err, fsutil.ErrLockHeld) {
			count[Account(name)]++
		} else if err == nil {
			_ = lock.Close()
		}
	}
	return count
}

// forgetChats removes what a process that was killed has left. A file that is younger may be one that is about to be held.
func forgetChats() {
	files, _ := os.ReadDir(chats())
	for _, file := range files {
		path := filepath.Join(chats(), file.Name())
		if info, err := file.Info(); err != nil || time.Since(info.ModTime()) < time.Minute {
			continue
		}
		if lock, err := fsutil.TryLockFile(path); err == nil {
			_ = os.Remove(path)
			_ = lock.Close()
		}
	}
}

// Package agy asks Google's own program, the Antigravity CLI, what is left of its limits. Google allows its login in that program
// alone (docs/design/google.md). So nothing here opens the login, the Keychain or a folder of it, and nothing reaches Google but what
// agy sends. Only a command that somebody typed asks: sr agent gemini before and after a run, sr gemini before a chat, and sr status at
// a terminal, which leaves it to a process of its own (Claim). The daemon reads Last, and asks nobody.
package agy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/storepath"
)

// Program is what Google calls it on PATH.
const Program = "agy"

// Patience is how long agy may take to say what is left. With a real login it took 2.4 s (1.6.7 on a Mac, 2027-01-01).
const Patience = 20 * time.Second

// Serves is how long an answer serves, and how long nobody asks again when none came. It is about as often as a person looks.
const Serves = 5 * time.Minute

// notSignedIn is agy's sentence for that. Its exit status alone is the same when it can't reach Google (1.6.7).
const notSignedIn = "not signed in"

var (
	ErrNotHere   = errors.New("agy is not installed or not on PATH")
	ErrSignedOut = errors.New("nobody is signed in to agy")
)

// Limit is one of Google's: on its own models or on the others that it offers, for five hours or for a week.
type Limit struct {
	ID      string    `json:"id"`                 // gemini-5h, gemini-weekly, 3p-5h or 3p-weekly
	LeftPct *float64  `json:"left_pct,omitempty"` // nil where agy does not say, which is not zero
	BackAt  time.Time `json:"back_at,omitzero"`   // when it is full again
}

// Usage is the last answer. It has no limits where agy is missing or signed out.
type Usage struct {
	ReadAt  time.Time `json:"read_at,omitzero"`
	AskedAt time.Time `json:"asked_at,omitzero"` // the last try, also one without an answer
	// UsedAt is when a chat ended there that nobody has asked about since. Its answers are not in the figures.
	UsedAt time.Time `json:"used_at,omitzero"`
	// SignedOut is that nobody is signed in, by agy's own word.
	SignedOut bool    `json:"signed_out,omitempty"`
	Limits    []Limit `json:"limits,omitempty"`
}

func (a Account) file() string {
	if a.IsOwn() {
		return filepath.Join(storepath.StateDir(), "agy-usage.json")
	}
	return filepath.Join(storepath.StateDir(), "agy-usage-"+string(a)+".json")
}

// Last is what the last answer still says: a limit that has come back since is left out.
func (a Account) Last() (u Usage) {
	body, err := os.ReadFile(a.file())
	if err != nil || json.Unmarshal(body, &u) != nil {
		return Usage{}
	}
	var still []Limit
	for _, l := range u.Limits {
		if l.BackAt.IsZero() || l.BackAt.After(time.Now()) {
			still = append(still, l)
		}
	}
	u.Limits = still
	return u
}

// Old is whether the figures are too old to choose by.
func (u Usage) Old() bool { return time.Since(u.ReadAt) > Serves || u.UsedAt.After(u.ReadAt) }

// Used has the figures count as old, after a chat of which nobody saw what it took.
func (a Account) Used() {
	if u := a.Last(); !u.ReadAt.IsZero() {
		u.UsedAt = time.Now().UTC()
		_ = a.keep(u)
	}
}

// Known is nil without limits, so that a page leaves it out.
func (u Usage) Known() *Usage {
	if len(u.Limits) == 0 {
		return nil
	}
	return &u
}

// Claim is whether the caller is to ask anew, since nobody has for that long. It writes down that somebody does, so of several
// looks at once one gets it, and after a try without an answer nobody does before that time is over.
func (a Account) Claim(every time.Duration) bool {
	if _, err := exec.LookPath(Program); err != nil {
		_ = os.Remove(a.file())
		return false
	}
	lock, err := fsutil.TryLockFile(a.file() + ".lock")
	if err != nil {
		return false
	}
	defer lock.Close()
	u := a.Last()
	if time.Since(u.AskedAt) < every {
		return false
	}
	u.AskedAt = time.Now().UTC().Truncate(time.Second)
	return a.keep(u) == nil
}

func (a Account) keep(u Usage) error {
	body, err := json.Marshal(u)
	if err != nil {
		return err
	}
	return fsutil.ReplaceFile(a.file(), body, 0o600)
}

// Ask starts agy for its answer and writes that down. When none comes in Patience it returns the last one, with the error.
func (a Account) Ask() (Usage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), Patience)
	defer cancel()
	u := a.Last()
	u.AskedAt = time.Now().UTC().Truncate(time.Second)
	answer, err := a.say(ctx, "usage", "--json")
	var limits []Limit
	if err == nil {
		limits, err = read([]byte(answer))
	}
	switch {
	case err == nil:
		drawHere()
		u.ReadAt, u.UsedAt, u.SignedOut, u.Limits = u.AskedAt, time.Time{}, false, limits
	case errors.Is(err, exec.ErrNotFound):
		_ = os.Remove(a.file())
		return Usage{}, ErrNotHere
	case Closing(answer) != "":
		err = ErrClosed
		_ = a.Close(Closing(answer))
	case ctx.Err() == nil:
		if in, said := a.SignedIn(); !in && strings.Contains(said, notSignedIn) {
			u, err = Usage{AskedAt: u.AskedAt, SignedOut: true}, ErrSignedOut
		}
	}
	_ = a.keep(u) // without it the next command asks again
	return u, err
}

// say returns what agy prints, and with an error what it says of that too.
func (a Account) say(ctx context.Context, words ...string) (string, error) {
	child := exec.CommandContext(ctx, Program, a.Words(words...)...)
	child.Dir = os.TempDir()                 // not in a project, whose own settings and tools it would load
	child.WaitDelay = 200 * time.Millisecond // what a wrapper of it has started may hold the pipe
	Apart(child)
	child.Env = slices.DeleteFunc(a.Env(os.Environ()), func(entry string) bool { // by them a wrapper of agy tells the terminal that an agent works there
		return strings.HasPrefix(entry, "PARADEV_") || strings.HasPrefix(entry, "SUPERSET_")
	})
	var out, wrong strings.Builder
	child.Stdout, child.Stderr = &out, &wrong
	if err := child.Run(); err != nil {
		return out.String() + "\n" + wrong.String(), err
	}
	return out.String(), nil
}

func read(answer []byte) (limits []Limit, err error) {
	var a struct {
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID    string
						Left  *float64 `json:"remaining_fraction"`
						Reset string   `json:"reset_time"`
					}
				}
			}
		}
	}
	if err := json.Unmarshal(answer, &a); err != nil {
		return nil, err
	}
	for _, group := range a.Command.Data.Groups {
		for _, bucket := range group.Buckets {
			limit := Limit{ID: bucket.ID}
			limit.BackAt, _ = time.Parse(time.RFC3339, bucket.Reset)
			if bucket.Left != nil {
				left := *bucket.Left * 100
				limit.LeftPct = &left
			}
			limits = append(limits, limit)
		}
	}
	return limits, nil
}

// Weekly is whether it is one for a week, and not for five hours.
func (l Limit) Weekly() bool { return strings.HasSuffix(l.ID, "-weekly") }

// Gemini is the group of Google's own models among the limits. The others that agy offers share another.
const Gemini = "gemini"

// Group is the models that count on the limit: Gemini or 3p.
func (l Limit) Group() string {
	group, _, _ := strings.Cut(l.ID, "-")
	return group
}

// Of is the limits on which a model counts.
func (u Usage) Of(model string) (limits []Limit) {
	group := "3p"
	if strings.HasPrefix(strings.ToLower(model), Gemini) {
		group = Gemini
	}
	for _, l := range u.Limits {
		if l.Group() == group {
			limits = append(limits, l)
		}
	}
	return limits
}

// Spent is the limit that keeps a model from answering, the one that comes back last.
func (u Usage) Spent(model string) (spent Limit, is bool) {
	for _, l := range u.Of(model) {
		if l.LeftPct != nil && *l.LeftPct <= 0 && (!is || l.BackAt.After(spent.BackAt)) {
			spent, is = l, true
		}
	}
	return spent, is
}

// Picture is the last one that a conversation has made, or "": agy tries again when one is not as it was wanted, and keeps all. They lie
// in the folder that it has for the conversation, which no document of Google's names (1.6.7, 2027-01-01).
func (a Account) Picture(conversation string) (file string) {
	if conversation == "" || filepath.Base(conversation) != conversation {
		return ""
	}
	folder := filepath.Join(a.Folder(), "brain", conversation)
	entries, _ := os.ReadDir(folder)
	var last time.Time
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() && pictures[strings.ToLower(filepath.Ext(entry.Name()))] && info.ModTime().After(last) {
			file, last = filepath.Join(folder, entry.Name()), info.ModTime()
		}
	}
	return file
}

var pictures = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true}

// Loose is a rule that allows agy one of these actions in every session or in those of a project, and the file that has it. The
// rules that a session is given replace those of settings.json and are added to these two, and none takes one of these back (agy
// 1.6.7, 2027-01-01): with unsandboxed(*) among them a session that may change nothing wrote where it liked.
func Loose(actions ...string) (rule, file string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", ""
	}
	config := filepath.Join(home, ".gemini", "config")
	projects, _ := filepath.Glob(filepath.Join(config, "projects", "*.json"))
	for _, file := range append([]string{filepath.Join(config, "config.json")}, projects...) {
		body, _ := os.ReadFile(file)
		var settings any
		_ = json.Unmarshal(body, &settings) // what agy can't read allows nothing
		if rule := allowed(settings, actions); rule != "" {
			return rule, file
		}
	}
	return "", ""
}

// allowed looks at every list of that name: Google keeps the two in different places of their files.
func allowed(settings any, actions []string) string {
	fields, _ := settings.(map[string]any)
	for name, value := range fields {
		if rule := allowed(value, actions); rule != "" {
			return rule
		}
		rules, _ := value.([]any)
		for _, rule := range rules {
			rule, _ := rule.(string)
			if action, _, ok := strings.Cut(rule, "("); ok && name == "allow" {
				for _, a := range actions {
					if a == action {
						return rule
					}
				}
			}
		}
	}
	return ""
}

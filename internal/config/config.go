// Package config is what the owner of a machine decided about its daemon, all of it: one file, config.json in the state
// folder. A machine without the file runs with the default of each setting.
//
// Two rules hold everywhere here. A mistake in the file never stops the daemon that every session on the machine uses: an
// unknown key and a bad value are named, and the last good value counts. And nothing that is wrong may open the machine: a
// token that cannot be read makes the whole file unusable, and the last good copy of it counts.
package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/fsutil"
)

const (
	FileName     = "config.json"
	lastGoodName = "config.last-good.json"
	maxFileBytes = 1 << 20

	DefaultListen = "127.0.0.1:31415"
)

// Settings is the file. The order here is the order in which `sr config` shows it.
type Settings struct {
	// Listen is the private address: turns, and administration by where a caller stands (proxy/callers.go).
	Listen string `json:"listen,omitempty"`
	// PublicListen is the address with TLS that other machines reach over the internet, none by default.
	PublicListen string `json:"public_listen,omitempty"`
	// PublicAdmin has named administrators' tokens taken there from the internet too.
	PublicAdmin bool `json:"public_admin,omitempty"`
	// Token is what this machine's own programs send with a turn, when it is set. It is taken from this machine only, so it
	// has no expiry.
	Token Secret `json:"token,omitempty"`
	// TailscaleAccess names who is an administrator by their Tailscale identity. Nobody by default, and an empty list is off:
	// "on for nobody" and "on for everybody" cannot be written.
	TailscaleAccess Access `json:"tailscale_access,omitzero"`
	// ClaudeSocket is the Unix socket that serves Claude Code.
	ClaudeSocket string `json:"claude_socket,omitempty"`
	// Identity is the account that answers Claude Code's account calls.
	Identity string `json:"identity,omitempty"`
	// HostID is the name under which this machine renews the Codex logins that it holds. It stands in each of their records, and a machine
	// with another name, or with none, renews no login that has one. So a state folder that was copied ends no login. This file is in the
	// folder too, so `sr config set` puts a mark of the machine behind the name, and it counts nowhere else (Host).
	HostID string `json:"host_id,omitempty"`
	// ClaimResets has the daemon use saved resets by itself. Off, it only says what it would claim. While it is not set, serve's
	// --reset-credit-autospend counts, for Codex's alone.
	ClaimResets *bool `json:"claim_resets,omitempty"`
	// StartCodexWeeks has the daemon send one tiny request to start a Codex week.
	StartCodexWeeks bool `json:"start_codex_weeks,omitempty"`
	// ClaudeCodeVersion is the Claude Code that the daemon's own requests name, when Anthropic wants a newer one than the
	// built-in.
	ClaudeCodeVersion string `json:"claude_code_version,omitempty"`
	LogLevel          string `json:"log_level,omitempty"`
	// StatusLine is which chats of Claude Code get sr's line below the prompt, with the account that serves them and its limits, and
	// are remembered with their folder and process: "" those of `sr claude proxy` alone, "on" each that `sr claude` starts too, "off"
	// none. sr reads it at each launch. Which it is to be is asked (2026-12-29).
	StatusLine string `json:"status_line,omitempty"`
	// CodexSharedDaemon is whether `sr codex` starts chats on Codex's background server, "off" for never, and CodexChatGPTAuth whether one
	// that names its account and goes to another address shows this user's own ChatGPT login there, "on" or not: then Codex offers what
	// only the plan of that account has. sr reads both at each launch.
	CodexSharedDaemon string `json:"codex_shared_daemon,omitempty"`
	CodexChatGPTAuth  string `json:"codex_chatgpt_auth,omitempty"`

	// What the rules go by: what each number does stands in Numbers.
	Rules
	Memory Size `json:"memory,omitempty"`

	Accounts map[string]Account `json:"accounts,omitempty"`
	Boxes    []Box              `json:"boxes,omitempty"`
	// SharedServers are somebody else's servers on which this user has a tenant's place, and WorksOn is the one where sr codex, sr claude
	// and the commands for accounts work, "" for this machine. Nothing goes through this machine's daemon then, and none has to run.
	SharedServers []SharedServer `json:"shared_servers,omitempty"`
	WorksOn       string         `json:"works_on,omitempty"`
}

// SharedServer is a tenant's place on a server that serves several people, each with accounts of their own (sr tenant).
type SharedServer struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Key     Secret `json:"tenant_key"`
}

// Account is what was decided about one account.
type Account struct {
	// Keep is the share of its week that the pool leaves for its owner, until the last day before the week rolls.
	Keep float64 `json:"keep,omitempty"`
	// PinnedOnly: 2026-11-23 owner: an account listed here takes pinned sessions only (the meter test).
	PinnedOnly bool `json:"pinned_only,omitempty"`
	// Last has new chats go there only once no other account has room, on whichever machine (budget.Offer.Last).
	Last bool `json:"last,omitempty"`
	// Turns takes the place of turns_per_account for this account.
	Turns int `json:"turns,omitempty"`
}

// Box is another machine whose daemon holds accounts.
type Box struct {
	Name    string `json:"name"`
	Address string `json:"address"`       // https://host:port
	Pin     string `json:"pin,omitempty"` // the SHA-256 of its certificate
	// Near is its Tailscale address: the same port and the same pin, tried first while this machine is on the tailnet.
	Near string `json:"near,omitempty"`
	// Token is a peer's token there: turns, names and usage. It never administers.
	Token Secret `json:"token,omitempty"`
	// AdminToken is a named administrator's token there, for commands only.
	AdminToken Secret `json:"admin_token,omitempty"`
	// SharesClients: its client machines' tokens are good here too.
	SharesClients bool `json:"shares_clients,omitempty"`
	// SSH is what ssh calls it, for sr update --everywhere, where that is not its name.
	SSH string `json:"ssh,omitempty"`
}

// Access is users and tags of a tailnet.
type Access struct {
	Users []string `json:"users,omitempty"`
	Tags  []string `json:"tags,omitempty"`
}

// Secret is a token. Only the file holds it as it is: it prints as [secret], in a log too.
type Secret string

func (s Secret) String() string {
	if s == "" {
		return ""
	}
	return "[secret]"
}

func (s Secret) GoString() string { return s.String() }

// Masked is a copy that says of each token only that there is one.
func (s Settings) Masked() Settings {
	mask := func(secret Secret) Secret { return Secret(secret.String()) }
	s.Token = mask(s.Token)
	s.Boxes = slices.Clone(s.Boxes)
	for i := range s.Boxes {
		s.Boxes[i].Token, s.Boxes[i].AdminToken = mask(s.Boxes[i].Token), mask(s.Boxes[i].AdminToken)
	}
	s.SharedServers = slices.Clone(s.SharedServers)
	for i := range s.SharedServers {
		s.SharedServers[i].Key = mask(s.SharedServers[i].Key)
	}
	return s
}

// Size is a number of bytes, written as a number or as "8GiB", "2500MiB".
type Size int64

func (s Size) String() string {
	switch {
	case s == 0:
		return ""
	case s%(1<<30) == 0:
		return fmt.Sprintf("%dGiB", s>>30)
	case s%(1<<20) == 0:
		return fmt.Sprintf("%dMiB", s>>20)
	}
	return strconv.FormatInt(int64(s), 10)
}

func (s Size) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

func (s *Size) UnmarshalJSON(raw []byte) error {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)
	}
	parsed, err := ParseSize(text)
	*s = parsed
	return err
}

var (
	sizePattern = regexp.MustCompile(`^([0-9]{1,15})(B|KiB|MiB|GiB|TiB)?$`)
	sizeShift   = map[string]int{"": 0, "B": 0, "KiB": 10, "MiB": 20, "GiB": 30, "TiB": 40}
)

// ParseSize reads what GOMEMLIMIT takes.
func ParseSize(text string) (Size, error) {
	match := sizePattern.FindStringSubmatch(strings.TrimSpace(text))
	if match == nil {
		return 0, fmt.Errorf("%q is no size such as 2500MiB", text)
	}
	n, _ := strconv.ParseInt(match[1], 10, 64)
	shift := sizeShift[match[2]]
	if n > (1<<62)>>shift {
		return 0, fmt.Errorf("%q is too large", text)
	}
	return Size(n << shift), nil
}

// Default is a machine that was told nothing.
func Default() Settings {
	settings := Settings{Listen: DefaultListen, LogLevel: "info"}
	settings.SpareScarceModels, settings.CodexMovesAtCapacity, settings.BedrockHourCache = "auto", "on", "on"
	for _, number := range Numbers {
		if field, ok := fieldOf(reflect.ValueOf(&settings).Elem(), number.Key); ok {
			field.Set(reflect.ValueOf(number.Default))
		}
	}
	return settings
}

// Fields is each key of the file with its value, in the order of Settings.
func (s Settings) Fields() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {
		for key, field := range fields(reflect.ValueOf(s)) {
			if !yield(key, field.Interface()) {
				return
			}
		}
	}
}

func fields(of reflect.Value) iter.Seq2[string, reflect.Value] {
	return func(yield func(string, reflect.Value) bool) {
		for i := range of.NumField() {
			field := of.Type().Field(i)
			if field.Anonymous { // the rules, which stand in the file beside the rest
				for key, rule := range fields(of.Field(i)) {
					if !yield(key, rule) {
						return
					}
				}
				continue
			}
			if key, _, _ := strings.Cut(field.Tag.Get("json"), ","); !yield(key, of.Field(i)) {
				return
			}
		}
	}
}

// PathIn is the file in a state folder.
func PathIn(stateDir string) string { return filepath.Join(stateDir, FileName) }

// Exists reports whether the machine has the file: then it is in force, and the old places are not. While it is gone its last good
// copy is the file, for a start, for a change and for whoever asks here. To begin anew, both have to go.
func Exists(stateDir string) bool { return slices.ContainsFunc(Files(stateDir), there) }

// Files are the file and its last good copy, which hold the tokens of this machine and of its boxes.
func Files(stateDir string) []string {
	return []string{PathIn(stateDir), filepath.Join(stateDir, lastGoodName)}
}

func there(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// Read is the file as it stands. problems names what in it does not count, and never a secret. An error is a file that
// cannot be used as a whole.
func Read(stateDir string) (settings Settings, problems []string, err error) {
	settings, found, err := readFile(PathIn(stateDir))
	return settings, settings.words(found), err
}

// Load is Read for a daemon that starts: where the file cannot be used, or a value in it, that of the last good copy counts, and
// broken says why the file as a whole cannot be. An error is a machine that has neither.
func Load(stateDir string) (settings Settings, problems []string, broken, err error) {
	settings, found, broken, err := load(stateDir)
	return settings, settings.words(found), broken, err
}

func load(stateDir string) (settings Settings, problems []problem, broken, err error) {
	settings, problems, broken = readFile(PathIn(stateDir))
	if broken == nil && len(problems) == 0 {
		return settings, nil, nil, nil
	}
	good, stale, err := readFile(filepath.Join(stateDir, lastGoodName))
	switch {
	case broken == nil && err == nil:
		settings.keepValues(good, problems)
		return settings, problems, nil, nil
	case broken == nil:
		return settings, problems, nil, nil
	case err == nil:
		return good, stale, broken, nil
	case errors.Is(err, fs.ErrNotExist) && !Exists(stateDir):
		return Default(), nil, nil, nil // nobody has set anything here
	}
	return Settings{}, nil, broken, fmt.Errorf("%w, and there is no good copy of it from before (%s)", broken, lastGoodName)
}

// problem is one thing in the file that does not count.
type problem struct {
	key  string // where it stands: log_level, accounts.work.keep, boxes.one.pin
	is   string // what is wrong with it
	then string // what becomes of it, "" for a value, whose place another one takes
}

// words says each problem, and what counts of s in place of a value.
func (s Settings) words(problems []problem) (all []string) {
	for _, p := range problems {
		said := p.key + " " + p.is
		if at, isValue := valueAt(&s, p.key); p.then == "" && isValue {
			switch at.get().(type) {
			case []Box, map[string]Account, Access:
				p.then = "what stood there before counts"
			default:
				p.then = fmt.Sprint(reflect.Indirect(at.of)) + " counts"
			}
			if at.of.IsZero() {
				p.then = "it counts as not set"
			}
		}
		if p.then != "" {
			said += "; " + p.then
		}
		all = append(all, said)
	}
	return all
}

// box is the name of the box that a problem is about, "" for none. A name can have dots itself.
func (p problem) box() string {
	name, isBox := strings.CutPrefix(p.key, "boxes.")
	if end := strings.LastIndexByte(name, '.'); isBox && end > 0 {
		return name[:end]
	}
	return ""
}

// keepValues has each value that nobody can use be what it was before, but for who may administer: there nobody more than the file
// says.
func (s *Settings) keepValues(before Settings, problems []problem) {
	for _, p := range problems {
		if p.key == "public_admin" || strings.HasPrefix(p.key, "tailscale_access") {
			continue
		}
		if into, known := valueAt(s, p.key); known && p.then == "" {
			was, _ := valueAt(&before, p.key)
			into.set(was.get())
		}
	}
}

// running is what this process read of each state folder last, and of which file.
var running struct {
	sync.Mutex
	last map[string]reading
}

type reading struct {
	of       fs.FileInfo
	settings Settings
	problems []problem
	broken   error
	tokens   []Secret // each that the file has named so far
}

// Now is the file as a process goes by it that runs: as it stands, and while it cannot be used, or a value or a box in it, as this
// process read it last. What it takes is the good copy from then on, so that the next process does not start on what counted earlier.
func Now(stateDir string) (settings Settings, problems []string, broken, err error) {
	running.Lock()
	defer running.Unlock()
	info, _ := os.Stat(PathIn(stateDir))
	last, runs := running.last[stateDir]
	if runs && last.broken == nil && sameFile(last.of, info) { // one that could not be read may be readable now
		return last.settings, last.settings.words(last.problems), last.broken, nil
	}
	next := reading{of: info}
	next.settings, next.problems, next.broken, err = load(stateDir)
	if runs && info == nil {
		next.broken = cmp.Or(next.broken, errors.New(FileName+" is gone"))
	}
	switch {
	case next.broken == nil && err == nil:
		if runs {
			next.settings.keepValues(last.settings, next.problems) // also where no copy could be written
		}
		next.keepBoxes(last.settings.Boxes)
		_ = KeepGood(stateDir) // serve says at its start why there is none
	case runs:
		next.settings, next.problems = last.settings, last.problems
	case err != nil:
		return Settings{}, nil, next.broken, err
	}
	if running.last == nil {
		running.last = map[string]reading{}
	}
	next.tokens = last.tokens
	if token := next.settings.Token; token != "" && !slices.Contains(next.tokens, token) {
		next.tokens = append(slices.Clone(next.tokens), token)
	}
	running.last[stateDir] = next
	return next.settings, next.settings.words(next.problems), next.broken, nil
}

// Tokens is `token` as the file says it now, and each that it named since this process read it first.
func Tokens(stateDir string) (now Secret, since []Secret) {
	settings, _, _, _ := Now(stateDir)
	running.Lock()
	defer running.Unlock()
	return settings.Token, running.last[stateDir].tokens
}

// isBlank is a box whose token is "". That is no slip, so it cuts the box off at once, as taking its entry out does.
const isBlank = "is empty"

// keepBoxes goes on with a box that the file still names and whose entry cannot be used any more: a slip in it must not cut the
// chats there.
func (r *reading) keepBoxes(before []Box) {
	for _, box := range before {
		if slices.ContainsFunc(r.settings.Boxes, func(b Box) bool { return strings.EqualFold(b.Name, box.Name) }) {
			continue
		}
		for i, p := range r.problems {
			if strings.EqualFold(p.box(), box.Name) && p.is != isBlank {
				r.problems[i].then += " with the next start, and until then goes on as it was. To cut it off now, take its entry out of the file"
				r.settings.Boxes = append(r.settings.Boxes, box)
				break
			}
		}
	}
}

// HasSlip reports a box that the file names and nobody can use.
func HasSlip(stateDir, name string) bool {
	_, problems, _ := readFile(PathIn(stateDir))
	return slices.ContainsFunc(problems, func(p problem) bool { return strings.EqualFold(p.box(), name) })
}

func sameFile(a, b fs.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// KeepGood keeps what counts of the file, which has just been read, as the copy for a day on which it cannot be used.
func KeepGood(stateDir string) error {
	if _, _, err := readFile(PathIn(stateDir)); err != nil {
		return err // there is none, or it is no good
	}
	settings, _, broken, err := load(stateDir)
	if err = cmp.Or(broken, err); err != nil {
		return err
	}
	body, err := written(settings)
	if err != nil {
		return err
	}
	kept := filepath.Join(stateDir, lastGoodName)
	if old, err := os.ReadFile(kept); err == nil && bytes.Equal(old, body) {
		return nil
	}
	return fsutil.WriteFileAtomic(kept, body, 0o600)
}

// Change is how the file is changed, a first one included: change gets the settings as they stand, and nobody else writes
// meanwhile. The file is written anew as a whole, so what it says and nobody can read would be gone, a box with its tokens for
// one. That is refused, and the place named, unless it is the key that change sets, or the box that it
// removes, which mends names.
func Change(stateDir, mends string, change func(*Settings) error) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil { // a new machine has none before its first daemon
		return err
	}
	lock, err := accesstoken.Lock(PathIn(stateDir))
	if err != nil {
		return err
	}
	defer lock.Close()
	settings := Default()
	if Exists(stateDir) {
		var problems []problem
		var broken error
		settings, problems, broken, err = load(stateDir)
		if err != nil || broken != nil && there(PathIn(stateDir)) {
			return fmt.Errorf("%w. Nothing was written: correct it by hand first", cmp.Or(err, broken))
		}
		problems = slices.DeleteFunc(problems, func(p problem) bool {
			return p.key == mends || p.box() != "" && strings.EqualFold(mends, "boxes."+p.box())
		})
		if len(problems) > 0 {
			return fmt.Errorf("%s: %s. Nothing was written, since that would be lost: correct it by hand first", FileName, strings.Join(settings.words(problems), "; "))
		}
	}
	if err := change(&settings); err != nil {
		return err
	}
	if err := Write(stateDir, settings); err != nil {
		return err
	}
	_ = KeepGood(stateDir) // a daemon that has not read the file yet would not start on a broken one
	return nil
}

// atStart are the keys that a worker takes at its start and not later: what it opens then, and who it is to whom.
var atStart = []string{"listen", "public_listen", "public_admin", "token", "tailscale_access", "claude_socket", "identity", "claude_code_version"}

// AtOnce reports whether a change of key counts in a worker that runs.
func AtOnce(key string) bool {
	key, _, _ = strings.Cut(key, ".")
	return !slices.Contains(atStart, key)
}

// Taking is what a worker that started on s goes by once the file says now. A token that is gone counts at once: whoever is on this
// machine is served without one.
func (s Settings) Taking(now Settings) Settings {
	for _, key := range atStart {
		if key == "token" && now.Token == "" {
			continue
		}
		into, _ := fieldOf(reflect.ValueOf(&now).Elem(), key)
		from, _ := fieldOf(reflect.ValueOf(s), key)
		into.Set(from)
	}
	return now
}

// Differ names the keys in which two settings are not the same. None and an empty list are.
func Differ(a, b Settings) (keys []string) {
	for key, one := range fields(reflect.ValueOf(a)) {
		two, _ := fieldOf(reflect.ValueOf(b), key)
		if one.Kind() == reflect.Slice || one.Kind() == reflect.Map {
			if one.Len() == 0 && two.Len() == 0 {
				continue
			}
		}
		if !reflect.DeepEqual(one.Interface(), two.Interface()) {
			keys = append(keys, key)
		}
	}
	return keys
}

// Write replaces the file with settings that Check has no word against. Written by root, it belongs to the folder's owner,
// who runs the daemon.
func Write(stateDir string, settings Settings) error {
	body, err := written(settings)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(PathIn(stateDir), body, 0o600)
}

func written(settings Settings) ([]byte, error) {
	if problems := Check(settings); len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "; "))
	}
	// What is at its default stays out, so that the file says what was decided and nothing else.
	defaults := reflect.ValueOf(Default())
	for key, field := range fields(reflect.ValueOf(&settings).Elem()) {
		if at, _ := fieldOf(defaults, key); reflect.DeepEqual(field.Interface(), at.Interface()) {
			field.SetZero()
		}
	}
	body, err := json.MarshalIndent(settings, "", "  ")
	return append(body, '\n'), err
}

func readFile(path string) (Settings, []problem, error) {
	name := filepath.Base(path)
	info, err := os.Stat(path)
	if err != nil {
		return Settings{}, nil, fmt.Errorf("%s cannot be read: %w", name, errors.Unwrap(err))
	}
	switch {
	case !info.Mode().IsRegular():
		return Settings{}, nil, fmt.Errorf("%s is not a regular file", name)
	case runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0:
		return Settings{}, nil, fmt.Errorf("%s is mode %04o, and it holds tokens: chmod 600 it", name, info.Mode().Perm())
	case info.Size() > maxFileBytes:
		return Settings{}, nil, fmt.Errorf("%s is larger than %d bytes", name, maxFileBytes)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return Settings{}, nil, fmt.Errorf("%s cannot be read: %w", name, errors.Unwrap(err))
	}
	settings, problems, err := parse(body)
	if err != nil {
		return Settings{}, nil, fmt.Errorf("%s: %w", name, err)
	}
	return settings, problems, nil
}

func parse(body []byte) (Settings, []problem, error) {
	settings := Default()
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil {
		// The decoder's own words can quote what stands there, and that may be a token.
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return Settings{}, nil, fmt.Errorf("it is no JSON (at byte %d)", syntax.Offset)
		}
		return Settings{}, nil, errors.New("it is no JSON object")
	}
	problems, err := decode(keys, reflect.ValueOf(&settings).Elem(), "")
	if err != nil {
		return Settings{}, nil, err
	}
	return settings, append(problems, settle(&settings)...), nil
}

const noSetting = "is no setting"

// decode puts each key in its field. A key that no field has and a value of another kind are problems, and the field keeps
// what it held.
func decode(keys map[string]json.RawMessage, into reflect.Value, at string) (problems []problem, err error) {
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		field, known := fieldOf(into, key)
		if !known {
			problems = append(problems, problem{key: at + key, is: noSetting})
			continue
		}
		more, err := decodeField(keys[key], field, at+key)
		if err != nil {
			return nil, err
		}
		problems = append(problems, more...)
	}
	return problems, nil
}

func decodeField(raw json.RawMessage, field reflect.Value, at string) (problems []problem, err error) {
	bad := func() ([]problem, error) {
		if field.Type() == reflect.TypeFor[Secret]() {
			return nil, fmt.Errorf("%s is no token", at)
		}
		return []problem{{key: at, is: "is not " + kindOf(field.Type())}}, nil
	}
	switch into := field.Addr().Interface().(type) {
	case *map[string]Account:
		var named map[string]map[string]json.RawMessage
		if json.Unmarshal(raw, &named) != nil {
			return bad()
		}
		*into = map[string]Account{}
		for _, name := range slices.Sorted(maps.Keys(named)) {
			var account Account
			more, err := decode(named[name], reflect.ValueOf(&account).Elem(), at+"."+name+".")
			if err != nil {
				return nil, err
			}
			(*into)[name], problems = account, append(problems, more...)
		}
		return problems, nil
	case *[]Box:
		var listed []map[string]json.RawMessage
		if json.Unmarshal(raw, &listed) != nil {
			return bad()
		}
		for i, keys := range listed {
			var box Box
			where := fmt.Sprintf("%s[%d]", at, i)
			if json.Unmarshal(keys["name"], &box.Name) == nil && box.Name != "" {
				where = at + "." + box.Name
			}
			if string(bytes.TrimSpace(keys["token"])) == `""` {
				problems = append(problems, problem{where + ".token", isBlank, "nothing is sent to that box"})
				continue
			}
			more, err := decode(keys, reflect.ValueOf(&box).Elem(), where+".")
			if err != nil {
				// One box without its token is one box less, and opens nothing here.
				key, is, _ := strings.Cut(err.Error(), " is ")
				problems = append(problems, problem{key, "is " + is, leftOut})
				continue
			}
			*into, problems = append(*into, box), append(problems, more...)
		}
		return problems, nil
	case *Access:
		var keys map[string]json.RawMessage
		if json.Unmarshal(raw, &keys) != nil {
			return bad()
		}
		return decode(keys, field, at+".")
	}
	value := reflect.New(field.Type())
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, value.Interface()) != nil {
		return bad()
	}
	if secret, ok := value.Interface().(*Secret); ok && !goodSecret(*secret) {
		return bad()
	}
	field.Set(value.Elem())
	return nil, nil
}

func kindOf(t reflect.Type) string {
	switch {
	case t == reflect.TypeFor[Size]():
		return "a size such as 2500MiB"
	case t == reflect.TypeFor[Span]():
		return "a time such as 90m or 24h"
	case t.Kind() == reflect.Bool || t.Kind() == reflect.Pointer:
		return "true or false"
	case t.Kind() == reflect.Int:
		return "a whole number"
	case t.Kind() == reflect.Float64:
		return "a number"
	case t.Kind() == reflect.Slice:
		return "a list"
	case t.Kind() == reflect.Map || t.Kind() == reflect.Struct:
		return "an object"
	}
	return "text"
}

// goodSecret is one line of at most 4 KiB without a space or a control character: what a header can carry.
func goodSecret(s Secret) bool {
	return s != "" && len(s) <= 4<<10 && strings.IndexFunc(string(s), func(c rune) bool { return c <= ' ' || c >= 0x7f }) < 0
}

var (
	boxNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	pinPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)

	tenantKeyPattern = regexp.MustCompile(`^srt_[0-9a-f]{32}$`)

	versionPattern = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,6}$`)

	tailscaleIPv4 = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleIPv6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

const (
	maxBoxes = 16
	leftOut  = "the box is left out"
)

// Check is what is wrong with settings that are about to be written.
func Check(settings Settings) (wrong []string) {
	checked := settings
	checked.Accounts, checked.Boxes = maps.Clone(settings.Accounts), slices.Clone(settings.Boxes)
	for _, p := range settle(&checked) {
		wrong = append(wrong, p.key+" "+p.is)
	}
	if settings.Token != "" && !goodSecret(settings.Token) {
		wrong = append(wrong, "token is no token")
	}
	return wrong
}

// settle puts a value that nobody can use back to its default, and names it.
func settle(s *Settings) (problems []problem) {
	defaults := Default()
	back := func(key, is string) {
		into, _ := valueAt(s, key)
		at, _ := valueAt(&defaults, key)
		into.set(at.get())
		problems = append(problems, problem{key: key, is: is})
	}
	if !addressPattern(s.Listen) {
		back("listen", "is no address such as "+DefaultListen)
	}
	if s.PublicListen != "" && !addressPattern(s.PublicListen) {
		back("public_listen", "is no address such as 0.0.0.0:31416")
	}
	if s.ClaudeSocket != "" && !filepath.IsAbs(s.ClaudeSocket) {
		back("claude_socket", "is no absolute path")
	}
	if !slices.Contains([]string{"auto", "on", "off"}, s.SpareScarceModels) {
		back("spare_scarce_models", "is not auto, on or off")
	}
	if !slices.Contains([]string{"", "on", "off", extraUsageToo}, s.PayWhenPlansAreSpent) {
		back("pay_when_plans_are_spent", "is not on, off or "+extraUsageToo)
	}
	for _, one := range [][2]string{{"status_line", s.StatusLine}, {"codex_shared_daemon", s.CodexSharedDaemon},
		{"codex_chatgpt_auth", s.CodexChatGPTAuth}, {"codex_moves_at_capacity", s.CodexMovesAtCapacity}, {"bedrock_hour_cache", s.BedrockHourCache}, {"clients_choose_waits", s.ClientsChooseWaits}} {
		if !slices.Contains([]string{"", "on", "off"}, one[1]) {
			back(one[0], "is not on or off")
		}
	}
	if name, _, _ := strings.Cut(s.HostID, "@"); s.HostID != "" && !boxNamePattern.MatchString(name) {
		back("host_id", "is no name such as team-east-1")
	}
	if s.ClaudeCodeVersion != "" && !versionPattern.MatchString(s.ClaudeCodeVersion) {
		back("claude_code_version", "is no version such as 2.1.300")
	}
	if !slices.Contains([]string{"debug", "info", "warn", "error"}, s.LogLevel) {
		back("log_level", "is not debug, info, warn or error")
	}
	for _, number := range Numbers {
		keys := []string{number.Key}
		if before, after, ofAccount := strings.Cut(number.Key, "<name>"); ofAccount {
			keys = nil
			for _, name := range slices.Sorted(maps.Keys(s.Accounts)) {
				keys = append(keys, before+name+after)
			}
		}
		for _, key := range keys {
			at, _ := valueAt(s, key)
			if is := number.problem(at.get()); is != "" {
				back(key, is)
			}
		}
	}
	var shared []SharedServer
	for i, one := range s.SharedServers {
		address, err := url.Parse(one.Address)
		is, at := "", fmt.Sprintf("shared_servers[%d]", i)
		switch {
		case !boxNamePattern.MatchString(one.Name) || strings.EqualFold(one.Name, "local") || slices.ContainsFunc(shared, func(o SharedServer) bool { return strings.EqualFold(o.Name, one.Name) }):
			is = "has no name of its own"
		case err != nil || address.Host == "" || address.User != nil || strings.Trim(address.Path, "/") != "" || address.Scheme != "https" && !(address.Scheme == "http" && staysInside(address.Hostname())):
			is = "is at no address such as https://router.example.com. Plain http goes to this machine or a Tailscale address alone"
		case !tenantKeyPattern.MatchString(string(one.Key)):
			is = "has no tenant's key, which begins with srt_"
		}
		if is != "" {
			problems = append(problems, problem{at, is, "it is left out"})
			continue
		}
		shared = append(shared, one)
	}
	s.SharedServers = shared
	if s.WorksOn != "" && !slices.ContainsFunc(shared, func(o SharedServer) bool { return strings.EqualFold(o.Name, s.WorksOn) }) {
		back("works_on", "names no shared server")
	}
	var boxes []Box
	for i, box := range s.Boxes {
		where := fmt.Sprintf("boxes[%d]", i)
		if box.Name != "" {
			where = "boxes." + box.Name
		}
		if field, is := box.problem(boxes); is != "" {
			problems = append(problems, problem{where + field, is, leftOut})
			continue
		}
		if box.Near != "" && !TailscaleAddress(box.Near) {
			problems = append(problems, problem{where + ".near", "is no Tailscale address", "its address alone counts"})
			box.Near = ""
		}
		if strings.HasPrefix(box.SSH, "-") || strings.ContainsAny(box.SSH, " \t\n") {
			problems = append(problems, problem{where + ".ssh", "is no ssh destination", "its name counts"})
			box.SSH = ""
		}
		boxes = append(boxes, box)
	}
	if len(boxes) > maxBoxes {
		problems = append(problems, problem{"boxes", fmt.Sprintf("are %d", len(boxes)), fmt.Sprintf("the first %d count", maxBoxes)})
		boxes = boxes[:maxBoxes]
	}
	s.Boxes = boxes
	return problems
}

// problem is the field of the box that nobody can use, and what is wrong with it.
func (b Box) problem(others []Box) (field, is string) {
	address, err := url.Parse(b.Address)
	switch {
	case !boxNamePattern.MatchString(b.Name):
		return ".name", "is not 1 to 64 letters, digits, dots, underscores or dashes"
	case slices.ContainsFunc(others, func(o Box) bool { return strings.EqualFold(o.Name, b.Name) }):
		return ".name", "is that of another box"
	case err != nil || address.Host == "" || address.Scheme != "https" && address.Scheme != "http" || address.User != nil:
		return ".address", "is no address such as https://203.0.113.5:31416"
	case strings.Trim(address.Path, "/") != "" || address.RawQuery != "" || address.Fragment != "":
		return ".address", "has more in it than a host and a port"
	case slices.ContainsFunc(others, func(o Box) bool { return strings.EqualFold(o.Address, b.Address) }):
		return ".address", "is that of another box"
	case b.Pin != "" && !pinPattern.MatchString(b.Pin):
		return ".pin", "is not the 64 hex digits that `subrouter fingerprint` says there"
	case address.Scheme == "http" && !staysInside(address.Hostname()):
		return ".address", "is plain http, and a token goes in the clear to this machine or a Tailscale address alone; use https"
	case address.Scheme == "http" && b.Pin != "":
		return ".pin", "is of a certificate, and plain http shows none; use https"
	}
	return "", ""
}

// staysInside reports a host that plain http may go to: this machine, or an address that Tailscale gives out and encrypts for.
func staysInside(host string) bool {
	return loopback(host) || TailscaleAddress(host)
}

func loopback(host string) bool {
	ip, err := netip.ParseAddr(host)
	return strings.EqualFold(host, "localhost") || err == nil && ip.IsLoopback()
}

// InTheClear reports a box that a request may leave this machine for by plain http: `near` is tried first, whatever the address is.
func (b Box) InTheClear() bool {
	address, err := url.Parse(b.Address)
	return err == nil && address.Scheme == "http" && (b.Near != "" || !loopback(address.Hostname()))
}

// Place is where a box is and what it shows there, which a login that is on its way has to find again.
func (b Box) Place() string { return strings.TrimSpace(b.Address + " " + b.Pin) }

func addressPattern(address string) bool {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return err == nil
}

// TailscaleAddress reports an IP that Tailscale gives out.
func TailscaleAddress(address string) bool {
	ip, err := netip.ParseAddr(address)
	return err == nil && (tailscaleIPv4.Contains(ip) || tailscaleIPv6.Contains(ip))
}

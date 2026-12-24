// Package config is what the owner of a machine decided about its daemon, all of it: one file, config.json in the state
// folder. A machine without the file is read from the places that came before it (cmd/subrouter/settings_old.go), and nothing changes for it.
//
// Two rules hold everywhere here. A mistake in the file never stops the daemon that every session on the machine uses: an
// unknown key and a bad value are named, and the default counts. And nothing that is wrong may open the machine: a token
// that cannot be read makes the whole file unusable, and the last good copy of it counts.
package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
)

const (
	FileName     = "config.json"
	lastGoodName = "config.last-good.json"
	maxFileBytes = 1 << 20

	DefaultListen = "127.0.0.1:31415"
	// DefaultTurns is how many turns an account runs at once.
	DefaultTurns = 6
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
	// ClaimResets has the daemon use saved resets by itself. Off, it only says what it would claim.
	ClaimResets bool `json:"claim_resets,omitempty"`
	// StartCodexWeeks has the daemon send one tiny request to start a Codex week.
	StartCodexWeeks bool `json:"start_codex_weeks,omitempty"`
	// Memory is Go's limit for the process. 0 is 60% of a Linux machine's memory, and none on a Mac.
	Memory Size `json:"memory,omitempty"`
	// Turns is how many turns run at once on one account.
	Turns int `json:"turns,omitempty"`
	// ClaudeCodeVersion is the Claude Code that the daemon's own requests name, when Anthropic wants a newer one than the
	// built-in.
	ClaudeCodeVersion string `json:"claude_code_version,omitempty"`
	LogLevel          string `json:"log_level,omitempty"`

	Accounts map[string]Account `json:"accounts,omitempty"`
	Boxes    []Box              `json:"boxes,omitempty"`

	// ClaimsOff is SUBROUTER_AUTO_RESET=0, which the file cannot say: the daemon does not even say what it would claim.
	ClaimsOff bool `json:"-"`
}

// Account is what was decided about one account.
type Account struct {
	// Keep is the share of its week that the pool leaves for its owner, until the last day before the week rolls.
	Keep float64 `json:"keep,omitempty"`
	// PinnedOnly: 2026-11-23 owner: an account listed here takes pinned sessions only (the meter test).
	PinnedOnly bool `json:"pinned_only,omitempty"`
	// Turns takes the place of Settings.Turns for this account.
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
	return Settings{Listen: DefaultListen, Turns: DefaultTurns, LogLevel: "info"}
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

// InPlaceOf is config.json where it is in force, else the file before.
func InPlaceOf(before, stateDir string) string {
	if Exists(stateDir) {
		return PathIn(stateDir)
	}
	return before
}

// Read is the file as it stands. problems names what in it does not count, and never a secret. An error is a file that
// cannot be used as a whole.
func Read(stateDir string) (settings Settings, problems []string, err error) {
	return readFile(PathIn(stateDir))
}

// Load is Read for a daemon that starts: when the file cannot be used, the last good copy counts, and broken says why. An
// error is a machine that has neither.
func Load(stateDir string) (settings Settings, problems []string, broken, err error) {
	if settings, problems, err = Read(stateDir); err == nil {
		return settings, problems, nil, nil
	}
	broken = err
	if settings, problems, err = readFile(filepath.Join(stateDir, lastGoodName)); err != nil {
		return Settings{}, nil, broken, fmt.Errorf("%w, and there is no good copy of it from before (%s)", broken, lastGoodName)
	}
	return settings, problems, broken, nil
}

// running is what this process read of each state folder last, and of which file.
var running struct {
	sync.Mutex
	last map[string]reading
}

type reading struct {
	of       fs.FileInfo
	settings Settings
	problems []string
	broken   error
	tokens   []Secret // each that the file has named so far
}

// Now is the file as a process goes by it that runs: as it stands, and while it cannot be used, or a box in it, as this process
// read it last. What it takes is the good copy from then on, so that the next process does not start on what counted earlier.
func Now(stateDir string) (settings Settings, problems []string, broken, err error) {
	running.Lock()
	defer running.Unlock()
	info, _ := os.Stat(PathIn(stateDir))
	last, runs := running.last[stateDir]
	if runs && last.broken == nil && sameFile(last.of, info) { // one that could not be read may be readable now
		return last.settings, last.problems, last.broken, nil
	}
	next := reading{of: info}
	next.settings, next.problems, err = Read(stateDir)
	switch {
	case err == nil:
		next.keepBoxes(last.settings.Boxes)
		_ = KeepGood(stateDir) // serve says at its start why there is none
	case runs:
		next.settings, next.problems, next.broken = last.settings, last.problems, err
	default:
		if next.settings, next.problems, next.broken, err = Load(stateDir); err != nil {
			return Settings{}, nil, next.broken, err
		}
	}
	if running.last == nil {
		running.last = map[string]reading{}
	}
	next.tokens = last.tokens
	if token := next.settings.Token; token != "" && !slices.Contains(next.tokens, token) {
		next.tokens = append(slices.Clone(next.tokens), token)
	}
	running.last[stateDir] = next
	return next.settings, next.problems, next.broken, nil
}

// Tokens is `token` as the file says it now, and each that it named since this process read it first.
func Tokens(stateDir string) (now Secret, since []Secret) {
	settings, _, _, _ := Now(stateDir)
	running.Lock()
	defer running.Unlock()
	return settings.Token, running.last[stateDir].tokens
}

// isBlank ends the problem of a box whose token is "". That is no slip, so it cuts the box off at once, as taking its entry out does.
const isBlank = ".token is empty; nothing is sent to that box"

// keepBoxes goes on with a box that the file still names and whose entry cannot be used any more: a slip in it must not cut the
// chats there.
func (r *reading) keepBoxes(before []Box) {
	for _, box := range before {
		if slices.ContainsFunc(r.settings.Boxes, func(b Box) bool { return strings.EqualFold(b.Name, box.Name) }) {
			continue
		}
		for i, problem := range r.problems {
			if strings.EqualFold(boxOf(problem), box.Name) && !strings.HasSuffix(problem, isBlank) {
				r.problems[i] = problem + " with the next start, and until then goes on as it was. To cut it off now, take its entry out of the file"
				r.settings.Boxes = append(r.settings.Boxes, box)
				break
			}
		}
	}
}

// boxOf is the name in a problem such as "boxes.one.pin is not the 64 hex digits": what stands before the field. A name can have
// dots itself.
func boxOf(problem string) string {
	place, _, _ := strings.Cut(problem, " is ")
	name, isBox := strings.CutPrefix(place, "boxes.")
	if end := strings.LastIndexByte(name, '.'); isBox && end > 0 {
		return name[:end]
	}
	return ""
}

// HasSlip reports a box that the file names and nobody can use.
func HasSlip(stateDir, name string) bool {
	_, problems, _ := Read(stateDir)
	return slices.ContainsFunc(problems, func(problem string) bool { return strings.EqualFold(boxOf(problem), name) })
}

func sameFile(a, b fs.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// KeepGood keeps the file, which Read has just taken, as the copy for a day on which it cannot be used.
func KeepGood(stateDir string) error {
	if _, _, err := Read(stateDir); err != nil {
		return err
	}
	body, err := os.ReadFile(PathIn(stateDir))
	if err != nil {
		return err
	}
	kept := filepath.Join(stateDir, lastGoodName)
	if old, err := os.ReadFile(kept); err == nil && bytes.Equal(old, body) {
		return nil
	}
	if _, _, err := parse(body); err != nil {
		return err // it changed since
	}
	return accesstoken.WritePrivate(kept, body)
}

// Change is how the file is changed, a first one included: change gets the settings as they stand, and nobody else writes
// meanwhile. The file is written anew as a whole, so what it says and nobody can read would be gone, a box with its tokens for
// one. That is refused, and the place named, unless it is the key that change sets, or the box that it
// removes, which mends names.
func Change(stateDir, mends string, change func(*Settings) error) error {
	lock, err := accesstoken.Lock(PathIn(stateDir))
	if err != nil {
		return err
	}
	defer lock.Close()
	settings := Default()
	if Exists(stateDir) {
		var problems []string
		var broken error
		settings, problems, broken, err = Load(stateDir)
		if err != nil || broken != nil && there(PathIn(stateDir)) {
			return fmt.Errorf("%w. Nothing was written: correct it by hand first", cmp.Or(err, broken))
		}
		problems = slices.DeleteFunc(problems, func(problem string) bool {
			return mends != "" && (strings.HasPrefix(problem, mends+" ") || strings.EqualFold(mends, "boxes."+boxOf(problem)))
		})
		if len(problems) > 0 {
			return fmt.Errorf("%s: %s. Nothing was written, since that would be lost: correct it by hand first", FileName, strings.Join(problems, "; "))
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

// Begin writes the first file of a machine. It gets its name only after it was read back and says each setting as it was given.
func Begin(stateDir string, settings Settings) error {
	lock, err := accesstoken.Lock(PathIn(stateDir))
	if err != nil {
		return err
	}
	defer lock.Close()
	if Exists(stateDir) {
		return errors.New("this machine has " + FileName + " already, or its good copy " + lastGoodName + ". Nothing was written")
	}
	body, err := written(settings)
	if err != nil {
		return err
	}
	candidate := PathIn(stateDir) + ".new"
	defer os.Remove(candidate)
	if err := accesstoken.WritePrivate(candidate, body); err != nil {
		return err
	}
	back, problems, err := readFile(candidate)
	if err != nil {
		return fmt.Errorf("%w. Nothing was written", err)
	}
	if other := append(problems, Differ(back, settings)...); len(other) > 0 {
		return fmt.Errorf("the file would not say the same as before: %s. Nothing was written", strings.Join(other, ", "))
	}
	if err := os.Rename(candidate, PathIn(stateDir)); err != nil {
		return err
	}
	_ = KeepGood(stateDir)
	return nil
}

// Differ names the keys in which two settings are not the same. None and an empty list are.
func Differ(a, b Settings) (keys []string) {
	is, other := reflect.ValueOf(a), reflect.ValueOf(b)
	for i := range is.NumField() {
		key, _, _ := strings.Cut(is.Type().Field(i).Tag.Get("json"), ",")
		one, two := is.Field(i), other.Field(i)
		if one.Kind() == reflect.Slice || one.Kind() == reflect.Map {
			if one.Len() == 0 && two.Len() == 0 {
				continue
			}
		}
		if key != "-" && !reflect.DeepEqual(one.Interface(), two.Interface()) {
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
	return accesstoken.WritePrivate(PathIn(stateDir), body)
}

func written(settings Settings) ([]byte, error) {
	if problems := Check(settings); len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "; "))
	}
	// What is at its default stays out, so that the file says what was decided and nothing else.
	value, defaults := reflect.ValueOf(&settings).Elem(), reflect.ValueOf(Default())
	for i := range value.NumField() {
		if reflect.DeepEqual(value.Field(i).Interface(), defaults.Field(i).Interface()) {
			value.Field(i).SetZero()
		}
	}
	body, err := json.MarshalIndent(settings, "", "  ")
	return append(body, '\n'), err
}

func readFile(path string) (Settings, []string, error) {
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

func parse(body []byte) (Settings, []string, error) {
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

// decode puts each key in its field. A key that no field has and a value of another kind are problems, and the field keeps
// what it held.
func decode(keys map[string]json.RawMessage, into reflect.Value, at string) (problems []string, err error) {
	fields := map[string]reflect.Value{}
	for i := range into.NumField() {
		if name, _, _ := strings.Cut(into.Type().Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			fields[name] = into.Field(i)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		field, known := fields[key]
		if !known {
			problems = append(problems, at+key+" is no setting")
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

func decodeField(raw json.RawMessage, field reflect.Value, at string) (problems []string, err error) {
	bad := func() ([]string, error) {
		if field.Type() == reflect.TypeFor[Secret]() {
			return nil, fmt.Errorf("%s is no token", at)
		}
		return []string{fmt.Sprintf("%s is not %s; it counts as not set", at, kindOf(field.Type()))}, nil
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
				problems = append(problems, where+isBlank)
				continue
			}
			more, err := decode(keys, reflect.ValueOf(&box).Elem(), where+".")
			if err != nil {
				// One box without its token is one box less, and opens nothing here.
				problems = append(problems, err.Error()+"; the box is left out")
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
	case t.Kind() == reflect.Bool:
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
	versionPattern = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,6}$`)

	tailscaleIPv4 = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleIPv6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

const maxBoxes = 16

// Check is what is wrong with settings that are about to be written.
func Check(settings Settings) []string {
	checked := settings
	checked.Accounts, checked.Boxes = maps.Clone(settings.Accounts), slices.Clone(settings.Boxes)
	problems := settle(&checked)
	if settings.Token != "" && !goodSecret(settings.Token) {
		problems = append(problems, "token is no token")
	}
	return problems
}

// settle puts a value that nobody can use back to its default, and names it.
func settle(s *Settings) (problems []string) {
	say := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	defaults := Default()
	if !addressPattern(s.Listen) {
		say("listen is no address such as %s; that one counts", defaults.Listen)
		s.Listen = defaults.Listen
	}
	if s.PublicListen != "" && !addressPattern(s.PublicListen) {
		say("public_listen is no address such as 0.0.0.0:31416; there is no public address")
		s.PublicListen = ""
	}
	if s.ClaudeSocket != "" && !filepath.IsAbs(s.ClaudeSocket) {
		say("claude_socket is no absolute path; there is no socket")
		s.ClaudeSocket = ""
	}
	if s.Memory != 0 && s.Memory < 64<<20 {
		say("memory is under 64MiB; it counts as not set")
		s.Memory = 0
	}
	if s.Turns < 1 {
		say("turns is under 1; %d counts", defaults.Turns)
		s.Turns = defaults.Turns
	}
	if s.ClaudeCodeVersion != "" && !versionPattern.MatchString(s.ClaudeCodeVersion) {
		say("claude_code_version is no version such as 2.1.300; the built-in one counts")
		s.ClaudeCodeVersion = ""
	}
	if !slices.Contains([]string{"debug", "info", "warn", "error"}, s.LogLevel) {
		say("log_level is not debug, info, warn or error; info counts")
		s.LogLevel = defaults.LogLevel
	}
	for _, name := range slices.Sorted(maps.Keys(s.Accounts)) {
		account := s.Accounts[name]
		if account.Keep < 0 || account.Keep >= 1 {
			say("accounts.%s.keep is not from 0 to under 1; nothing is kept", name)
			account.Keep = 0
		}
		if account.Turns < 0 {
			say("accounts.%s.turns is under 1; turns counts", name)
			account.Turns = 0
		}
		s.Accounts[name] = account
	}
	var boxes []Box
	for i, box := range s.Boxes {
		if problem := box.problem(boxes); problem != "" {
			where := fmt.Sprintf("boxes[%d]", i)
			if box.Name != "" {
				where = "boxes." + box.Name
			}
			say("%s%s; the box is left out", where, problem)
			continue
		}
		if box.Near != "" && !TailscaleAddress(box.Near) {
			say("boxes.%s.near is no Tailscale address; its address alone counts", box.Name)
			box.Near = ""
		}
		boxes = append(boxes, box)
	}
	if len(boxes) > maxBoxes {
		say("there are %d boxes; the first %d count", len(boxes), maxBoxes)
		boxes = boxes[:maxBoxes]
	}
	s.Boxes = boxes
	return problems
}

func (b Box) problem(others []Box) string {
	address, err := url.Parse(b.Address)
	switch {
	case !boxNamePattern.MatchString(b.Name):
		return ".name is not 1 to 64 letters, digits, dots, underscores or dashes"
	case slices.ContainsFunc(others, func(o Box) bool { return strings.EqualFold(o.Name, b.Name) }):
		return ".name is that of another box"
	case err != nil || address.Host == "" || address.Scheme != "https" && address.Scheme != "http" || address.User != nil:
		return ".address is no address such as https://203.0.113.5:31416"
	case slices.ContainsFunc(others, func(o Box) bool { return strings.EqualFold(o.Address, b.Address) }):
		return ".address is that of another box"
	case b.Pin != "" && !pinPattern.MatchString(b.Pin):
		return ".pin is not the 64 hex digits that `subrouter fingerprint` says there"
	case address.Scheme == "http" && !staysInside(address.Hostname()):
		return ".address is plain http, and a token goes in the clear to this machine or a Tailscale address alone; use https"
	case address.Scheme == "http" && b.Pin != "":
		return ".pin is of a certificate, and plain http shows none; use https"
	}
	return ""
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

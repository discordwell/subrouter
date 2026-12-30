package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Set changes one setting by its key, as the file spells it: listen, tailscale_access.users, accounts.<name>.keep. Without a
// value the key goes back to its default. What it leaves is good: a value that would not count is refused.
func Set(settings *Settings, key string, value *string) error {
	if key == "shared_servers" {
		return errors.New("a shared server is not set here: sr server add <name> --url <url> --tenant-key <key>")
	}
	if key == "boxes" || strings.HasPrefix(key, "boxes.") {
		return errors.New("a box is not set here: sr box add and sr box remove")
	}
	next, defaults := *settings, Default()
	next.Accounts = maps.Clone(settings.Accounts)
	into, known := valueAt(&next, key)
	if kind := into.of.Kind(); !known || kind == reflect.Map || into.of.Type() == reflect.TypeFor[Access]() && value != nil {
		return unknownKey(key)
	}
	at, _ := valueAt(&defaults, key)
	if err := setField(into.of, key, value, at.of); err != nil {
		return err
	}
	if mark := machineMark(); key == "host_id" && value != nil && mark != "" {
		next.HostID, _, _ = strings.Cut(next.HostID, "@")
		next.HostID += "@" + mark
	}
	into.set(into.get())
	if problems := Check(next); len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	*settings = next
	return nil
}

// Host is the name that host_id gives this machine, "" where it has none, or was given it as another machine.
func (s Settings) Host() string {
	name, mark, _ := strings.Cut(s.HostID, "@")
	if mark != "" && mark != machineMark() {
		return ""
	}
	return name
}

// machineMark is eight letters that another machine does not have, "" where the system has no word for itself, as in most containers.
var machineMark = sync.OnceValue(func() string {
	id, err := os.ReadFile("/etc/machine-id")
	if runtime.GOOS == "darwin" {
		id, err = exec.Command("/usr/sbin/sysctl", "-n", "kern.uuid").Output()
	}
	if id = bytes.TrimSpace(id); err != nil || len(id) == 0 {
		return ""
	}
	sum := sha256.Sum256(append([]byte("subrouter "), id...))
	return hex.EncodeToString(sum[:4])
})

// place is where a setting stands. That of an account stands in a copy, since a map gives none away: set puts it back.
type place struct {
	of      reflect.Value
	name    string // of the account, "" for none
	account *Account
	in      *Settings
}

func (p place) get() any { return p.of.Interface() }

func (p place) set(value any) {
	p.of.Set(reflect.ValueOf(value))
	switch {
	case p.account == nil:
	case *p.account == Account{}:
		delete(p.in.Accounts, p.name)
	default:
		if p.in.Accounts == nil {
			p.in.Accounts = map[string]Account{}
		}
		p.in.Accounts[p.name] = *p.account
	}
}

// valueAt is the place of a key, and false for one that no setting has.
func valueAt(settings *Settings, key string) (at place, known bool) {
	parts := strings.Split(key, ".")
	if parts[0] == "accounts" && len(parts) >= 3 {
		// The name of an account may hold dots itself.
		name := strings.Join(parts[1:len(parts)-1], ".")
		account := settings.Accounts[name]
		of, known := fieldOf(reflect.ValueOf(&account).Elem(), parts[len(parts)-1])
		return place{of: of, name: name, account: &account, in: settings}, known
	}
	at.of = reflect.ValueOf(settings).Elem()
	for _, part := range parts {
		if at.of, known = fieldOf(at.of, part); !known {
			return place{}, false
		}
	}
	return at, true
}

func setField(field reflect.Value, key string, value *string, fallback reflect.Value) error {
	if value == nil {
		field.Set(fallback)
		return nil
	}
	if list, ok := field.Addr().Interface().(*[]string); ok {
		*list = nil
		for item := range strings.SplitSeq(*value, ",") {
			if item = strings.TrimSpace(item); item != "" {
				*list = append(*list, item)
			}
		}
		return nil
	}
	raw := []byte(*value)
	if kind := field.Kind(); kind == reflect.String || field.Type() == reflect.TypeFor[Size]() || field.Type() == reflect.TypeFor[Span]() {
		raw = []byte(strconv.Quote(*value))
	}
	parsed := reflect.New(field.Type())
	if json.Unmarshal(raw, parsed.Interface()) != nil {
		return fmt.Errorf("%s is not %s", key, kindOf(field.Type()))
	}
	field.Set(parsed.Elem())
	return nil
}

func fieldOf(of reflect.Value, key string) (reflect.Value, bool) {
	if of.Kind() == reflect.Struct {
		for name, field := range fields(of) {
			if name == key {
				return field, true
			}
		}
	}
	return reflect.Value{}, false
}

func unknownKey(key string) error {
	known := []string{"tailscale_access.users", "tailscale_access.tags", "accounts.<name>.pinned_only", "accounts.<name>.last"}
	for _, number := range Numbers {
		known = append(known, number.Key)
	}
	for name := range Default().Fields() {
		if name != "boxes" && name != "shared_servers" && name != "accounts" && name != "tailscale_access" && !slices.Contains(known, name) {
			known = append(known, name)
		}
	}
	slices.Sort(known)
	return fmt.Errorf("%s %s. There are: %s", key, noSetting, strings.Join(known, ", "))
}

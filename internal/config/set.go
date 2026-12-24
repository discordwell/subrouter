package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Set changes one setting by its key, as the file spells it: listen, tailscale_access.users, accounts.<name>.keep. Without a
// value the key goes back to its default. What it leaves is good: a value that would not count is refused.
func Set(settings *Settings, key string, value *string) error {
	next := *settings
	next.Accounts = maps.Clone(settings.Accounts)
	parts := strings.Split(key, ".")
	var into reflect.Value
	switch {
	case parts[0] == "boxes":
		return errors.New("a box is not set here: sr peer add and sr peer remove")
	case parts[0] == "accounts" && len(parts) >= 3:
		// The name of an account may hold dots itself.
		name := strings.Join(parts[1:len(parts)-1], ".")
		account := next.Accounts[name]
		field, ok := fieldOf(reflect.ValueOf(&account).Elem(), parts[len(parts)-1])
		if !ok {
			return unknownKey(key)
		}
		if err := setField(field, key, value, reflect.Zero(field.Type())); err != nil {
			return err
		}
		if next.Accounts == nil {
			next.Accounts = map[string]Account{}
		}
		if next.Accounts[name] = account; account == (Account{}) {
			delete(next.Accounts, name)
		}
	default:
		into = reflect.ValueOf(&next).Elem()
		fallback := reflect.ValueOf(Default())
		for _, part := range parts {
			field, ok := fieldOf(into, part)
			if !ok {
				return unknownKey(key)
			}
			initial, _ := fieldOf(fallback, part)
			into, fallback = field, initial
		}
		if into.Kind() == reflect.Map || into.Type() == reflect.TypeFor[Access]() && value != nil {
			return unknownKey(key)
		}
		if err := setField(into, key, value, fallback); err != nil {
			return err
		}
	}
	if problems := Check(next); len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	*settings = next
	return nil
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
	if kind := field.Kind(); kind == reflect.String || field.Type() == reflect.TypeFor[Size]() {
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
	if of.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	for i := range of.NumField() {
		if name, _, _ := strings.Cut(of.Type().Field(i).Tag.Get("json"), ","); name == key && name != "-" {
			return of.Field(i), true
		}
	}
	return reflect.Value{}, false
}

func unknownKey(key string) error {
	var known []string
	for _, field := range reflect.VisibleFields(reflect.TypeFor[Settings]()) {
		if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name != "-" && name != "boxes" && name != "accounts" && name != "tailscale_access" {
			known = append(known, name)
		}
	}
	known = append(known, "tailscale_access.users", "tailscale_access.tags", "accounts.<name>.keep", "accounts.<name>.pinned_only", "accounts.<name>.turns")
	slices.Sort(known)
	return fmt.Errorf("%s is no setting. There are: %s", key, strings.Join(known, ", "))
}

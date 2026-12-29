package main

import (
	"bytes"
	"strings"
	"testing"
)

// What a person types at `Switch to (#)`. Escape leaves it, after a digit too, or to dismiss the prompt would switch accounts. An arrow
// key begins with the same byte and is none. A closed terminal is an empty answer, which switches nothing, and no Escape.
func TestReadSwitchSelection(t *testing.T) {
	for typed, want := range map[string]struct {
		answer    string
		cancelled bool
		shown     string // raw mode echoes nothing, so the prompt draws what is typed
	}{
		"\x1b": {"", true, ""}, "3\x1b": {"", true, ""}, "4\x03": {"", true, ""}, "\x1b[A\x1b[B7\r": {"7", false, "7"},
		"12\r": {"12", false, "12"}, "19\x7f2\r": {"12", false, "\b \b"}, "": {"", false, ""},
	} {
		keys := make(chan byte, len(typed)+1)
		for i := range len(typed) {
			keys <- typed[i]
		}
		close(keys)
		var out bytes.Buffer
		if answer, cancelled := readSwitchSelection(&out, keys); answer != want.answer || cancelled != want.cancelled || !strings.Contains(out.String(), want.shown) {
			t.Errorf("%q is %q, cancelled %t, and shows %q", typed, answer, cancelled, out.String())
		}
	}
}

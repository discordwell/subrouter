package burnpace

import (
	"slices"
	"testing"
)

// The expected values are those of Python's textwrap.wrap.
func TestWrapMatchesTextwrap(t *testing.T) {
	for _, c := range wrapCases {
		if got := wrap(c.text, c.limit); !slices.Equal(got, c.want) {
			t.Errorf("wrap(%q, %d)\n got %q\nwant %q", c.text, c.limit, got, c.want)
		}
	}
}

var wrapCases = []struct {
	text  string
	limit int
	want  []string
}{
	{"2 unmeasured · 1 auth-invalid — not in the numbers: cut-new, cut-old, dead-one", 20, []string{"2 unmeasured · 1", "auth-invalid — not", "in the numbers: cut-", "new, cut-old, dead-", "one"}},
	{"see abcdefgh-1234567890123456 x", 20, []string{"see abcdefgh-", "1234567890123456 x"}},
	{"abcd xxxxxxxxxxxx", 5, []string{"abcd ", "xxxxx", "xxxxx", "xx"}},
	{"  leading spaces stay on the first line", 12, []string{"  leading", "spaces stay", "on the first", "line"}},
	{"a -- b and x--y", 6, []string{"a -- b", "and x", "--y"}},
	{"", 20, nil},
}

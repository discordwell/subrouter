package main

import (
	"flag"
	"io"
	"reflect"
	"testing"
)

// Go's flag package stops at the first positional argument, so a flag typed
// after an account or server name used to be silently ignored. These tests
// pin that subcommands taking positionals accept flags on either side.

func TestParseFlagsAnywhereSemantics(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		wantPos    []string
		wantDryRun bool
		wantName   string
	}{
		{[]string{"a", "--dry-run", "b"}, []string{"a", "b"}, true, ""},
		{[]string{"--name", "x", "a"}, []string{"a"}, false, "x"},
		{[]string{"a", "--", "--dry-run", "b"}, []string{"a", "--dry-run", "b"}, false, ""},
		{[]string{"--dry-run", "--", "-x"}, []string{"-x"}, true, ""},
		{nil, nil, false, ""},
	} {
		flags := flag.NewFlagSet("t", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		dryRun := flags.Bool("dry-run", false, "")
		name := flags.String("name", "", "")
		got, err := parseFlagsAnywhere(flags, tc.args)
		if err != nil {
			t.Fatalf("%q: %v", tc.args, err)
		}
		if !reflect.DeepEqual(got, tc.wantPos) || *dryRun != tc.wantDryRun || *name != tc.wantName {
			t.Fatalf("%q: positional=%q dry-run=%v name=%q", tc.args, got, *dryRun, *name)
		}
	}
	flags := flag.NewFlagSet("t", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if _, err := parseFlagsAnywhere(flags, []string{"a", "--unknown"}); err == nil {
		t.Fatal("unknown trailing flag was accepted")
	}
	// Two commands that had a parser of their own before.
	if selector, console, err := parseQwenLoginArgs([]string{"acct", "--console-account", "me@example.com"}); err != nil || selector != "acct" || console != "me@example.com" {
		t.Errorf("sr qwen login: %q, %q, %v", selector, console, err)
	}
	if names, _, remote, err := (srRunner{program: "sr"}).parseTenantArgs("create", []string{"acme", "--server", "local"}, 1); err != nil || remote || !reflect.DeepEqual(names, []string{"acme"}) {
		t.Errorf("sr tenant create: %q, %t, %v", names, remote, err)
	}
}

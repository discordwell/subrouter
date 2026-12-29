package tailnet

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Who may use a daemon that goes by the tailnet: whoever `tailscale whois` names, and with a list only who is on it. Nobody gets
// in by an error of any kind, and nobody when the mode is off.
func TestWhoIsLetInByTheTailnet(t *testing.T) {
	const (
		person = `{"Node":{"Name":"laptop.example.ts.net.","Tags":null},"UserProfile":{"LoginName":"alice@example.com"}}`
		tagged = `{"Node":{"Name":"box.example.ts.net.","Tags":["tag:dev"]},"UserProfile":{"LoginName":"tagged-devices"}}`
	)
	alice, bob, dev, ci := []string{"alice@example.com"}, []string{"bob@example.com"}, []string{"dev"}, []string{"tag:ci"}
	for _, c := range []struct {
		says        string // what tailscale prints. It fails when that is empty
		users, tags []string
		as          string // who is let in, or ""
	}{
		{person, nil, nil, "laptop.example.ts.net (alice@example.com)"},
		{person, alice, nil, "laptop.example.ts.net (alice@example.com)"},
		{person, alice, ci, "laptop.example.ts.net (alice@example.com)"}, // one of the two lists is enough
		{person, bob, dev, ""},
		{person, bob, nil, ""},
		{person, nil, ci, ""},
		{tagged, nil, dev, "box.example.ts.net (tag:dev)"},
		{tagged, alice, []string{"tag:dev"}, "box.example.ts.net (tag:dev)"},
		{tagged, alice, ci, ""},
		{"", nil, nil, ""},
		{"not json", nil, nil, ""},
		{`{"Node":{"Name":"x"},"UserProfile":{"LoginName":""}}`, nil, nil, ""},
	} {
		cli, asked := filepath.Join(t.TempDir(), "tailscale"), filepath.Join(t.TempDir(), "asked")
		script := "#!/bin/sh\necho \"$*\" > '" + asked + "'\n[ -n '" + c.says + "' ] && echo '" + c.says + "'\n"
		if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		resolver, err := NewResolver(cli)
		if err != nil {
			t.Fatal(err)
		}
		who, ok := (&Authorizer{Resolver: resolver, Users: c.users, Tags: c.tags}).Authorize(context.Background(), "100.64.0.5:52344")
		if ok != (c.as != "") || ok && who.String() != c.as {
			t.Errorf("%s with the users %v and tags %v: let in %v as %s, want %q", c.says, c.users, c.tags, ok, who, c.as)
		}
		if got, _ := os.ReadFile(asked); strings.TrimSpace(string(got)) != "whois --json 100.64.0.5" {
			t.Errorf("tailscale was asked %q", got)
		}
	}
	for _, off := range []*Authorizer{nil, {}} {
		if _, ok := off.Authorize(context.Background(), "100.64.0.5:1"); ok {
			t.Errorf("%+v lets somebody in", off)
		}
	}
}

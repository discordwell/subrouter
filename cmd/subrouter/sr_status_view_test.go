package main

import (
	"os"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// `sr` and `sr status` once showed a box, or the team's storage, and hid the accounts of the machine that they ran on. A box named
// for one command does not take the page there, and "local" brings it here whatever the storage is.
func TestUsageViewsShowThisMachine(t *testing.T) {
	for _, test := range []struct {
		server  string
		storage broker.CredentialSource
		views   []string
	}{
		{"box", broker.CredentialSourceLegacy, []string{"", "status"}},
		{"local", broker.CredentialSourceTeam, []string{"", "status", "switch"}},
	} {
		for _, view := range test.views {
			sandboxHostConfig(t)
			t.Setenv("SUBROUTER_SERVER", "")
			t.Setenv("SUBROUTER_CODEX_SERVER", test.server)
			boxesHere(t, config.Box{Name: "box", Address: "https://203.0.113.7:31415", AdminToken: "t"})
			if err := broker.SaveConfig(os.Getenv("SUBROUTER_CLOUD_CONFIG"), broker.Config{BaseURL: "http://127.0.0.1:1", AccessToken: "a", RefreshToken: "b",
				TeamID: "team", CredentialSource: test.storage}); err != nil {
				t.Fatal(err)
			}
			serveLocalPeerView(t, peerViewHandler(t, livePeer(t, "box", nil)))
			serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{codexRow("here@example.com", true, 0, 20)}, true, nil)
			var out strings.Builder
			runner := srRunner{program: "sr", in: strings.NewReader(""), out: &out, errOut: &out, store: accounts.DefaultCodexStore()}
			err := runner.run(t.Context(), strings.Fields(view))
			if got := out.String(); err != nil || !strings.Contains(got, "here@example.com") || !strings.Contains(got, "Server: box") {
				t.Errorf("SUBROUTER_CODEX_SERVER=%s sr %s with %s storage: %v\n%s", test.server, view, test.storage, err, got)
			}
		}
	}
}

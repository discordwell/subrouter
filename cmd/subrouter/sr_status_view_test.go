package main

// Kept from the retired house-grammar tests (sr_grammar_test.go, 2026-09): the
// status view and locked-help guards are not grammar, and still hold.

import (
	"context"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
)

// `sr` and `sr status` showed the BOX and nothing else on any machine with a
// configured server -- a laptop whose own Claude profiles were actively
// serving traffic reported only the box's accounts in its total.
//
// Three copies of one early return caused it: status, defaultInteractive, and
// the dispatch routing (shouldRouteSRCommand returns true by default, so
// `sr status` never even reached status). Whatever server is selected, the
// table has this machine's accounts and then each box.
func TestUsageViewsShowLocalAndServerTogether(t *testing.T) {
	sandboxHostConfig(t)

	serveLocalPeerView(t, peerViewHandler(t, livePeer(t, "box", nil)))

	boxesHere(t, config.Box{Name: "box", Address: "https://203.0.113.7:31415", AdminToken: "t"})

	// The credential source here is Legacy -- the default for a machine with no
	// usable cloud.json, which is exactly the machine that lost its local view.
	config, err := cloudModeConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := config.EffectiveCredentialSource(); got != broker.CredentialSourceLegacy {
		t.Fatalf("fixture is not exercising the broken path: credential source = %v", got)
	}

	var out strings.Builder
	runner := srRunner{
		program: "sr", in: strings.NewReader(""),
		out: &out, errOut: &out,
		store: accounts.DefaultCodexStore(),
	}
	if err := runner.status(context.Background(), srStatusOptions{}); err != nil {
		t.Fatalf("status: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Local (this machine)") {
		t.Errorf("status dropped this machine's accounts on a legacy source:\n%s", got)
	}
	if !strings.Contains(got, "Server: box") {
		t.Errorf("status dropped the server section, so this test proves nothing:\n%s", got)
	}
}

// The other half: status must actually REACH status on a legacy machine.
func TestStatusIsNotRoutedAwayToTheServer(t *testing.T) {
	if shouldRouteSRCommand("status") {
		t.Error("status is routed to the server, which replaces the combined view with the box alone")
	}
}

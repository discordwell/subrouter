package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// A number outside the listed rows is a typo, not an account name. Before,
// "12" with two rows fell through to a substring match and switched to
// whichever account's email contained "12".
func TestSRInteractiveRejectsOutOfRangeNumber(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	store := accounts.DefaultCodexStore()
	activeAuth := testCodexAuth("active@example.com", "acct_active")
	otherAuth := testCodexAuth("user12@example.com", "acct_user12")
	for email, auth := range map[string]accounts.CodexAuthFile{
		"active@example.com": activeAuth,
		"user12@example.com": otherAuth,
	} {
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email:   email,
			AddedAt: time.Now().UTC().Format(time.RFC3339),
			Auth:    auth,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := accounts.WriteActiveCodexAuth(activeAuth); err != nil {
		t.Fatal(err)
	}

	serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{
		codexRow("active@example.com", true, 0, 20),
		codexRow("user12@example.com", false, 0, 20),
	}, true, nil)
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: store, out: &out, errOut: &out}

	for _, answer := range []string{"12\n", "3\n", "0\n", "-1\n"} {
		runner.in = strings.NewReader(answer)
		if err := runner.run(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Fatalf("%q: err = %v, want an out-of-range selection error", answer, err)
		}
	}
	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil || !ok {
		t.Fatalf("read active auth: ok=%v err=%v", ok, err)
	}
	email, err := accounts.ExtractEmailFromJWT(active.Tokens.IDToken)
	if err != nil {
		t.Fatal(err)
	}
	if email != "active@example.com" {
		t.Fatalf("active email = %q, want active@example.com", email)
	}
}

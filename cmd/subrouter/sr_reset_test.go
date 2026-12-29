package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// `sr reset` has the daemon redeem and never does so itself: only the daemon knows which claim is under way and keeps a record. On this
// machine any dial but to the daemon fails the test. An option holds wherever it stands: one after the name must not spend a credit.
// The daemon keeps an account under a hash, and whoever is asked to use up a reset reads whose it is.
func TestResetHasTheDaemonRedeem(t *testing.T) {
	aliceID, bobID := "codex-owner-"+strings.Repeat("a1", 32), "codex-owner-"+strings.Repeat("b2", 32)
	alice, bob := "email="+aliceID, "email="+bobID
	for _, test := range []struct {
		args string
		want []string // what the daemon is asked
		says string   // the error, "" for none
	}{
		{"reset alice@example.com", []string{"email=alice%40example.com"}, ""},
		{"reset alice@example.com --dry-run", []string{"dry_run=true&email=alice%40example.com"}, ""},
		{"reset --best", []string{"best=true"}, ""}, // as upstream's bare sr reset
		{"reset --min-wait 1d --best --dry-run", []string{"best=true&dry_run=true&min_wait_seconds=86400"}, ""},
		{"reset alice@example.com --best", nil, "--best chooses"},
		{"reset --min-wait 1d", nil, "--min-wait applies"},
		{"reset --gto -n 5", []string{alice}, ""}, // bob is at his spend cap, which no credit lifts
		{"reset --all --yes", []string{"all=true&dry_run=true", alice, bob}, ""},
		{"reset --all", []string{"all=true&dry_run=true"}, "--yes"},
		{"reset --all --dry-run", []string{"all=true&dry_run=true"}, ""},
		{"reset --candidates", []string{"all=true&dry_run=true"}, ""},
		{"reset carol@example.com", []string{"email=carol%40example.com"}, "1 of 1"},        // it fails there
		{"reset dave@example.com", []string{"email=dave%40example.com"}, "may have landed"}, // the daemon has it, and its answer gets lost
		{"reset alice@example.com --list", nil, "--list only reports"},
		{"reset alice@example.com bob@example.com", nil, "at most one account"},
		{"reset alice@example.com --dryrun", nil, "not defined"},
	} {
		t.Run(test.args, func(t *testing.T) {
			runner, out := statusMachine(t)
			runner.in = nil
			var lock sync.Mutex // an answer that gets lost leaves its handler behind
			var asked []string
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == usageStatusRoute {
					_, _ = io.WriteString(w, `[{"id":"`+aliceID+`","label":"alice@example.com","provider":"codex","auth_mode":"oauth","complimentary_reset":{"available":true,"remaining":1},
						"windows":[{"Name":"primary","UsedPercent":100,"LimitWindowSeconds":604800,"ResetAfterSeconds":400000}]},
						{"id":"`+bobID+`","label":"bob@example.com","provider":"codex","auth_mode":"oauth","complimentary_reset":{"available":true,"remaining":1},
						"windows":[{"Name":"`+accounts.CodexSpendReachedWindowName+`","UsedPercent":100}]}]`)
					return
				}
				query := req.URL.Query()
				lock.Lock()
				asked = append(asked, query.Encode())
				lock.Unlock()
				dry := query.Has("dry_run")
				answer := resetAnswer{DryRun: dry, Results: []proxy.RateLimitResetResult{{Email: aliceID, Name: "alice@example.com", Eligible: true, DryRun: dry, Reset: !dry}}}
				switch {
				case query.Get("email") == "dave@example.com":
					panic(http.ErrAbortHandler)
				case query.Get("email") == "carol@example.com":
					answer.Results = []proxy.RateLimitResetResult{{Email: "carol@example.com", Error: "OpenAI answered 500"}}
				case query.Get("email") == bobID:
					answer.Results[0].Email, answer.Results[0].Name = bobID, "bob@example.com"
				case query.Has("all"):
					answer.Results = append(answer.Results, proxy.RateLimitResetResult{Email: bobID, Name: "bob@example.com", Eligible: true, DryRun: dry})
				}
				_ = json.NewEncoder(w).Encode(answer)
			}))
			defer daemon.Close()
			t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon.URL+"/v1")
			err := runner.run(t.Context(), strings.Fields(test.args))
			if (err == nil) != (test.says == "") || err != nil && !strings.Contains(err.Error(), test.says) {
				t.Errorf("sr %s: %v, want %q\n%s", test.args, err, test.says, out)
			}
			lock.Lock()
			defer lock.Unlock()
			if !slices.Equal(asked, test.want) {
				t.Errorf("sr %s asked the daemon %q, want %q", test.args, asked, test.want)
			}
			if strings.Contains(out.String(), "codex-owner-") || err == nil && !strings.Contains(out.String(), "@example.com") {
				t.Errorf("sr %s does not say whose reset it is:\n%s", test.args, out)
			}
		})
	}
}

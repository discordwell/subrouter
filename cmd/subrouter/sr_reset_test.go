package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// `sr reset` has the daemon redeem and never does so itself: only the daemon knows which claim is under way and keeps a record. (Until
// 2026-12-28 it redeemed at OpenAI by itself where no box was named.) On this machine any dial but to the daemon fails the test. An
// option holds wherever it stands: `sr reset <email> --dry-run` once spent a credit.
func TestResetHasTheDaemonRedeem(t *testing.T) {
	const alice, bob = "email=alice%40example.com", "email=bob%40example.com"
	for _, test := range []struct {
		args string
		want []string // what the daemon is asked
		says string   // the error, "" for none
	}{
		{"reset alice@example.com", []string{alice}, ""},
		{"reset alice@example.com --dry-run", []string{"dry_run=true&" + alice}, ""},
		{"reset", []string{"best=true"}, ""},
		{"reset --min-wait 1d", []string{"best=true&min_wait_seconds=86400"}, ""},
		{"reset --gto -n 5", []string{alice}, ""}, // bob is at his spend cap, which no credit lifts
		{"reset --all --yes", []string{"all=true&dry_run=true", alice, bob}, ""},
		{"reset --all", []string{"all=true&dry_run=true"}, "--yes"},
		{"reset --candidates", []string{"all=true&dry_run=true"}, ""},
		{"reset carol@example.com", []string{"email=carol%40example.com"}, "1 of 1"}, // it fails there
		{"reset alice@example.com --list", nil, "--list only reports"},
		{"reset alice@example.com bob@example.com", nil, "at most one account"},
		{"reset alice@example.com --dryrun", nil, "not defined"},
	} {
		t.Run(test.args, func(t *testing.T) {
			runner, out := statusMachine(t)
			runner.in = nil
			var asked []string
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == usageStatusRoute {
					_, _ = io.WriteString(w, `[{"id":"alice@example.com","provider":"codex","auth_mode":"oauth","complimentary_reset":{"available":true,"remaining":1},
						"windows":[{"Name":"primary","UsedPercent":100,"LimitWindowSeconds":604800,"ResetAfterSeconds":400000}]},
						{"id":"bob@example.com","provider":"codex","auth_mode":"oauth","complimentary_reset":{"available":true,"remaining":1},
						"windows":[{"Name":"`+accounts.CodexSpendReachedWindowName+`","UsedPercent":100}]}]`)
					return
				}
				query := req.URL.Query()
				asked = append(asked, query.Encode())
				answer := func(email string) string {
					return fmt.Sprintf(`{"email":%q,"eligible":true,"reset":%t}`, email, !query.Has("dry_run"))
				}
				switch {
				case query.Get("email") == "carol@example.com":
					_, _ = io.WriteString(w, `{"results":[{"email":"carol@example.com","error":"OpenAI answered 500"}]}`)
				case query.Has("all"):
					_, _ = io.WriteString(w, `{"dry_run":true,"results":[`+answer("alice@example.com")+`,`+answer("bob@example.com")+`]}`)
				default:
					_, _ = io.WriteString(w, `{"reset":1,"results":[`+answer("alice@example.com")+`]}`)
				}
			}))
			defer daemon.Close()
			t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon.URL+"/v1")
			err := runner.run(t.Context(), strings.Fields(test.args))
			if (err == nil) != (test.says == "") || err != nil && !strings.Contains(err.Error(), test.says) {
				t.Errorf("sr %s: %v, want %q\n%s", test.args, err, test.says, out)
			}
			if !slices.Equal(asked, test.want) {
				t.Errorf("sr %s asked the daemon %q, want %q", test.args, asked, test.want)
			}
		})
	}
}

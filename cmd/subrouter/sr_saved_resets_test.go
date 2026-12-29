package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/proxy"
)

// A saved reset can't be given back. `sr reset` alone used to redeem one, on an account of its own choice; it lists them all,
// this machine's and the boxes', in the order in which they end, and asks the daemon for nothing else. So does --list, which the
// skill and the guides name, since an older sr spends nothing on it either.
//
// The list says no more than is known and no less: an account that the provider calls ineligible can't use what it has, and a box
// whose older daemon gives only their number does not have none.
func TestResetAloneListsEverySavedResetAndUsesNone(t *testing.T) {
	const own = `[
		{"id":"work","provider":"claude","auth_mode":"oauth","complimentary_reset":{"known":true,"remaining":1},
		 "resets":[{"kind":"week","count":1,"expires_at":"2099-02-01T12:00:00Z","expiry":"read"}]},
		{"id":"undated@example.com","provider":"codex","auth_mode":"oauth","complimentary_reset":{"known":true,"remaining":2},
		 "resets":[{"kind":"codex_rate_limits","count":2,"expiry":"not_read"}]},
		{"id":"none@example.com","provider":"codex","auth_mode":"oauth","complimentary_reset":{"known":true,"remaining":0},"resets":[]},
		{"id":"refused","provider":"claude","auth_mode":"oauth","complimentary_reset":{"known":true,"remaining":1,"eligible":false,"ineligible_reason":"no_plan"},
		 "resets":[{"kind":"week","count":1,"expires_at":"2099-03-01T12:00:00Z","expiry":"read"}]},
		{"id":"counted","provider":"claude","auth_mode":"oauth","complimentary_reset":{"known":true,"available":true,"remaining":2,"eligible":true,"expires_at":"2099-04-01T12:00:00Z"}},
		{"id":"unread","provider":"claude","auth_mode":"oauth"}]`
	const boxed = `[{"id":"soon@example.com","provider":"codex","auth_mode":"oauth","complimentary_reset":{"known":true,"remaining":1},
		"resets":[{"kind":"codex_rate_limits","count":1,"expires_at":"2099-01-01T12:00:00Z","expiry":"read"}]}]`
	for _, args := range []string{"reset", "reset --list", "reset --dry-run", "reset --local"} {
		t.Run(args, func(t *testing.T) {
			runner, out := statusMachine(t)
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method != http.MethodGet:
					t.Errorf("sr %s sent %s %s", args, r.Method, r.URL)
				case r.URL.Path == usageStatusRoute:
					_, _ = io.WriteString(w, own)
				case r.URL.Path == proxy.PeersUsageStatusPath:
					_ = json.NewEncoder(w).Encode(proxy.PeersUsageStatus{Peers: []proxy.PeerUsageView{
						{Name: "home", URL: "https://203.0.113.7:31416", Reachable: true, Accounts: json.RawMessage(boxed)},
						{Name: "away", URL: "https://203.0.113.8:31416", Error: "no route to host"}}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()
			t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon.URL+"/v1")
			useRealDaemonReads(t)
			if err := runner.run(t.Context(), strings.Fields(args)); err != nil {
				t.Fatalf("sr %s: %v\n%s", args, err, out)
			}
			said, at := out.String(), 0
			for _, want := range []string{"soon@example.com", "work", "refused", "can't be used", "no plan", "counted", "2 left, the first expires 2099",
				"undated@example.com", "Not known", "unread", "Not read: away"} {
				next := strings.Index(said[at:], want)
				if next < 0 {
					t.Fatalf("sr %s: %q does not come next in\n%s", args, want, said)
				}
				at += next + len(want)
			}
			if strings.Contains(said, "none@example.com") {
				t.Errorf("sr %s names an account without a saved reset:\n%s", args, said)
			}
			t.Logf("\n%s", said)
		})
	}
}

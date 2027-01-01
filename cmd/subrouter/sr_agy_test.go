//go:build !windows

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// What is left of Google's limits stands on the page of the accounts, and agy, which has to ask Google for it, can neither hold that page
// up nor break it. The daemon shows the last answer and starts nothing.
func TestThePageWaitsForNobodyAtGoogle(t *testing.T) {
	back := time.Now().Add(49 * time.Hour).UTC().Format(time.RFC3339)
	answer := `{"command":{"data":{"groups":[{"buckets":[{"id":"gemini-weekly","remaining_fraction":0.41,"reset_time":"` + back + `"},{"id":"3p-5h"}]}]}}}`
	earlier := `{"read_at":"%[1]s","asked_at":"%[1]s","limits":[{"id":"gemini-weekly","left_pct":77},{"id":"gemini-5h","left_pct":3,"back_at":"%[1]s"}]}`
	anHourAgo := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	for name, test := range map[string]struct {
		agy, before string
		shows       string // "" for a page without a word of Google
	}{
		"it answers":                             {"echo asked >> \"$HOME/asked\"; echo '" + answer + "'", "", "Gemini, the week           41% left"},
		"it hangs, and has answered before":      {"/bin/sleep 60", fmt.Sprintf(earlier, anHourAgo), "Gemini, the week           77% left"},
		"it hangs, and has never answered":       {"/bin/sleep 60", "", ""},
		"nobody is signed in any more":           {"exit 1", fmt.Sprintf(earlier, anHourAgo), ""},
		"it is not there any more":               {"", fmt.Sprintf(earlier, anHourAgo), ""},
		"it says something that nobody foresaw":  {"echo '{\"command\":[]}'; [ \"$1\" = usage ]", "", ""},
		"it is an account without limits to see": {"echo '{\"command\":{\"data\":{}}}'", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			runner, out := statusMachine(t)
			if test.agy != "" {
				program := filepath.Join(os.Getenv("PATH"), "agy")
				putFile(t, program, "#!/bin/sh\n"+test.agy+"\n")
				if err := os.Chmod(program, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if test.before != "" {
				putFile(t, filepath.Join(os.Getenv("SUBROUTER_STATE_DIR"), "agy-usage.json"), test.before)
			} else {
				putFile(t, filepath.Join(os.Getenv("SUBROUTER_STATE_DIR"), "kept"), "")
			}
			(&daemonPages{own: plotJSON("[]"), boxes: plotPeersBody(t)}).serve(t)
			for range 2 {
				out.Reset()
				began := time.Now()
				if err := runner.run(t.Context(), []string{"status"}); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(began); took > agyWait+2*time.Second {
					t.Errorf("the page took %s", took)
				}
				if got := out.String(); strings.Contains(got, "Google") != (test.shows != "") || !strings.Contains(got, test.shows) || strings.Contains(got, "3% left") {
					t.Errorf("want %q in\n%s", test.shows, got)
				}
			}
			page := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/_subrouter/pool.json", nil)
			request.Host, request.RemoteAddr = "127.0.0.1:31415", "127.0.0.1:1"
			proxy.Server{}.Handler().ServeHTTP(page, request)
			if got := page.Body.String(); page.Code != http.StatusOK || strings.Contains(got, `"gemini-weekly"`) != (test.shows != "") {
				t.Errorf("the daemon's page: %d %s", page.Code, got)
			}
			if asked, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "asked")); err == nil && string(asked) != "asked\n" {
				t.Errorf("two looks at the page and the daemon's own asked Google each time: %q", asked)
			}
		})
	}
}

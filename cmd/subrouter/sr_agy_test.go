//go:build !windows

package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A look at the accounts shows at once what Google's program said last, and only one at a terminal has it asked anew, by a process that
// neither the person nor the terminal waits for. So agy, which needs seconds and may hang, can't hold the page up, and nobody asks Google
// while no person looks: not a script, not an agent, not the daemon (docs/design/google.md).
func TestThePageWaitsForNobodyAtGoogle(t *testing.T) {
	s := newStranger(t)
	s.env = append(s.env, "SUBROUTER_TEST_RUN="+os.Getenv("SUBROUTER_TEST_RUN")) // or what a command leaves behind would end with it (testenv)
	s.daemon(t, "")
	program := filepath.Join(s.bin, "agy")
	agy := func(does string) {
		t.Helper()
		if err := os.WriteFile(program, []byte("#!/bin/sh\n"+does+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	answered := func(before time.Duration) {
		at := time.Now().Add(-before).UTC().Format(time.RFC3339)
		s.put(t, ".subrouter/agy-usage.json", fmt.Sprintf(`{"read_at":"%[1]s","asked_at":"%[1]s","limits":[{"id":"gemini-weekly","left_pct":77},{"id":"gemini-5h","left_pct":3,"back_at":"%[1]s"}]}`, at))
	}
	// How old a figure is stands there only once a look gets a new one.
	right := func(page, left string, old bool) bool {
		return strings.Contains(page, "Gemini") == (left != "") && strings.Contains(page, left) && strings.Contains(page, "as of") == old && !strings.Contains(page, " 3%")
	}
	shows := func(page, left string, old bool) {
		t.Helper()
		if !right(page, left, old) {
			t.Errorf("want %q, old %v, in\n%s", left, old, page)
		}
	}
	look := func() (page string) { // of a script
		t.Helper()
		page, err := s.sr("status")
		if err != nil {
			t.Fatalf("%v\n%s", err, page)
		}
		return page
	}
	becomes := func(left string) {
		t.Helper()
		page := look()
		for until := time.Now().Add(setupWaitTimeout); !right(page, left, false) && time.Now().Before(until); page = look() {
			time.Sleep(20 * time.Millisecond)
		}
		shows(page, left, false)
	}
	const before, after = "  77%", "  41%"

	// It hangs until the test lets it go.
	agy(`echo "$1" >> "$HOME/asked"; while [ ! -e "$HOME/go" ]; do sleep 0.1; done
echo '{"command":{"data":{"groups":[{"buckets":[{"id":"gemini-weekly","remaining_fraction":0.41,"reset_time":"` + time.Now().Add(49*time.Hour).UTC().Format(time.RFC3339) + `"},{"id":"3p-5h"}]}]}}}'`)
	answered(time.Minute)
	began := time.Now()
	shows(s.atATerminal(t, "", "status"), before, false) // a fresh answer serves
	usual := time.Since(began)
	answered(time.Hour)
	shows(look(), before, true)
	if page, err := s.sr("status", "--json"); err != nil || !strings.Contains(page, `"left_pct": 77`) {
		t.Errorf("as JSON: %v\n%s", err, page)
	}
	if response, err := http.Get("http://" + s.listen + "/_subrouter/pool.json"); err != nil {
		t.Error(err)
	} else if page, _ := io.ReadAll(response.Body); response.Body.Close() != nil || !strings.Contains(string(page), `"gemini-weekly"`) {
		t.Errorf("the daemon's page: %s", page)
	}
	if asked := s.file("asked"); asked != "" {
		t.Errorf("without a person who looks, or with a fresh answer, agy was asked for %q", asked)
	}

	pages := make(chan string, 2)
	began = time.Now()
	for range cap(pages) {
		go func() { pages <- s.atATerminal(t, "", "status") }()
	}
	for range cap(pages) {
		shows(<-pages, before, true)
	}
	if took := time.Since(began); took > 2*usual+time.Second {
		t.Errorf("with an agy that hangs a look took %s, and %s without", took, usual)
	}
	s.put(t, "go", "")
	becomes(after)
	if asked := s.file("asked"); asked != "usage\n" {
		t.Errorf("for two looks at once agy was asked for %q", asked)
	}

	// Without a network agy's exit status is the one of nobody being signed in (1.6.7).
	agy(`echo "$1" >> "$HOME/tried"; echo "Error: could not verify saved credentials: no such host" >&2; exit 1`)
	answered(time.Hour)
	shows(s.atATerminal(t, "", "status"), before, true)
	for until := time.Now().Add(setupWaitTimeout); s.file("tried") != "usage\nlogin\n" && time.Now().Before(until); {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // for what it writes then
	shows(look(), before, true)

	agy(`echo "Error: not signed in; run 'agy login' to sign in" >&2; exit 1`)
	answered(time.Hour)
	shows(s.atATerminal(t, "", "status"), before, true)
	becomes("")

	if err := os.Remove(program); err != nil {
		t.Fatal(err)
	}
	answered(time.Hour)
	shows(s.atATerminal(t, "", "status"), before, true)
	becomes("")
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

var signInAgain = []proxy.Need{{Kind: "login", About: "a", Do: "sr claude addr a", Words: "its login no longer works"}}

// needsDaemon is this machine's daemon, whose page asks needs of the person: nil while it
// does not know. It answers nothing while it is broken.
type needsDaemon struct {
	needs  []proxy.Need
	broken bool
	asked  int // for the page
	reads  int // of the accounts at their providers, by whoever wants to know how they stand
}

func (d *needsDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "usage-status") && r.URL.Query().Get("snapshot") == "" {
		d.reads++
	}
	if r.URL.Path != proxy.PeersUsageStatusPath || d.broken {
		http.Error(w, "", http.StatusInternalServerError)
		return
	}
	d.asked++
	_ = json.NewEncoder(w).Encode(proxy.PeersUsageStatus{Needs: d.needs})
}

// needsChat is a chat of agent on this machine with that daemon. line draws its status
// line, and a lookup that it starts has ended when it returns.
func needsChat(t *testing.T, agent string) (d *needsDaemon, ledger sessionLedger, launch sessionLaunchRecord, line func() string) {
	t.Helper()
	config := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	d = &needsDaemon{needs: signInAgain}
	serveLocalPeerView(t, d.ServeHTTP)
	store := t.TempDir()
	ledger = newSessionLedger(store)
	launch, err := ledger.startLaunch(sessionLaunchRecord{Agent: agent, LocalBaseURL: os.Getenv("SUBROUTER_LOCAL_BASE_URL")})
	if err != nil {
		t.Fatal(err)
	}
	was := startSessionRefresh
	t.Cleanup(func() { startSessionRefresh = was })
	startSessionRefresh = func(args []string) error { return runSessionRefresh("sr", args[1:]) }
	return d, ledger, launch, func() string {
		var out bytes.Buffer
		if err := runSessionStatusLine("sr", []string{"--launch", launch.ID, "--store-dir", store}, strings.NewReader(`{"session_id":"s-1"}`), &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
}

// older makes what the chats of this machine know of the needs that much older.
func older(t *testing.T, ledger sessionLedger, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := os.Chtimes(needsPath(ledger), at, at); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	_ = filepath.WalkDir(ledger.dir, func(path string, _ os.DirEntry, _ error) error {
		if strings.HasSuffix(path, ".refresh") { // a lookup that failed is not made again at once
			return os.Remove(path)
		}
		return nil
	})
}

func TestAChatShowsWhatOnlyThePersonCanDo(t *testing.T) {
	d, ledger, _, line := needsChat(t, "claude")
	line() // which starts the first lookup
	if got := line(); strings.Count(got, "sr claude addr a") != 1 {
		t.Fatalf("a login has ended, and the chat says:\n%s", got)
	}

	d.broken = true
	older(t, ledger, 2*sessionUsageCacheTTL)
	line()
	if got := line(); !strings.Contains(got, "sr claude addr a") {
		t.Fatalf("a daemon that is away for a moment hides the need:\n%s", got)
	}
	d.broken = false
	d.needs = nil // it has just begun, and has not read its accounts
	older(t, ledger, 2*sessionUsageCacheTTL)
	line()
	if got := line(); !strings.Contains(got, "sr claude addr a") {
		t.Fatalf("a daemon that does not know yet hides the need:\n%s", got)
	}
	d.broken = true
	older(t, ledger, 2*sessionStaleAfter)
	if got := line(); strings.Contains(got, "sr claude addr a") {
		t.Fatalf("nobody knows any more whether it is so, and the chat says:\n%s", got)
	}

	d.broken, d.needs = false, signInAgain
	older(t, ledger, 2*sessionUsageCacheTTL)
	line()
	settings := `{"statusLine":{"type":"command","command":"echo 'mine'; echo 'sr claude addr a: its login no longer works'"}}`
	if err := os.WriteFile(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := line(); !strings.Contains(got, "mine") || strings.Count(got, "sr claude addr a") != 1 {
		t.Fatalf("the person's own line says it already, and the chat says:\n%s", got)
	}
	_ = os.Remove(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "settings.json"))

	d.needs = []proxy.Need{} // the person signed in
	older(t, ledger, 2*sessionUsageCacheTTL)
	line()
	if got := line(); strings.Contains(got, "sr claude addr a") {
		t.Fatalf("it is done, and the chat still says:\n%s", got)
	}
}

// Claude Code draws the line of an idle chat anew every 30 seconds. Eight that stand open
// ask the daemon once for all, also while it does not know what a person has to do, and
// have it look up no account at its provider.
func TestIdleChatsAskOnceAndNoProvider(t *testing.T) {
	d, ledger, launch, _ := needsChat(t, "claude")
	d.needs = nil
	chats := func(tokens int) {
		older(t, ledger, 2*sessionUsageCacheTTL)
		for i := range 8 {
			input := fmt.Sprintf(`{"session_id":"s-%d","context_window":{"total_input_tokens":%d}}`, i, tokens)
			if err := runSessionStatusLine("sr", []string{"--launch", launch.ID, "--store-dir", filepath.Dir(ledger.dir)}, strings.NewReader(input), io.Discard); err != nil {
				t.Fatal(err)
			}
		}
	}
	chats(0)
	d.asked, d.reads = 0, 0
	chats(0)
	if d.asked != 1 || d.reads != 0 {
		t.Fatalf("eight idle chats asked %d times what a person has to do, and had the accounts read %d times", d.asked, d.reads)
	}
	chats(1000)
	if d.reads == 0 {
		t.Fatal("the chats work, and nobody looks up how their accounts stand")
	}
}

// Codex has no status line of sr's, so its chat says it when it has ended. A Claude chat
// has said it all along.
func TestACodexChatSaysItWhenItHasEnded(t *testing.T) {
	for agent, want := range map[string]int{"codex": 1, "claude": 0} {
		_, ledger, launch, _ := needsChat(t, agent)
		if _, _, err := ledger.observe(sessionObservation{Agent: agent, SessionID: "s-1", LaunchID: launch.ID}); err != nil {
			t.Fatal(err)
		}
		srRunner{}.readNeeds(context.Background(), ledger)
		var out bytes.Buffer
		printLaunchSessionSummary(&out, ledger, launch.ID, "sr", "sr codex resume")
		if got := strings.Count(out.String(), "sr claude addr a"); got != want {
			t.Errorf("%s: said %d times, want %d:\n%s", agent, got, want, out.String())
		}
	}
}

// The page of the boxes may take seconds while one is away, and whoever chooses an account
// is not to wait for it.
func TestThePickerDoesNotWaitForTheNeeds(t *testing.T) {
	d, _, _, _ := needsChat(t, "claude")
	srRunner{store: accounts.CodexStore{Dir: t.TempDir()}}.accountPickerUsage(context.Background(), srServerConfig{Name: "local", URL: os.Getenv("SUBROUTER_LOCAL_BASE_URL")})
	if d.asked != 0 {
		t.Fatal("the picker asked for the page of the boxes")
	}
}

func TestStatusSaysLastWhatOnlyThePersonCanDo(t *testing.T) {
	var read atomic.Bool // the accounts, for the table
	rows := plotRowsBody(t, someAccounts()...)
	runner, out := statusMachine(t)
	(&daemonPages{own: func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		read.Store(true)
		rows(w, r)
	}, boxes: func(w http.ResponseWriter, _ *http.Request) {
		page := proxy.PeersUsageStatus{Peers: []proxy.PeerUsageView{livePeer(t, "box", boxAccounts())}, Needs: []proxy.Need{}}
		if read.Load() {
			page.Needs = signInAgain
		}
		_ = json.NewEncoder(w).Encode(page)
	}}).serve(t)
	if err := runner.run(t.Context(), []string{"status"}); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); !strings.HasPrefix(lines[len(lines)-1], "sr claude addr a") {
		t.Fatalf("the table is of a login that ended, and the last line does not say what to do:\n%s", out)
	}
}

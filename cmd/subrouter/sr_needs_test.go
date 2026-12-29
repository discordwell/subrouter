package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

var signInAgain = []proxy.Need{{Kind: "login", About: "a", Do: "sr claude addr a", Words: "its login no longer works"}}

// needsDaemon is this machine's daemon, whose page asks needs of the person: nil while it
// does not know. It answers nothing while it is broken.
type needsDaemon struct {
	needs  []proxy.Need
	broken bool
	asked  int // for the line of a chat
	others int // for any other page, which would read accounts at their providers or ask a box
}

func (d *needsDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != proxy.ChatLinePath {
		d.others++
	}
	if d.broken {
		http.Error(w, "", http.StatusInternalServerError)
		return
	}
	d.asked++
	_ = json.NewEncoder(w).Encode(proxy.ChatLine{Needs: d.needs})
}

// needsChat is a chat on this machine with that daemon. line draws its status line, as if the last was so long ago.
func needsChat(t *testing.T) (d *needsDaemon, line func(ago time.Duration) string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	d = &needsDaemon{needs: signInAgain}
	serveLocalPeerView(t, d.ServeHTTP)
	store := t.TempDir()
	launch := launchNote{ID: newLaunchID(), Agent: "claude"}.begin(store).ID
	return d, func(ago time.Duration) string {
		note := readChatNote(chatNoteFile(store, launch))
		note.At, note.NeedsAt = note.At.Add(-ago), note.NeedsAt.Add(-ago)
		note.write(chatNoteFile(store, launch))
		var out bytes.Buffer
		if err := runSessionStatusLine("sr", []string{"--launch", launch, "--store-dir", store}, strings.NewReader(`{"session_id":"s-1"}`), &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
}

func TestAChatShowsWhatOnlyThePersonCanDo(t *testing.T) {
	d, line := needsChat(t)
	if got := line(0); strings.Count(got, "sr claude addr a") != 1 {
		t.Fatalf("a login has ended, and the chat says:\n%s", got)
	}

	d.broken = true
	if got := line(2 * chatLineEvery); !strings.Contains(got, "sr claude addr a") || !strings.Contains(got, "sr: waiting") {
		t.Fatalf("a daemon that is away for a moment hides what it said:\n%s", got)
	}
	d.broken = false
	d.needs = nil // it has just begun, and has not read its accounts
	if got := line(2 * chatLineEvery); !strings.Contains(got, "sr claude addr a") {
		t.Fatalf("a daemon that does not know yet hides the need:\n%s", got)
	}
	d.broken = true
	if got := line(2 * chatLineKept); strings.Contains(got, "sr claude addr a") || !strings.Contains(got, "the daemon does not answer") {
		t.Fatalf("nobody knows any more whether it is so, and the chat says:\n%s", got)
	}

	d.broken, d.needs = false, signInAgain
	settings := `{"statusLine":{"type":"command","command":"echo 'mine'; echo 'sr claude addr a: its login no longer works'"}}`
	if err := os.WriteFile(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := line(2 * chatLineEvery); !strings.Contains(got, "mine") || strings.Count(got, "sr claude addr a") != 1 {
		t.Fatalf("the person's own line says it already, and the chat says:\n%s", got)
	}
	_ = os.Remove(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "settings.json"))

	d.needs = []proxy.Need{} // the person signed in
	if got := line(2 * chatLineEvery); strings.Contains(got, "sr claude addr a") {
		t.Fatalf("it is done, and the chat still says:\n%s", got)
	}
}

// Claude Code draws the line at each step of a turn, and that of an idle chat every 30 seconds. The daemon is asked now and then, and
// for nothing that has it read an account at its provider or ask a box.
func TestAChatsLineCostsTheDaemonLittle(t *testing.T) {
	d, line := needsChat(t)
	for range 20 {
		line(0)
	}
	line(2 * chatLineEvery)
	if d.asked != 2 || d.others != 0 {
		t.Fatalf("21 draws in half a minute asked %d times for the line and %d times for other pages", d.asked, d.others)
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

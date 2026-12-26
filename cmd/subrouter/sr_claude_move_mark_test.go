package main

// PATCHES 123: a move cut short anywhere leaves one place that refreshes the
// chain. Before, a move that died after the upload -- killed, its connection
// lost, the server gone mid-check -- left two live holders of one refresh
// token, and both daemons try a refresh in the same minute before the access
// token expires. A rerun of the move then sent the copy here again, over a
// chain the server may have rotated in the meantime.

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
)

// requireMarked fails unless the local profile is marked as moving to server.
func (m *grammarMachine) requireMarked(name, server string) {
	m.t.Helper()
	profile, ok := agentclaude.DefaultStore().FindProfile(name)
	if !ok {
		m.t.Fatalf("local profile %q is gone", name)
	}
	if profile.MovingTo != server {
		m.t.Fatalf("local profile %q is marked as moving to %q, want %q", name, profile.MovingTo, server)
	}
}

// requireLocalRefreshRefused fails unless a forced refresh here is refused
// without the token endpoint ever seeing the local refresh token.
func (m *grammarMachine) requireLocalRefreshRefused(name string) {
	m.t.Helper()
	endpoint := newFakeClaudeTokenEndpoint()
	store := agentclaude.DefaultStore()
	profile, _ := store.FindProfile(name)
	_, _, err := store.ForceRefreshCredential(context.Background(), &http.Client{Transport: endpoint}, profile)
	if !errors.Is(err, agentclaude.ErrProfileMoving) {
		m.t.Fatalf("a forced refresh of the marked profile %q: %v, want ErrProfileMoving", name, err)
	}
	if endpoint.issued != 0 || len(endpoint.spentSet) != 0 {
		m.t.Fatalf("the marked profile %q reached the token endpoint", name)
	}
	listed, err := store.ListAccounts(context.Background())
	if err != nil {
		m.t.Fatal(err)
	}
	for _, account := range listed {
		if account.ID == name {
			m.t.Fatalf("the marked profile %q is still listed to serve", name)
		}
	}
}

func (b *grammarBox) importsSeen() int {
	n := 0
	for _, request := range b.seen() {
		if request == http.MethodPost+" "+serverAccountImportPath {
			n++
		}
	}
	return n
}

// A move whose check fails after the upload keeps the copy here, marked: it
// is neither served nor refreshed here, so the server is the only refresher.
// Run again once the server can use it, the move finishes without a second
// upload.
func TestAMoveCutShortAfterTheUploadLeavesOneRefresherAndFinishesWhenRunAgain(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("work")
	box := m.boxes["home"]
	armBox(box, func(b *grammarBox) { b.unusable = true })

	_, err := m.run("sr", "claude", "move", "work", "home")
	if err == nil || !strings.Contains(err.Error(), "local copy KEPT") || !strings.Contains(err.Error(), "run the move again") {
		t.Fatalf("a move whose check failed: %v", err)
	}
	if _, ok := box.holds("work"); !ok {
		t.Fatal("fixture: the box did not receive the upload")
	}
	m.requireMarked("work", "home")
	m.requireLocalRefreshRefused("work")

	armBox(box, func(b *grammarBox) { b.unusable = false; b.requests = nil })
	out, err := m.run("sr", "claude", "move", "work", "home")
	if err != nil {
		t.Fatalf("the move run again: %v\n%s", err, out)
	}
	if n := box.importsSeen(); n != 0 {
		t.Fatalf("the move run again uploaded %d times; the box already held the account\n%s", n, out)
	}
	if !strings.Contains(out, "earlier move that did not finish") {
		t.Fatalf("the move run again did not say it finished an earlier one:\n%s", out)
	}
	m.requireNoLocalProfile("work")
	m.requireRefreshTokenHeldOnce("work")
}

// A removal deletes the login before its name. A move that was cut off between
// the two left a name without a login, and run again it takes that name away,
// but only while the server has the login.
func TestAMoveCutShortInItsRemovalIsFinishedByTheNextRun(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("work")
	box := m.boxes["home"]
	armBox(box, func(b *grammarBox) { b.unusable = true })
	if _, err := m.run("sr", "claude", "move", "work", "home"); err == nil {
		t.Fatal("fixture: the first move should fail its check")
	}
	if err := os.Remove(filepath.Join(agentclaude.DefaultStore().ClaudeConfigDir("work"), ".credentials.json")); err != nil {
		t.Fatal(err)
	}

	_, err := m.run("sr", "claude", "move", "work", "home")
	if err == nil || !strings.Contains(err.Error(), "cannot vouch for its own") {
		t.Fatalf("the move run again while the server cannot use the login: %v", err)
	}
	m.requireMarked("work", "home")

	armBox(box, func(b *grammarBox) { b.unusable = false; b.requests = nil })
	out, err := m.run("sr", "claude", "move", "work", "home")
	if err != nil {
		t.Fatalf("the move run again: %v\n%s", err, out)
	}
	if n := box.importsSeen(); n != 0 {
		t.Fatalf("the move run again uploaded %d times with no login here\n%s", n, out)
	}
	if _, ok := box.holds("work"); !ok {
		t.Fatal("the server lost the login")
	}
	m.requireNoLocalProfile("work")
}

// The class this patch closes: a rerun of a cut-short move must never send
// the copy here over a chain the server rotated in between. Before, the
// rerun uploaded the spent copy and the server was left holding a dead login.
func TestARerunNeverSendsTheMarkedCopyOverTheServersRotation(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("work")
	box := m.boxes["home"]
	endpoint := newFakeClaudeTokenEndpoint()
	armBox(box, func(b *grammarBox) { b.unusable = true })
	if _, err := m.run("sr", "claude", "move", "work", "home"); err == nil {
		t.Fatal("fixture: the first move should fail its check")
	}

	// The server refreshes the chain it was sent, as its sweep does near expiry.
	armBox(box, func(b *grammarBox) {
		sent := b.held["work"]
		access, refresh, ok := endpoint.rotate(sent.RefreshToken)
		if !ok {
			t.Fatal("fixture: the box could not rotate the chain")
		}
		sent.AccessToken, sent.RefreshToken = access, refresh
		b.held["work"] = sent
		b.unusable = false
		b.requests = nil
	})

	out, err := m.run("sr", "claude", "move", "work", "home")
	if err != nil {
		t.Fatalf("the move run again: %v\n%s", err, out)
	}
	if n := box.importsSeen(); n != 0 {
		t.Fatalf("the rerun sent the copy here over the server's rotated chain (%d uploads)\n%s", n, out)
	}
	m.requireNoLocalProfile("work")
	m.requireOneLiveChain("work", endpoint)
}

// A move killed after the mark and before the upload is finished by the
// next run: the server lists nothing of the name, so the copy here is sent.
func TestAMoveKilledBeforeTheUploadIsFinishedByTheNextRun(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("work")
	if err := agentclaude.DefaultStore().MarkProfileMoving("work", "home", ""); err != nil {
		t.Fatal(err)
	}
	m.requireLocalRefreshRefused("work")

	out, err := m.run("sr", "claude", "move", "work", "home")
	if err != nil {
		t.Fatalf("the move run again: %v\n%s", err, out)
	}
	if n := m.boxes["home"].importsSeen(); n != 1 {
		t.Fatalf("the move run again uploaded %d times, want once\n%s", n, out)
	}
	m.requireNoLocalProfile("work")
	m.requireRefreshTokenHeldOnce("work")
}

// The record of a box can change while a login is on its way there, and between a move that was cut short and the next run. The machine
// under that name now does not hold the login, which says nothing about the one that got it: the mark stays.
func TestAMoveGoesByTheBoxThatGotTheLogin(t *testing.T) {
	m := newGrammarMachine(t, "home", "other")
	m.addOAuthProfile("work")
	home, other := m.boxes["home"], m.boxes["other"]
	known := []config.Box{{Name: "home", Address: home.URL, AdminToken: "t"}}
	boxesHere(t, known...)
	armBox(home, func(b *grammarBox) { b.onImport = func() { known[0].Address = other.URL } })
	marked := func(doing string, args ...string) {
		t.Helper()
		out, err := m.run("sr", append([]string{"claude", "move", "work"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "marked") {
			t.Errorf("%s: %v\n%s", doing, err, out)
		}
		m.requireLocalRefreshRefused("work")
		if asked := other.seen(); len(asked) > 0 {
			t.Errorf("%s: the other machine was asked %q", doing, asked)
		}
	}
	marked("the record changes after the upload", "home")
	marked("run again", "home")
	marked("cancelled", "--cancel")
	known[0].Address = home.URL
	if out, err := m.run("sr", "claude", "move", "work", "home"); err != nil {
		t.Fatalf("with the record put back: %v\n%s", err, out)
	}
	m.requireNoLocalProfile("work")
	m.requireRefreshTokenHeldOnce("work")
}

// A rerun while the server lists the account but cannot vouch for it sends
// nothing and keeps both copies; the one here stays marked.
func TestARerunWhileTheServerCannotVouchSendsNothing(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("work")
	box := m.boxes["home"]
	armBox(box, func(b *grammarBox) { b.unusable = true })
	if _, err := m.run("sr", "claude", "move", "work", "home"); err == nil {
		t.Fatal("fixture: the first move should fail its check")
	}
	armBox(box, func(b *grammarBox) { b.requests = nil })

	_, err := m.run("sr", "claude", "move", "work", "home")
	if err == nil || !strings.Contains(err.Error(), "cannot vouch") {
		t.Fatalf("a rerun while the server cannot use the account: %v", err)
	}
	if n := box.importsSeen(); n != 0 {
		t.Fatalf("the rerun uploaded %d times while the server held the account", n)
	}
	m.requireMarked("work", "home")
}

// A move whose upload the server refused, and whose registry then lists
// nothing of the name, failed whole: the mark comes off and the profile
// serves here again, as a failed move always left it.
func TestAMoveThatLeftNothingOnTheServerLeavesTheProfileServing(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("work")
	armBox(m.boxes["home"], func(b *grammarBox) { b.failImport = true })
	_, err := m.run("sr", "claude", "move", "work", "home")
	if err == nil || !strings.Contains(err.Error(), "home does not hold it, so it serves here again") {
		t.Fatalf("a move whose upload was refused: %v", err)
	}
	m.requireMarked("work", "")
	listed, err := agentclaude.DefaultStore().ListAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != "work" {
		t.Fatalf("after a failed move the profile is not listed to serve: %v", listed)
	}
}

// A marked profile moves only to the server it is marked for.
func TestAMarkedProfileIsNotSentElsewhere(t *testing.T) {
	m := noDefaultMachine(t, "home", "box2")
	m.addOAuthProfile("work")
	if err := agentclaude.DefaultStore().MarkProfileMoving("work", "home", ""); err != nil {
		t.Fatal(err)
	}
	_, err := m.run("sr", "claude", "move", "work", "box2")
	if err == nil || !strings.Contains(err.Error(), "already moving to home") || !strings.Contains(err.Error(), "sr claude move work home") {
		t.Fatalf("a move of a profile marked for another server: %v", err)
	}
	m.requireBoxUntouched("box2", "")
}

// --cancel takes the mark off only when the server does not hold this very
// login, and --force skips that comparison for a server that is gone. It never
// says to remove the server's copy, which may be the only live one.
func TestCancelAMove(t *testing.T) {
	for _, tc := range []struct {
		name    string
		there   func(*grammarBox)
		refused string // "" when the move is cancelled
	}{
		{name: "the server holds nothing", there: func(*grammarBox) {}},
		{name: "the server holds an older login", there: func(b *grammarBox) { b.plantLogin("work", "old", -time.Hour, true) }},
		{name: "the server holds this login, renewed", there: func(b *grammarBox) { b.plantLogin("work", "renewed", 0, true) },
			refused: "home holds this login of work and may have renewed it"},
		{name: "the server's login has no date", there: func(b *grammarBox) { b.plantLogin("work", "old", 0, false) },
			refused: "no end date to compare, so the move is not cancelled and nothing was removed"},
		{name: "the server's login is newer", there: func(b *grammarBox) { b.plantLogin("work", "newer", time.Hour, true) },
			refused: "may be a newer sign-in, so the move is not cancelled and nothing was removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrammarMachine(t, "home")
			m.addOAuthProfile("work")
			if err := agentclaude.DefaultStore().MarkProfileMoving("work", "home", ""); err != nil {
				t.Fatal(err)
			}
			tc.there(m.boxes["home"])
			before, _ := m.boxes["home"].holds("work")
			out, err := m.run("sr", "claude", "move", "work", "--cancel")
			after, _ := m.boxes["home"].holds("work")
			m.requireRefreshToken("work")
			if !after.Equal(before) {
				t.Fatalf("the cancel changed the server's copy: %+v, was %+v", after, before)
			}
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("cancel: %v\n%s", err, out)
				}
				m.requireMarked("work", "")
				return
			}
			m.requireMarked("work", "home")
			if err == nil || !strings.Contains(err.Error(), tc.refused) || strings.Contains(err.Error(), "claude remove") {
				t.Fatalf("cancel: %v\n%s", err, out)
			}
		})
	}
	t.Run("the server cannot be read", func(t *testing.T) {
		m := newGrammarMachine(t, "home")
		m.addOAuthProfile("work")
		if err := agentclaude.DefaultStore().MarkProfileMoving("work", "home", ""); err != nil {
			t.Fatal(err)
		}
		m.boxes["home"].Close()
		_, err := m.run("sr", "claude", "move", "work", "--cancel")
		if err == nil || !strings.Contains(err.Error(), "--cancel --force") {
			t.Fatalf("cancel with the server unreadable: %v", err)
		}
		m.requireMarked("work", "home")
		if out, err := m.run("sr", "claude", "move", "work", "--cancel", "--force"); err != nil {
			t.Fatalf("cancel --force: %v\n%s", err, out)
		}
		m.requireMarked("work", "")
	})
}

// A credential installed into a marked profile -- an import, as a new login
// lands -- supersedes the move and clears the mark.
func TestANewCredentialClearsTheMark(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("work")
	store := agentclaude.DefaultStore()
	if err := store.MarkProfileMoving("work", "home", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportProfileCredential("work", agentclaude.CredentialInfo{
		AccessToken: "sk-ant-oat01-new", RefreshToken: "sk-ant-ort01-new", ExpiresAt: 4102444800000,
	}); err != nil {
		t.Fatal(err)
	}
	m.requireMarked("work", "")
}

// The server may hold the login of a move that was cut short. Under a new name
// here, the next move or a --cancel would not find it there and would leave two
// copies that both renew (PATCHES §163).
func TestARenameInTheMiddleOfAMoveIsRefused(t *testing.T) {
	m := newGrammarMachine(t, "home")
	m.addOAuthProfile("work")
	if err := agentclaude.DefaultStore().MarkProfileMoving("work", "home", ""); err != nil {
		t.Fatal(err)
	}
	out, err := m.run("sr", "claude", "rename", "work", "lantern")
	if err == nil {
		t.Fatalf("renamed in the middle of a move:\n%s", out)
	}
	for _, way := range []string{"sr claude move work home", "sr claude move work --cancel"} {
		if !strings.Contains(err.Error(), way) {
			t.Errorf("the refusal does not name %q: %v", way, err)
		}
	}
	m.requireLocalProfile("work")
	m.requireNoLocalProfile("lantern")

	// The move may begin between the command's look and its write.
	if err := agentclaude.DefaultStore().RenameProfile("work", "lantern"); !errors.Is(err, agentclaude.ErrProfileMoving) {
		t.Fatalf("the store renamed a moving profile: %v", err)
	}

	if err := agentclaude.DefaultStore().ClearProfileMoving("work"); err != nil {
		t.Fatal(err)
	}
	if out, err := m.run("sr", "claude", "rename", "work", "lantern"); err != nil {
		t.Fatalf("rename once the move is over: %v\n%s", err, out)
	}
	m.requireRefreshToken("lantern")
}

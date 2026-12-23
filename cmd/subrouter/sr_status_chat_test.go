package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/session"
)

const (
	oneChat     = "5f3c1a20-0000-4000-8000-000000000001"
	anotherChat = "5f3c1a20-0000-4000-8000-000000000002"
)

// askChat is `sr status` with args under a daemon that knows these chats.
func askChat(t *testing.T, views proxy.ChatViews, args ...string) (out, errOut string, exit int, asked string) {
	t.Helper()
	wasChat, wasBudget := fetchChat, fetchBudget
	t.Cleanup(func() { fetchChat, fetchBudget = wasChat, wasBudget })
	fetchChat = func(_ srRunner, _ context.Context, id string) (proxy.ChatViews, bool, error) {
		asked = id
		return views, true, nil
	}
	fetchBudget = func(srRunner, context.Context) (proxy.BudgetReport, bool, error) {
		return proxy.BudgetReport{Judged: true, Accounts: []proxy.BudgetedEntry{{Provider: accounts.ProviderCodex, ID: "codex-owner-1", Label: "code-3 [plus]"}}}, true, nil
	}
	var stdout, stderr bytes.Buffer
	runner := srRunner{program: "sr", in: strings.NewReader(""), out: &stdout, errOut: &stderr}
	opts, err := runner.parseStatusArgs(args)
	if err == nil {
		err = runner.status(context.Background(), opts)
	}
	if err != nil {
		exit = commandExit(&stderr, "sr", err)
	}
	return stdout.String(), stderr.String(), exit, asked
}

// The page says where the chat is, since when, why, and where it was before, in
// three lines, and what is not recorded.
func TestStatusOfAChat(t *testing.T) {
	at := time.Now().Add(-26 * time.Hour)
	since := clockWords(at, time.Now())
	moved := session.Chosen{Place: session.Place{Account: "chip-9", On: "box2"}, At: at, Why: "loses 35% of a week in 36h, when its saved reset expires",
		From: session.Place{Account: "codex-owner-1"}, Left: "it was at its limit"}
	for want, view := range map[string]proxy.ChatView{
		"chat 5f3c1a20, claude-opus, on chip-9 on box2 since " + since + ". 159 of its 167 subagents are there too.\n" +
			"  why      loses 35% of a week in 36h, when its saved reset expires\n" +
			"  before   code-3 on this machine, left because it was at its limit\n": {Chat: oneChat, Model: "claude-opus", Chosen: moved, Subagents: 167, SubagentsThere: 159},
		"chat 5f3c1a20, on chip-1 on this machine since " + since + ".\n  why      not recorded\n  before   not recorded\n": {Chat: oneChat,
			Chosen: session.Chosen{Place: session.Place{Account: "chip-1"}, At: at}},
		"chat 5f3c1a20, on chip-9 on box2.\n  why      not recorded here\n  before   not recorded\n": {Chat: oneChat,
			Chosen: session.Chosen{Place: session.Place{Account: "chip-9", On: "box2"}, At: at, Told: true}},
	} {
		chat := view
		if out, errOut, exit, asked := askChat(t, proxy.ChatViews{Chats: []*proxy.ChatView{&chat}}, oneChat); out != want || errOut != "" || exit != 0 || asked != oneChat {
			t.Errorf("exit %d, asked %q, stderr %q\n%s\nwant\n%s", exit, asked, errOut, out, want)
		}
	}
	out, _, exit, _ := askChat(t, proxy.ChatViews{Chats: []*proxy.ChatView{{Chat: oneChat, Chosen: moved}}}, oneChat, "--json")
	var got struct {
		Chat, Account, On, Why, Left string
		Since                        time.Time
		Before                       session.Place
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || exit != 0 || got.Account != "chip-9" || got.On != "box2" || !got.Since.Equal(at) ||
		got.Before != (session.Place{Account: "code-3", On: "this machine"}) || got.Left == "" {
		t.Errorf("exit %d, %v: %s", exit, err, out)
	}
}

// Every way that ends without an answer has a number of its own. --chat is the chat
// of the shell that asks, and a Codex agent that Claude Code started asks for its
// own.
func TestStatusOfAChatThatHasNoAnswer(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	one, two := &proxy.ChatView{Chat: oneChat}, &proxy.ChatView{Chat: anotherChat}
	for _, c := range []struct {
		name  string
		views proxy.ChatViews
		args  []string
		exit  int
		says  string
	}{
		{"nobody knows it", proxy.ChatViews{}, []string{oneChat}, 3, "No daemon of this pool knows the chat"},
		{"a box did not say", proxy.ChatViews{Unread: map[string]string{"box2": "timeout"}}, []string{oneChat}, 1, "box2:timeout"},
		{"two begin so", proxy.ChatViews{Chats: []*proxy.ChatView{one, two}}, []string{oneChat[:8]}, 2, "2 chats begin with"},
		{"a shell of no chat", proxy.ChatViews{}, []string{"--chat"}, 2, "this shell belongs to none"},
		{"two questions", proxy.ChatViews{}, []string{"--why", oneChat}, 2, "usage:"},
	} {
		if out, errOut, exit, _ := askChat(t, c.views, c.args...); out != "" || exit != c.exit || !strings.Contains(errOut, c.says) {
			t.Errorf("%s: exit %d, want %d\n%s%s", c.name, exit, c.exit, out, errOut)
		}
	}
	known := proxy.ChatViews{Chats: []*proxy.ChatView{one}}
	t.Setenv("CLAUDE_CODE_SESSION_ID", oneChat)
	if _, _, exit, asked := askChat(t, known, "--chat"); exit != 0 || asked != oneChat {
		t.Errorf("Claude Code: exit %d, asked %q", exit, asked)
	}
	t.Setenv("CODEX_THREAD_ID", anotherChat)
	if _, _, exit, asked := askChat(t, known, "--chat", "--json"); exit != 0 || asked != anotherChat {
		t.Errorf("Codex: exit %d, asked %q", exit, asked)
	}
}

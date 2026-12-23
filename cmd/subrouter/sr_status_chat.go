package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// `sr status <chat>` and `sr status --chat`: which account a chat is on, since
// when, why, and where it was before. This machine's daemon asks the boxes.

// fetchChat is a variable so that no test reaches the machine's real daemon.
var fetchChat = func(r srRunner, ctx context.Context, id string) (views proxy.ChatViews, available bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, boxesPageBudget)
	defer cancel()
	available, err = r.daemonPage(ctx, proxy.ChatPath+"?id="+url.QueryEscape(id), &views)
	return views, available, err
}

// chatIDPattern is a chat's id, or the start of one as the page prints it.
var chatIDPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f-]{0,27})?$`)

// errChatUnknown is the answer that nobody has the chat.
var errChatUnknown = quietFailure{what: "sr status: no daemon knows the chat", code: 3}

// ownChat is the chat that runs this command. A Codex agent that Claude Code
// started has both names, and is the one that asks.
func ownChat() (string, error) {
	if id := cmp.Or(os.Getenv("CODEX_THREAD_ID"), os.Getenv("CLAUDE_CODE_SESSION_ID")); id != "" {
		return id, nil
	}
	return "", askedWrongly(fmt.Errorf("--chat asks for the chat that runs it, and this shell belongs to none"))
}

func (r srRunner) statusChat(ctx context.Context, id string, asJSON bool) error {
	views, available, err := fetchChat(r, ctx, id)
	switch {
	case err != nil || !available:
		return r.noDaemonPage(err)
	case len(views.Chats) > 1:
		return askedWrongly(fmt.Errorf("%d chats begin with %s: give more of the id", len(views.Chats), id))
	case len(views.Chats) == 0 && len(views.Unread) > 0:
		return fmt.Errorf("no daemon that answered knows the chat %s, but not every box could be asked: %v", id, views.Unread)
	case len(views.Chats) == 0:
		fmt.Fprintf(r.errOut, "No daemon of this pool knows the chat %s.\n", id)
		return errChatUnknown
	}
	chat := views.Chats[0]
	report, _, _ := fetchBudget(r, ctx)
	for _, entry := range report.Accounts { // an ID can say nothing to a person
		for _, place := range []*string{&chat.Account, &chat.From.Account} {
			if *place == entry.ID {
				*place = bareName(cmp.Or(entry.Label, entry.ID))
			}
		}
	}
	chat.On = cmp.Or(chat.On, "this machine")
	if chat.From.Account != "" {
		chat.From.On = cmp.Or(chat.From.On, "this machine")
	}
	if asJSON {
		return json.NewEncoder(r.out).Encode(chat)
	}
	line := "chat " + chat.Chat[:min(len(chat.Chat), proxy.ChatIDMin)]
	if chat.Model != "" {
		line += ", " + chat.Model
	}
	line += ", on " + chat.Account + " on " + chat.On
	if !chat.Told {
		line += " since " + clockWords(chat.At, time.Now())
	}
	if line += "."; chat.Subagents > 0 {
		line += fmt.Sprintf(" %d of its %d subagents are there too.", chat.SubagentsThere, chat.Subagents)
	}
	why, before := cmp.Or(chat.Why, "not recorded"), "not recorded"
	if chat.Told {
		why += " here"
	}
	if chat.From.Account != "" {
		before = chat.From.Account + " on " + chat.From.On + ", left because " + cmp.Or(chat.Left, "(not recorded)")
	}
	fmt.Fprintf(r.out, "%s\n  why      %s\n  before   %s\n", line, why, before)
	for box, reason := range views.Unread {
		fmt.Fprintf(r.out, "  %s was not asked: %s\n", box, strings.TrimSpace(reason))
	}
	return nil
}

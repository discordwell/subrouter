package proxy

import (
	"net/http"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

const subagentFableTurn = `{"model":"claude-fable-5","messages":[{"role":"user","content":"hi"}]}`

// subagentUsage is a box account's usage body: weeklyUsed percent of its week
// and fableUsed percent of its Fable meter spent, both rolling in 100 hours.
func subagentUsage(now time.Time, weeklyUsed, fableUsed float64) string {
	return claudeUsageJSON(now, 5, 3*time.Hour, weeklyUsed, 100*time.Hour, claudeFableBucket(now, fableUsed, 100*time.Hour))
}

// subagentE2ETurn posts one turn of sessionID to url; a non-empty agentID
// makes it a subagent's.
func subagentE2ETurn(t *testing.T, url, sessionID, body, agentID string, extra http.Header) e2eResult {
	t.Helper()
	headers := http.Header{}
	for name, values := range extra {
		headers[name] = values
	}
	if agentID != "" {
		headers.Set("X-Claude-Code-Agent-Id", agentID)
		headers.Set("X-Claude-Code-Agent-Type", "workflow-subagent")
	}
	got, err := e2eDoBody(t.Context(), url, sessionID, body, headers)
	if err != nil || got.Status != http.StatusOK {
		t.Fatalf("turn of %s (agent %q): %+v %v", sessionID, agentID, got, err)
	}
	return got
}

func liveOn(server Server, account string) int {
	return server.selectionScheduler("", "").NewSessionVerdict(accounts.ProviderClaude, account, time.Now()).LiveSessions
}

func lastBoxTurn(t *testing.T, box *e2eBox) e2eBoxTurn {
	t.Helper()
	turns := box.seen()
	if len(turns) == 0 {
		t.Fatal("the box saw no turn")
	}
	return turns[len(turns)-1]
}

// A Fable chat lives on a box, and starts a subagent on Opus. That goes where Opus is lost first, on the same box or on another
// one, under a name of its own: it runs and is listed there, and the chat stays where it was.
func TestASubagentOfAChatOnABoxHasAPlaceOfItsOwn(t *testing.T) {
	now := time.Now()
	const spent = "a-spent" // it has no Fable left, and most of its week
	for _, apart := range []bool{false, true} {
		first := map[string]string{"a-fable": subagentUsage(now, 50, 10)}
		second := map[string]string{spent: subagentUsage(now, 10, 100)}
		if !apart {
			first[spent] = second[spent]
			second = map[string]string{"another": subagentUsage(now, 95, 100)}
		}
		boxA, boxB := newE2EBox(t, first), newE2EBox(t, second)
		laptop := newE2ELaptop(t, map[string]string{}, nil)
		(&frontWait{}).on(&laptop.server)
		e2eTwoPeers(t, laptop, boxA, boxB, true)
		front := newProxyTestServer(t, laptop.server.Handler())
		its, at := boxA, "box-a"
		if apart {
			its, at = boxB, "box-b"
		}
		derived := subagentSessionID(subagentParent, subagentAgentA)
		runs := map[string]int{}
		var active []bool
		its.upstream.setAnswer(func(account string, _ http.ResponseWriter) bool {
			if account == spent {
				runs = map[string]int{spent: liveOn(its.server, spent), "a-fable": liveOn(boxA.server, "a-fable")}
				active = []bool{its.server.activeSession("claude", derived), its.server.activeSession("claude", subagentParent)}
			}
			return false
		})
		for _, turn := range []struct{ body, agent, by, at string }{
			{subagentFableTurn, "", "a-fable", "box-a"}, {e2eModelTurn, subagentAgentA, spent, at}, {subagentFableTurn, "", "a-fable", "box-a"}, {e2eModelTurn, subagentAgentA, spent, at},
		} {
			if got := subagentE2ETurn(t, front.URL, subagentParent, turn.body, turn.agent, nil); got.ServedBy != turn.by || got.Peer != turn.at {
				t.Fatalf("a turn of %q is served by %s on %s, want %s on %s", turn.agent, got.ServedBy, got.Peer, turn.by, turn.at)
			}
		}
		if runs[spent] != 1 || runs["a-fable"] != 0 || !active[0] || active[1] {
			t.Errorf("subagent on %s: while it runs %v turns run on the accounts, its own %v and its chat's %v", at, runs, active[0], active[1])
		}
		if chat, subagent := pinOf(boxA.store, subagentParent), pinOf(its.store, derived); chat != "a-fable" || subagent != spent || pinOf(boxB.store, subagentParent) != "" {
			t.Errorf("subagent on %s: the boxes have the chat on %q and its subagent on %q", at, chat, subagent)
		}
		sub := e2eSessionRowsFor(e2eSessionRows(t, laptop.server), "claude", derived)
		if len(sub) != 1 || sub[0]["served_peer"] != at || sub[0]["served_account"] != spent || sub[0]["parent_session_id"] != subagentParent || sub[0]["agent_id"] != subagentAgentA {
			t.Errorf("subagent on %s: the list has it as %v", at, sub)
		}
		if chat := subagentSessionRows(t, laptop.server, subagentParent); len(chat) != 1 || chat[0]["served_account"] != "a-fable" {
			t.Errorf("subagent on %s: asked for the chat alone, the list has %v", at, chat)
		}
	}
}

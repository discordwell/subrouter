//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Judges of where chats go. They know no rule of the choice, only its purpose: a week that nobody uses is lost, and nobody
// sees it. So they speak only where every sensible rule says the same.

// lately is what the daemon can know of an account at a moment: what its provider said last, and all that it said shortly before.
func (a *Account) lately(now time.Time) []Told {
	heard := a.heard
	for len(heard) > 1 && now.Sub(heard[1].at) > 2*time.Minute {
		heard = heard[1:]
	}
	return heard
}

// passedOver is an account that a chat should have gone to instead of the one that it was given: nobody has used it for an
// hour, its week is lost hours sooner, and there is more left of all its limits. The daemon was told all that lately. w.mu is
// held.
func (w *World) passedOver(c *Chat, got *Account, able []string, at time.Time) string {
	if strings.Contains(c.model, "haiku") || c.model == spark || len(got.held(at)) > 0 || got.waiting || len(got.claims) > 0 {
		return "" // Haiku has a limit of its own, and a saved reset or a week that has not begun may come first
	}
	if slices.Contains(c.headers, got.Name) {
		return "" // its launch names it
	}
	for _, name := range able {
		a := w.account(name)
		if got.Last && !a.Last && a.Codex == got.Codex {
			if room := w.hasRoom(a, c.model, at, c.name); room != "" {
				return "though its owner has it go last. " + room
			}
		}
		if a == got || a.Last && !got.Last || w.leftToFable(c, a, at) || a.Codex != got.Codex || a.Plan != got.Plan || a.Meters != got.Meters || a.waiting || a.Keeps > 0 || got.Keeps > 0 || a.machine != got.machine && (c.from == nil || a.machine != c.from.id) {
			continue // another machine may not have said in time what it has
		}
		if slices.ContainsFunc(w.calls, func(s Call) bool { return s.Account == name && at.Sub(s.At) < time.Hour }) {
			continue
		}
		its, others := a.lately(at), got.lately(at)
		if len(its) == 0 || len(others) == 0 || at.Sub(its[0].at) > 10*time.Minute {
			continue
		}
		better := true
		for _, y := range its {
			for _, x := range others {
				better = better && y.weekRolls.After(at) && x.weekRolls.Sub(y.weekRolls) > 3*time.Hour && y.week <= x.week && y.week < 95 && y.five <= min(20, x.five) &&
					(!strings.Contains(c.model, "fable") || y.fable <= min(80, x.fable) || !at.Before(y.fableRolls))
			}
		}
		if y, x := its[len(its)-1], others[len(others)-1]; better {
			return fmt.Sprintf("though nobody has used %s for an hour, %d%% of its week are left, and they are lost in %v. %s has %d%% left for %v", name, 100-y.week, y.weekRolls.Sub(at).Round(time.Hour), got.Name, 100-x.week, x.weekRolls.Sub(at).Round(time.Hour))
		}
	}
	return ""
}

// begunElsewhere speaks of a chat that began on another account than its launch names, though that one could answer it, nobody else
// worked there, and it had plenty left. w.mu is held.
func (w *World) begunElsewhere(c *Chat, got *Account, able []string) string {
	i := slices.Index(c.headers, "X-Subrouter-Preferred-Account-ID")
	if i < 0 || c.was != "" || c.headers[i+1] == got.Name || !slices.Contains(able, c.headers[i+1]) {
		return ""
	}
	if named := w.account(c.headers[i+1]); !named.PinnedOnly && named.Keeps == 0 && named.running == 0 && named.Week <= 80 && named.Five <= 50 {
		return fmt.Sprintf("though its launch names %s, which has %.0f%% of its week left and no other chat", named.Name, 100-named.Week)
	}
	return ""
}

// lives is what the daemon says of where a chat lives.
type lives struct {
	Agent   string `json:"agent_type"`
	Session string `json:"session_id"`
	Account string `json:"account_id"`
	By      string `json:"served_by"`
	Peer    string `json:"served_peer"`
	Remote  string `json:"served_account"`
}

// knowsItsChats holds the daemon's list of chats, which a status line reads, against who answered them.
func (m *Machine) knowsItsChats(rows []Row, now time.Time) {
	var list []lives
	_, body := m.call("GET", "/_subrouter/sessions", nil)
	if json.Unmarshal(body, &list) != nil {
		return
	}
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	for _, c := range m.lab.chats {
		home := m.lab.World.account(c.was)
		if slices.ContainsFunc(m.lab.chats, func(d *Chat) bool { return d.name == c.name && (d.busy > 0 || d.last.After(c.last)) }) {
			continue // somebody goes on with it in another window
		}
		if home == nil || c.name == "" || c.turnedAway || len(c.headers) > 0 && c.headers[0] == "X-Claude-Code-Agent-Id" || now.Sub(c.last) > 50*time.Minute || now.Sub(c.last) < 5*time.Second || c.from != m && home.machine != m.id {
			continue
		}
		says := "nothing"
		for _, l := range list {
			if l.Session != c.name {
				continue
			}
			if says = l.Account; l.By == "remote" {
				says = l.Remote
			}
			break
		}
		for _, r := range rows {
			if name, _, is := strings.Cut(r.Label, "@"); is && r.ID == says {
				says = name // Codex's accounts have another name inside
			}
		}
		if says == c.was || says == c.lent || strings.HasPrefix(says, "codex-owner") {
			c.wrong = time.Time{}
			continue
		}
		if now.Sub(c.wrong) < 90*time.Second {
			m.lab.judge.broke(shownAsTold, "%s, %s at %s: %s says that the chat lives on %s, and %s answered it last, %v before", c.name, c.model, now.UTC().Format("Mon 15:04:05"), m.name, says, c.was, now.Sub(c.last).Round(time.Second))
		}
		c.wrong = now
	}
}

// takesChats holds what the page says of whether an account takes a new chat, which a pinned start and a status line go by,
// against its provider's books.
func (m *Machine) takesChats(a *Account, row *Row, heard []Told, now time.Time) {
	if row.Normalized == nil || a.Own || a.PinnedOnly || row.Normalized.NewSession.Reason == "pin_only" || a.Keeps > 0 || a.OnHold || a.Meters == byUse || now.Before(a.catchesUp) || now.Sub(m.since) < shownWithin || heard[len(heard)-1].at.Before(m.forgot) {
		return
	}
	says, last := row.Normalized.NewSession, heard[len(heard)-1]
	since := func(when time.Time) bool { return now.Sub(when) < shownWithin+time.Minute }
	full := func(t Told) bool {
		return t.week >= 100 && now.Before(t.weekRolls) || t.five >= 100 && now.Before(t.fiveRolls)
	}
	switch {
	case says.Eligible && len(row.Windows) > 0 && !since(a.rolled) && !since(a.lastClaim()) && !slices.ContainsFunc(heard, func(t Told) bool { return !full(t) }) && a.full(opus, now):
		a.wrongly(m.lab.judge, 5, now, "%s at %s: the page says that it takes new chats, and it is used up: %d%% of its week, %d%% of its five hours", a.Name, now.UTC().Format("Mon 15:04:05"), last.week, last.five)
	case !says.Eligible && a.can(opus, now) && now.Sub(last.at) < 10*time.Minute && !slices.ContainsFunc(heard, func(t Told) bool { return t.week > 80 || t.five > 20 }) &&
		!slices.ContainsFunc(m.lab.calls, func(s Call) bool { return s.Account == a.Name && now.Sub(s.At) < time.Hour }):
		a.wrongly(m.lab.judge, 5, now, "%s at %s: the page says that it takes no new chat (%s). Nobody has used it for an hour, and %d%% of its week and %d%% of its five hours are used", a.Name, now.UTC().Format("Mon 15:04:05"), says.Reason, last.week, last.five)
	}
}

// lastClaim is when a reset of it was used last.
func (a *Account) lastClaim() (last time.Time) {
	for _, r := range a.Resets {
		if n := len(r.Claimed); n > 0 {
			last = later(last, r.Claimed[n-1])
		}
	}
	return last
}

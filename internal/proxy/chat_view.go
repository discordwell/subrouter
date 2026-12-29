package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

// ChatPath is `sr status <chat>`: the chats of this pool whose id begins with
// ?id=, ChatIDMin characters at least.
const (
	ChatPath  = "/_subrouter/chat"
	ChatIDMin = 8
)

// ChatLinePath is what one chat shows its person: ?agent= and ?id=, the whole id. Each open chat asks it again and again, so
// it goes by what this daemon knows already and asks no box and no provider.
const ChatLinePath = "/_subrouter/chat/line"

// ChatLine is its answer: where the chat is, "" until its first turn, how that account stands, and which one it was on before.
type ChatLine struct {
	session.Chosen
	Row    *AccountUsageStatus `json:"row,omitempty"`
	Before *AccountUsageStatus `json:"row_before,omitempty"`
	// Needs is as in PeersUsageStatus.
	Needs []Need `json:"needs,omitzero"`
}

// ChatView is one chat, for a person: where it was sent last, and how many of its
// subagents, which have places of their own, are on the same account.
type ChatView struct {
	Chat  string `json:"chat"`
	Model string `json:"model,omitempty"`
	session.Chosen
	Subagents      int `json:"subagents"`
	SubagentsThere int `json:"subagents_there"`
}

// ChatViews is the answer of ChatPath. Unread says which peer did not answer.
type ChatViews struct {
	Chats  []*ChatView       `json:"chats"`
	Unread map[string]string `json:"unread,omitempty"`
}

// chatPlace is where one daemon has a chat, or a subagent of it.
type chatPlace struct {
	Session string         `json:"session"`
	Model   string         `json:"model,omitempty"`
	Chosen  session.Chosen `json:"chosen"`
}

// chatPlaces is this daemon's record of each. A pin that no record explains, by
// hand or from before the records, is told of with the time of its last answer.
func (s Server) chatPlaces(id string, pinAge time.Duration) (out []chatPlace) {
	for _, known := range s.Sessions.All() {
		if !strings.HasPrefix(known.SessionID, id) {
			continue
		}
		if at := (chatPlace{known.SessionID, known.MainModel, s.chosenFor(known, pinAge)}); at.Chosen.Account != "" {
			out = append(out, at)
		}
	}
	return out
}

func (s Server) chosenFor(known session.Assignment, pinAge time.Duration) session.Chosen {
	if known.Chosen.On != "" || known.Chosen.Account == known.AccountID {
		return known.Chosen
	}
	told := session.Chosen{Place: session.Place{Account: known.AccountID}, At: known.AnsweredAt.Add(-pinAge), Told: true}
	if place, elsewhere := s.livesOn(known.AgentType, known.SessionID); elsewhere {
		told.Place = place
	}
	return told
}

func (s Server) handleChatLine(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || s.Sessions == nil || s.AccountRef == nil {
		http.Error(w, "GET with an agent and the id of a chat", http.StatusBadRequest)
		return
	}
	agent := session.NormalizeAgentType(r.URL.Query().Get("agent"))
	id := session.StickySessionID(agent, strings.TrimSpace(r.URL.Query().Get("id")))
	var line ChatLine
	for _, known := range s.Sessions.All() {
		if known.SessionID == id && session.NormalizeAgentType(known.AgentType) == agent {
			line.Chosen = s.chosenFor(known, 0)
		}
	}
	boxes := s.knownBoxes()
	provider := accounts.ProviderClaude
	if agent == "codex" {
		provider = accounts.ProviderCodex
	}
	row := func(place session.Place) *AccountUsageStatus {
		var rows []AccountUsageStatus
		if place.On == "" {
			own, _ := s.AccountRef.UsageStatusSnapshot()
			rows = s.usageRows(own)
		}
		for _, box := range boxes {
			if box.Name == place.On {
				_ = json.Unmarshal(box.Accounts, &rows)
			}
		}
		i := slices.IndexFunc(rows, func(row AccountUsageStatus) bool {
			return row.ID == place.Account && accountProviderFor(row.Provider) == provider
		})
		if i < 0 {
			return nil
		}
		return &rows[i]
	}
	if line.Account != "" {
		line.Row = row(line.Place)
	}
	if line.From.Account != "" {
		line.Before = row(line.From)
	}
	line.Needs = s.needsHere(r, boxes)
	writeJSON(w, line)
}

func (s Server) handleChat(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if r.Method != http.MethodGet || len(id) < ChatIDMin || s.Sessions == nil {
		http.Error(w, "GET with an id of 8 characters or more", http.StatusBadRequest)
		return
	}
	// This daemon notes the answers of a peer on its own pin too, so of two pins
	// that no record explains the peer's goes first.
	places := s.chatPlaces(id, time.Minute)
	out := ChatViews{Chats: []*ChatView{}, Unread: map[string]string{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range s.peers() {
		wg.Go(func() {
			theirs, err := s.chatPlacesOf(p, r, id)
			mu.Lock()
			defer mu.Unlock()
			if places = append(places, theirs...); err != "" {
				out.Unread[p.name()] = err
			}
		})
	}
	wg.Wait()
	newest := map[string]chatPlace{}
	for _, at := range places {
		if known, ok := newest[at.Session]; !ok || at.Chosen.At.After(known.Chosen.At) {
			newest[at.Session] = at
		}
	}
	for _, at := range places {
		// Of one choice, the daemon that made it knows more than the one it told.
		if known := newest[at.Session].Chosen; known.Told && !at.Chosen.Told && at.Chosen.Account == known.Account &&
			known.At.Sub(at.Chosen.At) < time.Minute {
			newest[at.Session] = at
		}
	}
	for id, at := range newest {
		if _, _, sub := subagentOfSession(id); sub {
			continue
		}
		view := &ChatView{Chat: id, Model: at.Model, Chosen: at.Chosen}
		for other, place := range newest {
			if chat, _, sub := subagentOfSession(other); sub && chat == id {
				if view.Subagents++; place.Chosen.Account == at.Chosen.Account {
					view.SubagentsThere++
				}
			}
		}
		out.Chats = append(out.Chats, view)
	}
	writeJSON(w, out)
}

// chatPlacesOf asks the peer, whose own accounts are on it.
func (s Server) chatPlacesOf(p *RemotePool, r *http.Request, id string) (places []chatPlace, unread string) {
	ctx, cancel := context.WithTimeout(r.Context(), remotePoolAdminTimeout)
	defer cancel()
	said, err := s.askPeer(ctx, p, whosePath, whoseQuestion{Sessions: []string{id}, Person: true})
	if err != nil {
		return nil, peerViewError(err.Error())
	}
	var answer whoseAnswer
	if said.Status != http.StatusOK || json.Unmarshal(said.Body, &answer) != nil {
		return nil, "it does not say where its chats are"
	}
	for i := range answer.Chats {
		chosen := &answer.Chats[i].Chosen
		if chosen.On = cmp.Or(chosen.On, p.name()); chosen.From.Account != "" {
			chosen.From.On = cmp.Or(chosen.From.On, p.name())
		}
	}
	return answer.Chats, ""
}

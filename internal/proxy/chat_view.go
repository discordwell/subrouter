package proxy

import (
	"cmp"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/session"
)

// ChatPath is `sr status <chat>`: the chats of this pool whose id begins with
// ?id=, ChatIDMin characters at least.
const (
	ChatPath  = "/_subrouter/chat"
	ChatIDMin = 8
)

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
		at := chatPlace{known.SessionID, known.MainModel, known.Chosen}
		if at.Chosen.On == "" && at.Chosen.Account != known.AccountID {
			at.Chosen = session.Chosen{Place: session.Place{Account: known.AccountID}, At: known.AnsweredAt.Add(-pinAge), Told: true}
			if _, hold, held := s.peerHold(session.ScopedSessionKey(known.AgentType, known.SessionID)); held {
				at.Chosen.Place = session.Place{Account: hold.Account, On: hold.Peer}
			}
		}
		if strings.HasPrefix(known.SessionID, id) && at.Chosen.Account != "" {
			out = append(out, at)
		}
	}
	return out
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
			theirs, err := p.chatPlaces(r, id, s.peers())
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

// chatPlaces asks the peer, whose own accounts are on it.
func (p *RemotePool) chatPlaces(r *http.Request, id string, peers []*RemotePool) (places []chatPlace, unread string) {
	response, err := p.ask(r.Context(), whosePath, whoseQuestion{Sessions: []string{id}, Person: true}, peers)
	if err != nil {
		return nil, peerViewError(err.Error())
	}
	var answer whoseAnswer
	if response == nil || response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&answer) != nil {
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

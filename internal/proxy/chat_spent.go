package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/tokencount"
	"github.com/discordwell/subrouter/session"
)

// noteSpent adds an answer's tokens to the record of its chat, a subagent's too. Where this daemon has none of the chat, as on a box
// that serves only the subagent, they go to the subagent's own.
func (s Server) noteSpent(agent, sessionID, accountID, model string, usage tokencount.Usage, at time.Time) {
	if s.Sessions == nil || sessionID == "" || usage.InputTokens+usage.OutputTokens == 0 {
		return
	}
	sessions := []string{sessionID}
	if chat, _, ok := subagentOfSession(sessionID); ok {
		sessions = []string{chat, sessionID}
	}
	if usage.Fast {
		model += models.FastSuffix
	}
	turn := session.Spent{Place: session.Place{Account: accountID}, From: at.UTC(), To: at.UTC(), InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens}
	if price, _, priced := models.PriceOn(model, at.UTC().Format(time.DateOnly)); priced {
		turn.CostUSD = tokenomicsTokensOf(usage).ledger().Cost(price).Total
	} else {
		turn.Unpriced = usage.InputTokens + usage.OutputTokens
	}
	s.Sessions.Spend(agent, sessions, turn)
}

// spentHere is what each of these chats, by scoped key, took of this daemon's accounts, with its subagents, and since when that is
// counted where one of them is older than the counting.
func (s Server) spentHere(chats []string) map[string][]session.Spent {
	spent, asked := map[string][]session.Spent{}, map[string]bool{}
	for _, chat := range chats {
		asked[chat] = true
	}
	for _, known := range s.Sessions.All() {
		chat := known.SessionID
		if parent, _, ok := subagentOfSession(chat); ok {
			chat = parent
		}
		took := slices.Clone(known.Spent)
		if since := known.UncountedBefore(); !since.IsZero() {
			if len(took) == 0 { // nothing since then, and what there was before is missing in the sum of another daemon
				took = []session.Spent{{Place: session.Place{Account: known.AccountID}, From: since, To: since}}
			}
			for i := range took {
				took[i].Since = since
			}
		}
		if key := session.ScopedSessionKey(known.AgentType, chat); len(took) > 0 && asked[key] {
			spent[key] = session.AddSpent(spent[key], took...)
		}
	}
	return spent
}

// spentAsked is how many chats a box is asked about at once. A front takes no answer of more than 256 kB, and a chat that five accounts
// served is one of it.
const spentAsked = 200

// withAllSpent puts into each chat what it took on every box, its subagents with it. A subagent's own row has none then.
func (s Server) withAllSpent(ctx context.Context, views []SessionView) {
	var chats []string
	for i := range views {
		views[i].Spent = nil
		if views[i].ParentSessionID == "" {
			chats = append(chats, session.ScopedSessionKey(views[i].AgentType, views[i].SessionID))
		}
	}
	spent := s.spentHere(chats)
	var unread []string // of any chat: one that has moved may have been there without this daemon having heard of it
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range s.peers() {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, remotePoolAdminTimeout) // for all of it, or a box that hangs holds the page for each part
			defer cancel()
			for some := range slices.Chunk(chats, spentAsked) {
				theirs, known := s.spentAt(ctx, p, some)
				mu.Lock()
				if !known {
					unread = append(unread, p.name())
				}
				for key, rows := range theirs {
					for i := range rows {
						rows[i].On = cmp.Or(rows[i].On, p.name())
					}
					spent[key] = session.AddSpent(spent[key], rows...)
				}
				mu.Unlock()
				if !known {
					return
				}
			}
		})
	}
	wg.Wait()
	slices.Sort(unread)
	for i := range views {
		if views[i].ParentSessionID == "" {
			views[i].Spent, views[i].SpentUnread = spent[session.ScopedSessionKey(views[i].AgentType, views[i].SessionID)], unread
		}
	}
}

func (s Server) spentAt(ctx context.Context, p *RemotePool, chats []string) (spent map[string][]session.Spent, known bool) {
	said, err := s.askPeer(ctx, p, whosePath, whoseQuestion{Sessions: chats, Spent: true})
	var answer whoseAnswer
	if err != nil || said.Status != http.StatusOK || json.Unmarshal(said.Body, &answer) != nil {
		return nil, false
	}
	return answer.Spent, answer.Spent != nil
}

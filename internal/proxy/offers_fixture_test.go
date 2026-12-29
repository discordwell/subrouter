package proxy

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// publishedRow is what a page says of an account, for one quota pool and for the others.
type publishedRow struct {
	AccountUsageStatus
	Normalized publishedNumbers `json:"normalized"`
}

type publishedNumbers struct {
	SecondsToWeeklyRoll *float64                      `json:"seconds_to_weekly_reset"`
	NewSession          *selectacct.NewSessionVerdict `json:"new_session"`
	Pools               map[string]publishedNumbers   `json:"pools"`
}

// answeredOffers has a made-up box answer the question of another one for its offers, by what
// its usage page says of its accounts, and reports whether r was that question.
func answeredOffers(w http.ResponseWriter, r *http.Request, page func() []byte) bool {
	if r.URL.Path != offerPath {
		return false
	}
	var question offerQuestion
	var rows []publishedRow
	_ = json.NewDecoder(r.Body).Decode(&question)
	_ = json.Unmarshal(page(), &rows)
	turn, err := question.request(r.Context(), r.RemoteAddr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return true
	}
	provider, model := providerForRequest(agentOfTurn(turn), turn.URL.Path), session.ExtractModel(turn, 1<<20)
	if provider == accounts.ProviderClaude {
		model = models.Pool(model)
	}
	key, now := selectacct.ModelKey(model), time.Now()
	answer := offerAnswer{Offers: []accountOffer{}}
	for _, row := range rows {
		normalized := row.Normalized
		if pool, ok := normalized.Pools[key]; ok && key != "" {
			if pool.NewSession == nil {
				pool.NewSession = normalized.NewSession
			}
			normalized = pool
		}
		verdict := normalized.NewSession
		if row.Provider != provider || verdict == nil {
			continue
		}
		offer := accountOffer{Offer: budget.Offer{ID: row.ID, Standing: budget.Unread, Sessions: verdict.LiveSessions}}
		if held := budgetAccount(AdminSnapshot{At: now}.budgetRow(row.AccountUsageStatus), key, now); held != nil {
			held.Sessions = verdict.LiveSessions
			offer.Offer = held.Unclaimed(key, now)
		}
		if rolls := normalized.SecondsToWeeklyRoll; rolls != nil {
			offer.Loss.At = now.Add(time.Duration(*rolls * float64(time.Second)))
			offer.Loss.StartBy = offer.Loss.At
		}
		switch {
		case verdict.Eligible:
		case verdict.Reason == selectacct.VerdictAtCap:
			offer.Standing = budget.Crowded
		default:
			offer.Refused = verdict.Reason
		}
		answer.Offers = append(answer.Offers, offer)
	}
	writeJSON(w, answer)
	return true
}

// placedTurns is what a made-up box was asked to take, by session. The turn itself comes
// without the name of its account then.
type placedTurns struct {
	mu sync.Mutex
	on map[string]string
}

// asked has turn answer the question whether this box takes a chat (placePath), and reports
// whether r was that. turn is what the box does with a turn that names its account.
func (p *placedTurns) asked(w http.ResponseWriter, r *http.Request, turn http.HandlerFunc) bool {
	if r.URL.Path != placePath {
		return false
	}
	var described placement
	_ = json.NewDecoder(r.Body).Decode(&described)
	asked, err := described.request(r.Context(), r.RemoteAddr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return true
	}
	said := httptest.NewRecorder()
	turn(said, asked)
	maps.Copy(w.Header(), said.Header())
	if said.Code == http.StatusOK || said.Code == http.StatusNoContent {
		p.mu.Lock()
		if p.on == nil {
			p.on = map[string]string{}
		}
		p.on[asked.Header.Get("X-Subrouter-Session")] = said.Header().Get(subrouterAccountHeader)
		p.mu.Unlock()
		w.Header().Del("Content-Length")
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	w.WriteHeader(said.Code)
	_, _ = w.Write(said.Body.Bytes())
	return true
}

// of is the account that the turn is for, "" for one that this box was not asked about.
func (p *placedTurns) of(r *http.Request) string {
	if target := r.Header.Get(remotePoolTargetAccountHeader); target != "" {
		return target
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.on[turnsChat(r)]
}

// turnsChat is the session that a front's turn is of, a subagent's own if it has one.
func turnsChat(r *http.Request) string {
	id := session.ExtractID(r, 1<<20)
	if agent := claudeSubagentID(r); agent != "" && !strings.Contains(id, agent) {
		id = subagentSessionID(id, agent)
	}
	return id
}

// asDaemon has a made-up box that only takes turns say that it is there.
func asDaemon(turn http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !answeredHealth(w, r) {
			turn.ServeHTTP(w, r)
		}
	})
}

// daemonBefore is the address of such a box in front of a made-up provider.
func daemonBefore(t *testing.T, provider *url.URL) string {
	box := httptest.NewServer(asDaemon(httputil.NewSingleHostReverseProxy(provider)))
	t.Cleanup(box.Close)
	return box.URL
}

// livesOnBox has the front of s know that a chat was answered on another box just now, or was
// until so long ago.
func livesOnBox(t *testing.T, s *Server, sessionID, box, account string, ago time.Duration) {
	t.Helper()
	if s.Front == nil {
		(&frontWait{}).on(s)
	}
	used := time.Now().Add(-ago)
	path := filepath.Join(t.TempDir(), "peer-holds.json")
	raw, _ := json.Marshal(map[string]any{session.ScopedSessionKey("claude", sessionID): map[string]any{"Until": used.Add(warmSessionIdleTTL()), "Account": account, "Peer": box, "AnsweredAt": used}})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Front.Save(path, true); err != nil {
		t.Fatal(err)
	}
}

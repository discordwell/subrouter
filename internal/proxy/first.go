package proxy

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/selectacct"
)

// FirstPath puts one account of this daemon first, for `sr claude first`: new chats
// go there before all others (budget.Account.First). The wish is on the account's
// row, so every daemon that ranks the account reads it. It ends by itself.
const FirstPath = "/_subrouter/first"

// firstMax is how long a wish can last.
const firstMax = 7 * 24 * time.Hour

// First is a wish. With Empty it also ends once the week is spent.
type First struct {
	Until time.Time `json:"until"`
	Empty bool      `json:"empty,omitempty"`
	By    string    `json:"by,omitempty"`
	Since time.Time `json:"since"`
}

func (f *First) on(now time.Time) bool { return f != nil && f.Until.After(now) }

// FirstRequest puts an account first until a time, zero for the roll of its week,
// or takes that back. By says who asks, in their own words.
type FirstRequest struct {
	Provider accounts.Provider `json:"provider"`
	Account  string            `json:"account"`
	Until    time.Time         `json:"until,omitzero"`
	Empty    bool              `json:"empty,omitempty"`
	Off      bool              `json:"off,omitempty"`
	By       string            `json:"by,omitempty"`
}

// firstMu is held while the file of the wishes is written. Everybody else reads the
// file, so the worker of a deploy that is under way sees them too.
var firstMu sync.Mutex

func (s Server) firstFile() string { return filepath.Join(s.AutoResetStateDir, "first.json") }

// firsts is the wishes that are on, by ScoreKey.
func (s Server) firsts(now time.Time) map[string]First {
	wishes := map[string]First{}
	if raw, err := os.ReadFile(s.firstFile()); s.AutoResetStateDir != "" && err == nil {
		_ = json.Unmarshal(raw, &wishes) // a torn one holds nothing that lasts
	}
	maps.DeleteFunc(wishes, func(_ string, wish First) bool { return !wish.on(now) })
	return wishes
}

// keepFirst writes the wish on an account, nil for none.
func (s Server) keepFirst(key string, wish *First, now time.Time) error {
	firstMu.Lock()
	defer firstMu.Unlock()
	wishes := s.firsts(now)
	if delete(wishes, key); wish != nil {
		wishes[key] = *wish
	}
	raw, err := json.Marshal(wishes)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.firstFile(), raw, 0o600)
}

// withFirsts puts the wishes on this daemon's rows, and ends one whose account is
// empty if that was asked.
func (s Server) withFirsts(rows []AccountUsageStatus, now time.Time) {
	wishes := s.firsts(now)
	for i := range rows {
		key := selectacct.ScoreKey(schedulerAccountProvider(rows[i].Provider), rows[i].ID)
		wish, ok := wishes[key]
		if !ok {
			continue
		}
		if holds := budgetAccount(rows[i], "", now); wish.Empty && holds != nil && holds.Empty() {
			_ = s.keepFirst(key, nil, now)
			continue
		}
		rows[i].First = &wish
	}
}

func (s Server) handleFirst(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	var request FirstRequest
	if r.Method != http.MethodPost || json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&request) != nil {
		http.Error(w, "POST an account", http.StatusBadRequest)
		return
	}
	own := func() (BudgetedEntry, bool) {
		entries := s.ownBudgets(now)
		i := slices.IndexFunc(entries, func(e BudgetedEntry) bool { return e.ID == request.Account && e.Provider == request.Provider })
		if i < 0 {
			return BudgetedEntry{}, false
		}
		return entries[i], true
	}
	entry, ok := own()
	wish := &First{Until: request.Until.UTC(), Empty: request.Empty, Since: now.UTC(), By: strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, request.By[:min(len(request.By), 80)])}
	switch {
	case !request.Until.IsZero():
	case request.Empty || !entry.rolls.After(now):
		wish.Until = now.Add(firstMax).UTC()
	default:
		wish.Until = entry.rolls.UTC()
	}
	switch {
	case !ok && !s.pinOnlyAccount(request.Account):
		http.Error(w, "this daemon has no such account to put first", http.StatusConflict)
		return
	case request.Off:
		wish = nil
	case s.pinOnlyAccount(request.Account):
		http.Error(w, "it is for pinned chats only", http.StatusConflict)
		return
	case !wish.on(now) || wish.Until.After(now.Add(firstMax+time.Minute)):
		http.Error(w, "a time within a week from now is needed", http.StatusConflict)
		return
	}
	if err := s.keepFirst(selectacct.ScoreKey(schedulerAccountProvider(request.Provider), request.Account), wish, now); err != nil {
		http.Error(w, "the wish could not be kept: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if s.Logger != nil {
		s.Logger.Info("account put first", "provider", request.Provider, "account", request.Account, "off", request.Off,
			"until", request.Until, "empty", request.Empty, "by", request.By, "remote_addr", clientRemoteIPOrEmpty(r))
	}
	entry, _ = own()
	writeJSON(w, entry)
}

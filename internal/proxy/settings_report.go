package proxy

import (
	"cmp"
	"net/http"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// SettingsPath is the daemon's word on its settings, for an administrator.
const SettingsPath = "/_subrouter/config"

// SettingsReport is what a daemon runs with. It names keys and places, and never a token.
type SettingsReport struct {
	Settings config.Settings `json:"settings"`
	// Broken is why the file cannot be used now. Its last good copy counts.
	Broken string `json:"broken,omitempty"`
	// Problems are keys that do not count.
	Problems []string `json:"problems,omitempty"`
	// Waiting are keys that were changed since this worker started. They count with the next one.
	Waiting []string `json:"waiting,omitempty"`
	// ClaimsByFlag: saved resets are used by itself since serve's flag says so, and the file says nothing of it.
	ClaimsByFlag bool `json:"claims_by_flag,omitempty"`
	// TokenGone: the token went from the file since this worker started, and every caller on this machine is served without one.
	TokenGone bool `json:"token_gone,omitempty"`
	// OldTokenGood: a token that the file named since this worker started, and names no more, is good until the next one.
	OldTokenGood bool `json:"old_token_good,omitempty"`
	// TokensEnd is each access token that ends within two weeks, and when.
	TokensEnd []string `json:"tokens_end,omitempty"`
	// Begun is there for a week after config.json was begun from the places before it.
	Begun *Begun `json:"begun,omitempty"`
	// PaidOff is what is set up here and costs money by use, while nobody has said whether turns may go there.
	PaidOff []string `json:"paid_off,omitempty"`
	// Untold is why the address that the supervisor opens cannot be told, where it can't.
	Untold string `json:"untold,omitempty"`
	// Ways has each box that takes commands from here, when it was asked for (?ways=1).
	Ways map[string]BoxWays `json:"ways,omitempty"`
	// Supervisor is the socket where a new worker can be asked for, on a machine that has a supervisor.
	Supervisor string `json:"supervisor,omitempty"`
	// SupervisorFile is what a supervisor from before 2026-12-27 was started from. Each later one changes its build by itself.
	SupervisorFile string `json:"supervisor_file,omitempty"`
	// What sr update asks of a daemon, before and after. The build that asks may be older than the one that answers, so these keep
	// their names: the file that its supervisor starts, its process, its build, and how many accounts it has. That file and not the one
	// that this worker runs, which somebody may have moved: Linux knows a program by the name that its file has now.
	Program  string `json:"program,omitempty"`
	PID      int    `json:"pid,omitempty"`
	Version  string `json:"version,omitempty"`
	Accounts *int   `json:"accounts,omitempty"`
	// What a new build is judged by, against the build before: the accounts whose login works, and what became of its callers' turns
	// (Judge). Both are null where the build does not say it.
	Logins  []string `json:"logins"`
	Callers []Caller `json:"callers"`
}

// Begun is what became of the settings of a machine that had them elsewhere before it had config.json.
type Begun struct {
	At    time.Time `json:"at"`
	Taken []string  `json:"taken,omitempty"`     // each setting and its place
	Left  []string  `json:"not_taken,omitempty"` // what a person has to look at, a sentence each
	Gone  []string  `json:"gone,omitempty"`      // what has nothing to do any more
	Until string    `json:"until,omitempty"`     // the day on which its tokens end
	Acted bool      `json:"acted,omitempty"`     // somebody has changed the settings or the tokens since
}

// word is the report for the health body, which the public address serves too: that something is wrong, and not what.
func (r SettingsReport) word() string {
	switch {
	case r.Broken != "":
		return "broken, the last good copy counts"
	case len(r.Problems) > 0:
		return "in part not usable"
	}
	return ""
}

func (s Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || s.Settings == nil {
		http.NotFound(w, r)
		return
	}
	report := s.Settings()
	accounts := s.accountListContext(r.Context())
	count := len(accounts)
	report.Accounts, report.Callers, report.Logins = &count, s.Traffic.Callers(), []string{}
	for _, account := range accounts {
		if _, refused := s.logins().of(account); refused {
			continue
		}
		name := string(account.Provider) + " " + cmp.Or(account.Label, account.ID)
		if slices.Contains(report.Logins, name) { // one address with two plans
			name = string(account.Provider) + " " + account.ID
		}
		report.Logins = append(report.Logins, name)
	}
	if r.URL.Query().Get("ways") != "" && s.Boxes != nil && s.ways != nil {
		report.Ways = s.ways.look(r.Context(), s.Boxes())
	}
	writeJSON(w, report)
}

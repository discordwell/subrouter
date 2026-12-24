package proxy

import (
	"net/http"

	"github.com/discordwell/subrouter/internal/config"
)

// SettingsPath is the daemon's word on its settings, for an administrator.
const SettingsPath = "/_subrouter/config"

// SettingsReport is what a daemon runs with. It names keys and places, and never a token.
type SettingsReport struct {
	// File: config.json is in force.
	File     bool            `json:"file"`
	Settings config.Settings `json:"settings"`
	// Before has the place of each setting that a machine without the file takes from somewhere.
	Before map[string]string `json:"before,omitempty"`
	// Broken is why the file cannot be used now. Its last good copy counts.
	Broken string `json:"broken,omitempty"`
	// Problems are keys that do not count.
	Problems []string `json:"problems,omitempty"`
	// Disagree are places from before that say something else than the file. The file wins.
	Disagree []string `json:"disagree,omitempty"`
	// Waiting are keys that were changed since this worker started. They count with the next one.
	Waiting []string `json:"waiting,omitempty"`
	// TokenGone: the token went from the file since this worker started, and every caller on this machine is served without one.
	TokenGone bool `json:"token_gone,omitempty"`
	// OldTokenGood: a token that the file named since this worker started, and names no more, is good until the next one.
	OldTokenGood bool `json:"old_token_good,omitempty"`
	// Untold is why the address that the supervisor opens cannot be told, where it can't.
	Untold string `json:"untold,omitempty"`
	// Ways has each box that takes commands from here, when it was asked for (?ways=1).
	Ways map[string]BoxWays `json:"ways,omitempty"`
	// Supervisor is the socket where a new worker can be asked for, on a machine that has a supervisor.
	Supervisor string `json:"supervisor,omitempty"`
}

// SettingsImportPath writes the first config.json of a machine (POST), or says what it would write (GET). Only control.sock has it.
const SettingsImportPath = SettingsPath + "/import"

// SettingsImport is what a first config.json would say, or says since it was written.
type SettingsImport struct {
	SettingsReport
	// Stops is why nothing can be written yet.
	Stops []string `json:"stops,omitempty"`
	// Lost is what counts today and has no place in the file.
	Lost []string `json:"lost,omitempty"`
	// Written is the file's path, once it stands.
	Written string `json:"written,omitempty"`
}

func (s Server) handleSettingsImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost || s.ImportSettings == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, s.ImportSettings(r.Method == http.MethodPost))
}

// word is the report for the health body, which the public address serves too: that something is wrong, and not what.
func (r SettingsReport) word() string {
	switch {
	case r.Broken != "":
		return "broken, the last good copy counts"
	case len(r.Problems) > 0:
		return "in part not usable"
	case len(r.Disagree) > 0:
		return "a place from before says something else"
	}
	return ""
}

func (s Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || s.Settings == nil {
		http.NotFound(w, r)
		return
	}
	report := s.Settings()
	if r.URL.Query().Get("ways") != "" && s.Boxes != nil && s.ways != nil {
		report.Ways = s.ways.look(r.Context(), s.Boxes())
	}
	writeJSON(w, report)
}

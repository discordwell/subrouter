package proxy

// The account names this daemon's peers hold, for tab completion: `sr claude
// addr <TAB>` offers a server's Claude accounts. Only the peer, the provider
// and the name, from the usage body the peer link last read (cachedUsage). It
// starts no read, as /_subrouter/peers/usage-status can: a key press must
// never make a box sweep its accounts.

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

// PeerAccountNamesPath is the CLI's read of the names.
const PeerAccountNamesPath = "/_subrouter/peers/account-names"

// PeerAccountName is one account a peer holds, by the name a command takes.
type PeerAccountName struct {
	Peer     string            `json:"peer"`
	Provider accounts.Provider `json:"provider"`
	Name     string            `json:"name"`
}

func (s Server) handlePeerAccountNames(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	names := []PeerAccountName{}
	for _, p := range s.peers() {
		var rows []AccountStatus
		if json.Unmarshal(p.cachedUsage().Body, &rows) != nil {
			continue
		}
		for _, row := range rows {
			if name := peerAccountName(row); name != "" {
				names = append(names, PeerAccountName{Peer: p.name(), Provider: row.Provider, Name: name})
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, names)
}

// peerAccountName is the name a command takes for one row of a peer's usage
// body: a Claude profile's name, or a Codex OAuth login's label less its
// " [plan]" or workspace suffix, which is the login email unless an explicit
// label was given (PATCHES §87). A stored key is no name unless it is a bare
// address itself, so codex-owner-<hash> and email#workspace never are. Other
// rows have none.
func peerAccountName(row AccountStatus) string {
	switch {
	case row.Provider == accounts.ProviderClaude:
		return strings.TrimSpace(row.ID)
	case row.Provider == accounts.ProviderCodex && row.AuthMode == accounts.AuthModeOAuth:
		name, _, _ := strings.Cut(strings.TrimSpace(row.Label), " [")
		name, _, _ = strings.Cut(name, " (workspace ")
		if name == row.ID && (strings.Contains(name, "#") || !strings.EqualFold(session.NormalizeUserEmail(name), name)) {
			return ""
		}
		return name
	}
	return ""
}

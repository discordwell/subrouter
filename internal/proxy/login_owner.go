package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// claudeOrganizationHeader is where Anthropic names the account on its answers.
const claudeOrganizationHeader = "Anthropic-Organization-Id"

// learnLoginOwner keeps the organization that Anthropic names on an answer to a login, for a sign-in to be compared with
// (confirmSameAccount in cmd/subrouter). It asks nobody, and looks at the files once for each login.
func (r *AccountRef) learnLoginOwner(account accounts.Account, answer http.Header) {
	organization := strings.TrimSpace(answer.Get(claudeOrganizationHeader))
	version := account.CredentialIdentity()
	if r == nil || account.ID == "" || account.Provider != accounts.ProviderClaude || version == "" || organization == "" || len(organization) > 64 || containsTerminalControl(organization) {
		return
	}
	if was, _ := r.ownersLearned.Swap(account.ID, version); was == version {
		return
	}
	go func() {
		if err := r.claudeStore.NoteLoginOwner(context.Background(), account.ID, version, agentclaude.LoginOwner{Organization: organization}); err != nil {
			slog.Warn("whose login an account has was not written down; the next login of it is asked about", "account", account.ID, "error", err)
		}
	}()
}

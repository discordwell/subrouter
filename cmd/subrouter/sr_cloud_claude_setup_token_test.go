package main

import (
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// Which Claude logins go to hosted storage or a team: a setup token, which has an end and no refresh token, as it is while it is good,
// and a login with both tokens. One without either is of no use there.
func TestWhichClaudeLoginsAreShared(t *testing.T) {
	good, ended := agentclaude.SetupTokenCredential(testSetupToken, time.Now()), agentclaude.SetupTokenCredential(testSetupToken, time.Now().Add(-agentclaude.SetupTokenLifetime-time.Hour))
	for name, test := range map[string]struct {
		login agentclaude.CredentialInfo
		goes  bool
	}{
		"a setup token": {good, true}, "one that has ended": {ended, false},
		"a login":      {agentclaude.CredentialInfo{AccessToken: "access", RefreshToken: "refresh"}, true},
		"half a login": {agentclaude.CredentialInfo{AccessToken: "access"}, false},
	} {
		upload, goes := claudeAccountUpload("work", &test.login)
		if goes != test.goes {
			t.Errorf("%s goes: %t", name, goes)
		}
		sent, _ := upload.body["claudeAiOauth"].(map[string]any)
		if scopes, _ := sent["scopes"].([]string); name == "a setup token" && (sent["accessToken"] != testSetupToken || sent["refreshToken"] != "" || sent["expiresAt"] != good.ExpiresAt || len(scopes) != 1 || scopes[0] != agentclaude.SetupTokenScope) {
			t.Errorf("of a setup token goes %+v", sent)
		}
	}
}

package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

const testSetupToken = "sk-ant-oat01-TESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOK-FAKEFAKEAA"

// A login that is over, or only half of one, is refused. The story
// a-setup-token-on-two-machines sends good ones.
func TestValidateClaudeAccountImportRefusesHalfALogin(t *testing.T) {
	for label, credential := range map[string]agentclaude.CredentialInfo{
		"no refresh token and no expiry": {AccessToken: "access"},
		"no access token":                {RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()},
		"expired setup token":            agentclaude.SetupTokenCredential(testSetupToken, time.Now().Add(-agentclaude.SetupTokenLifetime-time.Hour)),
	} {
		if _, _, err := validateClaudeAccountImport(claudeAccountImport{Name: "bad", Credential: credential}); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Errorf("%s: err = %v, want it refused as incomplete", label, err)
		}
	}
}

func TestTenantAccountUploadAcceptsSetupTokenWithoutRefreshToken(t *testing.T) {
	t.Parallel()
	registry, handler, _ := newMultiTenantFixture(t)
	_, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	path := "/t/" + key + "/_subrouter/accounts"
	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return response
	}
	future := time.Now().Add(agentclaude.SetupTokenLifetime).UnixMilli()
	accepted := post(fmt.Sprintf(`{"provider":"claude","label":"work","claudeAiOauth":{"accessToken":%q,"expiresAt":%d,"scopes":["user:inference"]}}`, testSetupToken, future))
	if accepted.Code != http.StatusOK {
		t.Fatalf("setup token upload status = %d, body = %s", accepted.Code, accepted.Body.String())
	}
	if strings.Contains(accepted.Body.String(), testSetupToken) {
		t.Fatal("upload response echoed the token")
	}
	past := time.Now().Add(-time.Hour).UnixMilli()
	for name, body := range map[string]string{
		"expired setup token":  fmt.Sprintf(`{"provider":"claude","label":"stale","claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, testSetupToken, past),
		"no refresh no expiry": fmt.Sprintf(`{"provider":"claude","label":"bare","claudeAiOauth":{"accessToken":%q}}`, testSetupToken),
	} {
		response := post(body)
		if response.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, body = %s", name, response.Code, response.Body.String())
		}
	}
}

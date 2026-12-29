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
		"no access token":      fmt.Sprintf(`{"provider":"claude","label":"half","claudeAiOauth":{"refreshToken":"refresh","expiresAt":%d}}`, future),
		"no refresh no expiry": fmt.Sprintf(`{"provider":"claude","label":"bare","claudeAiOauth":{"accessToken":%q}}`, testSetupToken),
	} {
		response := post(body)
		if response.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, body = %s", name, response.Code, response.Body.String())
		}
	}
}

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

// A team uploads a setup token, which is good for a year and has nothing to renew it with. Any other login without that is
// half a one, and is refused. The answer never repeats the token.
func TestATeamUploadsASetupToken(t *testing.T) {
	registry, handler, _ := newMultiTenantFixture(t)
	_, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	future, past := time.Now().Add(agentclaude.SetupTokenLifetime).UnixMilli(), time.Now().Add(-time.Hour).UnixMilli()
	for login, want := range map[string]int{
		fmt.Sprintf(`"accessToken":%q,"expiresAt":%d,"scopes":["user:inference"]`, testSetupToken, future): 200,
		fmt.Sprintf(`"accessToken":%q,"expiresAt":%d`, testSetupToken, past):                               400,
		fmt.Sprintf(`"accessToken":%q`, testSetupToken):                                                    400,
		fmt.Sprintf(`"refreshToken":"refresh","expiresAt":%d`, future):                                     400,
	} {
		client := httptest.NewRecorder()
		handler.ServeHTTP(client, httptest.NewRequest(http.MethodPost, "/t/"+key+"/_subrouter/accounts", strings.NewReader(`{"provider":"claude","label":"work","claudeAiOauth":{`+login+`}}`)))
		if client.Code != want || strings.Contains(client.Body.String(), testSetupToken) {
			t.Errorf("%s: %d %s, want %d", login, client.Code, client.Body, want)
		}
	}
}

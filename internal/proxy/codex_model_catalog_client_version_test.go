package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// ChatGPT answers a list of models with 400 unless the request names the version of a Codex. Codex does, but a monitor with
// curl and OpenAI's SDK do not, and each of their polls failed. OpenAI's API, which a key goes to, knows no such parameter.
func TestCodexModelListWithoutClientVersionReachesChatGPTWithOne(t *testing.T) {
	login := accounts.Account{ID: "a", AuthMode: accounts.AuthModeOAuth, Token: "token"}
	key := accounts.Account{ID: "apikey:a", AuthMode: accounts.AuthModeAPIKey, Token: "token"}
	for _, row := range []struct {
		account     accounts.Account
		query, want string
	}{
		{login, "", "/models?client_version=" + codexDefaultCatalogClientVersion},
		{login, "?client_version=", "/models?client_version=" + codexDefaultCatalogClientVersion},
		{login, "?client_version=0.146.1", "/models?client_version=0.146.1"},
		{key, "", "/v1/models"},
	} {
		var got string
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.RequestURI()
			_, _ = io.WriteString(w, `{"models":[]}`)
		}))
		at := mustURL(t, provider.URL)
		request, answer := requestFromHere(http.MethodGet, "/v1/models"+row.query, nil), httptest.NewRecorder()
		request.Header.Set("X-Subrouter-Agent", "codex")
		Server{CodexUpstream: at, APIUpstream: at, Accounts: []accounts.Account{row.account}, Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil)}.
			Handler().ServeHTTP(answer, request)
		provider.Close()
		if answer.Code != http.StatusOK || got != row.want {
			t.Errorf("%s asks /v1/models%s: %d, and the provider was asked for %q, want %q", row.account.ID, row.query, answer.Code, got, row.want)
		}
	}
}

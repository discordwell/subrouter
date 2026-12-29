package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/providers"
)

// Qwen tells the limits of a Token Plan only to somebody who is signed in to its console, so `sr qwen login` hands that login on
// to the daemon that has the key. Two teams may have a key of the same name, and each sees by its own login. One for a key that
// is not here, or with escape codes in its name, which would write into every terminal that lists it, is refused. When Qwen
// answers one of the two questions the page has that half, and keeps nothing of an earlier answer. When the login has ended it
// says which command helps.
func TestALoginToTheConsoleOfQwenShowsTheLimits(t *testing.T) {
	limits, asked := `"per1WeekPercentage":0.25,`, ""
	qwen := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		asked += r.Header.Get("Authorization")
		switch {
		case limits == "ended":
			return paidAnswer(200, "application/json", []byte(`{"code":"BailianGateway.Login.NotLogined","message":"login expired"}`)), nil
		case strings.Contains(r.URL.Query().Get("api"), "/usage"):
			return paidAnswer(200, "application/json", fmt.Appendf(nil, `{"data":{"data":{%s"per1WeekResetTime":%d}}}`, limits, time.Now().Add(time.Hour).UnixMilli())), nil
		}
		return paidAnswer(502, "text/plain", []byte("unavailable")), nil
	})}
	const key = "qwen-token:work"
	team := func() (send func(account, label string) int, page func() AccountUsageStatus) {
		store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "codex", "accounts")}
		stored := accounts.StoredCodexAccount{Email: key, Provider: accounts.ProviderQwenToken, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk"}}
		if err := store.SaveStored(stored); err != nil {
			t.Fatal(err)
		}
		account, _ := stored.Account(stored.SourcePath(store))
		ref := NewAccountRef(store, []accounts.Account{account}, qwen)
		handler := Server{AdminToken: "admin", AccountRef: ref, ProviderUpstreams: providers.Set{"qwen-token": mustURL(t, "https://qwen.test/v1")}}.Handler()
		return func(account, label string) int {
				body, _ := json.Marshal(map[string]any{"account_id": account, "credential": map[string]string{"access_token": "login of " + label, "account": label}})
				r, client := httptest.NewRequest(http.MethodPost, "/_subrouter/qwen-console", bytes.NewReader(body)), httptest.NewRecorder()
				r.Header.Set("Authorization", "Bearer admin")
				handler.ServeHTTP(client, r)
				return client.Code
			}, func() AccountUsageStatus {
				asked = ""
				ref.InvalidateUsageStatusCache()
				for _, row := range ref.UsageStatuses(t.Context()) {
					if row.ID == key {
						return row
					}
				}
				t.Fatal("the key is not on the page")
				return AccountUsageStatus{}
			}
	}
	sendA, pageA := team()
	sendB, pageB := team()
	for label, send := range map[string]func(string, string) int{"ann": sendA, "bob": sendB} {
		if code := send(key, label); code != http.StatusNoContent {
			t.Fatalf("the login of %s: %d", label, code)
		}
	}
	if code := sendA("qwen-token:another", "eve"); code != http.StatusNotFound {
		t.Errorf("a login for a key that is not here: %d", code)
	}
	if code := sendA(key, "eve \x1b[31m"); code != http.StatusBadRequest {
		t.Errorf("a login with escape codes in its name: %d", code)
	}
	for label, page := range map[string]func() AccountUsageStatus{"ann": pageA, "bob": pageB} {
		if row := page(); row.AccountIdentity != label || row.QuotaStatus != "partial" || len(row.Windows) != 1 || row.Windows[0].UsedPercent != 25 || row.Error == "" || !strings.Contains(asked, label) {
			t.Errorf("the page of %s: %+v, and Qwen was asked %s", label, row, asked)
		}
	}
	limits = ""
	if row := pageA(); !row.QuotaUsageKnown || len(row.Windows) != 0 {
		t.Errorf("Qwen names no limit any more: %+v", row)
	}
	limits = "ended"
	sendC, pageC := team()
	sendC(key, "carl")
	if row := pageC(); row.QuotaStatus != "login needed" || strings.Count(row.Error, "sr qwen login '"+key+"'") != 1 {
		t.Errorf("the login has ended: %+v", row)
	}
}

package accounts

import (
	"testing"
	"time"
)

func TestDisplayNameOfAnAPIKeyAndOfAnOldRecord(t *testing.T) {
	legacy := storedOAuthAccount("lawrence@example.com", "old", time.Now().Add(time.Hour))
	apiKey := StoredCodexAccount{Email: "apikey:ops", Auth: CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-test"}}
	for want, account := range map[string]StoredCodexAccount{"lawrence@example.com": legacy, "apikey:ops": apiKey} {
		if got := account.DisplayName(); got != want {
			t.Errorf("shown as %q, want %q", got, want)
		}
	}
}

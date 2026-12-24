package accounts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// servingGatePersonalLogin is what ~/.codex/auth.json holds in a serving-gate
// case: nothing, the stored record's own refresh-token chain, another chain,
// or a file that does not parse.
type servingGatePersonalLogin string

const (
	personalLoginMissing    servingGatePersonalLogin = "no ~/.codex"
	personalLoginSameChain  servingGatePersonalLogin = "~/.codex holds the record's chain"
	personalLoginOtherChain servingGatePersonalLogin = "~/.codex holds another chain"
	personalLoginUnreadable servingGatePersonalLogin = "~/.codex unreadable"
)

func writeServingGatePersonalLogin(t *testing.T, personal servingGatePersonalLogin, record StoredCodexAccount) {
	t.Helper()
	switch personal {
	case personalLoginMissing:
	case personalLoginSameChain:
		if err := WriteActiveCodexAuth(record.Auth); err != nil {
			t.Fatal(err)
		}
	case personalLoginOtherChain:
		other := storedOAuthAccount(record.Email, "personal", time.Now().Add(time.Hour))
		if err := WriteActiveCodexAuth(other.Auth); err != nil {
			t.Fatal(err)
		}
	case personalLoginUnreadable:
		path := DefaultCodexAuthPath()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The gate through which a login goes before it is used or renewed. The daemon's
// store serves only a login of its own, which the person's Codex does not hold
// too, and says so of a token that is still fresh. The account manager's store
// refuses what came from ~/.codex (PATCHES §162.2). The reasons stand in the
// next test.
func TestServingGateRefusesByOriginAndSharedChain(t *testing.T) {
	daemon := CodexStore{DisableActiveAuthSync: true, RequireIsolatedOAuth: true}
	errReachedRefresh := errors.New("reached the refresh")
	for _, tc := range []struct {
		store    CodexStore
		origin   CodexOAuthCredentialOrigin
		personal servingGatePersonalLogin
		left     time.Duration
		refused  bool
	}{
		{daemon, "", personalLoginMissing, time.Hour, true},
		{daemon, CodexOAuthOriginIsolatedServerLogin, personalLoginUnreadable, time.Hour, false},
		{daemon, CodexOAuthOriginIsolatedServerLogin, personalLoginSameChain, time.Hour, true},
		{CodexStore{}, CodexOAuthOriginInteractiveImport, personalLoginMissing, -time.Hour, true},
	} {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("CODEX_HOME", "")
		tc.store.Dir = t.TempDir()
		record := storedOAuthAccount("alice@example.com", "pool", time.Now().Add(tc.left))
		record.OAuthCredentialOrigin = tc.origin
		if err := tc.store.SaveStored(record); err != nil {
			t.Fatal(err)
		}
		writeServingGatePersonalLogin(t, tc.personal, record)
		_, _, err := tc.store.RefreshStoredIfExpiredBeforeRefresh(context.Background(), nil, record, func() error { return errReachedRefresh })
		var unisolated *CodexUnisolatedCredentialError
		if refused := errors.As(err, &unisolated); refused != tc.refused || !refused && err != nil {
			t.Errorf("origin %q, %s: %v, want refused %v", tc.origin, tc.personal, err, tc.refused)
		}
	}
}

// CodexServingCheck names why the daemon refuses each record it refuses: the
// person's own login (interactive-import), a record of no trusted provenance
// (legacy, and an origin this build does not know), or a trusted record
// whose chain ~/.codex holds. Provenance is asked first, so a personal-login
// record that ~/.codex also holds reads as the personal login. Records the
// daemon never refreshes (API keys, other providers, no tokens) serve.
func TestCodexServingCheckNamesWhyARecordDoesNotServe(t *testing.T) {
	cases := []struct {
		origin   CodexOAuthCredentialOrigin
		personal servingGatePersonalLogin
		want     CodexServingRefusal
	}{
		{CodexOAuthOriginIsolatedServerLogin, personalLoginOtherChain, ""},
		{CodexOAuthOriginServerAttested, personalLoginMissing, ""},
		{CodexOAuthOriginIsolatedServerLogin, personalLoginUnreadable, ""},
		{CodexOAuthOriginInteractiveImport, personalLoginOtherChain, CodexRefusalPersonalLogin},
		{CodexOAuthOriginInteractiveImport, personalLoginSameChain, CodexRefusalPersonalLogin},
		{"", personalLoginMissing, CodexRefusalLegacy},
		{"", personalLoginSameChain, CodexRefusalLegacy},
		{"some-later-origin", personalLoginOtherChain, CodexRefusalLegacy},
		{CodexOAuthOriginIsolatedServerLogin, personalLoginSameChain, CodexRefusalSharesPersonalLogin},
		{CodexOAuthOriginServerAttested, personalLoginSameChain, CodexRefusalSharesPersonalLogin},
	}
	for _, tc := range cases {
		t.Run(string(tc.origin)+"/"+string(tc.personal), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CODEX_HOME", "")
			record := storedOAuthAccount("alice@example.com", "pool", time.Now().Add(time.Hour))
			record.OAuthCredentialOrigin = tc.origin
			writeServingGatePersonalLogin(t, tc.personal, record)
			if got := ReadCodexServingCheck().Refusal(record); got != tc.want {
				t.Fatalf("Refusal = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("records the daemon never refreshes", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("CODEX_HOME", "")
		apiKey := StoredCodexAccount{Email: "apikey:work", Auth: CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-test"}}
		otherProvider := storedOAuthAccount("bob@example.com", "other", time.Now().Add(time.Hour))
		otherProvider.Provider = ProviderKimi
		noTokens := StoredCodexAccount{Email: "carol@example.com"}
		check := ReadCodexServingCheck()
		for _, record := range []StoredCodexAccount{apiKey, otherProvider, noTokens} {
			if got := check.Refusal(record); got != "" {
				t.Fatalf("Refusal(%s) = %q, want it served", record.Email, got)
			}
		}
	})
}

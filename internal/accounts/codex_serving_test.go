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

// The serving daemon's isolation gate, over every origin a stored record can
// carry, every state of the person's own Codex login, and every store flag
// combination: a store refuses a record (CodexUnisolatedCredentialError, before
// the fresh-token shortcut) exactly as the rule below says. The rule is the
// gate's as it stood before CodexServingCheck existed; this table was written
// against that code and pins it through the move (PATCHES §136). The account
// manager's store refuses what came from ~/.codex or went there (§162.2).
//
// Every case reaches the gate. A store that writes ~/.codex (the account
// manager's) keeps a fresh access token before it takes the lock the gate
// sits behind, so its records carry an expired one, and a record it serves
// gets as far as the refresh itself (errReachedRefresh).
func TestServingGateRefusesByOriginAndSharedChainForEveryStoreFlag(t *testing.T) {
	errReachedRefresh := errors.New("reached the refresh")
	origins := []CodexOAuthCredentialOrigin{
		"", // legacy: stored before provenance existed
		CodexOAuthOriginInteractiveImport,
		CodexOAuthOriginIsolatedServerLogin,
		CodexOAuthOriginServerAttested,
		"some-later-origin",
	}
	personals := []servingGatePersonalLogin{
		personalLoginMissing, personalLoginSameChain, personalLoginOtherChain, personalLoginUnreadable,
	}
	stores := []struct {
		name                 string
		disableActiveSync    bool
		requireIsolatedOAuth bool
	}{
		{"serving store", true, true},
		{"sync off, provenance not required", true, false},
		{"account-manager store", false, false},
	}
	for _, flags := range stores {
		for _, origin := range origins {
			for _, personal := range personals {
				name := flags.name + "/" + string(origin) + "/" + string(personal)
				if origin == "" {
					name = flags.name + "/legacy/" + string(personal)
				}
				t.Run(name, func(t *testing.T) {
					t.Setenv("HOME", t.TempDir())
					t.Setenv("CODEX_HOME", "")
					store := CodexStore{
						Dir:                   t.TempDir(),
						DisableActiveAuthSync: flags.disableActiveSync,
						RequireIsolatedOAuth:  flags.requireIsolatedOAuth,
					}
					expiry := time.Now().Add(time.Hour)
					if !flags.disableActiveSync {
						expiry = time.Now().Add(-time.Hour)
					}
					record := storedOAuthAccount("alice@example.com", "pool", expiry)
					record.OAuthCredentialOrigin = origin
					if err := store.SaveStored(record); err != nil {
						t.Fatal(err)
					}
					writeServingGatePersonalLogin(t, personal, record)

					trusted := origin == CodexOAuthOriginIsolatedServerLogin || origin == CodexOAuthOriginServerAttested
					shared := personal == personalLoginSameChain
					wantRefused := false
					switch {
					case !flags.disableActiveSync:
						wantRefused = origin == CodexOAuthOriginInteractiveImport || trusted && shared
					case flags.requireIsolatedOAuth:
						wantRefused = !trusted || shared
					default:
						wantRefused = shared
					}

					_, refreshed, err := store.RefreshStoredIfExpiredBeforeRefresh(context.Background(), nil, record,
						func() error { return errReachedRefresh })
					var unisolated *CodexUnisolatedCredentialError
					gotRefused := errors.As(err, &unisolated)
					served := err == nil
					if !flags.disableActiveSync {
						served = errors.Is(err, errReachedRefresh)
					}
					if !gotRefused && !served {
						t.Fatalf("refresh error = %v, want CodexUnisolatedCredentialError or a served record", err)
					}
					if gotRefused != wantRefused {
						t.Fatalf("refused = %v (err %v), want %v", gotRefused, err, wantRefused)
					}
					if refreshed {
						t.Fatal("a record was refreshed")
					}
				})
			}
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

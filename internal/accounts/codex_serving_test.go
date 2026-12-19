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
// against that code and pins it through the move (PATCHES §136).
func TestServingGateRefusesByOriginAndSharedChainForEveryStoreFlag(t *testing.T) {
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
					record := storedOAuthAccount("alice@example.com", "pool", time.Now().Add(time.Hour))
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
						wantRefused = false
					case flags.requireIsolatedOAuth:
						wantRefused = !trusted || shared
					default:
						wantRefused = shared
					}

					_, refreshed, err := store.RefreshStoredIfExpired(context.Background(), nil, record)
					var unisolated *CodexUnisolatedCredentialError
					gotRefused := errors.As(err, &unisolated)
					if err != nil && !gotRefused {
						t.Fatalf("refresh error = %v, want nil or CodexUnisolatedCredentialError", err)
					}
					if gotRefused != wantRefused {
						t.Fatalf("refused = %v (err %v), want %v", gotRefused, err, wantRefused)
					}
					if refreshed {
						t.Fatal("a fresh record was refreshed")
					}
				})
			}
		}
	}
}

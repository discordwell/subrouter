package accounts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ownerAuth is a login with the address where OpenAI's access tokens have it. Its ID tokens have it at the top, as workspaceAuth does.
func ownerAuth(email, user, workspace, generation string) CodexAuthFile {
	auth := workspaceAuth(email, workspace, generation)
	claims, _ := DecodeJWTClaims(auth.Tokens.IDToken)
	delete(claims, "email")
	claims["https://api.openai.com/profile"] = map[string]any{"email": email}
	claims["https://api.openai.com/auth"].(map[string]any)["chatgpt_user_id"] = user
	body, _ := json.Marshal(claims)
	token := "header." + base64.RawURLEncoding.EncodeToString(body) + ".signature"
	auth.Tokens.IDToken, auth.Tokens.AccessToken = token, token
	return auth
}

func keyRecord(id, key string) StoredCodexAccount {
	return StoredCodexAccount{Email: id, Auth: CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: key}}
}

func storeWith(t *testing.T, records ...StoredCodexAccount) CodexStore {
	t.Helper()
	store := CodexStore{Dir: t.TempDir()}
	for _, record := range records {
		if err := store.SaveStored(record); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// A command that deletes takes an account by its whole name, in any case: its key, the label of an API key, its address, or what
// a view prints for it. A part of a name finds nothing, and one that two accounts have is refused.
func TestACommandThatDeletesTakesAWholeName(t *testing.T) {
	login := func(key, address, workspace string) StoredCodexAccount {
		return StoredCodexAccount{Email: key, Provider: ProviderCodex, Auth: workspaceAuth(address, workspace, key)}
	}
	store := storeWith(t, keyRecord("apikey:work", "sk-work"),
		login("worker@example.com", "worker@example.com", "ws-worker"), login("data@example.com", "data@example.com", "ws-data"),
		login("codex-owner-1111", "owner@example.com", "ws-owner"), login("codex-owner-2222", "worker@example.com", "ws-other"),
		login("codex-owner-aaaa", "shared@example.com", "ws-shared-a"), login("codex-owner-bbbb", "shared@example.com", "ws-shared-b"))
	for name, want := range map[string]string{
		"WORKER@Example.com": "worker@example.com", // and not the other account that signs in with this address
		"work":               "apikey:work",
		"owner@example.com":  "codex-owner-1111",
		"Codex-Owner-1111":   "codex-owner-1111",
		"wor":                "", "worker": "", "a@example.com": "", "codex-owner-": "", "example.com": "",
		"shared@example.com":                         "two",
		"shared@example.com (workspace ws-share)":    "two",
		"shared@example.com (workspace ws-shared-b)": "codex-owner-bbbb",
		"owner@example.com (workspace ws-own)":       "",
	} {
		found, _, err := store.FindStoredByName(name)
		got := found.Email
		if errors.Is(err, ErrAmbiguousStoredName) {
			got = "two"
		} else if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%q finds %q, want %q", name, got, want)
		}
	}
}

// Two commands remove one account at once: the second finds it gone, and takes no other whose name has that one in it.
func TestAKeyThatIsGoneRemovesNothing(t *testing.T) {
	store := storeWith(t, keyRecord("worker@example.com", "sk-one"), keyRecord("coworker@example.com", "sk-one"))
	for _, there := range []bool{true, false} {
		if _, removed, err := store.RemoveStoredKey("worker@example.com"); removed != there || err != nil {
			t.Errorf("removed %v (%v), want %v", removed, err, there)
		}
	}
	if left, err := store.ListStored(); err != nil || len(left) != 1 || left[0].Email != "coworker@example.com" {
		t.Errorf("the store holds %+v (%v), want coworker@ alone", left, err)
	}
}

// Some disks know no case, so a name in another case is the same account everywhere, and in a file with an older kind of name too.
func TestANameInAnotherCaseIsTheSameAccount(t *testing.T) {
	for first, again := range map[string]string{"apikey:Work": "apikey:work", "Tin@example.com#ws": "tin@example.com#ws"} {
		for _, name := range []func(string) string{emailToFilename, legacyEmailToFilename} {
			store := storeWith(t, keyRecord(first, "sk-one"))
			if err := errors.Join(os.Rename(filepath.Join(store.Dir, emailToFilename(first)), filepath.Join(store.Dir, name(first))), store.SaveStored(keyRecord(again, "sk-two"))); err != nil {
				t.Fatal(err)
			}
			if stored, err := store.ListStored(); err != nil || len(stored) != 1 || stored[0].Email != first || stored[0].Auth.OpenAIAPIKey != "sk-two" {
				t.Errorf("stored %+v (%v), want one account under its first name with the second key", stored, err)
			}
		}
	}
}

// Two who renew one login end it, so one that went to the team's vault is no account here any more. Its record stays for the way
// back.
func TestALoginThatWentToTheVaultIsNoAccountHere(t *testing.T) {
	store := storeWith(t, storedOAuthAccount("lc+8@example.com", "old", time.Now().Add(time.Hour)))
	path, ok, err := store.MigrateStoredAway("lc+8@example.com")
	if stored, listErr := store.ListStored(); err != nil || listErr != nil || !ok || len(stored) != 0 {
		t.Errorf("moved %v (%v), and the store has %+v (%v)", ok, err, stored, listErr)
	}
	if body, err := os.ReadFile(path); err != nil || !strings.Contains(string(body), "old-refresh") {
		t.Errorf("the record that was moved away holds %q (%v)", body, err)
	}
}

// An account is one user in one workspace, whatever address it has: it keeps its key, and with it its chats, when the address
// changes, also an old key, which was the address itself. Two users of one address are two, and so are the workspaces of
// one user. No renewal and no repair puts another user's login into its place. What comes from Codex is Codex's: the daemon does not
// serve it.
func TestAnAccountIsItsUserAndNotItsAddress(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	first := ownerAuth("before@example.com", "user-1", "team", "first")
	moved, other := ownerAuth("after@example.com", "user-1", "team", "second"), ownerAuth("before@example.com", "user-2", "team", "third")
	store := storeWith(t, StoredCodexAccount{Email: "before@example.com", OAuthCredentialOrigin: CodexOAuthOriginIsolatedServerLogin, Auth: first})
	keys := map[string]bool{}
	for _, c := range []struct {
		who  string
		auth CodexAuthFile
		same bool // it is the account that is there
	}{
		{"the one that is there", first, true},
		{"the same with another address", moved, true},
		{"another user of its first address", other, false},
		{"its user at home", ownerAuth("before@example.com", "user-1", "home", "fourth"), false},
		{"its user in a club", ownerAuth("before@example.com", "user-1", "club", "fifth"), false},
		{"a third user, in a workspace of that name", ownerAuth("before@example.com", "user-3", "home", "sixth"), false},
	} {
		if err := WriteActiveCodexAuth(c.auth); err != nil {
			t.Fatal(err)
		}
		account, existed, err := store.ImportActive()
		active, activeErr := store.DetectActiveAccount()
		if keys[account.Email] = true; errors.Join(err, activeErr) != nil || existed != c.same || (account.Email == "before@example.com") != c.same || active != account.Email {
			t.Errorf("%s: imported as %q, was there %v, and Codex is said to have %q (%v)", c.who, account.Email, existed, active, errors.Join(err, activeErr))
		}
		if account.OAuthCredentialOrigin != CodexOAuthOriginInteractiveImport {
			t.Errorf("%s: imported as one of %q", c.who, account.OAuthCredentialOrigin)
		}
		address, _ := ExtractEmailFromJWT(c.auth.Tokens.IDToken)
		if all, _ := store.List(); c.same && (len(all) != 1 || all[0].Email != address || all[0].Token != c.auth.Tokens.AccessToken) {
			t.Errorf("%s: the store has %+v", c.who, all)
		}
	}
	all, err := store.List()
	if err != nil || len(all) != 5 || len(keys) != 5 {
		t.Errorf("the six are %v, and the store has %+v (%v), want five", keys, all, err)
	}
	for _, one := range all {
		if one.AccountID == "" {
			t.Errorf("OpenAI is not told which workspace a turn of %s is for", one.ID)
		}
	}
	for _, c := range []struct {
		next CodexAuthFile
		same bool
	}{{moved, true}, {other, false}} {
		_, err := RefreshCodexAuth(context.Background(), &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
			body, _ := json.Marshal(c.next.Tokens)
			return jsonResponse(http.StatusOK, string(body)), nil
		})}, first)
		if repair := CanReplaceCodexOAuthIdentity(first, c.next); (err == nil) != c.same || repair != c.same {
			t.Errorf("a login of the same user %v: renewal %v, repair %v", c.same, err, repair)
		}
	}
}

// `sr` on one machine compares this with the page of another's daemon, so it is the same everywhere, and nobody learns the key by it.
func TestAKeysFingerprintTellsItApartAndNothingMore(t *testing.T) {
	first := APIKeyFingerprint("sk-sp-first-secret")
	if first == "" || first != APIKeyFingerprint("  sk-sp-first-secret\n") || first == APIKeyFingerprint("sk-sp-second-secret") || APIKeyFingerprint("  ") != "" ||
		strings.Contains(first, "sk-sp") || strings.Contains(first, "secret") {
		t.Errorf("the fingerprint is %q", first)
	}
}

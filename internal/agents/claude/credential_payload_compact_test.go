package claude

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These are the fork's §7 keychain round-trip tests. Upstream's decoder tests
// live in credential_payload_test.go; both files once had that name.

func poolCredential() CredentialInfo {
	return CredentialInfo{
		AccessToken:      "sk-ant-oat01-access",
		RefreshToken:     "sk-ant-ort01-refresh",
		SubscriptionType: "max",
		ExpiresAt:        1785900000000,
	}
}

// PATCHES §7: `security` prints a Keychain item of several lines as hex, and
// this store's own indented file form once landed there. Every account was then
// unreadable. The fake Keychain prints as the real one does.
func TestMultiLinePayloadWrittenThroughSeamRoundTrips(t *testing.T) {
	kc := newFakeKeychain()
	swapKeychain(t, kc)
	want := poolCredential()
	body, err := credentialPayload(want)
	if err != nil {
		t.Fatal(err)
	}
	store := Store{Dir: t.TempDir()}
	instancePath := filepath.Join(store.Dir, "claude", "work")
	if err := kc.write(t.Context(), wantKeychainService(instancePath), currentUsername(t), body); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ReadCredential(t.Context(), instancePath); err != nil || got == nil || !got.Equal(want) {
		t.Fatalf("read %+v (%v), want %+v", got, err, want)
	}
}

// A setup token's scopes are what make Claude Code treat a refresh-less
// credential as logged in, so the compact keychain form must carry them too.
func TestCompactKeychainPayloadKeepsSetupTokenScopes(t *testing.T) {
	want := SetupTokenCredential("sk-ant-oat01-"+strings.Repeat("x", 40), time.UnixMilli(1785900000000))
	body, err := compactCredentialPayload(want)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"scopes":["user:inference"]`) {
		t.Fatalf("compact payload dropped the setup-token scopes: %s", body)
	}
	got, err := parseCredentialPayload(body, "keychain")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !got.Equal(want) {
		t.Fatalf("parsed %+v, want %+v", got, want)
	}
}

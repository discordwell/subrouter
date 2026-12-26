package claude

import (
	"path/filepath"
	"testing"
)

func poolCredential() CredentialInfo {
	return CredentialInfo{
		AccessToken:      "sk-ant-oat01-access",
		RefreshToken:     "sk-ant-ort01-refresh",
		SubscriptionType: "max",
		ExpiresAt:        1785900000000,
	}
}

// PATCHES §7: `security` prints a Keychain item of several lines as hex. An older
// build wrote its items so, and every account was then unreadable. The fake
// Keychain prints as the real one does.
func TestAnItemOfSeveralLinesIsRead(t *testing.T) {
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

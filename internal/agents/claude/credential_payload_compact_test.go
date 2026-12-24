package claude

import (
	"bytes"
	"context"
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

// The PATCHES §7 hazard end to end: a multi-line payload that lands in the
// keychain -- this store's own indented file form did, before the compact
// write -- comes back hex-printed from `security find-generic-password -w`,
// and the read side must still recover the credential. The fake keychain
// emulates the hex printing, so this proves the write->read round trip through
// the seam instead of trusting each half separately.
func TestMultiLinePayloadWrittenThroughSeamRoundTrips(t *testing.T) {
	kc := newFakeKeychain()
	swapKeychain(t, kc)
	want := poolCredential()
	body, err := credentialPayload(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.ContainsRune(body, '\n') {
		t.Fatal("test payload is not multi-line; the round trip would prove nothing")
	}

	store := Store{Dir: t.TempDir()}
	instancePath := filepath.Join(store.Dir, "claude", "work")
	account := currentUsername(t)
	// The seed is addressed via the independently computed service name, so
	// the store's read below only finds it if readCredential resolves the
	// same shared-with-Claude-Code item -- not whatever a drifted
	// keychainService would name.
	if err := kc.write(context.Background(), wantKeychainService(instancePath), account, body); err != nil {
		t.Fatal(err)
	}
	// Sanity: the fake hands the payload back hex-printed, like security does.
	raw, ok, err := kc.read(context.Background(), wantKeychainService(instancePath), account)
	if err != nil || !ok {
		t.Fatalf("fake keychain lost the payload: found=%v err=%v", ok, err)
	}
	if bytes.Contains(raw, []byte("claudeAiOauth")) {
		t.Fatalf("fake printed the multi-line payload verbatim; security would not: %q", raw)
	}

	got, err := store.ReadCredential(t.Context(), instancePath)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !got.Equal(want) {
		t.Fatalf("read %+v, want %+v", got, want)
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

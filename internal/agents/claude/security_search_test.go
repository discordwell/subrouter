package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What macOS's own `security` says when the Keychain was never searched, which it does in a shell whose login session has ended
// (measured 2026-09-30, PATCHES §47), and when it was searched and has no such item. Both end with 44. Read as one, each account
// had "no access token" and each deletion had worked.
func TestWhatSecuritySaysOfAnItem(t *testing.T) {
	const missing = `echo "SecKeychainSearchCopyNext: The specified item could not be found in the keychain." >&2
exit 44`
	kc, ctx := securityKeychain{}, context.Background()
	for name, c := range map[string]struct {
		script         string
		read, deletion error // nil for an answer
	}{
		"it searched and found nothing": {missing, nil, nil},
		"it could not search": {`echo "SecKeychainSearchCreateFromAttributes: One or more parameters passed to a function were not valid." >&2
` + missing, errSecurityReadNotRun, ErrCredentialUnchecked},
	} {
		securityShim(t, c.script)
		answerBeforeTheClock(t)
		if body, found, err := kc.read(ctx, "svc", "acct"); found || len(body) != 0 || !errors.Is(err, c.read) || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: read %q, found %v (%v), want nothing and %v", name, body, found, err, c.read)
		}
		if err := kc.delete(ctx, "svc", "acct"); !errors.Is(err, c.deletion) {
			t.Errorf("%s: deleted with %v, want %v", name, err, c.deletion)
		}
	}
	// A locked Keychain keeps the login, so the account is not removed yet.
	securityShim(t, `echo "security: unable to open the login keychain" >&2; exit 1`)
	if err := kc.delete(ctx, "svc", "acct"); err == nil {
		t.Error("a deletion that the Keychain refused was taken for done")
	}
	// The one look at the command itself.
	record := filepath.Join(t.TempDir(), "arguments")
	securityShim(t, `echo "$*" >> '`+record+`'; echo '{"stored":true}'`)
	body, found, err := kc.read(ctx, "svc", "acct")
	if err := errors.Join(err, kc.delete(ctx, "svc", "acct")); err != nil || !found || string(body) != `{"stored":true}`+"\n" {
		t.Errorf("read %q (%v), %v", body, found, err)
	}
	if got, _ := os.ReadFile(record); string(got) != "find-generic-password -s svc -a acct -w\ndelete-generic-password -s svc -a acct\n" {
		t.Errorf("security was run with\n%s", got)
	}
}

// `security` prints an item of several lines as hex. An older build wrote its items so, and every account was then unreadable
// (PATCHES §7). The fake Keychain prints as the real one does.
func TestAnItemOfSeveralLinesIsRead(t *testing.T) {
	kc := newFakeKeychain()
	swapKeychain(t, kc)
	want := CredentialInfo{AccessToken: "sk-ant-oat01-access", RefreshToken: "sk-ant-ort01-refresh", SubscriptionType: "max", ExpiresAt: time.Now().UnixMilli()}
	body, err := credentialPayload(want)
	if err != nil {
		t.Fatal(err)
	}
	store := Store{Dir: t.TempDir()}
	path := filepath.Join(store.Dir, "claude", "work")
	if err := kc.write(t.Context(), wantKeychainService(path), currentUsername(t), body); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ReadCredential(t.Context(), path); err != nil || got == nil || !got.Equal(want) {
		t.Errorf("read %+v (%v), want %+v", got, err, want)
	}
}

// No token gets into a log, not even the end of an older one that lies behind the login. The proxy knows such a login by the
// phrase "unreadable credential".
func TestATornLoginIsNamedWithoutItsTokens(t *testing.T) {
	const login = `{"claudeAiOauth":{"accessToken":"sk-ant-oat-secret","refreshToken":"sk-ant-ort-secret","expiresAt":1799999999999}}`
	for _, more := range []string{`xToken":"sk-ant-ort-leftover"}}`, "bplist00\x00\x01", " trailing text", "\xff\xfe"} {
		_, err := parseCredentialPayload([]byte(login+more), "keychain")
		if err == nil || !strings.Contains(err.Error(), "unreadable credential") || strings.Contains(err.Error(), "sk-ant") || strings.Contains(err.Error(), "leftover") {
			t.Errorf("a login with %q behind it: %v", more, err)
		}
	}
}

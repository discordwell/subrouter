package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The fakes cover what the store does with a Keychain. This is the one place
// that sees the command itself: its arguments, -U to replace an item, -w to
// print one.
func TestSecurityKeychainDrivesSecurityCLI(t *testing.T) {
	record := filepath.Join(t.TempDir(), "arguments")
	securityShim(t, `echo "$*" >> '`+record+`'; echo '{"stored":true}'`)
	answerBeforeTheClock(t)
	kc, ctx := securityKeychain{}, context.Background()
	wrote := kc.write(ctx, "svc", "acct", []byte(`{"written":true}`))
	body, found, read := kc.read(ctx, "svc", "acct")
	if err := errors.Join(wrote, read, kc.delete(ctx, "svc", "acct")); err != nil || !found || string(body) != `{"stored":true}`+"\n" {
		t.Fatalf("read %q (%v), %v", body, found, err)
	}
	const want = `add-generic-password -U -s svc -a acct -w {"written":true}
find-generic-password -s svc -a acct -w
delete-generic-password -s svc -a acct
`
	if got, err := os.ReadFile(record); string(got) != want {
		t.Fatalf("security was run with\n%swant\n%s(%v)", got, want, err)
	}
}

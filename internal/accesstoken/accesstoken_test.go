package accesstoken

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var testNow = time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)

// testStore is the file as `subrouter token` writes it and as a running daemon reads it, on one clock.
func testStore(t *testing.T) (Store, *Checker, *time.Time) {
	t.Helper()
	clock := testNow
	now := func() time.Time { return clock }
	path := PathIn(t.TempDir())
	checker := NewChecker(path, nil)
	checker.now = now
	return Store{Path: path, Now: now}, checker, &clock
}

func mint(t *testing.T, store Store, name string, role Role, lasts time.Duration) string {
	t.Helper()
	secret, _, err := store.Mint(name, role, testNow.Add(lasts))
	if err != nil {
		t.Fatalf("mint %s: %v", name, err)
	}
	return secret
}

func expect(t *testing.T, checker *Checker, when, secret string, want Verdict, name string) {
	t.Helper()
	if got := checker.Check(secret); got.Verdict != want || got.Token.Name != name {
		t.Errorf("%s: %s of %q, want %s of %q", when, got.Verdict, got.Token.Name, want, name)
	}
}

// replace puts another text into the file as every writer does, by a new file and a rename. It keeps the time, and the
// size where the words are as long, so that only the file's identity tells a daemon to read it again.
func replace(t *testing.T, store Store, old, new string) {
	t.Helper()
	info, err := os.Stat(store.Path)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(store.Path)
	next := strings.Replace(string(body), old, new, 1)
	if next == string(body) {
		t.Fatalf("no %s in %s", old, body)
	}
	if err := os.WriteFile(store.Path+".next", []byte(next), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(store.Path+".next", info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(store.Path+".next", store.Path); err != nil {
		t.Fatal(err)
	}
}

// Whoever reads the file, a backup of it say, has no token.
func TestATokenIsCheckedByItsHashAndNeverStored(t *testing.T) {
	store, checker, _ := testStore(t)
	alice := mint(t, store, "alice", RoleMembership, time.Hour)
	body, _ := os.ReadFile(store.Path)
	if strings.Contains(string(body), alice[len(Prefix):]) {
		t.Errorf("the token is in the file:\n%s", body)
	}
	if info, err := os.Stat(store.Path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the file is open to others: %v (%v)", info, err)
	}
	expect(t, checker, "the token", alice, VerdictValid, "alice")
	for _, other := range []string{Prefix + strings.Repeat("0", 2*secretBytes), alice[:len(alice)-1], alice[len(Prefix):], ""} {
		expect(t, checker, other, other, VerdictUnknown, "")
	}
}

// A daemon that has read the file refuses a token from the moment it is revoked or over, with no restart, and nobody
// else's. The name can then be given again, and the old token stays shut.
func TestATokenEndsForARunningDaemon(t *testing.T) {
	store, checker, clock := testStore(t)
	alice, bob := mint(t, store, "alice", RoleMembership, time.Hour), mint(t, store, "bob", RoleAdmin, 2*time.Hour)
	expect(t, checker, "before", alice, VerdictValid, "alice")
	if _, err := store.Revoke("alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Revoke("alicia"); err == nil {
		t.Error("a name that nobody has was revoked, so whoever mistypes one believes that the token is shut")
	}
	expect(t, checker, "revoked", alice, VerdictRevoked, "alice")
	expect(t, checker, "beside a revoked one", bob, VerdictValid, "bob")
	again := mint(t, store, "alice", RoleMembership, time.Hour)
	expect(t, checker, "given again", again, VerdictValid, "alice")
	expect(t, checker, "revoked, and its name given again", alice, VerdictRevoked, "alice")

	*clock = testNow.Add(time.Hour)
	expect(t, checker, "at its end", again, VerdictExpired, "alice")
	mint(t, store, "alice", RoleMembership, 2*time.Hour)
	if all, err := store.List(); err != nil || len(all) != 4 {
		t.Errorf("the list has %d tokens (%v), want all that there were", len(all), err)
	}
}

// A file that can't be read, or that a newer build wrote in a way of its own, opens to nobody, whatever it said before.
// Once it is mended it counts again, with no restart.
func TestAFileThatCannotBeReadOpensToNobody(t *testing.T) {
	store, checker, _ := testStore(t)
	alice := mint(t, store, "alice", RoleAdmin, time.Hour)
	expect(t, checker, "before", alice, VerdictValid, "alice")
	for good, bad := range map[string]string{`"tokens": [`: `"tokens": {`, `"version": 1`: `"version": 2`} {
		replace(t, store, good, bad)
		expect(t, checker, bad, alice, VerdictUnreadable, "")
		replace(t, store, bad, good)
		expect(t, checker, "mended", alice, VerdictValid, "alice")
	}
}

// A row that this build does not know, such as a role of a newer one after a way back, shuts that token alone. It stays
// in the file, where it can still be revoked.
func TestARowThatNobodyKnowsShutsOneToken(t *testing.T) {
	store, checker, _ := testStore(t)
	alice, bob := mint(t, store, "alice", RoleAdmin, time.Hour), mint(t, store, "bob", RoleMembership, time.Hour)
	replace(t, store, `"role": "admin"`, `"role": "auditor"`)
	expect(t, checker, "a role of a newer build", alice, VerdictUnknown, "")
	expect(t, checker, "beside it", bob, VerdictValid, "bob")
	if counts, err := checker.Summary(); err != nil || counts.Active != 1 || counts.Unusable != 1 {
		t.Errorf("counted %+v (%v), want one of each", counts, err)
	}
	if _, err := store.Revoke("alice"); err != nil {
		t.Error(err)
	}
	mint(t, store, "carol", RoleMembership, time.Hour)
	if all, err := store.List(); err != nil || len(all) != 3 || all[0].Role != "auditor" || !all[0].Revoked || all[0].RevokedAt == nil {
		t.Errorf("the list is %+v (%v), want alice's row as it was, and revoked", all, err)
	}
	replace(t, store, `"name": "bob"`, `"name": "Bob"`)
	expect(t, checker, "a name that no token may have", bob, VerdictUnknown, "")
}

// The end of a token is a 401 that says nothing to its holder, so the log says it before: once a day while it is used.
func TestATokenThatEndsSoonIsNamedOnceADay(t *testing.T) {
	store, checker, clock := testStore(t)
	var logs strings.Builder
	checker.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	soon, later := mint(t, store, "soon", RoleMembership, ExpiryWarning), mint(t, store, "later", RoleMembership, 3*ExpiryWarning)
	for day := 1; day <= 2; day++ {
		for range 3 {
			checker.Check(soon)
			checker.Check(later)
		}
		if got := logs.String(); strings.Count(got, "caller=soon") != day || strings.Contains(got, "later") {
			t.Errorf("day %d:\n%s\nwant one line a day for the token that ends soon", day, got)
		}
		*clock = clock.Add(25 * time.Hour)
	}
	if counts, err := checker.Summary(); err != nil || len(counts.ExpiringSoon) != 1 {
		t.Errorf("at a start %+v (%v) is said, want one that ends soon", counts, err)
	}
}

// A name stands in the daemon's log beside those of callers without a token, so none may look like one of them. And a
// token in a folder that is not there would be one that no daemon reads.
func TestWhatIsNotMinted(t *testing.T) {
	store, _, _ := testStore(t)
	mint(t, store, "alice", RoleMembership, time.Hour)
	nowhere := Store{Path: PathIn(filepath.Join(t.TempDir(), "no-state")), Now: store.Now}
	for _, c := range []struct {
		store Store
		name  string
		role  Role
		lasts time.Duration
	}{
		{store, "alice", RoleAdmin, time.Hour}, {store, "static:proxy", RoleMembership, time.Hour}, {store, "loopback", RoleMembership, time.Hour},
		{store, "open", RoleMembership, time.Hour}, {store, "a b", RoleMembership, time.Hour}, {store, "", RoleMembership, time.Hour},
		{store, "bob", "owner", time.Hour}, {store, "bob", RoleMembership, 0}, {nowhere, "bob", RoleMembership, time.Hour},
	} {
		if _, _, err := c.store.Mint(c.name, c.role, testNow.Add(c.lasts)); err == nil {
			t.Errorf("a token %q with role %q for %s was made in %s", c.name, c.role, c.lasts, c.store.Path)
		}
	}
	if _, err := os.Stat(filepath.Dir(nowhere.Path)); !os.IsNotExist(err) {
		t.Errorf("the folder was made: %v", err)
	}
}

// Two people who make tokens at once lose none.
func TestTokensMadeAtOnceAreAllKept(t *testing.T) {
	store, checker, _ := testStore(t)
	secrets := make([]string, 16)
	var all sync.WaitGroup
	// They all wait for one that writes, and go on together.
	first, err := Lock(store.Path)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(50*time.Millisecond, func() { _ = first.Close() })
	for i := range secrets {
		all.Go(func() {
			secrets[i], _, _ = store.Mint("caller-"+string(rune('a'+i)), RoleMembership, testNow.Add(time.Hour))
		})
	}
	all.Wait()
	for i, secret := range secrets {
		expect(t, checker, "made at once", secret, VerdictValid, "caller-"+string(rune('a'+i)))
	}
}

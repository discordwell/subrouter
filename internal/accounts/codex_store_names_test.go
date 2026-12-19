package accounts

import (
	"errors"
	"testing"
	"time"
)

// A record's login email with its workspace, the name views print for one
// email's two workspaces (PATCHES §136), is a whole name of that record,
// short or whole. The short form two workspaces share is ambiguous; a
// fragment of either form names nothing.
func TestFindStoredByNameTakesTheLoginEmailWithItsWorkspace(t *testing.T) {
	store := nameStoreFixture(t)
	for name, want := range map[string]string{
		"owner@example.com (workspace ws-owner)":     "codex-owner-1111",
		"OWNER@example.com (Workspace WS-OWNER)":     "codex-owner-1111",
		"shared@example.com (workspace ws-shared-a)": "codex-owner-aaaa",
		"shared@example.com (workspace ws-shared-b)": "codex-owner-bbbb",
		"shared@example.com (workspace ws-shared)":   "",
		"owner@example.com (workspace ws-own)":       "",
		"owner@example.com (workspace":               "",
	} {
		found, ok, err := store.FindStoredByName(name)
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if got := map[bool]string{true: found.Email}[ok]; got != want {
			t.Errorf("FindStoredByName(%q) = %q, want %q", name, got, want)
		}
	}
	if _, ok, err := store.FindStoredByName("shared@example.com (workspace ws-share)"); ok || !errors.Is(err, ErrAmbiguousStoredName) {
		t.Fatalf("a short workspace two records share: ok=%v err=%v, want ErrAmbiguousStoredName", ok, err)
	}
}

// CodexRecordsNamed sets a stored key apart from the other names: a name
// that is one record's key and another's login email answers both, the key
// in byKey. FindStoredByName lets the key win, so the record keyed by that
// email keeps a name that selects it alone.
func TestCodexRecordsNamedSetsAStoredKeyApart(t *testing.T) {
	records := []StoredCodexAccount{
		storedOAuthAccount("alice@example.com", "legacy", time.Now().Add(time.Hour)),
		{Email: "codex-owner-2222", Auth: storedOAuthAccount("alice@example.com", "owner", time.Now().Add(time.Hour)).Auth},
	}
	byKey, byName := CodexRecordsNamed(records, "ALICE@example.com")
	if len(byKey) != 1 || byKey[0] != 0 || len(byName) != 1 || byName[0] != 1 {
		t.Fatalf("byKey = %v, byName = %v; want [0] and [1]", byKey, byName)
	}
	store := CodexStore{Dir: t.TempDir()}
	for _, record := range records {
		if err := store.SaveStored(record); err != nil {
			t.Fatal(err)
		}
	}
	if found, ok, err := store.FindStoredByName("alice@example.com"); err != nil || !ok || found.Email != "alice@example.com" {
		t.Fatalf("FindStoredByName(alice@example.com) = %q ok=%v err=%v, want the record keyed by it", found.Email, ok, err)
	}
}

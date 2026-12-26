package fsutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The login file of a container can be a mount, which nothing can be renamed
// onto. Each renewed login then lies beside it, behind the one before, and the
// last one is the login: every other refresh token in the row is spent.
func TestTheLastLoginOfARowIsTheLogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "login")
	// A login is a word here, and a room that nothing was written into is none.
	version := func(body []byte) string { return strings.TrimSpace(strings.Trim(string(body), "\x00")) }
	if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ follows, next string }{{"first", "second"}, {"second", "third"}, {"third", "fourth"}} {
		place, err := HoldSuccessor(path, step.follows)
		if err != nil {
			t.Fatal(err)
		}
		if err := place.Keep([]byte(step.next)); err != nil {
			t.Fatal(err)
		}
		place.Release()
		if body, _, err := Newest(path, version); err != nil || version(body) != step.next {
			t.Fatalf("after the renewal of %q the login is %q (%v), want %q", step.follows, body, err, step.next)
		}
	}
	if err := FinishReplace(path, version); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(path)
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*"))
	if version(body) != "fourth" || len(left) != 0 {
		t.Fatalf("the file holds %q and %v lies beside it", body, left)
	}
}

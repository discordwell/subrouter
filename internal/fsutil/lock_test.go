package fsutil

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestWhoGetsALockThatSomebodyHas(t *testing.T) {
	take := map[string]func(ctx context.Context, path string) (*Lock, error){
		"alone":   LockFile,
		"at once": func(_ context.Context, path string) (*Lock, error) { return TryLockFile(path) },
		"shared":  ShareLockFile,
	}
	for _, row := range []struct {
		held, asked string
		refused     error
	}{
		{held: "alone", asked: "alone", refused: context.DeadlineExceeded},
		{held: "alone", asked: "at once", refused: ErrLockHeld},
		{held: "alone", asked: "shared", refused: context.DeadlineExceeded},
		{held: "shared", asked: "alone", refused: context.DeadlineExceeded},
		{held: "shared", asked: "at once", refused: ErrLockHeld},
		{held: "shared", asked: "shared"},
	} {
		path := filepath.Join(t.TempDir(), "locks", "one")
		held, err := take[row.held](t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		soon, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		second, err := take[row.asked](soon, path)
		cancel()
		if !errors.Is(err, row.refused) {
			t.Errorf("%s while it is held %s: %v, want %v", row.asked, row.held, err, row.refused)
		}
		if err := held.Close(); err != nil {
			t.Fatal(err)
		}
		if second == nil {
			if second, err = take[row.asked](t.Context(), path); err != nil {
				t.Fatalf("%s after it was held %s: %v", row.asked, row.held, err)
			}
		}
		_ = second.Close()
	}
}

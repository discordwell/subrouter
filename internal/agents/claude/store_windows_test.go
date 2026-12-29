//go:build windows

package claude

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// Windows replaces no file that somebody reads, unless the reader allows it, and opens a long path only by another name.
func TestTheProfileListIsReadWhileItIsReplaced(t *testing.T) {
	store := Store{Dir: filepath.Join(t.TempDir(), strings.Repeat("segment", 20), strings.Repeat("segment", 20))}
	stop := make(chan struct{})
	defer close(stop)
	for range 8 {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					store.ListProfiles()
				}
			}
		}()
	}
	for i := range 100 {
		if _, err := store.CreateProfile(fmt.Sprintf("profile-%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(store.ListProfiles()); got != 100 {
		t.Errorf("%d profiles, want 100", got)
	}
}

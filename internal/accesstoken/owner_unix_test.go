//go:build !windows

package accesstoken

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// What a run as root makes in the state folder belongs to the folder's owner. A lock that stayed root's refused the
// daemon's user every later mint and revoke.
func TestWhatRootMakesBelongsToTheOwnerOfTheFolder(t *testing.T) {
	store, _, _ := testStore(t)
	info, err := os.Stat(filepath.Dir(store.Path))
	if err != nil {
		t.Fatal(err)
	}
	owner := int(info.Sys().(*syscall.Stat_t).Uid)
	if owner == 0 {
		t.Skip("the state dir is root's own; there is no other owner to hand files to")
	}
	var mu sync.Mutex
	given := map[string]int{}
	fsutil.ActAsRootForTest(t, func(name string, uid int) {
		mu.Lock()
		defer mu.Unlock()
		name, _, _ = strings.Cut(filepath.Base(name), ".tmp-")
		given[strings.TrimPrefix(name, ".")] = uid
	})
	mint(t, store, "alice", RoleMembership, time.Hour)
	for _, name := range []string{FileName, FileName + ".lock"} {
		if uid, ok := given[name]; !ok || uid != owner {
			t.Errorf("%s was given to nobody or to another than %d: %v", name, owner, given)
		}
	}
}

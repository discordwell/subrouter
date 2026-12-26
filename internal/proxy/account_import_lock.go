package proxy

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
)

func accountImportLockPath(storeDir string) string {
	return filepath.Join(storeDir, ".account-import.lock")
}

func lockAccountImportTransaction(ctx context.Context, storeDir string) (*fsutil.Lock, error) {
	return fsutil.LockFile(ctx, accountImportLockPath(storeDir))
}

func lockMutexContext(ctx context.Context, mutex *sync.Mutex) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if mutex.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
}

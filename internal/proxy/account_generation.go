package proxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
)

const accountDiskGenerationFile = ".account-generation"

func accountDiskGenerationPath(storeDir string) string {
	return filepath.Join(storeDir, accountDiskGenerationFile)
}

// clearOldRemovals deletes what a removal by a build from before 2026-12-29 left when it was cut short: a login that was set aside
// to be deleted, and the journals of it. What is left of such an account is still on the page, where it can be removed.
func clearOldRemovals(store accounts.CodexStore, qwenRoot string) {
	journal := filepath.Join(store.StoreDir(), ".account-rollback-active")
	left := []string{journal}
	for _, dir := range []string{store.Dir, qwenRoot} {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".delete-staged") || strings.HasSuffix(entry.Name(), ".delete-journal.json") {
				left = append(left, filepath.Join(dir, entry.Name()))
			}
		}
	}
	for _, path := range left {
		if _, err := os.Lstat(path); err == nil {
			slog.Warn("an older build was cut short while it removed an account; if that one is still in sr status, remove it again", "deleted", filepath.Base(path), "error", os.RemoveAll(path))
		}
	}
}

func syncAccountStateDir(storeDir string) error {
	// Windows does not support syncing an opened directory through os.File.
	// Atomic rename/remove remains the established durability boundary there.
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(storeDir)
	if err != nil {
		return err
	}
	err = dir.Sync()
	return errors.Join(err, dir.Close())
}

func readAccountDiskGeneration(storeDir string) (string, error) {
	body, err := os.ReadFile(accountDiskGenerationPath(storeDir))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if fsutil.Refused(err) {
		// As good as any other value: it changes when the next account does.
		return "refused", nil
	}
	return string(body), err
}

// advanceAccountDiskGeneration publishes one completed disk mutation to every
// overlapping supervisor worker. Callers hold the cross-process import lock,
// so truncation cannot expose a partial generation to another reload.
func advanceAccountDiskGeneration(storeDir string) error {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return fmt.Errorf("generate account state generation: %w", err)
	}
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		return err
	}
	if err := fsutil.ReplaceFile(accountDiskGenerationPath(storeDir), []byte(hex.EncodeToString(value)), 0o600); err != nil {
		return err
	}
	return syncAccountStateDir(storeDir)
}

func (r *AccountRef) advanceDiskGeneration() error {
	publish := advanceAccountDiskGeneration
	if r.publishGenerationForTest != nil {
		publish = r.publishGenerationForTest
	}
	return publish(r.store.StoreDir())
}

// PublishAccountDiskMutation serializes a local CLI credential mutation with
// HTTP account imports. It publishes the new generation before invoking the
// mutation while still holding the same cross-process lock workers acquire to
// reload. A worker that observes the marker therefore waits until the mutation
// commits before reading credentials. Publication failure happens before any
// credential change; an unchanged or failed mutation may cause a harmless
// extra reload but can never leave committed credentials unpublished.
func PublishAccountDiskMutation(ctx context.Context, storeDir string, mutate func() (bool, error)) (err error) {
	return publishAccountDiskMutation(ctx, conventionalAccountStore(storeDir), advanceAccountDiskGeneration, mutate)
}

// WithAccountDiskMutationPublication holds the cross-process account
// transaction while mutate performs its own final freshness check. mutate must
// call publish immediately before the first durable credential mutation. This
// shape is for refreshers whose provider-specific lock must stay held across
// that final check, publication, and rotation; a no-op refresh never calls
// publish and therefore never advances the generation.
func WithAccountDiskMutationPublication(
	ctx context.Context,
	storeDir string,
	mutate func(publish func() error) error,
) error {
	return withAccountDiskMutationPublication(ctx, conventionalAccountStore(storeDir), advanceAccountDiskGeneration, mutate)
}

func withAccountDiskMutationPublication(
	ctx context.Context,
	accountStore accounts.CodexStore,
	publishGeneration func(string) error,
	mutate func(publish func() error) error,
) error {
	storeDir := accountStore.StoreDir()
	return withAccountDiskTransaction(ctx, accountStore, func() error {
		published := false
		publish := func() error {
			if published {
				return nil
			}
			if err := publishGeneration(storeDir); err != nil {
				return err
			}
			published = true
			return nil
		}
		return mutate(publish)
	})
}

func publishAccountDiskMutation(
	ctx context.Context,
	accountStore accounts.CodexStore,
	publish func(string) error,
	mutate func() (bool, error),
) (err error) {
	storeDir := accountStore.StoreDir()
	return withAccountDiskTransaction(ctx, accountStore, func() error {
		if err := publish(storeDir); err != nil {
			return err
		}
		committed, err := mutate()
		if committed && errors.Is(err, agentclaude.ErrProfileRegistryWriteCommitted) {
			return nil
		}
		return err
	})
}

func conventionalAccountStore(storeDir string) accounts.CodexStore {
	return accounts.CodexStore{Dir: filepath.Join(storeDir, "accounts")}
}

func withAccountDiskTransaction(ctx context.Context, accountStore accounts.CodexStore, mutate func() error) (err error) {
	storeDir := accountStore.StoreDir()
	lock, err := lockAccountImportTransaction(ctx, storeDir)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := lock.Close(); err == nil {
			err = closeErr
		}
	}()
	return mutate()
}

func (r *AccountRef) reloadIfDiskGenerationChanged(ctx context.Context) (reloaded bool, generation uint64, err error) {
	if r == nil {
		return false, 0, nil
	}
	diskGeneration, err := readAccountDiskGeneration(r.store.StoreDir())
	if err != nil {
		return false, 0, err
	}
	r.mu.RLock()
	unchanged := diskGeneration == r.diskGeneration
	generation = r.accountGeneration
	r.mu.RUnlock()
	if unchanged {
		return false, generation, nil
	}

	// The generation is published before a credential mutation so a crash
	// can never strand committed state. While that transaction is still in
	// flight, in this process or another, keep serving the last complete
	// snapshot and retry on the next account lookup instead of stalling every
	// request behind an OAuth token exchange: an import waits for one of the
	// login that it replaces (2026-12-25).
	if !r.installMu.TryLock() {
		return false, generation, nil
	}
	defer r.installMu.Unlock()
	lock, err := fsutil.TryLockFile(accountImportLockPath(r.store.StoreDir()))
	if errors.Is(err, fsutil.ErrLockHeld) {
		return false, generation, nil
	}
	if err != nil {
		return false, generation, err
	}
	defer func() {
		if closeErr := lock.Close(); err == nil {
			err = closeErr
		}
	}()
	diskGeneration, err = readAccountDiskGeneration(r.store.StoreDir())
	if err != nil {
		return false, generation, err
	}
	r.mu.RLock()
	unchanged = diskGeneration == r.diskGeneration
	generation = r.accountGeneration
	r.mu.RUnlock()
	if unchanged {
		return false, generation, nil
	}
	_, generation, err = r.ReloadSnapshot()
	if err != nil {
		return false, generation, err
	}
	return true, generation, nil
}

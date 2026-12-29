package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// A batch is accounts that somebody moves here together, all or none (/_subrouter/accounts/migration/). Each is a record like others that
// names its batch, and no list has it until the batch's marker is there. The files are as upstream's program writes them, so a batch that
// is under way there goes on here. The caller holds the lock of whoever changes accounts.

func (s CodexStore) batchMarker(batch string) string {
	return filepath.Join(s.Dir, ".migration-batches", batch+".active.json")
}

func (s CodexStore) batchActive(batch string) bool {
	_, err := os.Stat(s.batchMarker(batch))
	return err == nil
}

// waits reports a record whose batch is not active yet.
func (s CodexStore) waits(account StoredCodexAccount) bool {
	return account.Batch != "" && (ValidateBatch(account.Batch) != nil || !s.batchActive(account.Batch))
}

// ValidateBatch refuses a name that is no file name.
func ValidateBatch(batch string) error {
	odd := func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.", r))
	}
	if batch == "" || len(batch) > 160 || strings.ContainsFunc(batch, odd) {
		return errors.New("migration id is invalid")
	}
	return nil
}

func (s CodexStore) batchOf(batch string) (records []StoredCodexAccount, err error) {
	if err := ValidateBatch(batch); err != nil {
		return nil, err
	}
	all, _, err := s.readAll()
	return slices.DeleteFunc(all, func(account StoredCodexAccount) bool { return account.Batch != batch }), err
}

// StageBatch stores the accounts where nobody uses them yet, in place of what the batch had before.
func (s CodexStore) StageBatch(batch string, accounts []StoredCodexAccount) error {
	before, err := s.batchOf(batch)
	if err != nil {
		return err
	}
	if s.batchActive(batch) {
		return errors.New("the migration is active already")
	}
	names := map[string]bool{}
	for _, account := range accounts {
		name := strings.ToLower(strings.TrimSpace(account.Email))
		if names[name] {
			return fmt.Errorf("account %q comes twice", account.Email)
		}
		names[name] = true
		if there, found, err := s.findStoredExact(account.Email); err != nil || found && there.Batch != batch {
			return errors.Join(fmt.Errorf("account %q is there already", account.Email), err)
		}
	}
	for _, account := range accounts {
		account.Batch = batch
		if err := s.SaveStored(account); err != nil {
			return err
		}
	}
	return s.removeEach(slices.DeleteFunc(before, func(account StoredCodexAccount) bool { return names[strings.ToLower(strings.TrimSpace(account.Email))] }))
}

// ActivateBatch has all of the batch count at once, if it is exactly these accounts.
func (s CodexStore) ActivateBatch(batch string, ids []string) error {
	records, err := s.batchOf(batch)
	if err != nil {
		return err
	}
	var has, wanted []string
	for _, record := range records {
		has = append(has, record.Email)
	}
	for _, id := range ids {
		wanted = append(wanted, strings.TrimSpace(id))
	}
	slices.Sort(has)
	slices.Sort(wanted)
	if !slices.Equal(has, wanted) {
		return errors.New("the migration has other accounts than those")
	}
	body, err := json.Marshal(map[string][]string{"accountIds": wanted})
	if err != nil {
		return err
	}
	return errors.Join(os.MkdirAll(filepath.Dir(s.batchMarker(batch)), 0o700), fsutil.WriteFileAtomic(s.batchMarker(batch), append(body, '\n'), 0o600))
}

// RollbackBatch takes the batch out again, active or not. With nothing left of it there is nothing to do.
func (s CodexStore) RollbackBatch(batch string) error {
	records, err := s.batchOf(batch)
	if err != nil {
		return err
	}
	if err := os.Remove(s.batchMarker(batch)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.removeEach(records)
}

func (s CodexStore) removeEach(records []StoredCodexAccount) error {
	for _, record := range records {
		if _, _, err := s.RemoveStoredKey(record.Email); err != nil {
			return err
		}
	}
	return nil
}

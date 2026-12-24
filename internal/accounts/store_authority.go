//go:build !windows

package accounts

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// StoreAuthorityChallengeHeader is how the relay of a launcher from before control.sock asks the daemon, on each connection, to
// prove that it serves this machine's account store. `sr codex` and `sr claude` of a build before 2026-12-25 have such a relay for
// as long as their agent runs, and without the proof it answers every turn with 502.
//
// This file and its line in the health body go when none of them runs any more: not before 2027-01-25, and with nothing left in
// `pgrep -fl 'subrouter|sr (codex|claude)'` that was started before the update.
const StoreAuthorityChallengeHeader = "X-Subrouter-Store-Challenge"

// StoreAuthorityProof is the name of the account store at path and the proof that this process can read the store's key. The
// daemon that such a launcher found made the key, so a store without one has no such launcher, and none is made here.
func StoreAuthorityProof(path, challenge string) (id, proof string, err error) {
	asked, err := hex.DecodeString(challenge)
	if err != nil || len(asked) != 32 {
		return "", "", errors.New("invalid account-store challenge")
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", "", err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return "", "", err
	}
	key, err := readStoreAuthorityKey(filepath.Join(filepath.Dir(path), ".store-authority-key"))
	if err != nil {
		return "", "", err
	}
	name := sha256.Sum256([]byte("subrouter-account-store-v1\x00" + path))
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(asked)
	return hex.EncodeToString(name[:]), hex.EncodeToString(mac.Sum(nil)), nil
}

func readStoreAuthorityKey(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Geteuid() || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("the account store's key is no private file of this user")
	}
	key, err := io.ReadAll(io.LimitReader(file, 33))
	if err == nil && len(key) != sha256.Size {
		err = errors.New("the account store's key has another length")
	}
	return key, err
}

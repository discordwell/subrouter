package accounts

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type rawCodexStoredAccount struct {
	Auth json.RawMessage `json:"auth"`
}

func DefaultCodexAuthPath() string {
	if codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexHome != "" {
		return filepath.Join(codexHome, "auth.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".codex", "auth.json")
	}
	return filepath.Join(home, ".codex", "auth.json")
}

// SwitchActiveStored writes the latest stored credential to Codex and returns
// the exact stored account that was activated. Callers that mirror the active
// credential to compatible clients must use this returned snapshot rather than
// one read before SwitchActiveStored acquired the account lock.
//
// demoted reports that exporting the record changed its provenance from one a
// serving daemon accepts (an isolated login or a server attestation) to the
// interactive import it refuses, so the caller can say what the switch cost.
func (s CodexStore) SwitchActiveStored(accountID string) (activated StoredCodexAccount, demoted bool, err error) {
	stored, ok, err := s.FindStored(accountID)
	if err != nil {
		return StoredCodexAccount{}, false, err
	}
	if !ok {
		return StoredCodexAccount{}, false, fmt.Errorf("account %q not found", accountID)
	}
	lock, err := s.lockStoredAccount(stored.Email)
	if err != nil {
		return StoredCodexAccount{}, false, err
	}
	defer lock.Close()
	stored, ok, err = s.findStoredExact(stored.Email)
	if err != nil {
		return StoredCodexAccount{}, false, err
	}
	if !ok {
		return StoredCodexAccount{}, false, fmt.Errorf("account %q not found", accountID)
	}
	_, usable := stored.toAccount(stored.SourcePath(s))
	if !usable {
		return StoredCodexAccount{}, false, fmt.Errorf("account %q is not usable", accountID)
	}
	if err := refuseForeignClaim(stored); err != nil {
		return StoredCodexAccount{}, false, err
	}
	rawAuth, err := readRawAuth(stored.SourcePath(s))
	if err != nil {
		return StoredCodexAccount{}, false, err
	}

	previous := stored
	downgraded := !stored.IsAPIKey() &&
		(stored.OAuthCredentialOrigin == CodexOAuthOriginIsolatedServerLogin ||
			stored.OAuthCredentialOrigin == CodexOAuthOriginServerAttested)
	if downgraded {
		stored.OAuthCredentialOrigin = CodexOAuthOriginInteractiveImport
		appendCodexAuthBreadcrumb(
			context.Background(), s, &stored,
			"credential_exported_to_active", "account_manager", false,
			&previous, &stored, nil, nil,
		)
		if err := s.saveStoredUnlocked(stored); err != nil {
			return StoredCodexAccount{}, false, err
		}
	}
	if err := writeCodexActiveAuthLocked(DefaultCodexAuthPath(), rawAuth); err != nil {
		if downgraded {
			if rollbackErr := s.saveStoredUnlocked(previous); rollbackErr != nil {
				return StoredCodexAccount{}, false, errors.Join(err, fmt.Errorf("restore isolated credential provenance: %w", rollbackErr))
			}
		}
		return StoredCodexAccount{}, false, err
	}
	return stored, downgraded, nil
}

func readRawAuth(path string) (json.RawMessage, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var stored rawCodexStoredAccount
	if err := json.Unmarshal(body, &stored); err != nil {
		return nil, err
	}
	if len(stored.Auth) == 0 {
		return nil, fmt.Errorf("%s has no auth", path)
	}
	return stored.Auth, nil
}

// activeCodexAuthWriteMu is the in-process half of the active-auth write lock.
var activeCodexAuthWriteMu sync.Mutex

// activeCodexAuthWriteWaiting is a test seam: it runs when a writer finds the
// in-process write lock held and is about to wait for it.
var activeCodexAuthWriteWaiting func()

func activeCodexAuthWriteLockPath() string {
	return DefaultCodexAuthPath() + ".write.lock"
}

// lockActiveCodexAuthWrite serializes every write of ~/.codex/auth.json this
// binary makes -- SwitchActiveStored, WriteActiveCodexAuth, and the
// read-compare-write that mirrors a refreshed credential into it -- within this
// process and across processes. Without it, an `sr` refresh of account A that
// read auth.json before a concurrent `sr` switch to B wrote A's tokens over B.
//
// It is deliberately not ActiveCodexAuthLock: that lock serializes interactive
// `sr add`/login flows and is held across a browser OAuth that can take
// minutes, which must not stall a refresh holding an account lock.
//
// Lock order: a per-account lock (lockStoredAccount) may be held while taking
// this lock, never the reverse. This lock is a leaf: nothing else is acquired
// while it is held, so it cannot take part in an inversion.
//
// The daemon never takes it: serving stores run with DisableActiveAuthSync
// and never write auth.json (PATCHES section 23, owner decision 1).
func lockActiveCodexAuthWrite() (func() error, error) {
	if !activeCodexAuthWriteMu.TryLock() {
		if hook := activeCodexAuthWriteWaiting; hook != nil {
			hook()
		}
		activeCodexAuthWriteMu.Lock()
	}
	lock, err := lockActiveCodexAuthWriteFile()
	if err != nil {
		activeCodexAuthWriteMu.Unlock()
		return nil, err
	}
	return func() error {
		defer activeCodexAuthWriteMu.Unlock()
		return lock.Close()
	}, nil
}

func writeCodexActiveAuthLocked(path string, rawAuth json.RawMessage) error {
	unlock, err := lockActiveCodexAuthWrite()
	if err != nil {
		return err
	}
	defer unlock()
	return writeCodexActiveAuth(path, rawAuth)
}

// writeCodexActiveAuth replaces auth.json atomically: the current file is
// copied to auth.json.bak, then the new content is written and fsynced to a
// unique temp file in the same directory and renamed over auth.json, and the
// directory is fsynced (writeFileAtomic). auth.json is never absent, and a
// failed write leaves the previous file in place. It used to rename auth.json
// to .bak first and then write a fixed auth.json.tmp without fsync: a Codex
// reading in between found no login, and a failed temp write left none at all.
// Callers hold lockActiveCodexAuthWrite.
func writeCodexActiveAuth(path string, rawAuth json.RawMessage) error {
	var auth CodexAuthFile
	if err := json.Unmarshal(rawAuth, &auth); err != nil {
		return err
	}
	payload := rawAuth
	if auth.AuthMode == "apikey" || auth.OpenAIAPIKey != "" {
		apiKeyPayload := map[string]string{
			"auth_mode":      "apikey",
			"OPENAI_API_KEY": auth.OpenAIAPIKey,
		}
		body, err := json.Marshal(apiKeyPayload)
		if err != nil {
			return err
		}
		payload = body
	}

	var formatted bytes.Buffer
	if err := json.Indent(&formatted, payload, "", "  "); err != nil {
		return err
	}
	formatted.WriteByte('\n')

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if previous, err := os.ReadFile(path); err == nil {
		if err := writeFileAtomic(path+".bak", previous, 0o600); err != nil {
			return fmt.Errorf("back up %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeFileAtomic(path, formatted.Bytes(), 0o600)
}

// GiveKeyToOthers writes an API key where OpenCode and pi read theirs, beside what else stands there, and says where. One that has no
// folder on this machine gets none, and one with an OpenAI login of its own keeps that. It never writes a login: a refresh token works
// once, so it has one place.
func (a StoredCodexAccount) GiveKeyToOthers() (given []string, err error) {
	home, _ := os.UserHomeDir()
	for _, to := range []struct{ name, kind, folder string }{
		{"OpenCode", "api", filepath.Join(cmp.Or(os.Getenv("XDG_DATA_HOME"), filepath.Join(home, ".local", "share")), "opencode")},
		{"pi", "api_key", cmp.Or(os.Getenv("PI_CODING_AGENT_DIR"), filepath.Join(home, ".pi", "agent"))},
	} {
		if info, gone := os.Stat(to.folder); a.Auth.OpenAIAPIKey == "" || gone != nil || !info.IsDir() {
			continue
		}
		file, all := filepath.Join(to.folder, "auth.json"), map[string]json.RawMessage{}
		var own struct{ Type string }
		body, wrong := os.ReadFile(file)
		if errors.Is(wrong, os.ErrNotExist) {
			wrong = nil
		} else if wrong == nil {
			wrong = json.Unmarshal(body, &all)
		}
		if all == nil { // the file says null
			all = map[string]json.RawMessage{}
		}
		if _ = json.Unmarshal(all["openai"], &own); wrong == nil && own.Type != "oauth" {
			all["openai"], _ = json.Marshal(map[string]string{"type": to.kind, "key": a.Auth.OpenAIAPIKey})
			body, _ = json.MarshalIndent(all, "", "  ")
			if wrong = writeFileAtomic(file, append(body, '\n'), 0o600); wrong == nil {
				given = append(given, to.name+" auth: "+file)
			}
		}
		if wrong != nil {
			err = errors.Join(err, fmt.Errorf("%s did not get the key: %s: %w", to.name, file, wrong))
		}
	}
	return given, err
}

package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/discordwell/subrouter/internal/accesstoken"
)

const maxSecretFileBytes = 64 << 10

func secretFromEnvironment(valueName, fileName string) (string, error) {
	direct := strings.TrimSpace(os.Getenv(valueName))
	path := strings.TrimSpace(os.Getenv(fileName))
	if direct != "" && path != "" {
		return "", fmt.Errorf("%s and %s cannot both be set", valueName, fileName)
	}
	if path == "" {
		return direct, nil
	}
	return readSecretFile(path, fileName)
}

// readSecretFile applies the rules a secret file has to satisfy for the daemon
// to start: readable, within maxSecretFileBytes, and non-empty once trimmed.
//
// It is shared with the installers on purpose. An installer that checked a
// token file its own way could accept a file the daemon then rejects, which
// under launchd's KeepAlive is not a single clear failure but an endless
// restart loop. Two gates answering one question from separate code is the
// shape of the tokenless-remote-admin bug; one reader is the fix.
func readSecretFile(path, label string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", label, err)
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", label, err)
	}
	if len(body) > maxSecretFileBytes {
		return "", fmt.Errorf("read %s: secret exceeds %d bytes", label, maxSecretFileBytes)
	}
	secret := strings.TrimSpace(string(body))
	if secret == "" {
		return "", fmt.Errorf("read %s: secret is empty", label)
	}
	return secret, nil
}

func secretValue(explicit, valueName, fileName string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	return secretFromEnvironment(valueName, fileName)
}

func shadowHealthKeyFromEnvironment() ([]byte, error) {
	const fileName = "SUBROUTER_SHADOW_HEALTH_KEY_FILE"
	path := strings.TrimSpace(os.Getenv(fileName))
	if path == "" {
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", fileName, err)
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", fileName, err)
	}
	if len(body) > maxSecretFileBytes {
		return nil, fmt.Errorf("read %s: key exceeds %d bytes", fileName, maxSecretFileBytes)
	}
	value := strings.TrimSpace(string(body))
	key, err := hex.DecodeString(value)
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("read %s: key must be exactly 32 bytes encoded as hexadecimal", fileName)
	}
	return key, nil
}

// readSecrets reads the key of the shadow rehearsal, and the two shared tokens of a server of tenants. On every other daemon each
// administrator has a token of their own (access-tokens.json).
func (w *worker) readSecrets() (err error) {
	if w.shadowHealthKey, err = shadowHealthKeyFromEnvironment(); err != nil {
		return err
	}
	if !*w.multiTenant {
		if *w.adminToken+*w.accountImportToken != "" && !accesstoken.NewChecker(accesstoken.PathIn(filepath.Dir(*w.sessionPath)), nil).EverHadAdmin() {
			// Without a word it would take each caller of its private address as its administrator (administrationIsOpen).
			return errors.New("--admin-token and --account-import-token open nothing any more, and no administrator has a token here. First: subrouter token mint <name> --role admin")
		}
		*w.adminToken, *w.accountImportToken = "", ""
		return nil
	}
	*w.adminToken, err = secretValue(*w.adminToken, "SUBROUTER_ADMIN_TOKEN", "SUBROUTER_ADMIN_TOKEN_FILE")
	if err != nil {
		return err
	}
	*w.accountImportToken, err = secretValue(*w.accountImportToken, "SUBROUTER_ACCOUNT_IMPORT_TOKEN", "SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE")
	if err != nil {
		return err
	}
	// No admin-token refusal on a non-loopback --addr (nor on an inherited
	// listener, inheritedListenerGuard). This fork used to refuse one at startup (PATCHES 12);
	// owner decision 8 (2026-09 merge, round 2) took upstream's tokenless admin
	// fallback in authorizeAdmin instead, and upstream starts such a bind. A
	// startup refusal would leave that fallback unreachable -- the daemon it
	// governs would never run -- so upstream's startup behaviour is taken with
	// it. What stays: a wide bind still needs a PROXY token (readProxyToken), the public
	// listener needs one too (publicListenerRefusal), and admin routes are never
	// mounted on the public listener (TestServeStartsTokenlessAdminOnAWideBind).
	return nil
}

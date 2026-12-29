package claude

import (
	"errors"
	"fmt"
	"io/fs"
)

// securityTool is the `security` that securityKeychain runs: macOS's own, by its
// path. By name it was whatever PATH found first, and a daemon whose PATH has no
// /usr/bin could start none, so each login that lay in the Keychain alone went
// unread until it counted as dead. A variable for tests.
var securityTool = "/usr/bin/security"

// securityStartFailure keeps a tool that could not be started from posing as a
// missing file: errors.Is would read that as "no credentials file", an answer.
func securityStartFailure(err error) error {
	if err != nil && errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s could not be started (%v)", securityTool, err)
	}
	return err
}

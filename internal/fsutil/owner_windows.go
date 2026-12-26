//go:build windows

package fsutil

import "os"

// MatchDirOwner is a no-op on Windows, where the file inherits the directory's
// ACL and there is no daemon-user split to preserve.
func MatchDirOwner(*os.File, string) error { return nil }

package proxy

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// The wake file (PATCHES §122) gives a peer a command that starts it when it
// does not answer: a box that stops itself when idle, whose URL then never
// answers. It lives beside the peers file rather than in it because a new
// peers-file field makes every build already deployed refuse the whole peers
// file (RemotePeersFile), so a rollback would arm no peer at all. An older
// build never reads this file, and loses only the wake.
//
//	{"version": 1, "peers": [{"name": "box", "command": ["/abs/tool", "up"]}]}
//
// Mode 0600 or tighter, as the peers file: whoever can write it chooses what
// the daemon runs.

// PeerWakeFileVersion is the only version this build reads. A file of
// another version is ignored whole, with a warning.
const PeerWakeFileVersion = 1

const (
	peerWakeFileMaxBytes = 64 << 10
	peerWakeMaxArgs      = 64
	peerWakeMaxArgBytes  = 4 << 10
)

type PeerWakeFile struct {
	Version int             `json:"version"`
	Peers   []PeerWakeEntry `json:"peers"`
}

// PeerWakeEntry is one peer's wake command, run as this argv with no shell.
type PeerWakeEntry struct {
	Name    string   `json:"name"`
	Command []string `json:"command"`
}

// PeerWakeFileFor is the wake file of the peers file at peersFile: its name
// with -wake before the extension, so peers.json has peers-wake.json beside
// it.
func PeerWakeFileFor(peersFile string) string {
	ext := filepath.Ext(peersFile)
	return strings.TrimSuffix(peersFile, ext) + "-wake" + ext
}

// ReadPeerWakeFile reads and checks the wake file at path: the private-file
// rule, strict JSON, version 1, names that could name a peer and are unique
// case-insensitively, and every command valid (ValidatePeerWakeCommand).
func ReadPeerWakeFile(path string) (PeerWakeFile, error) {
	body, err := readPrivateFile(path, "peer wake file", peerWakeFileMaxBytes)
	if err != nil {
		return PeerWakeFile{}, err
	}
	var file PeerWakeFile
	if err := decodeStrictJSON(body, &file, "peer wake file", "version, peers[].name, command"); err != nil {
		return PeerWakeFile{}, err
	}
	if file.Version != PeerWakeFileVersion {
		return PeerWakeFile{}, fmt.Errorf("peer wake file is version %d; this build reads version %d", file.Version, PeerWakeFileVersion)
	}
	seen := map[string]bool{}
	for i, entry := range file.Peers {
		if !RemotePeerNameValid(entry.Name) {
			return PeerWakeFile{}, fmt.Errorf("peer wake file entry %d: field name is missing or not [A-Za-z0-9._-]{1,64}", i)
		}
		if seen[strings.ToLower(entry.Name)] {
			return PeerWakeFile{}, fmt.Errorf("peer wake file entry %d (%s): field name duplicates an earlier entry", i, entry.Name)
		}
		seen[strings.ToLower(entry.Name)] = true
		if err := ValidatePeerWakeCommand(entry.Command); err != nil {
			return PeerWakeFile{}, fmt.Errorf("peer wake file entry %d (%s): field command %w", i, entry.Name, err)
		}
	}
	return file, nil
}

// ValidatePeerWakeCommand checks one wake command: an argv of at most 64
// arguments, each at most 4 KiB with no NUL, whose first is an absolute path,
// so the daemon's PATH never decides what runs.
func ValidatePeerWakeCommand(argv []string) error {
	if len(argv) == 0 {
		return errors.New("is empty")
	}
	if len(argv) > peerWakeMaxArgs {
		return fmt.Errorf("has %d arguments; at most %d", len(argv), peerWakeMaxArgs)
	}
	for _, arg := range argv {
		if len(arg) > peerWakeMaxArgBytes || strings.ContainsRune(arg, 0) {
			return fmt.Errorf("has an argument longer than %d bytes or holding a NUL", peerWakeMaxArgBytes)
		}
	}
	if !filepath.IsAbs(argv[0]) {
		return errors.New("must start with an absolute path")
	}
	return nil
}

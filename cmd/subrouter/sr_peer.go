package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// `sr peer` (PATCHES §121) writes the peers file the daemon reads, so a peer
// link no longer needs a hand-written file and an environment variable:
//
//	sr peer add <name> --url <url> --token-file <path|-> [--fingerprint <sha256>]
//	sr peer remove <name>
//	sr peer list
//
// The file is SUBROUTER_REMOTE_POOLS_FILE when the daemon's settings name one,
// else peers.json in the state folder serve uses, which serve reads when the
// variable is unset (daemonPeersFile). It is written whole, mode 0600, by
// rename. The token is read from a file or stdin, never from the command line,
// and is never printed. A running serve re-reads the file within a second
// (PATCHES §125), so no change needs a restart.

const peerTokenMaxBytes = 4 << 10

var peerFingerprintPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

const peerUsage = "usage: sr peer add <name> --url <url> --token-file <path|-> [--fingerprint <sha256>]\n" +
	"       sr peer remove <name>\n" +
	"       sr peer list"

func (r srRunner) peer(args []string) error {
	usage := errors.New(peerUsage)
	if len(args) == 0 {
		return usage
	}
	verb, rest := args[0], args[1:]
	flags := flag.NewFlagSet("peer "+verb, flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	switch verb {
	case "add":
		rawURL := flags.String("url", "", "the peer daemon's URL")
		tokenFile := flags.String("token-file", "", "a file holding the peer's token, or - for stdin")
		fingerprint := flags.String("fingerprint", "", "the SHA-256 pin of an https peer's self-signed certificate")
		name, err := parseFlagsOneName(flags, rest, usage)
		if err != nil {
			return err
		}
		entry, err := r.peerEntryFromFlags(name, *rawURL, *tokenFile, *fingerprint)
		if err != nil {
			return err
		}
		path, err := changePeers(func(peers *proxy.RemotePeersFile) error {
			peers.Peers = upsertPeer(peers.Peers, entry)
			return nil
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(r.out, "saved peer %s (%s) in %s\n", entry.Name, redactedURL(entry.URL), path)
		r.printPickedUp()
		return nil
	case "remove", "rm":
		name, err := parseFlagsOneName(flags, rest, usage)
		if err != nil {
			return err
		}
		path, err := changePeers(func(peers *proxy.RemotePeersFile) error {
			var removed bool
			if peers.Peers, removed = removePeer(peers.Peers, name); !removed {
				return fmt.Errorf("no peer named %q", name)
			}
			return nil
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(r.out, "removed peer %s from %s\n", name, path)
		fmt.Fprintln(r.out, "Within a second no turn goes there any more, also of the chats that it has.")
		return nil
	case "list", "ls":
		if err := parseFlagsNoPositionals(flags, rest); err != nil {
			return fmt.Errorf("%w\n%w", err, usage)
		}
		path, err := resolvePeersFile()
		if err != nil {
			return err
		}
		peers, err := loadPeers(path)
		if err != nil {
			return err
		}
		return listPeers(r.out, path, peers)
	case "help", "-h", "--help":
		fmt.Fprintln(r.out, peerUsage)
		return nil
	}
	return fmt.Errorf("unknown peer command %q\n%w", verb, usage)
}

func (r srRunner) printPickedUp() {
	fmt.Fprintln(r.out, "The running daemon picks this up within a second; it does not restart.")
}

// peerEntryFromFlags checks everything `peer add` was given before any file
// is read or written, and returns the peers-file entry.
func (r srRunner) peerEntryFromFlags(name, rawURL, tokenFile, fingerprint string) (proxy.RemotePeerEntry, error) {
	name = strings.TrimSpace(name)
	if !proxy.RemotePeerNameValid(name) {
		return proxy.RemotePeerEntry{}, fmt.Errorf("peer name %q must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit", name)
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return proxy.RemotePeerEntry{}, errors.New("--url is required: the peer daemon's URL, such as https://box.example.com")
	}
	if parsed, err := url.Parse(rawURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return proxy.RemotePeerEntry{}, errors.New("--url must be an absolute http:// or https:// URL with a host")
	}
	fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
	if fingerprint != "" && !peerFingerprintPattern.MatchString(fingerprint) {
		return proxy.RemotePeerEntry{}, errors.New("--fingerprint must be 64 hex digits: the SHA-256 of the peer's certificate (`subrouter fingerprint` on the peer)")
	}
	token, err := r.readPeerToken(tokenFile)
	if err != nil {
		return proxy.RemotePeerEntry{}, err
	}
	return proxy.RemotePeerEntry{Name: name, URL: rawURL, Token: token, Fingerprint: fingerprint}, nil
}

// readPeerToken reads the token from a file, or from stdin for "-": one line
// of at most 4 KiB with no spaces or control characters, surrounding
// whitespace trimmed.
func (r srRunner) readPeerToken(source string) (string, error) {
	source = strings.TrimSpace(source)
	var body []byte
	var err error
	switch source {
	case "":
		return "", errors.New("--token-file is required: a file holding the peer's token, or - to read it from stdin")
	case "-":
		body, err = io.ReadAll(io.LimitReader(r.in, peerTokenMaxBytes+1))
		if err != nil {
			return "", fmt.Errorf("read the token from stdin: %w", err)
		}
	default:
		info, statErr := os.Stat(source)
		if statErr != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("--token-file %s is not a readable file", source)
		}
		if info.Size() > peerTokenMaxBytes {
			return "", fmt.Errorf("--token-file %s is larger than %d bytes; it should hold one token", source, peerTokenMaxBytes)
		}
		if body, err = os.ReadFile(source); err != nil {
			return "", fmt.Errorf("--token-file %s is not a readable file", source)
		}
	}
	if len(body) > peerTokenMaxBytes {
		return "", fmt.Errorf("the token is larger than %d bytes; it should be one token", peerTokenMaxBytes)
	}
	token := strings.TrimSpace(string(body))
	if token == "" {
		return "", errors.New("the token is empty")
	}
	if strings.IndexFunc(token, func(c rune) bool { return c <= ' ' || c == 0x7f }) >= 0 {
		return "", errors.New("the token holds spaces or control characters; it should be one token on one line")
	}
	return token, nil
}

// resolvePeersFile finds the peers file: SUBROUTER_REMOTE_POOLS_FILE as the
// daemon's worker config names it, else as this shell does, else peers.json
// in the folder of the session store serve uses (SUBROUTER_SESSIONS, else
// serve's default, as `subrouter token` finds it), which must be one serve has
// run with: a peers file beside any other is one no daemon reads.
func resolvePeersFile() (string, error) {
	if stateDir := storepath.StateDir(); config.Exists(stateDir) {
		return config.PathIn(stateDir), nil
	}
	setting, _ := workerSettings(filepath.Join(storepath.StateDir(), "worker-config.json"), os.Getenv)
	path := setting(remotePeersFileEnv)
	if path == "" {
		sessions := tokenSessionsDefault()
		if !serveRanWith(sessions) {
			return "", fmt.Errorf("no session store at %s, so no daemon reads %s beside it; "+
				"set SUBROUTER_SESSIONS to the --sessions serve runs with, or %s to the peers file it reads",
				sessions, filepath.Join(filepath.Dir(sessions), peersFileDefaultName), remotePeersFileEnv)
		}
		path = filepath.Join(filepath.Dir(sessions), peersFileDefaultName)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s=%s is not an absolute path", remotePeersFileEnv, path)
	}
	return path, nil
}

// changePeers changes the peers where this machine's daemon reads them, and says where that is.
func changePeers(change func(*proxy.RemotePeersFile) error) (path string, err error) {
	if path, err = resolvePeersFile(); err != nil {
		return "", err
	}
	if filepath.Base(path) == config.FileName {
		return path, changeBoxes(filepath.Dir(path), change)
	}
	peers, err := loadPeers(path)
	if err == nil {
		err = change(&peers)
	}
	if err == nil {
		err = savePeers(path, peers)
	}
	return path, err
}

// loadPeers reads the peers file; one that does not exist is empty. One that
// exists and does not load is refused, never overwritten.
func loadPeers(path string) (proxy.RemotePeersFile, error) {
	if _, err := os.Lstat(path); err != nil {
		return proxy.RemotePeersFile{}, nil
	}
	peers, err := proxy.ReadRemotePeersFile(path)
	if err != nil {
		return peers, fmt.Errorf("%s: %w; fix or remove it first", path, err)
	}
	return peers, nil
}

// savePeers checks the peers as serve will and writes the file whole. One left
// with no entries is removed, since serve refuses a peers file that lists none.
func savePeers(path string, peers proxy.RemotePeersFile) error {
	if len(peers.Peers) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if _, err := peers.Pools(); err != nil {
		return err
	}
	body, err := json.MarshalIndent(peers, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(body, '\n'), 0o600)
}

// changeBoxes has change work on the boxes of config.json as on a peers file. What the command does not know of a box it leaves
// as it was.
func changeBoxes(stateDir string, change func(*proxy.RemotePeersFile) error) error {
	return config.Change(stateDir, "", func(settings *config.Settings) error {
		var file proxy.RemotePeersFile
		for _, box := range settings.Boxes {
			file.Peers = append(file.Peers, proxy.RemotePeerEntry{Name: box.Name, URL: box.Address, Token: string(box.Token), Fingerprint: box.Pin})
		}
		if err := change(&file); err != nil {
			return err
		}
		before := settings.Boxes
		settings.Boxes = nil
		for _, peer := range file.Peers {
			box := config.Box{Name: peer.Name}
			if i := slices.IndexFunc(before, func(b config.Box) bool { return strings.EqualFold(b.Name, peer.Name) }); i >= 0 {
				box = before[i]
			}
			box.Address, box.Pin, box.Token = peer.URL, peer.Fingerprint, config.Secret(peer.Token)
			settings.Boxes = append(settings.Boxes, box)
		}
		return nil
	})
}

func upsertPeer(peers []proxy.RemotePeerEntry, entry proxy.RemotePeerEntry) []proxy.RemotePeerEntry {
	for i, existing := range peers {
		if strings.EqualFold(existing.Name, entry.Name) {
			// Keeps an allow list the command does not set.
			entry.Allow = existing.Allow
			peers[i] = entry
			return peers
		}
	}
	return append(peers, entry)
}

func removePeer(peers []proxy.RemotePeerEntry, name string) ([]proxy.RemotePeerEntry, bool) {
	kept := peers[:0]
	removed := false
	for _, entry := range peers {
		if strings.EqualFold(entry.Name, name) {
			removed = true
			continue
		}
		kept = append(kept, entry)
	}
	return kept, removed
}

func listPeers(out io.Writer, path string, peers proxy.RemotePeersFile) error {
	if len(peers.Peers) == 0 {
		fmt.Fprintf(out, "No peers in %s\n", path)
		return nil
	}
	fmt.Fprintf(out, "Peers in %s\n", path)
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tURL\tFINGERPRINT\tALLOW")
	for _, entry := range peers.Peers {
		fingerprint, allow := "-", "-"
		if entry.Fingerprint != "" {
			fingerprint = entry.Fingerprint[:min(len(entry.Fingerprint), 16)] + "..."
		}
		if entry.Allow != "" {
			allow = entry.Allow
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", entry.Name, redactedURL(entry.URL), fingerprint, allow)
	}
	return table.Flush()
}

// redactedURL is a URL with any password it carries masked.
func redactedURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "(unparsable URL)"
	}
	return parsed.Redacted()
}

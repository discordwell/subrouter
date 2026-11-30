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
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"

	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// `sr peer` (PATCHES §118) writes the peers file the daemon reads, so a peer
// link no longer needs a hand-written file and an environment variable:
//
//	sr peer add <name> --url <url> --token-file <path|-> [--fingerprint <sha256>] [--wake-command <cmd>]
//	sr peer remove <name>
//	sr peer list
//
// The file is SUBROUTER_REMOTE_POOLS_FILE when the daemon's settings name one,
// else peers.json in the state folder serve uses, which serve reads when the
// variable is unset (daemonPeersFile). A wake command goes to the wake file
// beside it (proxy.PeerWakeFileFor, PATCHES §119), never into the peers file,
// so a build that predates it still reads the peers file. Both are written
// whole, mode 0600, by rename. The token is read from a file or stdin, never
// from the command line, and is never printed. serve reads both files when it
// starts, so every change says to restart it.

const peerTokenMaxBytes = 4 << 10

var peerFingerprintPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

const peerUsage = "usage: sr peer add <name> --url <url> --token-file <path|-> [--fingerprint <sha256>] [--wake-command <cmd>]\n" +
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
		wake := flags.String("wake-command", "", "a command that starts the peer when it does not answer, run with no shell")
		name, err := parseFlagsOneName(flags, rest, usage)
		if err != nil {
			return err
		}
		entry, argv, err := r.peerEntryFromFlags(name, *rawURL, *tokenFile, *fingerprint, *wake)
		if err != nil {
			return err
		}
		files, err := resolvePeerFiles()
		if err != nil {
			return err
		}
		peers, wakes, err := files.load()
		if err != nil {
			return err
		}
		peers.Peers = upsertPeer(peers.Peers, entry)
		wakes.Peers = upsertWake(wakes.Peers, entry.Name, argv)
		if err := files.save(peers, wakes); err != nil {
			return err
		}
		wakeNote := ""
		if argv != nil {
			wakeNote = ", wake command " + quoteArgv(argv)
		}
		fmt.Fprintf(r.out, "saved peer %s (%s%s) in %s\n", entry.Name, redactedURL(entry.URL), wakeNote, files.peers)
		r.printRestart()
		return nil
	case "remove", "rm":
		name, err := parseFlagsOneName(flags, rest, usage)
		if err != nil {
			return err
		}
		files, err := resolvePeerFiles()
		if err != nil {
			return err
		}
		peers, wakes, err := files.load()
		if err != nil {
			return err
		}
		var removedPeer, removedWake bool
		peers.Peers, removedPeer = removePeer(peers.Peers, name)
		wakes.Peers, removedWake = removeWake(wakes.Peers, name)
		if !removedPeer && !removedWake {
			return fmt.Errorf("no peer named %q in %s", name, files.peers)
		}
		if err := files.save(peers, wakes); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "removed peer %s from %s\n", name, files.peers)
		r.printRestart()
		return nil
	case "list", "ls":
		if err := parseFlagsNoPositionals(flags, rest); err != nil {
			return fmt.Errorf("%w\n%w", err, usage)
		}
		files, err := resolvePeerFiles()
		if err != nil {
			return err
		}
		peers, wakes, err := files.load()
		if err != nil {
			return err
		}
		return listPeers(r.out, files.peers, peers, wakes)
	case "help", "-h", "--help":
		fmt.Fprintln(r.out, peerUsage)
		return nil
	}
	return fmt.Errorf("unknown peer command %q\n%w", verb, usage)
}

func (r srRunner) printRestart() {
	fmt.Fprintf(r.out, "The daemon reads peers when it starts; restart it to use this: %s server restart\n", r.programOrSubrouter())
}

// peerEntryFromFlags checks everything `peer add` was given before any file
// is read or written, and returns the peers-file entry and the wake argv (nil
// with no --wake-command).
func (r srRunner) peerEntryFromFlags(name, rawURL, tokenFile, fingerprint, wake string) (proxy.RemotePeerEntry, []string, error) {
	name = strings.TrimSpace(name)
	if !proxy.RemotePeerNameValid(name) {
		return proxy.RemotePeerEntry{}, nil, fmt.Errorf("peer name %q must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit", name)
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return proxy.RemotePeerEntry{}, nil, errors.New("--url is required: the peer daemon's URL, such as https://box.example.com")
	}
	if parsed, err := url.Parse(rawURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return proxy.RemotePeerEntry{}, nil, errors.New("--url must be an absolute http:// or https:// URL with a host")
	}
	fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
	if fingerprint != "" && !peerFingerprintPattern.MatchString(fingerprint) {
		return proxy.RemotePeerEntry{}, nil, errors.New("--fingerprint must be 64 hex digits: the SHA-256 of the peer's certificate (`subrouter fingerprint` on the peer)")
	}
	token, err := r.readPeerToken(tokenFile)
	if err != nil {
		return proxy.RemotePeerEntry{}, nil, err
	}
	var argv []string
	if strings.TrimSpace(wake) != "" {
		if argv, err = parseWakeCommand(wake); err != nil {
			return proxy.RemotePeerEntry{}, nil, fmt.Errorf("--wake-command: %w", err)
		}
	}
	return proxy.RemotePeerEntry{Name: name, URL: rawURL, Token: token, Fingerprint: fingerprint}, argv, nil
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

// parseWakeCommand splits a wake command the way a POSIX shell splits words,
// with no expansion of any kind: whitespace separates arguments, single
// quotes keep everything inside, double quotes keep everything but a
// backslash before " or \, and a backslash outside quotes keeps the next
// character. A first word with no slash is looked up on this shell's PATH
// now, so the daemon runs an absolute path whatever its own PATH is.
func parseWakeCommand(command string) ([]string, error) {
	var argv []string
	var word strings.Builder
	inWord := false
	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case c == '\'':
			end := indexRune(runes, i+1, '\'')
			if end < 0 {
				return nil, errors.New("has an unmatched single quote")
			}
			word.WriteString(string(runes[i+1 : end]))
			i, inWord = end, true
		case c == '"':
			i++
			for ; i < len(runes) && runes[i] != '"'; i++ {
				if runes[i] == '\\' && i+1 < len(runes) && (runes[i+1] == '"' || runes[i+1] == '\\') {
					i++
				}
				word.WriteRune(runes[i])
			}
			if i >= len(runes) {
				return nil, errors.New("has an unmatched double quote")
			}
			inWord = true
		case c == '\\':
			if i+1 >= len(runes) {
				return nil, errors.New("ends in a backslash")
			}
			i++
			word.WriteRune(runes[i])
			inWord = true
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				argv = append(argv, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	if inWord {
		argv = append(argv, word.String())
	}
	if len(argv) == 0 {
		return nil, errors.New("is empty")
	}
	program, err := resolveWakeProgram(argv[0])
	if err != nil {
		return nil, err
	}
	argv[0] = program
	if err := proxy.ValidatePeerWakeCommand(argv); err != nil {
		return nil, err
	}
	return argv, nil
}

func indexRune(runes []rune, from int, want rune) int {
	for i := from; i < len(runes); i++ {
		if runes[i] == want {
			return i
		}
	}
	return -1
}

// resolveWakeProgram is the absolute path of an executable file: name itself
// when it is absolute, or name looked up on PATH when it has no slash.
func resolveWakeProgram(name string) (string, error) {
	path := name
	if !strings.Contains(name, "/") {
		found, err := exec.LookPath(name)
		if err != nil {
			return "", fmt.Errorf("%s is not on PATH; give its absolute path", name)
		}
		if path, err = filepath.Abs(found); err != nil {
			return "", err
		}
	} else if !filepath.IsAbs(name) {
		return "", fmt.Errorf("%s is a relative path; give its absolute path", name)
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not an executable file", path)
	}
	return path, nil
}

// peerFiles is the pair `peer` edits: the peers file and its wake file.
type peerFiles struct {
	peers, wake string
}

// resolvePeerFiles finds the peers file: SUBROUTER_REMOTE_POOLS_FILE as the
// daemon's worker config names it, else as this shell does, else peers.json
// in the folder of the session store serve uses (SUBROUTER_SESSIONS, else
// serve's default, as `subrouter token` finds it), which must be one serve has
// run with: a peers file beside any other is one no daemon reads.
func resolvePeerFiles() (peerFiles, error) {
	setting, _ := workerSettings(filepath.Join(storepath.StateDir(), "worker-config.json"), os.Getenv)
	path := setting(remotePeersFileEnv)
	if path == "" {
		sessions := tokenSessionsDefault()
		if !serveRanWith(sessions) {
			return peerFiles{}, fmt.Errorf("no session store at %s, so no daemon reads %s beside it; "+
				"set SUBROUTER_SESSIONS to the --sessions serve runs with, or %s to the peers file it reads",
				sessions, filepath.Join(filepath.Dir(sessions), peersFileDefaultName), remotePeersFileEnv)
		}
		path = filepath.Join(filepath.Dir(sessions), peersFileDefaultName)
	}
	if !filepath.IsAbs(path) {
		return peerFiles{}, fmt.Errorf("%s=%s is not an absolute path", remotePeersFileEnv, path)
	}
	return peerFiles{peers: path, wake: proxy.PeerWakeFileFor(path)}, nil
}

// load reads both files; a file that does not exist is empty. A file that
// exists and does not load is refused, never overwritten.
func (f peerFiles) load() (proxy.RemotePeersFile, proxy.PeerWakeFile, error) {
	peers := proxy.RemotePeersFile{}
	wakes := proxy.PeerWakeFile{Version: proxy.PeerWakeFileVersion}
	if _, err := os.Lstat(f.peers); err == nil {
		if peers, err = proxy.ReadRemotePeersFile(f.peers); err != nil {
			return peers, wakes, fmt.Errorf("%s: %w; fix or remove it first", f.peers, err)
		}
	}
	if _, err := os.Lstat(f.wake); err == nil {
		if wakes, err = proxy.ReadPeerWakeFile(f.wake); err != nil {
			return peers, wakes, fmt.Errorf("%s: %w; fix or remove it first", f.wake, err)
		}
	}
	return peers, wakes, nil
}

// save checks the peers as serve will and writes both files, the peers file
// first. A file left with no entries is removed, since serve refuses a peers
// file that lists none. Each write is whole, so a run stopped between the two
// leaves files serve reads, and running the command again finishes it.
func (f peerFiles) save(peers proxy.RemotePeersFile, wakes proxy.PeerWakeFile) error {
	if len(peers.Peers) > 0 {
		if _, err := peers.Pools(); err != nil {
			return err
		}
	}
	if err := writeOrRemoveJSON(f.peers, peers, len(peers.Peers) == 0); err != nil {
		return err
	}
	return writeOrRemoveJSON(f.wake, wakes, len(wakes.Peers) == 0)
}

func writeOrRemoveJSON(path string, v any, empty bool) error {
	if empty {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(body, '\n'), 0o600)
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

// upsertWake sets name's wake command, or removes it for a nil argv: an add
// without --wake-command leaves the peer with none.
func upsertWake(wakes []proxy.PeerWakeEntry, name string, argv []string) []proxy.PeerWakeEntry {
	wakes, _ = removeWake(wakes, name)
	if argv == nil {
		return wakes
	}
	return append(wakes, proxy.PeerWakeEntry{Name: name, Command: argv})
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

func removeWake(wakes []proxy.PeerWakeEntry, name string) ([]proxy.PeerWakeEntry, bool) {
	kept := wakes[:0]
	removed := false
	for _, entry := range wakes {
		if strings.EqualFold(entry.Name, name) {
			removed = true
			continue
		}
		kept = append(kept, entry)
	}
	return kept, removed
}

func listPeers(out io.Writer, path string, peers proxy.RemotePeersFile, wakes proxy.PeerWakeFile) error {
	if len(peers.Peers) == 0 {
		fmt.Fprintf(out, "No peers in %s\n", path)
		return nil
	}
	commands := map[string][]string{}
	for _, entry := range wakes.Peers {
		commands[strings.ToLower(entry.Name)] = entry.Command
	}
	fmt.Fprintf(out, "Peers in %s\n", path)
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tURL\tFINGERPRINT\tALLOW\tWAKE")
	for _, entry := range peers.Peers {
		fingerprint, allow, wake := "-", "-", "-"
		if entry.Fingerprint != "" {
			fingerprint = entry.Fingerprint[:min(len(entry.Fingerprint), 16)] + "..."
		}
		if entry.Allow != "" {
			allow = entry.Allow
		}
		if argv := commands[strings.ToLower(entry.Name)]; argv != nil {
			wake = quoteArgv(argv)
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", entry.Name, redactedURL(entry.URL), fingerprint, allow, wake)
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

// quoteArgv writes argv so parseWakeCommand reads it back.
func quoteArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		if arg != "" && strings.IndexFunc(arg, func(c rune) bool { return strings.ContainsRune(" \t\n'\"\\$`*?[]#~;&|<>(){}", c) }) < 0 {
			quoted[i] = arg
			continue
		}
		quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

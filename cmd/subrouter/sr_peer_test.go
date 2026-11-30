package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/session"
)

// PATCHES §118: `sr peer` writes the peers file serve reads, so a peer link
// needs neither a hand-written file nor an environment variable.

const peerTestToken = "srk_peer-test-s3cr3t"
const peerTestPin = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// peerMachine is a keyed machine whose daemon has run with the default
// session store, so the default peers file is the one serve reads.
type peerMachine struct {
	t        *testing.T
	stateDir string // the folder of serve's session store
	scratch  string
}

func newPeerMachine(t *testing.T) *peerMachine {
	t.Helper()
	isolateGate(t)
	writeRemoteKey(t)
	t.Setenv(remotePeersFileEnv, "")
	for _, name := range singlePeerEnv {
		t.Setenv(name, "")
	}
	m := &peerMachine{t: t, stateDir: t.TempDir(), scratch: t.TempDir()}
	sessions := filepath.Join(m.stateDir, "sessions.json")
	if err := os.WriteFile(sessions, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_SESSIONS", sessions)
	return m
}

func (m *peerMachine) file(name, body string, mode os.FileMode) string {
	m.t.Helper()
	path := filepath.Join(m.scratch, name)
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		m.t.Fatal(err)
	}
	return path
}

// run is `sr <args>` with stdin, through the whole dispatch, gate included.
func (m *peerMachine) run(stdin string, args ...string) (string, error) {
	m.t.Helper()
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(stdin), out: &out, errOut: &out}
	err := runner.run(context.Background(), args)
	if strings.Contains(out.String(), peerTestToken) {
		m.t.Fatalf("sr %v printed the token:\n%s", args, out.String())
	}
	return out.String(), err
}

func (m *peerMachine) mustRun(stdin string, args ...string) string {
	m.t.Helper()
	out, err := m.run(stdin, args...)
	if err != nil {
		m.t.Fatalf("sr %v: %v\n%s", args, err, out)
	}
	return out
}

func (m *peerMachine) peersFile() string { return filepath.Join(m.stateDir, "peers.json") }
func (m *peerMachine) wakeFile() string  { return filepath.Join(m.stateDir, "peers-wake.json") }

// armed is the peer set a daemon started now would arm, built exactly as
// serve builds it.
func (m *peerMachine) armed() []*proxy.RemotePool {
	m.t.Helper()
	var warn bytes.Buffer
	peers := remotePeersFromEnv(&warn, m.stateDir)
	if strings.Contains(warn.String(), peerTestToken) {
		m.t.Fatalf("the daemon's warning leaked the token: %s", warn.String())
	}
	return peers
}

func requirePrivateFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("%s is mode %04o, want 0600", path, perm)
	}
}

func requireAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); err == nil {
			t.Fatalf("%s exists; nothing should have been written", path)
		}
	}
}

func executableScript(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPeerAddListRemove(t *testing.T) {
	m := newPeerMachine(t)
	tokenFile := m.file("token", "  "+peerTestToken+"\n", 0o600)

	out := m.mustRun("", "peer", "add", "box", "--url", "https://box.example.com", "--token-file", tokenFile, "--fingerprint", strings.ToUpper(peerTestPin))
	for _, want := range []string{"saved peer box", m.peersFile(), "The running daemon picks this up within a second; it does not restart."} {
		if !strings.Contains(out, want) {
			t.Fatalf("add said %q; want it to name %q", out, want)
		}
	}
	if lines := strings.Count(strings.TrimSpace(out), "\n") + 1; lines != 2 {
		t.Fatalf("add printed %d lines, want the saved line and one line saying the daemon picks it up:\n%s", lines, out)
	}
	requirePrivateFile(t, m.peersFile())
	requireAbsent(t, m.wakeFile())
	peers := m.armed()
	if len(peers) != 1 || peers[0].Name != "box" || peers[0].URL.String() != "https://box.example.com" ||
		peers[0].Token != peerTestToken || peers[0].Fingerprint != peerTestPin {
		t.Fatalf("a daemon started now arms %+v; want box at https://box.example.com with the token and the pin", peers)
	}

	list := m.mustRun("", "peer", "list")
	for _, want := range []string{"box", "https://box.example.com", peerTestPin[:16], m.peersFile()} {
		if !strings.Contains(list, want) {
			t.Fatalf("list is\n%s\nwant it to show %q", list, want)
		}
	}

	// The same name again replaces the entry.
	m.mustRun(peerTestToken+"\n", "peer", "add", "box", "--url", "https://box2.example.com", "--token-file", "-")
	if peers := m.armed(); len(peers) != 1 || peers[0].URL.Host != "box2.example.com" || peers[0].Fingerprint != "" {
		t.Fatalf("after a second add of box: %d peers, first %+v; want one, at box2 with no pin", len(peers), peers[0].URL)
	}

	// A peer with a wake command: the command goes to the wake file, never
	// into the peers file an older build reads.
	tool := executableScript(t, m.scratch, "wake tool")
	m.mustRun("", "peer", "add", "laptop2", "--url", "http://100.64.0.9:31415", "--token-file", tokenFile,
		"--wake-command", quoteArgv([]string{tool, "up", "two words"}))
	requirePrivateFile(t, m.wakeFile())
	var wake proxy.PeerWakeFile
	body, _ := os.ReadFile(m.wakeFile())
	if err := json.Unmarshal(body, &wake); err != nil {
		t.Fatal(err)
	}
	if want := []proxy.PeerWakeEntry{{Name: "laptop2", Command: []string{tool, "up", "two words"}}}; wake.Version != 1 || !reflect.DeepEqual(wake.Peers, want) {
		t.Fatalf("wake file = %+v, want version 1 and %+v", wake, want)
	}
	if peersBody, _ := os.ReadFile(m.peersFile()); strings.Contains(string(peersBody), tool) {
		t.Fatalf("the wake command went into the peers file:\n%s", peersBody)
	}
	if _, err := proxy.LoadRemotePeersFile(m.peersFile()); err != nil {
		t.Fatalf("the peers file no longer loads as the format every build reads: %v", err)
	}
	if list := m.mustRun("", "peer", "list"); !strings.Contains(list, "'"+tool+"' up 'two words'") {
		t.Fatalf("list does not show the wake command:\n%s", list)
	}

	// An add without --wake-command takes the command away.
	m.mustRun("", "peer", "add", "laptop2", "--url", "http://100.64.0.9:31415", "--token-file", tokenFile)
	requireAbsent(t, m.wakeFile())

	m.mustRun("", "peer", "remove", "box")
	if peers := m.armed(); len(peers) != 1 || peers[0].Name != "laptop2" {
		t.Fatalf("after removing box the daemon arms %d peers", len(peers))
	}
	if _, err := m.run("", "peer", "remove", "box"); err == nil || !strings.Contains(err.Error(), `no peer named "box"`) {
		t.Fatalf("removing box twice: %v", err)
	}
	// The last one: serve refuses a peers file that lists none, so the
	// file goes, and a daemon arms what it armed before there was one.
	m.mustRun("", "peer", "remove", "laptop2")
	requireAbsent(t, m.peersFile(), m.wakeFile())
	if peers := m.armed(); peers != nil {
		t.Fatalf("with every peer removed the daemon arms %d", len(peers))
	}
	if list := m.mustRun("", "peer", "list"); !strings.Contains(list, "No peers in "+m.peersFile()) {
		t.Fatalf("list with no peers says %q", list)
	}
}

// Nothing is written, and an existing file is left byte for byte, when
// anything the command was given is wrong.
func TestPeerAddRefusesBadInputBeforeWriting(t *testing.T) {
	m := newPeerMachine(t)
	good := m.file("token", peerTestToken+"\n", 0o600)
	tool := executableScript(t, m.scratch, "tool")
	notExecutable := m.file("plain", "#!/bin/sh\n", 0o644)
	for _, tc := range []struct {
		name  string
		stdin string
		args  []string
		want  string
	}{
		{"a name with a space", "", []string{"bad name", "--url", "https://b.example.com", "--token-file", good}, "peer name"},
		{"a name starting with an underscore", "", []string{"_x", "--url", "https://b.example.com", "--token-file", good}, "peer name"},
		{"no url", "", []string{"box", "--token-file", good}, "--url is required"},
		{"a url that is not http", "", []string{"box", "--url", "ftp://b.example.com", "--token-file", good}, "--url must be"},
		{"a url with no host", "", []string{"box", "--url", "https://", "--token-file", good}, "--url must be"},
		{"no token file", "", []string{"box", "--url", "https://b.example.com"}, "--token-file is required"},
		{"a missing token file", "", []string{"box", "--url", "https://b.example.com", "--token-file", filepath.Join(m.scratch, "absent")}, "not a readable file"},
		{"an empty token file", "", []string{"box", "--url", "https://b.example.com", "--token-file", m.file("empty", "\n\n", 0o600)}, "the token is empty"},
		{"two tokens", "", []string{"box", "--url", "https://b.example.com", "--token-file", m.file("two", "one two\n", 0o600)}, "spaces or control"},
		{"an empty stdin", "", []string{"box", "--url", "https://b.example.com", "--token-file", "-"}, "the token is empty"},
		{"a short pin", "", []string{"box", "--url", "https://b.example.com", "--token-file", good, "--fingerprint", "abc"}, "--fingerprint must be"},
		{"a wake command not on PATH", "", []string{"box", "--url", "https://b.example.com", "--token-file", good, "--wake-command", "no-such-wake-tool up"}, "not on PATH"},
		{"a relative wake command", "", []string{"box", "--url", "https://b.example.com", "--token-file", good, "--wake-command", "./tool up"}, "relative path"},
		{"a wake command that is not executable", "", []string{"box", "--url", "https://b.example.com", "--token-file", good, "--wake-command", notExecutable}, "not an executable file"},
		{"an unmatched quote", "", []string{"box", "--url", "https://b.example.com", "--token-file", good, "--wake-command", tool + " 'up"}, "unmatched single quote"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.run(tc.stdin, append([]string{"peer", "add"}, tc.args...)...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
			requireAbsent(t, m.peersFile(), m.wakeFile())
		})
	}

	// With a file already there, a refused add leaves it as it was.
	m.mustRun("", "peer", "add", "box", "--url", "https://box.example.com", "--token-file", good)
	before, _ := os.ReadFile(m.peersFile())
	if _, err := m.run("", "peer", "add", "box", "--url", "https://box.example.com", "--token-file", good, "--fingerprint", "zz"); err == nil {
		t.Fatal("a bad pin was accepted")
	}
	if after, _ := os.ReadFile(m.peersFile()); !bytes.Equal(before, after) {
		t.Fatalf("a refused add changed the peers file:\n%s\n->\n%s", before, after)
	}
	requireAbsent(t, m.wakeFile())
}

// The daemon started after `sr peer add --wake-command` runs that command when
// the peer does not answer (PATCHES §119): the files the command wrote are
// the ones serve reads, through the code serve runs.
func TestServeRunsTheWakeCommandSrPeerWrote(t *testing.T) {
	m := newPeerMachine(t)
	woken := filepath.Join(m.scratch, "woken")
	tool := filepath.Join(m.scratch, "wake-tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\ntouch \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Nothing listens on port 1: the peer refuses every connection.
	m.mustRun("", "peer", "add", "box", "--url", "http://127.0.0.1:1", "--token-file", m.file("token", peerTestToken, 0o600),
		"--wake-command", quoteArgv([]string{tool, woken}))
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	daemon := httptest.NewServer(proxy.Server{Sessions: store, RemotePeers: m.armed()}.Handler())
	t.Cleanup(daemon.Close)
	req, _ := http.NewRequest(http.MethodPost, daemon.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5-5","messages":[]}`))
	req.Header.Set("X-Subrouter-Agent", "claude")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(woken); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the wake command never ran after the peer refused a turn (the turn got %d)", resp.StatusCode)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A wake file serve cannot use costs only the wake: the peers still arm, and
// the warning says why.
func TestServeArmsThePeersWhenTheWakeFileDoesNotLoad(t *testing.T) {
	m := newPeerMachine(t)
	m.mustRun("", "peer", "add", "box", "--url", "https://box.example.com", "--token-file", m.file("token", peerTestToken, 0o600))
	for _, tc := range []struct {
		name, body string
		mode       os.FileMode
		want       string
	}{
		{"readable by others", `{"version":1,"peers":[{"name":"box","command":["/bin/true"]}]}`, 0o644, "chmod 600 it; no peer has a wake command"},
		{"a newer version", `{"version":2,"peers":[]}`, 0o600, "version 2"},
		{"a peer the peers file lacks", `{"version":1,"peers":[{"name":"gone","command":["/bin/true"]}]}`, 0o600, "names no configured peer gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(m.wakeFile(), []byte(tc.body), tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(m.wakeFile(), tc.mode); err != nil {
				t.Fatal(err)
			}
			var warn bytes.Buffer
			peers := remotePeersFromEnv(&warn, m.stateDir)
			if len(peers) != 1 || peers[0].Name != "box" {
				t.Fatalf("a bad wake file left %d peers armed, want box", len(peers))
			}
			if !strings.Contains(warn.String(), m.wakeFile()) || !strings.Contains(warn.String(), tc.want) {
				t.Fatalf("warning %q, want the wake file named and %q", warn.String(), tc.want)
			}
		})
	}
}

// A running daemon picks up `sr peer add` and `sr peer remove` with no
// restart (PATCHES §122): the set serve keeps watches peers.json before it
// exists, gains the peer within the second it re-reads in, and loses it again.
func TestARunningDaemonFollowsSrPeerWithoutARestart(t *testing.T) {
	m := newPeerMachine(t)
	set := remotePeerSet(io.Discard, m.stateDir, context.Background(), "", nil)
	if set == nil {
		t.Fatal("a keyed machine has no peer set")
	}
	if _, present := set.Peers(); present {
		t.Fatal("a daemon with no peers file reads one")
	}
	names := func() string {
		peers, present := set.Peers()
		if !present {
			return "(no file)"
		}
		var out []string
		for _, p := range peers {
			out = append(out, p.Name)
		}
		return strings.Join(out, ",")
	}
	waitNames := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for names() != want {
			if time.Now().After(deadline) {
				t.Fatalf("the running daemon's peers are %s, want %s", names(), want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	token := m.file("token", peerTestToken, 0o600)
	m.mustRun("", "peer", "add", "box", "--url", "https://box.example.com", "--token-file", token)
	waitNames("box")
	m.mustRun("", "peer", "add", "box2", "--url", "https://box2.example.com", "--token-file", token)
	waitNames("box,box2")
	m.mustRun("", "peer", "remove", "box")
	waitNames("box2")
	m.mustRun("", "peer", "remove", "box2")
	waitNames("(no file)")

	// The gate still holds: a machine without remote.key keeps no set.
	isolateGate(t)
	if remotePeerSet(io.Discard, m.stateDir, context.Background(), "", nil) != nil {
		t.Fatal("a keyless machine keeps a peer set")
	}
}

// A peers file serve would refuse is reported, never overwritten.
func TestPeerAddDoesNotOverwriteAFileServeRefuses(t *testing.T) {
	m := newPeerMachine(t)
	good := m.file("token", peerTestToken, 0o600)
	hand := `{"peers":[{"name":"box","url":"https://box.example.com","token":"t","extra":1}]}`
	if err := os.WriteFile(m.peersFile(), []byte(hand), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := m.run("", "peer", "add", "other", "--url", "https://o.example.com", "--token-file", good)
	if err == nil || !strings.Contains(err.Error(), "unknown field") || !strings.Contains(err.Error(), "fix or remove it first") {
		t.Fatalf("err = %v", err)
	}
	if body, _ := os.ReadFile(m.peersFile()); string(body) != hand {
		t.Fatalf("the hand-written file was overwritten:\n%s", body)
	}
}

// SUBROUTER_REMOTE_POOLS_FILE, where the daemon's settings name it, is the
// file the command edits; the worker config names it before the shell does.
func TestPeerEditsTheFileTheDaemonIsTold(t *testing.T) {
	m := newPeerMachine(t)
	good := m.file("token", peerTestToken, 0o600)
	named := filepath.Join(m.scratch, "remote-pools.json")
	t.Setenv(remotePeersFileEnv, named)
	m.mustRun("", "peer", "add", "box", "--url", "https://box.example.com", "--token-file", good,
		"--wake-command", executableScript(t, m.scratch, "tool"))
	requirePrivateFile(t, named)
	requirePrivateFile(t, filepath.Join(m.scratch, "remote-pools-wake.json"))
	requireAbsent(t, m.peersFile())
	if peers := m.armed(); len(peers) != 1 || peers[0].Name != "box" {
		t.Fatalf("the daemon arms %d peers from %s", len(peers), named)
	}

	fromWorker := filepath.Join(m.scratch, "worker-pools.json")
	worker := `{"args": [], "env": {"SUBROUTER_REMOTE_POOLS_FILE": "` + fromWorker + `"}}`
	if err := os.WriteFile(filepath.Join(os.Getenv("SUBROUTER_STATE_DIR"), "worker-config.json"), []byte(worker), 0o600); err != nil {
		t.Fatal(err)
	}
	m.mustRun("", "peer", "add", "box2", "--url", "https://box2.example.com", "--token-file", good)
	if _, err := proxy.LoadRemotePeersFile(fromWorker); err != nil {
		t.Fatalf("the worker config's peers file was not written: %v", err)
	}
}

// On a machine without remote.key the verb does not exist, and says so the
// way a typo does (PATCHES §17).
func TestPeerIsUnknownOnAKeylessMachine(t *testing.T) {
	m := newPeerMachine(t)
	isolateGate(t)
	t.Setenv("SUBROUTER_SESSIONS", filepath.Join(m.stateDir, "sessions.json"))
	good := m.file("token", peerTestToken, 0o600)
	for _, args := range [][]string{
		{"peer", "list"},
		{"peer", "add", "box", "--url", "https://box.example.com", "--token-file", good},
		{"peers"},
	} {
		out, err := m.run("", args...)
		if err == nil || err.Error() != `unknown account command "`+args[0]+`"` || out != "" {
			t.Fatalf("keyless sr %v: err = %v, out = %q", args, err, out)
		}
	}
	requireAbsent(t, m.peersFile())
}

// A state folder serve never ran in is one no daemon reads a peers file from.
func TestPeerRefusesAStateFolderServeNeverUsed(t *testing.T) {
	m := newPeerMachine(t)
	good := m.file("token", peerTestToken, 0o600)
	t.Setenv("SUBROUTER_SESSIONS", filepath.Join(m.scratch, "never", "sessions.json"))
	_, err := m.run("", "peer", "add", "box", "--url", "https://box.example.com", "--token-file", good)
	if err == nil || !strings.Contains(err.Error(), "no session store at") {
		t.Fatalf("err = %v", err)
	}
	requireAbsent(t, filepath.Join(m.scratch, "never", "peers.json"))
}

func TestWakeCommandSplitsLikeAShellWithoutExpanding(t *testing.T) {
	tool := executableScript(t, t.TempDir(), "my tool")
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{quoteArgv([]string{tool}) + " up", []string{tool, "up"}},
		{quoteArgv([]string{tool}) + `   a  "b c"  'd "e"' f\ g "h\"i" '$HOME' *`, []string{tool, "a", "b c", `d "e"`, "f g", `h"i`, "$HOME", "*"}},
		{quoteArgv([]string{tool, "it's", "", "a\\b"}), []string{tool, "it's", "", "a\\b"}},
	} {
		got, err := parseWakeCommand(tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("parseWakeCommand(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
		if again, err := parseWakeCommand(quoteArgv(got)); err != nil || !reflect.DeepEqual(again, got) {
			t.Fatalf("quoteArgv(%q) = %q reads back as %q, %v", got, quoteArgv(got), again, err)
		}
	}
	for _, bad := range []string{"", "   ", tool + ` "x`, tool + ` \`} {
		if _, err := parseWakeCommand(bad); err == nil {
			t.Fatalf("parseWakeCommand(%q) was accepted", bad)
		}
	}
}

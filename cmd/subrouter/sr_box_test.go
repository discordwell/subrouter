package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

const boxTestToken = "srk_box-test-s3cr3t"

// boxMachine is a machine with the key for boxes, and a state folder of its own.
type boxMachine struct {
	t        *testing.T
	stateDir string
	scratch  string
}

func newBoxMachine(t *testing.T) *boxMachine {
	t.Helper()
	isolateGate(t)
	writeRemoteKey(t)
	t.Setenv(remotePeersFileEnv, "")
	for _, name := range singlePeerEnv {
		t.Setenv(name, "")
	}
	return &boxMachine{t: t, stateDir: t.TempDir(), scratch: t.TempDir()}
}

func (m *boxMachine) file(name, body string, mode os.FileMode) string {
	m.t.Helper()
	path := filepath.Join(m.scratch, name)
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		m.t.Fatal(err)
	}
	return path
}

// run is `sr <args>` with stdin, through the whole dispatch, gate included.
func (m *boxMachine) run(stdin string, args ...string) (string, error) {
	m.t.Helper()
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(stdin), out: &out, errOut: &out}
	err := runner.run(context.Background(), args)
	if said := out.String(); strings.Contains(said, boxTestToken) || err != nil && strings.Contains(err.Error(), boxTestToken) {
		m.t.Fatalf("sr %v said the token:\n%s\n%v", args, said, err)
	}
	return out.String(), err
}

func (m *boxMachine) mustRun(stdin string, args ...string) string {
	m.t.Helper()
	out, err := m.run(stdin, args...)
	if err != nil {
		m.t.Fatalf("sr %v: %v\n%s", args, err, out)
	}
	return out
}

// boxesOutOfReach is how many of the next commands get no connection to a box.
var boxesOutOfReach atomic.Int64

// boxesHere has the machine of this test know these boxes. A command goes the way that it goes in use: to control.sock of a real
// daemon, and from there to the box with the token of its record.
func boxesHere(t *testing.T, boxes ...config.Box) {
	t.Helper()
	path := filepath.Join(claudeSocketTestDir(t), "boxes.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	settings := config.Default()
	settings.Boxes = boxes
	daemon := proxy.Server{Boxes: func() []config.Box { return boxes }, Settings: func() proxy.SettingsReport { return proxy.SettingsReport{File: true, Settings: settings.Masked()} }}
	boxesOutOfReach.Store(0)
	handler := daemon.ControlHandler()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, proxy.AtPath) && boxesOutOfReach.Add(-1) >= 0 {
			w.Header().Set(proxy.AtFailedHeader, proxy.AtNotSent)
			http.Error(w, "the box does not answer: connection refused", http.StatusBadGateway)
			return
		}
		handler.ServeHTTP(w, r)
	}), ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = server.Serve(listener) }()
	client := unixHTTPClient(path)
	asked, control := fetchSettings, controlOfBoxes
	controlOfBoxes = func() *http.Client { return client }
	fetchSettings = func(_ srRunner, ctx context.Context, ways bool) (report proxy.SettingsReport, available bool, err error) {
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://subrouter"+proxy.SettingsPath+map[bool]string{true: "?ways=1"}[ways], nil)
		response, err := client.Do(request)
		if err != nil {
			return report, false, err
		}
		defer response.Body.Close()
		return report, true, json.NewDecoder(response.Body).Decode(&report)
	}
	t.Cleanup(func() {
		fetchSettings, controlOfBoxes = asked, control
		_ = server.Close()
	})
}

// `sr box` keeps one record for a box: what a command does not name of it stays, tokens are never said, and a running daemon goes
// by the change without a restart.
func TestSrBoxKeepsOneRecordForABox(t *testing.T) {
	m := configMachine(t, `{"turns":12,"boxes":[{"name":"one","address":"https://203.0.113.5:31416","pin":"`+testPin+`","near":"100.64.0.7","token":"srk_old","admin_token":"srk_admin","shares_clients":true}]}`)
	daemonSays(t, proxy.SettingsReport{File: true}, true, nil)
	peers := remotePeerSet(io.Discard, config.PathIn(m.stateDir), m.stateDir, context.Background(), "", nil)
	read := func() config.Settings {
		t.Helper()
		settings, problems, err := config.Read(m.stateDir)
		if err != nil || len(problems) > 0 {
			t.Fatal(err, problems)
		}
		return settings
	}
	turnsGoTo := func(want string) {
		t.Helper()
		var names string
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			names = ""
			now, _ := peers.Peers()
			for _, peer := range now {
				names += peer.Name + " "
			}
			if strings.TrimSpace(names) == want {
				return
			}
		}
		t.Fatalf("the running daemon sends turns to %q, want %q", names, want)
	}
	one := config.Box{Name: "one", Address: "https://203.0.113.5:31416", Pin: testPin, Near: "100.64.0.7", Token: "srk_old", AdminToken: "srk_admin", SharesClients: true}
	token := m.file("token", "  "+boxTestToken+"\n", 0o600)

	if said := m.mustRun("", "box", "add", "two", "--address", "https://203.0.113.6:31416/", "--pin", strings.ToUpper(testPin), "--token-file", token); !strings.Contains(said, "Added two") || !strings.Contains(said, "without a restart") {
		t.Errorf("sr says %q", said)
	}
	two := config.Box{Name: "two", Address: "https://203.0.113.6:31416", Pin: testPin, Token: boxTestToken}
	if got := read(); !reflect.DeepEqual(got.Boxes, []config.Box{one, two}) || got.Turns != 12 {
		t.Fatalf("the file says %+v", got)
	}
	turnsGoTo("one two")

	// A change of one thing, and a box for commands alone, to which no turn goes.
	m.mustRun(boxTestToken+"\n", "box", "add", "ONE", "--token-file", "-", "--shares-clients=false")
	one.Token, one.SharesClients = boxTestToken, false
	m.mustRun(boxTestToken+"\n", "box", "add", "three", "--address", "http://100.64.0.9:31415", "--admin-token-file", "-")
	three := config.Box{Name: "three", Address: "http://100.64.0.9:31415", AdminToken: boxTestToken}
	if got := read(); !reflect.DeepEqual(got.Boxes, []config.Box{one, two, three}) {
		t.Fatalf("the file says %+v", got.Boxes)
	}
	turnsGoTo("one two")

	// The tokens belong to the address and the certificate that they were given with.
	other := strings.Repeat("ab", 32)
	for _, args := range [][]string{{"--pin", other}, {"--address", "https://203.0.113.9:31416"}, {"--pin", other, "--token-file", token}} {
		if _, err := m.run("", append([]string{"box", "add", "one"}, args...)...); err == nil || !strings.Contains(err.Error(), "--keep-tokens") {
			t.Errorf("sr box add one %v: %v; the tokens would go to somebody else", args, err)
		}
	}
	m.mustRun("", "box", "add", "one", "--pin", other, "--keep-tokens")
	one.Pin = other
	if got := read(); !reflect.DeepEqual(got.Boxes, []config.Box{one, two, three}) {
		t.Fatalf("the file says %+v", got.Boxes)
	}

	if said := m.mustRun("", "box", "remove", "Two"); !strings.Contains(said, "goes there any more") {
		t.Errorf("sr says %q", said)
	}
	turnsGoTo("one")
	if _, err := m.run("", "box", "remove", "two"); err == nil || !strings.Contains(err.Error(), `no box "two"`) {
		t.Errorf("removed twice: %v", err)
	}
	// A box with a slip is one that somebody may want to be rid of all the more, and another's slip is still no reason to lose it.
	putFile(t, config.PathIn(m.stateDir), `{"boxes":[{"name":"one","address":"https://203.0.113.5:31416","pin":"abc","token":"srk_old"},{"name":"one.b","address":"https://203.0.113.6:31416","pin":"abc"}]}`)
	if _, err := m.run("", "box", "remove", "one"); err == nil || !strings.Contains(err.Error(), "boxes.one.b.pin") {
		t.Errorf("beside a slip in another box: %v", err)
	}
	putFile(t, config.PathIn(m.stateDir), `{"boxes":[{"name":"one","address":"https://203.0.113.5:31416","pin":"abc","token":"srk_old"}]}`)
	m.mustRun("", "box", "remove", "one")
	if got := read(); len(got.Boxes) > 0 {
		t.Errorf("the file still says %+v", got.Boxes)
	}
}

func TestSrBoxAddRefusesWhatWouldNotCount(t *testing.T) {
	m := configMachine(t, `{"turns":12}`)
	daemonSays(t, proxy.SettingsReport{File: true}, true, nil)
	good := m.file("token", boxTestToken+"\n", 0o600)
	where := []string{"--address", "https://203.0.113.5:31416"}
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"a name with a space":     {append([]string{"bad name"}, where...), ".name"},
		"no address":              {[]string{"one", "--token-file", good}, ".address"},
		"an address that is none": {[]string{"one", "--address", "ftp://b.example.com"}, ".address"},
		"a token in the clear":    {[]string{"one", "--address", "http://203.0.113.5:31415", "--token-file", good}, ".address is plain http"},
		"a pin for plain http":    {[]string{"one", "--address", "http://100.64.0.7:31415", "--pin", testPin}, ".pin is of a certificate"},
		"a short pin":             {append([]string{"one", "--pin", "abc"}, where...), ".pin"},
		"a near that is none":     {append([]string{"one", "--near", "192.168.1.2"}, where...), ".near"},
		"nothing about it":        {[]string{"one"}, "usage:"},
		"a missing file":          {append([]string{"one", "--token-file", filepath.Join(m.scratch, "absent")}, where...), "cannot be read"},
		"a token for a path":      {append([]string{"one", "--token-file", boxTestToken}, where...), "cannot be read"},
		"an empty file":           {append([]string{"one", "--token-file", m.file("empty", "\n", 0o600)}, where...), "one line"},
		"two tokens":              {append([]string{"one", "--token-file", m.file("two", "one two\n", 0o600)}, where...), "one line"},
		"both from standard in":   {append([]string{"one", "--token-file", "-", "--admin-token-file", "-"}, where...), "one token"},
		"a shared admin token":    {append([]string{"one", "--admin-token-file", m.file("shared", "a-shared-one\n", 0o600)}, where...), "--role admin"},
	} {
		if _, err := m.run("", append([]string{"box", "add"}, c.args...)...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want a refusal that says %q", name, err, c.want)
		}
	}
	if text, _ := os.ReadFile(config.PathIn(m.stateDir)); string(text) != `{"turns":12}` {
		t.Errorf("refused, and the file is now %s", text)
	}

	// Where the settings stand in the places from before, a first file would switch them off.
	before := configMachine(t, "")
	daemonSays(t, proxy.SettingsReport{Before: map[string]string{"boxes": "peers.json"}}, true, nil)
	if _, err := before.run("", "box", "add", "one", "--address", "https://203.0.113.5:31416", "--token-file", before.file("token", boxTestToken, 0o600)); err == nil || !strings.Contains(err.Error(), "sr config import") {
		t.Errorf("on a machine from before the file: %v", err)
	}
}

// What a box answers instead of doing the command, as a daemon of this build answers at its public address.
func TestWhatARefusalOfABoxMeans(t *testing.T) {
	unlockRemoteGateForTest(t)
	const off = "public_admin is off there"
	for name, c := range map[string]struct {
		path, body string
		code       int
		peer       config.Secret
		says       string
		answered   bool
	}{
		"no such route from here":              {path: "/_subrouter/sessions", code: 404, body: "404 page not found", says: off},
		"a pool's page, which wants its token": {path: "/_subrouter/accounts?account=x", code: 401, body: "proxy token required", says: off},
		"a revoked admin token":                {path: "/_subrouter/accounts", code: 401, body: "unauthorized", says: "--admin-token-file"},
		"a revoked token for turns":            {path: "/_subrouter/usage-status", code: 401, body: "proxy token required", peer: "srk_p", says: " --token-file"},
		"a page that it keeps to itself":       {path: proxy.ErrorEventsPath + "?limit=5", code: 200, body: "{}", says: "only on the machine itself"},
		"an account that is not there":         {path: "/_subrouter/accounts?account=x", code: 404, body: `{"error":"account not found"}`, answered: true},
	} {
		t.Run(name, func(t *testing.T) {
			box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, c.body, c.code) }))
			defer box.Close()
			boxesHere(t, config.Box{Name: "home", Address: box.URL, Token: c.peer, AdminToken: "srk_a"})
			server, err := srRunner{program: "sr"}.resolveServer("home")
			if err != nil {
				t.Fatal(err)
			}
			response, err := srRunner{program: "sr"}.doServerAdmin(t.Context(), server, serverAdminCall{method: http.MethodGet, path: c.path})
			if c.answered {
				if err != nil {
					t.Fatal(err)
				}
				if body, _ := io.ReadAll(response.Body); strings.TrimSpace(string(body)) != c.body {
					t.Fatalf("the answer is %q", body)
				}
				return
			}
			if nothing, _ := requestDidNothing(err); err == nil || !strings.Contains(err.Error(), c.says) || !nothing || strings.Contains(err.Error(), "srk_") {
				t.Fatalf("%v, want %q, and nothing done", err, c.says)
			}
		})
	}
}

// A machine without the key has no such word, and says so as of a typo (PATCHES §17).
func TestSrBoxIsUnknownOnAKeylessMachine(t *testing.T) {
	m := newBoxMachine(t)
	isolateGate(t)
	for _, args := range [][]string{{"box"}, {"boxes"}, {"box", "add", "one", "--address", "https://box.example.com"}, {"server", "list"}, {"remote", "-v"}, {"peer", "list"}} {
		if out, err := m.run("", args...); err == nil || !strings.HasPrefix(err.Error(), `unknown account command "`+args[0]+`"`) || strings.Contains(err.Error(), "sr box") || out != "" {
			t.Errorf("keyless sr %v: %v, %q", args, err, out)
		}
	}
}

// A word that is gone says what there is now, does nothing and exits 2, whatever stands behind it.
func TestTheOldWordsForABoxNameTheNewOne(t *testing.T) {
	m := newBoxMachine(t)
	for word, now := range goneWords {
		for _, rest := range [][]string{nil, {"list"}, {"remove", "one"}, {"why does this fail?"}} {
			out, err := m.run("", append([]string{word}, rest...)...)
			var said bytes.Buffer
			if code := commandExit(&said, "subrouter", err); code != 2 || said.String() != "`sr "+word+"` is gone. Now: "+now+"\n" || out != "" {
				t.Errorf("sr %s %q: exit %d, %q %q", word, rest, code, &said, out)
			}
		}
	}
	if files, _ := os.ReadDir(m.stateDir); len(files) > 0 {
		t.Errorf("the state folder holds %v", files)
	}
}

// The list says which way each box takes commands, and `sr status` names a way that takes none.
func TestSrBoxShowsTheWaysIn(t *testing.T) {
	m := configMachine(t, "")
	settings := config.Default()
	settings.Boxes = []config.Box{{Name: "one", Address: "https://203.0.113.5:31416", Near: "100.64.0.7", Token: "x", AdminToken: "x"},
		{Name: "two", Address: "https://203.0.113.6:31416", Token: "x"}, {Name: "three", Address: "https://203.0.113.7:31416", AdminToken: "x"}}
	for _, c := range []struct {
		name string
		ways map[string]proxy.BoxWays
		row  string
		note string
	}{
		{"both", map[string]proxy.BoxWays{"one": {}}, "one https://203.0.113.5:31416 100.64.0.7 yes yes", ""},
		{"over Tailscale alone", map[string]proxy.BoxWays{"one": {Address: proxy.NoPublic}}, "one https://203.0.113.5:31416 100.64.0.7 yes one way in", "one has no second way in: over Tailscale it takes commands, and at its address public_admin is off there."},
		{"at its address alone", map[string]proxy.BoxWays{"one": {Near: proxy.TokenRefused}}, "yes one way in", "over Tailscale the admin token is refused."},
		{"none", map[string]proxy.BoxWays{"one": {Near: proxy.TokenRefused, Address: proxy.TokenRefused}}, "yes no way in", "No command reaches one:"},
		{"off the tailnet", map[string]proxy.BoxWays{"one": {Near: proxy.NotOnTailnet}}, "yes one way in", ""},
		{"no Tailscale address", map[string]proxy.BoxWays{"three": {Near: proxy.NoNear}}, "three https://203.0.113.7:31416 - no token one way in", ""},
	} {
		daemonSays(t, proxy.SettingsReport{File: true, Settings: settings, Ways: c.ways}, true, nil)
		said := m.mustRun("", "box")
		if flat := strings.Join(strings.Fields(said), " "); !strings.Contains(flat, c.row) || !strings.Contains(flat, c.note) || !strings.Contains(flat, "two https://203.0.113.6:31416 - yes no token") {
			t.Errorf("%s:\n%s", c.name, said)
		}
		status := m.mustRun("", "status")
		if c.note == "" && strings.Contains(status, "Settings of this machine") || !strings.Contains(status, c.note) {
			t.Errorf("%s, sr status:\n%s", c.name, status)
		}
	}
	daemonSays(t, proxy.SettingsReport{File: true, Settings: config.Default()}, true, nil)
	if said := m.mustRun("", "box"); !strings.Contains(said, "knows no other box") || !strings.Contains(said, "sr box add") {
		t.Errorf("a machine without a box says %q", said)
	}
	if !slices.Contains(answersHelp, "box") {
		t.Error("sr box --help is not its own page")
	}
}

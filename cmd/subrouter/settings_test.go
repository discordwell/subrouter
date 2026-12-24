package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/tailnet"
)

// oldForTest is what the places from before say to a serve with args.
func (w *worker) oldForTest(t *testing.T, args ...string) (oldSettings, error) {
	t.Helper()
	if err := w.readFlags(args); err != nil {
		t.Fatal(err)
	}
	return w.oldSettings()
}

// settingsHome is an empty machine for one row: its own home, no variable of any setting, and the key for boxes.
func settingsHome(t *testing.T) (stateDir string) {
	t.Helper()
	sandboxHostConfig(t)
	clearControlSecretEnv(t)
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasPrefix(name, "SUBROUTER_") && name != "SUBROUTER_STATE_DIR" && name != "SUBROUTER_CLOUD_CONFIG" {
			t.Setenv(name, "")
		}
	}
	stateDir = t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", stateDir)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(stateDir, "cloud.json"))
	putFile(t, filepath.Join(stateDir, "codex", remoteKeyFileName), strings.Repeat("k", 40))
	resetRemoteGateCache()
	t.Cleanup(resetRemoteGateCache)
	return stateDir
}

func putFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ranWith goes through serve's own steps up to the server that would answer, and stops there.
func ranWith(t *testing.T, args ...string) *worker {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w := &worker{}
	for _, step := range []func() error{
		func() error {
			return w.readFlags(append([]string{"--fetch-usage=false", "--sr-switch-interval=0"}, args...))
		},
		w.readSettings, w.readTranscriptSettings, w.readSecrets, w.readHostedLogin, w.readUpstreams, w.setRules, w.readProxyToken,
		w.readFallbacks, w.openStore, w.readMachineSharing, w.openAccounts, func() error { w.prepareScores(); return nil }, w.readTailnet,
		func() error {
			w.claudeSock = newClaudeSocket(*w.claudeSocketFlag, w.claudeSocketEnv)
			w.buildServer(ctx)
			return nil
		},
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

const testPin = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func onePeer(w *worker) proxy.RemotePool {
	peers, _ := w.server.PeerSet.Peers()
	if len(peers) != 1 {
		return proxy.RemotePool{Name: fmt.Sprintf("%d boxes", len(peers)), URL: &url.URL{}}
	}
	return proxy.RemotePool{Name: peers[0].Name, URL: peers[0].URL, Token: peers[0].Token, Fingerprint: peers[0].Fingerprint, SharesClients: peers[0].SharesClients}
}

// Every setting has a row here: how a machine without config.json says it, how the file says it, and what serve then runs with.
// The two ways must come to the same. A field of config.Settings, config.Account or config.Box without a row fails the test.
func TestEachSettingMeansTheSameInTheFileAndWhereItStoodBefore(t *testing.T) {
	peers := func(more string) string {
		return `{"peers":[{"name":"one","url":"https://203.0.113.5:31416","token":"srk_peer","fingerprint":"` + testPin + `","allow":""` + more + `}]}`
	}
	box := func(more string) string {
		return `{"boxes":[{"name":"one","address":"https://203.0.113.5:31416","token":"srk_peer","pin":"` + testPin + `"` + more + `}]}`
	}
	type files = map[string]string
	type env = map[string]string
	account := func(w *worker) config.Account { return w.settings.Accounts["work@example.com"] }
	rows := map[string]bool{}
	firstBox := func(w *worker) config.Box { return append(w.settings.Boxes, config.Box{})[0] }
	for _, row := range []struct {
		key   string
		args  []string
		env   env
		files files
		file  string
		want  any
		runs  func(w *worker) any
		// differs says what is meant to be another thing in the file.
		differs string
	}{
		{key: "listen", args: []string{"--addr", "127.0.0.1:4444"}, file: `{"listen":"127.0.0.1:4444"}`, want: "127.0.0.1:4444",
			runs: func(w *worker) any { return *w.addr }},
		{key: "public_listen", args: []string{"--public-addr", "0.0.0.0:31416"}, file: `{"public_listen":"0.0.0.0:31416"}`, want: "0.0.0.0:31416",
			runs: func(w *worker) any { return *w.publicAddr }},
		{key: "public_admin", env: env{"SUBROUTER_PUBLIC_ADMIN": "1"}, file: `{"public_admin":true}`, want: true,
			runs: func(w *worker) any { return w.server.PublicAdmin }},
		{key: "token", files: files{"cloud.json": `{"version":1,"credentialSource":"local","localProxyToken":"own-token"}`}, file: `{"token":"own-token"}`,
			want: "own-token", runs: func(w *worker) any {
				asked, good := w.server.MachineTokens()
				if asked != (len(good) > 0) {
					return fmt.Sprint(asked, good)
				}
				return w.server.LocalProxyToken + strings.Join(good, " and ")
			},
			differs: "the file's token is taken from this machine only"},
		{key: "tailscale_access", args: []string{"--tailscale-auth", "--tailscale-auth-users", "me@example.com", "--tailscale-auth-tags", "tag:ops"},
			file: `{"tailscale_access":{"users":["me@example.com"],"tags":["tag:ops"]}}`, want: []string{"me@example.com", "tag:ops"},
			runs: func(w *worker) any {
				a, _ := w.server.TailnetAuth.(*tailnet.Authorizer)
				if a == nil {
					return nil
				}
				return append(slices.Clone(a.Users), a.Tags...)
			}},
		{key: "claude_socket", env: env{"SUBROUTER_CLAUDE_SOCKET": "/tmp/x/claude.sock"}, file: `{"claude_socket":"/tmp/x/claude.sock"}`, want: "/tmp/x/claude.sock true",
			runs: func(w *worker) any {
				if w.claudeSock == nil {
					return ""
				}
				return fmt.Sprint(w.claudeSock.path, " ", w.server.IdentityPinRequired)
			}},
		{key: "identity", env: env{"SUBROUTER_IDENTITY_ACCOUNT": "me"}, file: `{"identity":"me"}`, want: "me",
			runs: func(w *worker) any { return w.server.IdentityAccountID }},
		{key: "claim_resets", env: env{"SUBROUTER_AUTO_RESET": "1"}, file: `{"claim_resets":true}`, want: "real true",
			runs: func(*worker) any { mode, nearEmpty := proxy.AutoReset(); return fmt.Sprint(mode, " ", nearEmpty) }},
		{key: "start_codex_weeks", env: env{"SUBROUTER_SELF_START_WEEK": "1"}, file: `{"start_codex_weeks":true}`, want: true,
			runs: func(*worker) any { return proxy.SelfStartWeek() }, differs: "on by default before, off by default in the file"},
		{key: "memory", env: env{"GOMEMLIMIT": "2500MiB"}, file: `{"memory":"2500MiB"}`, want: config.Size(2500 << 20),
			runs: func(w *worker) any {
				if w.fromFile { // Go itself reads the variable, before any of this
					return config.Size(debug.SetMemoryLimit(-1))
				}
				return w.settings.Memory
			}},
		{key: "turns", files: files{"admission.json": `{"limit":12}`}, file: `{"turns":12}`, want: 12, runs: func(w *worker) any { return w.settings.Turns }},
		{key: "claude_code_version", env: env{"SUBROUTER_CLAUDE_CODE_VERSION": "9.8.7"}, file: `{"claude_code_version":"9.8.7"}`,
			want: "claude-cli/9.8.7 (external, cli)", runs: func(*worker) any { return agentclaude.ResetClientUserAgent }},
		{key: "log_level", env: env{"SUBROUTER_LOG_LEVEL": "debug"}, file: `{"log_level":"debug"}`, want: "debug", runs: func(w *worker) any { return w.settings.LogLevel }},
		{key: "accounts.*.keep", env: env{"SUBROUTER_RESERVED_ACCOUNTS": "work@example.com=0.1"}, file: `{"accounts":{"work@example.com":{"keep":0.1}}}`,
			want: map[string]float64{"work@example.com": 0.1}, runs: func(w *worker) any { return w.server.AccountReserves }},
		{key: "accounts.*.pinned_only", env: env{"SUBROUTER_PIN_ONLY_ACCOUNTS": "work@example.com"}, file: `{"accounts":{"work@example.com":{"pinned_only":true}}}`,
			want: true, runs: func(w *worker) any { return w.accountRef.PinOnlyAccount("work@example.com") }},
		{key: "accounts.*.turns", files: files{"admission.json": `{"limit":6,"per_account":{"work@example.com":30}}`}, file: `{"accounts":{"work@example.com":{"turns":30}}}`,
			want: 30, runs: func(w *worker) any { return account(w).Turns }},
		{key: "boxes.*.name", files: files{"peers.json": peers("")}, file: box(""), want: "one", runs: func(w *worker) any { return onePeer(w).Name }},
		{key: "boxes.*.address", files: files{"peers.json": peers("")}, file: box(""), want: "https://203.0.113.5:31416", runs: func(w *worker) any { return onePeer(w).URL.Redacted() }},
		{key: "boxes.*.pin", files: files{"peers.json": peers("")}, file: box(""), want: testPin, runs: func(w *worker) any { return onePeer(w).Fingerprint }},
		{key: "boxes.*.token", files: files{"peers.json": peers("")}, file: box(""), want: "srk_peer", runs: func(w *worker) any { return onePeer(w).Token }},
		{key: "boxes.*.near", files: files{"peers.json": peers("")}, env: env{"SUBROUTER_PEER_TAILNET": "one=100.64.0.7"}, file: box(`,"near":"100.64.0.7"`), want: "100.64.0.7",
			runs: func(w *worker) any { return firstBox(w).Near }},
		{key: "boxes.*.shares_clients", files: files{"peers.json": peers("")}, env: env{"SUBROUTER_SHARED_CLIENTS": "one"}, file: box(`,"shares_clients":true`), want: true,
			runs: func(w *worker) any {
				return onePeer(w).SharesClients || w.server.SharedClients != nil && slices.Contains(w.server.SharedClients.Boxes, "one")
			}},
		{key: "boxes.*.admin_token", files: files{"peers.json": peers(""), "codex/servers.json": `{"servers":[{"name":"one","url":"http://100.64.0.7:31415","adminToken":"srk_admin"}]}`},
			file: box(`,"near":"100.64.0.7","admin_token":"srk_admin"`), want: config.Secret("srk_admin"), runs: func(w *worker) any { return firstBox(w).AdminToken }},
	} {
		rows[row.key] = true
		t.Run(row.key, func(t *testing.T) {
			restoreRules(t)
			cli := filepath.Join(t.TempDir(), "tailscale")
			if err := os.WriteFile(cli, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			run := func(way string, args []string) *worker {
				w := ranWith(t, append([]string{"--tailscale-cli", cli}, args...)...)
				if got := row.runs(w); !reflect.DeepEqual(got, row.want) {
					t.Errorf("%s: serve runs with %v, want %v", way, got, row.want)
				}
				if strings.HasPrefix(way, "the file") && len(w.old.disagreements(w.settings)) > 0 {
					t.Errorf("%s says the same as before, and the daemon names %v", way, w.old.disagreements(w.settings))
				}
				return w
			}
			stateDir := settingsHome(t)
			sessions := []string{"--sessions", filepath.Join(stateDir, "sessions.json")}
			for name, text := range row.files {
				putFile(t, filepath.Join(stateDir, name), text)
			}
			for name, value := range row.env {
				t.Setenv(name, value)
			}
			before := append(sessions, row.args...)
			if _, _, err := (accesstoken.Store{Path: accesstoken.PathIn(stateDir)}).Mint("laptop", accesstoken.RolePeer, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err) // a public address is of no use without one
			}
			if done := run("the places from before", before).importSettings(true); done.Written == "" {
				t.Fatalf("the import stops at %q", done.Stops)
			}
			run("the file that the daemon wrote", before)

			// The file beside the places from before, which say the same, and then the file alone.
			putFile(t, config.PathIn(stateDir), row.file)
			run("the file", before)
			for name := range row.files {
				if err := os.Remove(filepath.Join(stateDir, name)); err != nil {
					t.Fatal(err)
				}
			}
			for name := range row.env {
				t.Setenv(name, "")
			}
			run("the file alone", sessions)

			// And a file that says nothing: this place counts no more.
			putFile(t, config.PathIn(stateDir), `{}`)
			if got := row.runs(ranWith(t, append([]string{"--tailscale-cli", cli}, sessions...)...)); reflect.DeepEqual(got, row.want) {
				t.Errorf("an empty file still runs with %v: the row proves nothing", got)
			}
		})
	}
	for _, missing := range settingKeys(reflect.TypeFor[config.Settings](), "") {
		if !rows[missing] {
			t.Errorf("%s is a setting without a row here", missing)
		}
	}
}

func settingKeys(of reflect.Type, at string) (keys []string) {
	for _, field := range reflect.VisibleFields(of) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		switch {
		case name == "-":
		case field.Type == reflect.TypeFor[map[string]config.Account]():
			keys = append(keys, settingKeys(reflect.TypeFor[config.Account](), name+".*.")...)
		case field.Type == reflect.TypeFor[[]config.Box]():
			keys = append(keys, settingKeys(reflect.TypeFor[config.Box](), name+".*.")...)
		default:
			keys = append(keys, at+name)
		}
	}
	return keys
}

// restoreRules puts back what serve sets for the whole process.
func restoreRules(t *testing.T) {
	budget, loading, worth, start := proxy.BudgetRouting(), proxy.ResetLoading(), proxy.AutoResetWorth(), proxy.SelfStartWeek()
	mode, nearEmpty := proxy.AutoReset()
	agent, limit := agentclaude.ResetClientUserAgent, debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		proxy.SetBudgetRouting(budget)
		proxy.SetResetLoading(loading)
		proxy.SetAutoResetWorth(worth)
		proxy.SetSelfStartWeek(start)
		proxy.SetAutoReset(mode, nearEmpty)
		agentclaude.ResetClientUserAgent = agent
		proxy.SetMemoryLimit(limit)
	})
}

// A setting is read in one place: no other file asks the environment for a name that settings_old.go reads.
func TestASettingIsReadInOnePlace(t *testing.T) {
	source, err := os.ReadFile("settings_old.go")
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	for _, name := range []string{"SUBROUTER_CLAUDE_SOCKET", "SUBROUTER_IDENTITY_ACCOUNT", "SUBROUTER_CLAUDE_CODE_VERSION", "SUBROUTER_AUTO_RESET",
		"SUBROUTER_SELF_START_WEEK", "SUBROUTER_RESERVED_ACCOUNTS", "SUBROUTER_PIN_ONLY_ACCOUNTS"} {
		if !strings.Contains(string(source), `"`+name+`"`) {
			t.Errorf("settings_old.go no longer reads %s: take it out of this list", name)
		}
		read[`Getenv("`+name+`")`] = true
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, call := range slices.Sorted(maps.Keys(read)) {
			if strings.Contains(string(text), call) {
				t.Errorf("%s: %s, which config.json would not reach", file, call)
			}
		}
	}
}

// With the file in force the shared tokens of the environment open nothing, and the daemon names what stands elsewhere and
// says something else. Without the file nothing is new.
func TestTheFileWinsAndTheDaemonNamesWhatSaysSomethingElse(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	t.Setenv("SUBROUTER_PROXY_TOKEN", "shared-proxy")
	t.Setenv("SUBROUTER_ADMIN_TOKEN", "shared-admin")
	t.Setenv("SUBROUTER_ACCOUNT_IMPORT_TOKEN", "shared-import")
	t.Setenv("SUBROUTER_AUTO_RESET", "1")
	t.Setenv("SUBROUTER_IDENTITY_ACCOUNT", "me")
	sessions := []string{"--sessions", filepath.Join(stateDir, "sessions.json")}
	before := ranWith(t, sessions...)
	if s := before.server; s.LocalProxyToken != "shared-proxy" || s.AdminToken != "shared-admin" || s.AccountImportToken != "shared-import" {
		t.Fatal("without the file the shared tokens do not count")
	}
	if report := before.settingsReport(); report.File || report.Before["claim_resets"] != "SUBROUTER_AUTO_RESET" ||
		report.Before["shared tokens"] != "SUBROUTER_PROXY_TOKEN, SUBROUTER_ADMIN_TOKEN, SUBROUTER_ACCOUNT_IMPORT_TOKEN" || len(report.Disagree)+len(report.Problems)+len(report.Waiting) > 0 {
		t.Fatalf("without the file the daemon says %+v", report)
	}

	putFile(t, config.PathIn(stateDir), `{"identity":"me","turns":7,"colour":"blue"}`)
	after := ranWith(t, sessions...)
	if s := after.server; s.LocalProxyToken+s.AdminToken+s.AccountImportToken != "" {
		t.Fatal("beside the file a shared token of the environment still counts")
	}
	report := after.settingsReport()
	if !report.File || !reflect.DeepEqual(report.Disagree, []string{"SUBROUTER_AUTO_RESET says something else than claim_resets"}) ||
		!reflect.DeepEqual(report.Problems, []string{"colour is no setting"}) || len(report.Waiting) > 0 || report.Broken != "" {
		t.Fatalf("the daemon says %+v", report)
	}

	// Changed under the running daemon: turns count at once, the rest waits, and a broken file is said while the copy counts.
	putFile(t, config.PathIn(stateDir), `{"identity":"you","turns":8}`)
	if report = after.settingsReport(); !reflect.DeepEqual(report.Waiting, []string{"identity"}) || report.Settings.Turns != 8 || report.Settings.Identity != "me" {
		t.Fatalf("after a change the daemon says %+v", report)
	}
	putFile(t, config.PathIn(stateDir), `{"identity":"me","turns":8,"accounts":{"a@example.com":{"turns":30}}}`)
	if report = after.settingsReport(); len(report.Waiting) > 0 || report.Settings.Accounts["a@example.com"].Turns != 30 {
		t.Fatalf("an account's own turns count at once, and the daemon says %+v", report)
	}
	putFile(t, config.PathIn(stateDir), `{"identity":"me","turns":8,"accounts":{"a@example.com":{"turns":30,"keep":0.1}}}`)
	if report = after.settingsReport(); !reflect.DeepEqual(report.Waiting, []string{"accounts"}) || report.Settings.Accounts["a@example.com"].Keep != 0 {
		t.Fatalf("what is kept of an account waits for the next worker, and the daemon says %+v", report)
	}
	putFile(t, config.PathIn(stateDir), `{"identity":`)
	if report = after.settingsReport(); !strings.Contains(report.Broken, "no JSON") || report.Settings.Turns != 8 {
		t.Fatalf("of a torn file the daemon says %+v", report)
	}
	again := ranWith(t, sessions...)
	if again.server.IdentityAccountID != "me" || again.settingsReport().Broken == "" {
		t.Fatalf("a new worker on a torn file runs with %q, want the last good copy's, and says %+v", again.server.IdentityAccountID, again.settingsReport())
	}
	if err := os.Remove(filepath.Join(stateDir, "config.last-good.json")); err != nil {
		t.Fatal(err)
	}
	if err := serveMustReturn(t, append(sessions, "--addr", "127.0.0.1:0")); err == nil || !strings.Contains(err.Error(), "config.json") {
		t.Fatalf("serve on a torn file with no copy: %v, want a refusal that names the file", err)
	}
}

// A token that goes from the file opens the turns of this machine at once, and one that is replaced stays good until the next
// worker. The daemon says which of the two it is.
func TestTheDaemonSaysWhatAChangeOfItsTokenDoes(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	putFile(t, config.PathIn(stateDir), `{"token":"first"}`)
	w := ranWith(t, "--sessions", filepath.Join(stateDir, "sessions.json"))
	for _, c := range []struct {
		file    string
		asked   bool
		good    []string
		waiting []string
		gone    bool
		old     bool
	}{
		{`{"token":"first"}`, true, []string{"first"}, nil, false, false},
		{`{"token":"second"}`, true, []string{"first", "second"}, []string{"token"}, false, true},
		{`{"token":"third"}`, true, []string{"first", "second", "third"}, []string{"token"}, false, true},
		{`{"tokn":"third"}`, false, []string{"first", "second", "third"}, nil, true, false},
		{`{"token":"first"}`, true, []string{"first", "second", "third"}, nil, false, true},
	} {
		putFile(t, config.PathIn(stateDir), c.file)
		if asked, good := w.machineTokens(); asked != c.asked || !slices.Equal(good, c.good) {
			t.Errorf("%s: a token is asked: %v, and %q are good; want %v and %q", c.file, asked, good, c.asked, c.good)
		}
		if report := w.settingsReport(); !slices.Equal(report.Waiting, c.waiting) || report.TokenGone != c.gone || report.OldTokenGood != c.old || (report.Settings.Token == "") != c.gone {
			t.Errorf("%s: the daemon says %+v", c.file, report)
		}
	}
}

// A worker that cannot tell which address its supervisor opens says so, and names no address in its place.
func TestAnAddressThatCannotBeToldIsNotMadeUp(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	t.Setenv(inheritedListenerFDEnv, "3") // and the parent of this test is no supervisor
	for _, file := range []string{"", `{"turns":7}`} {
		if file != "" {
			putFile(t, config.PathIn(stateDir), file)
		}
		w := &worker{}
		if err := w.readFlags([]string{"--addr", "/x/worker.sock"}); err != nil {
			t.Fatal(err)
		}
		if err := w.readSettings(); err != nil {
			t.Fatal(err)
		}
		if report := w.settingsReport(); report.Untold == "" || file == "" && report.Settings.Listen != "" || len(report.Before) > 0 {
			t.Errorf("with the file %q the daemon says %+v", file, report)
		}
	}
}

// No page and no log of the daemon holds a token of the file.
func TestNoTokenOfTheFileIsSaid(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	log := captureDefaultLog(t)
	putFile(t, config.PathIn(stateDir), `{"token":"s3cret-own","boxes":[{"name":"one","address":"https://203.0.113.5:31416","token":"s3cret-peer","admin_token":"s3cret-admin"},{"name":"two","address":"nowhere","token":"s3cret-two"},{"name":"three","address":"https://203.0.113.6:31416","token":"s3cret three"}]}`)
	w := ranWith(t, "--sessions", filepath.Join(stateDir, "sessions.json"))
	page, err := json.Marshal(w.settingsReport())
	if err != nil {
		t.Fatal(err)
	}
	if said := string(page) + log.String() + fmt.Sprintf("%v %+v %#v", w.settings, w.settings, w.settings); strings.Contains(said, "s3cret") {
		t.Fatalf("a token is said:\n%s", said)
	}
	if len(w.settings.Boxes) != 1 || len(w.settingsReport().Problems) != 2 {
		t.Fatalf("boxes %v, problems %q; want the one good box, and a word on each of the two others", w.settings.Boxes, w.settingsReport().Problems)
	}
}

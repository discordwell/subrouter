package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/internal/tailnet"
)

// settingsHome is an empty machine for one row: its own home and no variable of any setting.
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
			w.claudeSock = newClaudeSocket(w.settings.ClaudeSocket, w.claudeSocketEnv)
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

func onePeer(w *worker) config.Box {
	peers := w.server.PeerSet.Peers()
	if len(peers) != 1 {
		return config.Box{Name: fmt.Sprintf("%d boxes", len(peers))}
	}
	return peers[0].Box
}

// Every setting has a row here: how the file says it, and what serve then runs with. A field of config.Settings, config.Account or
// config.Box without a row fails the test.
func TestServeRunsWithEachSettingOfTheFile(t *testing.T) {
	box := func(more string) string {
		return `{"boxes":[{"name":"one","address":"https://203.0.113.5:31416","token":"srk_peer","pin":"` + testPin + `"` + more + `}]}`
	}
	rows := map[string]bool{}
	firstBox := func(w *worker) config.Box { return append(w.boxes(), config.Box{})[0] }
	gate := func(w *worker) (gate struct {
		Limit      int            `json:"limit"`
		PerAccount map[string]int `json:"per_account"`
	}) {
		page, ask := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://127.0.0.1/_subrouter/traffic", nil)
		ask.RemoteAddr = "127.0.0.1:4711"
		w.server.Handler().ServeHTTP(page, ask)
		var traffic map[string]json.RawMessage
		if json.Unmarshal(page.Body.Bytes(), &traffic) != nil || json.Unmarshal(traffic["admission"], &gate) != nil {
			t.Fatalf("the page of the traffic says %d %s", page.Code, page.Body)
		}
		return gate
	}
	for _, row := range []struct {
		key  string
		file string
		want any
		runs func(w *worker) any
	}{
		{key: "listen", file: `{"listen":"127.0.0.1:4444"}`, want: "127.0.0.1:4444",
			runs: func(w *worker) any { return *w.addr }},
		{key: "public_listen", file: `{"public_listen":"0.0.0.0:31416"}`, want: "0.0.0.0:31416",
			runs: func(w *worker) any { return *w.publicAddr }},
		{key: "public_admin", file: `{"public_admin":true}`, want: true,
			runs: func(w *worker) any { return w.server.PublicAdmin }},
		{key: "token", file: `{"token":"own-token"}`,
			want: "own-token", runs: func(w *worker) any {
				asked, good := w.server.MachineTokens()
				if asked != (len(good) > 0) {
					return fmt.Sprint(asked, good)
				}
				return strings.Join(good, " and ")
			}},
		{key: "tailscale_access",
			file: `{"tailscale_access":{"users":["me@example.com"],"tags":["tag:ops"]}}`, want: []string{"me@example.com", "tag:ops"},
			runs: func(w *worker) any {
				a, _ := w.server.TailnetAuth.(*tailnet.Authorizer)
				if a == nil {
					return nil
				}
				return append(slices.Clone(a.Users), a.Tags...)
			}},
		{key: "claude_socket", file: `{"claude_socket":"/tmp/x/claude.sock"}`, want: "/tmp/x/claude.sock true",
			runs: func(w *worker) any {
				if w.claudeSock == nil {
					return ""
				}
				return fmt.Sprint(w.claudeSock.path, " ", w.server.IdentityPinRequired)
			}},
		{key: "identity", file: `{"identity":"me"}`, want: "me",
			runs: func(w *worker) any { return w.server.IdentityAccountID }},
		{key: "claim_resets", file: `{"claim_resets":true}`, want: "real true",
			runs: func(*worker) any { mode, nearEmpty := proxy.AutoReset(); return fmt.Sprint(mode, " ", nearEmpty) }},
		{key: "start_codex_weeks", file: `{"start_codex_weeks":true}`, want: true,
			runs: func(*worker) any { return proxy.SelfStartWeek() }},
		{key: "spare_scarce_models", file: `{"spare_scarce_models":"off"}`, want: "off",
			runs: func(w *worker) any { return config.InForce().SpareScarceModels }},
		{key: "memory", file: `{"memory":"2500MiB"}`, want: config.Size(2500 << 20),
			runs: func(*worker) any { return config.Size(debug.SetMemoryLimit(-1)) }},
		{key: "turns_per_account", file: `{"turns_per_account":12}`, want: 12, runs: func(w *worker) any { return gate(w).Limit }},
		{key: "chats_per_account", file: `{"chats_per_account":24}`, want: 24, runs: func(*worker) any { return config.InForce().ChatsPerAccount }},
		{key: "most_chats_per_account", file: `{"most_chats_per_account":40}`, want: 40, runs: func(*worker) any { return config.InForce().MostChats() }},
		{key: "last_day", file: `{"last_day":"36h"}`, want: 36.0, runs: func(*worker) any { return config.InForce().LastDay.Hours() }},
		{key: "chat_stays_warm", file: `{"chat_stays_warm":"2h"}`, want: 2.0, runs: func(*worker) any { return config.InForce().ChatStaysWarm.Hours() }},
		{key: "wait_for_boxes", file: `{"wait_for_boxes":"3m"}`, want: 3 * time.Minute, runs: func(*worker) any { return relay.AskFor() }},
		{key: "claim_under", file: `{"claim_under":0.05}`, want: 0.05, runs: func(*worker) any { return config.InForce().ClaimUnder }},
		{key: "claim_before_expiry", file: `{"claim_before_expiry":"2h"}`, want: 2.0, runs: func(*worker) any { return config.InForce().ClaimBeforeExpiry.Hours() }},
		{key: "claude_code_version", file: `{"claude_code_version":"9.8.7"}`,
			want: "claude-cli/9.8.7 (external, cli)", runs: func(*worker) any { return agentclaude.ResetClientUserAgent }},
		{key: "log_level", file: `{"log_level":"debug"}`, want: slog.LevelDebug, runs: func(*worker) any { return daemonLevel.Level() }},
		{key: "accounts.*.keep", file: `{"accounts":{"work@example.com":{"keep":0.1}}}`,
			want: map[string]float64{"work@example.com": 0.1}, runs: func(w *worker) any { return w.server.AccountReserves() }},
		{key: "accounts.*.pinned_only", file: `{"accounts":{"work@example.com":{"pinned_only":true}}}`,
			want: true, runs: func(w *worker) any { return w.accountRef.PinOnlyAccount("work@example.com") }},
		{key: "accounts.*.turns", file: `{"accounts":{"work@example.com":{"turns":30}}}`,
			want: []int{30}, runs: func(w *worker) any { return slices.Collect(maps.Values(gate(w).PerAccount)) }},
		{key: "boxes.*.name", file: box(""), want: "one", runs: func(w *worker) any { return onePeer(w).Name }},
		{key: "boxes.*.address", file: box(""), want: "https://203.0.113.5:31416", runs: func(w *worker) any { return onePeer(w).Address }},
		{key: "boxes.*.pin", file: box(""), want: testPin, runs: func(w *worker) any { return onePeer(w).Pin }},
		{key: "boxes.*.token", file: box(""), want: "srk_peer", runs: func(w *worker) any { return string(onePeer(w).Token) }},
		{key: "boxes.*.near", file: box(`,"near":"100.64.0.7"`), want: "100.64.0.7",
			runs: func(w *worker) any { return firstBox(w).Near }},
		{key: "boxes.*.ssh", file: box(`,"ssh":"admin@one"`), want: "admin@one",
			runs: func(w *worker) any { return firstBox(w).SSH }},
		{key: "boxes.*.shares_clients", file: box(`,"shares_clients":true`), want: true,
			runs: func(w *worker) any { return onePeer(w).SharesClients }},
		{key: "boxes.*.admin_token",
			file: box(`,"admin_token":"srk_admin"`), want: config.Secret("srk_admin"), runs: func(w *worker) any { return firstBox(w).AdminToken }},
	} {
		rows[row.key] = true
		t.Run(row.key, func(t *testing.T) {
			restoreRules(t)
			cli := filepath.Join(t.TempDir(), "tailscale")
			if err := os.WriteFile(cli, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			stateDir := settingsHome(t)
			run := func(file string) *worker {
				putFile(t, config.PathIn(stateDir), file)
				return ranWith(t, "--tailscale-cli", cli, "--sessions", filepath.Join(stateDir, "sessions.json"))
			}
			if _, _, err := (accesstoken.Store{Path: accesstoken.PathIn(stateDir)}).Mint("laptop", accesstoken.RolePeer, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err) // a public address is of no use without one
			}
			if got := row.runs(run(row.file)); !reflect.DeepEqual(got, row.want) {
				t.Errorf("serve runs with %v, want %v", got, row.want)
			}
			w := run(`{}`)
			if got := row.runs(w); reflect.DeepEqual(got, row.want) {
				t.Errorf("an empty file still runs with %v: the row proves nothing", got)
			}
			// The same change under a daemon that runs: it counts, or the daemon says that it waits for the next worker.
			key, _, _ := strings.Cut(row.key, ".")
			putFile(t, config.PathIn(stateDir), row.file)
			waits := w.settingsReport().Waiting
			if got := row.runs(w); reflect.DeepEqual(got, row.want) != config.AtOnce(key) || slices.Contains(waits, key) == config.AtOnce(key) {
				t.Errorf("changed under a daemon that runs, it goes by %v, and says that %q wait", got, waits)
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
		case field.Anonymous:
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
	worth, start := proxy.AutoResetWorth(), proxy.SelfStartWeek()
	mode, nearEmpty := proxy.AutoReset()
	agent, limit, level := agentclaude.ResetClientUserAgent, debug.SetMemoryLimit(-1), daemonLevel.Level()
	t.Cleanup(func() {
		config.Enforce(config.Default().Rules)
		daemonLevel.Set(level)
		proxy.SetAutoResetWorth(worth)
		proxy.SetSelfStartWeek(start)
		proxy.SetAutoReset(mode, nearEmpty)
		agentclaude.ResetClientUserAgent = agent
		debug.SetMemoryLimit(limit)
	})
}

// Until 2026-12-28 log_level changed nothing: the daemon's log kept the level of the environment, which serve calls a setting that does
// not count.
func TestTheLogSaysAsMuchAsTheFileWants(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	logger, flags, out := slog.Default(), log.Flags(), log.Writer()
	t.Cleanup(func() { slog.SetDefault(logger); log.SetFlags(flags); log.SetOutput(out) })
	t.Setenv("SUBROUTER_LOG_MAX_MB", "0")
	t.Setenv("SUBROUTER_LOG_LEVEL", "error")
	leave := configureDaemonLog([]string{"serve"})
	t.Cleanup(leave)
	says := func(level slog.Level) bool { return slog.Default().Enabled(t.Context(), level) }

	putFile(t, config.PathIn(stateDir), `{"log_level":"debug"}`)
	w := ranWith(t, "--sessions", filepath.Join(stateDir, "sessions.json"))
	if !says(slog.LevelDebug) {
		t.Error("the file asks for debug, and the daemon writes no such line")
	}
	putFile(t, config.PathIn(stateDir), `{"log_level":"warn"}`)
	if w.takeSettings(); says(slog.LevelInfo) || !says(slog.LevelWarn) {
		t.Error("a change to warn does not reach the log of the daemon that runs")
	}
}

// Each place where a setting stood before. One that still says something keeps serve from its start on a machine without
// config.json, and beside the file it does not count and is named in the log.
func TestServeDoesNotStartWithLessThanItHad(t *testing.T) {
	type place struct {
		name string
		args []string
		put  func(t *testing.T, stateDir string)
	}
	places := []place{{name: "--addr", args: []string{"--addr", "127.0.0.1:4444"}}, {name: "--public-addr", args: []string{"--public-addr", "0.0.0.0:31416"}}}
	// The names stand here again: a test that asks the program for its list does not see what is missing there.
	for _, name := range strings.Fields("--unix-socket --tailscale-auth-users --tailscale-auth-tags --admin-token --account-import-token") {
		places = append(places, place{name: name, args: []string{name, "x"}})
	}
	for _, name := range strings.Fields("--public-admin --tailscale-auth") {
		places = append(places, place{name: name, args: []string{name}})
	}
	for _, name := range strings.Fields(`GOMEMLIMIT SUBROUTER_CLAUDE_SOCKET SUBROUTER_IDENTITY_ACCOUNT SUBROUTER_CLAUDE_CODE_VERSION SUBROUTER_LOG_LEVEL
		SUBROUTER_PUBLIC_ADMIN SUBROUTER_TAILSCALE_AUTH SUBROUTER_AUTO_RESET SUBROUTER_SELF_START_WEEK SUBROUTER_RESERVED_ACCOUNTS
		SUBROUTER_PIN_ONLY_ACCOUNTS SUBROUTER_PEER_TAILNET SUBROUTER_SHARED_CLIENTS SUBROUTER_REMOTE_POOLS_FILE SUBROUTER_REMOTE_POOL
		SUBROUTER_PROXY_TOKEN SUBROUTER_PROXY_TOKEN_FILE SUBROUTER_ADMIN_TOKEN SUBROUTER_ADMIN_TOKEN_FILE SUBROUTER_ACCOUNT_IMPORT_TOKEN
		SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE`) {
		places = append(places, place{name: name, put: func(t *testing.T, _ string) { t.Setenv(name, "1") }})
	}
	for name, text := range map[string]string{"admission.json": `{"limit":12}`, "peers.json": `{"peers":[]}`, "codex/servers.json": `{}`,
		"cloud.json": `{"version":1,"localProxyToken":"own-token"}`} {
		places = append(places, place{name: name, put: func(t *testing.T, stateDir string) { putFile(t, filepath.Join(stateDir, name), text) }})
	}
	for _, place := range places {
		t.Run(place.name, func(t *testing.T) {
			restoreRules(t)
			stateDir := settingsHome(t)
			log := captureDefaultLog(t)
			start := func() (*worker, error) {
				w := &worker{}
				if err := w.readFlags(append([]string{"--sessions", filepath.Join(stateDir, "sessions.json")}, place.args...)); err != nil {
					t.Fatal(err)
				}
				return w, w.readSettings()
			}
			if w, err := start(); place.put != nil && err != nil {
				t.Fatalf("an empty machine does not start: %v", err)
			} else if place.put != nil && !reflect.DeepEqual(w.settings, config.Default()) {
				t.Fatalf("an empty machine runs with %+v", w.settings)
			}
			if place.put != nil {
				place.put(t, stateDir)
			}
			if _, err := start(); err == nil || !strings.Contains(err.Error(), "("+place.name+")") || !strings.Contains(err.Error(), "sr config import --write") {
				t.Fatalf("without config.json: %v, want a refusal that names %s and the way out", err, place.name)
			}
			if config.Exists(stateDir) {
				t.Fatal("the refusal wrote a config.json")
			}
			good := filepath.Join(stateDir, "config.last-good.json")
			putFile(t, good, `{"identity":"me"}`) // while config.json is gone, this is it
			if w, err := start(); err != nil || w.settings.Identity != "me" || w.settingsReport().Broken == "" {
				t.Fatalf("beside a good copy alone serve runs with %+v (%v), and must say what is wrong", w.settings, err)
			}
			if err := os.Remove(good); err != nil {
				t.Fatal(err)
			}
			putFile(t, config.PathIn(stateDir), `{}`)
			w, err := start()
			if err != nil || !reflect.DeepEqual(w.settings, config.Default()) {
				t.Fatalf("beside an empty config.json serve runs with %+v (%v)", w.settings, err)
			}
			if !strings.Contains(log.String(), "not read") || !strings.Contains(log.String(), place.name) || strings.Contains(log.String(), "own-token") {
				t.Fatalf("the log does not name %s, or says a token: %s", place.name, log)
			}
		})
	}
}

// A machine whose settings stand in its service, in whatever form, gets no config.json from anybody: it would switch them off.
func TestNobodyBeginsAFileOverWhatTheServiceSays(t *testing.T) {
	const word = "<string>%s</string>"
	plist := func(args, env map[string]string) string {
		text := `<?xml version="1.0"?><plist version="1.0"><dict><key>Label</key><string>x</string><key>ProgramArguments</key><array><string>/x/subrouter</string><string>serve</string>`
		for name, value := range args {
			text += fmt.Sprintf(word+word, name, value)
		}
		text += `</array><key>EnvironmentVariables</key><dict><key>HOME</key><string>/x</string>`
		for name, value := range env {
			text += "<key>" + name + "</key>" + fmt.Sprintf(word, value)
		}
		return text + `</dict></dict></plist>`
	}
	one := func(name, value string) map[string]string { return map[string]string{name: value} }
	for name, c := range map[string]struct {
		plist, workerConfig, defaults string
		says                          string // the place that each refusal names; "" where nothing would be lost
	}{
		"a variable of the plist":           {plist: plist(nil, one("SUBROUTER_IDENTITY_ACCOUNT", "me")), says: "SUBROUTER_IDENTITY_ACCOUNT"},
		"an address in the plist":           {plist: plist(one("--addr", "127.0.0.1:4000"), nil), says: "--addr"},
		"the default address in the plist":  {plist: plist(one("--addr", "127.0.0.1:31415"), nil)},
		"a public address in the plist":     {plist: plist(one("--public-addr", "0.0.0.0:31416"), nil), says: "--public-addr"},
		"a variable of the worker's config": {plist: plist(one("--worker-config", "WORKER"), nil), workerConfig: `{"args":[],"env":{"SUBROUTER_AUTO_RESET":"1"}}`, says: "SUBROUTER_AUTO_RESET"},
		"a flag of the worker's config":     {plist: plist(one("--worker-config", "WORKER"), nil), workerConfig: `{"args":["serve","--tailscale-auth"]}`, says: "--tailscale-auth"},
		"a worker's config that is torn":    {plist: plist(one("--worker-config", "WORKER"), nil), workerConfig: `{"args":`, says: "worker-config.json"},
		"another daemon's plist":            {plist: plist(nil, map[string]string{"SUBROUTER_IDENTITY_ACCOUNT": "me", "SUBROUTER_STATE_DIR": "/x/elsewhere"})},
		"a variable of the unit":            {defaults: "SUBROUTER_RESERVED_ACCOUNTS=me\n", says: "SUBROUTER_RESERVED_ACCOUNTS"},
		"a public address of the unit":      {defaults: "SUBROUTER_EXTRA_ARGS=\"--fetch-usage=false --public-addr 0.0.0.0:31416\"\n", says: "--public-addr"},
		"a unit that says nothing":          {defaults: "SUBROUTER_ADDR=127.0.0.1:31415\nSUBROUTER_EXTRA_ARGS=\"--fetch-usage=false\"\n"},
	} {
		t.Run(name, func(t *testing.T) {
			daemonSays(t, proxy.SettingsReport{}, true, nil)
			etc, service := systemdEtcDir, systemdServiceHome
			t.Cleanup(func() { systemdEtcDir, systemdServiceHome = etc, service })
			machine := func() (home, stateDir string) {
				home = sandboxHostConfig(t)
				systemdEtcDir, systemdServiceHome = t.TempDir(), t.TempDir()
				if stateDir = filepath.Join(home, ".subrouter"); c.defaults != "" {
					stateDir = systemdServiceHome
					putFile(t, filepath.Join(systemdEtcDir, "default", "subrouter"), c.defaults)
				} else {
					putFile(t, filepath.Join(home, "worker-config.json"), c.workerConfig)
					putFile(t, launchAgentPath(home, defaultDaemonLabel), strings.ReplaceAll(c.plist, "WORKER", filepath.Join(home, "worker-config.json")))
				}
				t.Setenv("SUBROUTER_STATE_DIR", stateDir)
				return home, stateDir
			}
			sr := func(args ...string) func(string, string) error {
				return func(string, string) error {
					return srRunner{program: "sr", in: strings.NewReader("srk_x\n"), out: io.Discard, errOut: io.Discard}.run(t.Context(), args)
				}
			}
			commands := map[string]func(home, stateDir string) error{
				"sr config set": sr("config", "set", "log_level", "debug"),
				"sr box add":    sr("box", "add", "one", "--address", "https://203.0.113.5:31416", "--token-file", "-"),
				"sr setup":      func(string, string) error { return beginWithToken() },
			}
			if c.defaults != "" {
				commands["install-systemd"] = func(_, stateDir string) error {
					unit, err := parseInstallSystemdArgs([]string{"--home", stateDir})
					if err != nil {
						return err
					}
					return errors.Join(systemdListen(unit, true), systemdListen(unit, false))
				}
			} else {
				commands["install-daemon"] = func(home, _ string) error {
					return installDaemonWithConfig(testDaemonConfig(home), home, commandRunner{})
				}
			}
			if strings.HasPrefix(name, "another") { // install-daemon goes by that daemon's folder
				delete(commands, "install-daemon")
			}
			for command, run := range commands {
				home, stateDir := machine()
				err := run(home, stateDir)
				if c.says == "" && err != nil {
					t.Errorf("%s is refused where nothing would be lost: %v", command, err)
				}
				if c.says != "" && (err == nil || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), "sr config import --write") || config.Exists(stateDir)) {
					t.Errorf("%s: %v, and there is a config.json: %t; want a refusal that names %s", command, err, config.Exists(stateDir), c.says)
				}
			}
		})
	}
}

// deploy-laptop.sh knows a build that refuses such a machine by these words, and asks it before it changes anything.
func TestTheLaptopsDeployKnowsTheRefusal(t *testing.T) {
	script, err := os.ReadFile("../../ops/deploy/macos/laptop-deploy-lib.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, asks, _ := strings.Cut(string(script), "\nnot_moved() {")
	asks, _, _ = strings.Cut(asks, "\n}")
	words := regexp.MustCompile(`grep -aq '([^']+)'|\*"([^"]+)"\*`).FindAllStringSubmatch(asks, -1)
	refusal := oldPlaces{flags: map[string]string{"public-addr": "0.0.0.0:31416"}, stateDir: t.TempDir()}.notWithLess()
	if len(words) != 2 || refusal == nil {
		t.Fatalf("the script looks for %q, and the refusal is %v", words, refusal)
	}
	for _, word := range words {
		if !strings.Contains(refusal.Error(), word[1]+word[2]) {
			t.Errorf("the script looks for %q in: %v", word[1]+word[2], refusal)
		}
	}
}

// A shared administrator's token on the command line opens nothing, and is no reason to take everybody for the administrator.
func TestASharedTokenOfAFlagOpensNothing(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	putFile(t, config.PathIn(stateDir), `{}`)
	flags := []string{"--sessions", filepath.Join(stateDir, "sessions.json"), "--admin-token", "s3cret-shared", "--account-import-token", "s3cret-import"}
	w := &worker{}
	if err := w.readFlags(flags); err != nil {
		t.Fatal(err)
	}
	if err := w.readSecrets(); err == nil || !strings.Contains(err.Error(), "--role admin") || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("with no administrator: %v, want a refusal that says how to make one", err)
	}
	named, _, err := (accesstoken.Store{Path: accesstoken.PathIn(stateDir)}).Mint("me", accesstoken.RoleAdmin, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	handler := ranWith(t, flags...).server.Handler()
	for token, refused := range map[string]bool{"s3cret-shared": true, "s3cret-import": true, named: false} {
		request := httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts?account=nobody&confirm=nobody", nil)
		request.RemoteAddr = "100.64.0.9:5555"
		request.Header.Set("Authorization", "Bearer "+token)
		answer := httptest.NewRecorder()
		if handler.ServeHTTP(answer, request); (answer.Code == http.StatusUnauthorized) != refused {
			t.Errorf("a token of %d letters is answered %d; refused: want %t", len(token), answer.Code, refused)
		}
	}
}

// What the service still says against the file is named where a person looks, when it costs something or leaves a door open.
func TestTheDaemonNamesWhatTheServiceStillSays(t *testing.T) {
	for name, c := range map[string]struct {
		file, reset, public string // what config.json, SUBROUTER_AUTO_RESET and a supervisor's --public-addr say
		names               []string
	}{
		"claims that somebody turned off": {file: `{"claim_resets":true}`, reset: "0", names: []string{"claim_resets", "SUBROUTER_AUTO_RESET"}},
		"claims that somebody turned on":  {file: `{}`, reset: "1", names: []string{"claim_resets", "SUBROUTER_AUTO_RESET"}},
		"the same twice":                  {file: `{"claim_resets":true,"public_listen":"0.0.0.0:31416"}`, reset: "1", public: "0.0.0.0:31416"},
		"nothing":                         {file: `{"claim_resets":true}`},
		"an address that stays open":      {file: `{}`, public: "0.0.0.0:31416", names: []string{"public_listen", "0.0.0.0:31416", "--public-addr"}},
		"an address beside the file's":    {file: `{"public_listen":"0.0.0.0:31417"}`, public: "0.0.0.0:31416", names: []string{"public_listen", "0.0.0.0:31416"}},
	} {
		t.Run(name, func(t *testing.T) {
			restoreRules(t)
			stateDir := settingsHome(t)
			putFile(t, config.PathIn(stateDir), c.file)
			t.Setenv("SUBROUTER_AUTO_RESET", c.reset)
			args := []string{"--sessions", filepath.Join(stateDir, "sessions.json")}
			if c.public != "" {
				t.Setenv(publicListenerFDEnv, "9")
				args = append(args, "--public-addr", c.public)
			}
			w := ranWith(t, args...)
			said := strings.Join(settingsNotes(w.settingsReport(), "sr"), "\n")
			for _, word := range c.names {
				if !strings.Contains(said, word) {
					t.Errorf("sr status lacks %s: %q", word, said)
				}
			}
			if len(c.names) == 0 && said != "" {
				t.Errorf("sr status warns of nothing: %q", said)
			}
			if c.public != "" && *w.publicAddr == "" {
				t.Error("the address that the supervisor hands over counts as none")
			}
		})
	}
}

// An address that the service file and config.json name alike is no setting that is left out.
func TestAnAddressThatBothNameIsNoWarning(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	putFile(t, config.PathIn(stateDir), `{"listen":"127.0.0.1:4444","public_listen":"0.0.0.0:31416"}`)
	for public, warns := range map[string]bool{"0.0.0.0:31416": false, "0.0.0.0:31417": true} {
		log, w := captureDefaultLog(t), &worker{}
		if err := w.readFlags([]string{"--addr", "127.0.0.1:4444", "--public-addr", public}); err != nil {
			t.Fatal(err)
		}
		if err := w.readSettings(); err != nil {
			t.Fatal(err)
		}
		if said := log.String(); strings.Contains(said, "not read") != warns || strings.Contains(said, "--addr") {
			t.Errorf("with the public address %s in the unit the log says %q", public, said)
		}
	}
}

// The programs of this machine look for its daemon at the port that config.json names.
func TestSrFindsTheDaemonAtThePortOfTheFile(t *testing.T) {
	stateDir := settingsHome(t)
	for listen, want := range map[string]string{
		"127.0.0.1:4444": "http://127.0.0.1:4444/v1", "0.0.0.0:4444": "http://127.0.0.1:4444/v1", ":4444": "http://127.0.0.1:4444/v1",
		"100.64.0.7:4444": "http://127.0.0.1:31415/v1", config.DefaultListen: "http://127.0.0.1:31415/v1",
	} {
		putFile(t, config.PathIn(stateDir), `{"listen":"`+listen+`"}`)
		if got := localBaseURL(); got != want {
			t.Errorf("listen %s: %s, want %s", listen, got, want)
		}
	}
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:5555/v1")
	if got := localBaseURL(); got != "http://127.0.0.1:5555/v1" {
		t.Errorf("the environment names another, and sr goes to %s", got)
	}
}

// No other file of this package asks the environment for a setting that config.json has.
func TestASettingIsReadInOnePlace(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "serve_secrets.go" || file == "daemon_log.go" || file == "settings_moved.go" { // a server of tenants has its tokens there, a supervisor its log level, and an old one is compared
			continue
		}
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range movedVariables {
			if call := `Getenv("SUBROUTER_` + name + `")`; strings.Contains(string(text), call) {
				t.Errorf("%s: %s, which config.json would not reach", file, call)
			}
		}
	}
}

// What the daemon says of its file: what is no setting, what waits for the next worker, and what is broken.
func TestTheDaemonSaysWhatItsFileDoes(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	sessions := []string{"--sessions", filepath.Join(stateDir, "sessions.json")}
	putFile(t, config.PathIn(stateDir), `{"identity":"me","turns_per_account":7,"colour":"blue"}`)
	after := ranWith(t, sessions...)
	report := after.settingsReport()
	if !reflect.DeepEqual(report.Problems, []string{"colour is no setting"}) || len(report.Waiting) > 0 || report.Broken != "" {
		t.Fatalf("the daemon says %+v", report)
	}

	// Changed under the running daemon: the numbers count at once, who it is waits, and a broken file is said while the copy counts.
	log := captureDefaultLog(t)
	putFile(t, config.PathIn(stateDir), `{"identity":"you","turns_per_account":8}`)
	if report = after.settingsReport(); !reflect.DeepEqual(report.Waiting, []string{"identity"}) || report.Settings.TurnsPerAccount != 8 || report.Settings.Identity != "me" {
		t.Fatalf("after a change the daemon says %+v", report)
	}
	for range 3 {
		after.takeSettings()
	}
	if said := log.String(); strings.Count(said, `setting=turns_per_account from=7 to=8`) != 1 || strings.Count(said, "settings=identity") != 1 {
		t.Fatalf("each change is said once in the log, which has:\n%s", said)
	}
	putFile(t, config.PathIn(stateDir), `{"identity":"me","turns_per_account":8}`)
	after.takeSettings()
	putFile(t, config.PathIn(stateDir), `{"identity":`)
	if report = after.settingsReport(); !strings.Contains(report.Broken, "no JSON") || report.Settings.TurnsPerAccount != 8 {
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
	// A first token waits for the next worker: the agents that run have none.
	putFile(t, config.PathIn(stateDir), `{}`)
	none := ranWith(t, "--sessions", filepath.Join(stateDir, "sessions.json"))
	putFile(t, config.PathIn(stateDir), `{"token":"first"}`)
	if asked, _ := none.machineTokens(); asked || !slices.Equal(none.settingsReport().Waiting, []string{"token"}) {
		t.Errorf("a daemon that started without a token asks for the first one: %v, and waits with %q", asked, none.settingsReport().Waiting)
	}
}

// A worker that cannot tell which address its supervisor opens says so.
func TestAnAddressThatCannotBeToldIsSaid(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	t.Setenv(inheritedListenerFDEnv, "3") // and the parent of this test is no supervisor
	for _, file := range []string{"", `{"turns_per_account":7}`} {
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
		if report := w.settingsReport(); report.Untold == "" {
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

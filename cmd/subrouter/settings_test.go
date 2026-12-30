package main

import (
	"cmp"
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
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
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
		{key: "host_id", file: `{"host_id":"here"}`, want: "here", runs: func(w *worker) any {
			path := filepath.Join(accounts.DefaultCodexStoreForReadOnlyInspection().Dir, "me@example.com.json")
			if _, err := os.Stat(path); err != nil {
				putFile(t, path, `{"email":"me@example.com","auth":{"tokens":{"refresh_token":"r"}}}`)
				w.apply(*w.inForce.Load())
			}
			w.takeSettings()
			body, _ := os.ReadFile(path)
			_, host, _ := strings.Cut(string(body), `"host": "`)
			host, _, _ = strings.Cut(host, `"`)
			_ = os.Remove(path)
			return host
		}},
		{key: "claim_resets", file: `{"claim_resets":true}`, want: "real",
			runs: func(*worker) any { return proxy.AutoReset().String() }},
		{key: "start_codex_weeks", file: `{"start_codex_weeks":true}`, want: true,
			runs: func(*worker) any { return proxy.SelfStartWeek() }},
		{key: "spare_scarce_models", file: `{"spare_scarce_models":"off"}`, want: "off",
			runs: func(w *worker) any { return config.InForce().SpareScarceModels }},
		{key: "pay_when_plans_are_spent", file: `{"pay_when_plans_are_spent":"on"}`, want: true,
			runs: func(w *worker) any { return config.InForce().Pays(func() bool { return true }) }},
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
		{key: "capacity_wait", file: `{"capacity_wait":"8m"}`, want: 8.0, runs: func(*worker) any { return config.InForce().CapacityWait.Minutes() }},
		{key: "capacity_pause", file: `{"capacity_pause":"2s"}`, want: 2.0, runs: func(*worker) any { return config.InForce().CapacityPause.Seconds() }},
		{key: "capacity_keeps_over", file: `{"capacity_keeps_over":100}`, want: 100, runs: func(*worker) any { return config.InForce().CapacityKeepsOver }},
		{key: "capacity_accounts", file: `{"capacity_accounts":1}`, want: 1, runs: func(*worker) any { return config.InForce().CapacityAccounts }},
		{key: "capacity_mark", file: `{"capacity_mark":"5m"}`, want: 5.0, runs: func(*worker) any { return config.InForce().CapacityMark.Minutes() }},
		{key: "overload_wait", file: `{"overload_wait":"8m"}`, want: 8.0, runs: func(*worker) any { return config.InForce().OverloadWait.Minutes() }},
		{key: "overload_pause", file: `{"overload_pause":"2s"}`, want: 2.0, runs: func(*worker) any { return config.InForce().OverloadPause.Seconds() }},
		{key: "clients_choose_waits", file: `{"clients_choose_waits":"on"}`, want: "on", runs: func(*worker) any { return config.InForce().ClientsChooseWaits }},
		{key: "codex_moves_at_capacity", file: `{"codex_moves_at_capacity":"off"}`, want: "off", runs: func(*worker) any { return config.InForce().CodexMovesAtCapacity }},
		{key: "bedrock_hour_cache", file: `{"bedrock_hour_cache":"off"}`, want: "off", runs: func(*worker) any { return config.InForce().BedrockHourCache }},
		{key: "codex_shared_daemon", file: `{"codex_shared_daemon":"off"}`, want: "off", runs: func(w *worker) any { return w.inForce.Load().CodexSharedDaemon }}, // sr itself goes by these two
		{key: "codex_chatgpt_auth", file: `{"codex_chatgpt_auth":"on"}`, want: "on", runs: func(w *worker) any { return w.inForce.Load().CodexChatGPTAuth }},
		{key: "shared_servers", file: `{"shared_servers":[{"name":"guests","address":"https://router.example.com","tenant_key":"` + testTenantKey + `"}]}`, want: 1, runs: func(w *worker) any { return len(w.inForce.Load().SharedServers) }},
		{key: "works_on", file: `{"shared_servers":[{"name":"guests","address":"https://router.example.com","tenant_key":"` + testTenantKey + `"}],"works_on":"guests"}`, want: "guests", runs: func(w *worker) any { return w.inForce.Load().WorksOn }},
		{key: "claude_code_version", file: `{"claude_code_version":"9.8.7"}`,
			want: "claude-cli/9.8.7 (external, cli)", runs: func(*worker) any { return agentclaude.ResetClientUserAgent }},
		{key: "status_line", file: `{"status_line":"on"}`, want: "on", runs: func(w *worker) any { return w.inForce.Load().StatusLine }}, // sr itself goes by it
		{key: "log_level", file: `{"log_level":"debug"}`, want: slog.LevelDebug, runs: func(*worker) any { return daemonLevel.Level() }},
		{key: "accounts.*.keep", file: `{"accounts":{"work@example.com":{"keep":0.1}}}`,
			want: map[string]float64{"work@example.com": 0.1}, runs: func(w *worker) any { return w.server.AccountReserves() }},
		{key: "accounts.*.pinned_only", file: `{"accounts":{"work@example.com":{"pinned_only":true}}}`,
			want: true, runs: func(w *worker) any { return w.accountRef.PinOnlyAccount("work@example.com") }},
		{key: "accounts.*.last", file: `{"accounts":{"work@example.com":{"last":true}}}`,
			want: map[string]bool{"work@example.com": true}, runs: func(w *worker) any { return w.server.AccountsLast() }},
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
	mode := proxy.AutoReset()
	agent, limit, level := agentclaude.ResetClientUserAgent, debug.SetMemoryLimit(-1), daemonLevel.Level()
	t.Cleanup(func() {
		config.Enforce(config.Default().Rules)
		daemonLevel.Set(level)
		proxy.SetAutoResetWorth(worth)
		proxy.SetSelfStartWeek(start)
		proxy.SetAutoReset(mode)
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

// 2026-12-29, found in the review: whoever came from the last release or from upstream's program had a daemon that ended at its
// start, for ever, over settings that stood where those two write them. It starts, goes on with what it can read, says once what
// it did not take over, and no value of a secret.
func TestAMachineFromBeforeGoesOnWithWhatItHad(t *testing.T) {
	inFile := func(name, text string) func(*testing.T, string) {
		return func(t *testing.T, stateDir string) { putFile(t, filepath.Join(stateDir, name), text) }
	}
	for name, c := range map[string]struct {
		args  string
		env   string
		put   func(t *testing.T, stateDir string)
		file  string // what config.json says then
		rows  string // and access-tokens.json, each with its role
		names string // what the log says of it
		lacks string // and what not
	}{
		"the last release":             {args: "--addr 127.0.0.1:31415", put: inFile("cloud.json", `{"version":1,"localProxyToken":"s3cret","credentialSource":"local"}`), file: `{"token":"s3cret"}`, lacks: "tokens end"},
		"its programs without a token": {env: "SUBROUTER_ALLOW_LOOPBACK_PROXY=1 SUBROUTER_PROXY_TOKEN=s3cret", file: `{}`, names: "SUBROUTER_ALLOW_LOOPBACK_PROXY"},
		"its accounts": {env: "SUBROUTER_RESERVED_ACCOUNTS=a@example.com=0.2,b SUBROUTER_PIN_ONLY_ACCOUNTS=c SUBROUTER_IDENTITY_ONLY=1 SUBROUTER_IDENTITY_ACCOUNT=d",
			file: `{"identity":"d","accounts":{"a@example.com":{"keep":0.2},"b":{"keep":0.05},"c":{"pinned_only":true},"d":{"pinned_only":true}}}`, lacks: "to do"},
		"a share that is none": {env: "SUBROUTER_RESERVED_ACCOUNTS=a=7,b=0.2", file: `{"accounts":{"b":{"keep":0.2}}}`, names: "accounts.a.keep"},
		"its limits":           {put: inFile("admission.json", `{"limit":12,"per_account":{"a":30},"per_model":{"opus":9}}`), file: `{"turns_per_account":24,"accounts":{"a":{"turns":30}}}`, names: `no\ model\ has`},
		"a limit that stood":   {put: inFile("admission.json", `{"limit":12,"queue":9,"tune":{"on":false}}`), file: `{"turns_per_account":12}`, names: `its\ queues`, lacks: "to do"},
		"resets at a failover": {env: "SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET=1", file: `{}`, names: `claim_resets\ true`},
		"resets by themselves": {env: "SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET=1 SUBROUTER_AUTO_RESET=1", file: `{"claim_resets":true}`, lacks: "to do"},
		"its boxes": {env: "SUBROUTER_PEER_TAILNET=box=100.64.0.9", put: func(t *testing.T, stateDir string) {
			putFile(t, filepath.Join(stateDir, "codex", "remote.key"), "sixteen characters")
			putFile(t, filepath.Join(stateDir, "peers.json"), `{"peers":[{"name":"box","url":"https://203.0.113.5:31416","token":"s3cret","fingerprint":"`+strings.Repeat("0A", 32)+`"},{"name":"few","url":"https://203.0.113.6:31416","token":"s3cret","allow":"127.0.0.1"}]}`)
			putFile(t, filepath.Join(stateDir, "codex", "servers.json"), `{"servers":[{"name":"box","url":"http://100.64.0.9:31415","adminToken":"s3cret"}]}`)
			t.Setenv("SUBROUTER_REMOTE_POOLS_FILE", filepath.Join(stateDir, "peers.json"))
		}, file: `{"boxes":[{"name":"box","address":"https://203.0.113.5:31416","pin":"` + strings.Repeat("0a", 32) + `","near":"100.64.0.9","token":"s3cret"}]}`, names: `few\ was\ for --admin-token-file`},
		"one box":                      {env: "SUBROUTER_REMOTE_POOL=http://100.64.0.9:31415 SUBROUTER_REMOTE_POOL_TOKEN=s3cret", put: inFile("codex/remote.key", "sixteen characters"), file: `{"boxes":[{"name":"100.64.0.9","address":"http://100.64.0.9:31415","token":"s3cret"}]}`, lacks: "to do"},
		"a box that was not used":      {env: "SUBROUTER_REMOTE_POOL=http://100.64.0.9:31415 SUBROUTER_REMOTE_POOL_TOKEN=s3cret", file: `{}`, names: "remote.key"},
		"a token that nobody asks for": {put: inFile("cloud.json", `{"version":1,"localProxyToken":"s3cret"}`)},
		"another port":                 {args: "--addr 127.0.0.1:4444", file: `{"listen":"127.0.0.1:4444"}`},
		"others, and an administrator": {args: "--addr 0.0.0.0:4444", env: "SUBROUTER_ADMIN_TOKEN=s3cret", file: `{"listen":"0.0.0.0:4444"}`, rows: "shared-admin:admin", names: `mint\ <name>\ --role\ membership`},
		"others, and no token at all":  {args: "--addr 0.0.0.0:4444", file: `{"listen":"0.0.0.0:4444"}`, rows: "nobody:admin:revoked", names: `mint\ <name>\ --role\ membership mint\ <name>\ --role\ admin`},
		"others, and every token":      {args: "--addr 0.0.0.0:4444 --admin-token s3cret-a --account-import-token s3cret-i", env: "SUBROUTER_PROXY_TOKEN=s3cret", file: `{"listen":"0.0.0.0:4444","token":"s3cret"}`, rows: "shared-admin:admin shared-import:import shared-proxy:peer"},
		"one secret for everything":    {args: "--admin-token s3cret --account-import-token s3cret", env: "SUBROUTER_PROXY_TOKEN=s3cret", file: `{"token":"s3cret"}`, rows: "shared-admin:admin"},
		"others over Tailscale":        {args: "--addr 0.0.0.0:4444 --tailscale-auth --tailscale-auth-tags tag:ops --tailscale-cli /bin/false", file: `{"listen":"0.0.0.0:4444","tailscale_access":{"tags":["tag:ops"]}}`, rows: "nobody:admin:revoked", lacks: "nobody can now"},
		"a server of tenants":          {args: "--multi-tenant --addr 0.0.0.0:4444 --admin-token s3cret", env: "SUBROUTER_PROXY_TOKEN=s3cret-p", file: `{"listen":"0.0.0.0:4444"}`},
		"a public address":             {args: "--public-addr 0.0.0.0:31416", file: `{}`, names: "0.0.0.0:31416 public_listen"},
		"a token's file":               {env: "SUBROUTER_PROXY_TOKEN_FILE=/nowhere", file: `{"token":"RANDOM"}`, rows: "nobody:peer:revoked", names: `SUBROUTER_PROXY_TOKEN_FILE sr\ config\ set\ token`},
		"who comes over Tailscale":     {args: "--tailscale-auth --tailscale-auth-users me@example.com --tailscale-cli /bin/false", file: `{"tailscale_access":{"users":["me@example.com"]}}`},
		"everybody over Tailscale":     {env: "SUBROUTER_TAILSCALE_AUTH=1", file: `{}`, names: "tailscale_access.users"},
		"Tailscale switched off":       {args: "--tailscale-auth=false --tailscale-auth-users me@example.com", file: ``},
		"variables":                    {env: "GOMEMLIMIT=2500MiB SUBROUTER_IDENTITY_ACCOUNT=me SUBROUTER_AUTO_RESET=shadow", file: `{"identity":"me","claim_resets":false,"memory":"2500MiB"}`},
		"a value that is none":         {env: "GOMEMLIMIT=off", file: `{}`, names: "GOMEMLIMIT"},
		"servers of before": {put: inFile("codex/servers.json", `{"servers":[{"name":"team","url":"http://100.64.0.9:31415/v1","adminToken":"s3cret"},{"name":"office","url":"http://192.168.1.9:31415"},{"name":"guests","url":"https://router.example.com","tenantKey":"s3cret"}],"default":"team"}`),
			file: `{"boxes":[{"name":"team","address":"http://100.64.0.9:31415","admin_token":"s3cret"}]}`, names: `team office guests --role\ peer`},
		"a tenant's place": {put: inFile("codex/servers.json", `{"servers":[{"name":"guests","url":"https://router.example.com/","tenantKey":"`+testTenantKey+`"}],"default":"guests"}`),
			file: `{"shared_servers":[{"name":"guests","address":"https://router.example.com","tenant_key":"` + testTenantKey + `"}],"works_on":"guests"}`},
		"flags of upstream's": {args: "--antigravity-local-credential --unix-socket /tmp/x.sock --min-new-session-headroom 0.2 --hold-max-bytes 64MiB", file: `{"claude_socket":"/tmp/x.sock"}`, names: "--min-new-session-headroom --hold-max-bytes"},
		"a new machine":       {},
		"variables for Codex": {env: "SUBROUTER_CODEX_OVERLOAD_FAILOVER=0 SUBROUTER_CODEX_OVERLOAD_FAILOVER_MAX_INPUT=0 SUBROUTER_CODEX_OVERLOAD_MAX_ACCOUNTS=5 SUBROUTER_CODEX_OVERLOAD_MARK_TTL=5m SUBROUTER_CODEX_CAPACITY_RETRY_MAX_WAIT=0 SUBROUTER_CODEX_CAPACITY_RETRY_INTERVAL=2s SUBROUTER_FABLE_CACHE_1H_OFF=1",
			file: `{"codex_moves_at_capacity":"off","bedrock_hour_cache":"off","capacity_wait":"24h","capacity_pause":"2s","capacity_keeps_over":1000000000,"capacity_accounts":5,"capacity_mark":"5m"}`},
		"variables for waiting": {env: "SUBROUTER_CODEX_CAPACITY_RETRY=persist SUBROUTER_CODEX_CAPACITY_RETRY_BUDGET=10m SUBROUTER_CLAUDE_OVERLOAD_MAX_WAIT=20m SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL=2s SUBROUTER_CLAUDE_OVERLOAD_RETRY_HEADER=1",
			file: `{"clients_choose_waits":"on","capacity_wait":"10m","capacity_pause":"1s","overload_wait":"20m","overload_pause":"2s"}`},
	} {
		t.Run(name, func(t *testing.T) {
			restoreRules(t)
			stateDir := settingsHome(t)
			for one := range strings.FieldsSeq(c.env) {
				key, value, _ := strings.Cut(one, "=")
				t.Setenv(key, value)
			}
			if c.put != nil {
				c.put(t, stateDir)
			}
			log := captureDefaultLog(t)
			args := append([]string{"--sessions", filepath.Join(stateDir, "sessions.json"), "--cloud-config", filepath.Join(stateDir, "cloud.json")}, strings.Fields(c.args)...)
			w := ranWith(t, args...)
			body, _ := os.ReadFile(config.PathIn(stateDir))
			got := strings.Join(strings.Fields(string(body)), "")
			if strings.Contains(c.file, "RANDOM") && len(w.settings.Token) > 20 {
				got = strings.ReplaceAll(got, string(w.settings.Token), "RANDOM")
			}
			if got != c.file {
				t.Errorf("config.json says %s, want %s", got, c.file)
			}
			tokens, _ := (accesstoken.Store{Path: accesstoken.PathIn(stateDir)}).List()
			var rows []string
			for _, row := range tokens {
				said := row.Name + ":" + string(row.Role)
				if row.Revoked {
					said += ":revoked"
				}
				rows = append(rows, said)
			}
			if strings.Join(rows, " ") != c.rows {
				t.Errorf("the tokens are %q, want %q", rows, c.rows)
			}
			for one := range strings.FieldsSeq(strings.ReplaceAll(c.names, `\ `, "\x00")) {
				if one = strings.ReplaceAll(one, "\x00", " "); !strings.Contains(log.String(), one) {
					t.Errorf("the log does not say %q:\n%s", one, log)
				}
			}
			if c.lacks != "" && strings.Contains(log.String(), c.lacks) {
				t.Errorf("the log says %q:\n%s", c.lacks, log)
			}
			if notes := settingsNotes(w.settingsReport(), "sr"); strings.Contains(log.String()+strings.Join(notes, ""), "s3cret") {
				t.Errorf("a token is said:\n%s\n%q", log, notes)
			}
			log.Reset()
			if ranWith(t, args...); strings.Contains(log.String(), "from before") {
				t.Errorf("the next start says it again:\n%s", log)
			}
		})
	}
}

// A token that ends locks out whoever shows it, a box or somebody's laptop, and until 2026-12-29 the log alone said so before.
func TestATokenThatEndsSoonIsNamed(t *testing.T) {
	stateDir := settingsHome(t)
	tokens := accesstoken.Store{Path: accesstoken.PathIn(stateDir)}
	soon := time.Now().Add(10 * 24 * time.Hour)
	for name, ends := range map[string]time.Time{"soon": soon, "later": soon.Add(10 * 24 * time.Hour)} {
		if _, _, err := tokens.Mint(name, accesstoken.RoleMembership, ends); err != nil {
			t.Fatal(err)
		}
	}
	w := ranWith(t, "--sessions", filepath.Join(stateDir, "sessions.json"))
	w.server.AccessTokens = accesstoken.NewChecker(tokens.Path, nil)
	if notes := strings.Join(settingsNotes(w.settingsReport(), "sr"), "\n"); !strings.Contains(notes, "Access tokens that end soon: soon on "+soon.Format("Jan 2")+". ") || strings.Contains(notes, "later") {
		t.Errorf("sr status says %q", notes)
	}
}

// Whoever writes a machine's first config.json, a command or an installer, begins it with what the service says, in whatever form.
func TestAFirstFileHasWhatTheServiceSays(t *testing.T) {
	plist := func(words, env string) string {
		return `<?xml version="1.0"?><plist version="1.0"><dict><key>ProgramArguments</key><array><string>/x/subrouter</string><string>serve</string>` + words +
			`</array><key>EnvironmentVariables</key><dict><key>HOME</key><string>/x</string>` + env + `</dict></dict></plist>`
	}
	const me = "<key>SUBROUTER_IDENTITY_ACCOUNT</key><string>me</string>"
	for name, c := range map[string]struct {
		plist, workerConfig, defaults, beside string
		want                                  config.Settings
	}{
		"a variable of a plist":             {plist: plist("", me), want: config.Settings{Identity: "me"}},
		"an address in a plist":             {plist: plist("<string>--addr</string><string>127.0.0.1:4000</string>", ""), want: config.Settings{Listen: "127.0.0.1:4000"}},
		"a variable of the worker's config": {plist: plist("<string>--worker-config</string><string>WORKER</string>", ""), workerConfig: `{"args":[],"env":{"SUBROUTER_IDENTITY_ACCOUNT":"me"}}`, want: config.Settings{Identity: "me"}},
		"another daemon's plist":            {plist: plist("", me+"<key>SUBROUTER_STATE_DIR</key><string>/x/elsewhere</string>")},
		"a variable of a unit":              {defaults: "SUBROUTER_IDENTITY_ACCOUNT=me\n", want: config.Settings{Identity: "me"}},
		"a variable that a line below sets": {defaults: "SUBROUTER_IDENTITY_ACCOUNT=\nSUBROUTER_IDENTITY_ACCOUNT=me\n", want: config.Settings{Identity: "me"}},
		"an address of others in a unit":    {defaults: "SUBROUTER_ADDR=0.0.0.0:31415\nSUBROUTER_ADMIN_TOKEN=\"s3cret\"\n", want: config.Settings{Listen: "0.0.0.0:31415"}},
		"what systemctl edit has written":   {defaults: "SUBROUTER_ADDR=127.0.0.1:31415\n", beside: "[Service]\nEnvironment=\"SUBROUTER_IDENTITY_ACCOUNT=me\"\n", want: config.Settings{Identity: "me"}},
		"a flag of a unit":                  {defaults: "SUBROUTER_EXTRA_ARGS=\"--fetch-usage=false --unix-socket /tmp/x.sock\"\n", want: config.Settings{ClaudeSocket: "/tmp/x.sock"}},
	} {
		t.Run(name, func(t *testing.T) {
			daemonSays(t, proxy.SettingsReport{}, true, nil)
			etc, service := systemdEtcDir, systemdServiceHome
			t.Cleanup(func() { systemdEtcDir, systemdServiceHome = etc, service })
			sr := func(args ...string) func(string, string) error {
				return func(string, string) error {
					return srRunner{program: "sr", in: strings.NewReader("srk_x\n"), out: io.Discard, errOut: io.Discard}.run(t.Context(), args)
				}
			}
			commands := map[string]func(home, stateDir string) error{
				"sr config set": sr("config", "set", "log_level", "debug"),
				"sr box add":    sr("box", "add", "one", "--address", "https://203.0.113.5:31416", "--token-file", "-"),
			}
			if c.defaults != "" {
				commands["install-systemd"] = func(_, stateDir string) error {
					unit, _, err := parseInstallSystemd([]string{"--home", stateDir})
					if err != nil {
						return err
					}
					return errors.Join(unit.listen(true), unit.places().beginTelling(io.Discard), unit.listen(false))
				}
			} else if !strings.HasPrefix(name, "another") { // it goes by that daemon's folder
				commands["install-daemon"] = func(home, _ string) error {
					return install(&launchd{label: defaultDaemonLabel, home: home}, installation{out: io.Discard, errOut: io.Discard})
				}
			}
			for command, run := range commands {
				home := sandboxHostConfig(t)
				stateDir := filepath.Join(home, ".subrouter")
				systemdEtcDir, systemdServiceHome = t.TempDir(), t.TempDir()
				if c.defaults != "" {
					stateDir = systemdServiceHome
					putFile(t, filepath.Join(systemdEtcDir, "default", "subrouter"), c.defaults)
					putFile(t, serverUnitPath("subrouter", "service")+".d/override.conf", c.beside)
				} else {
					putFile(t, filepath.Join(home, "worker-config.json"), c.workerConfig)
					putFile(t, launchAgentPath(home, defaultDaemonLabel), strings.ReplaceAll(c.plist, "WORKER", filepath.Join(home, "worker-config.json")))
				}
				t.Setenv("SUBROUTER_STATE_DIR", stateDir)
				if err := run(home, stateDir); err != nil {
					t.Errorf("%s: %v", command, err)
				}
				got, _, _, err := config.Load(stateDir)
				if want := cmp.Or(c.want.Listen, config.DefaultListen); err != nil || got.Identity != c.want.Identity || got.ClaudeSocket != c.want.ClaudeSocket || got.Listen != want {
					t.Errorf("after %s the file says %+v (%v), want %+v", command, got, err, c.want)
				}
			}
		})
	}
}

// 2026-12-29: whoever came from upstream with its updater, a Mac's daily job or a server's timer, got upstream's program back with its
// next release. Setup, doctor and the takeover of the settings from before each say how it is stopped, until it is, and end none.
func TestUpstreamsUpdaterIsSaid(t *testing.T) {
	for stop, job := range map[string]func(home string) string{
		"launchctl bootout gui/$(id -u)/ai.manaflow.subrouter-cli-autoupdate; rm ~/Library/LaunchAgents/ai.manaflow.subrouter-cli-autoupdate.plist": func(home string) string {
			return filepath.Join(home, "Library", "LaunchAgents", "ai.manaflow.subrouter-cli-autoupdate.plist")
		},
		"sudo systemctl disable --now subrouter-autoupdate.timer": func(string) string {
			return filepath.Join(systemdEtcDir, "systemd", "system", "timers.target.wants", "subrouter-autoupdate.timer")
		},
	} {
		daemonSays(t, proxy.SettingsReport{}, true, nil)
		etc, service := systemdEtcDir, systemdServiceHome
		t.Cleanup(func() { systemdEtcDir, systemdServiceHome = etc, service })
		home := sandboxHostConfig(t)
		systemdEtcDir, systemdServiceHome = t.TempDir(), filepath.Join(home, "state")
		t.Setenv("SUBROUTER_STATE_DIR", systemdServiceHome)
		t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:1/v1")
		putFile(t, job(home), "made up")
		doors := map[string]func(out io.Writer) error{
			"sr doctor": func(out io.Writer) error {
				_ = runDoctorWith(t.Context(), &fakeController{present: true}, nil, emptyStore(t), out) // it finds other things too
				return nil
			},
			"sr setup": func(out io.Writer) error {
				listenSomewhere(t, home)
				return srRunner{program: "sr", in: strings.NewReader(""), out: out, errOut: out}.run(t.Context(), []string{"setup", "--plan", "--no-config", "--no-background"})
			},
			"the takeover": func(out io.Writer) error {
				putFile(t, filepath.Join(systemdEtcDir, "default", "subrouter"), "SUBROUTER_IDENTITY_ACCOUNT=me\n")
				systemdServiceHome = t.TempDir() // one with no config.json yet
				return placesIn(systemdServiceHome).beginTelling(out)
			},
		}
		for _, there := range []bool{true, false} {
			for door, open := range doors {
				var out strings.Builder
				if err := open(&out); err != nil {
					t.Errorf("%s: %v", door, err)
				}
				if strings.Contains(out.String(), "To stop it: "+stop+"\n") != there {
					t.Errorf("%s, with the updater there: %v, says\n%s\nwant of it: %s", door, there, out.String(), stop)
				}
			}
			if err := os.Remove(job(home)); there && err != nil {
				t.Errorf("one of them took the job away: %v", err)
			}
		}
	}
}

// A command that cannot read what the service says begins no file: with one there, the daemon would never look at its own settings again.
func TestNoFileIsBegunBesideAServiceThatCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	daemonSays(t, proxy.SettingsReport{}, true, nil)
	sandboxHostConfig(t)
	etc, service := systemdEtcDir, systemdServiceHome
	t.Cleanup(func() { systemdEtcDir, systemdServiceHome = etc, service })
	systemdEtcDir, systemdServiceHome = t.TempDir(), t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", systemdServiceHome)
	defaults := filepath.Join(systemdEtcDir, "default", "subrouter")
	putFile(t, defaults, "SUBROUTER_ADMIN_TOKEN=\"s3cret\"\n")
	if err := os.Chmod(defaults, 0); err != nil {
		t.Fatal(err)
	}
	sr := srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := sr.run(t.Context(), []string{"config", "set", "log_level", "debug"}); err == nil || !strings.Contains(err.Error(), defaults) || config.Exists(systemdServiceHome) {
		t.Errorf("sr config set says %v, and there is a config.json: %v", err, config.Exists(systemdServiceHome))
	}
}

// A shared administrator's token on the command line opens nothing, and is no reason to take everybody for the administrator.
func TestASharedTokenOfAFlagOpensNothing(t *testing.T) {
	restoreRules(t)
	stateDir := settingsHome(t)
	putFile(t, config.PathIn(stateDir), `{}`)
	flags := []string{"--sessions", filepath.Join(stateDir, "sessions.json"), "--admin-token", "s3cret-shared", "--account-import-token", "s3cret-import"}
	ask := func(handler http.Handler, from, token string) int {
		request := httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts?account=nobody&confirm=nobody", nil)
		request.RemoteAddr = from
		request.Header.Set("Authorization", "Bearer "+token)
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, request)
		return answer.Code
	}
	w := ranWith(t, flags...)
	alone := w.refusingOthers(w.server.Handler())
	if here, there := ask(alone, "127.0.0.1:5555", ""), ask(alone, "100.64.0.9:5555", "s3cret-shared"); here == http.StatusForbidden || there != http.StatusForbidden {
		t.Errorf("with no administrator this machine is answered %d and another %d", here, there)
	}
	named, _, err := (accesstoken.Store{Path: accesstoken.PathIn(stateDir)}).Mint("me", accesstoken.RoleAdmin, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	handler := ranWith(t, flags...).server.Handler()
	for token, refused := range map[string]bool{"s3cret-shared": true, "s3cret-import": true, named: false} {
		if code := ask(handler, "100.64.0.9:5555", token); (code == http.StatusUnauthorized) != refused {
			t.Errorf("a token of %d letters is answered %d; refused: want %t", len(token), code, refused)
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

// A service of upstream's may start with --reset-credit-autospend spend, which did nothing here for a while (2026-12-23 to 29). It uses
// up what the person saved, so the log and `sr status` say so with both commands, until config.json decides, and that is stronger.
func TestUpstreamsFlagUsesSavedResetsUntilConfigJSONDecides(t *testing.T) {
	for _, row := range []struct {
		flag, file string
		uses       proxy.AutoResetMode
		named      bool
	}{
		{"off", `{}`, proxy.AutoResetShadow, false},
		{"warn", `{}`, proxy.AutoResetShadow, false},
		{"spend", `{}`, proxy.AutoResetCodex, true},
		{"spend", `{"claim_resets":false}`, proxy.AutoResetShadow, false},
		{"spend", `{"claim_resets":true}`, proxy.AutoResetReal, false},
	} {
		restoreRules(t)
		stateDir := settingsHome(t)
		putFile(t, config.PathIn(stateDir), row.file)
		log := captureDefaultLog(t)
		w := ranWith(t, "--sessions", filepath.Join(stateDir, "sessions.json"), "--reset-credit-autospend", row.flag)
		is := func(when string, uses proxy.AutoResetMode, named bool) {
			t.Helper()
			said := strings.Join(settingsNotes(w.settingsReport(), "sr"), "\n")
			if mode := proxy.AutoReset(); mode != uses || strings.Contains(said, "sr config set claim_resets true`") != named || strings.Contains(said, "sr config set claim_resets false`") != named {
				t.Errorf("--reset-credit-autospend %s, %s, %s: mode %v, want %v, and sr status says %q", row.flag, row.file, when, mode, uses, said)
			}
		}
		is("at the start", row.uses, row.named)
		if lines := strings.Count(log.String(), "--reset-credit-autospend"); lines != map[bool]int{true: 1}[row.named] {
			t.Errorf("--reset-credit-autospend %s, %s: the start names it in %d lines:\n%s", row.flag, row.file, lines, log)
		}
		for value, uses := range map[string]proxy.AutoResetMode{"false": proxy.AutoResetShadow, "true": proxy.AutoResetReal} {
			if err := config.Change(stateDir, "claim_resets", func(s *config.Settings) error { return config.Set(s, "claim_resets", &value) }); err != nil {
				t.Fatal(err)
			}
			w.takeSettings()
			is("after sr config set claim_resets "+value, uses, false)
		}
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

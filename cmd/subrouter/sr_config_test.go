package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// daemonSays has the daemon of this test's machine say report about its settings.
func daemonSays(t *testing.T, report proxy.SettingsReport, available bool, err error) {
	t.Helper()
	was := fetchSettings
	fetchSettings = func(srRunner, context.Context) (proxy.SettingsReport, bool, error) { return report, available, err }
	t.Cleanup(func() { fetchSettings = was })
}

// configMachine is a machine whose state folder is that of serve and of sr alike.
func configMachine(t *testing.T, file string) *peerMachine {
	t.Helper()
	m := newPeerMachine(t)
	t.Setenv("SUBROUTER_STATE_DIR", m.stateDir)
	unlockRemoteGateForTest(t)
	if file != "" {
		putFile(t, config.PathIn(m.stateDir), file)
	}
	return m
}

func TestSrConfigShowsEachSettingAndWhereItComesFrom(t *testing.T) {
	m := configMachine(t, "")
	before := config.Default()
	before.PublicListen, before.Turns, before.Token = "0.0.0.0:31416", 12, "s3cret"
	before.Accounts = map[string]config.Account{"me@example.com": {Keep: 0.05, Turns: 30}}
	before.Boxes = []config.Box{{Name: "one", Address: "https://203.0.113.5:31416", Near: "100.64.0.7", Token: "s3cret", SharesClients: true}}
	daemonSays(t, proxy.SettingsReport{Settings: before.Masked(), Before: map[string]string{
		"public_listen": "--public-addr", "turns": "admission.json", "accounts": "SUBROUTER_RESERVED_ACCOUNTS, admission.json", "boxes": "remote-pools.json", "token": "cloud.json"}}, true, nil)
	said := m.mustRun("", "config")
	for _, want := range []string{
		"listen 127.0.0.1:31415 default", "public_listen 0.0.0.0:31416 --public-addr", "turns 12 admission.json", "token [secret] cloud.json", "identity - default",
		"accounts.me@example.com keep 0.05, turns 30 SUBROUTER_RESERVED_ACCOUNTS, admission.json",
		"boxes.one https://203.0.113.5:31416, near 100.64.0.7, no pin, shares clients remote-pools.json",
	} {
		if !strings.Contains(strings.Join(strings.Fields(said), " "), want) {
			t.Errorf("sr config lacks %q:\n%s", want, said)
		}
	}

	in := config.Default()
	in.Turns = 7
	daemonSays(t, proxy.SettingsReport{File: true, Settings: in, Problems: []string{"colour is no setting"}, Disagree: []string{"GOMEMLIMIT says something else than memory"}, Waiting: []string{"identity"}}, true, nil)
	said = m.mustRun("", "config")
	for _, want := range []string{"turns 7 config.json", "listen 127.0.0.1:31415 default", "colour is no setting", "GOMEMLIMIT says something else than memory", "Changed since the daemon started: identity."} {
		if !strings.Contains(strings.Join(strings.Fields(said), " "), want) {
			t.Errorf("sr config lacks %q:\n%s", want, said)
		}
	}
	// The same under the table of `sr status`, and none of it on a machine where all is well.
	if said = m.mustRun("", "status"); !strings.Contains(said, "Settings of this machine:") || !strings.Contains(said, "colour is no setting") {
		t.Errorf("sr status:\n%s", said)
	}
	daemonSays(t, proxy.SettingsReport{File: true, Settings: in}, true, nil)
	if said = m.mustRun("", "status"); strings.Contains(said, "Settings of this machine") {
		t.Errorf("sr status of a machine where all is well:\n%s", said)
	}

	// What the daemon does with a token that changed, and an address that it cannot tell, stand under the table as well.
	daemonSays(t, proxy.SettingsReport{File: true, Settings: in, TokenGone: true}, true, nil)
	if said = m.mustRun("", "status"); !strings.Contains(said, "every program on this machine gets turns without a token") {
		t.Errorf("sr status of a machine whose token went:\n%s", said)
	}
	daemonSays(t, proxy.SettingsReport{File: true, Settings: in, OldTokenGood: true, Supervisor: "/x/supervisor.sock"}, true, nil)
	if said = m.mustRun("", "status"); !strings.Contains(said, "stays good") || !strings.Contains(said, "--unix-socket /x/supervisor.sock") {
		t.Errorf("sr status of a machine whose old token is good:\n%s", said)
	}
	untold := config.Default()
	untold.Listen = ""
	daemonSays(t, proxy.SettingsReport{Settings: untold, Untold: "no such process"}, true, nil)
	if said = m.mustRun("", "config"); !strings.Contains(strings.Join(strings.Fields(said), " "), "listen cannot be told") || !strings.Contains(said, "no such process") {
		t.Errorf("sr config where the supervisor's address cannot be told:\n%s", said)
	}

	// Without a daemon the file speaks for itself, and without either there is nothing to show.
	daemonSays(t, proxy.SettingsReport{}, false, os.ErrDeadlineExceeded)
	if _, err := m.run("", "config"); err == nil {
		t.Error("with neither a file nor a daemon sr config shows something")
	}
	putFile(t, config.PathIn(m.stateDir), `{"identity":"me","token":"s3cret"}`)
	if said = m.mustRun("", "config"); !strings.Contains(said, "No daemon answers here") || strings.Contains(said, "s3cret") || !strings.Contains(strings.Join(strings.Fields(said), " "), "identity me config.json") {
		t.Errorf("sr config of the file alone:\n%s", said)
	}
}

func TestSrConfigSetWritesTheFileAndNothingElse(t *testing.T) {
	m := configMachine(t, "")
	read := func() config.Settings {
		t.Helper()
		settings, problems, err := config.Read(m.stateDir)
		if err != nil || len(problems) > 0 {
			t.Fatal(err, problems)
		}
		return settings
	}
	refused := func(want string, args ...string) {
		t.Helper()
		was, _ := os.ReadFile(config.PathIn(m.stateDir))
		if _, err := m.run("", args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("sr %v: %v, want a refusal that says %q", args, err, want)
		}
		if now, _ := os.ReadFile(config.PathIn(m.stateDir)); string(now) != string(was) {
			t.Errorf("sr %v is refused and changes the file to:\n%s", args, now)
		}
	}
	// A first file would switch off what stands elsewhere, so a machine with settings from before gets none this way.
	daemonSays(t, proxy.SettingsReport{Before: map[string]string{"boxes": "peers.json"}}, true, nil)
	refused("peers.json", "config", "set", "turns", "12")
	daemonSays(t, proxy.SettingsReport{Before: map[string]string{"shared tokens": "SUBROUTER_PROXY_TOKEN, SUBROUTER_ADMIN_TOKEN"}}, true, nil)
	refused("SUBROUTER_PROXY_TOKEN", "config", "set", "turns", "12")
	elsewhere := config.Default()
	elsewhere.Listen = "100.64.0.7:31415"
	daemonSays(t, proxy.SettingsReport{Settings: elsewhere, Before: map[string]string{"listen": "--addr"}}, true, nil)
	refused("--addr", "config", "set", "turns", "12")
	daemonSays(t, proxy.SettingsReport{}, false, os.ErrDeadlineExceeded)
	refused("does not say what it runs with", "config", "set", "turns", "12")
	daemonSays(t, proxy.SettingsReport{}, false, nil)
	refused("cannot say", "config", "set", "turns", "12")
	daemonSays(t, proxy.SettingsReport{Untold: "no such process"}, true, nil)
	refused("cannot be told", "config", "set", "turns", "12")
	daemonSays(t, proxy.SettingsReport{}, true, nil)
	// The supervisor of a Mac names the default address. That is nothing to lose, and what the daemon does by itself goes on.
	runs := config.Default()
	runs.StartCodexWeeks = true
	daemonSays(t, proxy.SettingsReport{Settings: runs, Before: map[string]string{"listen": "--addr"}}, true, nil)
	m.mustRun("", "config", "set", "log_level", "warn")
	if got := read(); !got.StartCodexWeeks || got.LogLevel != "warn" {
		t.Errorf("the first file says %+v: the daemon would start no Codex week any more", got)
	}
	m.mustRun("", "config", "unset", "log_level")
	m.mustRun("", "config", "unset", "start_codex_weeks")
	if said := m.mustRun("", "config", "set", "turns", "12"); !strings.Contains(said, "within two seconds") {
		t.Errorf("turns count at once, and sr says %q", said)
	}
	if said := m.mustRun("", "config", "set", "identity", "me"); !strings.Contains(said, "daemon restart") {
		t.Errorf("identity waits for the next start, and sr says %q", said)
	}
	daemonSays(t, proxy.SettingsReport{File: true, Supervisor: "/x/supervisor.sock"}, true, nil)
	if said := m.mustRun("", "config", "set", "accounts.me@example.com.keep", "0.1"); strings.Contains(said, "restart") || !strings.Contains(said, "--unix-socket /x/supervisor.sock") {
		t.Errorf("under a supervisor a restart would cut every agent, and sr says %q", said)
	}
	if said := m.mustRun("a-token\n", "config", "set", "token", "--from", "-"); !strings.Contains(said, "401") {
		t.Errorf("agents that run lose their way in with the next worker, and sr says %q", said)
	}
	daemonSays(t, proxy.SettingsReport{File: true, Supervisor: "/x/supervisor.sock", TokenGone: true}, true, nil)
	if said := m.mustRun("", "config", "unset", "token"); !strings.Contains(said, "every program on this machine gets turns without a token") || strings.Contains(said, "next deploy") {
		t.Errorf("the turns of this machine are open at once, and sr says %q", said)
	}
	daemonSays(t, proxy.SettingsReport{File: true, Supervisor: "/x/supervisor.sock", OldTokenGood: true}, true, nil)
	if said := m.mustRun("the-token\n", "config", "set", "token", "--from", "-"); !strings.Contains(said, "401") || !strings.Contains(said, "stays good") || !strings.Contains(said, "--unix-socket /x/supervisor.sock") {
		t.Errorf("the token from before is good until the next worker, and sr says %q", said)
	}
	want := config.Default()
	want.Turns, want.Identity, want.Token, want.Accounts = 12, "me", "the-token", map[string]config.Account{"me@example.com": {Keep: 0.1}}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the file says %+v, want %+v", got, want)
	}
	m.mustRun("", "config", "unset", "identity")
	if got := read(); got.Identity != "" {
		t.Errorf("identity is still %q", got.Identity)
	}
	refused("command line", "config", "set", "token", "typed")
	refused("turns", "config", "set", "turns", "none")
	refused("no setting", "config", "set", "colour", "blue")
	refused("sr peer add", "config", "set", "boxes", "[]")
	refused("usage:", "config", "set", "turns")

	// An address that others reach needs somebody who may come in: without an administrator's token everybody there would be one.
	refused("--role admin", "config", "set", "listen", "100.64.0.1:31415")
	refused("--role peer", "config", "set", "public_listen", "0.0.0.0:31416")
	store := accesstoken.Store{Path: accesstoken.PathIn(m.stateDir)}
	if _, _, err := store.Mint("laptop", accesstoken.RolePeer, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	m.mustRun("", "config", "set", "public_listen", "0.0.0.0:31416")
	refused("--role admin", "config", "set", "listen", "100.64.0.1:31415")
	if _, _, err := store.Mint("owner", accesstoken.RoleAdmin, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	m.mustRun("", "config", "set", "listen", "100.64.0.1:31415")

	// A file that cannot be used is corrected by hand, and never written over. Nor is one of which a part cannot be used: that part
	// would be gone, a box with its tokens for one.
	putFile(t, config.PathIn(m.stateDir), `{"turns":`)
	refused("by hand", "config", "set", "turns", "13")
	putFile(t, config.PathIn(m.stateDir), `{"boxes":[{"name":"two","address":"https://203.0.113.6:31416","pin":"abc","token":"srk_two"}]}`)
	refused("boxes.two.pin", "config", "set", "log_level", "warn")
	refused("boxes.two.pin", "peer", "add", "one", "--url", "https://203.0.113.5:31416", "--token-file", m.file("token", peerTestToken+"\n", 0o600))
	refused("boxes.two.pin", "peer", "remove", "one")
	putFile(t, config.PathIn(m.stateDir), `{"a_key_of_a_newer_build":1}`)
	refused("a_key_of_a_newer_build", "config", "set", "log_level", "warn")
}

// Of several changes at once each is in the file afterwards. On 2026-12-23 one of six was.
func TestChangesOfTheFileAtOnceAreAllKept(t *testing.T) {
	m := configMachine(t, `{}`)
	token := m.file("token", peerTestToken+"\n", 0o600)
	var done sync.WaitGroup
	for i := range 6 {
		run := func(args ...string) {
			runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: io.Discard, errOut: io.Discard}
			var err error
			if args[0] == "peer" {
				err = runner.peer(args[1:])
			} else {
				err = runner.config(t.Context(), args[1:])
			}
			if err != nil {
				t.Error(err)
			}
		}
		done.Go(func() { run("config", "set", fmt.Sprintf("accounts.a%d.turns", i), "7") })
		done.Go(func() {
			run("peer", "add", fmt.Sprintf("box%d", i), "--url", fmt.Sprintf("https://203.0.113.%d:31416", i+1), "--token-file", token)
		})
	}
	done.Wait()
	if settings, _, err := config.Read(m.stateDir); err != nil || len(settings.Accounts) != 6 || len(settings.Boxes) != 6 {
		t.Errorf("of six and six changes the file has %d accounts and %d boxes (%v)", len(settings.Accounts), len(settings.Boxes), err)
	}
}

// On a machine with config.json `sr peer` keeps the boxes there, and what it does not know of a box stays as it was.
func TestSrPeerKeepsTheBoxesInConfigJSON(t *testing.T) {
	m := configMachine(t, `{"turns":12,"boxes":[{"name":"one","address":"https://203.0.113.5:31416","near":"100.64.0.7","token":"srk_old","admin_token":"srk_admin","shares_clients":true}]}`)
	token := m.file("token", peerTestToken+"\n", 0o600)
	pin := strings.Repeat("ab", 32)
	m.mustRun("", "peer", "add", "two", "--url", "https://203.0.113.6:31416", "--token-file", token, "--fingerprint", pin)
	m.mustRun("", "peer", "add", "one", "--url", "https://203.0.113.7:31416", "--token-file", token)
	settings, problems, err := config.Read(m.stateDir)
	want := []config.Box{
		{Name: "one", Address: "https://203.0.113.7:31416", Near: "100.64.0.7", Token: peerTestToken, AdminToken: "srk_admin", SharesClients: true},
		{Name: "two", Address: "https://203.0.113.6:31416", Pin: pin, Token: peerTestToken},
	}
	if err != nil || len(problems) > 0 || settings.Turns != 12 || !reflect.DeepEqual(settings.Boxes, want) {
		t.Fatalf("the file says %+v (%v, %v), want the boxes %+v", settings, problems, err, want)
	}
	requireAbsent(t, filepath.Join(m.stateDir, "peers.json"))
	if said := m.mustRun("", "peer", "list"); !strings.Contains(said, "one") || !strings.Contains(said, "two") || strings.Contains(said, "srk_") {
		t.Errorf("sr peer list:\n%s", said)
	}
	if said := m.mustRun("", "peer", "remove", "one"); !strings.Contains(said, "no turn goes there") {
		t.Errorf("a box is cut off at once, and sr says %q", said)
	}
	m.mustRun("", "peer", "remove", "two")
	if settings, _, err = config.Read(m.stateDir); err != nil || len(settings.Boxes) != 0 || settings.Turns != 12 {
		t.Fatalf("after both went the file says %+v (%v)", settings, err)
	}
}

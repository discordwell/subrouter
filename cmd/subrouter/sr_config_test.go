package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	fetchSettings = func(srRunner, context.Context, bool) (proxy.SettingsReport, bool, error) {
		return report, available, err
	}
	t.Cleanup(func() { fetchSettings = was })
}

// configMachine is a machine whose state folder is that of serve and of sr alike.
func configMachine(t *testing.T, file string) *boxMachine {
	t.Helper()
	m := newBoxMachine(t)
	t.Setenv("SUBROUTER_STATE_DIR", m.stateDir)
	if file != "" {
		putFile(t, config.PathIn(m.stateDir), file)
	}
	return m
}

func TestSrConfigShowsEachSettingAndWhereItComesFrom(t *testing.T) {
	m := configMachine(t, "")
	before := config.Default()
	before.PublicListen, before.TurnsPerAccount, before.Token = "0.0.0.0:31416", 12, "s3cret"
	before.Accounts = map[string]config.Account{"me@example.com": {Keep: 0.05, Turns: 30}}
	before.Boxes = []config.Box{{Name: "one", Address: "https://203.0.113.5:31416", Near: "100.64.0.7", Token: "s3cret", SharesClients: true}}
	daemonSays(t, proxy.SettingsReport{Settings: before.Masked()}, true, nil)
	said := m.mustRun("", "config")
	for _, want := range []string{
		"listen 127.0.0.1:31415 default", "public_listen 0.0.0.0:31416 config.json", "turns_per_account 12 ", "token [secret] config.json", "identity - default",
		"accounts.me@example.com keep 0.05, turns 30 config.json",
		"boxes.one https://203.0.113.5:31416, near 100.64.0.7, no pin, shares clients config.json",
	} {
		if !strings.Contains(strings.Join(strings.Fields(said), " "), want) {
			t.Errorf("sr config lacks %q:\n%s", want, said)
		}
	}

	in := config.Default()
	in.TurnsPerAccount = 7
	daemonSays(t, proxy.SettingsReport{Settings: in, Problems: []string{"colour is no setting"}, Waiting: []string{"identity"}}, true, nil)
	said = m.mustRun("", "config")
	for _, want := range []string{"turns_per_account 7 ", "listen 127.0.0.1:31415 default", "colour is no setting", "Changed since the daemon started: identity."} {
		if !strings.Contains(strings.Join(strings.Fields(said), " "), want) {
			t.Errorf("sr config lacks %q:\n%s", want, said)
		}
	}
	// The same under the table of `sr status`, and none of it on a machine where all is well.
	if said = m.mustRun("", "status"); !strings.Contains(said, "Settings of this machine:") || !strings.Contains(said, "colour is no setting") {
		t.Errorf("sr status:\n%s", said)
	}
	daemonSays(t, proxy.SettingsReport{Settings: in}, true, nil)
	if said = m.mustRun("", "status"); strings.Contains(said, "Settings of this machine") {
		t.Errorf("sr status of a machine where all is well:\n%s", said)
	}

	// What the daemon does with a token that changed, and an address that it cannot tell, stand under the table as well.
	daemonSays(t, proxy.SettingsReport{Settings: in, TokenGone: true}, true, nil)
	if said = m.mustRun("", "status"); !strings.Contains(said, "every program on this machine gets turns without a token") {
		t.Errorf("sr status of a machine whose token went:\n%s", said)
	}
	daemonSays(t, proxy.SettingsReport{Settings: in, OldTokenGood: true, Supervisor: "/x/supervisor.sock"}, true, nil)
	if said = m.mustRun("", "status"); !strings.Contains(said, "stays good") || !strings.Contains(said, "--unix-socket /x/supervisor.sock") {
		t.Errorf("sr status of a machine whose old token is good:\n%s", said)
	}
	daemonSays(t, proxy.SettingsReport{Settings: in, Untold: "no such process"}, true, nil)
	if said = m.mustRun("", "config"); !strings.Contains(said, "cannot be told") || !strings.Contains(said, "no such process") {
		t.Errorf("sr config where the supervisor's address cannot be told:\n%s", said)
	}

	// Without a daemon the file speaks for itself.
	daemonSays(t, proxy.SettingsReport{}, false, os.ErrDeadlineExceeded)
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
	for name, text := range map[string]string{"peers.json": `{"peers":[]}`, "admission.json": `{"limit":12}`, "codex/servers.json": `{}`} {
		putFile(t, filepath.Join(m.stateDir, name), text)
		refused(name, "config", "set", "turns_per_account", "12")
		if err := os.Remove(filepath.Join(m.stateDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	const now = "goes by it now"
	runsWith12 := config.Default()
	runsWith12.TurnsPerAccount = 12
	daemonSays(t, proxy.SettingsReport{Settings: runsWith12}, true, nil)
	if said := m.mustRun("", "config", "set", "turns_per_account", "12"); !strings.Contains(said, now) {
		t.Errorf("turns count at once, and sr says %q", said)
	}
	if said := m.mustRun("", "config", "set", "turns_per_account", "13"); strings.Contains(said, now) {
		t.Errorf("the daemon, of an older build, still runs with 12, and sr says %q", said)
	}
	daemonSays(t, proxy.SettingsReport{}, false, os.ErrDeadlineExceeded)
	if said := m.mustRun("", "config", "set", "turns_per_account", "12"); strings.Contains(said, now) {
		t.Errorf("no daemon runs, and sr says %q", said)
	}
	daemonSays(t, proxy.SettingsReport{}, true, nil)
	if said := m.mustRun("", "config", "set", "identity", "me"); !strings.Contains(said, "daemon restart") {
		t.Errorf("identity waits for the next start, and sr says %q", said)
	}
	m.mustRun("", "config", "set", "accounts.me@example.com.keep", "0.1")
	daemonSays(t, proxy.SettingsReport{Supervisor: "/x/supervisor.sock"}, true, nil)
	if said := m.mustRun("", "config", "set", "identity", "me"); strings.Contains(said, "restart") || !strings.Contains(said, "--unix-socket /x/supervisor.sock") {
		t.Errorf("under a supervisor a restart would cut every agent, and sr says %q", said)
	}
	if said := m.mustRun("a-token\n", "config", "set", "token", "--from", "-"); !strings.Contains(said, "401") {
		t.Errorf("agents that run lose their way in with the next worker, and sr says %q", said)
	}
	daemonSays(t, proxy.SettingsReport{Supervisor: "/x/supervisor.sock", TokenGone: true}, true, nil)
	if said := m.mustRun("", "config", "unset", "token"); !strings.Contains(said, "every program on this machine gets turns without a token") || strings.Contains(said, "next deploy") {
		t.Errorf("the turns of this machine are open at once, and sr says %q", said)
	}
	daemonSays(t, proxy.SettingsReport{Supervisor: "/x/supervisor.sock", OldTokenGood: true}, true, nil)
	if said := m.mustRun("the-token\n", "config", "set", "token", "--from", "-"); !strings.Contains(said, "401") || !strings.Contains(said, "stays good") || !strings.Contains(said, "--unix-socket /x/supervisor.sock") {
		t.Errorf("the token from before is good until the next worker, and sr says %q", said)
	}
	want := config.Default()
	want.TurnsPerAccount, want.Identity, want.Token, want.Accounts = 12, "me", "the-token", map[string]config.Account{"me@example.com": {Keep: 0.1}}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the file says %+v, want %+v", got, want)
	}
	m.mustRun("", "config", "unset", "identity")
	if got := read(); got.Identity != "" {
		t.Errorf("identity is still %q", got.Identity)
	}
	refused("command line", "config", "set", "token", "typed")
	refused("turns", "config", "set", "turns_per_account", "none")
	refused("no setting", "config", "set", "colour", "blue")
	refused("sr box add", "config", "set", "boxes", "[]")
	refused("usage:", "config", "set", "turns_per_account")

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
	putFile(t, config.PathIn(m.stateDir), `{"turns_per_account":`)
	refused("by hand", "config", "set", "turns_per_account", "13")
	putFile(t, config.PathIn(m.stateDir), `{"boxes":[{"name":"two","address":"https://203.0.113.6:31416","pin":"abc","token":"srk_two"}]}`)
	refused("boxes.two.pin", "config", "set", "log_level", "warn")
	refused("boxes.two.pin", "box", "add", "one", "--address", "https://203.0.113.5:31416", "--token-file", m.file("token", boxTestToken+"\n", 0o600))
	refused("boxes.two.pin", "box", "remove", "one")
	putFile(t, config.PathIn(m.stateDir), `{"a_key_of_a_newer_build":1}`)
	refused("a_key_of_a_newer_build", "config", "set", "log_level", "warn")
	refused("a_key_of_a_newer_build", "config", "unset", "a_key_of_nobody")
	if m.mustRun("", "config", "unset", "a_key_of_a_newer_build"); len(read().Boxes) > 0 {
		t.Error("the key is gone, and something else is there")
	}
}

// Of several changes at once each is in the file afterwards. On 2026-12-23 one of six was.
func TestChangesOfTheFileAtOnceAreAllKept(t *testing.T) {
	m := configMachine(t, `{}`)
	daemonSays(t, proxy.SettingsReport{}, true, nil)
	token := m.file("token", boxTestToken+"\n", 0o600)
	var done sync.WaitGroup
	for i := range 6 {
		run := func(args ...string) {
			runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: io.Discard, errOut: io.Discard}
			if err := runner.run(t.Context(), args); err != nil {
				t.Error(err)
			}
		}
		done.Go(func() { run("config", "set", fmt.Sprintf("accounts.a%d.turns", i), "7") })
		done.Go(func() {
			run("box", "add", fmt.Sprintf("box%d", i), "--address", fmt.Sprintf("https://203.0.113.%d:31416", i+1), "--token-file", token)
		})
	}
	done.Wait()
	if settings, _, err := config.Read(m.stateDir); err != nil || len(settings.Accounts) != 6 || len(settings.Boxes) != 6 {
		t.Errorf("of six and six changes the file has %d accounts and %d boxes (%v)", len(settings.Accounts), len(settings.Boxes), err)
	}
}

// The daemon looks at a box for three seconds each way before it says that the way is shut. sr waits for that.
func TestSrWaitsForTheLookAtTheBoxes(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ways") != "" {
			time.Sleep(lastFiguresBudget + 300*time.Millisecond)
		}
		_, _ = io.WriteString(w, `{"file":true,"settings":{"turns_per_account":7}}`)
	}))
	defer daemon.Close()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon.URL)
	if report, available, err := (srRunner{}).daemonSettings(t.Context(), true); err != nil || !available || report.Settings.TurnsPerAccount != 7 {
		t.Errorf("sr has %d turns, %t, %v", report.Settings.TurnsPerAccount, available, err)
	}
}

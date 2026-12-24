//go:build !windows

package main

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
)

// oldMachine is a machine from before config.json: its flags, its variables, and its files in the state folder.
type oldMachine struct {
	args       []string
	env, files map[string]string
	roles      []accesstoken.Role // of the named tokens that it takes
}

const oldPeers = `{"peers":[{"name":"one","url":"https://203.0.113.5:31416","token":"s3cret-one","fingerprint":"` + testPin + `","allow":""}]}`

// oldMachines have the settings that the owner's three machines have (names read on 2026-12-23), with other values.
var oldMachines = map[string]oldMachine{
	"a laptop": {
		env: map[string]string{"SUBROUTER_CLAUDE_SOCKET": "/tmp/x/claude.sock", "SUBROUTER_IDENTITY_ACCOUNT": "me@example.com", "SUBROUTER_RESERVED_ACCOUNTS": "me@example.com",
			"SUBROUTER_REMOTE_POOLS_FILE": "remote-pools.json", "SUBROUTER_AUTO_RESET": "1"},
		files: map[string]string{
			"remote-pools.json":  strings.Replace(oldPeers, `]}`, `,{"name":"two","url":"https://203.0.113.6:31416","token":"s3cret-two","fingerprint":"`+strings.Repeat("AB", 32)+`","allow":""}]}`, 1),
			"codex/servers.json": `{"servers":[{"name":"two","url":"http://100.64.0.8:31415","tailscaleNodeID":"n2","adminToken":"srk_s3cret-two-admin"},{"name":"one","url":"http://100.64.0.7:31415","tailscaleNodeID":"n1","adminToken":"srk_s3cret-one-admin"}]}`,
		}},
	"a box": {
		args: []string{"--addr", "100.64.0.9:4444", "--public-addr", "0.0.0.0:31416"},
		env: map[string]string{"SUBROUTER_PROXY_TOKEN": "s3cret-proxy", "SUBROUTER_ADMIN_TOKEN": "s3cret-admin", "SUBROUTER_ACCOUNT_IMPORT_TOKEN": "s3cret-import",
			"SUBROUTER_REMOTE_POOLS_FILE": "remote-pools.json", "SUBROUTER_AUTO_RESET": "1", "GOMEMLIMIT": "2500MiB", "SUBROUTER_SHARED_CLIENTS": "one",
			"SUBROUTER_PUBLIC_ADMIN": "1", "SUBROUTER_PIN_ONLY_ACCOUNTS": "test@example.com"},
		files: map[string]string{"remote-pools.json": oldPeers, "admission.json": `{"limit":12,"per_account":{"big@example.com":30}}`},
		roles: []accesstoken.Role{accesstoken.RoleAdmin, accesstoken.RolePeer}},
	"a machine that nobody set up": {files: map[string]string{"cloud.json": `{"version":1,"credentialSource":"local","localProxyToken":"s3cret-own"}`}},
}

// servers is a machine with that peers file and one entry in servers.json, which is the default.
func servers(peers, entry string) oldMachine {
	m := oldMachine{files: map[string]string{"codex/servers.json": `{"default":"far","servers":[{` + entry + `}]}`}}
	if peers != "" {
		m.files["peers.json"] = peers
	}
	return m
}

// starts sets the machine up in a state folder of its own and gives its daemon.
func (m oldMachine) starts(t *testing.T) (stateDir string, serve func() *worker) {
	t.Helper()
	restoreRules(t)
	stateDir = settingsHome(t)
	for name, text := range m.files {
		putFile(t, filepath.Join(stateDir, name), text)
	}
	for name, value := range m.env {
		if name == "SUBROUTER_REMOTE_POOLS_FILE" {
			value = filepath.Join(stateDir, value)
		}
		t.Setenv(name, value)
	}
	for _, role := range m.roles {
		if _, _, err := (accesstoken.Store{Path: accesstoken.PathIn(stateDir)}).Mint("a-"+string(role), role, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	args := append([]string{"--sessions", filepath.Join(stateDir, "sessions.json")}, m.args...)
	return stateDir, func() *worker { return ranWith(t, args...) }
}

// folder is each file under dir with what it holds and its mode.
func folder(t *testing.T, dir string) map[string]string {
	t.Helper()
	all := map[string]string{}
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		text, err := os.ReadFile(path)
		name, _ := filepath.Rel(dir, path)
		all[name] = info.Mode().String() + " " + string(text)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return all
}

// The import says what it would write and writes nothing until it is told to. Then there is config.json and nothing else is
// changed, so the build from before finds everything, and the next worker runs with what this one runs with.
func TestImportMovesAMachineIntoTheFileAndTouchesNothingElse(t *testing.T) {
	for name, machine := range oldMachines {
		t.Run(name, func(t *testing.T) {
			stateDir, serve := machine.starts(t)
			w := serve()
			before := folder(t, stateDir)
			plan := w.importSettings(false)
			if len(plan.Stops) > 0 || plan.Written != "" || !reflect.DeepEqual(folder(t, stateDir), before) {
				t.Fatalf("asked what it would write, the daemon says %+v and leaves %v", plan, slices.Sorted(maps.Keys(folder(t, stateDir))))
			}
			// A change of the peers file and of admission.json counts at once, also for the import.
			if machine.files["admission.json"] != "" {
				putFile(t, filepath.Join(stateDir, "admission.json"), strings.Replace(machine.files["admission.json"], "12", "13", 1))
				before = folder(t, stateDir)
			}
			done := w.importSettings(true)
			if done.Written != config.PathIn(stateDir) || len(done.Stops) > 0 {
				t.Fatalf("the import says %+v", done)
			}
			after := folder(t, stateDir)
			for _, name := range []string{"config.json", "config.last-good.json", "config.json.lock"} {
				if !strings.HasPrefix(after[name], "-rw------- ") {
					t.Errorf("%s is %.12q", name, after[name])
				}
				delete(after, name)
			}
			if !reflect.DeepEqual(after, before) {
				t.Errorf("beside config.json the import changed the folder, which holds %v", slices.Sorted(maps.Keys(after)))
			}
			if name == "a laptop" { // whose servers.json knows the boxes by their Tailscale address alone
				file, _, err := config.Read(stateDir)
				if err != nil || len(file.Boxes) != 2 || file.Boxes[0].AdminToken != "srk_s3cret-one-admin" || file.Boxes[0].Near != "100.64.0.7" ||
					file.Boxes[1].AdminToken != "srk_s3cret-two-admin" || file.Boxes[1].Near != "100.64.0.8" {
					t.Errorf("the boxes are %+v, %v", file.Boxes, err)
				}
				if lost := strings.Join(plan.Lost, "\n"); !strings.Contains(lost, "one in servers.json has a private address alone (http://100.64.0.7:31415)") || !strings.Contains(lost, "tailscaleNodeID") {
					t.Errorf("what changes: %s", lost)
				}
			}
			next := serve()
			want := w.settings
			if machine.files["admission.json"] != "" {
				want.Turns = 13
			}
			if report := next.settingsReport(); !next.fromFile || len(config.Differ(next.settings, want)) > 0 || len(report.Disagree)+len(report.Problems)+len(report.Waiting) > 0 {
				t.Errorf("the next worker runs with %+v, want %+v, and says %+v", next.settings, want, report)
			}
			if again := next.importSettings(true); !again.File || again.Written != "" {
				t.Errorf("a second import says %+v", again)
			}
		})
	}
}

// What cannot be read, would not count, or would open the machine stops the import, and what the file has no place for is named.
func TestImportStopsAtWhatItWouldLose(t *testing.T) {
	token := []accesstoken.Role{accesstoken.RolePeer}
	for name, c := range map[string]struct {
		machine     oldMachine
		stops, lost string
		turnsTo     int // boxes that the next worker sends turns to
	}{
		"an account that is none":  {machine: oldMachine{env: map[string]string{"SUBROUTER_RESERVED_ACCOUNTS": "me=2"}}, stops: "SUBROUTER_RESERVED_ACCOUNTS"},
		"a torn peers file":        {machine: oldMachine{files: map[string]string{"peers.json": oldPeers[:60]}}, stops: "remote peers file"},
		"a torn servers.json":      {machine: oldMachine{files: map[string]string{"codex/servers.json": `{"servers":[{"adminToken":"s3cret`}}, stops: "servers.json"},
		"a torn admission.json":    {machine: oldMachine{files: map[string]string{"admission.json": `{"limit":`}}, stops: "admission.json"},
		"a box without a name":     {machine: oldMachine{env: map[string]string{"SUBROUTER_REMOTE_POOL": "https://203.0.113.5:31416"}}, stops: "SUBROUTER_REMOTE_POOL"},
		"a box without a token":    {machine: oldMachine{files: map[string]string{"peers.json": strings.Replace(oldPeers, "s3cret-one", "", 1)}}, stops: "one has no token"},
		"an address that is none":  {machine: oldMachine{files: map[string]string{"peers.json": oldPeers}, env: map[string]string{"SUBROUTER_PEER_TAILNET": "one=192.168.1.2"}}, stops: "boxes.one.near"},
		"no administrator":         {machine: oldMachine{args: []string{"--addr", "100.64.0.7:31415"}, env: map[string]string{"SUBROUTER_PROXY_TOKEN": "s3cret", "SUBROUTER_ADMIN_TOKEN": "s3cret"}, roles: token}, stops: "--role admin"},
		"nobody at the public one": {machine: oldMachine{args: []string{"--public-addr", "0.0.0.0:31416"}, env: map[string]string{"SUBROUTER_PROXY_TOKEN": "s3cret"}}, stops: "--role peer"},
		"shared tokens":            {machine: oldMachine{env: map[string]string{"SUBROUTER_ADMIN_TOKEN": "s3cret"}}, lost: "SUBROUTER_ADMIN_TOKEN: a shared token opens nothing"},
		"claims off":               {machine: oldMachine{env: map[string]string{"SUBROUTER_AUTO_RESET": "0"}}, lost: "SUBROUTER_AUTO_RESET=0"},
		"queues of its own":        {machine: oldMachine{files: map[string]string{"admission.json": `{"limit":12,"queue":3,"tune":{"on":false}}`}}, lost: "the queues, tune"},
		"some callers of a box":    {machine: oldMachine{files: map[string]string{"peers.json": strings.Replace(oldPeers, `"allow":""`, `"allow":"a,b"`, 1)}}, stops: "allow of one"},
		"a server by ssh":          {machine: servers("", `"name":"far","url":"http://100.64.0.9:31415","adminToken":"srk_s3cret","sshHost":"me@far"`), lost: "far in servers.json: sshHost is not taken over"},
		"a default server":         {machine: servers("", `"name":"far","url":"http://100.64.0.9:31415","adminToken":"srk_s3cret"`), lost: "a command without the name of a box acts on this machine"},
		"another address":          {machine: servers(oldPeers, `"name":"ONE","url":"http://100.64.0.7:31415","publicUrl":"https://203.0.113.9:31416","publicAdminToken":"srk_s3cret"`), stops: "ONE in servers.json has another address or fingerprint"},
		"another certificate":      {machine: servers(oldPeers, `"name":"one","url":"http://100.64.0.7:31415","fingerprint":"`+strings.Repeat("cd", 32)+`","adminToken":"srk_s3cret"`), stops: "one in servers.json has another address or fingerprint"},
		"another host":             {machine: servers(oldPeers, `"name":"one","url":"https://203.0.113.9:31416","adminToken":"srk_s3cret"`), stops: "one in servers.json has another address or fingerprint"},
		"another host at home":     {machine: servers(oldPeers, `"name":"one","url":"http://192.168.1.5:31415","adminToken":"srk_s3cret"`), stops: "one in servers.json has another address or fingerprint"},
		"another Tailscale one":    {machine: oldMachine{env: map[string]string{"SUBROUTER_PEER_TAILNET": "one=100.64.0.7"}, files: servers(oldPeers, `"name":"one","url":"http://100.64.0.8:31415","adminToken":"srk_s3cret"`).files}, stops: "one in servers.json has another address or fingerprint"},
		"a shared token for a box": {machine: servers(oldPeers, `"name":"one","url":"http://100.64.0.7:31415","adminToken":"s3cret"`), stops: "one in servers.json has a shared admin token"},
		"two tokens for a box":     {machine: servers("", `"name":"one","url":"http://100.64.0.7:31415","adminToken":"srk_s3cret-1","publicAdminToken":"srk_s3cret-2"`), stops: "one in servers.json has two admin tokens"},
		"a way that has no place":  {machine: servers(oldPeers, `"name":"one","url":"http://192.168.1.5:31415","publicUrl":"https://203.0.113.5:31416","adminToken":"srk_s3cret"`), lost: "its url http://192.168.1.5:31415 is not taken over", turnsTo: 1},
		"both places of one near":  {machine: oldMachine{env: map[string]string{"SUBROUTER_PEER_TAILNET": "one=100.64.0.7"}, files: servers(oldPeers, `"name":"one","url":"http://100.64.0.7:31415","adminToken":"srk_s3cret"`).files}, lost: "is taken for the box of that name", turnsTo: 1},
		"a gate for this machine":  {machine: oldMachine{env: map[string]string{"SUBROUTER_PROXY_TOKEN": "s3cret"}}, stops: "SUBROUTER_PROXY_TOKEN: programs on this machine"},
		"a gate for its socket":    {machine: oldMachine{args: []string{"--addr", "100.64.0.9:31415", "--unix-socket", "/tmp/x/claude.sock"}, env: map[string]string{"SUBROUTER_PROXY_TOKEN": "s3cret"}, roles: []accesstoken.Role{accesstoken.RoleAdmin}}, stops: "SUBROUTER_PROXY_TOKEN: programs on this machine"},
	} {
		t.Run(name, func(t *testing.T) {
			stateDir, serve := c.machine.starts(t)
			w := serve()
			for _, box := range w.settings.Boxes { // before the import too
				if box.AdminToken != "" && strings.Contains(c.stops, "servers.json has") {
					t.Errorf("%s gets the token of %s", box.Address, c.stops)
				}
			}
			done := w.importSettings(true)
			if stops, lost := strings.Join(done.Stops, "\n"), strings.Join(done.Lost, "\n"); !strings.Contains(stops, c.stops) || (stops == "") != (c.stops == "") || !strings.Contains(lost, c.lost) || strings.Contains(stops+lost, "s3cret") {
				t.Errorf("stops at %q, want %q; lost %q, want %q", stops, c.stops, lost, c.lost)
			}
			if config.Exists(stateDir) != (c.stops == "") || (done.Written != "") != (c.stops == "") {
				t.Errorf("config.json is there: %v, and the daemon says %q", config.Exists(stateDir), done.Written)
			}
			if done.Written == "" {
				return
			}
			if peers, _ := serve().server.PeerSet.Peers(); len(peers) != c.turnsTo { // a server that was no peer has no token for turns
				t.Errorf("the next worker sends turns to %d boxes, want %d", len(peers), c.turnsTo)
			}
		})
	}
	// The way out that the stop for a shared token names: the same secret in cloud.json.
	gated := oldMachine{env: map[string]string{"SUBROUTER_PROXY_TOKEN": "s3cret"}, files: map[string]string{"cloud.json": `{"version":1,"credentialSource":"local","localProxyToken":"s3cret"}`}}
	folder, serve := gated.starts(t)
	if done := serve().importSettings(true); done.Written == "" {
		t.Errorf("with the secret in cloud.json the import says %+v", done)
	}
	if file, _, err := config.Read(folder); err != nil || file.Token != "s3cret" {
		t.Errorf("the token is not carried over: %v", err)
	}
	// Another one there, set while the daemon runs, would shut out the programs that show the daemon's.
	folder, serve = gated.starts(t)
	w := serve()
	putFile(t, filepath.Join(folder, "cloud.json"), `{"version":1,"credentialSource":"local","localProxyToken":"s3cret-2"}`)
	if done := w.importSettings(true); done.Written != "" || !strings.Contains(strings.Join(done.Stops, "\n"), "two secrets") {
		t.Errorf("with another secret in cloud.json the import says %+v", done)
	}
	// Without the supervisor's address there is no `listen`.
	stateDir, _ := oldMachine{}.starts(t)
	t.Setenv(inheritedListenerFDEnv, "3")
	w = &worker{}
	if err := w.readFlags([]string{"--addr", "/x/worker.sock", "--sessions", filepath.Join(stateDir, "sessions.json")}); err != nil {
		t.Fatal(err)
	}
	if err := w.readSettings(); err != nil {
		t.Fatal(err)
	}
	if done := w.importSettings(true); len(done.Stops) != 1 || !strings.Contains(done.Stops[0], "cannot be told") || config.Exists(stateDir) {
		t.Errorf("where the supervisor's address cannot be told the import says %+v", done)
	}
}

// The person's side, over a real control.sock.
func TestSrConfigImportShowsAndThenWrites(t *testing.T) {
	stateDir, serve := oldMachines["a box"].starts(t)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "")
	run := func(args ...string) (string, error) {
		var said strings.Builder
		err := srRunner{program: "sr", out: &said, errOut: &said}.config(t.Context(), args)
		return said.String(), err
	}
	if _, err := run("import"); err == nil || !strings.Contains(err.Error(), controlSockName) {
		t.Errorf("with no daemon: %v", err)
	}
	w := serve()
	c := keepControlSock(filepath.Join(stateDir, controlSockName), func() error { return nil }, w.server.ControlHandler(), nil, w.server.Logger)
	t.Cleanup(c.closeOnce())
	for deadline := time.Now().Add(10 * time.Second); controlSockHere() == ""; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no control.sock")
		}
	}
	said, err := run("import")
	if err != nil || config.Exists(stateDir) {
		t.Fatalf("shown only: %v\n%s", err, said)
	}
	for _, want := range []string{"public_listen 0.0.0.0:31416 --public-addr", "memory 2500MiB GOMEMLIMIT", "accounts.big@example.com turns 30 SUBROUTER_PIN_ONLY_ACCOUNTS, admission.json",
		"boxes.one https://203.0.113.5:31416, shares clients remote-pools.json", "What changes with it: SUBROUTER_PROXY_TOKEN, SUBROUTER_ADMIN_TOKEN", "Nothing was written.", "sr config import --write"} {
		if !strings.Contains(strings.Join(strings.Fields(said), " "), want) {
			t.Errorf("sr config import lacks %q:\n%s", want, said)
		}
	}
	written, err := run("import", "--write")
	if err != nil || !config.Exists(stateDir) || !strings.Contains(written, "To go back") || !strings.Contains(written, "what was changed in it since then") || !strings.Contains(written, "config.last-good.json") {
		t.Errorf("with --write: %v\n%s", err, written)
	}
	if strings.Contains(said+written, "s3cret") {
		t.Errorf("a token is said:\n%s%s", said, written)
	}
	if again, err := run("import", "--write"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("a second time: %v\n%s", err, again)
	}
}

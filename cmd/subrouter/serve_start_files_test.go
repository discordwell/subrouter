//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
)

// startFile is a file that serve reads at its start, or leaves for the next
// start. Serve starts whatever one of them looks like, and answers a turn for
// Claude and one for Codex, unless it would serve wrongly without the file.
type startFile struct {
	path  string // under the home, as filepath.Match takes it
	whole string // what it holds, unless a run of serve writes it
	brief string // the same for one that serve deals with and deletes at its start
	stops string // why serve must not start
	kept  bool   // nobody else has what is in it: it stays on the disk, and the log names it
}

var startFiles = []startFile{
	{path: "cloud.json", whole: `{"version":1,"credentialSource":"local"}`, kept: true,
		stops: "it says whose accounts are served: this machine's, or a team's at cmux.com"},
	{path: "state/codex/accounts", kept: true, stops: "it holds every Codex login, and all their chats would move"},
	{path: "state/public-tls-*.pem", kept: true, stops: "with a new certificate no machine that pinned this one gets in"},

	{path: "state/codex/claude.json", kept: true},
	{path: "state/codex/claude.json.last"},
	{path: "state/codex/accounts/codex-owner-*.json", kept: true},
	{path: "state/codex/claude/*/.credentials.json", kept: true},
	{path: "state/codex/.pending-codex-attestations/x.json", brief: `{"version":1}`, kept: true},
	// A person asked an older build to delete these.
	{path: "state/codex/accounts/x.json.delete-staged", brief: `{"email":"x"}`},
	{path: "state/codex/.account-rollback-active", brief: `{"version":2,"target":"claude-profile-delete"}`},
	{path: "state/qwen-console/x.delete-journal.json", brief: `{"version":2}`},
	{path: "state/sessions.json", kept: true},
	{path: "state/access-tokens.json", kept: true},
	{path: "state/config.json", whole: `{"token":"the-proxy-token","public_listen":"127.0.0.1:0","boxes":[{"name":"box","address":"http://127.0.0.1:1","token":"the-token-of-the-box"}]}`, kept: true},
	{path: "state/config.last-good.json"},
	{path: "state/tenants.json", whole: `{"tenants":[]}`},
	{path: "state/grok/oauth.json", whole: `{"access_token":"a","refresh_token":"b"}`, kept: true},
	{path: ".codex/auth.json", whole: `{"auth_mode":"chatgpt","tokens":{"access_token":"x","refresh_token":"y","id_token":"z"}}`},

	// What the daemon keeps for itself. It is read again, or its loss is a
	// moment without a number.
	{path: "state/codex/.account-generation", whole: "0123456789abcdef0123456789abcdef"},
	{path: "state/codex/.usage-status-snapshot.json"},
	{path: "state/codex/.usage-throttle/x.json", whole: `{"schema_version":1}`},
	{path: "state/codex/accounts/claude-cost-state.json", whole: `{"keys":{},"revoked":{}}`},
	{path: "state/codex/accounts/.migration-batches", whole: "-"},
	{path: "state/codex-usage-scores.json", whole: `{}`},
	{path: "state/auto-reset/2a8452b4ea1b0199.json", whole: `{}`, kept: true},
	{path: "state/codex/terminal-refresh/*.status"},
	{path: "state/machine-bindings.json", whole: `{}`},
	{path: "state/peer-holds.json", whole: `{}`},
	{path: "state/peer-holds-box.json", whole: `{}`},
	{path: "state/silent-peer-holds.json", whole: `{}`},
	{path: "state/session-burn.json", whole: `{}`},
	{path: "state/token-usage.jsonl"},
	{path: "state/usage-history.jsonl", whole: "{}\n"},
	{path: "state/error-events.jsonl", whole: "{}\n"},

	{path: "state/*.lock"},
	{path: "state/codex/.account-import.lock"},
	{path: "state/codex/*.lock"},
	{path: "state/codex/claude/*.lock"},
	{path: "state/codex/accounts/*.lock"},
	{path: ".claude/.subrouter-*.lock"},
}

func TestServeStartsWhateverOneOfItsFilesLooksLike(t *testing.T) {
	provider := friendlyProvider(t)
	program := serveProgram(t)
	home := startFilesHome(t)
	withoutBoxes(t, home) // a turn waits for a box that may take it
	if child, stopped := serveIn(t, program, home, provider.URL); stopped {
		t.Fatalf("serve does not start on whole files:\n%s", child.output.String())
	} else {
		child.answers(t)
		child.stop(t, syscall.SIGTERM, time.Minute)
	}
	// Serve writes the counts of tokens every three minutes, and those since then when it ends, or each update would lose some.
	if counts, err := os.ReadFile(filepath.Join(home, "state", "token-usage.jsonl")); err != nil || !strings.Contains(string(counts), `"provider":"claude"`) || !strings.Contains(string(counts), `"provider":"codex"`) {
		t.Errorf("the turns of a moment ago are not in the counts: %s, %v", counts, err)
	}

	var found []string
	_ = filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			found = append(found, strings.TrimPrefix(path, home+"/"))
		}
		return err
	})
	damaged := map[string]startFile{}
	found = append(found, "state/codex/accounts")
	for _, file := range startFiles {
		if file.brief != "" {
			found = append(found, file.path)
		}
	}
	for _, path := range found {
		row := -1
		for i, file := range startFiles {
			if match, _ := filepath.Match(file.path, path); match {
				row = i
				break
			}
		}
		if row < 0 {
			t.Errorf("serve keeps %s, and startFiles does not say what its loss may cost", path)
			continue
		}
		damaged[path] = startFiles[row]
	}
	for path, file := range damaged {
		for _, damage := range []string{"torn", "empty", "closed", "a folder"} {
			t.Run(damage+"/"+path, func(t *testing.T) {
				t.Parallel()
				testDamagedStart(t, program, home, provider.URL, path, file, damage)
			})
		}
	}
}

func testDamagedStart(t *testing.T, program, whole, provider, name string, file startFile, damage string) {
	home := openTempDir(t)
	runCommand(t, "cp", "-a", whole+"/.", home)
	listenSomewhere(t, home)
	path := filepath.Join(home, name)
	if file.brief != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(file.brief), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	body, isFolder := damageFile(t, path, damage)

	child, stopped := serveIn(t, program, home, provider)
	said := strings.ReplaceAll(child.output.String(), home, "")
	if stopped != (file.stops != "") {
		t.Errorf("serve stopped: %v; want it to stop only where %q\n%s", stopped, file.stops, said)
	}
	if !stopped {
		child.answers(t)
		said = strings.ReplaceAll(child.output.String(), home, "")
	}
	names, called := 0, filepath.Base(name)
	if strings.HasPrefix(called, ".credentials") {
		called = filepath.Base(filepath.Dir(name))
	}
	for line := range strings.Lines(said) {
		if strings.Contains(line, called) {
			names++
		}
	}
	if !file.kept || len(body) == 0 && damage != "a folder" {
		return
	}
	if names == 0 {
		t.Errorf("nothing that serve says names the file:\n%s", said)
	}
	if damage == "a folder" || isFolder {
		return
	}
	copies, _ := filepath.Glob(path + "*")
	for _, copied := range copies {
		_ = os.Chmod(copied, 0o600)
		if text, _ := os.ReadFile(copied); bytes.Equal(text, body) {
			return
		}
	}
	t.Errorf("what was in the file is gone; beside it lie %v", copies)
}

// Whatever happens to the list of the Claude accounts, their logins are as good
// as before.
func TestADamagedListOfClaudeAccountsStopsNobody(t *testing.T) {
	provider, program := friendlyProvider(t), serveProgram(t)
	start := func(t *testing.T) (home, list string, serve func() *serveChild) {
		home = startFilesHome(t)
		withoutBoxes(t, home) // a turn waits for a box that may take it
		return home, filepath.Join(home, "state/codex/claude.json"), func() *serveChild {
			child, stopped := serveIn(t, program, home, provider.URL)
			if stopped {
				t.Fatalf("serve does not start:\n%s", child.output.String())
			}
			return child
		}
	}
	const warm, later = "11111111-2222-3333-4444-555555555555", "11111111-2222-3333-4444-666666666666"

	for _, damage := range []string{"torn", "empty", "closed", "a folder"} {
		t.Run("while serve runs/"+damage, func(t *testing.T) {
			t.Parallel()
			_, list, serve := start(t)
			child := serve()
			child.answers(t)
			damageFile(t, list, damage)
			for _, chat := range []string{warm, later, warm} {
				if status, text, _ := child.turn(t, claudeTurns, chat); status != http.StatusOK {
					t.Errorf("a turn is answered %d %s", status, text)
				}
			}
			if said := strings.Count(child.output.String(), list); said != 1 {
				t.Errorf("serve names the list %d times, want once:\n%s", said, child.output.String())
			}
			resp, err := http.Get(child.base + "/_subrouter/usage-status?refresh=1")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if page, _ := io.ReadAll(resp.Body); !bytes.Contains(page, []byte(list)) || !bytes.Contains(page, []byte(`"harbor"`)) {
				t.Errorf("the status page names the list and the accounts: %s", page)
			}
		})
	}

	t.Run("a login that is on its way to a server is not served", func(t *testing.T) {
		t.Parallel()
		home, list, serve := start(t)
		store := agentclaude.Store{Dir: filepath.Join(home, "state/codex")}
		if err := store.MarkProfileMoving("meadow", "box", ""); err != nil {
			t.Fatal(err)
		}
		damageFile(t, list, "torn")
		child := serve()
		for i := range 6 {
			if status, text, account := child.turn(t, claudeTurns, fmt.Sprintf("11111111-2222-3333-4444-%012d", i)); status != http.StatusOK || account != "harbor" {
				t.Errorf("a turn is answered %d %s by %q, want harbor", status, text, account)
			}
		}
		if meadow, _ := store.FindProfile("meadow"); meadow.MovingTo != "box" {
			t.Errorf("the list has lost the move: %+v", meadow)
		}
	})

	for _, when := range []string{"before serve starts", "while serve runs"} {
		t.Run("with its copy/"+when, func(t *testing.T) {
			t.Parallel()
			_, list, serve := start(t)
			spoil := func() {
				for _, path := range []string{list, list + ".last"} {
					if err := os.WriteFile(path, []byte(`{"profiles": {"har`), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			var child *serveChild
			if when == "while serve runs" {
				child = serve()
				spoil()
			} else {
				spoil()
				child = serve()
			}
			for _, chat := range []string{warm, later} {
				if status, text, _ := child.turn(t, codexTurns, chat); status != http.StatusOK {
					t.Errorf("a Codex turn is answered %d %s", status, text)
				}
				status, text, _ := child.turn(t, claudeTurns, chat)
				if status != http.StatusServiceUnavailable || !strings.Contains(text, list) || strings.Contains(text, "refused") || strings.Contains(text, "re-auth") {
					t.Errorf("a Claude turn is answered %d %s, want what is wrong on this machine", status, text)
				}
			}
		})
	}
}

// A folder of logins that cannot be listed has them all.
func TestAFolderOfClaudeLoginsThatCannotBeListed(t *testing.T) {
	provider, program := friendlyProvider(t), serveProgram(t)
	for _, damage := range []string{"torn", "closed"} {
		for _, when := range []string{"before serve starts", "while serve runs"} {
			t.Run(damage+"/"+when, func(t *testing.T) {
				t.Parallel()
				home := startFilesHome(t)
				withoutBoxes(t, home)
				folder := filepath.Join(home, "state/codex/claude")
				if when == "before serve starts" {
					damageFile(t, folder, damage)
				}
				child, stopped := serveIn(t, program, home, provider.URL)
				if stopped {
					t.Fatalf("serve does not start:\n%s", child.output.String())
				}
				if when == "while serve runs" {
					child.answers(t)
					damageFile(t, folder, damage)
				}
				const chat = "11111111-2222-3333-4444-555555555555"
				for range 2 {
					if status, text, _ := child.turn(t, codexTurns, chat); status != http.StatusOK {
						t.Errorf("a Codex turn is answered %d %s", status, text)
					}
					status, text, _ := child.turn(t, claudeTurns, chat)
					if status != http.StatusServiceUnavailable || !strings.Contains(text, `"harbor"`) || !strings.Contains(text, `"meadow"`) ||
						strings.Contains(text, "refused") || strings.Contains(text, "re-auth") {
						t.Errorf("a Claude turn is answered %d %s, want what is wrong on this machine", status, text)
					}
				}
			})
		}
	}
}

// damageFile spoils the file at path, or the folder, and returns what it holds
// then.
func damageFile(t *testing.T, path, damage string) (body []byte, isFolder bool) {
	t.Helper()
	body, err := os.ReadFile(path)
	isFolder = err != nil
	switch {
	case damage == "torn" && isFolder:
		err = os.Rename(path, path+".away")
		body = []byte("no folder")
		if err == nil {
			err = os.WriteFile(path, body, 0o600)
		}
	case damage == "torn":
		body = body[:(len(body)+1)/2]
		err = os.WriteFile(path, body, 0o600)
	case damage == "empty" && !isFolder:
		body = nil
		err = os.WriteFile(path, nil, 0o600)
	case damage == "closed":
		err = os.Chmod(path, 0)
		t.Cleanup(func() { _ = os.Chmod(path, 0o700) }) // or TempDir can't delete it
	case damage == "a folder" && !isFolder:
		if err = os.Remove(path); err == nil {
			err = os.Mkdir(path, 0o700)
		}
	default:
		t.Skip("a folder is there")
	}
	if err != nil {
		t.Fatal(err)
	}
	return body, isFolder
}

func friendlyProvider(t *testing.T) *httptest.Server {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(provider.Close)
	return provider
}

func serveProgram(t *testing.T) string {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(openTempDir(t), "serve")
	runCommand(t, "cp", self, program)
	return program
}

func startFilesHome(t *testing.T) string {
	// A daemon binds control.sock.<pid> in its state folder, and a socket's path has 107 characters at most. In t.TempDir the name of
	// the test, TMPDIR and the digits of a random number decided whether it could: it looks again only after a minute.
	home := claudeSocketTestDir(t)
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, "state")
	for _, name := range []string{"copper", "tin"} {
		auth := codexAuthValidFor(name+"@example.com", "acct_"+name, 30*24*time.Hour)
		id, err := accounts.CodexOAuthIdentifier(auth)
		if err == nil {
			err = accounts.CodexStore{Dir: filepath.Join(state, "codex", "accounts")}.SaveStored(accounts.StoredCodexAccount{
				Email: id, OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin, Auth: auth})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"harbor", "meadow"} {
		if err := (agentclaude.Store{Dir: filepath.Join(state, "codex")}).ImportProfileCredential(name, agentclaude.CredentialInfo{
			AccessToken: "access-" + name, RefreshToken: "refresh-" + name, ExpiresAt: time.Now().Add(20 * 24 * time.Hour).UnixMilli(),
			Scopes: []string{"user:inference"}, SubscriptionType: "max"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := (accesstoken.Store{Path: accesstoken.PathIn(state), Now: time.Now}).Mint("phone", accesstoken.RolePeer, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, file := range startFiles {
		if file.whole == "" {
			continue
		}
		path := filepath.Join(home, file.path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(file.whole), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	listenSomewhere(t, home)
	return home
}

func withoutBoxes(t *testing.T, home string) {
	t.Helper()
	if err := config.Change(filepath.Join(home, "state"), "", func(settings *config.Settings) error { settings.Boxes = nil; return nil }); err != nil {
		t.Fatal(err)
	}
}

// listenSomewhere has home's daemon listen on a port that is free now.
func listenSomewhere(t *testing.T, home string) {
	t.Helper()
	if err := config.Change(filepath.Join(home, "state"), "", func(settings *config.Settings) error {
		settings.Listen = reserveSupervisorAddress(t)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// serveIn runs serve in home until it answers or leaves. Root may read every
// file, so a serve that root starts runs as nobody.
func serveIn(t *testing.T, program, home, provider string, change ...func(*serveChild)) (child *serveChild, stopped bool) {
	settings, _, _, err := config.Load(filepath.Join(home, "state"))
	if err != nil {
		t.Fatal(err)
	}
	addr := settings.Listen
	argv, _ := json.Marshal([]string{"--sessions", filepath.Join(home, "state", "sessions.json"),
		"--claude-upstream", provider, "--codex-upstream", provider + "/backend-api/codex", "--shutdown-timeout", "5s"})
	child = &serveChild{base: "http://" + addr, output: &lockedBuffer{}, exited: make(chan struct{}), cmd: exec.Command(program, "-test.run=^$")}
	child.cmd.Env = append(append(os.Environ(), serveChildSandbox(home)...), "SUBROUTER_TEST_SERVE_CHILD="+string(argv),
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=")
	child.cmd.Stdout, child.cmd.Stderr = child.output, child.output
	for _, change := range change {
		change(child)
	}
	if os.Geteuid() == 0 {
		runCommand(t, "chown", "-R", "65534:65534", home)
		child.cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	}
	if err := child.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = child.cmd.Wait()
		close(child.exited)
	}()
	t.Cleanup(func() {
		_ = child.cmd.Process.Kill()
		<-child.exited
	})
	client := &http.Client{Timeout: 2 * time.Second}
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		select {
		case <-child.exited:
			if strings.Contains(child.output.String(), "address already in use") {
				return serveIn(t, program, home, provider, change...)
			}
			return child, true
		default:
		}
		if resp, err := client.Get(child.base + "/_subrouter/health"); err == nil {
			resp.Body.Close()
			return child, false
		}
	}
	t.Fatalf("serve neither answers nor leaves:\n%s", child.output.String())
	return nil, false
}

// answers has serve answer a turn for each agent.
func (c *serveChild) answers(t *testing.T) {
	t.Helper()
	for _, path := range []string{claudeTurns, codexTurns} {
		status, text, account := c.turn(t, path, "11111111-2222-3333-4444-555555555555")
		if status != http.StatusOK || strings.HasPrefix(account, "codex-owner-") != (path == codexTurns) {
			t.Errorf("a turn on %s is answered %d %s by %q; serve's output:\n%s", path, status, text, account, c.output.String())
		}
	}
}

const (
	claudeTurns = "/v1/messages"
	codexTurns  = "/v1/responses"
)

func (c *serveChild) turn(t *testing.T, path, chat string) (status int, text, account string) {
	t.Helper()
	header, body := "X-Claude-Code-Session-Id", `{"model":"claude-opus-4-6","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`
	if path == codexTurns {
		header, body = "session_id", `{"model":"gpt-5.6-codex","stream":true,"input":"hi"}`
	}
	req, err := http.NewRequest(http.MethodPost, c.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer the-proxy-token") // config.json's
	req.Header.Set(header, chat)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%v; serve's output:\n%s", err, c.output.String())
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer), resp.Header.Get("X-Subrouter-Account")
}

// openTempDir is t.TempDir for more users than this one.
func openTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runCommand(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatal(fmt.Errorf("%s: %w: %s", name, err, out))
	}
}

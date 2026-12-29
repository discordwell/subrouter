//go:build !windows

package main

import (
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
)

// stranger is a machine of somebody new: a home folder, the program, and made-up clients that do what their settings tell them. The
// real program runs there as a process of its own, and a made-up provider stands behind its daemon.
type stranger struct {
	home, bin, program, listen, provider string
	env                                  []string
}

// The made-up clients read their settings as the real ones do, send one turn, try again as long as they are refused, and print the
// events of a run without a screen.
const (
	madeUpClaude = `#!/bin/sh
url=https://api.anthropic.com token=own
for word in "$@"; do [ "$last" = --settings ] && settings=$word; last=$word; done
url=$(sed -n 's/.*"ANTHROPIC_BASE_URL": "\([^"]*\)".*/\1/p' "$settings") token=$(sed -n 's/.*"ANTHROPIC_AUTH_TOKEN": "\([^"]*\)".*/\1/p' "$settings")
[ -z "$ANTHROPIC_BASE_URL" ] || url=$ANTHROPIC_BASE_URL
session=11111111-2222-4333-8444-555555555555
while :; do
  code=$(curl -s -o /dev/null -w '%{http_code}' "$url/v1/messages" -H "Authorization: Bearer $token" -H "X-Claude-Code-Session-Id: $session" -H 'Content-Type: application/json' \
    -d '{"model":"claude-haiku-4-5","max_tokens":9,"messages":[{"role":"user","content":"hi"}]}')
  [ "$code" = 200 ] && break
  echo '{"type":"system","subtype":"api_retry","attempt":1,"error_status":'"$code"',"error":"server_error"}'; sleep 1
done
echo '{"type":"result","subtype":"success","result":"ready","session_id":"'$session'"}'
`
	madeUpCodex = `#!/bin/sh
[ "$1" = login ] && exit 1
for word in "$@"; do case $word in openai_base_url=*) url=$(printf %s "${word#*=}" | tr -d '"');; esac; done
session=99999999-2222-4333-8444-555555555555
echo '{"type":"thread.started","thread_id":"'$session'"}'
code=$(curl -s -o /dev/null -w '%{http_code}' "$url/responses" -H "Authorization: Bearer its-own-login" -H "session-id: $session" -H "thread-id: $session" -H 'Content-Type: application/json' \
  -d '{"model":"gpt-5.6-sol","stream":true,"store":false,"instructions":"x","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}')
[ "$code" = 200 ] || { echo '{"type":"turn.failed","error":{"message":"unexpected status '"$code"'"}}'; exit 1; }
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ready"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`
)

func newStranger(t *testing.T, clients ...string) *stranger {
	t.Helper()
	folder := claudeSocketTestDir(t) // the path of control.sock has to be short
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	free.Close()
	s := &stranger{home: filepath.Join(folder, "home"), bin: filepath.Join(folder, "bin"), listen: free.Addr().String()}
	for _, dir := range []string{s.home, s.bin} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range clients {
		if err := os.WriteFile(filepath.Join(s.bin, name), []byte(map[string]string{"claude": madeUpClaude, "codex": madeUpCodex}[name]), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.program = buildOf(t, filepath.Join(folder, "sr"), "v9.9.1", "", "")
	s.env = []string{"HOME=" + s.home, "PATH=" + s.bin + ":/usr/bin:/bin", "TMPDIR=" + folder, "USER=somebody", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1",
		"XDG_RUNTIME_DIR=" + folder} // where no systemd answers
	return s
}

// daemon starts one of this build, as somebody who keeps one in a terminal. The provider refuses a login that is called spent.
func (s *stranger) daemon(t *testing.T, token string) {
	t.Helper()
	settings := `{"listen":"` + s.listen + `"}`
	if token != "" {
		settings = `{"listen":"` + s.listen + `","token":"` + token + `"}`
	}
	s.put(t, ".subrouter/config.json", settings)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case strings.Contains(r.Header.Get("Authorization"), "spent"):
			w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
			w.Header().Set("anthropic-ratelimit-unified-5h-utilization", "1")
			w.Header().Set("anthropic-ratelimit-unified-5h-reset", fmt.Sprint(time.Now().Add(3*time.Hour).Unix()))
			w.WriteHeader(http.StatusTooManyRequests)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"ready"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)
	output := &lockedBuffer{}
	daemon := exec.Command(s.program, "serve", "--fetch-usage=false", "--claude-upstream", provider.URL, "--codex-upstream", provider.URL+"/codex")
	daemon.Env, daemon.Dir, daemon.Stdout, daemon.Stderr = s.env, s.home, output, output
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = daemon.Process.Signal(syscall.SIGTERM)
		_ = daemon.Wait()
		if t.Failed() {
			t.Logf("the daemon said:\n%s", output)
		}
	})
	if !waitForHealth(t.Context(), "http://"+s.listen, setupWaitTimeout) {
		t.Fatalf("the daemon does not answer:\n%s", output)
	}
}

func (s *stranger) put(t *testing.T, path, text string) {
	t.Helper()
	putFile(t, filepath.Join(s.home, path), text)
}

func (s *stranger) file(path string) string {
	body, _ := os.ReadFile(filepath.Join(s.home, path))
	return string(body)
}

func (s *stranger) sr(words ...string) (said string, err error) {
	command := exec.Command(s.program, words...)
	command.Env, command.Dir = s.env, s.home
	out, err := command.CombinedOutput()
	return string(out), err
}

// alone gives the machine a network of its own, where nobody has the address that a new daemon takes.
func (s *stranger) alone(t *testing.T) {
	t.Helper()
	if !tcpAnswers(config.DefaultListen) {
		return
	}
	if err := exec.Command("unshare", "-cn", "true").Run(); err != nil {
		t.Skipf("a daemon runs at %s, and this machine gives nobody a network of its own: %v", config.DefaultListen, err)
	}
	inside := s.program + "-inside"
	if err := os.WriteFile(inside, []byte("#!/bin/sh\nexec unshare -cn '"+s.program+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.program = inside
}

// atATerminal types keys at a real one.
func (s *stranger) atATerminal(t *testing.T, keys string, words ...string) string {
	t.Helper()
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("no script(1), which has a terminal to give")
	}
	line := []string{"-q", "/dev/null", s.program}
	if out, _ := exec.Command("script", "--version").CombinedOutput(); strings.Contains(string(out), "util-linux") {
		line = []string{"-qec", s.program + " " + strings.Join(words, " "), "/dev/null"}
		words = nil
	}
	command := exec.Command("script", append(line, words...)...)
	command.Env, command.Dir, command.Stdin = append(slices.Clone(s.env), "TERM=dumb"), s.home, strings.NewReader(keys)
	out, _ := command.CombinedOutput()
	return string(out)
}

// signedIn plants a login or a key as signing in leaves it.
func (s *stranger) signedIn(t *testing.T, provider accounts.Provider, name string) {
	t.Helper()
	folder := filepath.Join(s.home, ".subrouter", "codex")
	var err error
	switch provider {
	case accounts.ProviderClaude:
		err = (agentclaude.Store{Dir: folder}).ImportProfileCredential(name, agentclaude.CredentialInfo{AccessToken: "access-" + name, RefreshToken: "refresh-" + name,
			ExpiresAt: time.Now().Add(20 * 24 * time.Hour).UnixMilli(), Scopes: []string{"user:inference"}, SubscriptionType: "max"})
	case accounts.ProviderCodex:
		auth := codexAuthValidFor(name+"@example.com", "acct_"+name, 30*24*time.Hour)
		var id string
		if id, err = accounts.CodexOAuthIdentifier(auth); err == nil {
			err = accounts.CodexStore{Dir: filepath.Join(folder, "accounts")}.SaveStored(accounts.StoredCodexAccount{Email: id, OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin, Auth: auth})
		}
	default:
		_, _, err = accounts.CodexStore{Dir: filepath.Join(folder, "accounts")}.AddProviderAPIKey(provider, name, "sk-made-up-0123456789")
	}
	if err != nil {
		t.Fatal(err)
	}
}

// tree is every file under the home folder with what is in it.
func (s *stranger) tree(t *testing.T) string {
	t.Helper()
	var all strings.Builder
	err := filepath.WalkDir(s.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		body, _ := os.ReadFile(path)
		_, err = fmt.Fprintf(&all, "%s %q\n", strings.TrimPrefix(path, s.home), body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return all.String()
}

// --no-login signs in nowhere, neither at cmux.com nor for a client that has no account yet: it says how somebody does.
func TestSetupWithNoLoginOpensNoBrowser(t *testing.T) {
	s := newStranger(t, "claude")
	s.daemon(t, "")
	if said := s.atATerminal(t, "q\n", "setup"); !strings.Contains(said, "open your browser") {
		t.Fatalf("without the option nobody is asked to sign in, so this shows nothing:\n%s", said)
	}
	before := s.tree(t)
	if said := s.atATerminal(t, "q\n", "setup", "--no-login"); strings.Contains(said, "browser") || !strings.Contains(said, "claude addr") {
		t.Errorf("setup --no-login:\n%s", said)
	}
	if said, err := s.sr("setup", "--no-login", "--storage", "hosted", "--yes"); err == nil || !strings.Contains(said, "sr login") && !strings.Contains(said, " login. Nothing was changed") {
		t.Errorf("setup --no-login --storage hosted: %v\n%s", err, said)
	}
	if after := s.tree(t); after != before {
		t.Errorf("something was changed:\n%s\nbefore:\n%s", after, before)
	}
}

// 2026-12-29, found in the review: setup wrote a token before it asked, and "nothing was changed" was not true. Now not one file of
// the home folder is other than before until somebody at a terminal agrees.
func TestSetupWritesNothingBeforeAYes(t *testing.T) {
	for name, before := range map[string]func(t *testing.T, s *stranger){
		"a new machine": func(*testing.T, *stranger) {},
		"with a login":  func(t *testing.T, s *stranger) { s.signedIn(t, accounts.ProviderClaude, "work") },
		"the last release": func(t *testing.T, s *stranger) {
			s.put(t, ".config/subrouter/cloud.json", `{"version":1,"localProxyToken":"own-token","credentialSource":"local"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStranger(t, "claude", "codex")
			s.alone(t)
			before(t, s)
			was := s.tree(t)
			same := func(said string) {
				t.Helper()
				if now := s.tree(t); now != was {
					t.Errorf("it said\n%s\nand the home folder went from\n%s\nto\n%s", said, was, now)
				}
			}
			said, err := s.sr("setup")
			if same(said); err == nil {
				t.Errorf("with nobody to agree it ends well:\n%s", said)
			}
			said, _ = s.sr("setup", "--plan")
			same(said)
			if said = s.atATerminal(t, "q\n", "setup"); !strings.Contains(said, "Enter to start") || !strings.Contains(said, "Nothing was changed") {
				t.Errorf("after q it says:\n%s", said)
			}
			same(said)
		})
	}
}

// Each client is sent through Subrouter when it had an answer that way, and only then: one login of one provider is a pool for its own
// client, and says nothing about the other. Everybody hears what is missing.
func TestSetupSendsAClientHereAfterItsOwnAnswer(t *testing.T) {
	const claudes, codexes = "ANTHROPIC_BASE_URL", "openai_base_url"
	for name, c := range map[string]struct {
		has     []accounts.Provider
		login   string
		env     string
		token   string // that the daemon asks this machine's programs for
		words   []string
		before  map[string]string
		claude  bool // goes through Subrouter afterwards
		codex   bool
		refused bool
		says    []string
	}{
		"a Claude login alone": {has: []accounts.Provider{accounts.ProviderClaude}, claude: true, says: []string{"Claude Code answered, on work", "Codex stays as it is", "codex add"}},
		"a Codex login alone":  {has: []accounts.Provider{accounts.ProviderCodex}, codex: true, says: []string{"Codex answered, on work@example.com", "Claude Code stays as it is", "claude addr"}},
		"both":                 {has: []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex}, claude: true, codex: true},
		"one of the two":       {has: []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex}, words: []string{"codex"}, codex: true},
		"a token that setup once made": {has: []accounts.Provider{accounts.ProviderCodex}, token: "made-by-setup", codex: true, says: []string{"no token any more"},
			before: map[string]string{".config/subrouter/cloud.json": `{"version":1,"localProxyToken":"made-by-setup"}`}},
		"a token that a person set": {has: []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex}, token: "set-by-hand", claude: true, says: []string{"Codex stays as it is", "config unset token"}},
		"another provider's key":    {has: []accounts.Provider{accounts.ProviderOpenRouter}, says: []string{"/openrouter"}},
		"an account at its limit": {has: []accounts.Provider{accounts.ProviderClaude}, login: "spent", refused: true,
			says: []string{"at its limit", "was not changed", "setup claude"}},
		"a shell that sends it elsewhere": {has: []accounts.Provider{accounts.ProviderClaude}, env: "ANTHROPIC_BASE_URL=PROVIDER", refused: true, says: []string{"not by way of Subrouter", "ANTHROPIC_BASE_URL"}},
		"a key of its own in the settings": {has: []accounts.Provider{accounts.ProviderClaude}, before: map[string]string{".claude/settings.json": `{"env":{"ANTHROPIC_API_KEY":"sk-x"}}`},
			says: []string{"Claude Code stays as it is", "ANTHROPIC_API_KEY"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStranger(t, "claude", "codex")
			for _, provider := range c.has {
				login := "work"
				if c.login != "" {
					login = c.login
				}
				s.signedIn(t, provider, login)
			}
			for path, text := range c.before {
				s.put(t, path, text)
			}
			s.daemon(t, c.token)
			if c.env != "" {
				elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				t.Cleanup(elsewhere.Close)
				s.env = append(s.env, strings.ReplaceAll(c.env, "PROVIDER", elsewhere.URL))
			}
			claudeWas, codexWas := s.file(".claude/settings.json"), s.file(".codex/config.toml")
			said, err := s.sr(append([]string{"setup", "--yes"}, c.words...)...)
			if (err != nil) != c.refused {
				t.Errorf("it ends with %v:\n%s", err, said)
			}
			for _, word := range c.says {
				if !strings.Contains(said, word) {
					t.Errorf("it does not say %q:\n%s", word, said)
				}
			}
			claudeIs, codexIs := s.file(".claude/settings.json"), s.file(".codex/config.toml")
			if strings.Contains(claudeIs, claudes) != c.claude || c.claude && !strings.Contains(claudeIs, s.listen) || !c.claude && claudeIs != claudeWas {
				t.Errorf("Claude Code's settings are\n%s\nand setup said\n%s", claudeIs, said)
			}
			if strings.Contains(codexIs, codexes) != c.codex || c.codex && !strings.Contains(codexIs, s.listen) || !c.codex && codexIs != codexWas {
				t.Errorf("Codex's settings are\n%s\nand setup said\n%s", codexIs, said)
			}
			if c.codex { // plain codex, which can show no token
				answer, err := http.Post("http://"+s.listen+"/v1/responses", "application/json", strings.NewReader(`{"model":"gpt-5.6-sol","stream":true,"input":[]}`))
				if err != nil || answer.StatusCode != http.StatusOK {
					t.Errorf("a turn of plain codex: %v %v", answer, err)
				}
			}
			if s.file(".config/subrouter/cloud.json") != c.before[".config/subrouter/cloud.json"] {
				t.Error("setup writes a cloud.json, which says where logins go")
			}
			// Again, it changes nothing, and cleanup leaves each file as the person had it.
			was := s.file(".claude/settings.json") + s.file(".codex/config.toml") + s.file(".subrouter/config.json")
			if said, err := s.sr(append([]string{"setup", "--yes"}, c.words...)...); (err != nil) != c.refused || s.file(".claude/settings.json")+s.file(".codex/config.toml")+s.file(".subrouter/config.json") != was {
				t.Errorf("a second run (%v) changes the files, or says\n%s", err, said)
			}
			if said, err := s.sr("cleanup", "--yes"); err != nil || s.file(".claude/settings.json") != claudeWas || s.file(".codex/config.toml") != codexWas {
				t.Errorf("after cleanup (%v) the files are\n%s\n%s\nand it said\n%s", err, s.file(".claude/settings.json"), s.file(".codex/config.toml"), said)
			}
		})
	}
}

// 2026-12-29, found in the review: a cleanup that was cut off while an open Claude Code read its settings left them half done. The next
// one found nothing to do there, and setup took them for somebody else's.
func TestACleanupThatWasCutOffIsFinished(t *testing.T) {
	t.Parallel()
	const path, theirs = ".claude/settings.json", "{\n    \"model\": \"opus\",  \"env\": {\"FOO\":\"1\"}}\n"
	s := newStranger(t, "claude")
	s.signedIn(t, accounts.ProviderClaude, "work")
	s.put(t, path, theirs)
	s.daemon(t, "")
	setup := func() string {
		t.Helper()
		if said, err := s.sr("setup", "claude", "--yes"); err != nil || !strings.Contains(s.file(path), s.listen) {
			t.Fatalf("%v: %s\n%s", err, said, s.file(path))
		}
		return s.file(path)
	}
	cutOff := func() {
		t.Helper()
		cleanup := exec.Command(s.program, "cleanup", "--yes")
		cleanup.Env, cleanup.Dir = s.env, s.home
		if err := cleanup.Start(); err != nil {
			t.Fatal(err)
		}
		half := lookUntil(10*time.Second, func() bool { return s.file(path) != "" && !strings.Contains(s.file(path), s.listen) })
		if _ = cleanup.Process.Kill(); cleanup.Wait() == nil || !half || s.file(path) == theirs {
			t.Fatalf("it was not cut off in the middle:\n%s", s.file(path))
		}
	}
	before := setup()
	cutOff()
	if now := setup(); now != before {
		t.Errorf("setup writes\n%s\nand wrote\n%s", now, before)
	}
	cutOff()
	if said, err := s.sr("cleanup", "--yes"); err != nil || s.file(path) != theirs {
		t.Errorf("the next cleanup (%v) says\n%s\nand leaves\n%s", err, said, s.file(path))
	}
}

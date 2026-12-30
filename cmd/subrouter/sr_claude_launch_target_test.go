package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// launchTargetEnv points localBaseURL at a test daemon.
func launchTargetEnv(t *testing.T, local string) {
	t.Helper()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local)
}

// deadServerURL is an address nothing listens on, standing in for an
// unreachable host. The port of a listener that was closed is not one: the
// system may give it to the next listener.
const deadServerURL = "http://127.0.0.1:1"

// `sr claude` starts Claude Code on this machine's pool in every form that names
// no other way, with a box in config.json as without one (found 2026-12-29: with
// one, the bare form asked "Switch to (#)" and the others started on the
// profile's own login). Upstream's claudeLaunchesAgent also sends the forms with
// a flag or a name past the daemon, and merges without a conflict (f39439a).
func TestSRClaudeStartsOnTheLocalPool(t *testing.T) {
	for _, boxed := range []bool{false, true} {
		for _, args := range [][]string{nil, {"--model", "opus"}, {"work", "-p", "hi"}, {"--retry-interval", "2s", "--retry-max-wait=20m"}} {
			t.Run(fmt.Sprintf("a box %v %q", boxed, args), func(t *testing.T) {
				sandboxHostConfig(t)
				local := healthServer(t, http.StatusOK)
				launchTargetEnv(t, local.URL)
				if boxed {
					boxesHere(t, config.Box{Name: "home", Address: "https://box.example.com", AdminToken: "made-up"})
				}
				emptyClaudeProfile(t, claude.DefaultStore(), "work")
				recorded := writeRecordingClaudeCLI(t)
				runner := srRunner{store: accounts.DefaultCodexStore(), program: "sr", in: strings.NewReader("\n"), out: io.Discard, errOut: io.Discard}
				if err := runner.claude(t.Context(), args); err != nil {
					t.Fatal(err)
				}
				doc, env := readRecordedLaunchSettings(t, filepath.Join(recorded, "settings.json"))
				// Claude Code and the provider's list decide which model runs, not sr.
				for name, value := range env {
					if value != "" && (name == "ANTHROPIC_MODEL" || strings.HasPrefix(name, "ANTHROPIC_DEFAULT_")) || doc["model"] != nil {
						t.Errorf("the launch names a model: %s=%v, %v", name, value, doc["model"])
					}
				}
				headers := "X-Subrouter-Agent: claude"
				if len(args) == 3 { // a name says where the chats begin, and pins nothing
					headers += "\nX-Subrouter-Preferred-Account-ID: work"
					if args[0] != "work" {
						headers = "X-Subrouter-Agent: claude\nX-Subrouter-Retry: interval=2s,max-wait=20m0s"
					}
				}
				if address, _ := env["ANTHROPIC_BASE_URL"].(string); !sameEndpoint(address, local.URL) || env["ANTHROPIC_CUSTOM_HEADERS"] != headers {
					t.Fatalf("launched with %v, want the local daemon %s and %q", env, local.URL, headers)
				}
			})
		}
	}
}

// Where nobody has signed in, as on a machine that sr host attach has given a relay, Claude Code gets a word in place of a login, or it
// says "Not logged in" and asks nobody (seen on 2026-12-30 with the real one). Whoever has a login there keeps it, and
// with it what Claude Code has for a subscriber alone.
func TestSRClaudeStartsWhereNobodyIsSignedIn(t *testing.T) {
	home := sandboxHostConfig(t)
	launchTargetEnv(t, healthServer(t, http.StatusOK).URL)
	recorded := writeRecordingClaudeCLI(t)
	for _, c := range []struct{ login, want string }{{"", claudeProxyPlaceholderToken}, {`{"claudeAiOauth":{"accessToken":"their-login"}}`, ""}} {
		if c.login != "" {
			putFile(t, filepath.Join(home, ".claude", ".credentials.json"), c.login)
		}
		if err := (srRunner{store: accounts.DefaultCodexStore(), program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}).claude(t.Context(), []string{"-p", "hi"}); err != nil {
			t.Fatal(err)
		}
		if _, env := readRecordedLaunchSettings(t, filepath.Join(recorded, "settings.json")); env["ANTHROPIC_AUTH_TOKEN"] != c.want {
			t.Errorf("with the login %q Claude Code is started with the token %q, want %q", c.login, env["ANTHROPIC_AUTH_TOKEN"], c.want)
		}
	}
}

// A folder whose account the pool does not have, as where the daemon is a service with accounts of its own: its chats begin in the
// pool, and one line says so.
func TestSRClaudeNamesAnAccountThatThePoolDoesNotHave(t *testing.T) {
	sandboxHostConfig(t)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, map[string]string{proxy.BudgetPath: `{"accounts":[{"pool":"local","provider":"claude","id":"other","takes_chats":true}]}`, "/_subrouter/accounts": `[]`,
			"/_subrouter/health": `{"ok":true}`}[r.URL.Path])
	}))
	defer daemon.Close()
	launchTargetEnv(t, daemon.URL)
	emptyClaudeProfile(t, claude.DefaultStore(), "work")
	recorded, said := writeRecordingClaudeCLI(t), new(strings.Builder)
	if err := (srRunner{store: accounts.DefaultCodexStore(), program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: said}).claude(t.Context(), []string{"work"}); err != nil {
		t.Fatal(err)
	}
	_, env := readRecordedLaunchSettings(t, filepath.Join(recorded, "settings.json"))
	if strings.Contains(fmt.Sprint(env["ANTHROPIC_CUSTOM_HEADERS"]), "Preferred") || strings.Count(said.String(), "\n") != 1 || !strings.Contains(said.String(), "no account work") {
		t.Fatalf("launched with %v, and said %q", env, said)
	}
}

// `sr naked claude` is Claude Code on the person's own login. What a setup of ours
// put into the shell or into settings.json goes, wherever it leads to the pool,
// and nothing that the person set: a folder, a key, a token, a provider or a
// gateway of their own (all of those went too on 2026-12-29, without a word).
func TestNakedClaudeIsThePersonsOwn(t *testing.T) {
	home := sandboxHostConfig(t)
	for _, item := range os.Environ() { // whoever runs this may sit in a Claude Code that goes through the pool
		if name, _, _ := strings.Cut(item, "="); strings.HasPrefix(name, "ANTHROPIC_") || strings.HasPrefix(name, "CLAUDE") {
			t.Setenv(name, "") // which puts it back at the end
			_ = os.Unsetenv(name)
		}
	}
	const pool, theirs = "http://127.0.0.1:31415", "https://gateway.example.com"
	dark := filepath.Join(home, "dark.json")
	putFile(t, dark, `{"theme":"dark"}`)
	profile, folder := filepath.Join(storepath.StateDir(), "codex", "claude", "work"), filepath.Join(home, "my-claude")
	for name, tc := range map[string]struct {
		shell, settings, want map[string]string // want: what Claude Code goes by, and "" for nothing
	}{
		"a login of their own": {
			shell: map[string]string{"CLAUDE_CONFIG_DIR": folder, "CLAUDE_CODE_OAUTH_TOKEN": "their-token", "ANTHROPIC_API_KEY": "their-key", "CLAUDE_CODE_USE_BEDROCK": "1"},
			want:  map[string]string{"CLAUDE_CONFIG_DIR": folder, "CLAUDE_CODE_OAUTH_TOKEN": "their-token", "ANTHROPIC_API_KEY": "their-key", "CLAUDE_CODE_USE_BEDROCK": "1"},
		},
		"a gateway of their own": {
			shell: map[string]string{"ANTHROPIC_BASE_URL": theirs, "ANTHROPIC_AUTH_TOKEN": "their-token", "ANTHROPIC_CUSTOM_HEADERS": "X-Team: a"},
			want:  map[string]string{"ANTHROPIC_BASE_URL": theirs, "ANTHROPIC_AUTH_TOKEN": "their-token", "ANTHROPIC_CUSTOM_HEADERS": "X-Team: a"},
		},
		"the pool in the shell and in settings.json, beside their key": {
			shell:    map[string]string{"ANTHROPIC_BASE_URL": pool, "ANTHROPIC_AUTH_TOKEN": "subrouter", "ANTHROPIC_API_KEY": "their-key"},
			settings: map[string]string{"ANTHROPIC_BASE_URL": pool, "ANTHROPIC_AUTH_TOKEN": "subrouter", "ANTHROPIC_CUSTOM_HEADERS": "X-Subrouter-Agent: claude", "CLAUDE_CODE_USE_VERTEX": "1"},
			want:     map[string]string{"ANTHROPIC_BASE_URL": "", "ANTHROPIC_AUTH_TOKEN": "", "ANTHROPIC_CUSTOM_HEADERS": "", "ANTHROPIC_API_KEY": "their-key", "CLAUDE_CODE_USE_VERTEX": "1"},
		},
		"their gateway in the shell, and the pool in settings.json": {
			shell:    map[string]string{"ANTHROPIC_BASE_URL": theirs, "ANTHROPIC_AUTH_TOKEN": "their-token"},
			settings: map[string]string{"ANTHROPIC_BASE_URL": pool, "ANTHROPIC_AUTH_TOKEN": "subrouter"},
			want:     map[string]string{"ANTHROPIC_BASE_URL": theirs, "ANTHROPIC_AUTH_TOKEN": "their-token"},
		},
		"inside a chat of sr claude": {
			shell: map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:50123/a-word", "ANTHROPIC_AUTH_TOKEN": "a-word", "ANTHROPIC_CUSTOM_HEADERS": "X-Team: a\nX-Subrouter-Agent: claude",
				"CLAUDE_CONFIG_DIR": profile, "CLAUDE_SECURESTORAGE_CONFIG_DIR": profile},
			want: map[string]string{"ANTHROPIC_BASE_URL": "", "ANTHROPIC_AUTH_TOKEN": "", "ANTHROPIC_CUSTOM_HEADERS": "X-Team: a", "CLAUDE_CONFIG_DIR": "", "CLAUDE_SECURESTORAGE_CONFIG_DIR": ""},
		},
		"inside a chat of the claude-route shim": {
			shell: map[string]string{"ANTHROPIC_BASE_URL": claudeFirstPartyBaseURL, "ANTHROPIC_UNIX_SOCKET": "/made/up/claude.sock", "CLAUDE_CODE_OAUTH_TOKEN": claudeSocketPlaceholderToken,
				"CLAUDE_SECURESTORAGE_CONFIG_DIR": "/made/up/securestorage", "CLAUDE_CODE_SUBSCRIPTION_TYPE": "max", "CLAUDE_ROUTE_SET": "CLAUDE_SECURESTORAGE_CONFIG_DIR CLAUDE_CODE_SUBSCRIPTION_TYPE"},
			want: map[string]string{"ANTHROPIC_BASE_URL": "", "ANTHROPIC_UNIX_SOCKET": "", "CLAUDE_CODE_OAUTH_TOKEN": "", "CLAUDE_SECURESTORAGE_CONFIG_DIR": "", "CLAUDE_CODE_SUBSCRIPTION_TYPE": "", "CLAUDE_ROUTE": "off"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(home, ".claude", "settings.json")
			body, err := json.Marshal(map[string]any{"env": tc.settings})
			if err != nil {
				t.Fatal(err)
			}
			putFile(t, file, string(body))
			recorded := writeRecordingClaudeCLIWithArgs(t)
			for name, value := range tc.shell {
				t.Setenv(name, value)
			}
			if err := naked([]string{"claude", "--settings", dark, "hi"}); err != nil {
				t.Fatal(err)
			}
			shell, err := os.ReadFile(filepath.Join(recorded, "env"))
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, line := range strings.Split(string(shell), "\n") {
				if name, value, ok := strings.Cut(line, "="); ok {
					got[name] = value
				}
			}
			maps.Copy(got, tc.settings) // as Claude Code lays them over each other
			args := readRecordedArgs(t, recorded)
			if len(tc.settings) == 0 && !slices.Equal(args, []string{"--settings", dark, "hi"}) {
				t.Errorf("claude %q, want the person's words as they are", args)
			}
			if len(tc.settings) > 0 {
				all, over := readRecordedLaunchSettings(t, filepath.Join(recorded, "settings.json"))
				for name, value := range over {
					got[name] = value.(string)
				}
				if all["theme"] != "dark" || len(args) != 3 || args[2] != "hi" {
					t.Errorf("claude %q with %v, want the person's words and settings in it", args, all)
				}
			}
			for name, want := range tc.want {
				if got[name] != want {
					t.Errorf("%s is %q, want %q", name, got[name], want)
				}
			}
		})
	}
}

// `sr naked codex` is Codex on the person's own login too. What setup wrote into config.toml led it to the pool until 2026-12-29, login
// and all. With the real Codex 0.180 the words here had it ask what one without routes asks, its socket and its voice too.
func TestNakedCodexIsThePersonsOwn(t *testing.T) {
	home := sandboxHostConfig(t)
	file := filepath.Join(home, ".codex", "config.toml")
	t.Setenv("CODEX_HOME", filepath.Dir(file))
	recorded := writeRecordingClaudeCLIWithArgs(t)
	bin, _, _ := strings.Cut(os.Getenv("PATH"), string(os.PathListSeparator))
	if err := os.Rename(filepath.Join(bin, "claude"), filepath.Join(bin, "codex")); err != nil {
		t.Fatal(err)
	}
	const chatgpt, api = "https://chatgpt.com/backend-api/", "https://api.openai.com/v1"
	setup := func(root string) string { return updateTopLevelTomlStrings("model = \"gpt-5\"\n", codexRoutes(root)) }
	routes := func(call string) []string {
		return []string{"-c", `openai_base_url=""`, "-c", `chatgpt_base_url="` + chatgpt + `"`, "-c", `experimental_realtime_ws_base_url="` + api + `"`,
			"-c", `experimental_realtime_webrtc_call_base_url="` + call + `"`}
	}
	for name, tc := range map[string]struct {
		login, config string
		want          []string
	}{
		"a ChatGPT login, after setup":  {`{"auth_mode":"chatgpt","tokens":{"access_token":"made-up"}}`, setup("http://127.0.0.1:31415"), routes(chatgpt + "codex")},
		"an API key, after setup":       {`{"auth_mode":"apikey","OPENAI_API_KEY":"made-up"}`, setup("http://127.0.0.1:31415"), routes(api)},
		"accounts of a team's server":   {`{}`, setup("https://pool.example.com/t/made-up"), routes(chatgpt + "codex")},
		"one line of an older setup":    {`{}`, "openai_base_url = \"http://localhost:31415/v1\"\n", routes("")[:2]},
		"a gateway of the person's own": {`{}`, "openai_base_url = \"https://gateway.example.com/v1\"\n", nil},
		"no settings":                   {`{}`, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			putFile(t, file, tc.config)
			putFile(t, filepath.Join(home, ".codex", "auth.json"), tc.login)
			if err := naked([]string{"codex", "exec", "hi"}); err != nil {
				t.Fatal(err)
			}
			if got, want := readRecordedArgs(t, recorded), append(slices.Clone(tc.want), "exec", "hi"); !slices.Equal(got, want) {
				t.Errorf("codex %q\nwant  %q", got, want)
			}
			if after, err := os.ReadFile(file); err != nil || string(after) != tc.config {
				t.Errorf("config.toml says %q now (%v), and said %q", after, err, tc.config)
			}
		})
	}
}

// One thing in a profile's folder that this user may not move keeps none of its
// other chats out of ~/.claude (on 2026-12-29 a chat that root had made did, for
// good and without a word). The launch says in one line what stays and why, runs,
// and tries it again the next time.
func TestALaunchSharesEveryChatThatCanMove(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("nothing is closed to root")
	}
	home := sandboxHostConfig(t)
	launchTargetEnv(t, healthServer(t, http.StatusOK).URL)
	writeRecordingClaudeCLIWithArgs(t)
	profile, shared := emptyClaudeProfile(t, claude.DefaultStore(), "work"), filepath.Join(home, ".claude")
	for _, name := range []string{"projects/-a/chat", "projects/-closed/chat", "projects/-roots/chat", "projects/-z/chat", "sessions/key", "todos/list"} {
		putFile(t, filepath.Join(profile, name), name)
	}
	// Linux gives no second name to a file of root's, so it has to be renamed.
	// Where nobody may do this without a password it is a chat like the others.
	_ = exec.Command("sudo", "-n", "chown", "0:0", filepath.Join(profile, "projects/-roots/chat")).Run()
	if err := os.Chmod(filepath.Join(profile, "projects/-closed"), 0); err != nil {
		t.Fatal(err)
	}
	launch := func() string {
		t.Helper()
		var said strings.Builder
		runner := srRunner{store: accounts.DefaultCodexStore(), program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: &said}
		if err := runner.claude(t.Context(), []string{"work"}); err != nil {
			t.Fatalf("%v\n%s", err, said.String())
		}
		return said.String()
	}
	there := func(name string) bool {
		_, err := os.Stat(filepath.Join(shared, name))
		return err == nil
	}

	said := launch()
	for _, name := range []string{"projects/-a/chat", "projects/-roots/chat", "projects/-z/chat", "sessions/key", "todos/list"} {
		if !there(name) {
			t.Errorf("%s is not beside the others", name)
		}
	}
	if link, err := os.Readlink(filepath.Join(profile, "projects")); err != nil || link != filepath.Join(shared, "projects") {
		t.Errorf("new chats go to %q (%v), want the shared folder", link, err)
	}
	if strings.Count(said, "-closed") != 1 || !strings.Contains(said, "permission denied") {
		t.Errorf("the launch says\n%s\nwant once that -closed was left, and why", said)
	}

	left, err := filepath.Glob(filepath.Join(profile, "projects.not-moved-*", "-closed"))
	if err != nil || len(left) != 1 {
		t.Fatalf("what was left is at %q (%v)", left, err)
	}
	if err := os.Chmod(left[0], 0o700); err != nil {
		t.Fatal(err)
	}
	if said := launch(); strings.Contains(said, "-closed") || !there("projects/-closed/chat") {
		t.Errorf("the next launch leaves it again, and says\n%s", said)
	}
	if left, _ := filepath.Glob(filepath.Join(profile, "*.not-moved-*")); len(left) != 0 {
		t.Errorf("%q is left over", left)
	}
}

// What is Claude Code's own stays as it was typed: --unix-socket in another place
// than the first, and every word after `--`. --managed-settings goes, since it
// would overrule the route.
func TestAPooledLaunchLeavesClaudesOwnWordsAlone(t *testing.T) {
	home := sandboxHostConfig(t)
	launchTargetEnv(t, healthServer(t, http.StatusOK).URL)
	recorded := writeRecordingClaudeCLIWithArgs(t)
	managed := filepath.Join(home, "managed.json")
	if err := os.WriteFile(managed, []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://elsewhere.invalid"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	own := []string{"-p", "--unix-socket", "--", "--managed-settings", "words"}
	runner := srRunner{store: accounts.DefaultCodexStore(), program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := runner.claude(t.Context(), append([]string{"--managed-settings", managed}, own...)); err != nil {
		t.Fatal(err)
	}
	if args := readRecordedArgs(t, recorded); len(args) < 2 || args[0] != "--settings" || !slices.Equal(args[2:], own) {
		t.Fatalf("claude %q, want sr's --settings and then %q", args, own)
	}
}

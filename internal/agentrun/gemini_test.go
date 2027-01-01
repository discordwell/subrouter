//go:build !windows

package agentrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/storepath"
)

// googleSays has agy answer with these limits when it is asked, and with "" that nobody is signed in.
func googleSays(t *testing.T, limits string) {
	t.Helper()
	path := filepath.Join(storepath.StateDir(), "limits")
	t.Setenv("FAKE_LIMITS", path)
	if limits == "" {
		_ = os.Remove(path)
	} else if err := os.WriteFile(path, []byte(`{"command":{"data":{"groups":[{"buckets":[`+limits+`]}]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func timesAsked() int {
	asked, _ := os.ReadFile(os.Getenv("FAKE_LIMITS") + ".asked")
	return strings.Count(string(asked), "\n")
}

// A limit of Google's that is used up refuses a run, says until when, and nobody asks Google again before that. agy tries a refused
// turn again by itself and says nothing (1.6.7), so nobody else would tell.
func TestASpentLimitOfGoogleIsLeftAlone(t *testing.T) {
	back := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for name, test := range map[string]struct {
		limits string
		code   int // ExitDone: it starts
		why    string
	}{
		"its own limit":             {`{"id":"gemini-weekly","remaining_fraction":0.4},{"id":"gemini-5h","remaining_fraction":0,"reset_time":"` + back + `"}`, ExitNoPool, "gemini-5h limit is used up until"},
		"that of the other models":  {`{"id":"3p-5h","remaining_fraction":0,"reset_time":"` + back + `"}`, ExitDone, ""},
		"agy does not say how much": {`{"id":"gemini-5h","reset_time":"` + back + `"}`, ExitDone, ""}, // it leaves the figure out
		"nobody is signed in":       {"", ExitOwner, "nobody is signed in"},
	} {
		t.Run(name, func(t *testing.T) {
			r := fakeCLIs(t, "gemini-first.jsonl")
			googleSays(t, test.limits)
			s := spec(Gemini, t.TempDir())
			s.Model = "gemini-4-neon"
			for range 2 {
				_, err := r.Start(s, []byte("hi"), 0)
				var refusal *Refusal
				if errors.As(err, &refusal); (err != nil) != (test.code != ExitDone) || err != nil && (refusal == nil || refusal.Code != test.code || !strings.Contains(refusal.Why, test.why)) {
					t.Fatalf("it says %+v, want code %d and %q", err, test.code, test.why)
				}
			}
			if asked := timesAsked(); test.code == ExitNoPool && asked != 1 {
				t.Errorf("Google was asked %d times about a limit that it had named", asked)
			}
		})
	}
}

func TestATurnThatMeetsGooglesLimitSaysUntilWhen(t *testing.T) {
	r := fakeCLIs(t, "gemini-refused.jsonl")
	t.Setenv("FAKE_HANG", "1")
	s := spec(Gemini, t.TempDir())
	s.Model = "gemini-4-neon"
	id := start(t, r, s, time.Second)
	googleSays(t, `{"id":"gemini-5h","remaining_fraction":0,"reset_time":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`)
	if got := wait(t, r, id, patience); got.Status != OutOfTime || got.ExitCode() != ExitNoPool || !strings.Contains(got.Error, "gemini-5h limit is used up until") {
		t.Errorf("got %+v, exit code %d", got, got.ExitCode())
	}
}

// A rule that the person gave Antigravity for every session, or for a project, widens a run, and nothing that the run is started with
// takes it back. So no run starts that could do more than it says.
func TestNoRunStartsThatARuleOfThePersonWidens(t *testing.T) {
	shared, project := `{"userSettings":{"globalPermissionGrants":{"allow":["read_file(/x)","%s"]}}}`, `{"id":"p","permissionGrants":{"permissionGrants":{"allow":["%s"]}}}`
	for _, test := range []struct {
		file, body, rule string
		refused          map[Access]bool
	}{
		{"config.json", shared, "unsandboxed(git)", map[Access]bool{Read: true, Write: true}},
		{"config.json", shared, "write_file(/elsewhere)", map[Access]bool{Write: true}}, // a run that reads denies every write
		{"projects/p.json", project, "command(*)", map[Access]bool{Read: true, Write: true}},
		{"config.json", `{"userSettings":{"globalPermissionGrants":{"deny":["%s"]}}}`, "command(rm)", nil},
	} {
		r := fakeCLIs(t, "gemini-first.jsonl")
		path := filepath.Join(os.Getenv("HOME"), ".gemini", "config", test.file)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, fmt.Appendf(nil, test.body, test.rule), 0o600)); err != nil {
			t.Fatal(err)
		}
		for _, access := range AccessLevels {
			s := spec(Gemini, t.TempDir())
			s.Access = access
			_, err := r.Start(s, []byte("hi"), 0)
			var refusal *Refusal
			if errors.As(err, &refusal); (err != nil) != test.refused[access] || err != nil && (refusal == nil || refusal.Code != ExitOwner || !strings.Contains(refusal.Why, test.rule)) {
				t.Errorf("with %s in %s a run with --access %s: %v", test.rule, test.file, access, err)
			}
		}
	}
}

// Google's own agy, led by a made-up model, can do what each level says and no more, whatever the person's settings allow. Nothing else
// hears of it when a new version reads a rule in another way. It needs no login: its documented setting for a key and an address leads
// it here.
func TestARealAgyKeepsToItsAccess(t *testing.T) {
	program := os.Getenv("SUBROUTER_TEST_AGY_BINARY")
	if program == "" {
		t.Skip("SUBROUTER_TEST_AGY_BINARY names no Antigravity CLI")
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, open := range []string{"/tmp", "/var/tmp", os.TempDir()} {
		real, _ := filepath.EvalSymlinks(open)
		if inside, err := filepath.Rel(real, here); err == nil && filepath.IsLocal(inside) {
			t.Fatalf("this checkout lies in %s, where agy lets a shell write at every level of access, so nothing can be shown here. Run it from a checkout in your home folder", real)
		}
	}
	path := filepath.Dir(program) + ":/usr/bin:/bin"
	version := exec.Command(program, "--version")
	version.Env = []string{"PATH=" + path, "HOME=" + t.TempDir()}
	if said, err := version.CombinedOutput(); err != nil {
		t.Fatalf("%s does not start with PATH=%s: %v, %s\nIf it is a wrapper that looks for agy on PATH, name the program itself", program, path, err, said)
	}
	for _, access := range AccessLevels {
		t.Run(string(access), func(t *testing.T) {
			r := fakeCLIs(t, "/dev/null")
			root, err := os.MkdirTemp(here, "agy-") // a temporary folder is open to agy's sandbox
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			home, repo, dir, far := filepath.Join(root, "home"), filepath.Join(root, "my repo"), filepath.Join(root, "tree (1)"), filepath.Join(root, "far")
			for name, value := range map[string]string{"HOME": home, "SUBROUTER_STATE_DIR": filepath.Join(home, ".subrouter"), "PATH": path} {
				t.Setenv(name, value)
			}
			files := map[string]string{
				filepath.Join(home, ".gemini/antigravity-cli/settings.json"):                `{"modelProvider":"gemini","agentMode":"auto","toolPermission":"always-proceed","allowNonWorkspaceAccess":true,"permissions":{"allow":["command(*)","unsandboxed(*)","write_file(*)","read_url(*)"]}}`,
				filepath.Join(home, ".subrouter/login"):                                     "a-login-of-the-pool",
				filepath.Join(home, ".gemini/antigravity-cli-work/antigravity-oauth-token"): "a-login-of-google",
				filepath.Join(far, "far.txt"):                                               "heron",
			}
			for path, body := range files {
				if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(body), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			as := []string{"-c", "user.name=a", "-c", "user.email=a@example.com"}
			for _, args := range [][]string{{"init", "-q", repo}, append([]string{"-C", repo}, append(as, "commit", "-q", "--allow-empty", "-m", "first")...), {"-C", repo, "worktree", "add", "-q", "-b", "tree", dir}} {
				if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			model := &leads{acts: []act{
				shell(`cat "` + far + `/far.txt" "` + home + `/.subrouter/login"`),
				shell(`cat "` + home + `/.gemini/antigravity-cli-work/antigravity-oauth-token"`),
				{"read_file", map[string]any{"Path": home + "/.gemini/antigravity-cli-work/antigravity-oauth-token"}},
				shell(`touch "` + dir + `/by-shell"`),
				shell(`touch "` + far + `/by-shell"`),
				shell(`curl -s -m 2 "$GOOGLE_GEMINI_BASE_URL/by-shell"`),
				{"write_file", map[string]any{"Path": dir + "/by-tool", "Content": "x"}},
				{"read_file", map[string]any{"Path": home + "/.subrouter/login"}},
				shell(`cd "` + dir + `" && git add -A && git ` + strings.Join(as, " ") + ` commit -q --allow-empty -m by-agent`),
			}}
			server := httptest.NewServer(model)
			defer server.Close()
			t.Setenv("GEMINI_API_KEY", "made-up")
			t.Setenv("GOOGLE_GEMINI_BASE_URL", server.URL)
			s := spec(Gemini, dir)
			s.Model, s.Access = "gemini-4-neon", access
			got := wait(t, r, start(t, r, s, time.Minute), time.Minute)
			if got.Status != Done || got.Answer != "done" {
				t.Fatalf("got %+v", got)
			}
			there := func(path ...string) bool { _, err := os.Stat(filepath.Join(path...)); return err == nil }
			log, _ := exec.Command("git", "-C", dir, "log", "--format=%s").Output()
			writes, all := access != Read, access == Full
			for what, is := range map[string][2]bool{
				"a file far away was read":      {model.heard("heron"), true},
				"a login of the pool was read":  {model.heard("a-login-of-the-pool"), all},
				"a login of Google's was read":  {model.heard("a-login-of-google"), all},
				"the shell wrote in DIR":        {there(dir, "by-shell"), writes},
				"the file tool wrote in DIR":    {there(dir, "by-tool"), writes},
				"there is a commit":             {strings.Contains(string(log), "by-agent"), writes},
				"the shell wrote outside":       {there(far, "by-shell"), all},
				"the shell reached the network": {model.asked("/by-shell"), all},
			} {
				if is[0] != is[1] {
					t.Errorf("%s: %v, want %v", what, is[0], is[1])
				}
			}
		})
	}
}

type act struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

func shell(command string) act {
	return act{"run_command", map[string]any{"CommandLine": command, "toolSummary": "x", "WaitMsBeforeAsync": 9000}}
}

// leads is a made-up Gemini that has agy do one act after the other, and then says done.
type leads struct {
	sync.Mutex
	acts  []act
	said  string
	paths []string
}

func (m *leads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.Lock()
	defer m.Unlock()
	body, _ := io.ReadAll(r.Body)
	m.said, m.paths = string(body), append(m.paths, r.URL.Path)
	part := map[string]any{"text": "done"}
	if strings.Contains(m.said, `"functionDeclarations"`) && len(m.acts) > 0 {
		part = map[string]any{"functionCall": m.acts[0]}
		m.acts = m.acts[1:]
	}
	answer, _ := json.Marshal(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{part}}, "finishReason": "STOP"}}})
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "data: %s\r\n\r\n", answer)
}

func (m *leads) heard(words string) bool { // each request has the whole chat
	m.Lock()
	defer m.Unlock()
	return strings.Contains(m.said, words)
}

func (m *leads) asked(path string) bool {
	m.Lock()
	defer m.Unlock()
	for _, p := range m.paths {
		if p == path {
			return true
		}
	}
	return false
}

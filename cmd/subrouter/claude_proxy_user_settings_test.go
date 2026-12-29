package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// The user's settings ride in sr's --settings file only where Claude Code would
// not read them by itself, or every hook would run twice, and never where the
// caller chose the sources or the user opted out.
func TestTheUsersSettingsRideOnlyWhereTheyWouldNotBeRead(t *testing.T) {
	home := sandboxHostConfig(t)
	writeUserClaudeSettings(t, home)
	recordDir := writeRecordingClaudeCLI(t)
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	shared, profile, linked := filepath.Join(home, ".claude"), t.TempDir(), t.TempDir()
	if err := os.Symlink(filepath.Join(shared, "settings.json"), filepath.Join(linked, "settings.json")); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		folder  string
		args    []string
		setting string
		ride    bool
	}{
		"a profile":                    {folder: profile, ride: true},
		"no profile":                   {},
		"the user's own folder":        {folder: shared},
		"a link to the user's file":    {folder: linked},
		"opted out":                    {folder: profile, setting: "off"},
		"sources chosen":               {folder: profile, args: []string{"--setting-sources", "project"}},
		"sources chosen in one word":   {folder: profile, args: []string{"--setting-sources=project,local"}},
		"a prompt that looks like one": {folder: profile, args: []string{"--", "--setting-sources", "project"}, ride: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(claudeProxyUserSettingsEnv, tc.setting)
			if err := runner.runProxyClaude(t.Context(), tc.args, "http://127.0.0.1:31415/v1", "tok", tc.folder, ""); err != nil {
				t.Fatal(err)
			}
			if doc, _ := readRecordedLaunchSettings(t, filepath.Join(recordDir, "settings.json")); (doc["hooks"] != nil) != tc.ride {
				t.Fatalf("hooks %v, want them there: %v", doc["hooks"], tc.ride)
			}
		})
	}
}

// The user's settings now ride in the private --settings file, so a
// promptCacheTtl there is the user's TTL decision (§21): Claude Code's env
// beats the setting, so injecting 1h into the environment would override it.
func TestClaudeProxyLaunchKeepsTheUsersPromptCacheTTLSetting(t *testing.T) {
	clearClaudeCacheTTLEnv(t)
	home := sandboxHostConfig(t)
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"promptCacheTtl":"5m"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	recordDir := writeRecordingClaudeCLI(t)
	runner := srRunner{
		program: "sr",
		store:   accounts.CodexStore{Dir: filepath.Join(storepath.CodexDir(), "accounts")},
		in:      strings.NewReader(""), out: io.Discard, errOut: io.Discard,
	}
	if err := runner.runProxyClaude(t.Context(), nil, "http://127.0.0.1:31415/v1", "tok", t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	doc, _ := readRecordedLaunchSettings(t, filepath.Join(recordDir, "settings.json"))
	if doc["promptCacheTtl"] != "5m" {
		t.Fatalf("calibration: the user's promptCacheTtl did not ride in the launch settings: %v", doc)
	}
	body, err := os.ReadFile(filepath.Join(recordDir, "env"))
	if err != nil {
		t.Fatal(err)
	}
	if n, val := countEnvKey(strings.Split(strings.TrimSpace(string(body)), "\n"), claudePromptCacheTTLEnv); n != 0 {
		t.Fatalf("the launcher injected %s=%s over the user's promptCacheTtl", claudePromptCacheTTLEnv, val)
	}
}

// A daemon that is reading its accounts holds no picker: it shows the last reading, and says so.
func TestAccountPickerDoesNotWaitForANewReading(t *testing.T) {
	previousWait := accountPickerUsageWait
	accountPickerUsageWait = 500 * time.Millisecond
	t.Cleanup(func() { accountPickerUsageWait = previousWait })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("snapshot") == "" {
			<-req.Context().Done()
			return
		}
		_ = json.NewEncoder(w).Encode([]proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "work"}, UsageFetchedAt: time.Now().Add(-time.Minute)}})
	}))
	defer server.Close()
	statuses, notice := srRunner{client: http.DefaultClient}.accountPickerUsage(t.Context(), srServerConfig{Name: "local", URL: server.URL})
	if len(statuses) != 1 || statuses[0].ID != "work" || !strings.Contains(notice, "up to 1m old") {
		t.Fatalf("the picker shows %+v and says %q", statuses, notice)
	}
}

func TestClaudeProxyMemoryDirectoryResolvesSymlinksAndDeduplicates(t *testing.T) {
	root := t.TempDir()
	real := t.TempDir()
	if err := os.Symlink(real, filepath.Join(root, "projects")); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"permissions":{"allow":["Read(example)"],"additionalDirectories":["/tmp/other"]}}`)
	for i := 0; i < 2; i++ {
		var err error
		body, err = withClaudeProxyMemoryDirectory(body, root)
		if err != nil {
			t.Fatal(err)
		}
	}
	var got struct {
		Permissions struct {
			AdditionalDirectories []string
			Allow                 []string
		}
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Permissions.AdditionalDirectories, []string{"/tmp/other", resolved}) || len(got.Permissions.Allow) != 1 {
		t.Fatalf("settings: %s", body)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["env"].(map[string]any)["CLAUDE_CODE_REMOTE_MEMORY_DIR"] != root {
		t.Fatalf("memory root env missing: %s", body)
	}
}

// Claude deletes transcripts older than 30 days as it starts, unless it is told
// a number of days, and every profile shares one folder of them, so one launch
// deleted everybody's history.
func TestEveryClaudeLaunchKeepsOldTranscripts(t *testing.T) {
	for name, launch := range map[string]func(home string, args ...string) error{
		"pool": func(home string, args ...string) error {
			return srRunner{store: accounts.CodexStore{Dir: filepath.Join(home, "store")}, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}.
				launchProxyClaude(t.Context(), args, "http://127.0.0.1:31415", "subrouter", filepath.Join(home, "proxy"), "")
		},
		"socket": func(home string, args ...string) error {
			return srRunner{in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}.
				launchSocketClaude(t.Context(), args, filepath.Join(home, "claude.sock"), filepath.Join(home, "proxy"))
		},
		"own login": func(home string, args ...string) error {
			return srRunner{in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}.claudeDirect(t.Context(), args, true)
		},
	} {
		for _, tc := range []struct {
			users, launch string // the user's settings, and the launch's own
			want          float64
		}{
			{`{}`, "", 999999},
			{`{"cleanupPeriodDays": 7}`, "", 7},
			{`{"cleanupPeriodDays": 7}`, `{"cleanupPeriodDays": 3}`, 3},
		} {
			t.Run(fmt.Sprint(name, " ", tc.want), func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("TMPDIR", home)
				users, own := filepath.Join(home, ".claude", "settings.json"), filepath.Join(home, "own.json")
				if err := errors.Join(os.Mkdir(filepath.Dir(users), 0o700), os.WriteFile(users, []byte(tc.users), 0o600), os.WriteFile(own, []byte(tc.launch), 0o600)); err != nil {
					t.Fatal(err)
				}
				args := []string{"--settings", own}
				if tc.launch == "" {
					args = nil
				}
				given, _ := installSettingsCapturingClaude(t, home)
				if err := launch(home, args...); err != nil {
					t.Fatal(err)
				}
				body, err := os.ReadFile(given)
				if err != nil {
					t.Fatal(err)
				}
				var settings map[string]any
				if err := json.Unmarshal(body, &settings); err != nil {
					t.Fatalf("settings %q: %v", body, err)
				}
				if settings["cleanupPeriodDays"] != tc.want {
					t.Errorf("Claude keeps transcripts for %v days, want %v", settings["cleanupPeriodDays"], tc.want)
				}
			})
		}
	}
}

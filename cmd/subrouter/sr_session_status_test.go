package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/session"
)

// The line says percent left, as sr status does, and only of meters that hold for every model. It names a roll near the limit alone, and
// says of old figures that they are old.
func TestTheLineUnderThePrompt(t *testing.T) {
	now := time.Now()
	meter := func(name string, used, hours float64) accounts.UsageWindow {
		return accounts.UsageWindow{Name: name, UsedPercent: used, LimitWindowSeconds: int64(hours * 3600), ResetAt: now.Add(time.Hour)}
	}
	bob := func(windows ...accounts.UsageWindow) *proxy.AccountUsageStatus {
		return &proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: "b", Label: "bob@example.com", AuthMode: accounts.AuthModeOAuth}, PlanType: "max", UsageFetchedAt: now, Windows: windows}
	}
	on := func(account, box string, since time.Duration) session.Chosen {
		return session.Chosen{Place: session.Place{Account: account, On: box}, At: now.Add(-since)}
	}
	moved := on("b", "", 3*time.Minute)
	moved.From = session.Place{Account: "a", On: "box"}
	opus := meter("seven_day_opus/secondary", 99, 168)
	opus.Feature = "claude-opus"
	marked := bob(meter("seven_day", 100, 168))
	marked.MeasuredWindows = []accounts.UsageWindow{meter("seven_day", 40, 168)}
	old, key := bob(meter("five_hour", 40, 5)), bob()
	old.UsageFetchedAt, key.AuthMode, key.PlanType = now.Add(-6*time.Minute), accounts.AuthModeAPIKey, "unknown"
	for _, test := range []struct {
		line proxy.ChatLine
		want string
	}{
		{proxy.ChatLine{}, "sr: waiting for first request"},
		{proxy.ChatLine{Chosen: on("b", "", time.Hour), Row: bob(meter("five_hour", 42, 5), meter("seven_day", 85, 168), opus)},
			"sr: bob@example.com [max] · 5h 58% left · wk 15% left, resets " + now.Add(time.Hour).Format("15:04")},
		{proxy.ChatLine{Chosen: moved, Row: bob(meter("five_hour", 0, 5)), Before: &proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: "a", Label: "alice@example.com", AuthMode: accounts.AuthModeOAuth}}},
			"sr: bob@example.com [max] · 5h 100% left · switched from alice@example.com on box 3m ago"},
		{proxy.ChatLine{Chosen: on("b", "box", time.Hour), Row: marked}, "sr: bob@example.com on box [max] · wk 60% left"},
		{proxy.ChatLine{Chosen: on("b", "", time.Hour), Row: old}, "sr: bob@example.com [max] · 5h 60% left · usage 6m old"},
		{proxy.ChatLine{Chosen: on("b", "", time.Hour), Row: key}, "sr: bob@example.com · API key"},
		{proxy.ChatLine{Chosen: on("b", "", time.Hour)}, "sr: b"},
	} {
		if got := (chatNote{At: now, Line: test.line}).words(now); got != test.want {
			t.Errorf("the line says\n%s, want\n%s", got, test.want)
		}
	}
}

// When the agent has ended, sr says who served its chat and how to go on with it. Claude Code tells the chat to the status line and Codex to
// its notify hook, both with SUBROUTER_* taken out of the environment. Nothing of the chat stays on disk.
func TestAChatThatHasEndedSaysWhoServedIt(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		sandboxHostConfig(t)
		serveLocalPeerView(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != proxy.ChatLinePath || r.URL.Query().Get("agent") != agent || r.URL.Query().Get("id") != "chat-1" {
				t.Errorf("asked for %s", r.URL)
			}
			_ = json.NewEncoder(w).Encode(proxy.ChatLine{Chosen: session.Chosen{Place: session.Place{Account: "bob"}, At: time.Now(), From: session.Place{Account: "alice", On: "box"}}})
		})
		store, began := t.TempDir(), time.Now()
		launch := newLaunchID(store)
		args := []string{"--launch", launch, "--store-dir", store}
		daemon := os.Getenv("SUBROUTER_LOCAL_BASE_URL")
		t.Setenv("SUBROUTER_LOCAL_BASE_URL", "")
		if agent == "claude" {
			var line bytes.Buffer
			if err := runSessionStatusLine("cx", args, strings.NewReader(`{"session_id":"chat-1"}`), &line); err != nil || !strings.HasPrefix(line.String(), "sr: bob") {
				t.Fatalf("the line: %v, %s", err, &line)
			}
		} else if err := runForProgram("sr", append(append([]string{sessionNotifyCommand}, args...), `{"type":"agent-turn-complete","thread-id":"chat-1"}`)); err != nil {
			t.Fatalf("the hook: %v", err)
		}
		t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon) // as the command that started the agent has it
		var out bytes.Buffer
		srRunner{program: "sr"}.sayChatEnded(&out, chatNoteFile(store, launch), agent, began, "sr "+agent+" resume")
		if got := out.String(); !strings.Contains(got, "session chat-1 served by bob since ") || !strings.Contains(got, "before that by alice on box") || !strings.Contains(got, "resume with: sr "+agent+" resume chat-1") {
			t.Errorf("%s: %s", agent, got)
		}
		if left, _ := filepath.Glob(chatNoteFile(store, "*")); len(left) != 0 {
			t.Errorf("%s left %q", agent, left)
		}
	}
}

// Launches of `sr codex` in one folder share a Codex daemon, whose hook knows the folder and not the launch. A chat of an earlier launch is
// not taken for this one's.
func TestACodexHookOfTheSharedDaemonFindsTheLaunchByItsFolder(t *testing.T) {
	store, folder, link := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(folder, link); err != nil {
		t.Fatal(err)
	}
	note := chatNoteFile(store, sharedLaunchID(link))
	if err := runSessionNotify([]string{"--shared", "--store-dir", store, `{"thread-id":"chat-1","cwd":` + strconv.Quote(folder) + `}`}); err != nil {
		t.Fatal(err)
	}
	if got := readChatNote(note).Chat; got != "chat-1" {
		t.Fatalf("the launch finds the chat %q", got)
	}
	var out bytes.Buffer
	srRunner{program: "sr"}.sayChatEnded(&out, note, "codex", time.Now().Add(time.Second), "sr codex resume")
	if out.Len() != 0 {
		t.Errorf("a launch without a turn says %s", &out)
	}
}

// `sr sessions` shows the chats that the daemon knows, wherever they are served, each with its subagents.
func TestSessionsAreTheDaemonsChats(t *testing.T) {
	runner, out := statusMachine(t)
	now := time.Now()
	chat := func(agent, id, account string, ago time.Duration) proxy.SessionView {
		return proxy.SessionView{Assignment: session.Assignment{AgentType: agent, SessionID: id, AccountID: account, UpdatedAt: now.Add(-ago)}, ServedBy: "local"}
	}
	there, sub := chat("claude", "chat-there", "", 5*time.Minute), chat("claude", "chat-here:agent", "work", time.Minute)
	there.ServedBy, there.ServedAccount, there.ServedPeer = "remote", "far", "box"
	sub.ParentSessionID = "chat-here"
	was := fetchBudget
	t.Cleanup(func() { fetchBudget = was })
	fetchBudget = realFetchBudget
	serveLocalPeerView(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"/_subrouter/sessions": []proxy.SessionView{there, sub, chat("codex", "chat-old", "codex-owner-abc", 30*time.Hour), chat("claude", "chat-here", "work", time.Minute)},
			usageStatusRoute:       someAccounts(),
			proxy.BudgetPath:       proxy.BudgetReport{Accounts: []proxy.BudgetedEntry{{Pool: "box", ID: "far", Label: "far@example.com"}}},
		}[r.URL.Path])
	})
	if err := runner.run(t.Context(), []string{"sessions"}); err != nil {
		t.Fatal(err)
	}
	here, far := strings.Index(out.String(), "w@example.com, with 1 subagent"), strings.Index(out.String(), "far@example.com on box")
	if here < 0 || far < here || strings.Contains(out.String(), "chat-old") {
		t.Errorf("sr sessions:\n%s", out)
	}
	out.Reset()
	if err := runner.run(t.Context(), []string{"sessions", "--all"}); err != nil || !strings.Contains(out.String(), "chat-old") || !strings.Contains(out.String(), "c@example.com") {
		t.Errorf("sr sessions --all: %v\n%s", err, out)
	}
}

func TestClaudeResumeSessionID(t *testing.T) {
	cases := map[string][]string{
		"abc": {"--resume", "abc"},
		"def": {"--model", "opus", "-r", "def"},
		"ghi": {"--resume=ghi"},
		"":    {"--resume"},
	}
	for want, args := range cases {
		if got := claudeResumeSessionID(args); got != want {
			t.Errorf("claudeResumeSessionID(%v) = %q, want %q", args, got, want)
		}
	}
	if got := claudeResumeSessionID([]string{"--", "--resume", "x"}); got != "" {
		t.Errorf("args after -- are literal, got %q", got)
	}
	if got := claudeResumeSessionID([]string{"--resume", "--model"}); got != "" {
		t.Errorf("bare --resume followed by a flag = %q", got)
	}
}

func TestWithClaudeSessionStatusLine(t *testing.T) {
	body, err := claudeLaunchSettingsJSON("/tmp/config", map[string]string{"ANTHROPIC_BASE_URL": "http://x"})
	if err != nil {
		t.Fatal(err)
	}
	launchID := newLaunchID(t.TempDir())
	withStatus, err := withClaudeSessionStatusLine(body, launchID, "/tmp/store dir", nil)
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Env        map[string]string `json:"env"`
		StatusLine struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	if err := json.Unmarshal(withStatus, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Env["ANTHROPIC_BASE_URL"] != "http://x" {
		t.Fatalf("env lost: %+v", settings.Env)
	}
	if settings.StatusLine.Type != "command" || !strings.HasSuffix(settings.StatusLine.Command, " "+sessionStatusLineCommand+" --launch "+launchID+" --store-dir '/tmp/store dir'") {
		t.Fatalf("statusLine = %+v", settings.StatusLine)
	}

	t.Setenv(sessionStatusDisableEnv, "0")
	disabled, err := withClaudeSessionStatusLine(body, launchID, "/tmp/store dir", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(disabled, body) {
		t.Fatalf("disabled status line still changed settings: %s", disabled)
	}
	t.Setenv(sessionStatusDisableEnv, "")
	if unchanged, _ := withClaudeSessionStatusLine(body, "", "/tmp/store dir", nil); !bytes.Equal(unchanged, body) {
		t.Fatal("a launch that has no note got a status line")
	}
}

func TestUserClaudeStatusLineCommandChainsButNeverRecurses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"statusLine":{"type":"command","command":"echo mine"}}`)
	if got := userClaudeStatusLineCommand(path); got != "echo mine" {
		t.Fatalf("user command = %q", got)
	}
	write(`{"statusLine":{"type":"command","command":"/bin/sr __session-statusline --launch ab"}}`)
	if got := userClaudeStatusLineCommand(path); got != "" {
		t.Fatalf("recursive command = %q", got)
	}
	write(`{}`)
	if got := userClaudeStatusLineCommand(path); got != "" {
		t.Fatalf("missing command = %q", got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	write(`{"statusLine":{"type":"command","command":"cat >/dev/null; echo user-line"}}`)
	if got := runUserClaudeStatusLine([]byte(`{}`), nil); got != "user-line" {
		t.Fatalf("chained output = %q", got)
	}
}

// A launch that chose its --setting-sources gets nothing from sr out of a
// source it left out (PATCHES 29.9.2), and that covers the user status line
// sr's hook chains: the hook is told the sources, and runs no status line
// from the user's settings when "user" is not among them.
func TestSessionStatusLineChainsOnlyTheLaunchsSettingSources(t *testing.T) {
	body, err := claudeLaunchSettingsJSON("/tmp/config", map[string]string{"ANTHROPIC_BASE_URL": "http://x"})
	if err != nil {
		t.Fatal(err)
	}
	launchID := newLaunchID(t.TempDir())
	sources := "project,local"
	withStatus, err := withClaudeSessionStatusLine(body, launchID, "/tmp/store", &sources)
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		StatusLine struct {
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	if err := json.Unmarshal(withStatus, &settings); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(settings.StatusLine.Command, " --setting-sources 'project,local'") {
		t.Fatalf("statusLine command = %q, want the launch's setting sources", settings.StatusLine.Command)
	}
	hook, err := parseChatHook([]string{"--launch", launchID, "--setting-sources", "project,local"})
	if err != nil || hook.settingSources == nil || *hook.settingSources != "project,local" {
		t.Fatalf("hook args = %+v err %v, want the setting sources parsed", hook, err)
	}

	userDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(userDir, "settings.json"),
		[]byte(`{"statusLine":{"type":"command","command":"cat >/dev/null; echo user-line"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	if got := runUserClaudeStatusLine([]byte(`{}`), &sources); got != "" {
		t.Fatalf("chained %q from the user settings of a launch that left user out", got)
	}
	project := t.TempDir()
	input := []byte(`{"cwd":` + strconv.Quote(project) + `}`)
	for _, path := range userClaudeStatusLineSettings(input, &sources) {
		if !strings.HasPrefix(path, project) {
			t.Fatalf("settings searched = %q; only the project's sources were chosen", path)
		}
	}
	userToo := "user,project"
	if got := runUserClaudeStatusLine([]byte(`{}`), &userToo); got != "user-line" {
		t.Fatalf("chained %q, want the user line when user is a chosen source", got)
	}
}

func TestCodexSessionNotifyConfig(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	args := codexSessionNotifyConfigArgs(nil, "abcd", "/st")
	if len(args) != 2 || args[0] != "-c" || !strings.HasPrefix(args[1], "notify=[") || !strings.Contains(args[1], `"`+sessionNotifyCommand+`","--launch","abcd","--store-dir","/st"]`) {
		t.Fatalf("notify args = %v", args)
	}
	if got := codexSessionNotifyConfigArgs([]string{"-c", "notify=[\"x\"]"}, "abcd", "/st"); got != nil {
		t.Fatalf("user -c notify must win, got %v", got)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("model = \"gpt\"\nnotify = [\"say\"]\n[profiles.x]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := codexSessionNotifyConfigArgs(nil, "abcd", "/st"); got != nil {
		t.Fatalf("config.toml notify must win, got %v", got)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("[tui]\nnotify = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if codexSessionNotifyConfigArgs(nil, "abcd", "/st") == nil {
		t.Fatal("a key inside a table is no notify program")
	}
	for args, want := range map[string]bool{"": true, "exec hi": true, "resume abc": true, "review": false, "login": false} {
		if got := codexInvocationRunsChat(strings.Fields(args)); got != want {
			t.Errorf("codexInvocationRunsChat(%q) = %v, want %v", args, got, want)
		}
	}
}

func TestTomlBasicStringEscapesForToml(t *testing.T) {
	got := tomlBasicString("a\"b\\c\x01\u00e9")
	if want := `"a\"b\\c\u0001` + "\u00e9" + `"`; got != want {
		t.Fatalf("tomlBasicString = %s", got)
	}
	if strings.Contains(got, `\x`) {
		t.Fatalf("Go-only escape leaked: %s", got)
	}
}

func TestUsageRowsReanchorResetsToNow(t *testing.T) {
	reset := time.Now().Add(time.Hour)
	rows := usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{{
		AccountStatus: proxy.AccountStatus{ID: "a@example.com", Email: "a@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
		Windows:       []accounts.UsageWindow{{Name: "5h", UsedPercent: 10, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3 * 3600, ResetAt: reset}},
	}})
	if len(rows) != 1 || len(rows[0].windows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	if got := rows[0].windows[0].ResetAfterSeconds; got < 3590 || got > 3600 {
		t.Fatalf("ResetAfterSeconds = %d, want about 3600 from ResetAt", got)
	}
}

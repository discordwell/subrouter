package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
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
// its notify hook, both with SUBROUTER_* taken out of the environment.
func TestAChatThatHasEndedSaysWhoServedIt(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		sandboxHostConfig(t)
		serveLocalPeerView(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/_subrouter/sessions" && r.URL.Query().Get("session_id") == "chat-1" {
				_ = json.NewEncoder(w).Encode([]proxy.SessionView{{Assignment: session.Assignment{SessionID: "chat-1", Spent: []session.Spent{{InputTokens: 1300, OutputTokens: 50, CostUSD: 0.42}}}}})
				return
			}
			if r.URL.Path == proxy.BudgetPath || strings.HasPrefix(r.URL.Path, "/_subrouter/usage-status") {
				http.NotFound(w, r)
				return
			}
			if r.URL.Path != proxy.ChatLinePath || r.URL.Query().Get("agent") != agent || r.URL.Query().Get("id") != "chat-1" {
				t.Errorf("asked for %s", r.URL)
			}
			_ = json.NewEncoder(w).Encode(proxy.ChatLine{Chosen: session.Chosen{Place: session.Place{Account: "bob"}, At: time.Now(), From: session.Place{Account: "alice", On: "box"}}})
		})
		store := t.TempDir()
		launch := launchNote{ID: newLaunchID(), Agent: agent}.begin(store)
		args := []string{"--launch", launch.ID, "--store-dir", store}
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
		srRunner{program: "sr"}.sayChatEnded(&out, launch, nil, "sr "+agent+" resume")
		if got := out.String(); !strings.Contains(got, "session chat-1 served by bob since ") || !strings.Contains(got, "before that by alice on box") || !strings.Contains(got, "it took 1.30K tokens in / 50 out, $0.42\n") || !strings.Contains(got, "resume with: sr "+agent+" resume chat-1") {
			t.Errorf("%s: %s", agent, got)
		}
		if left, _ := filepath.Glob(chatNoteFile(store, "*")); len(left) != 0 {
			t.Errorf("%s left %q", agent, left)
		}
	}
}

// The launches of `sr codex` share a Codex daemon, whose hook knows the folder of a turn and not the launch. A chat goes to the launch
// that has it, and a new one to the launch that began last in its folder. One that has ended gets none.
func TestACodexHookOfTheSharedDaemonFindsTheLaunchByItsFolder(t *testing.T) {
	store, folder, link := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(folder, link); err != nil {
		t.Fatal(err)
	}
	begin := func() *runningLaunch {
		return launchNote{ID: sharedLaunchID(link) + "-" + newLaunchID(), Agent: "codex"}.begin(store)
	}
	turn := func(chat string) {
		if err := runSessionNotify([]string{"--shared", "--store-dir", store, `{"thread-id":"` + chat + `","cwd":` + strconv.Quote(folder) + `}`}); err != nil {
			t.Fatal(err)
		}
	}
	first := begin()
	turn("chat-1")
	second := begin()
	turn("chat-2")
	turn("chat-1")
	for launch, want := range map[*runningLaunch]string{first: "chat-1", second: "chat-2"} {
		if launch.ended(nil); !slices.Equal(launch.Sessions, []string{want}) {
			t.Errorf("a launch has the chats %q, want %s", launch.Sessions, want)
		}
	}
	turn("chat-3")
	if left, _ := filepath.Glob(chatNoteFile(store, "*")); len(left) != 0 {
		t.Errorf("a chat after both had ended left %q", left)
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
	here := chat("claude", "chat-here", "work", time.Minute)
	here.Spent = []session.Spent{{Place: session.Place{Account: "far", On: "box"}, InputTokens: 900_000, OutputTokens: 100_000, CostUSD: 1.5, Since: now},
		{Place: session.Place{Account: "work"}, InputTokens: 100_000, CostUSD: 0.25, Unpriced: 1000}}
	was := fetchBudget
	t.Cleanup(func() { fetchBudget = was })
	fetchBudget = realFetchBudget
	serveLocalPeerView(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"/_subrouter/sessions": []proxy.SessionView{there, sub, chat("codex", "chat-old", "codex-owner-abc", 30*time.Hour), here},
			usageStatusRoute:       someAccounts(),
			proxy.BudgetPath:       proxy.BudgetReport{Accounts: []proxy.BudgetedEntry{{Pool: "box", ID: "far", Label: "far@example.com"}}},
		}[r.URL.Path])
	})
	if err := runner.run(t.Context(), []string{"sessions"}); err != nil {
		t.Fatal(err)
	}
	near, far := strings.Index(out.String(), "w@example.com, with 1 subagent\n        1.00M tokens in / 100K out, $1.75 and 1.00K tokens without a list price, counted since "+now.Format("15:04")+": far@example.com on box 1.00M, $1.50 · w@example.com 100K, $0.25 and"), strings.LastIndex(out.String(), "far@example.com on box")
	if near < 0 || far < near || strings.Contains(out.String(), "chat-old") {
		t.Errorf("sr sessions:\n%s", out)
	}
	out.Reset()
	if err := runner.run(t.Context(), []string{"sessions", "--all"}); err != nil || !strings.Contains(out.String(), "chat-old") || !strings.Contains(out.String(), "c@example.com") {
		t.Errorf("sr sessions --all: %v\n%s", err, out)
	}
}

// Upstream's `sr sessions` said of each chat in which folder it runs, as which process, since when, and whether its launcher crashed, with
// no daemon too, and scripts read that as launch, running and crashed. Whether it runs is a lock and no process number, which the next
// process may get.
func TestSessionsSayWhatBecameOfEachLaunch(t *testing.T) {
	runner, out := statusMachine(t)
	store := runner.store.StoreDir()
	launched := func(chat string) *runningLaunch {
		launch := launchNote{ID: newLaunchID(), Agent: "claude", Server: "local", Cwd: "/work/" + chat}.begin(store)
		chatNote{Chat: chat, Chats: []string{chat}, At: time.Now(), Line: proxy.ChatLine{Chosen: session.Chosen{Place: session.Place{Account: "bob", On: "box"}}}}.write(chatNoteFile(store, launch.ID))
		return launch
	}
	runs := launched("runs")
	defer runs.ended(nil)
	_ = launched("died").held.Close() // as the system does for a process that is killed
	serveLocalPeerView(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_subrouter/sessions" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]proxy.SessionView{{Assignment: session.Assignment{SessionID: "ended",
			Spent: []session.Spent{{Place: session.Place{Account: "bob", On: "box"}, From: time.Now(), To: time.Now(), InputTokens: 7, OutputTokens: 2, CostUSD: 0.01}}}}})
	})
	runner.sayChatEnded(io.Discard, launched("ended"), errors.New("exit status 3"), "sr claude proxy --resume")
	// A launch as upstream's sr wrote it, which had crashed or still runs.
	old := launchNote{ID: "00ff", Agent: "claude", PID: 1, Cwd: "/work/theirs", StartedAt: time.Now(), Sessions: []string{"theirs"}}
	old.write(store)

	var warned bytes.Buffer
	runner.errOut = &warned
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:1") // no daemon
	if err := runner.run(t.Context(), []string{"sessions", "--json"}); err != nil || !strings.Contains(warned.String(), "sr daemon start") {
		t.Fatalf("%v, and it says %q", err, &warned)
	}
	var rows []struct {
		Session struct {
			ID       string `json:"session_id"`
			Accounts []struct{ Label string }
		}
		Running *bool
		Crashed bool
		Launch  struct {
			Cwd     string
			PID     int
			Started string `json:"started_at"`
			Ended   string `json:"ended_at"`
			Exit    string `json:"exit_error"`
		}
	}
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// testdata/upstream-sessions.json is what upstream's sr answered on 2026-12-29. How it had counted by itself is not among what we keep.
	recorded, err := os.ReadFile("testdata/upstream-sessions.json")
	if err != nil {
		t.Fatal(err)
	}
	ours := jsonFields(t, out.Bytes())
	for field := range jsonFields(t, recorded) {
		if !ours[field] && !regexp.MustCompile(`last_counters|unattributed|worked_at|checked_at`).MatchString(field) {
			t.Errorf("sr sessions --json has no %s any more", field)
		}
	}
	said := map[string]string{}
	for _, row := range rows {
		running := "unknown"
		if row.Running != nil {
			running = strconv.FormatBool(*row.Running)
		}
		account := ""
		if len(row.Session.Accounts) > 0 {
			account = row.Session.Accounts[0].Label
		}
		if row.Launch.Cwd != "/work/"+row.Session.ID || row.Launch.PID == 0 || row.Launch.Started == "" || (row.Launch.Ended != "") != (row.Session.ID == "ended") {
			t.Errorf("the launch of %s: %+v", row.Session.ID, row.Launch)
		}
		said[row.Session.ID] = strings.TrimSpace(fmt.Sprintln("running", running, "crashed", row.Crashed, account, row.Launch.Exit))
	}
	if want := map[string]string{
		"runs":   "running true crashed false bob on box",
		"died":   "running false crashed true bob on box",
		"ended":  "running false crashed false bob on box exit status 3",
		"theirs": "running unknown crashed false",
	}; !maps.Equal(said, want) {
		t.Errorf("sr sessions --json says\n%q, want\n%q", said, want)
	}
	out.Reset()
	if err := runner.run(t.Context(), []string{"sessions"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"running (pid ", "in /work/runs", "(crashed?)", "in /work/theirs, and its end is not known"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("sr sessions does not say %q:\n%s", want, out)
		}
	}
	// Somebody goes on with the chat of a launch that died: the chat has a turn, and the process of that launch is none.
	serveLocalPeerView(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_subrouter/sessions" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]proxy.SessionView{{Assignment: session.Assignment{AgentType: "claude", SessionID: "died", UpdatedAt: time.Now()}, Active: true}})
	})
	out.Reset()
	if err := runner.run(t.Context(), []string{"sessions"}); err != nil || strings.Count(out.String(), "running (pid ") != 1 || !strings.Contains(out.String(), "(crashed?). It has a turn now") {
		t.Errorf("%v, and sr sessions says of a chat that goes on after its launch died\n%s", err, out)
	}
}

// Which chats have the line stands in one setting. Without it they are those that had it before 2026-12-29.
func TestTheLineIsWhereTheSettingSays(t *testing.T) {
	for said, want := range map[string]string{"": "[proxy]", "on": "[] [proxy]", "off": ""} {
		sandboxHostConfig(t)
		serveLocalPeerView(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"ok":true}`)) })
		putFile(t, config.PathIn(daemonFolder()), `{"status_line":"`+said+`"}`)
		recorded := writeRecordingClaudeCLI(t)
		var have []string
		for _, args := range [][]string{{}, {"proxy"}} {
			runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), client: http.DefaultClient, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
			if err := runner.claude(t.Context(), args); err != nil {
				t.Fatal(err)
			}
			if body, _ := os.ReadFile(filepath.Join(recorded, "settings.json")); strings.Contains(string(body), sessionStatusLineCommand) {
				have = append(have, fmt.Sprint(args))
			}
		}
		if got := strings.Join(have, " "); got != want {
			t.Errorf("with status_line %q the line is in the chats of %q, want %q", said, got, want)
		}
	}
}

// Upstream's `sr claude` had the line and the record in each form. Here only `sr claude proxy` on this machine's daemon had kept them, so
// `sr sessions` said of the others that sr had not started them (2026-12-29). On the hosted cmux the chat is one that no daemon here
// knows, so its server is asked, for what a team's key may read.
func TestEveryLaunchOfClaudeCodeHasItsLineAndIsRemembered(t *testing.T) {
	for _, row := range []struct {
		args   []string
		hosted bool
		resume string
	}{
		{nil, false, "sr claude --resume"},
		{[]string{"work", "--model", "opus"}, false, "sr claude --resume"},
		{[]string{"proxy"}, false, "sr claude proxy --resume"},
		{nil, true, "sr claude --resume"},
		{[]string{"proxy"}, true, "sr claude proxy --resume"},
	} {
		t.Run(fmt.Sprintf("%q hosted %v", row.args, row.hosted), func(t *testing.T) {
			sandboxHostConfig(t)
			chosen := session.Chosen{Place: session.Place{Account: "b"}, At: time.Now()}
			bob := proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: "b", Label: "bob@example.com", Provider: accounts.ProviderClaude}}
			answer := func(w http.ResponseWriter, r *http.Request) {
				switch path := r.URL.Path[strings.Index(r.URL.Path, "/_subrouter/"):]; path {
				case "/_subrouter/sessions":
					_ = json.NewEncoder(w).Encode([]proxy.SessionView{{Assignment: session.Assignment{AgentType: "claude", SessionID: "chat-1", AccountID: "b", Chosen: chosen, UpdatedAt: time.Now()}}})
				case usageStatusRoute:
					_ = json.NewEncoder(w).Encode([]proxy.AccountUsageStatus{bob})
				case proxy.ChatLinePath:
					_ = json.NewEncoder(w).Encode(proxy.ChatLine{Chosen: chosen, Row: &bob})
				default:
					_, _ = w.Write([]byte(`{"ok":true}`))
				}
			}
			serveLocalPeerView(t, answer)
			if row.hosted {
				cmux := httptest.NewServer(http.HandlerFunc(answer))
				defer cmux.Close()
				launchOnHosted(t, cmux.URL)
				t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:1") // no daemon, and none is needed
			}
			putFile(t, config.PathIn(daemonFolder()), `{"status_line":"on"}`)
			emptyClaudeProfile(t, claude.DefaultStore(), "work")
			recorded := writeRecordingClaudeCLI(t)
			bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
			putFile(t, filepath.Join(bin, "claude"), "#!/bin/sh\ncp \"$2\" \"$RECORD_DIR/settings\" && mv \"$RECORD_DIR/settings\" \"$RECORD_DIR/settings.json\"\nwhile [ ! -e \"$RECORD_DIR/end\" ]; do sleep 0.02; done\n")
			if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
				t.Fatal(err)
			}
			var said, out bytes.Buffer
			runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), client: http.DefaultClient, in: strings.NewReader(""), out: io.Discard, errOut: &said}
			ended := make(chan error, 1)
			go func() { ended <- runner.claude(t.Context(), row.args) }()
			var settings struct {
				StatusLine struct{ Command string } `json:"statusLine"`
			}
			for deadline := time.Now().Add(10 * time.Second); settings.StatusLine.Command == ""; time.Sleep(20 * time.Millisecond) {
				body, _ := os.ReadFile(filepath.Join(recorded, "settings.json"))
				if _ = json.Unmarshal(body, &settings); time.Now().After(deadline) {
					t.Fatalf("Claude Code got no line of sr's: %s", body)
				}
			}
			_, hook, _ := strings.Cut(strings.ReplaceAll(settings.StatusLine.Command, "'", ""), sessionStatusLineCommand+" ")
			var line bytes.Buffer
			if err := runSessionStatusLine("sr", strings.Fields(hook), strings.NewReader(`{"session_id":"chat-1"}`), &line); err != nil || !strings.HasPrefix(line.String(), "sr: bob@example.com") {
				t.Errorf("the line says %q (%v)", &line, err)
			}
			sessions := func() string {
				out.Reset()
				if err := (srRunner{program: "sr", store: runner.store, client: http.DefaultClient, out: &out, errOut: &out}).run(t.Context(), []string{"sessions"}); err != nil {
					t.Fatal(err)
				}
				return out.String()
			}
			here, _ := os.Getwd()
			if got := sessions(); !strings.Contains(got, fmt.Sprintf("running (pid %d), began ", os.Getpid())) || !strings.Contains(got, filepath.Base(here)) {
				t.Errorf("sr sessions says of a chat that runs\n%s", got)
			}
			putFile(t, filepath.Join(recorded, "end"), "")
			if err := <-ended; err != nil || !strings.Contains(said.String(), "session chat-1 served by bob@example.com\n") || !strings.Contains(said.String(), "resume with: "+row.resume+" chat-1\n") {
				t.Errorf("at the end sr says (%v)\n%s", err, &said)
			}
			if got := sessions(); !strings.Contains(got, "        ended ") {
				t.Errorf("sr sessions says of a chat that has ended\n%s", got)
			}
		})
	}
}

// jsonFields is every field of an answer, by its path.
func jsonFields(t *testing.T, body []byte) map[string]bool {
	t.Helper()
	var answer any
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatal(err)
	}
	fields := map[string]bool{}
	var walk func(at string, value any)
	walk = func(at string, value any) {
		switch value := value.(type) {
		case map[string]any:
			for name, inner := range value {
				fields[at+"."+name] = true
				walk(at+"."+name, inner)
			}
		case []any:
			for _, inner := range value {
				walk(at+"[]", inner)
			}
		}
	}
	walk("", answer)
	return fields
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
	launchID := newLaunchID()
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
	launchID := newLaunchID()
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

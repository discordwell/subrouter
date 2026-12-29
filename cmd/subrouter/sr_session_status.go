package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/proxy"
)

// What a chat shows of its account: the line under Claude Code's prompt, what is said when the agent has ended, and `sr sessions`.
// This machine's daemon knows where each chat is and how its account stands, and sr asks it, or the hosted cmux of a chat there. Its
// own are only its launches (launchNote).

const (
	// sr puts these two into the agents that it starts: Claude Code's status line and Codex's notify hook. They work under any
	// program name.
	sessionStatusLineCommand = "__session-statusline"
	sessionNotifyCommand     = "__session-notify"

	// sessionStatusDisableEnv turns off the injected Claude status line.
	sessionStatusDisableEnv = "SUBROUTER_CLAUDE_STATUSLINE"

	// chatLineEvery is how often a chat asks the daemon at most: Claude Code draws the line at each step of a turn.
	chatLineEvery = 10 * time.Second
	// chatLineKept is how long the daemon's last word stands while it does not answer, as during its restart. Figures older than
	// that say how old they are.
	chatLineKept = 3 * time.Minute
	// chatLineBudget is the wait for its answer, which it has at hand.
	chatLineBudget = time.Second
	// chatSpentBudget is the wait, when an agent has ended, for what its chats took on every box.
	chatSpentBudget = 4 * time.Second
	// switchNoticeWindow is how long the line names the account that the chat was on before.
	switchNoticeWindow = 10 * time.Minute
	// sessionUserStatusLineTimeout bounds a chained user status line command.
	sessionUserStatusLineTimeout = 2 * time.Second
)

// chatNote is what the hooks of a running agent write, and only they: the chat in it, which nobody else knows, and what the daemon
// last said of it. It goes when the launch ends.
type chatNote struct {
	Chat string `json:"chat"`
	// Chats is all that the agent had since it began, as after /clear.
	Chats []string       `json:"chats,omitempty"`
	At    time.Time      `json:"at,omitzero"` // of the daemon's word; of the turn, for Codex
	Line  proxy.ChatLine `json:"line,omitzero"`
	// NeedsAt is when the daemon last knew what only the person can do. Just after its start it does not.
	NeedsAt time.Time `json:"needs_at,omitzero"`
	// Daemon is SUBROUTER_LOCAL_BASE_URL of the launch. The agent gets no such variable, nor do its hooks.
	Daemon string `json:"daemon,omitempty"`
	// Server is where the launch went (launchNote).
	Server string `json:"server,omitempty"`
}

func chatNoteFile(storeDir, launch string) string {
	return filepath.Join(storeDir, "chat-notes", filepath.Base(launch)+".json")
}

// sharedLaunchID is how the ids of the launches of `sr codex` in one folder begin (sharedLaunch).
func sharedLaunchID(dir string) string {
	dir, _ = filepath.Abs(dir) // "" is the folder that this command runs in
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	sum := sha256.Sum256([]byte(filepath.Clean(dir)))
	return "codex-" + hex.EncodeToString(sum[:8])
}

func readChatNote(path string) (note chatNote) {
	body, _ := os.ReadFile(path)
	_ = json.Unmarshal(body, &note)
	return note
}

// has notes that chat runs in the agent now.
func (n *chatNote) has(chat string) {
	if n.Chat = chat; chat != "" && !slices.Contains(n.Chats, chat) {
		n.Chats = append(n.Chats, chat)
	}
}

func (n chatNote) write(path string) {
	body, err := json.Marshal(n)
	if err == nil && os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		_ = fsutil.WriteFileAtomic(path, body, 0o600)
	}
}

// fetchChatLine is a variable so that no test reaches the machine's real daemon.
var fetchChatLine = srRunner.chatLine

// chatServer is who knows the chats of this launch.
func (r srRunner) chatServer() (srServerConfig, error) {
	if !r.launch.hosted() {
		return localDaemon(), nil
	}
	server, ok, err := r.selectedRemoteServer()
	if err == nil && (!ok || server.Name != r.launch.Server) {
		err = fmt.Errorf("credentials are not stored on %s any more", r.launch.Server)
	}
	return server, err
}

// chatLine asks this machine's daemon for the line of a chat, or without one for what only the person can do.
func (r srRunner) chatLine(ctx context.Context, agent, chat string) (line proxy.ChatLine, err error) {
	if r.launch.hosted() {
		return r.hostedLine(ctx, agent, chat)
	}
	ctx, cancel := context.WithTimeout(ctx, chatLineBudget)
	defer cancel()
	available, err := r.daemonPage(ctx, proxy.ChatLinePath+"?"+url.Values{"agent": {agent}, "id": {chat}}.Encode(), &line)
	if err == nil && !available {
		err = errors.New("the daemon is of an older build")
	}
	return line, err
}

// hostedLine is the same from the two pages that a team's key opens there: this one chat, and the accounts as they were read last.
func (r srRunner) hostedLine(ctx context.Context, agent, chat string) (line proxy.ChatLine, err error) {
	ctx, cancel := context.WithTimeout(ctx, chatSpentBudget)
	defer cancel()
	server, err := r.chatServer()
	if err != nil {
		return line, err
	}
	known, err := r.serverChats(ctx, server, url.Values{"agent_type": {agent}, "session_id": {chat}})
	if len(known) == 0 {
		return line, err
	}
	line.Chosen = known[0].Chosen
	line.Account = cmp.Or(line.Account, known[0].AccountID)
	rows, _, _ := r.fetchServerUsageStatusesAt(ctx, server, usageStatusSnapshotRoute)
	for i := range rows {
		if rows[i].ID == line.Account {
			line.Row = &rows[i]
		}
	}
	return line, nil
}

// chatNow is the note at path brought up to date for chat.
func (r srRunner) chatNow(ctx context.Context, path, agent, chat string) chatNote {
	note, now := readChatNote(path), time.Now()
	if note.Chat != chat {
		note.At, note.Line = time.Time{}, proxy.ChatLine{Needs: note.Line.Needs}
		note.has(chat)
	}
	if now.Sub(note.At) < chatLineEvery {
		return note
	}
	if note.Daemon != "" {
		_ = os.Setenv("SUBROUTER_LOCAL_BASE_URL", note.Daemon)
	}
	r.launch.Server = note.Server
	needs := note.Line.Needs
	line, err := fetchChatLine(r, ctx, agent, chat)
	switch {
	case err == nil:
		note.At, note.Line = now, line
	case now.Sub(note.At) > chatLineKept:
		note.At, note.Line = time.Time{}, proxy.ChatLine{}
	}
	if err == nil && line.Needs != nil {
		note.NeedsAt = now
	} else if note.Line.Needs = needs; now.Sub(note.NeedsAt) > chatLineKept {
		note.Line.Needs = nil
	}
	note.write(path)
	return note
}

// words is the line itself. It stands under the prompt at the width of the terminal, so it leaves out when a meter rolls that is far
// from its limit.
func (n chatNote) words(now time.Time) string {
	line := n.Line
	switch {
	case n.At.IsZero():
		if (launchNote{Server: n.Server}).hosted() {
			return "sr: " + n.Server + " does not answer"
		}
		return "sr: the daemon does not answer"
	case line.Account == "":
		return "sr: waiting for first request"
	}
	parts := []string{"sr: " + chatPlaceName(line.Row, line.Account, line.On)}
	var row proxy.AccountUsageStatus
	if line.Row != nil {
		row = *line.Row
	}
	if plan := strings.TrimSpace(row.PlanType); plan != "" && !strings.EqualFold(plan, "unknown") {
		parts[0] += " [" + plan + "]"
	}
	if row.AuthMode == accounts.AuthModeAPIKey {
		parts = append(parts, "API key")
	}
	windows, read := row.Windows, cmp.Or(row.UsageFetchedAt, n.At)
	if row.MeasuredWindows != nil {
		windows = row.MeasuredWindows
	}
	short, weekly := accountQuotaWindows(windows)
	for _, meter := range []string{formatQuotaWindow("5h", short, read, now), formatQuotaWindow("wk", weekly, read, now)} {
		if meter != "" {
			parts = append(parts, meter)
		}
	}
	if line.From.Account != "" && now.Sub(line.Chosen.At) < switchNoticeWindow {
		parts = append(parts, "switched from "+chatPlaceName(line.Before, line.From.Account, line.From.On)+" "+formatAgo(now.Sub(line.Chosen.At)))
	}
	if age := now.Sub(read); age > chatLineKept && len(windows) > 0 {
		parts = append(parts, "usage "+strings.TrimSuffix(formatAgo(age), " ago")+" old")
	}
	return strings.Join(parts, " · ")
}

// chatPlaceName is an account by its name, with the box that has it.
func chatPlaceName(row *proxy.AccountUsageStatus, account, on string) string {
	if row != nil {
		account = cmp.Or(serverUsageDisplayAccount(*row), strings.TrimSpace(row.Label), strings.TrimSpace(row.Email), account)
	}
	if on != "" {
		account += " on " + on
	}
	return account
}

// accountQuotaWindows picks the account-wide short (5h) and weekly windows,
// skipping per-model pools and the paid extra-usage window.
func accountQuotaWindows(windows []accounts.UsageWindow) (short, weekly *accounts.UsageWindow) {
	for i := range windows {
		window := &windows[i]
		if _, limited := limitOf(*window); limited || window.Feature != "" || window.ExtraUsage != nil || strings.Contains(window.Name, "/") {
			continue
		}
		if accounts.IsLongQuotaWindow(*window) {
			if weekly == nil {
				weekly = window
			}
		} else if isShortQuotaWindow(*window) && short == nil {
			short = window
		}
	}
	return short, weekly
}

// quotaResetLeftPercent is where the line starts naming a meter's roll: with more left it is noise, and near the limit the one thing
// worth knowing.
const quotaResetLeftPercent = 20

// formatQuotaWindow is a meter as percent left, as sr status has it.
func formatQuotaWindow(name string, window *accounts.UsageWindow, read, now time.Time) string {
	if window == nil {
		return ""
	}
	left := math.Round(100 - clampUsagePercent(window.UsedPercent))
	text := fmt.Sprintf("%s %.0f%% left", name, left)
	if roll := window.ResetTime(read); left <= quotaResetLeftPercent && roll.After(now) {
		layout := "Mon 15:04"
		if roll.Sub(now) < 20*time.Hour {
			layout = "15:04"
		}
		text += ", resets " + roll.Local().Format(layout)
	}
	return text
}

// ageWords is how long ago an RFC 3339 time was.
func ageWords(at string) string {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return at
	}
	return formatAgo(time.Since(t))
}

func formatAgo(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	default:
		return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	}
}

// chatHook is what sr bakes into the command of a hook.
type chatHook struct {
	note   string // the launch's file
	store  string
	shared bool
	// settingSources is the launch's --setting-sources value, nil when the
	// launch chose none: the user status line is chained only from those.
	settingSources *string
	rest           []string
}

func parseChatHook(args []string) (chatHook, error) {
	var hook chatHook
	flags := flag.NewFlagSet("", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	launch := flags.String("launch", "", "")
	flags.StringVar(&hook.store, "store-dir", "", "")
	flags.BoolVar(&hook.shared, "shared", false, "")
	flags.Func("setting-sources", "", func(value string) error {
		hook.settingSources = &value
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return hook, err
	}
	hook.rest = flags.Args()
	if *launch != "" {
		hook.note = chatNoteFile(hook.store, *launch)
	}
	return hook, nil
}

// runSessionStatusLine is Claude Code's statusLine command. It always prints something and exits 0.
func runSessionStatusLine(program string, args []string, in io.Reader, out io.Writer) error {
	hook, _ := parseChatHook(args)
	body, _ := io.ReadAll(io.LimitReader(in, 1<<20))
	userLine := make(chan string, 1)
	go func() { userLine <- runUserClaudeStatusLine(body, hook.settingSources) }()
	var input struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(body, &input)
	note := srRunner{program: program}.chatNow(context.Background(), hook.note, "claude", strings.TrimSpace(input.SessionID))
	user := <-userLine
	if user != "" {
		fmt.Fprintln(out, user)
	}
	fmt.Fprintln(out, note.words(time.Now()))
	for _, need := range note.Line.Needs {
		if !strings.Contains(user, need.Line()) {
			fmt.Fprintln(out, need.Line())
		}
	}
	return nil
}

// runSessionNotify is Codex's notify hook: it notes which chat had a turn. Codex appends one JSON payload argument per event.
func runSessionNotify(args []string) error {
	hook, err := parseChatHook(args)
	if err != nil || len(hook.rest) == 0 {
		return nil
	}
	var payload struct {
		ThreadID string `json:"thread-id"`
		Cwd      string `json:"cwd"`
	}
	if json.Unmarshal([]byte(hook.rest[len(hook.rest)-1]), &payload) != nil || payload.ThreadID == "" {
		return nil
	}
	if hook.shared {
		if launch := sharedLaunch(hook.store, payload.Cwd, payload.ThreadID); launch != "" {
			hook.note = chatNoteFile(hook.store, launch)
		}
	}
	if hook.note != "" {
		note := readChatNote(hook.note)
		note.has(payload.ThreadID)
		note.At = time.Now()
		note.write(hook.note)
	}
	return nil
}

// sayChatEnded says, when an agent has ended, which account served its last chat and how to go on with it. Codex shows no line of
// sr's while it runs, so what only the person can do is said here.
func (r srRunner) sayChatEnded(out io.Writer, launch *runningLaunch, ran error, resume string) {
	agent, note := launch.Agent, launch.ended(ran)
	if note.Chat == "" && agent != "codex" {
		return
	}
	line, err := fetchChatLine(r, context.Background(), agent, note.Chat)
	if err != nil {
		line = note.Line
	}
	if note.Chat != "" {
		served := ""
		if line.Account != "" {
			launch.Served = map[string][]chatAccount{note.Chat: {accountOf(line)}}
			served = " served by " + chatPlaceName(line.Row, line.Account, line.On)
			if line.From.Account != "" {
				served += " since " + clockWords(line.Chosen.At, time.Now()) + ", before that by " + chatPlaceName(line.Before, line.From.Account, line.From.On)
			}
		}
		fmt.Fprintf(out, "%s: session %s%s\n%[1]s: resume with: %[4]s %[2]s\n", r.programOrSubrouter(), note.Chat, served, resume)
		r.noteSpent(launch) // last, since it waits for every box
		if words := spentWords(launch.Served[note.Chat]); words != "" {
			fmt.Fprintf(out, "%s: it took %s\n", r.programOrSubrouter(), words)
		}
	}
	if agent == "codex" {
		for _, need := range line.Needs {
			fmt.Fprintln(out, need.Line())
		}
	}
}

// noteSpent writes down what the daemon says that each chat of an ended launch took of whom.
func (r srRunner) noteSpent(launch *runningLaunch) {
	ctx, cancel := context.WithTimeout(context.Background(), chatSpentBudget)
	defer cancel()
	defer func() { launch.write(launch.storeDir) }()
	server, err := r.chatServer()
	if err != nil {
		return
	}
	var names map[[2]string]string
	for _, chat := range launch.Sessions {
		known, _ := r.serverChats(ctx, server, url.Values{"agent_type": {launch.Agent}, "session_id": {chat}, "spent": {"1"}})
		for _, chat := range known {
			if spentWords(spentBy(chat.Spent, nil)) == "" {
				continue
			}
			if names == nil {
				names = r.accountNames(ctx, server)
			}
			if launch.Served == nil {
				launch.Served = map[string][]chatAccount{}
			}
			launch.Served[chat.SessionID] = spentBy(chat.Spent, names)
		}
	}
}

// userClaudeStatusLineSettings lists the settings files that can define the
// status line sr's injected hook would otherwise hide, highest precedence
// first: project local, project, then the launch's config directory.
//
// settingSources is the launch's --setting-sources (nil: none chosen). A
// launch that chose its sources gets a status line only from those -- local
// (settings.local.json), project (settings.json), user (the config
// directory's) -- and never from ~/.claude/settings.json, which sr carries
// into no such launch: a caller who left "user" out gets
// nothing from sr.
func userClaudeStatusLineSettings(input []byte, settingSources *string) []string {
	allowed := func(string) bool { return true }
	if settingSources != nil {
		chosen := map[string]bool{}
		for _, source := range strings.Split(*settingSources, ",") {
			chosen[strings.ToLower(strings.TrimSpace(source))] = true
		}
		allowed = func(source string) bool { return chosen[source] }
	}
	var workspace struct {
		Cwd       string `json:"cwd"`
		Workspace struct {
			ProjectDir string `json:"project_dir"`
			CurrentDir string `json:"current_dir"`
		} `json:"workspace"`
	}
	_ = json.Unmarshal(input, &workspace)
	var paths []string
	for _, dir := range []string{workspace.Workspace.ProjectDir, workspace.Workspace.CurrentDir, workspace.Cwd} {
		if dir = strings.TrimSpace(dir); dir != "" && filepath.IsAbs(dir) {
			if allowed("local") {
				paths = append(paths, filepath.Join(dir, ".claude", "settings.local.json"))
			}
			if allowed("project") {
				paths = append(paths, filepath.Join(dir, ".claude", "settings.json"))
			}
			break
		}
	}
	configDir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	if configDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			configDir = filepath.Join(home, ".claude")
		}
	}
	if configDir != "" && allowed("user") {
		paths = append(paths, filepath.Join(configDir, "settings.json"))
	}
	if settingSources != nil {
		return paths
	}
	// A pooled launch runs with CLAUDE_CONFIG_DIR set to its proxy directory,
	// whose settings never hold the user's status line. Fall back to the
	// user's own Claude settings, as a plain `claude` would read them.
	if shared := strings.TrimSpace(agentclaude.DefaultStore().SharedStateDir); shared != "" {
		if userSettings := filepath.Join(shared, "settings.json"); len(paths) == 0 || paths[len(paths)-1] != userSettings {
			paths = append(paths, userSettings)
		}
	}
	return paths
}

// runUserClaudeStatusLine chains the user's own status line command, from the
// sources the launch loads (userClaudeStatusLineSettings).
func runUserClaudeStatusLine(input []byte, settingSources *string) string {
	command := ""
	for _, path := range userClaudeStatusLineSettings(input, settingSources) {
		if command = userClaudeStatusLineCommand(path); command != "" {
			break
		}
	}
	if command == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionUserStatusLineTimeout)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", command)
	}
	cmd.Stdin = bytes.NewReader(input)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil && stdout.Len() == 0 {
		return ""
	}
	return strings.TrimRight(stdout.String(), "\r\n")
}

func userClaudeStatusLineCommand(settingsPath string) string {
	body, err := os.ReadFile(settingsPath)
	if err != nil {
		return ""
	}
	var settings struct {
		StatusLine *struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	if json.Unmarshal(body, &settings) != nil || settings.StatusLine == nil {
		return ""
	}
	command := strings.TrimSpace(settings.StatusLine.Command)
	if settings.StatusLine.Type != "" && settings.StatusLine.Type != "command" {
		return ""
	}
	if strings.Contains(command, sessionStatusLineCommand) {
		return ""
	}
	return command
}

// sessionHookExecutable is the absolute path hooks use to call back into sr.
func sessionHookExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

func hookCommandQuote(value string) string {
	if runtime.GOOS == "windows" {
		return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// claudeStatusLineSetting is the statusLine block sr adds to a pooled
// launch's private settings, or nil when disabled. settingSources, when the
// launch chose them, rides along so the hook chains no status line from a
// source the caller left out.
func claudeStatusLineSetting(launch, storeDir string, settingSources *string) map[string]any {
	if disabled := strings.TrimSpace(os.Getenv(sessionStatusDisableEnv)); disabled == "0" || strings.EqualFold(disabled, "false") || strings.EqualFold(disabled, "off") {
		return nil
	}
	executable, err := sessionHookExecutable()
	if err != nil {
		return nil
	}
	command := hookCommandQuote(executable) + " " + sessionStatusLineCommand + " --launch " + launch + " --store-dir " + hookCommandQuote(storeDir)
	if settingSources != nil {
		command += " --setting-sources " + hookCommandQuote(*settingSources)
	}
	return map[string]any{
		"type":    "command",
		"command": command,
		"padding": 0,
		// An idle chat draws its line anew too, so a need goes when it is done.
		"refreshInterval": 30,
	}
}

// claudeResumeSessionID returns the session named by --resume/-r, if any.
// A bare --resume opens Claude's picker, which has no ID yet.
func claudeResumeSessionID(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return ""
		}
		switch {
		case arg == "--resume" || arg == "-r":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				return strings.TrimSpace(args[i+1])
			}
			return ""
		case strings.HasPrefix(arg, "--resume="):
			return strings.TrimSpace(strings.TrimPrefix(arg, "--resume="))
		}
	}
	return ""
}

// serverChats are the chats that a server knows, all or those that query names.
func (r srRunner) serverChats(ctx context.Context, server srServerConfig, query url.Values) (chats []proxy.SessionView, err error) {
	return chats, r.readServer(ctx, server, "/_subrouter/sessions?"+query.Encode(), &chats)
}

// chatLastSeen is when a chat had its last turn, as nearly as its server knows.
func chatLastSeen(chat proxy.SessionView) time.Time {
	if chat.AnsweredAt.After(chat.UpdatedAt) {
		return chat.AnsweredAt
	}
	return chat.UpdatedAt
}

// chatRow is a chat of `sr sessions`: the daemon's own row, what this machine knows of its launch, and both under the names that
// upstream's sr gave them. Running is left out where nobody knows.
type chatRow struct {
	proxy.SessionView
	Account   string `json:"account"`
	Subagents int    `json:"subagents,omitempty"`
	Session   struct {
		Agent     string        `json:"agent"`
		SessionID string        `json:"session_id"`
		LaunchID  string        `json:"launch_id,omitempty"`
		Server    string        `json:"server,omitempty"`
		FirstSeen time.Time     `json:"first_seen,omitzero"`
		LastSeen  time.Time     `json:"last_seen"`
		Accounts  []chatAccount `json:"accounts,omitempty"`
	} `json:"session"`
	Running *bool       `json:"running,omitempty"`
	Crashed bool        `json:"crashed,omitempty"`
	Launch  *launchNote `json:"launch,omitempty"`

	launched lookedAt
}

// from adds what is known of the chat's last launch.
func (c *chatRow) from(at lookedAt) {
	if c.launched = at; at.ID != "" {
		c.Launch, c.Session.LaunchID = &at.launchNote, at.ID
	}
	switch {
	case c.Active || at.running:
		c.Running = new(true)
	case at.crashed || !at.EndedAt.IsZero() && !c.wentOn():
		c.Running, c.Crashed = new(false), at.crashed
	}
}

// wentOn reports a turn after the end of the launch: something else than sr goes on with the chat.
func (c *chatRow) wentOn() bool {
	return c.Launch != nil && !c.Launch.EndedAt.IsZero() && c.Session.LastSeen.Sub(c.Launch.EndedAt) > time.Minute
}

// launchWords is the chat's launch for a person. A turn under way says that the chat goes on, and not that this launch does.
func (c *chatRow) launchWords(now time.Time) string {
	launch := c.launched
	if launch.ID == "" {
		return ""
	}
	where := "began " + clockWords(launch.StartedAt, now) + " in " + homeAsTilde(launch.Cwd)
	switch {
	case launch.running:
		return fmt.Sprintf("running (pid %d), %s", launch.PID, where)
	case launch.crashed:
		where += fmt.Sprintf(", and its launcher (pid %d) went without cleaning up (crashed?)", launch.PID)
		if c.Active {
			where += ". It has a turn now all the same"
		}
		return where
	case launch.EndedAt.IsZero():
		return where + ", and its end is not known"
	case c.wentOn() || c.Active:
		return where + ", ended " + clockWords(launch.EndedAt, now) + ", and has gone on without sr since"
	}
	return "ended " + clockWords(launch.EndedAt, now) + ", " + where
}

func homeAsTilde(path string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rest, inside := strings.CutPrefix(path, home); inside && (rest == "" || os.IsPathSeparator(rest[0])) {
			return "~" + rest
		}
	}
	return path
}

// sessions is `sr sessions` and `sr whoami`: the chats that the daemon knows and those of the launches of this machine, the newest
// first, each with its account.
func (r srRunner) sessions(ctx context.Context, args []string) error {
	flags := optionsOf("sessions")
	all := flags.Bool("all", false, "")
	jsonOutput := flags.Bool("json", false, "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	server, elsewhere, err := r.selectedRemoteServer()
	if err != nil {
		return err
	}
	launches := launchesByChat(r.store.StoreDir())
	if !elsewhere {
		server = localDaemon()
	}
	known, err := r.serverChats(ctx, server, url.Values{"spent": {"1"}})
	silent := err != nil && !elsewhere && nothingListens(err)
	if err != nil && !silent {
		return r.silentHere(server, err)
	}
	subagents, now := map[string]int{}, time.Now()
	for _, chat := range known {
		subagents[chat.ParentSessionID]++
	}
	var names map[[2]string]string
	if !silent {
		names = r.accountNames(ctx, server)
	}
	chats := []chatRow{}
	add := func(row chatRow, at lookedAt) {
		row.Session.Agent, row.Session.SessionID, row.Session.Server = row.AgentType, row.SessionID, server.Name
		row.Session.FirstSeen, row.Session.LastSeen = row.CreatedAt, chatLastSeen(row.SessionView)
		row.from(at)
		if *all || row.Running != nil && *row.Running || now.Sub(row.Session.LastSeen) <= 24*time.Hour {
			chats = append(chats, row)
		}
	}
	for _, chat := range known {
		key := [2]string{chat.AgentType, chat.SessionID}
		at := launches[key]
		delete(launches, key)
		if chat.ParentSessionID != "" {
			continue
		}
		account := cmp.Or(chat.ServedAccount, chat.AccountID)
		row := chatRow{SessionView: chat, Account: cmp.Or(names[[2]string{chat.ServedPeer, account}], account, "no account yet"), Subagents: subagents[chat.SessionID]}
		if row.Session.Accounts = spentBy(chat.Spent, names); spentWords(row.Session.Accounts) == "" && account != "" {
			row.Session.Accounts = []chatAccount{{Account: account, Label: row.Account, From: chat.Chosen.At, To: chatLastSeen(chat), Since: chat.UncountedBefore()}}
		}
		add(row, at)
	}
	for key, at := range launches { // the daemon has forgotten these, or is not asked
		if elsewhere && at.Server != server.Name {
			continue
		}
		row := chatRow{Account: "account not known"}
		row.AgentType, row.SessionID, row.CreatedAt, row.UpdatedAt = key[0], key[1], at.StartedAt, cmp.Or(at.EndedAt, at.StartedAt)
		if served := at.Served[key[1]]; len(served) > 0 {
			row.Session.Accounts, row.Account = served, served[len(served)-1].Label
		}
		add(row, at)
	}
	slices.SortStableFunc(chats, func(a, b chatRow) int {
		return cmp.Or(b.Session.LastSeen.Compare(a.Session.LastSeen), cmp.Compare(a.SessionID, b.SessionID))
	})
	if silent {
		fmt.Fprintf(r.errOut, "no daemon answers on this machine, so these are only the chats of the launches here, as each launch left them. Start it with: %s daemon start\n", r.programOrSubrouter())
	}
	if *jsonOutput {
		encoder := json.NewEncoder(r.out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(chats)
	}
	if len(chats) == 0 {
		fmt.Fprintln(r.out, "No chat with a turn in the last day is known. --all shows the older ones.")
		return nil
	}
	unlaunched, unread := false, []string(nil)
	for _, chat := range chats {
		seen, on := "now", ""
		if !chat.Active {
			seen = formatAgo(now.Sub(chat.Session.LastSeen))
		}
		if chat.ServedPeer != "" {
			on = " on " + chat.ServedPeer
		}
		if chat.Subagents > 0 {
			on += ", with " + counted(chat.Subagents, "subagent")
		}
		fmt.Fprintf(r.out, "%-6s  %-36s  %-8s  %s%s\n", chat.AgentType, chat.SessionID, seen, chat.Account, on)
		if words := chat.launchWords(now); words != "" {
			fmt.Fprintf(r.out, "        %s\n", words)
		}
		if words := spentWords(chat.Session.Accounts); words != "" {
			fmt.Fprintf(r.out, "        %s\n", words)
		}
		if unlaunched = unlaunched || chat.Launch == nil; len(chat.SpentUnread) > 0 {
			unread = chat.SpentUnread
		}
	}
	if len(unread) > 0 {
		fmt.Fprintf(r.out, "These figures are without what the chats took on %s, which did not say.\n", strings.Join(unread, " and "))
	}
	if unlaunched {
		fmt.Fprintf(r.out, "Folder, process, begin and end are known only of what %s started on this machine, and not of `claude -p`.\n", r.programOrSubrouter())
	}
	fmt.Fprintf(r.out, "Why one is there: %[1]s status <chat>. To go on with one: %[1]s claude proxy --resume <chat>, or %[1]s codex resume <chat>.\n", r.programOrSubrouter())
	return nil
}

// accountNames is the name of each account by its box, "" for the server itself, and its ID. One that is missing goes by its ID.
func (r srRunner) accountNames(ctx context.Context, server srServerConfig) map[[2]string]string {
	names := map[[2]string]string{}
	rows, _, _ := r.fetchServerUsageStatusesAt(ctx, server, usageStatusSnapshotRoute)
	for _, row := range rows {
		names[[2]string{"", row.ID}] = chatPlaceName(&row, row.ID, "")
	}
	if server.box == nil && server.TenantKey == "" {
		report, _, _ := fetchBudget(r, ctx)
		for _, entry := range report.Accounts {
			if entry.Pool != localPool {
				names[[2]string{entry.Pool, entry.ID}] = bareName(cmp.Or(entry.Label, entry.ID))
			}
		}
	}
	return names
}

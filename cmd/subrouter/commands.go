package main

import (
	"cmp"
	"context"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agentrun"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// command is one row of the table of commands. Whatever knows a command reads its row: the dispatch, the pages of help, Tab, "did
// you mean", the refusals, and the two gates before a command. A command without a row does not exist, and a new one needs its row
// and nothing else.
type command struct {
	words string // what it is called: "claude addr". It is shown so
	also  string // what else runs it, not shown: "ls|status" in the place of its last word, or several words in full
	args  string // what stands after the words. Tab offers names where it says <account>, <email>, <box> or a|b
	about string // what it does, in one line
	more  string // the rest of its own page. A line that begins with a dash is an option, which Tab offers too

	marks marks

	run  action // on this machine. Without one the command prints its page
	box  atBox  // where the environment names a box. Without one it runs here
	team action // where cmux.com keeps the credentials. Without one cloud.json is not read first, so the command runs while that file is broken too

	store func() accounts.CodexStore // the accounts that it works on, when they are not simply the pool's

	gone string // the command is no more, and this is what there is now
}

// action does a command. args is what stands after the command's words.
type action = func(r srRunner, ctx context.Context, args []string) error

type atBox = func(r srRunner, ctx context.Context, server srServerConfig, args []string) error

type marks uint16

const (
	daily     marks = 1 << iota // on the first page of help
	loggedOut                   // may run in a shell whose macOS login has ended: it only prints, or leaves the work to a daemon over loopback or pinned TLS
	launch                      // starts an agent, and what follows its words is the agent's
	either                      // the provider may stand before the verb and behind it. A row without a provider is Codex's
	needsBox                    // does nothing without another box, so it is shown once this machine knows one
	hidden                      // no page, Tab or suggestion shows it
	quiet                       // leaves the process its own log, and opens none in the state folder
	daemonLog                   // what it says to standard error is the daemon's log, with its level and its cap
	ownFlags                    // the options are the many of its own flag set, which prints them
)

func (c *command) is(m marks) bool { return c != nil && c.marks&m != 0 }

// providerNames is what each provider may be called in a command.
var providerNames = map[string][]string{
	"codex": {"codex", "openai", "chatgpt"}, "claude": {"claude", "anthropic"}, "kimi": {"kimi", "moonshot"}, "grok": {"grok", "xai"},
}

type section struct {
	title string
	rows  []command
}

// table is every command. init fills it, since the commands themselves read it.
//
// A command or an option that came with upstream's sr is not taken away because nobody here uses it. The owner, 2026-12-29: "if
// enroll-isolated and proxy-scope came with sr then I'm fine keeping them. other people have different setups".
var table []section

func init() {
	table = []section{{"Accounts and what they have left", []command{
		// It asks nothing. 2026-12-31, the owner: "when I type sr I don't like it forcing me onto the 'switch to this account'".
		{words: "", about: "Show every account, as sr status does", marks: daily | loggedOut,
			run: func(r srRunner, ctx context.Context, _ []string) error { return r.status(ctx, srStatusOptions{}) }, team: teamPage},
		{words: "status", args: "[<account>|<chat>]", about: "Show every account, or one account or chat", marks: daily | loggedOut | either,
			more: `--json   print it as JSON
--why    every account in the router's order, and why it takes new chats or not
--chat   the chat that runs this command: its account, since when, and why

sr <email> is the same as sr status <email>.`,
			run: func(r srRunner, ctx context.Context, args []string) error {
				opts, err := r.parseStatusArgs(args)
				if err != nil {
					return err
				}
				return r.status(ctx, opts)
			}, team: teamStatus},
		{words: "@", args: "<email>", marks: hidden | loggedOut,
			run: func(r srRunner, ctx context.Context, args []string) error { return r.statusOne(ctx, args[0], false) },
			box: func(r srRunner, ctx context.Context, server srServerConfig, args []string) error {
				return r.statusOneRemote(ctx, server, args[0])
			}},
		{words: "plot", about: "Chart what each provider's week spends against what it will lose", marks: daily | loggedOut,
			more: `--json   what is spent an hour, what would have to be, and what is lost, without the chart`, run: srRunner.plot},
		{words: "stats", args: "[<account>]", about: "What each account gave, what was used and lost and why, and its price at the API", marks: daily | loggedOut,
			more: `--weeks N   how many weeks to look back (12)
--json      print the figures as JSON`, run: srRunner.stats},
		{words: "sessions", also: "whoami", about: "List the chats of the last day, each with its account, its folder, and whether it runs, ended or crashed", marks: daily,
			more: `--all    chats without a turn in the last day too
--json   print it as JSON

What a chat took is counted by the daemon, with its subagents: input from the cache too, and dollars by the API's list prices. A plan bills none of them.`, run: srRunner.sessions},
		{words: "errors", also: "error", args: "[claude|codex]", about: "What the providers refused lately, and what every account had left then", marks: daily,
			more: `--provider NAME   claude or codex alone
--account ID      one account alone
--since 1h        how far back
--limit N         how many (30)
--json            print it as JSON`, run: srRunner.upstreamErrors},
		{words: "recover", args: "[list|show|prompt]", about: "Find interrupted Claude chats of this machine and what they were at",
			more: `--session ID   the chat, for show and prompt
--task ID      one of its tasks, for prompt
--query TEXT   only chats with this text
--limit N      how many (25)
--json         print it as JSON`,
			run: func(r srRunner, _ context.Context, args []string) error { return runRecoveryCommand(args, r.out) }},
	}}, {"Agents on the pool", []command{
		{words: "claude", args: "[<name>] [<claude's own words>...]", about: "Start Claude Code on the pool", marks: daily | launch,
			more: `With a name Claude Code has the folder and the settings of that login, and its chats and their subagents begin on that account
for as long as it takes chats. Once it has run out they go on in the pool like any chat, and stay where they went. The account may
be one of a box: then the folder is that of sr claude. To have one account and no other: sr claude proxy --account <name>

--unix-socket[=PATH]   go through the daemon's own socket (~/.subrouter/claude.sock) as Claude Code does without a proxy. It must come first
--retry-max-wait D     while Anthropic is overloaded a turn waits at its account for so long, 20m for example, and is tried again
--retry-interval D     the pause between its tries, 15s without it

Claude's status line shows the account that serves the chat and its limits. SUBROUTER_CLAUDE_STATUSLINE=0 turns that off.`,
			run: srRunner.claude},
		{words: "claude proxy", args: "[<claude's own words>...]", about: "Start Claude Code on the pool, in a folder of its own and no login's", marks: launch,
			more: `--account [ACCOUNT]       only this account, with no other when it is spent. Without a name it asks which
--resume ID               go on with a chat, on the account that served it last while its cache is warm
--retry-max-wait D        with --retry-interval D, how a turn waits while Anthropic is overloaded, as for sr claude
--sr-expect-scope SCOPE   only when the pool is still the one that sr claude proxy-scope printed. It must come last, before --

These stand before Claude's own words. What follows -- is Claude's as it is.`,
			run: says("proxy", srRunner.claude)},
		{words: "claude run", args: "[<name>] [<claude's own words>...]", about: "Start Claude Code as sr claude does, also on an account whose name is a command of sr claude", marks: launch, run: says("run", srRunner.claude)},
		{words: "claude proxy-scope", about: "Print which pool sr claude proxy would use, as one opaque word", run: says("proxy-scope", srRunner.claude)},
		{words: "codex", args: "[<codex's own words>...]", about: "Start Codex on the pool", marks: daily | launch,
			more: `--account [ACCOUNT]   only this account, with no other when it is spent. Without a name it asks which
--retry-max-wait D    while OpenAI has no room for the model a turn waits at its account for so long, 10m for example, and is tried again
--retry-interval D    the pause between its tries, 9s without it
--persist-capacity    the same with a try each second, for 4m

sr codex login and sr codex logout are Codex's own, on your ~/.codex, and never touch the pool. sr codex -- TEXT sends
as a prompt what would be read as a command.`,
			run: func(r srRunner, _ context.Context, args []string) error {
				return codexLauncher(r.programOrSubrouter(), args)
			}},
		{words: "agent", args: "claude|codex|gemini|resume|wait|stop|list", about: "Start another agent and print its answer as JSON", marks: daily,
			more: agentHelp, run: func(r srRunner, _ context.Context, args []string) error { return r.agent(args) }},
		{words: "gemini", args: "[<agy's own words>...]", about: "Start Google's Antigravity CLI on the Google account that the router would choose", marks: launch,
			more: `A conversation goes on where it lies: --conversation ID and --continue find its account. Exit status 75: every account is used up,
and the error says until when the first is. Without another account (sr google add) it is sr agy, and so it is with a command of
agy's, such as sr gemini models.`, run: srRunner.gemini},
		{words: "agy", also: "antigravity", args: "[<agy's own words>...]", about: "Start Google's Antigravity CLI on its own login, past the pool", marks: launch,
			more: `It is Google's program as it is. Sign in with sr agy login, once. Google allows that login in this program alone, so the pool never
has it. sr status shows what is left of its limits. An API key for Gemini is for the pool: sr add-key --provider gemini`, run: agyItself},
		{words: "image", args: "<words>... [-o <file>.png|jpg]", about: "Have Google's Antigravity CLI make a picture of these words, on one of your Google accounts",
			more: `-o FILE   where it goes, as the kind that its name says. Without it: into this folder, with a name made of the words

It takes about half a minute and counts on the same limits of Google's as sr gemini. Exit status 75: they are used up, and the error
says until when. Google may keep what it is sent.`, run: srRunner.image},
		{words: "kimi", args: "[<kimi's own words>...]", about: "Start Kimi Code on the pool. Plain kimi stays direct", marks: launch,
			more: pinnedHelp + `

It answers one prompt, -p TEXT, also in an old session: --session ID, --resume ID or --continue. A chat by hand stays with plain
kimi, since Kimi can't be kept from its slash commands, and so do its login, update, ACP, web and server modes. New sessions,
and --continue, stay on one account for each folder, and a session by its ID in every folder.`, run: srRunner.launchKimiProxy},
		{words: "kimi proxy", args: "[<kimi's own words>...]", about: "The same as sr kimi", marks: launch, run: srRunner.launchKimiProxy},
		{words: "qwen", args: "[<qwen's own words>...]", about: "Start Qwen Code on the pool. Plain qwen stays direct", marks: launch,
			more: pinnedHelp + `

Qwen runs in its bare mode, so your saved settings, extensions, skills and MCP servers are not loaded. Its sessions stay where they
are, and new ones stay on one account for each folder. Use plain qwen to resume or continue a session, and for its serve, ACP,
review, channel-service and container modes: each can bring back a way past the pool.`, run: srRunner.launchQwenProxy},
		{words: "qwen proxy", args: "[<qwen's own words>...]", about: "The same as sr qwen", marks: launch, run: srRunner.launchQwenProxy},
		{words: "oai", also: "openai", about: "Codex on OpenAI API keys"},
		{words: "oai codex", args: "[<codex's own words>...]", about: "Start Codex on the daemon's OpenAI API keys", marks: launch,
			more: "It never goes on at Azure or on a subscription. The keys stand in SUBROUTER_AZURE_CODEX_CONFIG_FILE of the daemon.",
			run:  func(_ srRunner, ctx context.Context, args []string) error { return providerCodex(ctx, args, "openai") }},
		{words: "claude-aws", args: "[<claude's own words>...]", about: "Start Claude Code on AWS Bedrock, with the daemon's AWS login", marks: launch,
			more: `--model NAME   fable, opus, sonnet, haiku or an ID of Bedrock's. It comes first`, run: srRunner.claudeAWS},
		{words: "claude-direct", args: "[<claude's own words>...]", about: "Start Claude Code on your own login, past the pool", marks: launch, run: srRunner.claudeDirect},
		{words: "naked", also: "direct", args: "[<agent>] [<its own words>...]", about: "Start any agent without subrouter's settings", marks: launch,
			run: func(_ srRunner, _ context.Context, args []string) error { return naked(args) }},
	}}, {"Accounts in and out", []command{
		{words: "add", args: "[<provider>]", about: "Add an account. Without a provider it asks for one", run: srRunner.addProvider, box: srRunner.addToServer, team: teamAdd("")},
		{words: "claude add", args: "<account>", about: "Add a Claude account by a token that is good for a year", marks: daily | either,
			more: `--token TOKEN|-   take a token that is there already, or read it from standard input
--setup-token     make one, which is what happens anyway
--oauth           the browser login of sr claude addr
--new             the name is a new account: do not ask whether another one was meant

With SUBROUTER_SERVER=<box> the token is copied there too.`,
			run: says("add", srRunner.claude), box: srRunner.addClaudeToServer, team: teamAdd("claude")},
		{words: "claude addr", args: "[<account>]", about: "Add a Claude account by a browser login that renews itself, or sign one in again", marks: daily | either,
			more: `--new   the name is a new account: do not ask whether another one was meant

Without a name it is called by its email. The login stays on this machine, since one that two places hold ends when the first
of them renews it. When exactly one box has an account of that name, it moves there.`,
			run: says("addr", srRunner.claude)},
		{words: "claude login", args: "[<account>]", about: "The same as sr claude addr", more: `--new   as for sr claude addr`, run: says("login", srRunner.claude)},
		{words: "codex add", also: "addr", args: "[<email>]", about: "Add a Codex account by a browser login of its own", marks: daily | either,
			more: `--device-auth   sign in with a code, on another device
--email EMAIL   the same as the email alone: who has to sign in

Your own ~/.codex is not touched. With SUBROUTER_CODEX_SERVER=<box> the account is added there.`,
			run: srRunner.addCodex, box: srRunner.addCodexToServer, team: teamAdd("codex")},
		{words: "kimi add", also: "login", args: "<label>", about: "Add a Kimi subscription", marks: either,
			run: says("login", srRunner.kimiCommand), box: saysAt("login", srRunner.kimiRemote), team: noTeamKimi},
		{words: "grok add", about: "Add a Grok subscription", marks: either,
			run:  func(r srRunner, ctx context.Context, _ []string) error { return r.grokSignIn(ctx) },
			box:  notAtABox("add", "self-hosted Grok subscription import is not available yet; run 'sr add grok' on this machine"),
			team: teamAdd("grok")},
		{words: "google", about: "Your Google accounts, each signed in to Google's own program"},
		{words: "google add", args: "[<name>]", about: "Add a Google account, or sign one in again: sr gemini, sr agent gemini and sr image then choose between them", marks: either,
			more: `--yes   do not ask

Google's own program signs it in, in a folder of its own (~/.gemini/antigravity-cli-<name>), and alone has the login. The login that it
has already is the first account, called agy. Settings, keys, skills, themes and MCP servers are those of agy everywhere.`, run: srRunner.googleAdd},
		{words: "google remove", also: "rm", args: "<name>", about: "Remove a Google account that sr google add has added. Its conversations stay", marks: either, run: srRunner.googleRemove},
		{words: "google resume", about: "Have the Google accounts go on that stand still since Google closed one of them", run: srRunner.googleResume},
		{words: "add-key", also: "add-api-key", about: "Add an API key. It asks for a label and the key",
			more: "--provider NAME   whose key it is (codex): " + proxy.APIKeyProviderList() + `
--new             the name is a provider that you have declared yourself: do not ask whether another one was meant`,
			run: srRunner.addKey, box: srRunner.addKeyToServer, team: teamAddKey},
		{words: "try-key", args: "<provider> [<model>]", about: "Ask one short question on an API key, to see that it works. It costs a fraction of a cent",
			more: `It goes through the daemon as a program's turn does, and says what the provider answered, the tokens and their list price.
Each question on a key costs money, this one too. For gemini a model need not be named.`, run: srRunner.tryKey},
		{words: "qwen login", args: "<account>", about: "Sign in at Alibaba, so that the daemon sees the quota of a Qwen Token Plan",
			more: `--console-account NAME   the email or label that sr status shows for the sign-in

The account itself is a key: sr add-key --provider qwen-token.`,
			run: says("login", srRunner.qwen), box: saysAt("login", srRunner.qwenRemote), team: says("login", srRunner.cloudQwen)},
		{words: "qwen label", args: "<account> <label>", about: "Say what sr status calls that sign-in",
			run: says("label", srRunner.qwen), box: saysAt("label", srRunner.qwenRemote), team: says("label", srRunner.cloudQwen)},

		{words: "claude list", also: "ls|status", about: "List the Claude logins of this machine", marks: either, run: says("list", srRunner.claude)},
		{words: "list", also: "ls", about: "List the Codex accounts and the API keys", marks: loggedOut | either,
			more: `--ids   with the exact ID of each`,
			run:  func(r srRunner, _ context.Context, args []string) error { return r.list(args) }, box: srRunner.listServerAccounts, team: teamList},
		{words: "kimi list", also: "ls", about: "List the Kimi subscriptions", run: says("list", srRunner.kimiCommand), box: saysAt("list", srRunner.kimiRemote), team: noTeamKimi},
		{words: "claude remove", also: "rm", args: "<account>", about: "Remove a Claude login from this machine", marks: daily | either,
			more: `--server BOX   remove it from that box instead`, run: says("remove", srRunner.claude), box: srRunner.removeClaudeAt},
		{words: "codex remove", also: "rm", args: "<account>", about: "Remove a Codex account or an API key", marks: daily | either,
			run: removal(true), box: srRunner.removeFromServer, team: says("remove", srRunner.cloudAccount)},
		{words: "remove", also: "rm", args: "<email>", about: "Remove a Codex account, an API key or the Grok subscription",
			run: removal(false), box: srRunner.removeFromServer, team: says("remove", srRunner.cloudAccount)},
		{words: "kimi remove", also: "rm", args: "<label>", about: "Remove a Kimi subscription",
			run: says("remove", srRunner.kimiCommand), box: saysAt("remove", srRunner.kimiRemote), team: noTeamKimi},
		{words: "claude rename", args: "<account> <new>", about: "Give a Claude login of this machine another name", run: says("rename", srRunner.claude)},
		{words: "claude move", args: "<account> [<box>]", about: "Move a Claude login to a box: it is sent, tried there, then removed here", marks: needsBox,
			more: `--cancel   keep a login here whose move did not finish
--force    with --cancel, also when the box is gone

Without a box it is the only one there is. A move that was cut short leaves the login marked, and neither side uses it: the
same command again finishes it.`,
			run: says("move", srRunner.claude)},
		{words: "claude push", also: "upload", args: "[<account>] [<box>]", about: "Copy a token that is good for a year to a box. Any other login moves", marks: needsBox,
			more: `--copy   only copy, so refuse a login that would have to move

Without an account it is the only one there is. With several it asks which,
and without a terminal it sends none.`, run: says("push", srRunner.claude)},
		{words: "trace", args: "<email>", about: "Show when and why a Codex login was renewed", marks: loggedOut | either,
			run: srRunner.trace, box: notAtABox("trace", notYet)},
		{words: "breadcrumbs", also: "why", args: "<email>", marks: hidden | loggedOut, run: srRunner.trace, box: notAtABox("trace", notYet)},
	}}, {"Which account comes next", []command{
		{words: "claude reset", args: "<account>", about: "Use a Claude account's saved reset now", marks: daily | loggedOut | either,
			more: `--server BOX   the one that this box has, where two have the name
--yes          do not ask
--expiring     only a reset that ends within a day

It asks first when more than 10% of the week is left, or the week rolls within a day.`,
			run: says("reset", srRunner.claude)},
		{words: "codex reset", args: "<account>", about: "Use a Codex account's saved reset now", marks: daily | loggedOut | either,
			more: `--server BOX   the one that this box has, where two have the name
--yes          do not ask
--expiring     only a reset that ends within a day

It asks first when more than 10% of the week is left, or the week rolls within a day.`,
			run: srRunner.codexReset},
		{words: "reset", args: "[<email>]", about: "List every saved reset and when it ends, or use one of a Codex account whose week is spent", marks: loggedOut,
			more: `--best         the one account whose week is spent and would come back last, without asking
--all          each account whose week is spent and that has one. It asks first
--yes          with --all, do not ask
--gto          by how long a wait each saves, the longest first
-n N           with --gto, how many (1)
--min-wait D   leave out accounts whose week comes back by itself within this time: 1d, 12h
--candidates   only show who would come into question
--list         only show every saved reset and when it ends, as sr reset alone does
--local        this machine's accounts, also when the environment names a box`,
			run: func(r srRunner, ctx context.Context, args []string) error { return r.reset(ctx, args, localDaemon()) },
			box: func(r srRunner, ctx context.Context, server srServerConfig, args []string) error {
				return r.reset(ctx, args, server)
			}, team: teamChooses},
		{words: "claude first", args: "[<account>]", about: "Send new Claude chats to this account before all others", marks: daily | loggedOut, more: firstHelp, run: says("first", srRunner.claude)},
		{words: "codex first", args: "[<account>]", about: "Send new Codex chats to this account before all others", marks: daily | loggedOut, more: firstHelp, run: srRunner.codexFirst},
		{words: "claude switch", also: "use", args: "[<account>]", about: "Choose the active Claude login, whose folder sr claude run takes", marks: either, run: says("switch", srRunner.claude)},
		{words: "claude pick", about: "Choose the Claude login with the most left", marks: either, run: says("pick", srRunner.claude)},
		{words: "claude env", args: "[<account>]", about: "Print the CLAUDE_CONFIG_DIR of a Claude login", run: says("env", srRunner.claude)},
		{words: "switch", also: "use", args: "[<email>]", about: "Make a pool account your own Codex login (~/.codex)", marks: either,
			more: switchHelp, run: switches(srSwitchOptions{}), box: srRunner.switchAtServer, team: teamChooses},
		{words: "g", also: "gui|gui-switch|gui-use", args: "[<email>]", about: "The same as sr switch, and start Codex.app again",
			more: switchHelp, run: switches(srSwitchOptions{restartCodexGUI: true}), box: srRunner.switchAtServer, team: teamChooses},
		{words: "pick", about: "The same as sr switch, to the account that is recommended", marks: either,
			run: func(r srRunner, ctx context.Context, _ []string) error { return r.pick(ctx, srSwitchOptions{}) },
			box: func(r srRunner, ctx context.Context, server srServerConfig, _ []string) error {
				return r.pickRemoteAccount(ctx, server)
			}, team: teamChooses},
		{words: "import", about: "Store your own ~/.codex login as an account. The pool does not serve it", marks: either,
			run:  func(r srRunner, ctx context.Context, _ []string) error { return r.importActive(ctx) },
			box:  notAtABox("import", "copying a local refresh-token chain to a server is unsafe; use sr codex add <email>"),
			team: teamImport},
	}}, {"This machine", []command{
		{words: "setup", args: "[claude|codex]", about: "Do what this machine still needs, until Claude Code and Codex answer through Subrouter", marks: daily,
			store: accounts.DefaultCodexStoreForReadOnlyInspection, // it writes nothing before somebody agreed
			more: `It lists what is missing and does it after one Enter: the daemon in the background, a sign-in where a client has no account
yet, and one answer of Claude Code and of Codex through Subrouter, after which they go there by themselves
(~/.claude/settings.json, ~/.codex/config.toml). A client that you name is the only one that it is about. Run it again at
any time.

--plan            print the list and change nothing
--yes             agree to the list without a question; no browser is opened
--no-config       the daemon alone
--no-background   the daemon in this terminal, while it is open; the settings of Claude Code and Codex stay as they are
--no-install      put nothing in place: the daemon that is installed is started, if it does not answer
--no-login        sign in nowhere, and say with which command you do
--storage WHERE   where logins are kept: local or hosted`,
			run: srRunner.setup},
		{words: "doctor", about: "Say what is wrong with logins, daemon and connections", marks: daily | loggedOut,
			run: func(r srRunner, ctx context.Context, _ []string) error { return runDoctor(ctx, r.store, r.out) }},
		{words: "config", about: "Show the settings and where each comes from", marks: daily | loggedOut, run: srRunner.config},
		{words: "config set", args: "<key> <value>", about: "Change a setting, in config.json", marks: loggedOut,
			more: `sr config set token --from <file|-> takes the token from a file or standard input.`, run: says("set", srRunner.config)},
		{words: "config unset", args: "<key>", about: "Take a change back", marks: loggedOut, run: says("unset", srRunner.config)},
		{words: "update", args: "[latest|main|previous|<version>|<commit>|<file>]", about: "Put another build in the place of the one that serves, with no answer cut", marks: daily | loggedOut,
			more: `--check                  only say which build is installed, which one serves and which there is
--everywhere             do it on the boxes and here: on the first box, then on a few, then on the rest. It stops where one fails
--on <ssh destination>   do it on that machine alone
--version VERSION        the same as the version alone
--yes                    with --everywhere: go on without the machines that can't be reached, and ask nobody
--auto                   have each release come by itself from now on

sr update --auto looks for a release now, and then once a day through launchd or systemd. It never takes a trial release or a commit,
never goes back, and never tries one again that was no good here. --check says that it is on, and sr update --auto off ends it.
On a server both need sudo.
Without a word it is the newest release: v0.4.0 names one. main is the newest commit whose tests are green, as GitHub built it, and
a commit that is named is taken whatever its tests say. ./subrouter is a file from here, for one machine.
previous is the build before. sr update previous --name says which one that is, and sr update previous <name> goes back to that one
and to no other, however often it is typed.
A build that does not come up, has lost an account or does not serve its clients in its first minutes changes nothing: the one before
serves again, and sr status says why. A command that was cut off can be given again, and goes on.`, run: srRunner.update},
		{words: "rollback", about: "The same as sr update previous",
			more: `--list         only say which build that is
--to VERSION   go back only if it is this one
--yes          taken for old scripts. Nothing is asked`, run: says("previous", srRunner.update)},
		{words: "daemon", about: "Say whether the daemon answers", marks: loggedOut, run: daemonStatus},
		{words: "daemon status", about: "The same as sr daemon", marks: loggedOut, run: daemonStatus},
		{words: "daemon start", also: "up|server start|server up", about: "Start the daemon", run: daemonDoes("start")},
		{words: "daemon stop", also: "down|server stop|server down", about: "Stop the daemon", run: daemonDoes("stop")},
		{words: "daemon restart", also: "server restart", about: "Stop the daemon and start it again", run: daemonDoes("restart")},
		{words: "daemon logs", also: "daemon logs -f|daemon logs --follow", about: "Follow the daemon's log", marks: loggedOut,
			run: func(r srRunner, ctx context.Context, _ []string) error { return daemonLogs(ctx, r.out, r.errOut) }},
		{words: "cleanup", about: "Take the daemon away. Without an option it only says what it would do",
			more: `Claude Code and Codex go their own way again first, with their settings as they were.

--yes            do it
--purge          every login, setting and record too
--service NAME   the service of a server that install-systemd --service gave this name, and with --purge its folder alone`,
			run: func(r srRunner, _ context.Context, args []string) error { return runCleanup(r.store, args, r.out) }},
		{words: "completion", args: "zsh|bash", about: "Print a script that makes Tab know these commands", marks: loggedOut,
			run: func(r srRunner, _ context.Context, args []string) error {
				return completionCommand(r.programOrSubrouter(), args, r.out)
			}},
		{words: "version", also: "--version|-version", about: "Print the version, the commit and when it was built", marks: loggedOut,
			run: func(r srRunner, _ context.Context, _ []string) error {
				printVersion(versionOut, r.programOrSubrouter())
				return nil
			}},
		{words: "help", also: "-h|-help|--help", args: "[all|<command>]", about: "Show the commands of every day, all of them, or one", marks: daily | loggedOut, run: srRunner.help},
	}}, {"Other machines", []command{
		{words: "box", also: "boxes|box list|box ls|server|servers|remote|remotes|remote -v", about: "Show the other machines that this one's daemon knows", marks: loggedOut,
			run: func(r srRunner, ctx context.Context, _ []string) error { return r.listBoxes(ctx) }},
		{words: "box add", args: "<box>", about: "Add a machine, or change what is known of it",
			more: `--address URL               where it is reached: https://host:port, its public address
--pin SHA256                the fingerprint of its certificate, which subrouter fingerprint prints there
--near ADDRESS              its address on Tailscale, which goes first while this machine is on the tailnet
--token-file FILE|-         its token for turns: subrouter token mint <this machine> --role peer, there. - is standard input
--admin-token-file FILE|-   its token for commands: the same with --role admin
--url URL                   the same as --address
--ssh DESTINATION           what ssh calls it, where that is not its name: sr update --everywhere goes there
--shares-clients            the tokens of its clients are good here too
--keep-tokens               with another address or pin: it is the same box, so the tokens stay
--tenant-key KEY|FILE|-     it is no box but somebody's shared server, where this key (srt_...) is yours. Only --address stands beside it

To keep a box in config.json and send it nothing, make its token "" there. sr writes nothing to the file until it has one again.`,
			run: srRunner.addBox},
		{words: "box status", args: "[<box>]", about: "Show the accounts of a box and what they have left. Without a name it is sr daemon", marks: loggedOut, run: srRunner.boxStatus},
		{words: "box remove", also: "rm", args: "<box>", about: "Forget a box: nothing is sent there any more", run: srRunner.removeBox},
		{words: "server use", also: "remote use", args: "<name|local>", about: "Work on a shared server where you have a tenant's key, and not on this machine's daemon",
			more: `sr codex, sr claude and the commands for accounts go there then, and no daemon has to run here. local ends that. First:
sr server add <name> --url <https://host> --tenant-key <srt_...|file|->`, run: srRunner.useSharedServer},
		{words: "host", also: "hosts", about: "Machines that you reach by ssh and that use the pool of this one or of its boxes"},
		{words: "host attach", also: "add", args: "<ssh-host>", about: "Have a machine use the pool: with the program, a token of its own and a relay, and no login",
			more: `--route ROUTE       direct: that machine reaches a box or this one itself. tunnel: through an ssh of this machine, while this one is
                    awake. auto, which is what happens anyway, takes direct where it can
--url URL           https://<address>:<port>, an address of a box or of this machine that it reaches. It may be given more than once
--version VERSION   auto, the build that runs here, or latest, main, a release, a commit of main or a file
--port N            where agents there find the relay: 31415, or the one that it has

A token is made on the box, over ssh, or here. It is good for chats alone and for 90 days, and the same command makes a new one.
A command that was cut off can be given again, and goes on.`, run: srRunner.attachHost},
		{words: "host status", also: "list|ls", args: "[<ssh-host>]", about: "Say of each such machine whether it reaches the pool", run: srRunner.hostStatus},
		{words: "host watch", about: "The same all the while, and in cmux beside each workspace on such a machine",
			more: `--interval D   how long between two looks (1m)
--once         look once and leave
--no-cmux      leave the workspaces of cmux as they are`, run: srRunner.hostWatch},
		{words: "host detach", also: "remove|rm", args: "<ssh-host>", about: "End its token, and take the relay and the program away again", run: srRunner.detachHost},
		{words: "server login", also: "add-account|add-auth", args: "<box> [<email>]", about: "The same as SUBROUTER_SERVER=<box> sr codex add", marks: hidden, run: srRunner.serverLogin},
	}}, {"What paid keys cost", []command{
		{words: "usage", args: "[<days>]", about: "What each OpenAI API key cost, by the admin keys", marks: either, run: srRunner.usage, box: srRunner.usageAtServer, team: teamPage},
		{words: "admin-keys", also: "list-admin-keys", about: "List the OpenAI admin keys",
			run: func(r srRunner, _ context.Context, _ []string) error { return r.listAdminKeys() }, box: notAtABox("admin-keys", notYet)},
		{words: "add-admin-key", about: "Add an OpenAI admin key (sk-admin-...)",
			run: func(r srRunner, ctx context.Context, _ []string) error { return r.addAdminKey(ctx) }, box: notAtABox("add-admin-key", notYet)},
		{words: "remove-admin-key", args: "<label>", about: "Remove an OpenAI admin key",
			run: func(r srRunner, _ context.Context, args []string) error {
				if len(args) != 1 {
					return r.usageError("remove-admin-key")
				}
				return r.removeAdminKey(args[0])
			}, box: notAtABox("remove-admin-key", notYet)},
		{words: "attach-project", args: "<label>", about: "Say which OpenAI project an API key belongs to",
			more: `--project-id ID   the project's ID or name. Without it, it asks`, run: srRunner.attachProject, box: notAtABox("attach-project", notYet)},
		{words: "key-credit", also: "key-credits|key-credit list|key-credit ls", about: "Show the free credit of each Claude API key: how much, until when, how fast", run: srRunner.keyCredit},
		{words: "key-credit set", args: "<label>", about: "Write down the free credit of a Claude API key",
			more: `--amount USD      how much it was
--expires DATE    when it ends, YYYY-MM-DD
--spent USD       what is spent of it`, run: says("set", srRunner.keyCredit)},
		{words: "az", also: "azure|az status", about: "Say whether Codex may go on at Azure when the pool is empty",
			more: "The daemon does that by itself, after the pool has spent its tries. The commands below force it, to prove the way without an outage.", run: func(r srRunner, ctx context.Context, _ []string) error { return r.azStatus(ctx) }},
		{words: "az test", also: "check", args: "[<model>]", about: "Send one request through Azure", run: srRunner.azTest},
		{words: "az cost", also: "spend", about: "What Codex on Azure cost", run: func(r srRunner, ctx context.Context, _ []string) error { return r.azCost(ctx) }},
		{words: "az codex", args: "[<codex's own words>...]", about: "Start Codex on Azure alone", marks: launch,
			run: func(_ srRunner, ctx context.Context, args []string) error { return providerCodex(ctx, args, "azure") }},
		{words: "spend", also: "cost", about: "What AWS Bedrock cost", run: func(r srRunner, ctx context.Context, _ []string) error { return r.spend(ctx) }},
	}}, {"Accounts that a team shares at cmux.com", []command{
		{words: "login", about: "Sign this machine in to cmux.com and choose a team",
			more: `--team TEAM        the team's ID or name
--no-browser       print the address, and open no browser
--base-url URL     another cmux.com
--hosted-url URL   another hosted Subrouter`, run: srRunner.cloudLogin},
		{words: "logout", about: "Sign this machine out of cmux.com", run: func(r srRunner, ctx context.Context, _ []string) error { return r.cloudLogout(ctx) }},
		{words: "storage", args: "[hosted|team|local|legacy]", about: "Show where credentials are kept, or change it",
			more: `hosted   at cmux.com, for the team
team     there too, and this machine sends the requests
local    on this machine alone
legacy   on this machine, and commands may go to a box

With hosted or team, SUBROUTER_CODEX_SERVER=local before a command keeps that one on this machine.`,
			run: func(r srRunner, _ context.Context, args []string) error { return r.cloudStorage(args) }},
		{words: "team", also: "team current", about: "Show the team that is chosen", run: srRunner.cloudTeam},
		{words: "team list", also: "ls", about: "List the teams", run: says("list", srRunner.cloudTeam)},
		{words: "team use", args: "<team>", about: "Choose a team", run: says("use", srRunner.cloudTeam)},
		{words: "account", also: "accounts|account list|account ls", about: "List the accounts that the team shares", run: srRunner.cloudAccount},
		{words: "account add", args: "codex|claude|openai-key|anthropic-key", about: "Add an account to the team's", run: says("add", srRunner.cloudAccount)},
		{words: "account import", also: "push|upload", about: "Copy accounts of this machine to the team's",
			more: `--only LABEL   this one
--all          all of them
--dry-run      only say which
--yes          with --all, do it`, run: says("import", srRunner.cloudAccount)},
		{words: "account repair", args: "<id>", about: "Sign a broken account of the team in again", more: `--device-auth   sign in with a code, on another device`, run: says("repair", srRunner.cloudAccount)},
		{words: "account remove", also: "rm", args: "<id>", about: "Remove an account from the team's", run: says("remove", srRunner.cloudAccount)},
	}}, {"Codex logins from before each had one of its own", []command{
		{words: "codex isolation-check", about: "Name each account that the daemon does not serve, and why", marks: loggedOut | quiet, store: accounts.DefaultCodexStoreForReadOnlyInspection,
			more: `--json                          print it as JSON
--retiring-state-dir PATH       compare with the state folder of a service that is to go
--allow-shared-active ACCOUNT   let this one pass. It may be given more than once`,
			run: func(r srRunner, _ context.Context, args []string) error { return r.checkCodexIsolation(args) }},
		{words: "codex migrate-isolation", about: "Sign each of these accounts in again, one login at a time", more: `--device-auth   sign in with a code, on another device`, run: srRunner.migrateCodexIsolation},
		{words: "codex attest-legacy", about: "Prove without a browser that old logins are nobody else's: renew each once",
			more: `--state-dir PATH   another state folder
--dry-run          only say which
--only ACCOUNT     this one. It may be given more than once`, run: srRunner.attestLegacyCodexCredentials},
		{words: "codex enroll-isolated", args: "--retiring-state-dir <path>", about: "Sign the accounts of a service that is to go in again, into this state folder",
			store: func() accounts.CodexStore { return rawCodexStoreForStateRoot(storepath.StateDir()) },
			more: `--retiring-state-dir PATH   the state folder of that service
--device-auth               sign in with a code, on another device
--only ACCOUNT              this one alone, to try it. It may be given more than once. Such a folder cannot go live`, run: srRunner.enrollCodexIsolation},
	}}, {"The service itself", []command{
		{words: "serve", about: "Run the daemon here", marks: quiet | daemonLog | ownFlags, more: serveHelp, run: plain(serve)},
		{words: "supervise", args: "--worker-bin <path> -- [<serve's options>...]", about: "Run the daemon, and change its build with no answer cut", marks: quiet | daemonLog | ownFlags, run: plain(supervise)},
		{words: "standby", about: "Stand in on Claude Code's socket while no daemon does, and send its turns to a box", marks: quiet | daemonLog | ownFlags, run: plain(standbyCommand)},
		{words: "relay", args: "--box <address> --token-file <file>", about: "All that a machine with no accounts needs: send each chat to the box that has its account", marks: quiet | ownFlags, run: plain(relayCommand)},
		{words: "install-daemon", about: "Put the daemon in the background as your own service: launchd, systemd or a scheduled task", marks: ownFlags, run: plain(installDaemon)},
		{words: "install-systemd", about: "Put the daemon on a Linux server, for other machines, as a service with a user of its own", marks: ownFlags, run: plain(installSystemd)},
		{words: "probe", about: "Ask whether a daemon answers, and say it by the exit status", marks: loggedOut | ownFlags, run: plain(probe)},
		{words: "fingerprint", about: "Print the fingerprint of this machine's certificate, for sr box add --pin", marks: loggedOut | ownFlags, run: plain(fingerprintCommand)},
		{words: "drain", about: "Take no new chats, until sr resume or the next start. On a box: sudo subrouter drain", marks: quiet, run: drains("drain")},
		{words: "resume", about: "Take new chats again", marks: quiet, run: drains("resume")},
		{words: "drain-status", about: "Say whether the daemon takes new chats, and what still runs", marks: quiet, run: drains("drain-status")},
		{words: "token", about: "Tokens for the clients and boxes that this daemon lets in"},
		{words: "token mint", args: "<name>", about: "Make a token. It is shown once",
			more: `--role ROLE       membership (turns only), peer (turns, and what each account has left), import (accounts in and out) or admin (commands)
--expires WHEN    90d, 36h or a date (90d)
--sessions PATH   the service's session file, whose folder holds the tokens`, run: tokens("mint")},
		{words: "token list", also: "ls", about: "List the tokens", more: `--sessions PATH   as for sr token mint`, run: tokens("list")},
		{words: "token revoke", args: "<name>", about: "End a token, from the next request on", more: `--sessions PATH   as for sr token mint`, run: tokens("revoke")},
		{words: "tenant", also: "tenants", about: "Pools apart from each other in one daemon, each with keys of its own", marks: loggedOut},
		{words: "tenant create", args: "<name>", about: "Make a pool apart, and show its first key", more: tenantHelp, run: srRunner.tenantCreate},
		{words: "tenant list", also: "ls", about: "List the pools", more: tenantHelp, run: srRunner.tenantList},
		{words: "tenant key create", also: "add|tenant keys create|tenant keys add", args: "<tenant>", about: "Make another key for a pool", more: tenantHelp, run: srRunner.tenantKeyCreate},
		{words: "tenant key revoke", also: "remove|rm|tenant keys revoke|tenant keys remove|tenant keys rm", args: "<tenant> <key>", about: "End a key, by its first letters", more: tenantHelp, run: srRunner.tenantKeyRevoke},
		{words: "transcripts", about: "Conversations that the daemon wrote down"},
		{words: "transcripts export", args: "[<file>...]", about: "Put conversations together again from what is stored", marks: ownFlags, run: plain(says1("export", runTranscriptsCommand))},
		{words: "transcripts verify", args: "[<file>...]", about: "Try whether each can be put together, and write nothing", marks: ownFlags, run: plain(says1("verify", runTranscriptsCommand))},
		{words: "transcripts recompress", about: "Pack the stored conversations more tightly", marks: ownFlags, run: plain(says1("recompress", runTranscriptsCommand))},
		{words: "subrouter accounts", about: "List the Codex accounts of this machine's store, one a line, for scripts", marks: loggedOut,
			run: func(srRunner, context.Context, []string) error { return listAccounts() }},

		{words: "cx", marks: hidden | launch | loggedOut, run: func(r srRunner, ctx context.Context, args []string) error { r.program = "sr"; return r.run(ctx, args) }},
		{words: completeCommand, marks: hidden | launch | loggedOut | quiet, run: func(_ srRunner, _ context.Context, args []string) error { runComplete(args, os.Stdout); return nil }},
		{words: sessionStatusLineCommand, marks: hidden | launch | loggedOut, run: func(r srRunner, _ context.Context, args []string) error {
			return runSessionStatusLine(r.program, args, os.Stdin, os.Stdout)
		}},
		{words: sessionNotifyCommand, marks: hidden | launch | loggedOut, run: plain(runSessionNotify)},
		{words: agentrun.HiddenCommand, marks: hidden | launch | loggedOut, run: func(r srRunner, _ context.Context, args []string) error { return runAgentStep(r.program, args) }},
		{words: agyCommand, marks: hidden | launch | loggedOut | quiet, run: func(_ srRunner, _ context.Context, args []string) error { askAgy(args); return nil }},
	}}, {"Words that are gone", []command{
		// Each is a command of upstream's, or was one here.
		{words: "server current", also: "server default|server clear-default|server unset|remote current|remote default",
			gone: "each chat finds its box by itself, and SUBROUTER_SERVER=<box> before a command does that one there. For a shared server: sr server use <name|local>"},
		{words: "server sync", also: "reconcile|diff", gone: "sr claude move or sr claude push <account> <box>, and SUBROUTER_SERVER=<box> sr codex add"},
		{words: "server install", gone: "subrouter install-systemd on that machine, and sr box add <box> here"},
		{words: "server rename", also: "server mv|remote rename|remote mv", gone: "sr box remove <box>, and sr box add <new>"},
		{words: "peer", also: "peers", gone: "sr box, and sr daemon for this machine's own"},
		{words: "shove", gone: "sr claude move <account> [<box>]"},
		{words: "rename", gone: "sr claude rename <account> <new>"},
		{words: "install-launchd", gone: "sr install-daemon, and sr config set listen <address> for one that others reach"},
		{words: "front", also: "listener-transfer", gone: "sr supervise, which holds the sockets, and sr relay on a machine without accounts"},
		{words: "chatgpt", also: "anthropic", gone: "sr codex and sr claude"},
	}}}
	for i := range table {
		for j := range table[i].rows {
			c := &table[i].rows[j]
			for _, words := range c.spellings() {
				if index[words] != nil {
					panic("two commands are called " + words)
				}
				index[words] = c
			}
		}
	}
}

const (
	pinnedHelp = `--account [ACCOUNT]   only this account, with no other when it is spent. Without a name it asks which. What follows -- is the agent's`
	firstHelp  = `--until WHEN   when that ends: roll (of its week), empty, a time (18:00, "2026-01-31 18:00") or a while (3h). roll is what it is without this
--off          take it back
--server BOX   the one that this box has, where two have the name
--json         print the account as JSON

Without a name it says what is on. Exit status 3: the account takes no chats now.`
	switchHelp = `--restart-codex-gui      start Codex.app again
--no-restart-codex-gui   leave it alone

If the pool was serving that login, it does no longer; an API key it goes on serving, and OpenCode and pi get it too, where they are
installed. They never get a login, since a refresh token works once. Without an email it asks which.`
	tenantHelp = `--server BOX   at that box, where it takes such commands. Without it, on this machine`
	serveHelp  = `A client says which chat a request belongs to with X-Subrouter-Session, which agent it is, when it is not Codex, with
X-Subrouter-Agent, who works there with X-Subrouter-User-Email, and forces an account with X-Subrouter-Account-ID. For sr codex
these are SUBROUTER_CODEX_USER_EMAIL and SUBROUTER_CODEX_ACCOUNT_ID.`

	notYet = "this command has no remote-safe implementation yet"
)

// index finds a row by each of the ways to type it.
var index = map[string]*command{}

// spellings is each way to type the command's words. A row of one word stands before the longer ones that begin with it.
func (c *command) spellings() []string {
	all := []string{c.words}
	for _, also := range strings.Split(c.also, "|") {
		if also != "" && !strings.Contains(also, " ") {
			also = c.words[:strings.LastIndex(c.words, " ")+1] + also
		}
		if also != "" {
			all = append(all, also)
		}
	}
	for _, words := range slices.Clone(all) {
		for _, turned := range c.turned(words) {
			first, last, _ := strings.Cut(turned, " ")
			all = append(all, turned)
			for _, name := range providerNames[last] {
				if name != last {
					all = append(all, first+" "+name)
				}
			}
		}
	}
	head, _, _ := strings.Cut(c.words, " ")
	noun := cmp.Or(index[head], c)
	for _, also := range strings.Split(noun.also, "|") { // boxes add, as box add
		for _, words := range slices.Clone(all) {
			rest, ok := strings.CutPrefix(words, head+" ")
			if words = also + " " + rest; ok && also != "" && !strings.Contains(also, " ") && !slices.Contains(all, words) {
				all = append(all, words)
			}
		}
	}
	return all
}

// turned is what else a mark of either makes of a command's words: the provider behind the verb, and before it where the row has
// none. No provider stands behind login: sr login signs in at cmux.com and takes no account.
func (c *command) turned(words string) []string {
	provider, verb, two := strings.Cut(words, " ")
	switch {
	case !c.is(either) || verb == "login":
		return nil
	case !two:
		return []string{"codex " + words, words + " codex"}
	}
	return []string{verb + " " + provider}
}

// These make an action of what a command does.

// says hands a function that does several commands the verb of this one.
func says(verb string, do action) action {
	return func(r srRunner, ctx context.Context, args []string) error {
		return do(r, ctx, append([]string{verb}, args...))
	}
}

func saysAt(verb string, do atBox) atBox {
	return func(r srRunner, ctx context.Context, server srServerConfig, args []string) error {
		return do(r, ctx, server, append([]string{verb}, args...))
	}
}

func says1(verb string, do func([]string) error) func([]string) error {
	return func(args []string) error { return do(append([]string{verb}, args...)) }
}

func plain(do func([]string) error) action {
	return func(_ srRunner, _ context.Context, args []string) error { return do(args) }
}

func notAtABox(word, why string) atBox {
	return func(r srRunner, _ context.Context, server srServerConfig, _ []string) error {
		return r.unsupportedRemoteCommand(word, server, why)
	}
}

func daemonStatus(r srRunner, ctx context.Context, _ []string) error {
	return runServerHealth(ctx, r.out)
}

func daemonDoes(what string) action {
	return func(r srRunner, ctx context.Context, _ []string) error {
		s, err := thisService()
		if err != nil {
			return err
		}
		return changeService(s, what, func() bool { return waitForHealth(ctx, localBaseURL(), autostartTimeout) }, r.out)
	}
}

func drains(verb string) action {
	return func(r srRunner, _ context.Context, _ []string) error {
		return drainCommand(r.programOrSubrouter(), verb, os.Stdout, os.Stderr)
	}
}

func tokens(verb string) action {
	return func(_ srRunner, _ context.Context, args []string) error {
		return tokenCommand(append([]string{verb}, args...), os.Stdout, os.Stderr, time.Now)
	}
}

func switches(how srSwitchOptions) action {
	return func(r srRunner, ctx context.Context, args []string) error {
		selector, opts, err := parseSRSwitchArgs(args, how)
		if err != nil {
			return err
		}
		if selector == "" {
			return r.defaultInteractive(ctx, opts)
		}
		return r.switchAccount(ctx, selector, opts)
	}
}

func removal(codexSaid bool) action {
	return func(r srRunner, ctx context.Context, args []string) error {
		name, err := r.removeTarget(args)
		if err != nil {
			return err
		}
		return r.remove(ctx, name, codexSaid)
	}
}

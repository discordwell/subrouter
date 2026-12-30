# Running and updating

Subrouter is one program that runs in the background. The page begins with installing it and ends with taking it off again.

## Install

| | Mac | Linux, for yourself | Linux, as a server |
|---|---|---|---|
| Command | `sr setup` | `sr setup` | `sudo sr install-systemd` |
| Runs as | a LaunchAgent, from your login on | a systemd service of yours, from your login on | a systemd service with a user of its own, from the start of the machine |
| Program | `~/bin` | `~/.local/bin` | `/usr/local/bin` |
| Folder | `~/.subrouter` | `~/.subrouter` | `/var/lib/subrouter` |
| Log | `~/Library/Logs/subrouter.err.log` | `journalctl --user -u subrouter` | `journalctl -u subrouter` |

`sr daemon logs` follows the log on each of them.

**The install line** checks the download against the release's `SHA256SUMS` and starts nothing. For a server write `| sudo sh` at its end, so that root finds the program. `SUBROUTER_VERSION=0.3.0` before the `sh` takes a certain release, and `SUBROUTER_INSTALL_DIR` another folder. With `SUBROUTER_VERSION_FILE=<file>` it writes the version into that file. An `sr` or `cx` of another program stays where it is.

**`sr setup`** looks at the machine, lists what is missing, and does it after one Enter. It can be stopped anywhere and typed again.

| You want | Type |
|---|---|
| To see the list and change nothing | `sr setup --plan` |
| No question, for a script. It opens no browser, so it leaves out a client that has no account yet | `sr setup --yes` |
| The daemon, and Claude Code and Codex as they are | `sr setup --no-config` |
| The daemon in this terminal, for as long as it is open | `sr setup --no-background` |
| One client alone | `sr setup claude`, `sr setup codex` |

On Linux the daemon stays after you log out, where the system allows it. If not, setup prints the command for that. A machine without systemd runs the daemon in the terminal, or you start `subrouter serve` yourself.

What you add to the service yourself stays at the next `sr setup` and at an update: a proxy, a higher limit, more words for `serve`.

The daemon listens on `127.0.0.1:31415`, so only this machine reaches it. Any user of the machine can give it commands, and use the pool unless there is a [token](#settings). Do not run it on a machine that you share with people whom you don't trust.

A server for other machines, or two of them on one machine: [A server](production.md). In a container: [`deploy/docker`](../deploy/docker/README.md).

**From source.** You need Go 1.26, and on a Mac the Xcode command-line tools:

```bash
git clone https://github.com/discordwell/subrouter.git && cd subrouter
make build                                                    # on a Mac: builds and signs
CGO_ENABLED=0 go build -o bin/subrouter ./cmd/subrouter       # on Linux
./bin/subrouter setup
```

The packages called `subrouter` on npm and PyPI are not from here. They are upstream's.

**Windows and BSD.** There are builds, and for Windows `sr setup` puts the daemon into a scheduled task. Nobody has shown that they run.

### Tab completion

`sr completion zsh` and `sr completion bash` print a script that makes Tab know the commands and the names of your accounts. For zsh, the shell of a Mac:

```bash
mkdir -p ~/.zfunc
sr completion zsh > ~/.zfunc/_sr
```

Then add these lines at the end of `~/.zshrc`, and open a new window. The last one is needed because zsh knows another program called `sr`.

```bash
fpath=(~/.zfunc $fpath)
autoload -Uz compinit && compinit
compdef _sr sr
```

For bash, save the script with `sr completion bash > ~/.sr-completion.bash` and add `source ~/.sr-completion.bash` to `~/.bashrc`, or on a Mac to `~/.bash_profile`.

## Update

```bash
sr update               # the newest release
sr update previous      # back to the one before. sr rollback is the same
sr update --check       # what is installed, what runs and what there is
sr update --everywhere  # your boxes and this machine
```

No answer is cut, and a build that is no good is taken back by itself. [Updates](upgrades.md) has everything else about it: coming from upstream or from an older build, what is looked at, and the way back.

`sr daemon restart` does cut agents: the daemon is away for a moment. You hardly need it.

### Each release by itself

`sr update --auto` has each release come without you, from now on. On a server it is `sudo sr update --auto`. launchd or systemd looks once a day whether there is one, and brings it as `sr update` does: no answer is cut, and one that is no good is taken back. It never takes a trial release or a commit of `main`, never goes back to an older one, and waits while another build is on trial. A release that was no good here, or that you went back from, does not come again by itself.

`sr update --check` says that it is on, and when it looks next. `sr status` speaks of it only when something went wrong. `sr update --auto off` ends it, and so does `sr cleanup`. A build from source stays until you go to a release yourself. On a Mac the log is `~/.subrouter/logs/auto-update.log`, and on Linux `journalctl -u subrouter-update`, with `--user` for your own.

## When something is away

A chat that moves loses its cache, and an error can end an agent's work. So Subrouter waits first.

| What happens | What Subrouter does |
|---|---|
| Your network is gone, or the provider does not answer (500, 502, 503, 504) | It holds the request and tries again after 1, 2, 4 and then up to 30 seconds, for 8 minutes. Then the agent gets an error that it tries again. On Codex's socket it holds nothing, and Codex tries again by itself |
| Name lookups fail | It uses the last address that worked, for up to a week |
| The provider is overloaded (529) | Two more tries on the same account, or none for a chat that is held to one. Then the agent gets the 529 and tries again. With `overload_wait` the turn waits here instead, for as long as you say |
| "Too many requests", for a moment | The chat keeps its account and waits for up to a minute |
| A limit is spent, or a login is refused | Another account answers, and the chat stays there |
| Claude refuses a request with a 403 that says nothing of the account | Another account answers this one request, and the chat keeps its own. If all here refuse, the next box is asked, and the chat goes there only if that one answers |
| All accounts are spent | The agent gets a 503 that says when the first one is back. No answer tells an agent to wait for longer than a minute, so it notices when there is room |

If the connection to the provider breaks before an answer begins, Subrouter sends the request again. In rare cases the provider has then run it twice. On the way to another of your machines it asks that machine first. An answer that breaks off in the middle reaches the agent as broken, and never as a whole one.

With Claude Code, set `CLAUDE_CODE_RETRY_WATCHDOG=1` if your machine sleeps or loses its network for long. Without it Claude Code gives up after some tries. [The front](design/front.md) has measured how long each agent gets by. [Codex in detail](codex.md) says what is different on its socket.

## See how it is

| Command | What it says |
|---|---|
| `sr status` | the accounts, and below them what only you can do |
| `sr sessions` | the chats of the last day, each with the account that serves it, its folder, whether it runs, and its tokens with what they would cost. `counted since` stands at a chat that is older than the counting. Folder and state are known for [the chats that `sr` remembers](clients.md#the-account-below-the-prompt) |
| `sr errors` | what the providers refused lately, and what every account had left then |
| `sr doctor` | whether requests can flow, what stands in the way, and whether the command and the daemon are of one build |
| `sr daemon`, `sr daemon logs` | whether it runs, and its log |
| `sr version` | which build this is |
| `sr help`, `sr help all`, `sr <command> --help` | the commands of every day, all of them, one with its options |

In the log, an `ERROR` line with `do=` says what you have to do, if anything. A `WARN` line says that something is worse than it should be and that the daemon copes.

`http://127.0.0.1:31415/_subrouter/pool` shows the accounts as a page in the browser. [Routes and headers](http.md) lists what a program can read.

`sr recover list` finds chats of Claude Code on this machine that were interrupted. `sr recover show --session <id>` says what one was at, and `sr recover prompt --session <id>` prints a brief to go on with. It only reads.

## Settings

All settings are in one file, `config.json` in the folder. `sr config` prints each with its value, and `sr config set <key> <value>` changes one. Most count in the running daemon within two seconds, also when you change the file by hand, and nobody is cut. The addresses, `public_admin`, the token, `tailscale_access`, the socket, `identity` and `claude_code_version` wait for the next start of the daemon, and it prints the command for one that cuts nobody. A key that is not known and a value that is wrong are named in `sr status`, and the last good value counts.

| Key | Without it | What it does |
|---|---|---|
| `listen` | `127.0.0.1:31415` | the address for this machine |
| `public_listen` | none | an address with TLS for [other machines](machines.md) |
| `public_admin` | `false` | whether commands are taken there from the internet |
| `token` | none | if it is set, programs on this machine have to send it too. `sr claude` and `sr codex` do. Plain `codex` cannot |
| `tailscale_access.users`, `tailscale_access.tags` | nobody | people or tags of your tailnet who may give commands |
| `claim_resets` | `false` | whether [saved resets](resets.md) are used by themselves. While it is not set, upstream's `--reset-credit-autospend spend` on the service has Codex's used, and Claude's not |
| `start_codex_weeks` | `false` | whether the daemon begins a Codex week that has not begun |
| `pay_when_plans_are_spent` | not set | `on` lets [what costs money by use](providers.md#a-paid-way-out) answer once no plan has room. Not set, that is so only where no machine has a plan of that provider. `extra_usage` is `on`, and lets the extra usage of a Claude plan serve too. `off` is never |
| `spare_scarce_models` | `auto` | whether other chats leave room for [Fable](accounts.md#fable-opus-and-haiku) |
| `chats_per_account`, `most_chats_per_account`, `turns_per_account` | 16, 64, 64 | how much one account takes at once ([How an account is chosen](accounts.md#how-many-chats-an-account-takes)) |
| `last_day` | 24 hours | the end of a week, when an account goes first and keeps nothing back |
| `chat_stays_warm` | 1 hour | how long after its last answer a chat stays on its account |
| `wait_for_boxes` | 1 minute | how long a chat without a place waits for boxes that do not answer |
| `claim_under`, `claim_before_expiry` | 1%, 1 hour | when a saved reset is used |
| `overload_wait`, `overload_pause` | none, 15 seconds | how long a Claude turn on this machine's accounts waits while Anthropic is overloaded, and how often it is tried. Not for a chat that is held to one account |
| `codex_moves_at_capacity`, and the `capacity_` numbers | `on` | what a Codex turn does while OpenAI [has no room](codex.md#when-openai-has-no-room) |
| `clients_choose_waits` | this machine's | whose word counts on [how long a turn waits](clients.md#wait-longer-for-room): `on`, everybody's, `off`, nobody's |
| `memory` | 60% on Linux, no limit on a Mac | how much memory the program may take, such as `2500MiB` |
| `accounts.<name>.keep` | 0 | the part of the week that you [keep for yourself](accounts.md#keep-a-part-for-yourself) |
| `accounts.<name>.pinned_only` | `false` | the account serves only chats that name it |
| `accounts.<name>.last` | `false` | new chats go there [only when no other account has room](accounts.md#an-account-that-goes-last). What is left of its week is lost when it rolls |
| `accounts.<name>.turns` | `turns_per_account` | the same number for one account |
| `claude_socket`, `identity` | none | for [Claude Code over a socket](clients.md#claude-code-over-a-socket) |
| `host_id` | none | the name under which this machine [renews its Codex logins](production.md#who-renews-a-codex-login) |
| `works_on`, `shared_servers` | none | [somebody's server](hosting.md#work-on-somebodys-server) where `sr` works in place of this machine |
| `codex_shared_daemon`, `codex_chatgpt_auth`, `bedrock_hour_cache` | none, none, `on` | details of `sr codex` away from this machine ([Codex](codex.md#what-sr-codex-does)), and of the cache at Bedrock |
| `status_line` | `sr claude proxy` alone | which chats of Claude Code have [their account below the prompt](clients.md#the-account-below-the-prompt): `on`, each that `sr claude` starts, `off`, none |
| `claude_code_version` | built in | the version that readings of Claude's limits and requests about saved resets name |
| `log_level` | `info` | `debug`, `info`, `warn` or `error` |

What a few [other providers](providers.md) and [hosting](hosting.md) need is not in the file, but in variables and in the start of the service.

## What it sends by itself

With your accounts only Claude Code and Codex themselves call a provider, but for this:

- **What is left.** The daemon reads the usage page and the saved resets of each account, or what a provider says of a key.
- **Logins.** It renews each one before it ends.
- **A question of one token** to a Claude model, about an account. It goes out every 15 minutes at most while the account waits for a limit. It goes out with each reading, so every two to ten minutes, where the usage page fails, names no limit for Fable or may not be read, as with a one-year token.
- **What you switched on:** it uses a saved reset (`claim_resets`), starts a Codex week with a tiny request (`start_codex_weeks`), or asks AWS for a higher quota (`--bedrock-autobump`).

To Anthropic its readings, its resets and that question carry the name of Claude Code, and to OpenAI its lists and uses of resets carry that of Codex. A week that it starts says `codex_exec`. A renewal carries the ID of the program that the login was made for. Every other reading names no program.

All of it but what goes to AWS and to Qwen's console stands word for word, with how often, in [this record](../internal/edge/testdata/what-the-daemon-asks-by-itself.tape). A test fails when anything is added.

## What lies in the folder

| File | What it holds |
|---|---|
| `config.json`, `access-tokens.json` | settings, and the tokens for other machines |
| `codex/accounts/`, `codex/claude/` | [the logins](logins.md) |
| `sessions.json` | which account each chat is on |
| `usage-history.jsonl` | the readings of your limits, 35 days |
| `token-usage.jsonl` | tokens by hour, account and model, 30 days |
| `account-ledger.jsonl` | what each account gave and what was used, for ever. `sr stats` reads it |
| `error-events.jsonl` | what the providers refused, for `sr errors` |
| `codex-capacity-events.jsonl` | when OpenAI had no room, and what became of the request, 16 MB at most |
| `claude-credential-deaths.jsonl` | which Claude login ended, and when |

The daemon stores no prompt and no answer there, unless you turn on [saved chats](transcripts.md) or start agents with `sr agent`, which keeps their answers under `agents/`. Claude Code itself keeps what you type in the folder in which it runs, and for `sr claude` that lies there too. A box keeps the last long requests in memory for up to an hour, in no file and no log, so that a chat that pauses need not be sent again.

## When it does not work

| You see | What it is |
|---|---|
| `no accounts available` | No account for this kind of agent. Add one |
| `no non-exhausted ... accounts available` | All of them are spent. `sr status` says until when |
| `401 unauthorized` from plain `codex` or a client that you set up by hand | The daemon asks for a token. `sr config unset token` ends that |
| `not serving` beside a Codex account | [Its login is not the pool's own](logins.md#a-codex-account-that-does-not-serve) |
| `sr` says that no daemon is running | `sr daemon start` |
| A command answers `Did you mean ...` | Nothing ran. Type the right one |
| On a Mac: a login session that has ended | The terminal is older than your login. Open a new Terminal window |

## Take it off again

1. `sr cleanup` lists what it would do, and `sr cleanup --yes` does it. Claude Code and Codex get their settings back first and go on with logins of their own. What you changed in the files since then stays. Then the service goes. The logins of the pool stay.
2. `sr cleanup --purge --yes` deletes the folder too: every login, the settings and the records.
3. Delete `subrouter`, `subrouter.previous`, `sr` and `cx` from the folder of the program. On a Mac the logs are `~/Library/Logs/subrouter*`.

A login that you delete here still counts at the provider until it ends. You can end it in the settings of your account there. The tokens that a box gave this machine stay good until you revoke them there.

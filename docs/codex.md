# Codex in detail

[Claude Code and Codex](clients.md) says how to put Codex on the pool. This page is for whoever wants to know how that works, or needs a command for its accounts that is not in `sr help`.

## What `sr codex` does

`sr codex` gives Codex a provider of its own for that one start:

```toml
model_provider = "subrouter"
[model_providers.subrouter]
base_url = "http://127.0.0.1:<port>/<secret>/v1"   # leads to the daemon for as long as Codex runs
env_key = "SUBROUTER_CODEX_DUMMY_API_KEY"
wire_api = "responses"
supports_websockets = true
```

- It hands that over as `-c` flags, at every start. Codex runs in your own home, so sessions, settings, skills and plugins are the same.
- Where the pool is [somebody's server](hosting.md#work-on-somebodys-server) or cmux.com, `sr codex`, `sr codex resume` and `sr codex fork` use one background server of Codex, with a home of its own in `~/.subrouter/codex-home`. `sr config set codex_shared_daemon off` ends that. `codex_chatgpt_auth on` shows your own ChatGPT login to a server on this machine or on Tailscale, when the start names its account.
- It does not need your own Codex login. One that has ended stops nothing.
- Go on with a chat of the pool by `sr codex resume`, and not by `codex resume`, unless `sr setup` has sent plain Codex to the pool too.
- Do not set a dummy `OPENAI_API_KEY`.

It never changes the model that you ask for. The daemon takes `/v1/responses` and `/responses`, over HTTP and over a WebSocket, and also realtime sockets at `/v1/realtime`.

## Commands for the accounts

`sr list` can also be typed as `sr codex list`, and so can each of these but `sr g`. After `sr codex`, such a word is a command for the pool and never a prompt. Put `--` before it to send it to Codex: `sr codex -- list`. A word that is one letter off gets `Did you mean`, and nothing runs.

| Command | What it does |
|---|---|
| `sr codex add [<email>] [--device-auth]` | Signs one account in, in a folder of its own. With an email, a sign-in as anybody else is refused before anything is stored |
| `sr list [--ids]` | Lists the accounts and the keys. `(not serving)` marks one that the pool may not use |
| `sr codex remove <account>` | Removes one, by its whole name |
| `sr codex reset <account>` | Uses its saved reset ([Saved resets](resets.md)) |
| `sr codex first [<account>]` | Puts it before all others for a time ([How an account is chosen](accounts.md#say-it-yourself)) |
| `sr switch [<email>]`, `sr g`, `sr pick` | Make a pool account your own login in `~/.codex`. The pool no longer serves it, and the command says so. An API key goes on serving, and OpenCode and pi get it too, where they have a folder here and no OpenAI login of their own |
| `sr import` | Stores your own `~/.codex` login as a record. The pool does not serve it |
| `sr trace <email>` | Shows when and why its login was renewed |
| `sr codex login`, `sr codex logout` | Run Codex itself, on your own login |

With `SUBROUTER_CODEX_SERVER=<box>` before it, `add`, `list` and `remove` act on that [box](machines.md).

One email can have a personal and a team workspace. Add each with its own `sr codex add <email>`, and choose the workspace in the browser. `sr status` then names them `<email> (workspace <id>)`.

### Accounts from before each had a login of its own

A login that two programs hold ends for one of them ([why](logins.md#one-login-one-place)). So the pool serves a Codex account only when its login was made for the pool. `sr status` says `not serving` for any other, with the command that mends it.

| Command | What it does |
|---|---|
| `sr codex isolation-check [--json]` | Names each such account, with the reason, and changes nothing |
| `sr codex migrate-isolation [--device-auth]` | Signs each of them in again, one after the other |
| `sr codex attest-legacy [--only <account>]` | Proves without a browser that an old login is nobody else's: it renews each once, which ends every other copy. `--dry-run` says what it would do |
| `sr codex enroll-isolated --retiring-state-dir <path>` | Signs the accounts of another state folder in again into this one, so that the old service can go on beside the new one ([how](upgrades.md#keep-the-old-service-beside-the-new-one)) |

`--only` takes the email, the stored key, or `<email> (workspace <id>)`, as a whole name.

`sr codex isolation-check --allow-shared-active <account>`, or a list in `SUBROUTER_CODEX_ISOLATION_ALLOW_SHARED`, passes over an account that is known to share your own login. It changes only the result of the check. The pool does not serve such an account either way.

## When OpenAI has no room

"Selected model is at capacity" means that OpenAI has no room for one model just then. Subrouter tries again for you, as long as no part of the answer has reached Codex and you have not pinned the account:

- It asks the same account once more after a quarter to three quarters of a second. Then it tries up to three others (`capacity_accounts`), for about 10 seconds in all. With `sr config set codex_moves_at_capacity off` every turn waits on its own account instead.
- A chat of more than about 32,000 tokens (`capacity_keeps_over`) stays on its account, for its cache. It is asked again after growing pauses, up to every 9 seconds (`capacity_pause`), for up to 4 minutes (`capacity_wait`), or for about 10 seconds where an exit in another region is set up or Azure may be used.
- On a WebSocket the turn is sent again behind the open socket, for as long. A turn that names an earlier response is closed for a new start (code 1012), because OpenAI forgets that response when the turn fails.
- With `SUBROUTER_CODEX_EGRESS_PROXIES` in the daemon's environment, a list of HTTP CONNECT proxies in other regions with commas between them, the turn then goes out again through one of those, on the same account. [deploy/fly-egress](../deploy/fly-egress/README.md) sets such exits up.
- `sr codex --retry-max-wait 10m` has the turns of one start [wait longer](clients.md#wait-longer-for-room), each on its own account.
- An account that had no room comes after the others for a few minutes (`capacity_mark`). Its chats stay, unless it fails twice in a row. This never counts as a spent limit. `overload_retry_held` in `/_subrouter/health` says how many requests wait for room.

## "Too many requests" and limits on a WebSocket

- **A short 429** (`rate_limit_exceeded`) says that the account pauses, not that it is spent. The turn waits behind the open socket, for up to a minute, and the chat keeps its account and its cache. If the pause is longer and another account of the machine is free, that one turn is lent to it: the socket closes with 1013, Codex connects again, and the chat is back on its own account with the next turn after the pause. A new chat, or one that rested for an hour, has no cache to keep. It goes to a free account at once and stays there.
- **A usage limit** (`usage_limit_reached` and its kin) moves the chat. It counts as one too when OpenAI names it inside an answer that began well. The socket closes with 1013, and Codex goes on with another account, of this machine or of a box. Codex hears of the limit only when no account anywhere can take the chat, when you pinned the account, or when a part of the answer is on your screen already.
- **An account with credits of its own** goes on with them after its limit, once no plan of any machine has room. `sr status` says `on credits` then. The chat looks every five minutes whether a plan has room again, and goes back to it. A model with a limit of its own (Spark) takes no credits.

## Use saved resets of several accounts

`sr codex reset <account>` uses the reset of one account. `sr reset` is for several, and uses none unless you name an account, `--best`, `--all` or `--gto`:

| Command | What it does |
|---|---|
| `sr reset`, `sr reset --list` | Lists every saved reset, Claude's too, the first to end first |
| `sr reset <email>` | Uses one of an account whose week is spent |
| `sr reset --best` | Uses the one that helps most: one that is about to end, else that of the account with the longest wait. It does not ask |
| `sr reset --all` | Shows each account whose week is spent and that has one, asks, and uses them. `--yes` answers the question in a script |
| `sr reset --gto`, `-n 2` | Uses the one that saves the longest wait, or the first two of them. It does not ask |
| `sr reset --candidates` | Shows what `--all` would use, and uses none |

`--min-wait 1d` leaves out accounts whose week comes back by itself within that time. `--local` means this machine, whatever the environment says. An account whose limits could not be read is named, with the reason. The command fails when a reset failed or when no account could be read.

**In a script write `sr reset --list`** and not `sr reset` alone: in older builds and at upstream those words use a reset.

A workspace that has met its spending limit is no such case: no reset lifts that.

## Move a chat by hand

Start or fork a new chat, which is placed anew. Or pin one start with `SUBROUTER_CODEX_ACCOUNT_ID`. An administrator can also end the place of a chat: `DELETE /_subrouter/sessions?agent_type=codex&session_id=<id>`.

## Settings in the environment

| Variable | What it does |
|---|---|
| `SUBROUTER_CODEX_ACCOUNT_ID` | the one account for this start. For an API key its name |
| `SUBROUTER_CODEX_USER_EMAIL` | who is working, for the figures. Nobody checks it |
| `SUBROUTER_CODEX_BASE_URL` | another address than this machine's daemon |
| `SUBROUTER_CODEX_SERVER`, `SUBROUTER_SERVER` | the box that one command for accounts is for. `sr codex` refuses a box in the first, goes to [somebody's server](hosting.md#work-on-somebodys-server) that it names, and ignores the second |
| `SUBROUTER_CODEX_BIN` | the Codex program, if it is not `codex` |

## Try it with a real Codex

This test plays a limit with your installed Codex, a made-up provider and a home folder of its own:

```bash
SUBROUTER_TEST_CODEX_BINARY="$(command -v codex)" go test ./internal/proxy -run '^TestCodexClientRecoversRetryableQuotaClose$' -count=1 -v
```

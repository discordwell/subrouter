# Claude Code and Codex

An agent reaches the pool in one of three ways: `sr setup` changes its settings, you start it with `sr`, or you write the address into its settings yourself.

## Plain `claude` and `codex`

```bash
sr setup              # both
sr setup claude       # one alone, or codex
```

Setup has the client answer one short message through Subrouter. Only after that answer does it write the address of the daemon into `~/.claude/settings.json` or `~/.codex/config.toml`. A file that was there is kept beside it, with `.bak` at the end. From then on the client uses the pool, however you start it, and it gets no answer while the daemon is away.

A Claude Code that is open goes over with its next message. An open Codex goes over when you start it again, and may ask you to sign in once, for itself.

If the pool cannot answer, setup says why and changes nothing. A client whose settings lead to somebody else already stays as it is, and setup says which line does that. `sr setup --plan` shows the list and changes nothing, and `sr setup --no-config` leaves the clients out.

`sr cleanup` has the way back ([Take it off again](running.md#take-it-off-again)).

## Start it with sr

```bash
sr claude                  # Claude Code on the pool
sr codex                   # Codex on the pool
```

This works whatever your settings say.

What you type behind that goes to the agent: `sr claude --resume <id>`, `sr codex exec "..."`, `sr codex resume --last`.

| You want | Type |
|---|---|
| Chats that begin on one account, with its folder and settings | `sr claude work`. Once `work` has run out they go on in the pool |
| One certain account, and no other | `sr claude proxy --account work`, or `SUBROUTER_CODEX_ACCOUNT_ID=<email> sr codex` |
| A folder for the pool alone, apart from your own `~/.claude` | `sr claude proxy` |
| To send Codex a word that `sr` knows itself, such as `list` | `sr codex -- list` |
| An agent past Subrouter, on your own login | `sr naked claude`, `sr naked codex` |

**Your settings come along.** Hooks, permissions and status line of your own Claude Code count in a pooled one too. Skills, commands, output styles, `CLAUDE.md` and trusted folders do so in `sr claude proxy` alone, since `sr claude` runs in the folder of an account. Plain `claude` after `sr setup` has all of them. They are handed over for that start, and your files are only read. What names another address or login is left out. `SUBROUTER_CLAUDE_USER_SETTINGS=0` leaves your settings out.

### Claude Code on a Gemini model

With an [API key for Gemini](providers.md#gemini) in the pool, `sr claude --model gemini-4-neon` and `/model gemini-4-neon` work. Each turn then costs money.

### Wait longer for room

When a provider has no room for a model, a turn is tried again for some seconds, or some minutes for a long Codex chat, and then the agent hears of it. To have the turns of one start wait at their account for longer:

```bash
sr claude --retry-max-wait 20m
sr codex --retry-max-wait 10m
```

`--retry-interval 2s` sets the pause between the tries, and `sr codex --persist-capacity` tries each second for 4 minutes. `sr config set overload_wait 20m` does it for every Claude turn on this machine's accounts that is not held to one. Type it on a box for the accounts there. On [somebody's server](hosting.md#work-on-somebodys-server) the options count only if that has `clients_choose_waits on`. Claude Code itself ends a request after some minutes and sends it again, and then a new wait begins.

### The account below the prompt

In a chat of `sr claude proxy`, a line under your own status line says which account serves it and what is left of that. `sr sessions` then knows the chat's folder too, and whether it still runs. To have both for each chat that `sr claude` starts:

```bash
sr config set status_line on
```

`off` ends it for all. `SUBROUTER_CLAUDE_STATUSLINE=0` leaves the line out of one start.

`sr codex` gives Codex the address of the pool for that one start. Your `config.toml` stays as it is. [Codex in detail](codex.md) has the rest.

## By hand

For Claude Code, in `~/.claude/settings.json`:

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:31415",
    "ANTHROPIC_AUTH_TOKEN": "subrouter",
    "ANTHROPIC_CUSTOM_HEADERS": "X-Subrouter-Agent: claude",
    "CLAUDE_CODE_PROMPT_CACHE_TTL": "1h",
    "ENABLE_TOOL_SEARCH": "true"
  }
}
```

For Codex, in `~/.codex/config.toml`:

```toml
openai_base_url = "http://127.0.0.1:31415/v1"
chatgpt_base_url = "http://127.0.0.1:31415/backend-api"
```

The word `subrouter` is no secret. If the daemon asks for a [token](running.md#settings), put that in its place. Never put a login of Claude there.

Two of the lines have a reason that is easy to miss:

- **`CLAUDE_CODE_PROMPT_CACHE_TTL`.** With a token of this kind Claude Code asks for a cache of five minutes, and not of an hour as with your own login. After each pause of over five minutes the whole chat is then written again.
- **`ENABLE_TOOL_SEARCH`.** At an address that is not Anthropic's, Claude Code loads the description of every tool at the start. This line stops that. Subrouter passes on what the search needs.

`sr claude` sets both by itself, unless you chose something else. `sr setup` writes only the first, so add the second by hand.

## Claude Code over a socket

Claude Code keeps a few features for an address of Anthropic's own, such as the search for tools without that extra line. Over a Unix socket of the daemon it has them:

```bash
sr config set claude_socket ~/.subrouter/claude.sock
sr config set identity home       # the account that answers what Claude Code asks about its login
```

Put that in force with the command that `sr config set` prints. Then `sr claude --unix-socket` starts Claude Code on it. It works only while the daemon asks for no `token`. If nobody answers at the socket when you start, `sr` takes the ordinary way. Once a chat runs on it, it has no other way: it waits until the daemon is back.

Never write the socket into `settings.json`. Claude Code reads the address there and ignores the socket, and then sends your chat unencrypted to Anthropic (measured on 2026-09-28). `sr doctor` finds such a file.

Whoever works from a clone of this repository on a Mac can have every `claude` and `codex` choose its way at the start, with `ops/bin/claude-route`. [Operate subrouter](../ops/OPERATING.md#use-claude-route) describes it.

## One agent starts another

`sr agent` starts Claude Code or Codex through the pool, or Gemini past it, waits for the answer and prints it as one JSON object. So Claude can ask Codex, Codex can ask Claude, and both can ask Gemini:

```bash
sr agent codex -m gpt-6.2-sol -e low -f brief.md
```

The agent may change nothing, unless you say `--access write` or `--access full`. It goes on when the command that started it ends: `sr agent wait <id>` prints the answer later, and `sr agent resume <id>` asks something more. `sr agent --help` has the rest. For Claude and Codex it needs `claude-route install` from a clone of this repository, and so a Mac.

**Gemini** is Google's own program, on the login that it has itself or on [another account](providers.md#gemini) of yours that is next, so it needs neither the pool nor `claude-route`, and runs on Linux too:

```bash
sr agent gemini -m gemini-4-neon -e high -f brief.md
```

- `agy models` lists the models. Those of Claude and GPT among them count on another of Google's limits.
- When a limit is used up on every account, the run does not start, and the answer says when the first is back. `accounts` names the one that was used, and a resumed run goes on there. Credits that cost money are never used.
- Google may read what it is sent, unless you turned that off in Antigravity's settings. Two people wrote that Google shut them out of Antigravity after such runs, though its terms permit them. [What Google allows](design/google.md) has both.
- It does not start below `--access full` while you have given Antigravity a wider rule for every session. It names the rule.

## Codex's own application

The desktop program of Codex reads the same `config.toml`. Its window uses another address. Start it with `CODEX_API_BASE_URL=http://127.0.0.1:31415/backend-api` for that. `sr codex app` cannot hand the pool over to it.

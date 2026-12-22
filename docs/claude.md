# Claude Code through Subrouter

There are four ways to start Claude Code on the pool. [Claude accounts](reference/claude-accounts.md) covers adding and moving the accounts themselves.

| Start | What it does |
|---|---|
| `claude`, after `claude-route pool` | The shim that `ops/bin/claude-route install` puts on your `PATH` runs your own Claude Code through the pool. It never edits your Claude settings. Mac only. [Use claude-route](../ops/OPERATING.md#use-claude-route) has the details. |
| `sr claude proxy [args]` | Runs Claude Code through the selected server's pool. `--account <name>` pins one account with no failover. |
| `sr claude` | Picks a first account and starts through the pool. On an install without `sr setup` it shows the profiles and asks which to switch to. |
| `sr claude run <name>` | Runs Claude Code on one local profile, not on the pool. It refuses when that profile's login is not usable. |

Arguments for Claude Code, such as `--resume <session-id>`, pass through unchanged. A launch through a server's pool needs no local account and no local daemon.

`sr claude list` shows this machine's profiles only. An account can be usable in a server's pool while `sr claude list` says that its local profile is not logged in.

## Your settings in a routed session

`sr claude` and its variants run Claude Code with `CLAUDE_CONFIG_DIR` at a folder that Subrouter keeps, so Claude Code does not read `~/.claude/settings.json` there. Subrouter passes your hooks, permissions, status line and other settings along in the private `--settings` file of the launch.

- **Left out.** Every routing and provider variable (`ANTHROPIC_BASE_URL`, the auth tokens, `CLAUDE_CODE_USE_BEDROCK` and the rest) and the settings that name a credential source (`apiKeyHelper`, `awsAuthRefresh`, `awsCredentialExport`, `gcpAuthRefresh`, `forceLoginMethod`, `forceLoginOrgUUID`).
- **Kept in the folder.** A single-value setting that you change inside such a session, with `/config`, stays with that folder.
- **Linked.** New folders link `plugins/` to `~/.claude/plugins`. `sr claude proxy` folders also link your `skills`, `agents`, `commands`, `CLAUDE.md` and `keybindings.json` where the folder has none of its own. An empty folder that Claude Code made there first is kept beside the link as `<name>.subrouter-local`.
- **Folder trust.** Before each `sr claude proxy` launch, the trust you accepted in your own Claude Code is copied in. Your own `.claude.json` is only read. Trust that you grant inside a routed session stays there.

A launch with no profile reads `~/.claude` itself and gets no copy. Neither does one with `--setting-sources`. Claude Code rejects a whole settings file when one field is wrong, so a broken file of yours would stop a routed launch. `SUBROUTER_CLAUDE_USER_SETTINGS=0` turns the copy off.

## Configure Claude Code by hand

Authenticate to Subrouter, and never put a Claude login in this file. A daemon on your own machine accepts the word `subrouter`, which is not a secret:

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:31415",
    "ANTHROPIC_AUTH_TOKEN": "subrouter",
    "ANTHROPIC_CUSTOM_HEADERS": "X-Subrouter-Agent: claude",
    "CLAUDE_CODE_PROMPT_CACHE_TTL": "1h"
  }
}
```

A server with [several tenants](guides/multi-tenant.md) takes the tenant's key in the URL and as the token:

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "https://router.example/t/srt_REDACTED",
    "ANTHROPIC_AUTH_TOKEN": "srt_REDACTED",
    "ANTHROPIC_CUSTOM_HEADERS": "X-Subrouter-Agent: claude",
    "CLAUDE_CODE_PROMPT_CACHE_TTL": "1h"
  }
}
```

The `X-Subrouter-Agent: claude` header is needed in both. It names the kind of agent and replaces neither the path nor the token. `sr claude proxy` sets all three values for the selected server.

Use HTTPS for a remote tenant server. Plain HTTP is allowed only on loopback, or when Subrouter has checked that the address is on your tailnet and pinned it. A name that ends in `.ts.net` is not enough. `/t/<key>` holds a credential, so keep that part of the URL out of logs.

Subrouter then picks a Claude account, removes the client's credential, and adds the account's own with the OAuth beta header. It forwards the client's `Anthropic-Beta` values and `cache_control` blocks unchanged.

## Prompt cache

`ANTHROPIC_AUTH_TOKEN` makes Claude Code act as an API-key client. Such a client asks for a 5-minute prompt cache on the main thread, where a signed-in subscriber gets 1 hour. Without `CLAUDE_CODE_PROMPT_CACHE_TTL=1h`, a pause longer than five minutes writes the whole conversation to the cache again. In a measurement on 2026-09-24, no request through Subrouter used the 1-hour cache until the variable was set.

Every Subrouter command that writes a Claude Code config or starts it sets the variable: `sr setup`, `sr claude`, `sr claude push` and the storage and server switches. Your own choice wins:

- An existing `CLAUDE_CODE_PROMPT_CACHE_TTL` with any value, `FORCE_PROMPT_CACHING_5M`, or a top-level `promptCacheTtl` in the same settings file is left alone.
- Nothing is written while your shell exports `FORCE_PROMPT_CACHING_5M`, or `CLAUDE_CODE_PROMPT_CACHE_TTL` with a value other than `1h`. Claude Code applies `settings.json` over its environment, so a written `1h` would beat your export. The desktop app and an IDE started from the Dock never see that export, and get 5 minutes.
- Inside a Claude Code session (`CLAUDECODE` is set) exported values are ignored, because they cannot be told from the ones Subrouter put there.
- A `promptCacheTtl` in a project's or a managed settings file is not seen, and the written value beats it. To override it, set `env.CLAUDE_CODE_PROMPT_CACHE_TTL` in the user `settings.json`.

Subagents have a setting of their own, `CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL`, and Subrouter leaves it to you. They ask for the 5-minute cache unless you set it to `1h`. At API list prices a 1-hour cache write costs 2 times the base input price, and a 5-minute one 1.25 times.

## Tool search

Claude Code turns tool search off when `ANTHROPIC_BASE_URL` is not Anthropic's own host, because most proxies drop `tool_reference` blocks. Deferred tools are then out of reach, and every MCP schema is loaded at the start. Subrouter forwards those blocks unchanged, so `sr claude` sets `ENABLE_TOOL_SEARCH=true` for a routed Claude Code that it starts. It never replaces a value that is already there. `sr claude push` and `sr account import` write it into a profile's `settings.json` unless the file has it.

Nothing writes it into your own `~/.claude/settings.json`, which a plain `claude` reads. Set it there yourself if plain launches go through Subrouter by its URL. A launch by `claude-route` over the daemon's Unix socket keeps tool search without it.

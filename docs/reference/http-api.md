# HTTP routes and request headers

The daemon listens on `127.0.0.1:31415` by default. Every path outside `/_subrouter/` is proxied to a provider. The routes under `/_subrouter/` read and manage the daemon.

## Who may call what

- **Loopback.** A caller on the same machine may use the admin routes with no token.
- **Proxy token.** `SUBROUTER_PROXY_TOKEN` or `SUBROUTER_PROXY_TOKEN_FILE` lets a caller from another machine send provider traffic. `serve` does not start on a non-loopback address without one.
- **Admin token.** When `SUBROUTER_ADMIN_TOKEN` or `--admin-token` is set, any other caller must send `Authorization: Bearer <token>` or `X-Subrouter-Admin-Token: <token>`.
- **Account-import token.** `SUBROUTER_ACCOUNT_IMPORT_TOKEN` opens `/_subrouter/account-import` and account removal. It opens no other admin route and no proxy traffic. A server with neither token refuses every import. It reports `"account_import": "disabled"` in `/_subrouter/health` and logs a warning at startup. `sr doctor` runs the check that `sr add` makes against the selected server.
- **Tailnet identity.** `--tailscale-auth` gives named users or tags of your tailnet the admin routes ([Serve over a tailnet](../tailscale.md#authenticate-by-tailnet-identity)).
- **Named tokens.** `sr token mint <name> --role membership|peer|admin` makes a token for one caller. `sr token list` and `sr token revoke` manage them.

A daemon can also open a second, public listener. It serves `health` and `ready` to anyone. With a token, it serves proxy traffic, the two reads a peer needs, and three routes that daemons use among themselves. `--public-admin` adds a fixed list of admin routes for named admin tokens. Transcripts are never among them.

## Routes

| Route | Method | What it answers or does |
|---|---|---|
| `/_subrouter/health` | GET | Liveness, build, authentication mode and what is armed. Needs no token. |
| `/_subrouter/ready` | GET | 503 while the process drains, or before the first scores load. Needs no token. |
| `/_subrouter/accounts` | GET, DELETE | The pool: ID, provider and kind of login. `DELETE` removes one account and needs a credential even on loopback. |
| `/_subrouter/usage-status` | GET | Each account's meters and the router's verdict on it, from the daemon's shared cache. `?refresh=1` asks the providers now. `?snapshot=1` returns the last stored reading. |
| `/_subrouter/account-status` | GET, POST | `GET` checks expired logins only. `POST` refreshes every login, so keep it for diagnosis. |
| `/_subrouter/account-import` | GET, POST | Checks whether imports are possible, and imports one login. |
| `/_subrouter/reload-accounts` | POST | Reads the account store again. |
| `/_subrouter/sessions` | GET, DELETE | Which account serves each conversation. `DELETE` with `agent_type` and `session_id` removes one assignment. |
| `/_subrouter/pool` | GET | The router's order as a web page. `/_subrouter/pool.json` is the same as data, with a reason for each place. |
| `/_subrouter/budget.json` | GET | What becomes of each account's budget, by the [budget model](../design/scheduling.md#the-budget-model). |
| `/_subrouter/burn.json` | GET | How fast the pool spends each meter. |
| `/_subrouter/peers/usage-status` | GET | Each peer's accounts, as last read. Loopback only. |
| `/_subrouter/drain`, `/_subrouter/resume` | POST | Refuse new sessions while the running ones finish, and undo that. |
| `/_subrouter/drain-status` | GET | Whether the daemon is draining. |
| `/_subrouter/rate-limit-reset`, `/_subrouter/claude-reset` | POST | Spend one saved reset. Use `sr codex reset` and `sr claude reset`, which check first. |
| `/_subrouter/reset-credits` | GET | The Codex accounts' saved resets with their expiry dates. |
| `/_subrouter/token-usage` | GET | Tokens per hour, account, model and client ([Token usage](token-usage.md)). |
| `/_subrouter/device-usage` | GET | The same counts per client machine. |
| `/_subrouter/transcripts` | GET | Recorded sessions, when recording is on ([Transcripts](transcripts.md)). |
| `/_subrouter/dashboard` | GET | Sessions, usage and transcripts as a web page, when recording is on. |
| `/_subrouter/azure-codex-cost`, `/_subrouter/bedrock-cost` | GET | What the metered fallbacks have spent. |

`routeTable` in [`internal/proxy/proxy.go`](../../internal/proxy/proxy.go) is the full list, with who may call each route.

## Drain and resume

`/_subrouter/drain` makes the process refuse new sessions and lets the running ones go on. It takes a loopback caller, the admin token, or a tailnet identity that `--tailscale-auth` admits. `/_subrouter/resume` undoes it. Only a loopback caller can lift a quiesce. Once SIGTERM has started a shutdown, every resume answers 409.

On the daemon's own machine, `subrouter drain`, `subrouter resume` and `subrouter drain-status` need no token. They use `<state dir>/drain.sock`, a Unix socket with mode 0600 that serves those three routes only. `SUBROUTER_DRAIN_SOCKET=<path>` moves it, and `off` turns it off.

## Name the conversation

Send one stable value per conversation. It decides which account serves the turn, and so whether the prompt cache is warm:

```text
X-Subrouter-Session: <conversation-or-thread-id>
```

Claude Code and Codex already send IDs that Subrouter reads. Without the header, it looks at Codex headers such as `x-codex-window-id` and `x-codex-turn-state`, at common session headers, at query parameters, and at small JSON bodies for `session_id`, `conversation_id` or `thread_id`.

Assignments and transcripts are kept per kind of agent. Subrouter infers `codex`, `claude` or `gemini` from the provider's session headers, and uses the provider's name for [API-key providers](providers.md). A client can say it instead:

```text
X-Subrouter-Agent: codex
```

## Choose the account

`X-Subrouter-Account-ID` sends a request to one account. A Codex API-key label may leave out the `apikey:` prefix. An API-key account of another provider is named `<provider>:<label>`, such as `qwen-token:work`.

## Name the user

A client can report who is working, for usage by person:

```text
X-Subrouter-User-Email: alice@example.com
```

Subrouter stores the address with the session for up to 30 days after its last activity. Request logs hold only a short SHA-256 hash of it, as `user_hash`. An admin reads the full value through `GET /_subrouter/sessions`, where a hosted tenant key also needs `manage_accounts`. An admin deletes it with `DELETE /_subrouter/sessions?agent_type=TYPE&session_id=ID`.

The value is self-reported. Do not treat it as proof of who the caller is. Send it only where your privacy policy allows storing it.

## What Subrouter removes

Subrouter strips its own headers before it forwards a request: `X-Subrouter-Session`, `X-Subrouter-Agent`, `X-Subrouter-User-Email`, `X-Subrouter-User`, `X-User-Email`, `X-Subrouter-Account-ID`, `X-Subrouter-Account` and `X-Subrouter-Client`. It replaces the client's credential with the chosen account's.

## Where requests go

ChatGPT logins are forwarded to `https://chatgpt.com/backend-api/codex`, and OpenAI API keys to `https://api.openai.com`. Codex may call `/v1/responses` or `/responses`. Subrouter rewrites the path for the kind of account it chose. Claude requests go to Anthropic with the client's `Anthropic-Beta` values and `cache_control` blocks unchanged.

[Claude Code through Subrouter](../claude.md#configure-claude-code-by-hand) and [Codex through Subrouter](../codex.md) have the client side.

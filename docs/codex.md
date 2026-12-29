# Codex CLI Integration

Current Codex does not use an `OPENAI_BASE_URL` environment variable for the built-in OpenAI provider. Use the Subrouter wrapper, or let `sr setup` write the Codex config file.

## Recommended

Use `subrouter codex` anywhere you would use `codex`:

```bash
subrouter codex
subrouter codex exec "your prompt"
subrouter codex resume --last
subrouter codex --version
```

The wrapper launches the child with an authenticated custom provider pointed at
Subrouter:

```toml
model_provider = "subrouter"
[model_providers.subrouter]
base_url = "http://127.0.0.1:31415/v1"
experimental_bearer_token = "subrouter"
wire_api = "responses"
supports_websockets = true
http_headers = { "X-Subrouter-Agent" = "codex" }
```

Subrouter supports Codex WebSocket requests, so the custom provider keeps the
normal transport behavior.
This includes Responses WebSockets at `/v1/responses` and realtime WebSockets at `/v1/realtime`.

Do not set a dummy `OPENAI_API_KEY`. The wrapper authenticates the local hop
itself and never sends ChatGPT credentials, which decouples the client from
`~/.codex/auth.json`: a local ChatGPT logout or refresh failure cannot stop the
request before proxy-side failover runs. Subrouter replaces the outbound
Authorization and `ChatGPT-Account-ID` headers with the selected `sr` account.
Resume with `sr codex resume ...`; a bare `codex resume ...` does not recreate
wrapper-only overrides.

The two launch modes are intentionally independent: plain `codex` uses Codex's
normal direct OpenAI configuration, while `sr codex` opts that process into the
Subrouter pool. The launcher strips older Subrouter-owned `-c` routing values
and local-provider `--oss` settings from copied or saved commands before adding
the current provider settings, so another provider or a retired URL cannot
override this machine's daemon by argument precedence. It
also exports `SUBROUTER_CODEX_LAUNCHER="<launcher> codex"` and
`SUBROUTER_CODEX_RESUME_COMMAND="<launcher> codex resume"` for session managers
that persist a resume command. The launcher name follows the invoked `sr`,
`subrouter`, or `cx` alias; unrelated clients can ignore these variables.

`sr codex` hands every word to Codex except the Codex account commands
(`add`, `list`, `remove`, `switch`, `pick`, `import`, `reset`, `trace`,
`usage`, `status` and the isolation verbs below, with the aliases `addr`,
`ls`, `rm` and `use`, in any letter case), which run in `sr`, and
`sr codex <email>` alone, which shows that account. A word that reads as an
account command and means nothing to Codex (`rename`, `move`, `push`,
`upload`, `env`), a single word one letter from an account verb (`sr codex
ad` gets `Did you mean: sr codex add`), and an account command after Codex's
own options (`sr codex -m o3 list`) each get an answer and start nothing. Put
`--` before a word to send it to Codex as a prompt: `sr codex -- move`.

### Pool credentials and your own Codex login

`~/.codex/auth.json` is your own interactive login (Codex.app, plain `codex`),
and only your own Codex client refreshes it. The daemon never writes it: for
Codex, the periodic `--sr-switch-interval` sweep only refreshes routing scores.

Each pooled account is a separate login of its own. `sr codex add <email>`
runs `codex login` under a temporary `CODEX_HOME` and stamps the stored record
`isolated-server-login`. The email pins who must sign in, and a login as
another account is refused before anything is stored. ChatGPT refresh tokens
rotate on use, so two holders of one refresh-token chain sign each other out;
`serve` therefore refuses to use or refresh a stored record that is not proven
isolated, or whose refresh token is the one in `~/.codex/auth.json`. The
refusal is terminal for routing, and it applies to a fresh access token too, so
a pre-provenance record stops serving as soon as a gated daemon starts, not at
its next expiry. A refused record also scores zero from the daemon's first
usage sweep, so no new session is placed on it, and its `sr status` row shows
the refusal from that sweep on, never the meters it had while it served.

[Codex accounts](../README.md#codex-accounts) in the README lists every
`sr codex <verb>` command, what an add prints, and the three reasons a record
does not serve. These commands show and repair such records:

- `sr status` prints `not serving` in a refused row's `Status` cell, and one
  line under the table for each refused account, with its reason and the
  `sr codex add <email>` that gives the pool its own login. The daemon reads no
  meters for such an account.
  `sr status --json` gives each Codex account `serving` and, while it
  does not serve, `not_serving_reason` (`personal-login`, `legacy` or
  `shares-personal-login`). `sr list` marks it `(not serving)`, and `sr doctor`
  prints the same line as a FAIL row. Where two records share a login email,
  the `sr status` row, its `--json` label, the `sr list` line and the line
  under the table all name each `<email> (workspace <id>)`.
- `sr codex isolation-check` names each record that still needs repair, with
  its reason, and changes nothing. `--json` adds `accounts_to_migrate`, a list
  of `{"id", "label", "reason"}`: the stored key, the login email, and the
  reason word `sr status --json` uses. The list is left out when it is empty.
  `accounts_requiring_migration`, `remediation` and `schema_version` are as
  before.
- `sr codex migrate-isolation` lists each refused record with its reason, then
  asks `Sign in as <email> (1/N).` for each, naming the account by its login
  email, as its `sr status` row does, with `(workspace <id>)` added where two
  records share the email. A login as another account is refused, and the
  record is kept. When it stops early it prints `Not migrated yet:` with what
  is left.
- `sr codex attest-legacy` repairs pre-provenance records without a browser:
  it refreshes each one once, requires the provider to rotate the refresh
  token, and stamps it `server-attested-transfer`. That rotation kills every
  other copy of the chain, including the same account held by another machine.
  A record whose refresh token is also `~/.codex/auth.json`'s is skipped,
  whatever its origin, with
  `skipped  <email>: it holds the same login as your own Codex login (~/.codex). Give the pool its own login: sr codex add <email>`.
  It is never reported as already isolated. Such a record needs an isolated
  re-login (`sr codex add <email>` or `sr codex migrate-isolation`).
  `--dry-run` sorts the records as the run will: it lists those it
  `would be attested`, those it `would be skipped`, with the run's reason and
  remedy, and those it `would fail` before trying, and leaves out an empty
  group.
- `--only` on `attest-legacy` and `enroll-isolated` takes the stored key, the
  login email, the display name or `<email> (workspace <id>)`, as a whole name
  in any case. A fragment selects nothing. A name two records answer to, one
  email's two workspaces or one record's stored key that is another's login
  email, is refused before anything starts, and the error names each record,
  by a name that selects it alone where one exists
  ([KNOWN-ISSUES.md](../ops/KNOWN-ISSUES.md) has the case where none does).
- An explicit `sr switch` / `sr g` still copies a pool account into
  `~/.codex/auth.json`, and doing so demotes that record to
  `interactive-import`, which takes it out of serving. When `~/.codex` held
  the login of another pool account, the switch first copies that login into
  that account's record, unless the record's own login is newer, which takes
  it out of serving too. The switch prints one line for each record that
  served before it, with the `sr codex add <email>` that gives the pool its
  own login again, and prints the line for that copied-over record even when
  the switch is then refused or fails. Using an account interactively is an
  explicit act of taking it out of the pool.

See [upgrades.md](upgrades.md#credential-origin-rollback-boundary) before
rolling back to a binary that predates the provenance field.

### Automatic quota failover

When an account reaches its usage limit or workspace spend cap, Subrouter marks
that account exhausted and fails the request over. An account that has credits
goes on with them instead ([Credits](#credits)). The stages run in this
order, and each runs only when the one before it found nothing:

1. **Another pool account.** For HTTP requests Subrouter retries the rejected
   request on another OAuth account with available usage, within the
   request's retry budget. For WebSockets it intercepts the quota error before
   forwarding it, prepares the alternate account, and sends a retryable 1013
   close; Codex reconnects and resumes through its native recovery path.
   Subrouter does not replay model requests or tool calls itself.
2. **The peer pool** (opt-in, the `boxes` of `config.json`). The chat goes on
   at the box with the best account for it.

   When this machine and a box are on one Tailscale tailnet, `near` in the
   box's record makes Subrouter dial its Tailscale address first, on the port
   of the box's `address`. A network that refuses new connections while it is
   busy still passes traffic in a Tailscale tunnel that is already up. The
   `Host` header and the certificate pin do not change. When the dial to the
   Tailscale address fails, at the connection, the TLS handshake or the pin,
   or has not come through after 2 seconds, Subrouter dials `address` beside
   it and takes the first that comes through. If that is `address`, it goes
   first for one minute, and the Tailscale address is dialed beside it by the
   same rule. While this machine has no address in
   `fd7a:115c:a1e0::/48`, Subrouter dials only `address`, and a box whose
   `address` is plain http on another machine gets nothing.
3. **Credits** of an account here or on a box, whose plan is spent.
4. **What costs money by use**, only with `sr config set
   pay_when_plans_are_spent on`: an API key of OpenAI, and then the Azure
   fallback (see [Azure fallback](#azure-fallback)).
   Azure has no WebSocket Responses surface, so a WebSocket session reaches it
   only after Codex moves to HTTPS.

If no stage is armed or every armed stage declines, the original quota error
remains visible.

#### Credits

A Codex account can hold credits beside its plan. OpenAI's usage page says so
(`has_credits`, `unlimited`, `balance`), and Subrouter reads them with the
account's limits. Once a limit of such an account is spent, five hours or the
week, it serves again:

- A chat gets there after every plan of this machine and of every box, one that
  only runs low included, and before anything that costs money. Nothing switches
  that off.
- `sr status` says `on credits`. The usage page gives `on_credits` as the
  reason in `new_session`.
- Several such accounts share new chats by how many run on each. A chat stays on
  its own, where its prompt cache is, and looks every five minutes whether a
  plan has room for it again. On a socket it then gets a 1013, and Codex
  reconnects there.
- When the balance is used up in the middle of a chat, OpenAI refuses the turn,
  and the chat moves as at any limit. The account counts as spent until its
  usage page shows credits again.
- A saved reset is used by its own rules, whether there are credits or not.
- A model with a quota of its own (Spark) takes none.

Nobody has yet seen what OpenAI answers there. What is assumed stands in one
comment, at `CreditsInfo.Left` in `internal/accounts/codex_usage.go`. The daemon
sends nothing to find out. It logs the first answer of each kind, without its
body: `the first answer of this kind from an account that goes on with its
credits`.

#### When the whole pool is cooked

Failover can only rotate to an account that has quota. When every account is
cooked there is nothing to rotate to, and the turn dies on the upstream's own
quota error -- the exact interruption failover exists to prevent. Subrouter now
says so in the log (`codex quota failover found no alternate account`) instead
of giving up silently.

A cooked ChatGPT Pro account may still hold complimentary rate-limit-reset
credits, the ones `sr reset` and `/_subrouter/rate-limit-reset` redeem by hand.
Failover spends none of them.

The daemon claims saved resets by itself at an account's own usage limit
(`ops/OPERATING.md`, Automatic resets; `ops/PATCHES.md` §93, §94). By default
it runs in shadow mode, which logs what it would redeem and spends nothing. In
real mode (`claim_resets` in `config.json`) the daemon that holds the account redeems
its credit that expires soonest, by default only while the week has under 1%
left and only when the claim is worth making: the pool needs the credit and
the wait it skips is at least a quarter of a week, or the credit is about to
expire. It keeps the account's turns waiting on it. That one
decision is the only thing that spends credits.

Eligibility is decided against live upstream usage, never against Subrouter's
cached scores -- those scores are what just reported the pool empty. An account
that is not actually cooked, or holds no credit, keeps what it has. A workspace
**spend cap** is a billing cap, not a rate-limit window: no credit resets it, so
a spend-capped account is skipped and the cap has to be raised by the workspace
owner.

Regression coverage includes the workspace spend-cap message, HTTP account
rotation, WebSocket reconnect and account rotation, unrelated error/output
passthrough. The optional native-client test verifies automatic recovery using
a fake upstream, dummy credentials, and an isolated Codex home:

```sh
SUBROUTER_TEST_CODEX_BINARY="$(command -v codex)" go test ./internal/proxy -run '^TestCodexClientRecoversRetryableQuotaClose$' -count=1 -v
```

### Redeeming a reset credit by hand (`sr reset`)

A reset credit is finite and never renews, so nothing is spent unless you name
an account, `--best`, `--all` or `--gto`.

- **Cooked** means one rule everywhere (`accounts.WeeklyCookedWindow`, shared by
  `sr status`, `sr switch`, `sr reset` and the server): a fully used
  account-wide window of at least six days, whether Codex reports it as
  `primary_window` or `secondary_window`, or a length-less legacy secondary.
  `limit_reached` counts only when no weekly window is reported and no full
  shorter window explains it -- a 5h stall recovers on its own within hours,
  and a credit spent on it is lost. A usage-based seat's `spend` window (its
  workspace spend cap, which `rate_limit: null` seats publish instead) reads
  cooked in `sr status` and `sr switch` when full, as does its `spend/reached`
  hard stop on its own, but never makes a reset candidate: the daemon judges the
  rate limit alone, and `--gto` skips a seat cooked on its spend cap and says so.
  No credit lifts a spend cap.
- The daemon that holds the account redeems, never the command: this machine's,
  or a box's where the environment names one. So a claim that the daemon makes by
  itself at that moment does not use a second credit, and each claim is recorded.
- `sr reset --list` shows every saved reset, Claude's too, and when it ends, the
  first to end first. It spends none. Type `--list`, although `sr reset` alone
  does the same now: an older `sr` spends a credit on those words.
- `sr reset <email>` resets that account. Flags work on either side of the
  email.
- `sr reset --best` redeems for the one cooked account that a credit helps most:
  first one whose credit is about to expire, else the one with the longest
  weekly wait. It does not ask. This is what a bare `sr reset` does in upstream's
  program.
- `sr reset --all` lists what it would redeem, with each account's weekly wait
  and credit expiry, and asks before spending. Without a terminal it refuses;
  pass `--yes` to confirm from a script. It then redeems exactly the listed
  accounts, one request per account.
- `sr reset --gto` redeems on the account where a credit skips the longest
  weekly wait, and `-n N` on the first N of them. It says what a credit is
  worth there, and does not ask.
- `--min-wait D` (e.g. `1d`, `12h`) with `--best`, `--all` or `--candidates` skips
  accounts whose weekly window resets on its own within `D`.
- `--candidates` lists what `--all` would redeem, without redeeming.
- `--local` is this machine's accounts, also when the environment names a box.
- `--all` and `--candidates` name the accounts whose usage could not be read, with why.
- The command exits non-zero when any redemption fails, and when no account's usage could be read.

## Other machines

`sr codex` runs on this machine's daemon, which takes each chat to the machine that holds its account. So no launch names another machine. An account command does, with `SUBROUTER_CODEX_SERVER=<box>` before it. `sr box` lists the boxes, and `sr box status <name>` shows one of them.

## Codex Desktop

Codex Desktop has two outbound paths:

- The Rust `app-server` sends model traffic, including Responses WebSockets. It reads `CODEX_HOME/config.toml`, so `openai_base_url = "http://127.0.0.1:31415/v1"` routes that traffic through Subrouter.
- The same `app-server` reads account usage and sends add-credit nudges through `chatgpt_base_url`. Set `chatgpt_base_url = "http://127.0.0.1:31415/backend-api"` if Desktop UI state should reflect the selected Subrouter OAuth account.
- The Electron shell sends ChatGPT backend requests with `electron.net.fetch`. It reads `CODEX_API_BASE_URL` at process start. Use `CODEX_API_BASE_URL=http://127.0.0.1:31415/backend-api` so Electron requests for `/codex/...` reach Subrouter as `/backend-api/codex/...`.

`subrouter codex app` intentionally does not inject routing flags. Current Codex accepts `-c` on `codex app`, but the app launcher opens the installed desktop app through the OS and does not carry those overrides into the running app-server. To test desktop routing, start Codex Desktop in an isolated launch environment with the env var above and an isolated `CODEX_HOME` containing the config overrides. Subrouter maps `/backend-api/...` back to the normal ChatGPT backend for OAuth accounts and will not route those backend paths through API-key accounts.

Optional realtime voice routing can be pinned explicitly in the same config:

```toml
experimental_realtime_ws_base_url = "http://127.0.0.1:31415/v1"
```

## User Attribution

Use `SUBROUTER_CODEX_USER_EMAIL` when a teammate should be visible in Subrouter logs and session data:

```bash
SUBROUTER_CODEX_USER_EMAIL=alice@example.com subrouter codex exec "your prompt"
```

Use `SUBROUTER_CODEX_ACCOUNT_ID` when a run should use one explicit Subrouter account, including an API-key account:

```bash
SUBROUTER_CODEX_ACCOUNT_ID=team-codex-1 subrouter codex exec "your prompt"
SUBROUTER_CODEX_ACCOUNT_ID=apikey:team-codex-1 subrouter codex exec "your prompt"
```

`subrouter codex` always uses the custom `subrouter` provider with WebSockets
enabled and sends `X-Subrouter-Agent: codex`. These variables add
`X-Subrouter-User-Email` and/or `X-Subrouter-Account-ID`. Subrouter still
replaces outbound credentials before forwarding upstream.

## Models

There are two separate Codex concepts:

- `model`: the model slug selected by `/model`.
- `model_provider`: the backend/provider config.

Subrouter does not rewrite the `model` field. The wrapper sets
`model_provider = "subrouter"` so local ChatGPT authentication cannot fail
before the proxy sees the request.

Subrouter accepts `/v1/responses` and `/responses`. For OAuth subscription accounts it forwards to `https://chatgpt.com/backend-api/codex` and strips the `/v1` prefix when present. For API-key accounts it forwards to `https://api.openai.com` and adds `/v1` when needed.

## Manual Provider Configuration

If WebSocket support needs to be disabled for debugging, use a custom provider:

```bash
codex exec \
  -c 'model_provider="subrouter"' \
  -c 'model_providers.subrouter.name="Subrouter"' \
  -c 'model_providers.subrouter.base_url="http://127.0.0.1:31415/v1"' \
  -c 'model_providers.subrouter.experimental_bearer_token="subrouter"' \
  -c 'model_providers.subrouter.wire_api="responses"' \
  -c 'model_providers.subrouter.supports_websockets=false' \
  "your prompt"
```

## Env Vars

- `SUBROUTER_CODEX_BASE_URL`: base URL injected by `subrouter codex`; defaults to `http://127.0.0.1:31415/v1`.
- `SUBROUTER_SERVER`: a box (or `local`) for this one account command. A launch refuses it.
- `SUBROUTER_CODEX_SERVER`: older alias for `SUBROUTER_SERVER`, used only when `SUBROUTER_SERVER` is unset.
- `SUBROUTER_TAILSCALE_BIN`: optional path to the Tailscale CLI, which `sr doctor` asks; normal `PATH` and macOS app-bundle locations are detected automatically.
- `SUBROUTER_CODEX_BIN`: Codex binary used by the wrapper; defaults to `codex`.
- `SUBROUTER_CODEX_USER_EMAIL`: optional self-reported user email. When set, the wrapper sends `X-Subrouter-Agent: codex` and `X-Subrouter-User-Email` through a custom Subrouter provider.
- `SUBROUTER_CODEX_ACCOUNT_ID`: optional Subrouter account id or API-key label. When set, the wrapper sends `X-Subrouter-Account-ID` and Subrouter forces that account for the session.
- `OPENAI_API_KEY`: only for real API-key mode or custom env-key providers. Avoid setting it when you want ChatGPT subscription model behavior.
- `CODEX_HOME`: optional. Use it to test an isolated Codex config.
- `OPENAI_ORGANIZATION` and `OPENAI_PROJECT`: Codex forwards these as OpenAI headers for the built-in OpenAI provider.
- `CODEX_OSS_BASE_URL` and `CODEX_OSS_PORT`: only affect OSS providers such as Ollama or LM Studio, not the OpenAI provider.

## "Selected model is at capacity"

That message is OpenAI shedding load for one model and service tier; pressing retry usually gets through. Subrouter retries it for you, but only before any output reached Codex, so nothing is ever duplicated (`ops/PATCHES.md` §27):

- Subrouter retries the same account once after 250-750ms, then tries other accounts 100-400ms apart, up to three of them, within a budget of about 10 seconds. A WebSocket turn that hits capacity before any output is closed with 1012 so Codex reconnects, on another account once its own has refused twice. `sr config set capacity_accounts 5` has it try more of them, and `sr config set codex_moves_at_capacity off` has every turn wait on its own account instead.
- A conversation estimated above 32000 input tokens (`capacity_keeps_over`) never switches accounts, so its prompt cache is kept. It waits on its own account: gaps of about 0.5, 1, 2, 4 and 8 seconds, then about every 9 seconds (`capacity_pause`), for up to 4 minutes from the first attempt (`capacity_wait`), capped at about 10 seconds when an egress or Azure fallback is configured. Then the failure goes to that fallback, or to Codex. After a 5xx [the front](design/front.md) brings the turn again until 8 minutes are over, unless you have set `capacity_wait` or the launch says how long: then that is all of the wait. On a WebSocket the turn is sent again behind the open socket, for as long. A turn that names a `previous_response_id` is closed with 1012 first, because OpenAI forgets that response when the turn fails, and Codex then sends the whole conversation. `/_subrouter/health` counts requests currently waiting under `overload_retry_held`.
- With `SUBROUTER_CODEX_EGRESS_PROXIES` in the daemon's environment, a list of HTTP CONNECT proxies in other regions with commas between them, the turn then goes out again through one of those, on the same account. [deploy/fly-egress](../deploy/fly-egress/README.md) sets such exits up on Fly.io and says how they are used. Without it nothing changes.
- `sr codex --retry-max-wait 10m`, `--retry-interval 2s` and `--persist-capacity` (a try each second, for 4 minutes) have the turns of one launch wait so, on their own account, short ones and pinned ones too, also where an egress or Azure could take them. Any client of this machine can send the same: `X-Subrouter-Retry: interval=2s,max-wait=10m`, or `X-Subrouter-Capacity-Retry: persist` with `X-Subrouter-Capacity-Retry-Budget: 10m`. The word of a client on another machine counts after `sr config set clients_choose_waits on`.
- Not carried from upstream: the autonomous `sr codex` retry policy (`X-Subrouter-Retry-Policy`, upstream #505), and the per-session account bans and escalating marks of upstream #599/#622.

An account that shed a request ranks below the others for that model and tier for a few minutes (`capacity_mark`), but its sessions stay on it (their prompt cache is there) unless it fails twice in a row. Its first success clears the mark. Capacity is never counted as quota.

## "Too many requests" and usage limits on a WebSocket

- A short 429 (`rate_limit_exceeded`) says that the account pauses, not that it is spent. The turn waits the pause out behind the open socket, for up to a minute, and the conversation keeps its account and its prompt cache. If the pause is longer and another account of the machine is free, that one turn is lent to it: the socket closes with 1013, Codex reconnects, and the conversation is back on its own account with the next turn after the pause. A new conversation, or one at rest for an hour, has no cache to keep. It does not wait while another account is free, and stays where it is served.
- A usage limit (`usage_limit_reached` and its kin) moves the conversation. The socket closes with 1013 and Codex reconnects on another account, of this machine or of another box. Codex hears of the limit only when no account anywhere can take the conversation, when you pinned the account, or when part of the answer is already on your screen.

## Moving a conversation by hand

If you really want to move one conversation, the recommended way is to start or fork a new Codex session (it is placed fresh); you can also pin a launch with `SUBROUTER_CODEX_ACCOUNT_ID`, or have an admin drop the session's assignment with `DELETE /_subrouter/sessions?agent_type=codex&session_id=ID`.

## Azure fallback

`SUBROUTER_AZURE_CODEX_ENDPOINT` plus `SUBROUTER_AZURE_CODEX_API_KEY` (or `SUBROUTER_AZURE_CODEX_CONFIG_FILE` for several Azure resources) lets Subrouter finish a Codex `/responses` request on Azure OpenAI after the pool has spent five retries or has no usable account. That costs money, so it needs `sr config set pay_when_plans_are_spent on` beside it. It is the last stage of [quota failover](#automatic-quota-failover): it sees a request only after pool rotation and the optional peer pool have both failed to serve it. It also absorbs the ChatGPT backend's in-stream `server_is_overloaded` failure ("Selected model is at capacity") on both the SSE and WebSocket transports, and `SUBROUTER_AZURE_CODEX_MODELS` limits which requested models it serves. The session's next turn goes there again, to the same endpoint and its prompt cache, for as long as no account here or on a box has room for it.

Force the route to test it:

```bash
sr az status          # which Azure endpoints the daemon armed
sr az test            # one forced request through the daemon
sr az codex exec "…"  # Codex with every request forced onto Azure
```

`sr az codex` pins Codex to a provider that sends `X-Subrouter-Azure: force` and disables WebSockets, because Azure has no WebSocket Responses surface. The daemon rejects a forced request it cannot serve rather than answering from the ChatGPT pool. See the README for the full behavior and configuration.

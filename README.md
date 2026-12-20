# Subrouter

> **A maintained fork of [manaflow-ai/subrouter](https://github.com/manaflow-ai/subrouter).** [`ops/PATCHES.md`](ops/PATCHES.md) lists every change the fork makes, and [`ops/`](ops/) holds the tools that deploy and run it. To run your own subrouter on a Mac, and optionally a Linux box of your own, start with [`ops/GETTING-STARTED.md`](ops/GETTING-STARTED.md).

Subrouter is a local AI coding-agent proxy. It routes traffic across Codex accounts with sticky conversation-to-account assignment so cached context stays useful.

## Goals

- Run fast on a Mac Mini.
- Forward requests with normal Go reverse-proxy behavior, including headers and streaming responses.
- Support subscription accounts first, API keys second.
- Keep each conversation pinned to one account.
- Pick a fresh account for a new conversation based on available rate-limit headroom.
- Provide the Codex account manager and daemon in one Go binary.

## Install

### Install the release

On macOS, Linux or a BSD:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
```

The script downloads the latest release of this fork, checks it against the release's `SHA256SUMS`, and installs `subrouter` to `~/bin` (`/usr/local/bin` as root) with `sr` and `cx` linked to it. It installs no daemon. `SUBROUTER_VERSION=0.2.0` installs that release, and `SUBROUTER_INSTALL_DIR` changes the directory. Windows binaries are on the [releases page](https://github.com/discordwell/subrouter/releases).

### Build from source

On a Mac:

```bash
git clone https://github.com/discordwell/subrouter.git
cd subrouter
make build
```

[`ops/GETTING-STARTED.md`](ops/GETTING-STARTED.md) goes on from `bin/subrouter` to a working pool, and adds an optional Linux box.

### Updating and rolling back

This fork has no `sr update` or `sr rollback`, no `sr doctor` version check, and no `subrouter-deploy.sh` (`ops/PATCHES.md` §23). To update a release install, run the install command again. `ops/deploy/macos/deploy-laptop.sh` deploys a build to the laptop, and `ops/deploy/lightsail/deploy-box.sh` to the box. A `make build` binary reports its mainline as `local-build`. See [docs/upgrades.md](docs/upgrades.md).

### Tab completion

`sr completion zsh` and `sr completion bash` print a tab-completion script for
`sr` on standard output. The script asks the binary what to offer
(`sr __complete`), so it stays in step with the build you run. It completes
the commands, the Claude and Codex verbs, Claude profile names, Codex accounts
by their login email, and the add options. Server names, `--server` and the
account names a server holds appear only on a machine with `remote.key`, and
those account names only when this machine's daemon peers with that server and
runs a build that publishes them.

For zsh, the macOS shell, save the script in a folder of your own:

```bash
mkdir -p ~/.zfunc
sr completion zsh > ~/.zfunc/_sr
```

Then add these lines at the end of `~/.zshrc` and open a new terminal:

```bash
fpath=(~/.zfunc $fpath)
autoload -Uz compinit && compinit
compdef _sr sr
```

The last line is needed when `compinit` already ran earlier in the file, as it
does when a tool's own completion script calls it. zsh ships a completion for
`surfraw` that also claims the name `sr`, and the first claim `compinit` reads
wins, so without the line Tab offers surfraw's words. To check, run
`print $_comps[sr]` in a new terminal: it prints `_sr`.

Do not write the script to `${fpath[1]}`: on a stock Mac that is
`/usr/local/share/zsh/site-functions`, which does not exist.

For bash, save the script and source it from the file your login shell reads,
`~/.bash_profile` on a Mac, where Terminal starts bash as a login shell:

```bash
sr completion bash > ~/.sr-completion.bash
```

```bash
source ~/.sr-completion.bash
```

If `~/.bash_profile` does not exist yet, creating it stops bash from reading
`~/.profile`. If you have a `~/.profile`, add `source ~/.profile` to the new
file as well.

macOS's `/bin/bash` is version 3.2, where `source <(sr completion bash)`
registers nothing. `eval "$(sr completion bash)"` works there too. On bash 4.1
or later with bash-completion 2, you can save the script as
`~/.local/share/bash-completion/completions/sr` instead. For `subrouter`, run
`subrouter completion zsh|bash` and save the script as `_subrouter` or
`subrouter`.

### Local macOS daemon

On macOS, install Subrouter as a loopback-only LaunchAgent:

```bash
make build
./bin/subrouter install-daemon
```

This installs the binary to `~/bin/subrouter`, installs `~/bin/sr` and `~/bin/cx` as symlinks to the same Go binary, writes `~/Library/LaunchAgents/ai.manaflow.subrouter.plist`, starts the service, and runs:

```bash
~/bin/subrouter serve --addr 127.0.0.1:31415 --sr-switch-interval 10m
```

Transcript recording is off by default. Enable it explicitly with `subrouter install-daemon --transcripts ~/.subrouter/transcripts`.

The 10 minute `sr` auto-switch interval is the default. Override it with `subrouter install-daemon --sr-switch-interval 5m`, or disable it with `--sr-switch-interval 0`. The old `--cx-switch-interval` flag remains a compatibility alias.

To serve other machines from this Mac instead, pass a tailnet address and an admin token — `install-daemon` refuses a non-loopback bind without one. See [docs/tailscale.md](docs/tailscale.md).

### Linux systemd service

On a Linux server, `sr install-systemd` installs the binary and service. [`ops/deploy/lightsail/README.md`](ops/deploy/lightsail/README.md) builds this fork for the server and runs it through `bootstrap.sh`, with the tokens a non-loopback bind needs.

`install-systemd` creates a `subrouter` system user, stores state under `/var/lib/subrouter`, writes `/etc/systemd/system/subrouter.service`, installs `subrouter`, `sr`, and `cx` in `/usr/local/bin`, and starts:

```bash
/usr/local/bin/subrouter serve --addr 0.0.0.0:31415 --sessions /var/lib/subrouter/sessions.json --sr-switch-interval 10m
```

Transcript recording is off by default. Enable it explicitly with `sudo sr install-systemd --transcripts /var/lib/subrouter/transcripts`.

If legacy `switchboard` or `gateway` services exist, `sr install-systemd` stops and disables them, merges their `/var/lib/...` state into `/var/lib/subrouter`, and preserves their extra service args.

Useful endpoints:

```text
GET /_subrouter/health
GET /_subrouter/ready
POST /_subrouter/drain
GET /_subrouter/drain-status
GET /_subrouter/accounts
GET /_subrouter/account-status
POST /_subrouter/account-status
GET /_subrouter/account-import
POST /_subrouter/account-import
GET /_subrouter/usage-status
GET /_subrouter/device-usage
GET /_subrouter/sessions
GET /_subrouter/dashboard
GET /_subrouter/transcripts
```

`/_subrouter/health` is liveness. `/_subrouter/ready` returns 503 while the process is draining. `/_subrouter/drain` tells the process to reject new proxy sessions while allowing active sessions to continue; it takes a loopback caller or, in this fork, a configured admin credential: the admin token, or a tailnet identity `--tailscale-auth` admits (`ops/PATCHES.md` §38). `/_subrouter/resume` undoes it, and lifts a quiesce only for a loopback caller; once SIGTERM has begun the shutdown's drain, every resume answers 409. On the daemon's own machine, `subrouter drain`, `subrouter resume` and `subrouter drain-status` do the same with no token. They use the daemon's drain socket, `<state dir>/drain.sock`, a mode-0600 Unix socket that serves only those three and never TCP (`ops/PATCHES.md` §38.1); `SUBROUTER_DRAIN_SOCKET=<path>|off` moves it or turns it off. `GET /_subrouter/account-status` validates only expired OAuth tokens; `POST /_subrouter/account-status` force-refreshes token chains and should be reserved for explicit diagnostics. `GET /_subrouter/usage-status` returns the account usage data rendered by `sr server status <name>`, from the daemon's shared sweep cache. `?refresh=1` asks for a live provider sweep (the CLI does not send it in this fork: each sweep refreshes every account's token, `ops/PATCHES.md` §44), and `?snapshot=1` returns a read-only historical controller snapshot without another provider usage sweep.

For servers that listen on a non-loopback address, set an admin token before exposing account, session, dashboard, or transcript endpoints:

```bash
TOKEN="$(openssl rand -hex 32)"
sudo sr install-systemd --addr 0.0.0.0:31415 --admin-token "$TOKEN"
sr server add team --url http://100.64.0.1:31415 --admin-token "$TOKEN" --default
```

The macOS equivalent is `install-daemon --addr <tailnet-ip>:31415 --admin-token-file <path>`; [docs/tailscale.md](docs/tailscale.md) covers that topology, including why tailnet membership is not itself authorization.

When `SUBROUTER_ADMIN_TOKEN` or `--admin-token` is set, non-loopback requests to sensitive `/_subrouter/*` endpoints must send `Authorization: Bearer <token>` or `X-Subrouter-Admin-Token: <token>`. Loopback stays trusted for ordinary admin endpoints. Account onboarding uses a distinct `SUBROUTER_ACCOUNT_IMPORT_TOKEN`; that token authorizes only `GET` and `POST /_subrouter/account-import` and cannot access admin APIs or proxy traffic.

A server with neither credential configured rejects every account import, including `sr add`. That state is reported as `"account_import": "disabled"` by `/_subrouter/health` and logged as a warning at startup, and `sr doctor` runs the same preflight `sr add` runs against the selected server.

Serving processes accept and refresh only Codex OAuth credentials created by an isolated Subrouter login. This keeps proxy refresh-token chains independent from interactive `~/.codex/auth.json`. After upgrading a local store that contains older accounts without provenance metadata, run `sr codex migrate-isolation` (or add `--device-auth`) once; it enumerates the affected accounts, requires each login to match the expected identity, and leaves the active Codex login unchanged. For a shared server use `sr server sync <name> --all`, or repair an individual hosted credential with `sr account repair <account-id>`. Complete this migration before starting the upgraded serving process: upgraded serving rejects affected credentials immediately rather than continuing to use them until their access tokens expire. `sr status`, `sr doctor` and `sr codex isolation-check` name each local record that still needs it, by its login email (with `(workspace <id>)` added where two records share one), with its reason and the `sr codex add <email>` that fixes it, and print no credential material.

Canary preflight has one explicit quarantine exception for a trusted server-attested account that is known to share the machine's interactive refresh chain but is already excluded from routing. Pass `--allow-shared-active ACCOUNT` to `sr codex isolation-check`, or set the host-local `SUBROUTER_CODEX_ISOLATION_ALLOW_SHARED` environment variable to a comma-separated list. Each entry is a stored key, as `sr list --ids` prints it, or an immutable ChatGPT account ID. A login email works only where it is the stored key, which it is not for an account enrolled with owner claims (`codex-owner-<hash>`). This exception changes only the preflight result; serving still rejects the shared chain before refresh. Keep the selector in private host configuration and never commit it to a public repository.

For a sensitive migration, choose one credential layout deliberately:

- A full isolated production cutover uses `sr codex enroll-isolated` without
  `--only`. It stages the complete account inventory and keeps the legacy
  service independently usable until the routed canaries pass.
- For offline or canary validation only, repeat `--only ACCOUNT` to enroll
  selected accounts. A partial candidate cannot pass the full activation
  preflight. `--only` takes the login email, the stored key, or
  `<email> (workspace <id>)` as the commands print it, as a whole name in any
  case. A name that two records answer to is refused, and the error names
  each record, by a name that selects it alone where one exists
  ([KNOWN-ISSUES.md](ops/KNOWN-ISSUES.md) has the case where none does).
- An ordinary in-place upgrade keeps the original store and uses
  `sr codex migrate-isolation` when needed. It does not provide an independent
  credential rollback guarantee.

See the optional
[rollback-isolated transactional cutover](docs/upgrades.md#transactional-per-user-launchagent-migration)
for the full production procedure.

### Tailnet authentication for self-hosted servers

A server whose port is already restricted to a tailnet by ACL does not need a second credential system on top of it. Start it with `--tailscale-auth` (or `SUBROUTER_TAILSCALE_AUTH=1`) and non-loopback callers are authenticated by their tailnet identity instead:

```bash
subrouter serve --addr 0.0.0.0:31415 --tailscale-auth
sr server add mac-mini --url http://mac-mini.tailnet.ts.net:31415   # no tokens
sr add                                                              # just works
```

Identity comes from this machine's own tailscaled through `tailscale whois`, so it is an assertion about a WireGuard-authenticated peer rather than a claim carried in the request, and account imports are logged with the tailnet user or tags that made them. Narrow it further with `--tailscale-auth-users lawrence@example.com` or `--tailscale-auth-tags tag:dev-workstation`; with neither, every tailnet peer is accepted, which is the point of the mode.

Enabling it closes the unsecured legacy default: a caller the tailnet does not recognize gets only the token path, never open access. Configured tokens keep working alongside it. It is refused together with `--multi-tenant`, because a shared cloud deployment authenticates tenants rather than network peers, and `/_subrouter/health` reports the active mode as `"auth": "tailnet" | "token" | "tenant" | "open"`.

`sr server install <name>` provisions those credentials for you and keeps both sides in step. It reaches a GCP instance through gcloud, and any other machine through SSH:

```bash
sr server add mac-mini --url http://100.64.0.9:31415 --ssh-host worker@mac-mini
sr server install mac-mini
```

On the host it installs this fork's latest release, or the one `--version` names, with `install.sh`, then runs `sudo sr install-systemd` on Linux and `sudo sr install-launchd` on macOS. `install-launchd` provisions credentials into an existing LaunchDaemon rather than creating the service: it writes the tokens to 0600 files owned by the service user, points `SUBROUTER_ADMIN_TOKEN_FILE` and `SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE` at them, and reloads the job. Every other key in the plist is left alone, so a host keeps its supervisor layout, service user, and per-host flags across a credential rotation. Build the service itself with [deploy/macos/migrate-launchdaemon-to-supervisor.sh](deploy/macos/migrate-launchdaemon-to-supervisor.sh) first.

## GCP deployment

See [deploy/gcp/README.md](deploy/gcp/README.md) for the small GCP + Tailscale Subrouter deployment flow.
See [docs/production.md](docs/production.md) for the production checklist before running a shared server.
See [deploy/docker/README.md](deploy/docker/README.md) for hardened local-account and cmux.com team containers.

Transcript recording is off by default. To persist raw Subrouter transcripts, pass a transcript directory:

```bash
subrouter serve --transcripts ~/.subrouter/transcripts
```

To keep every model call without local disk, stream transcripts to an Azure blob container instead: `--transcript-azure-container-url https://<account>.blob.core.windows.net/<container>` (or `SUBROUTER_TRANSCRIPT_AZURE_CONTAINER_URL`) with a create+write SAS in `SUBROUTER_TRANSCRIPT_AZURE_SAS_FILE` (or an account key in `SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE`). When both are set the recorder and `recompress` use the SAS (the key variables are shared with the raw-file syncer and may name another account), and `export`/`verify` use the key. The SAS never needs read, list or delete: every blob name is new.

- **Bodies.** Each agent session gets a segment blob, `bodies/v1/YYYY/MM/DD/HH/<host>/<agent>/<session>/<segment>.zst`: JSON lines of events in independent zstd frames (16 MiB of events each, best level) followed by a seekable-format seek table, staged as 4 MiB blocks while the session runs and committed after 15 idle minutes, one hour, or 256 MiB compressed. Each block carries its Content-MD5, which the service checks; each frame is decoded and compared before it is staged. Bodies are text when they are UTF-8; a request body is a `delta` (copy and insert operations) against one of the session's previous bodies whenever that is smaller, proven to rebuild before it is written, with chains capped at 48 so one call never needs more than that; compressed request bodies (Codex sends zstd) are stored decoded with their encoding and wire SHA-256. Every body carries its SHA-256.
- **Index.** Every model call is one JSON row in `index/v1/YYYY/MM/DD/HH/<host>-<pid>-<n>.jsonl.zst`, written every ten minutes once the segments it points into are committed: time, `client_node`/`client_user`/`client_ip` (tailnet whois, resolved on the writer goroutine and cached; `unknown` when unresolvable), agent, session, provider, upstream, route (`fable-bedrock-primary`, `fable-fallback`, `azure-codex`), `served_by` (from response headers: `bedrock`, `azure`, `anthropic`, `openai`), account and serving account, model, method, path, status, ttfb and duration, input/cached/cache-write/output/reasoning tokens (input is the whole prompt), stop reason, the client's own session and turn ids from its headers (`client_session_id`, `client_turn_id`, for joining to local Claude Code and Codex trajectories) and `session_grouping` (`fallback` when the request named no session), the requested reasoning settings (`thinking_type`, `thinking_display`, `thinking_budget_tokens`, `reasoning_effort`, `reasoning_summary`) and where the response's reasoning went (`thinking_blocks`, visible `thinking_chars`, `thinking_signature_bytes`, `redacted_thinking_bytes`, `reasoning_encrypted_bytes`, `reasoning_summary_chars`; sizes only, nothing is decrypted), request and response SHA-256 and size, and the blob plus byte range of the request (from the first frame its delta chain needs) and of the response. Websocket turns are one row per client message.
- **Bounded.** Events wait in a 256 MiB queue and blocks in a 512 MiB upload backlog; open frames and delta bases are capped at 1 GiB by committing the least active sessions early. Past a cap events are dropped and counted, never waited for; blocks retry with backoff. `/_subrouter/transcript-stats` reports drops, commits, lost segments and backlog.

Query the index in place with DuckDB:

```bash
duckdb -c "INSTALL azure; LOAD azure; CREATE SECRET (TYPE azure, PROVIDER credential_chain, ACCOUNT_NAME 'cmuxmodeltranscripts'); SELECT client_node, model, count(*) AS calls, sum(output_tokens) AS output FROM read_json('az://calls/index/v1/2026/10/*/*/*.jsonl.zst') GROUP BY ALL ORDER BY calls DESC"
```

`subrouter transcripts export --container URL --from 2026-10-15 [--to ...] [--session ID] [--call REQUEST_ID]` rebuilds calls from the index, reading only each row's byte ranges, and writes one JSON line per call (row, request body, response body); `subrouter transcripts verify` checks every rebuilt body against its SHA-256 and fails on any mismatch. Both also replay whole segment files given as arguments. Reading needs a read+list SAS or the account key. `subrouter transcripts recompress --local-dir DIR [--delete]` converts a raw spool written by the local format into segments (deleting each file only after its segments are committed), and `--source URL` converts the old append blobs without touching them; `--dry-run` measures without uploading.

Without a container URL, `--transcripts DIR` writes JSONL files keyed by agent type and session id under `by-agent/<agent-type>/by-session/<agent-session-id>.jsonl`. They include Subrouter metadata, redacted headers, HTTP/SSE body chunks, HTTP/SSE body summaries, and WebSocket message payloads as base64 with byte counts and SHA-256 hashes. Each event includes `agent_type` and `agent_session_id`; Codex events also include `codex_session_id` for matching `~/.codex/sessions` JSONL files. This is intentionally storage-heavy and can contain sensitive request/response payloads. Authorization-style headers are redacted, but bodies are stored in full. The dashboard's transcript list and the GCS and append-blob syncers below apply to this format only.

The synthetic model-catalog session is never recorded. Every Codex client polls `/models` continuously, all of it lands under one session id, and each poll would write the request metadata plus the whole catalog body: on the team server that single file reached 30 GB in two days, dwarfed every real transcript, saturated the upload, and filled the disk. Its responses are still inspected for quota signals; they are just not written down.

When transcript recording is enabled, `/_subrouter/dashboard` serves an internal HTML dashboard over the same Subrouter listener. It shows token usage over time, usage by user email, usage by selected account, session assignments, transcript summaries, and links to sanitized transcript event JSON under `/_subrouter/transcripts/<agent-type>/<session-id>`. Raw internal trajectory JSON with decoded body text is available under `/_subrouter/transcripts/<agent-type>/<session-id>/raw`.

To mirror transcripts to GCS without blocking proxy requests, also pass a `gs://` destination:

```bash
subrouter serve \
  --transcripts ~/.subrouter/transcripts \
  --transcript-gcs-uri gs://bucket/prefix \
  --transcript-gcs-sync-timeout 30m \
  --transcript-local-retention 24h \
  --transcript-max-local-bytes 2GiB
```

Azure blob storage is the other destination, and the only one that works off GCP: the GCS syncer authenticates through the GCE metadata server, so a Mac or a laptop can reach a bucket only by shelling out to `gsutil`.

```bash
export SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE=/var/lib/subrouter/transcript-azure-key   # or SUBROUTER_TRANSCRIPT_AZURE_SAS
subrouter serve \
  --transcripts /var/lib/subrouter/transcripts \
  --transcript-azure-url https://<account>.blob.core.windows.net/<container>/<prefix> \
  --transcript-local-retention 24h \
  --transcript-max-local-bytes 2GiB
```

The Azure syncer writes append blobs, so each byte uploads once. Transcripts are append-only and large (a busy session reaches gigabytes within hours), and re-sending the whole file every interval is how the first version earned "503 The server is busy" from Azure. Before a local file is deleted, the blob is snapshotted server side, which preserves exactly the retired bytes with no upload at all; only a file that was never uploaded is copied the slow way, under `_archive/<path>/<time>-<size>-<hash>.jsonl`. A throttled or failed request is retried with backoff, and one failing file no longer stops the rest of the pass. Uploads are paced at 2 MiB/s by default (`--transcript-azure-max-bytes-per-second`, `0` for no cap). The first backlog upload saturated the host's uplink for hours, and the proxy shares that link: health probes from the tailnet timed out and SSH stalled while gigabytes of transcript went out. Transcripts are background data and the proxy is the product, so the upload yields; the cap still clears more per hour than a busy day of sessions produces. Retention runs before and after the upload pass, because a backlog can occupy the whole interval and a spool that only prunes afterwards keeps growing past its cap the entire time. A file whose blob has not caught up is never retired: the append pass finishes it first.

Both destinations follow the same rules: upload on the background interval, never on the request path, and delete a local file only after the exact bytes exist remotely. The Azure syncer signs its own requests with the storage account key (Shared Key), so the host needs no Azure CLI. A configured destination with no usable credential logs a warning at startup rather than starting quietly and copying nothing.

The daemon uploads with the GCS JSON API on a background interval. Local transcript writes stay on the request path; GCS upload failures are logged and retried later. Local cleanup only runs after a successful GCS sync. Files selected for cleanup are copied to an immutable `_archive/` object before local deletion so future resumed sessions cannot overwrite the only cloud copy.

For best cache behavior, clients should send a stable header per conversation:

```text
X-Subrouter-Session: <conversation-or-thread-id>
```

If that header is missing, Subrouter checks Codex headers such as `x-codex-window-id` and `x-codex-turn-state`, common session headers, query params, and small JSON bodies for `session_id`, `conversation_id`, or `thread_id`.

Subrouter scopes sticky assignments and transcript files by agent type. It infers `codex`, `claude`, or `gemini` from provider session headers, uses the provider name for the API-key providers below (a request to `/qwen-token/...` is scoped to `qwen-token`), and clients can set an explicit namespace:

```text
X-Subrouter-Agent: codex
```

For teammate-level graphs, clients can also send a self-reported user header:

```text
X-Subrouter-User-Email: alice@example.com
```

Subrouter stores the normalized email on the session assignment for up to 30 days after the session's last activity. Proxy logs contain only a truncated SHA-256 `user_hash`, not the email. The full value is available through admin-authorized `GET /_subrouter/sessions`; hosted tenant keys additionally need `manage_accounts`. An administrator can delete the complete assignment and its email with `DELETE /_subrouter/sessions?agent_type=TYPE&session_id=ID`. This is observability metadata, not authentication. To force a selected account, send `X-Subrouter-Account-ID`; Codex API-key labels can omit the `apikey:` prefix, and an API-key account for another provider is identified as `<provider>:<label>`, such as `qwen-token:work`. Subrouter strips `X-Subrouter-Session`, `X-Subrouter-Agent`, `X-Subrouter-User-Email`, `X-Subrouter-User`, `X-User-Email`, `X-Subrouter-Account-ID`, and `X-Subrouter-Account` before forwarding upstream.

Only send this header when storing the normalized email in Subrouter session state and a truncated hash in proxy logs is acceptable under your privacy policy. Protect the admin-gated sessions endpoint and log access accordingly; the value is self-reported and must not be treated as verified identity.

## Codex CLI

`subrouter codex` is a direct Codex wrapper. Use it anywhere you would use `codex`:

```bash
subrouter codex
subrouter codex exec "your prompt"
subrouter codex --version
```

The wrapper is intentionally opt-in. Plain `codex` keeps Codex's normal direct
OpenAI configuration and does not depend on a running Subrouter; `sr codex`
routes that process through the configured Subrouter account pool. A session
started or migrated through the wrapper should be reopened with the directly
copyable `sr codex resume <session-id>` form.

An account word after `sr codex`, such as `add`, `list` or `remove`, is a
Codex account command and never a prompt ([Codex accounts](#codex-accounts)).
To send such a word to Codex, put `--` before it: `sr codex -- list`.

The wrapper launches the child with an authenticated custom provider pointed at
Subrouter:

```toml
model_provider = "subrouter"
[model_providers.subrouter]
base_url = "http://127.0.0.1:31415/v1"
experimental_bearer_token = "subrouter"
wire_api = "responses"
supports_websockets = true
```

Bare `sr codex`, `sr codex resume` and `sr codex fork` put this provider in
their own Codex home, `~/.subrouter/codex-home`, instead of passing it as `-c`
flags. Codex runs a warm shared background server per Codex home, but any `-c`
flag makes it start a cold in-process server on every launch. That home's
`config.toml` is regenerated each launch from yours, plus the provider; settings
Codex saves there from inside `sr codex` (`/model`, dismissed notices, project
and hook trust) are kept unless you change the same setting in your own config.
Every other entry links to your Codex home, so sessions, auth, skills and
plugins are shared with plain `codex`. Launches that need per-launch settings
(`-m`, `-c`, `--profile`, account or user pins, `SUBROUTER_CODEX_BASE_URL`,
the built-in local relay, `exec`) keep the `-c` flags. Set
`SUBROUTER_CODEX_SHARED_DAEMON=0` to always use them.

`sr codex` never edits your own `~/.codex/config.toml` and does not depend on
`~/.codex/auth.json`. This is intentional: an expired or logged-out local ChatGPT credential must not prevent
a request from reaching Subrouter, where the selected pool account is applied.
Do not set a dummy `OPENAI_API_KEY`; the wrapper supplies a non-secret provider
token only for the local hop. Subrouter replaces it with the selected account
before forwarding. Responses and realtime WebSocket requests use the same
route. Resume through `sr codex resume ...` so the provider overrides are
present on the resumed process.

`sr codex` owns its routing overrides. It removes older Subrouter provider,
backend `-c`, and local-provider `--oss` values from a copied or saved command
before adding the selected server, preventing another provider or a retired URL
from overriding the current configuration. Session managers can preserve the
opt-in launcher identity via the exported `SUBROUTER_CODEX_LAUNCHER` and
`SUBROUTER_CODEX_RESUME_COMMAND` variables; their value follows the invoked
`sr`, `subrouter`, or `cx` alias.

Override the subrouter URL with `SUBROUTER_CODEX_BASE_URL` if needed. See [docs/codex.md](docs/codex.md) for details and the custom-provider fallback.

If `SUBROUTER_CODEX_BASE_URL` is not set, the wrapper uses local `127.0.0.1:31415/v1`. To make `sr codex`, Codex Desktop's app-server, and the default `sr` usage view use a remote Subrouter, register and select a named server:

```bash
sr server add team --url http://100.64.0.1:31415 --default
```

For a server reached through Tailscale, record its exact node ID so a MagicDNS
rename does not strand clients:

```bash
sr server add team \
  --url http://current-host.example.ts.net:31415 \
  --tailscale-node-id nEXAMPLE11CNTRL \
  --default
```

Subrouter loads `tailscale status --json`, requires an exact node-ID match, and
only trusts the stored URL when its host is still one of that node's advertised
addresses and its health check passes. Otherwise it rebuilds only the URL host,
tries the node's current MagicDNS name and Tailscale IPs, health-checks the
candidate, and atomically updates the server registry. It never matches a
similar hostname, and discovery is time-bounded and fail-closed. The CLI is
found through `PATH` or the standard macOS Tailscale app bundle; set
`SUBROUTER_TAILSCALE_BIN` only for a non-standard installation.
Replacing a named server with a different `--url` clears its prior node binding
unless `--tailscale-node-id` is supplied again. If discovery for the unpinned
default fails, `sr codex` may use a healthy local daemon under the normal local
fallback policy; an explicit environment pin remains fail-closed.

`sr server add --default` and `sr server use <name>` write these top-level keys in `CODEX_HOME/config.toml`, or `~/.codex/config.toml` when `CODEX_HOME` is unset:

```toml
openai_base_url = "http://100.64.0.1:31415/v1"
chatgpt_base_url = "http://100.64.0.1:31415/backend-api"
experimental_realtime_ws_base_url = "http://100.64.0.1:31415/v1"
```

Use `--no-codex-config` to change only Subrouter's selected server. Use `sr server use local` or `sr server clear-default` to return to the local daemon and rewrite Codex config to `127.0.0.1:31415`.

The server name is only a local nickname. Use whatever matches your setup, such as `team`, `prod`, or `staging`. For a one-off command, set `SUBROUTER_CODEX_SERVER=team`.
Rename a local server nickname with `sr server rename <old> <new>`.

Top-level `sr` account commands follow the selected target. If `sr server use team` is active, `sr add`, `sr add-key`, `sr list`, `sr usage`, `sr pick`, `sr reset`, and `sr remove` talk to that server, and `sr status` shows the local pool and then each configured server's. If the selected target is local, those same commands use the local account store. Commands without a remote-safe implementation fail before editing local auth when a server is selected. Use `SUBROUTER_CODEX_SERVER=local sr <command>` for a one-off local command.

Set `SUBROUTER_CODEX_USER_EMAIL` to attribute Codex traffic to a teammate:

```bash
SUBROUTER_CODEX_USER_EMAIL=alice@example.com subrouter codex exec "your prompt"
```

Force a specific Subrouter account, including an API-key account, with `SUBROUTER_CODEX_ACCOUNT_ID`:

```bash
SUBROUTER_CODEX_ACCOUNT_ID=team-codex-1 subrouter codex exec "your prompt"
SUBROUTER_CODEX_ACCOUNT_ID=apikey:team-codex-1 subrouter codex exec "your prompt"
```

The wrapper always uses the custom `subrouter` provider with WebSockets enabled
and sends `X-Subrouter-Agent: codex`. These variables add
`X-Subrouter-User-Email` and `X-Subrouter-Account-ID`. Subrouter still replaces
outbound credentials before forwarding upstream.

Codex Desktop is separate from the CLI wrapper. Its app-server reads `CODEX_HOME/config.toml`, and its Electron shell reads `CODEX_API_BASE_URL` at process start. See [docs/codex.md](docs/codex.md) for the desktop routing setup.

## Codex accounts

Every Codex account command in the table below can be spelled
`sr codex <verb>`. The bare verb (`sr list`) and the verb-first spelling
(`sr list codex`) are the same command, and so is `cx <verb>`. After
`sr codex`, an account word is read in any letter case, and the aliases `ls`,
`rm`, `use` and `addr` are the commands they stand for. A command that names
both providers, such as `sr codex remove claude work`, is refused and runs
nothing. The answer names the command under each provider that takes it, a
Codex add only with an email or no account, or, for a `--server` spelling of
any verb but `reset`, says only to name one.

With a server selected (`sr server use`, or `SUBROUTER_CODEX_SERVER`), `add`,
`list`, `usage`, `pick` and `remove` act on that server's pool. `switch` with an
account and `import` refuse, and `switch` with no account shows that server's
status. `status` shows this machine's pool and then each configured server's.
`sr codex reset <account>` is not routed: it finds the one daemon that holds
the account by its exact name, and `--server <server>` names one. Bare
`sr reset` is another command, the redeem of a Codex account that is out, and
it follows the selected server (`ops/PATCHES.md` §22, §46, §136).

| Command | What it does |
|---|---|
| `sr codex add [<email>] [--device-auth]` | Signs one account in through a throwaway `CODEX_HOME` and stores it in the selected pool. The email pins who must sign in, and a login as anyone else is refused before anything is stored. The email is the address alone, and `--email <email>` is the same pin. An email one character from a stored login of that pool asks first which one you meant; without a terminal it warns and keeps the email typed. `sr add codex`, `sr add openai`, `sr add chatgpt`, `sr codex addr` and `sr addr codex` are the same add. |
| `sr codex list [--ids]` | Lists the stored accounts. `(not serving)` after the plan marks one the daemon refuses. Where two records share a login email, each is named `<email> (workspace <id>)`, as in `sr status`. `--ids` adds each stored key. |
| `sr codex status [--json]` | Shows the usage tables. |
| `sr codex remove <account>` | Removes one account, named by its whole stored key, login email, display name or API-key label. |
| `sr codex switch [<email>]` | Makes a pool account your own Codex login in `~/.codex`, OpenCode and pi. If the pool was serving the account's login, it no longer does, and the switch says so. An API key keeps serving. `sr codex use` is the same. |
| `sr codex pick` | Switches to the recommended account, at the same cost. |
| `sr codex import` | Stores your own `~/.codex` login as a record. The pool does not serve it. |
| `sr codex reset <name\|email>` | Spends that account's saved reset credit. It does not come back. |
| `sr codex trace <email>` | Shows the account's OAuth refresh breadcrumbs. |
| `sr codex usage [days]` | Shows API-key spend. |
| `sr codex isolation-check [--json]` | Names each record the daemon refuses, with its reason, and changes nothing. |
| `sr codex migrate-isolation [--device-auth]` | Signs each refused record in again, one isolated login at a time. |
| `sr codex attest-legacy [--only ACCOUNT]...` | Proves records stored before isolated logins isolated, without a browser. |
| `sr codex enroll-isolated --retiring-state-dir PATH` | Stages a whole isolated store for a cutover ([docs/upgrades.md](docs/upgrades.md)). |
| `sr codex login`, `sr codex logout` | Run the real Codex CLI against your own `~/.codex`, never a pool account. |

Every other word after `sr codex` goes to the real Codex CLI, with these
exceptions, which start nothing:

- A word that reads as an account command and means nothing to Codex
  (`rename`, `move`, `push`, `upload`, `env`) is answered with one line.
- A single word one letter from an account verb, such as `sr codex ad`, gets
  `Did you mean: sr codex add`.
- An account command after Codex's own options, such as
  `sr codex -m o3 list`, is answered with the command without them.
- `sr codex <email>`, with no other word, shows that account, as `sr <email>`
  does.

To send such a word to Codex as a prompt, put `--` before it:
`sr codex -- move`. `sr codex g`, `sr codex gui` and `sr codex add-key` are
not among the account words, and they reach Codex as prompts. Use `sr g` and
`sr add-key`.

Personal and team ChatGPT workspaces can use the same email. Add each workspace
with a separate `sr codex add <email>` login and select the workspace in the
browser. New accounts use a stable key derived from the provider user ID and
workspace ID. Email is display data. Existing identifiers stay valid, including
after an email change. `sr status`, `sr status --json` and `sr list` name one
email's two workspaces `<email> (workspace <id>)`. Use `sr list --ids` when an
exact stable identifier is needed for a script or removal; `sr list` points at
it only when two names still collide. Adding, refreshing, or repairing one
workspace does not replace another workspace's credentials.

### What an add prints

An add on this machine's pool ends with three lines:

```text
Added Codex account alice@example.com (Plus ($20)) to this machine's pool.
Your own Codex login (~/.codex) was not touched.
See it with: sr status
```

The account is named by its login email, and the plan by the status table's
label, which is left out when the login names none. A Pro login that does not
say which tier prints `Pro`, with no number. Signing in again as an
account the pool already stores says `Signed in again as alice@example.com
(Plus ($20)): this machine's pool has the new login.` When the stored record
was one the daemon refused, the next line is `It was not serving the pool
before, and now it is.` When `sr daemon bind-state` binds this machine's
daemon to another account store, every add on this machine, a first add too,
says after its first line that the daemon serves that store and so does not
serve this account, and never prints the line above. When the binding cannot
be read, the add says nothing about serving. An add to a server says
`✓ Added Codex account alice@example.com (Plus ($20)) to server box.` and that
the new refresh token is stored on the server. A server that already held the
account says `✓ Signed in again as alice@example.com (Plus ($20)): server box
has the new login.` To know, the add reads the server's account list first,
which needs the server's admin token. A team or hosted add says
`to the shared team.` or `to hosted cmux.`, and never says it signed in again.

### An account that does not serve

The daemon serves a Codex OAuth record only when an isolated login made it,
or a server attested it (`attest-legacy`, or a box's attested transfer), and
`~/.codex` does not hold the same refresh-token chain. An API-key record is
never refused. ChatGPT refresh tokens rotate on use, and two holders of
one chain sign each other out. `sr status` prints `not serving` in such a
row's `Status` cell, or its spent meter while one is spent, and one line
under the table for each such account:

```text
alice@example.com does not serve the pool: it is your own Codex login (~/.codex). Give the pool its own login: sr codex add alice@example.com
```

| `not_serving_reason` | The record | The line says |
|---|---|---|
| `personal-login` | Your own login, made by a switch or by `sr import` | `it is your own Codex login (~/.codex)`, or `it came from your own Codex login (~/.codex)` once `~/.codex` holds another account |
| `legacy` | Stored before isolated logins, with no credential origin | `it was stored before isolated logins` |
| `shares-personal-login` | An isolated or attested record whose refresh token is the one in `~/.codex` | `it holds the same login as your own Codex login (~/.codex)` |

For each one, `sr codex add <email>` gives the pool its own login. With two or
more, the last line names `sr codex migrate-isolation`, which signs them all
in again. A `legacy` record can also be proved isolated without a browser by
`sr codex attest-legacy`, which rotates its chain once and so ends every other
copy of it. `sr status --json` gives each local Codex account `serving` and,
while it does not serve, `not_serving_reason`, and leaves it out of
`summary.usable`. `sr list` marks it ` (not serving)`, and `sr doctor` and
`sr codex isolation-check` name it with the same line.

### What a switch costs the pool

`sr switch`, `sr use`, `sr g`, `sr pick` and the digit at bare `sr`'s prompt
copy a pool account into `~/.codex/auth.json`, OpenCode and pi. The record
then becomes your own login, and the pool stops serving it. An API-key record
is left as it is and keeps serving. When `~/.codex`
already holds the login of another pool account, the switch first copies that
login into the account's record, unless the record's own login is newer, and
that record stops serving too. The switch prints one line for each record that
served before it. The line for a record that first copy overwrote is printed
even when the switch is then refused or fails:

```text
alice@example.com is now your own Codex login (~/.codex), so the pool no longer serves it. To give the pool its own login for it: sr codex add alice@example.com
bob@example.com now holds your own Codex login, copied from ~/.codex, so the pool no longer serves it. To give the pool its own login for it: sr codex add bob@example.com
```

`sr import` says the same of the record it makes or overwrites. When this
machine's daemon serves another account store, or the CLI cannot tell which,
neither command prints these lines. `sr switch` refuses an API key of a
provider other than Codex, because `~/.codex`, OpenCode and pi would take it as
an OpenAI key.

A switch writes compatible ChatGPT Codex credentials into these files:

```text
~/.codex/auth.json
~/.local/share/opencode/auth.json      # provider key: openai
~/.pi/agent/auth.json                  # provider key: openai-codex
```

OpenCode uses XDG data home, so `XDG_DATA_HOME` changes its auth path. pi uses `PI_CODING_AGENT_DIR` when set. Existing unrelated provider credentials in those files are preserved.

### Remove an account

`sr codex remove <account>` removes one account from this machine's pool,
named by its whole stored key, login email, display name or API-key label, in
any case. A fragment removes nothing and answers `no account is named "ali";
did you mean alice@example.com? nothing was removed`. A login email that two
workspaces share answers that more than one account has that name, and points
at the IDs `sr list --ids` prints.

With a server selected, the same command removes that Codex account from the
server and prints `Removed Codex account alice@example.com from server box.`
The server must run a build with `ops/PATCHES.md` §136. An older server
refuses the request, nothing is removed, and the command says the server runs
an older build and to update it. For a name the server holds only as a Claude
account, the command says so and names `sr claude remove <name> --server
<server>`. For another provider's key, such as a Qwen Token key, it says that
`sr remove` does not remove that key from a server. It never suggests a
removal on this machine.

`sr claude remove <name> --server <server>` removes only the server's Claude
account of that name, never a Codex one. Against an older server it removes
nothing and says to update the server first. On this machine,
`sr claude remove <name>` takes only a whole profile name too, and a fragment
gets `did you mean <name>? nothing was removed`.

### The account store, and syncing a server

Subrouter has a native Go implementation of the Codex account manager. It reads and writes its account store under Subrouter's data directory:

```text
~/.subrouter/codex/accounts/*.json
```

On first run, Subrouter migrates legacy `~/.codex-accounts` state into `~/.subrouter/codex`. Codex's own active auth file remains `~/.codex/auth.json`.

Server-owned OAuth accounts must be created with fresh logins because Codex refresh tokens rotate. Do not copy local OAuth account files to a server. To compare local OAuth emails with a configured server, validate server refresh-token chains, and reauth missing or invalid accounts on the server, run:

```bash
sr server sync team
```

To only show the diff:

```bash
sr server diff team
```

`sr server sync` prints the plan and asks before opening login. Use `--yes` for unattended sync, `--email you@example.com` to reauth one email, or `--all` to replace every local OAuth email on the server with a new server-owned refresh-token chain. Each login it makes prints the add's lines, and an account the server already held is reported as `Signed in again as <email> (<plan>): server team has the new login.` The server status check may refresh valid server-owned OAuth chains in place because Codex refresh tokens rotate.

Account login first checks the protected endpoint with `GET`, then sends the new credential with authenticated `POST`. It never transfers credentials with SSH, SCP, or gcloud. The server validates and atomically stores the credential, hot-reloads the account pool, and leaves existing HTTP and WebSocket proxy connections running. Use `--device-auth` only when the browser and CLI cannot share a localhost callback, such as a headless or remote shell.

Account-management commands are built into the `subrouter` binary:

```bash
go run ./cmd/subrouter add
go run ./cmd/subrouter import
go run ./cmd/subrouter list
go run ./cmd/subrouter status
sr status
sr plot
```

`sr status` prints one table per provider. The Claude and Codex tables give each account's week and Fable meter as percent left, the time to its weekly roll, its saved resets, and one Status cell, which prints the router's own verdict where the row carries one. The plan, with its monthly price, is in the title when every account shares it. [ops/OPERATING.md](ops/OPERATING.md#read-sr-status) explains each column (PATCHES §113).

[The table above](#codex-accounts) lists the Codex account commands. The older `subrouter cx <command>` form remains as a compatibility alias.

### Claude profiles

Claude profiles are also native Go and use the same Subrouter store:

```bash
sr add claude <profile>                 # 1-year setup token (default)
sr add claude <profile> --token -       # paste an existing setup token on stdin
sr claude login <profile>               # classic browser OAuth login (refresh token)
sr claude addr [<profile>] [--new]      # this fork: same as `sr claude login` ("add refresh")
sr claude move <profile> [<server>]     # this fork: MOVE to a server (upload, verify, drop local)
sr claude push <profile> [<server>] [--copy]  # copy a setup token to a server; a refresh token MOVES
sr claude rename <old> <new>            # this fork: re-label a local profile
sr claude remove <profile> [--server <server>]  # the whole name; --server: only that server's Claude account
sr claude list
sr claude switch <profile>
sr claude env [<profile>]               # CLAUDE_CONFIG_DIR export for that profile (default: active)
sr claude run <profile>
sr claude proxy [claude args...]
```

`sr add claude` runs `claude setup-token`, which mints a Claude subscription
access token that is valid for one year and has no refresh token. Paste the
printed token at the prompt (or pass it with `--token <token>` / `--token -`);
Subrouter verifies it against Anthropic, records the expiry, and stores it
without ever calling the OAuth refresh endpoint for that profile. `sr claude
list`, `sr add claude`, and server status print the expiry date, warn inside
the last 30 days, and name the re-add command once the token has expired,
because a setup token cannot renew itself. `sr claude login` (or `sr add claude
--oauth`) is the earlier flow: Claude Code's browser OAuth writes a refreshable
credential and the profile name defaults to the account email. Profiles created
that way keep refreshing exactly as before; the two kinds coexist in one store
and one server pool.

In this fork a refresh-token profile is never left in two places (every refresh
rotates the token, and the second holder dies): `sr claude login`/`addr` never
copy, `sr claude push` on such a profile MOVES it, and `sr claude move` is the
explicit move. A setup token is still copied. See `ops/PATCHES.md` §22.

On a machine with `remote.key`, `sr claude login`/`addr` moves the new login to
the one configured server that already holds a Claude account of that name, as
`sr claude move <profile> <server>` would. A dead copy there counts, so this is
how a server's account is signed in again from this machine. When two or more
servers hold the name, nothing is sent and the move to each is printed. A
server that does not answer within 15 seconds is named and not checked. See
`ops/PATCHES.md` §109.

Both verbs take the server to send to. With no server named, they go to the
default server, else to the only configured one. With two or more and no
default, they send nothing and print the command for each server. See
`ops/PATCHES.md` §108.

`sr claude addr`, `sr claude login` and `sr claude add` with a name that would
make a NEW profile ask first when the name is one character from an existing
Claude account, this machine's or, with `remote.key`, a configured server's:

```text
"alce@example.com" is one character from "alice@example.com", a Claude account on server box2.
Did you mean "alice@example.com"? [Y/n]
```

Enter or `y` carries on as the existing name, so the login moves to the server
that holds it. `n` creates the new profile. Without a terminal the add is
refused and creates nothing; add `--new` when the name really is a new
account. `--new` on a name this machine already holds is refused. Names that
differ only in their digits, such as `box2` and `box12`, are not asked about.
A name that differs from a server's account only in letter case is asked about
too, with its own first line:

```text
"Alice" differs only in letter case from "alice", a Claude account on server box2.
Did you mean "alice"? [Y/n]
```

A name this machine holds in another letter case signs that profile in again,
and `--new` on it is refused. `--new` skips the question. `--new` on a browser
login, `sr claude addr`, `sr claude login` or `sr claude add --oauth`, with a
name a server holds exactly is refused before the browser opens, since that
login would move to the server:

```text
--new: server box2 already has a Claude account named "alice"; nothing was created. The same command without --new signs that account in again there.
```

With two or more such servers the line names them all and ends at
`nothing was created.` A setup-token `sr claude add <name> --new` is not
refused there. See `ops/PATCHES.md` §136.

`sr claude list` reports only isolated local managed profiles and their local
login state. `sr claude run <profile>` launches one of those profiles directly
and refuses to start Claude when its local login is unavailable. Bare
`sr claude` chooses an initial account preference and launches through the
selected Subrouter server's pooled Claude accounts; `sr claude proxy` does the
same without the picker, and `sr claude proxy --account <profile>` pins one
server-pool account with no failover. Server-pool availability is separate from
local managed-profile login state, so the same label can be usable in
`sr status` while `sr claude list` says its local profile is not logged in.
Remote server-pool launches need neither local Claude profiles nor a local
Subrouter daemon; Claude arguments such as `--resume <session-id>` pass through
unchanged.

Every one of those launches runs Claude Code with `CLAUDE_CONFIG_DIR` at a
profile or proxy directory, which hides `~/.claude/settings.json`. Its hooks,
permissions, status line and other settings therefore ride in the private
`--settings` file Subrouter already passes, minus every routing and provider
env key (`ANTHROPIC_BASE_URL`, the auth tokens, `CLAUDE_CODE_USE_BEDROCK` and the
rest, in any letter case) and the credential-source settings (`apiKeyHelper`,
`awsAuthRefresh`, `awsCredentialExport`, `gcpAuthRefresh`, `forceLoginMethod`,
`forceLoginOrgUUID`). A single-value setting the profile directory's own
settings.json sets (a `/config` change made in that session) keeps the
profile's value. A launch with no profile already reads `~/.claude` and gets no
copy, and neither does one given `--setting-sources`.
`SUBROUTER_CLAUDE_USER_SETTINGS=0` turns the merge off: Claude rejects a whole
settings file when one field fails its schema, so a broken user file would
otherwise fail a routed launch. New profile and proxy directories also link
`plugins/` to `~/.claude/plugins` instead of downloading the marketplace again,
and `sr claude proxy` homes link the user's `skills`, `agents`, `commands`,
`CLAUDE.md` and `keybindings.json` wherever the home has nothing of its own
there (an empty first-run directory is kept beside the link as
`<name>.subrouter-local`). Before each `sr claude proxy` launch, folder trust you
accepted in your own Claude (`hasTrustDialogAccepted` and the project onboarding
flags in `~/.claude.json`, or `$CLAUDE_CONFIG_DIR/.claude.json`) is copied into
the proxy home's `.claude.json`. Only accepted flags move, an explicit `false`
there is kept, and your own `.claude.json` is only read, so trust granted inside
a proxy session stays in that proxy home.

Overload (Anthropic 529 or another 5xx) should be rare and brief, and it is
API-wide, so Subrouter retries it twice on the session's own account, where
its prompt cache lives (after about 1s and 2s, longer if the response carries
a Retry-After, up to 10s). What happens next depends on the status
(`ops/PATCHES.md` §27, §58): a 529 is passed to Claude Code, which
retries it itself. A 500, 502, 503 or 504 from a pool account is held instead:
the daemon keeps the client waiting and runs the whole turn again (selection,
token refresh, failover, and the two retries above each time) with backoff,
for up to 8 minutes by default (`--hold-deadline`, `SUBROUTER_HOLD_DEADLINE`;
0 turns the hold off), and Claude Code sees the 5xx only if the hold gives
up (its deadline, or a full hold). A session whose prompt cache is warm on an
account (a peer account it is held on, or its local account) is held the same
way when that account's peer or upstream cannot be dialed, so an outage does
not move it to a cold cache. A hold that ends first (its deadline, a full
hold, a drain or a quiesce) answers 502, Claude Code retries it, and the retry
is held again: the session waits across retries until its account answers. A
turn that a spent pool cannot serve while no peer can be reached is held the
same way, and answers 502, not the pool-exhausted 503. A session
held on a peer moves only once that peer is found down, as a refugee. Refugees
spread across the accounts of the other peers, the one with the most free
refugee slots first, each up to the refugee cap the account's owner publishes
(see below), and never go back. One turn of a session places it at a time;
another that comes meanwhile waits and then follows it. An account with an
open admission queue takes 4 when its owner publishes no cap or runs with
`SUBROUTER_PACED_ALLOWANCE=0`.
A local account takes one only when every other peer is found down, full, or
not an option. While another peer cannot be asked, or with no slot anywhere,
the session keeps its hold and waits. A session's held turns give up an hour
after its last answered turn, when an idle session goes unlinked
(`SUBROUTER_STRANDED_GIVE_UP`; 0 is no limit), or, on a spent pool, an hour
after its first held turn, with a 503 and
`X-Subrouter-Reason: stranded_gave_up`. This 503 and a spent pool's tell a
session to wait at most a minute in `Retry-After`, so a session running with
`CLAUDE_CODE_RETRY_WATCHDOG` sends the turn again a minute later. The spent
pool's body still names the real wait. A peer daemon gets the whole wait
(`SUBROUTER_CLIENT_RETRY_AFTER_MAX`, default `60s`; `0` sends every caller the
whole wait; `ops/PATCHES.md` §78). A
session a peer held then waits for room. Restarted, its next turn goes home if
that peer answers, though it was found down. Otherwise it is placed as a
refugee, and a home peer that is not found down keeps it off the local
accounts, as any other peer does. With nowhere to go it gets the same 503 at
once. Once placed it no longer waits. A store that cannot be written leaves
the wait with the running process. Any other session is unlinked, and its
next turn is placed as a new session (`ops/PATCHES.md` §67). A spent pool's
chain of held turns also ends when one of its turns is answered, when a hold
of it ends with a box's own 503 or a client that left, and after the hold
deadline and 2 minutes with no held attempt. The session
store keeps the chain with the session's assignment, so a restart carries it
on; a session with no assignment, or whose store cannot be written, keeps it
in the running process. The public listener never holds. Upstream's 8-minute same-account ladder, its
`SUBROUTER_CLAUDE_OVERLOAD_*` settings, the `X-Subrouter-Retry` header,
`sr claude --retry-interval/--retry-max-wait` and its opt-in reroute are not
part of this fork. If you really want to move a conversation, start or fork a
new session (it is placed fresh), or launch with
`sr claude proxy --account <profile>`. Codex capacity errors follow a
different rule: the Codex account failover is on unless
`SUBROUTER_CODEX_OVERLOAD_FAILOVER=0` (`ops/PATCHES.md` §27); see
[docs/codex.md](docs/codex.md#selected-model-is-at-capacity).

A Claude account's week is spent on pace (`ops/PATCHES.md` §72).
The daemon measures each local account's weekly burn per live session over
the last two hours. A session is live while one of its requests is admitted
and in flight. A request waiting in the admission queue burns nothing, so it
does not count. In
its burndown window (within a day of its weekly roll; for an account
holding a saved weekly reset, once under a quarter of its week is left; or
early, on its pace, below) an
account normally takes at most 4 live sessions, fewer as its budget runs out.
When the budget left over the hours left needs more live sessions than that,
it takes them, up to 20. An account with no measured burn is sized on 1.5
points of the week an hour per live session (`burn_source=default` in the
log): 17% left 1.5 hours from the roll takes 8, not 3. That default needs a
current usage reading with a 5h window, because the 5h brake is what stops a
wrong guess. A stale reading, or an account with no 5h meter, keeps the taper
until its burn is measured.
`SUBROUTER_PACED_SESSION_CEILING` (1 to 64, default 20) sets that ceiling.
It counts one account's live sessions across all its models, not per model.
It caps only the raise. It never lowers an account below its taper, so a ceiling
of 2 leaves an account that the taper allows 3 at 3. A
non-quota 429 holds the account at no more than 4 for 15 minutes. A request
waiting at the account's admission gate does not: the gate tunes its own
limit, and the closed queue below stops a backlog. Lowering the allowance
only stops new sessions; a session already on the account stays. Each change
is logged as `paced allowance` with its inputs. `SUBROUTER_PACED_ALLOWANCE=0`
turns the raise off: a burndown account keeps the taper of at most 4
sessions, and every account takes 4 refugees. It does not turn off the closed
queue below. `SUBROUTER_PACE_WASTE_THRESHOLD` sets, in points of the week
(default 5), the projected waste at the roll that the log line reports as
`danger=true`, and that starts the early burndown below.

An account whose own measured burn would leave more than that unspent at its
roll drains early, from 72 hours before the roll (`ops/PATCHES.md` §110). It
joins the burndown window behind every account that rolls sooner, and ahead
of the accounts chosen for a saved reset and every steady account. When the
sessions it takes burn fast enough to spend its week by the roll, it leaves
the window, and its sessions stay. It needs a current reading and 30 minutes
of its own readings, so an unmeasured account stays out. A peer's account
drains early only on the peer's own verdict. An account chosen for its week
reset never does. One chosen for its Fable reset does on every pool but the
Fable pool, while its Fable meter is not behind its week (`ops/PATCHES.md`
§111). `srq pool` shows it as `burndown·pace n/m`.
`SUBROUTER_EARLY_DRAIN=0` turns it off, and `SUBROUTER_EARLY_DRAIN_HOURS`
(25 to 168) moves the 72 hours.

A new session counts as live on the account it is placed on from the moment
the daemon chooses that account, not only once its request is under way
(`ops/PATCHES.md` §117). The daemon makes one choice at a time, each on the
counts with every placement already made, so twenty new sessions started at
once fill a burndown account to its allowance and the rest go to the next
accounts in drain order. A daemon counts its own placements on a peer's
account on top of the peer's last usage body, and the peer judges each turn
it is sent the same way on its own counts.
`SUBROUTER_PLACEMENT_LIVE_AT_CHOICE=0` turns this off.

Each account's owner also publishes how many warm refugees the account takes,
so a refugee goes dark before it drains the account it moved to: one per 10
points of the week left above the owner's reserve, as the usage meter last read
it (30% takes 3, 9% takes none), and in its burndown window at least one per
5 points scaled to the hours left (20% with 12 hours left takes 8). An account
whose week is unknown, a daemon too old to publish the cap, or any account with
`SUBROUTER_PACED_ALLOWANCE=0`, takes 4. An account with a closed queue takes
none, whatever that switch says. Each refugee that stops counting on its
account is logged once as `refugee went dark`, with the points its account lost
while it stayed.

Once any model's admission queue on an account holds `closed_queue` waiting
requests (`admission.json`, default 16), the account takes no new session and
no refugee until the queue drains below it.
It publishes `new_session.reason` `queue_closed` with a refugee cap of 0, a
peer's targeted new session gets 409 `queue_closed`, and a local new session
goes to another account, or gets the 503 `pool_exhausted` when none is left.
Sessions already on the account stay and wait in its queue. A turn may still
spill onto a closed account when its session keeps its pin, but a spill that
would move the session there does not. This closure is a
switch of its own, independent of `SUBROUTER_PACED_ALLOWANCE`: `closed_queue`
0 in `admission.json` turns it off, and the daemon applies the file within
seconds, with no restart (`ops/PATCHES.md` §70).

For manual client configuration, authenticate to the Subrouter proxy rather
than exposing an upstream Claude OAuth token. A trusted local or legacy
single-tenant server accepts the non-secret placeholder `subrouter`:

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

For a tenant-scoped shared server, put the tenant key in the URL path and use
the same key as the auth token:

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

Remote tenant servers must use HTTPS unless they are reached over a verified
Tailscale address. Plain HTTP is allowed only on loopback or after Subrouter
verifies and pins the destination to a loopback or tailnet IP; a `*.ts.net`
name alone is not trusted. Because `/t/<key>` contains a credential, URL logs
and diagnostics must redact that path segment. The
`X-Subrouter-Agent: claude` marker remains required as the agent discriminator;
it does not replace the tenant path or token. `sr claude proxy` sets all three
routing values correctly from the selected server.
Subrouter then selects a Claude OAuth account from its own store, strips client
auth before forwarding, and adds the OAuth beta header. Subrouter keeps the same
Claude conversation pinned to the same Claude account while it is warm, and
forwards the client `Anthropic-Beta` values and request body `cache_control`
blocks unchanged.

A Claude Code subagent sends its session's id, but it has its own
conversation and so its own prompt cache. When its model's pool differs from
the session's main model (the pool of the session's last main-thread model
turn), Subrouter places it as a conversation of its own, named
`<session id>:agent-<agent id>`: its first turn is ranked as a new session's,
on its own model's pool, here and on every peer, and its later turns stay
where it went. The main thread does not move. A subagent on the main model
rides with its session, as before. `/_subrouter/sessions` lists such a
subagent with `parent_session_id` and `agent_id`, and
`SUBROUTER_SUBAGENT_OWN_PLACEMENT=0` turns this off (`ops/PATCHES.md` §115).

A Fable turn spends a Claude account's Fable meter and its week; an Opus or
Sonnet turn spends the week alone. So an account whose Fable meter is read
and not spent holds back the share of its week that meter still needs, and an
Opus or Sonnet turn goes to an account at or under that line only when every
account that can take it is. A warm session there moves once when another
account can take the turn. It is never refused for the line alone, the line
lifts in the last 24 hours before the weekly roll, and `srq pool` flags such
an account `FABLE-HELD`. `SUBROUTER_FABLE_WEEK_HOLD=0` turns this off
(`ops/PATCHES.md` §118).

Prompt caching does need one client setting. `ANTHROPIC_AUTH_TOKEN` makes Claude Code behave as an API-key client, and an API-key client asks for the 5-minute prompt cache on the main thread; a signed-in subscriber gets the 1-hour cache by default. Without `CLAUDE_CODE_PROMPT_CACHE_TTL=1h`, every pause longer than five minutes re-writes the whole conversation prefix (measured 2026-09-24: zero 1-hour cache tokens through Subrouter until the variable was set). So every Subrouter writer and launcher (`sr setup`, `sr claude`, `sr claude push`, the storage/server switches, `claudemode`) sets `CLAUDE_CODE_PROMPT_CACHE_TTL=1h`, unless you already chose a TTL: an existing `CLAUDE_CODE_PROMPT_CACHE_TTL` (any value, even empty), `FORCE_PROMPT_CACHING_5M`, or a top-level `promptCacheTtl` in the same settings file is left alone. Nothing is written either while the environment a writer runs in holds your own export, `FORCE_PROMPT_CACHING_5M` (any value) or `CLAUDE_CODE_PROMPT_CACHE_TTL` with a value other than `1h`: for a terminal launch Claude Code applies settings.json `env` over the environment it started with, so a written `1h` would beat the export. Such an export reaches only launches from a shell that has it; the desktop app and GUI-launched IDEs never see it and get the 5-minute default. An exported `1h` is no conflict, so it is written anyway and reaches every launch. A writer run inside a Claude Code session (`CLAUDECODE` set) ignores exported values altogether: that environment carries every settings file's `env` and the `1h` that `sr claude` injects, and cannot be told from your shell. (`sr claude` itself only adds the key to the environment of the Claude Code it launches, and never over a value already there.) Subagents are not changed (`CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL` stays unset, so they keep 5m: a 1-hour cache write costs 2x base input, a 5-minute one 1.25x). A `promptCacheTtl` in a project or managed settings file is invisible to these writers, and the env value they write beats it; to override, set `env.CLAUDE_CODE_PROMPT_CACHE_TTL` in the user `settings.json` the writer wrote (`~/.claude/settings.json`, or the profile's `settings.json`) to the value you want (every writer keeps an existing value, even an empty one).

Subagents are a separate setting, and Subrouter leaves it to you. Claude Code's subagents, workflow agents and background helpers ask for the 5-minute cache unless `subagentPromptCacheTtl` is `"1h"` in `settings.json` (or `CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL=1h` is in the environment). On a subscription, set it: a 1-hour write moved the usage meters the same as a 5-minute write in three measurements, and one pool spent 24% of a week, counted at list prices, on turns that rewrote a cache that had expired (`ops/PATCHES.md` §137). No Subrouter writer or launcher touches that key.

Tool search is handled more narrowly. Claude Code turns it off whenever `ANTHROPIC_BASE_URL` is not a first-party Anthropic host, because most proxies drop `tool_reference` blocks; with it off, deferred tools (the desktop app's session tools, MCP tools) are unreachable and every MCP schema is loaded into context up front. Subrouter forwards the request body and the client's `Anthropic-Beta` values unchanged, so `sr claude` adds `ENABLE_TOOL_SEARCH=true` to the environment of a routed Claude Code it launches (never over a value already there, never to a direct profile launch; any settings.json value still wins), and the writers that route a Subrouter profile directory (`sr claude push`, `sr account import` for a profile) write it into that profile's `settings.json` unless the file already has the key. Nothing writes it into your own `~/.claude/settings.json` (or `$CLAUDE_CONFIG_DIR`): that is the file a plain `claude` reads, and `sr setup`, the storage/server switches and `claudemode` leave the key out of it until the routed-session check in `ops/PATCHES.md` §29.9.1 has been signed off. Set it there yourself if you want it for plain `claude` launches.

Gemini has its own `sr gemini` namespace and store scaffold so future routing
cannot collide with Codex or Claude state. It is not currently a routed
provider or a native launcher.

## API-key providers

Beyond Codex and Claude, Subrouter routes a set of providers that authenticate
with an API key. Each one owns a path prefix, so a client picks a provider by
the URL it calls and Subrouter replaces the outbound credential with whichever
account it selects:

The [provider adapter matrix](docs/provider-adapters.md) distinguishes a server
route from a dedicated native-CLI launcher and records which paths have live
account validation. A server adapter does not by itself change how the vendor's
CLI is launched.

| Prefix | Provider | Default upstream |
|---|---|---|
| `/kimi` | Kimi For Coding | `https://api.kimi.com/coding/v1` |
| `/zai` | Z.AI coding | `https://api.z.ai/api/coding/paas/v4` |
| `/openrouter` | OpenRouter | `https://openrouter.ai/api/v1` |
| `/deepseek` | DeepSeek | `https://api.deepseek.com` |
| `/together` | Together AI | `https://api.together.ai/v1` |
| `/fireworks` | Fireworks AI | `https://api.fireworks.ai/inference/v1` |
| `/opencode-zen` | OpenCode Zen | `https://opencode.ai/zen/v1` |
| `/grok` | xAI Grok | `https://api.x.ai/v1` |
| `/qwen` | Model Studio Coding Plan | `https://coding-intl.dashscope.aliyuncs.com/v1` |
| `/qwen-token` | Model Studio Token Plan | `https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1` |
| `/qwen-anthropic` | Token Plan, Anthropic protocol | `https://token-plan.ap-southeast-1.maas.aliyuncs.com/apps/anthropic` |

Each has a `--<name>-upstream` flag for a different region or a gateway; the
Anthropic-protocol Token Plan route uses `--qwen-anthropic-upstream`. Add a
key with the provider named, or it is stored as a Codex account and forwarded to
OpenAI:

```bash
sr add-key --provider qwen-token
```

Aliases are accepted where a provider is named: `glm` for Z.AI, `xai` for Grok,
`dashscope` for the Coding Plan, `tokenplan` for the Token Plan, `together-ai`
for Together, `fireworks-ai` for Fireworks, and `zen` for OpenCode Zen.

DeepSeek, Together, Fireworks, and OpenCode Zen use the same account lifecycle
as the other API-key providers. Add more than one key under the same provider
to enable sticky-session failover when a key returns 429:

```bash
sr add-key --provider deepseek
sr add-key --provider together
sr add-key --provider fireworks
sr add-key --provider opencode-zen
```

Their client base URLs are respectively `/deepseek/v1`, `/together/v1`,
`/fireworks/v1`, and `/opencode-zen/v1` beneath the Subrouter origin. Cursor
and GitHub Copilot subscription credentials are not included in this API-key
support. Cursor's public API manages Cloud Agents rather than exposing raw
inference, and its CLI has its own authentication flow
([API](https://cursor.com/docs/cloud-agent/api/endpoints),
[CLI auth](https://docs.cursor.com/en/cli/reference/authentication)). The
Copilot SDK speaks JSON-RPC to a Copilot CLI agent/session server rather than an
OpenAI-compatible subscription endpoint
([compatibility](https://docs.github.com/en/copilot/how-tos/copilot-sdk/troubleshooting/compatibility),
[authentication](https://docs.github.com/en/copilot/how-tos/copilot-sdk/auth/authenticate),
[SDK](https://github.com/github/copilot-sdk)). Subrouter therefore does not
claim it can import or fail over either product's subscription.

`sr status` groups these under their own provider rather than under Codex. Kimi
OAuth subscriptions report their independent 5-hour and weekly windows and
reset times from Kimi's usage endpoint. The condensed API-key rows report key
health and only quota data the provider actually exposes.

The Antigravity CLI exposes one fixed Keychain login and no account selector.
See [the native AGY runbook](docs/antigravity.md) for the safe profile and
acceptance procedure.
Subrouter turns that slot into an explicit import source: sign plain `agy` into
an account, run `sr agy add <label>`, and repeat for each account. Each import
is validated by an OAuth refresh and stored as an isolated, independently
refreshable router profile; the vendor Keychain item is never changed by import.
`sr agy` launches native AGY using a pooled local profile, while
`sr agy --account <label-or-email>` pins one process. Direct
`GEMINI_API_KEY` and Application Default Credentials are separate supported
authentication paths, not additional selectable OAuth profiles
([install](https://antigravity.google/docs/cli/install/),
[headless auth](https://antigravity.google/docs/cli/headless/),
[enterprise](https://antigravity.google/docs/enterprise/)).

Plain `agy` remains the vendor's supported direct CLI. The current AGY release
does not expose a reliable transparent proxy hook: explicitly setting its only
endpoint override changes vendor behavior even when that override names
Google's normal endpoint. Native `sr agy` therefore uses process-scoped
Keychain profile switching rather than endpoint rewriting. The selected
identity is verified after switching, and the prior slot is restored on exit;
pooled selection applies between launches, never by changing an existing
process. Only the explicit `sr agy add` command transfers a validated
credential to the selected self-hosted router through its protected
account-import endpoint. `sr status` reports each managed profile as
`ready`, `active`, or `error`. When Google's read-only OAuth services expose
telemetry for that exact profile, it also reports the provider-verified email
and plan plus independent Gemini and Claude/GPT quota pools. Named 5-hour and
weekly buckets retain their own remaining percentage and reset; missing or
disabled buckets stay unknown, and one exhausted family never collapses the
other. Older accounts that expose only per-model quota retain each exact model
as its own routing pool; compact Use names the most constrained known model
without guessing it into a 5-hour or weekly cadence. Telemetry is
bounded and account-specific; Subrouter does not scrape the AGY TUI or attach a
managed profile to an unrelated host language-server login. The server adapter
retains isolated account selection, family-aware scheduling, OAuth refresh, and
hard-pin semantics for compatible clients. Plain `agy` uses the current
Keychain login directly. If the host or process is hard-killed during a native
launch, rerun `sr agy recover` before launching again; the swap journal restores
the prior Keychain slot without touching the live server.

For backward compatibility, a router with no managed Antigravity profiles
continues serving its historical host Keychain login. The first successful
`sr agy add` retires that singleton from new routing and makes the explicit
managed inventory authoritative; this avoids adding the same refresh chain to
the pool twice.

Subrouter rejects the same refresh grant under two labels and preserves that
grant identity when Google rotates the stored token. It deliberately does not
trust unsigned JWT claims to decide account identity. Two independently
authorized grants for the same Google user cannot be proven equivalent from
AGY's credential format and may therefore be stored under distinct labels.

Native proxy launchers preflight the selected router before starting the vendor
CLI. Hosted or otherwise lease-required routers are rejected until Subrouter has
a native-launcher session-lease client; local and ordinary self-hosted routers
remain supported. New sessions keep provider-and-working-directory affinity.
Kimi's workspace-relative `--continue` operations keep that same affinity;
Qwen deliberately rejects continue and resume operations, as detailed below.
An explicit Kimi session ID instead keeps provider-and-session affinity across
working directories, without reading vendor session files.

Kimi's CLI owns one global OAuth login, while Subrouter can keep additional
subscription logins in isolated profiles without switching or rewriting that
global credential. The global CLI login appears in `sr kimi list` as
`not routed`; `sr status` shows only independently authorized profiles that the
proxy can safely refresh. This prevents a serving daemon from redeeming the
CLI's rotating refresh-token chain and silently signing the interactive client
out. Kimi does not expose the account email, so give each managed profile a
recognizable local label:

```bash
sr kimi login work
sr kimi login personal
sr kimi list
sr kimi remove personal
sr kimi -p 'Summarize the current changes'
sr kimi --account work -p 'Review this workspace'
sr kimi --session <session-id> -p 'Continue the routed session'
```

The labels are the management and status names; Subrouter does not infer an
email or account name from undocumented token contents. Each profile refreshes
atomically and is independently schedulable; `active` means a persistent session
is assigned, `rec` is the next eligible profile, and `ready` means authenticated
with quota but currently idle.
Plain `kimi` remains direct and interactive. Each routed `sr kimi -p` launch
gets a fresh private `KIMI_CODE_HOME` containing only a routed model config, so
Kimi does not automatically load the user's provider catalog, OAuth token, or
other global Kimi settings. This is configuration isolation, not an OS sandbox:
the child still runs as the user and has the user's ordinary filesystem access.
The child links only the validated `sessions/` directory and
`session_index.jsonl`, so existing and newly written sessions remain resumable
without copying or rewriting the rest of `~/.kimi-code`. Cleanup removes only
the child-local tree and never follows those links. Routed Kimi uses the common
`kimi-for-coding` model with a 262144-token context for both managed OAuth and
verified coding-key accounts, forces the same routed model for subagents, and
disables auto-update for the child. Credential/provider control,
migration/update, and long-lived server modes (`login`, `provider`, `migrate`,
`upgrade`, `update`, `acp`, `web`, and `server`) are rejected;
use plain `kimi` for those direct operations.
Kimi 0.39.0 registers credential/provider and server-launching slash commands
inside the interactive TUI and exposes no supported config or environment
denylist for them. Routed interactive launches therefore fail closed. Prompt
mode does not start that TUI dispatcher, so `-p` remains supported for new
sessions and with an explicit `--session`/`--resume` ID or `--continue`.
New sessions and `--continue` use the working-directory assignment; an explicit
session ID uses the same pooled assignment from any working directory.
This session-link boundary currently requires macOS or Linux; `sr kimi` fails
closed on Windows while plain `kimi` remains available there.
The default routed prompt is pooled and may fail over. `sr kimi --account work -p ...` pins
that child to the exact routed profile or key with no account failover; bare
`--account` opens a pinned-account picker. This per-launch pin does not change
the global recommendation or the corresponding pooled session assignment. `sr kimi
proxy` remains an explicit alias. Put
vendor arguments after `--` when they could be confused with wrapper options.
Kimi Code subscription API keys can also be added with
`sr add-key --provider kimi`. Kimi documents that every device and API key under
one membership shares the same quota, so extra keys are failover credentials,
not additional quota pools. The current API-key response does not expose a
verified membership owner identity; use distinct labels and do not assume two
keys represent separate subscriptions.

For each Qwen Token Plan account, authorize the Alibaba console once:

```bash
sr qwen login --console-account you@example.com qwen-token:large-plan
```

Subrouter supplies the selected key to Bailian CLI, opens the international
Alibaba browser flow, and stores the resulting console credential in an
account-isolated profile. The optional sign-in label becomes the account name
because Alibaba's console API exposes a stable billing instance ID but not the
login email. If two keys share that label, their saved labels are appended to
keep the rows distinct. Browser approval is the only manual step. Afterwards
`sr status` reports the vendor-owned Lite/Pro plan and every rolling-window
percentage and reset time Alibaba actually returns. A window omitted by Alibaba
is omitted from the table rather than displayed as empty or inferred. `auth ok` means
the vendor accepted that key for its authenticated model-list endpoint; it does
not claim that a generation was spent or that quota remains. Other vendors
remain `not exposed` when no quota API is available.

The console credential is used only for optional quota telemetry and currently
contains an Alibaba access token, not a refresh-token chain. If Alibaba returns
`BailianGateway.Login.NotLogined`, routing with the stored model key remains
valid while the status row says `login needed`; repeat `sr qwen login` for that
account to restore telemetry. This is separate from model-key health and does
not disable the account for routing.

Store multiple Qwen accounts with distinct labels; each key remains a separate
schedulable account while the Token Plan's two protocol routes share that pool:

```bash
sr add-key --provider qwen-token  # enter label "large-plan"
sr add-key --provider qwen-token  # enter label "small-plan"
```

Those saved labels remain the unique management identifiers; reusing one
updates that account instead of creating a second one. `sr status` normally
shows the friendlier console login, while list/remove commands use the same
provider-qualified saved labels as other Subrouter accounts:

```bash
sr list
```

Adding a key targets the selected serving server. With a server selected,
`sr remove` removes only a Codex account there, an OAuth login or an OpenAI
key. It does not remove a Qwen Token key from a server, because the route
removes only the stored record and would leave the key's console credential
behind. On this machine, `sr remove qwen-token:<label>` removes the key and
its console credential. Removal takes that whole provider-qualified name. The
bare label removes nothing and answers
`did you mean qwen-token:<label>? nothing was removed`.

Launch Qwen Code through the selected Token Plan pool with:

```bash
sr qwen
sr qwen --model qwen3.8-max
sr qwen --account large-plan
```

Plain `qwen` remains direct. The proxy launcher keeps the normal Qwen session
store but forces Qwen's `--bare` mode for the routed child, so saved settings,
extensions, skills, and MCP servers are not loaded. This is stronger than
setting `OPENAI_BASE_URL`: Qwen deep-merges arbitrary custom `modelProviders`
catalogs through `providerProtocol` and has separate fast, advisor, vision,
compaction, image, voice, and fallback selectors. Bare mode removes that saved
catalog and selector surface; the routed launcher also rejects
`--fallback-model` and `--proxy` and disables the in-session `/auth` and
`/model` provider switches. Qwen can restore a recorded provider when a session
resumes, including its built-in OAuth catalog, so `sr qwen` rejects `--continue`
and `--resume`; use a new routed session or plain `qwen` for that existing
direct session. Direct Alibaba keys are replaced with non-secret process
sentinels so Qwen cannot restore them from `.env`. The process overlay is
removed when Qwen exits and contains no real plan key. If Qwen system-policy
files or their path environment variables are present, the launcher fails
closed instead of hiding administrator policy. Qwen's `serve`, ACP, `review`, and
model-bearing channel-service modes can reload saved environment routing while
they run, and container sandbox relaunches cannot reach the loopback relay or
retain all routing guards. The routed wrapper therefore refuses those modes,
container sandbox flags, and provider-qualified model selectors; use plain
`qwen` when that direct behavior is required.
When Alibaba returns a 429 for one plan account, Subrouter replays the
generation request with another stored Qwen account and moves that sticky
session to the successful account. A launch with `--account` instead pins the
exact plan account and returns that account's error rather than failing over;
bare `--account` opens a clearly labeled pinned picker. `sr qwen proxy` remains
an explicit alias. Account-scoped pinned session identities keep parallel pins
from replacing the pooled working-directory assignment.

Standalone local status probes use the documented vendor default upstream;
custom serving upstreams are not persisted into the CLI configuration.

To put a new provider on an already-running macOS daemon, follow
[docs/upgrades.md](docs/upgrades.md#replacing-the-binary-in-place-on-macos).
Replacing a live executable with `cp` invalidates its code signature and macOS
kills every respawn.

### Two protocols against one subscription

Some vendors serve the same subscription over both the OpenAI and the Anthropic
wire protocol. Alibaba's Token Plan is the current example, which is why it has
two entries: `/qwen-token` speaks OpenAI-compatible JSON, and
`/qwen-anthropic` speaks Anthropic Messages. Subrouter forwards bodies
unchanged, so an Anthropic-shaped client can run on that subscription without
any translation in the proxy — the vendor does the adaptation:

```bash
ANTHROPIC_BASE_URL=http://127.0.0.1:31415/qwen-anthropic \
  ANTHROPIC_AUTH_TOKEN=subrouter claude
```

The two entries differ in one detail worth knowing if you add a provider like
this. The OpenAI base already ends in `/v1`, so a client's own `/v1` is
collapsed to avoid `/v1/v1`. The Anthropic base stops at `/apps/anthropic` and
the client appends `/v1/messages` itself, so there the version segment is
preserved — collapsing it produces the duplicated path the vendor documents as a
404.

### Declaring a provider without a release

A provider whose only distinguishing feature is its base URL — a subscription
plan on its own host, a self-hosted gateway, a relay — does not need code:

```bash
sr serve --openai-compatible acme=https://gateway.acme.test/v1
sr serve --openai-compatible 'acme|acme-relay=https://gateway.acme.test/v1'
```

A declared provider gets the same routing, auth, lease, import, and CLI handling
as a built-in one. A standalone local or remote `sr add-key --provider <name>`
carries the validated custom name to the serving process, which accepts the
account only when that process declared the provider. Declarations are rejected if they claim a name or path
segment that Codex, Claude, or a built-in provider already routes on, since that
would silently redirect traffic which already had a home. Providers are read on
every request and declared once at startup, so they cannot change while the
server is serving.

## Multi-tenant mode

One hosted Subrouter can serve many isolated users, each with their own account pool under `<state-dir>/tenants/<id>/` (same layout as the single-tenant state dir). `sr tenant create <name>` registers a tenant against a named server's admin API (or the local state dir on the server host) and prints an `srt_<32 hex>` key once; only its SHA-256 hash is stored in `tenants.json`.

Clients authenticate by base URL prefix, because agent CLIs can only override base URLs: point Codex at `https://host/t/<key>/v1` and Claude Code at `ANTHROPIC_BASE_URL=https://host/t/<key>`. The key is also accepted as a Bearer token or `x-api-key` header (Claude Code's `ANTHROPIC_AUTH_TOKEN` lands there). Account selection, sticky sessions, usage scoring, and transcripts are all scoped to the tenant's pool; an unknown or revoked key gets a 401. Requests without a tenant key keep the legacy single-tenant behavior.

`sr server add <name> --url <url> --tenant-key srt_...` stores the key on a server entry, after which `sr codex`, `sr claude push`, `sr server login/sync`, and the status commands operate on that tenant's pool automatically. Tenant CRUD lives on the admin-gated `/_subrouter/tenants` endpoints; tenant-scoped reads and account import (`/t/<key>/_subrouter/{accounts,account-status,usage-status,sessions,account-import}`) are authorized by the tenant key itself.

## Selection policy

On startup, Subrouter fetches current Codex usage for OAuth accounts and scores each account by its most constrained usage window. The scheduler keeps existing sessions sticky. For a new session it protects low-headroom accounts, spends healthy quota that resets soonest, then breaks ties by live assigned-session counts.

A Claude session also moves when its main model changes (`ops/PATCHES.md` §114). The provider keeps a prompt cache per model, so the first turn on a new model has none to lose. The daemon records the pool (Fable, Opus or Sonnet) of each session's last main-thread turn as `main_model`. A main-thread turn on another pool is ranked across every account and peer, as a cold session is, and stays only when the ranking picks its account again. Subagent turns, side requests and Haiku turns never count. `SUBROUTER_RELEASE_ON_MODEL_CHANGE=0` turns the move off, and the model is still recorded.
If all else ties, subscription OAuth accounts are preferred before API-key accounts.

The daemon refreshes usage scores used for routing every 10 minutes by default. It never rewrites interactive Codex, OpenCode, or pi auth; only an explicit account-manager command such as `sr switch` does that. Configure score refresh with `subrouter serve --sr-switch-interval 5m`, or disable it with `--sr-switch-interval 0`. If `--fetch-usage=false`, scheduled score refresh is disabled because fresh usage is required.

By default, OAuth accounts are forwarded to `https://chatgpt.com/backend-api/codex` and API-key accounts are forwarded to `https://api.openai.com`. Subrouter accepts either `/v1/responses` or `/responses` from clients and normalizes the path for the selected account type.

Live headroom comes from Codex subscription usage. API-key spend comes from the OpenAI organization usage endpoints through stored `sk-admin-*` keys. Claude profile usage comes from the Anthropic OAuth usage endpoint when profile credentials are readable.

See [docs/saturation.md](docs/saturation.md) for the 5h/7d placement strategy and simulation tests.

## Azure fallback for Codex

When the Codex pool cannot serve a Responses request, Subrouter can finish it on Azure OpenAI instead of returning the error. The pool stays primary: Azure runs only after the request has spent five pool retries (account failover and transport retries draw on one shared budget), or when account selection fails outright. Quota (429), broken credentials (401/403), upstream faults (408/5xx), and transport failures qualify; a 400 does not, because Azure would reject it the same way for money.

After Azure answers, the session is pinned to that endpoint for 30 minutes of activity, and the following turns skip the pool entirely. The pin is written to `azure-codex-pins.json` beside the session store, so a restart does not strand a thread whose history only Azure can read. Session identity is the Codex thread id, not its window index: `X-Codex-Window-ID` arrives as `<thread>:<window>`, the window number changes while the conversation does not, and treating each window as a new session reset both the pin and the account stickiness. Prompt caching is per-deployment and keyed on an identical prefix, so alternating between ChatGPT and Azure turn by turn would re-upload the whole conversation as a cache miss on both sides. Subrouter forwards the `prompt_cache_key` Codex sends, and derives a stable one from the session when it is absent. With several endpoints configured, a session hashes to one of them and stays there.

One Azure resource:

```bash
export SUBROUTER_AZURE_CODEX_ENDPOINT="https://YOUR_RESOURCE.openai.azure.com/openai/v1"
export SUBROUTER_AZURE_CODEX_API_KEY="<azure-key>"          # or SUBROUTER_AZURE_CODEX_API_KEY_FILE
export SUBROUTER_AZURE_CODEX_DEPLOYMENTS="gpt-5.6-codex=my-codex-deployment"   # only if the deployment name differs from the model
export SUBROUTER_AZURE_CODEX_MODELS="gpt-5.6*"   # optional allow list; empty serves every model
```

Several resources go in a file named by `SUBROUTER_AZURE_CODEX_CONFIG_FILE`:

```json
{"models":["gpt-5.6*"],
 "endpoints":[
  {"name":"eastus2","base_url":"https://east.openai.azure.com/openai/v1","api_key":"..."},
  {"name":"openai","base_url":"https://api.openai.com/v1","api_key_file":"/var/lib/subrouter/openai-api-key"}
]}
```

An endpoint may be `https://api.openai.com/v1` with an OpenAI API key: it speaks the same Responses surface with real model names, so it backs the pool when Azure itself is out. `api_key_file` reads the key from a file instead of carrying it inline. `models` limits which requested models the fallback serves; an entry matches exactly or as a prefix when it ends with `*`. A model outside the list keeps the pool's own failure, because paying a metered provider to answer with a different model than the one requested is worse.

`SUBROUTER_AZURE_CODEX_DISABLED=1` switches the whole route off while leaving the endpoint and its key in place, so turning it back on is one environment variable rather than a credential to find again. The switch wins over every other Azure setting, and the daemon says so at startup, because a route that is off looks identical to one that was never set up right up until the pool runs out of quota. Sessions already pinned to Azure fall back to the pool, which drops the reasoning Azure sealed and retries, so they keep working rather than stranding.

Set `SUBROUTER_AZURE_CODEX_DEFAULT_DEPLOYMENT` to catch models Azure has not shipped yet. Azure trails the ChatGPT model list, and the request that needs the fallback is the one the pool refused, so an unmapped model lands on that deployment instead of 404ing. Prefer the `models` allow list plus same-named deployments when Azure does host the requested models, so the fallback never answers with a silently different model.

The fallback also catches turn failures that arrive inside an otherwise-200 stream rather than as a status code, on both transports. Failures classify by who can fix them. Client-caused ones (context length, invalid prompt, policy, unsupported parameters) pass through untouched, because every provider refuses them the same way. Quota failures (`usage_limit_reached`, `insufficient_quota`, `usage_not_included`) mark the account exhausted like a 429 would; on SSE the turn is then served from Azure, and on WebSocket the connection closes with 1012 so the reconnect lands on another pool account, falling to Azure only when nothing in the pool can start it. Everything else, including any failure code this proxy has never seen, is provider-side by default and is absorbed: Codex treats an unrecognized `response.failed` as the end of the turn (`server_is_overloaded` renders as "Selected model is at capacity. Please try a different model."), so an unknown code forwarded is a turn lost, while an unknown code absorbed costs one Azure attempt and falls back to the original error if Azure refuses it. On SSE the stream is sniffed before any byte reaches the client; on WebSocket the event pins the session to Azure, closes with 1012, and the reconnect is refused with 426, the one status Codex answers by switching to the HTTP transport, where the pin serves the turn.

Prove the route without waiting for an outage:

```bash
sr az status          # which endpoints the daemon armed
sr az test            # one forced request; run twice, the second reports cached tokens
sr az cost            # what the fallback has spent
sr az codex exec "…"  # Azure only, also: sr azure codex
sr oai codex exec "…" # OpenAI API keys only, also: sr openai codex
```

`sr az codex` and `sr oai codex` use the daemon’s configured API keys and require a daemon that advertises `codex_provider_selection` in its health response. Azure selects `/openai/v1` endpoints; OpenAI selects `/v1` endpoints from the same configuration. Failures never cross providers or reach the subscription pool. Unsupported paths (including remote compaction and the subscription model catalog) return an error. Both launchers disable WebSockets and use HTTP Responses.

`sr az test` sends a fixed prompt long enough to be cacheable, so the second run's `cached=` count is real evidence that the prompt cache is being reused. Forced requests skip the pool and never pin the session; a broken endpoint surfaces as an error instead of a silent ChatGPT answer.

Codex bodies carry fields the Responses API does not take (`session_id` on every turn), and a Codex release can send a value an older Azure model version refuses (`reasoning.context="all_turns"`). Known ChatGPT-only fields are stripped, and a 400 that names one field is retried once without it, up to three times. That includes a settings key inside a single input item (`input[39].namespace`), but never a whole turn or the keys that carry one (`content`, `role`, `arguments`, and the like): dropping those would quietly send a different conversation. Reasoning moves freely inside OpenAI and not at all across providers. Measured on gpt-5.6-sol: a reasoning blob produced by a ChatGPT subscription account is accepted by any other subscription account and by an OpenAI API key, and the reverse holds; Azure refuses every OpenAI blob and OpenAI refuses every Azure blob. So subscription-to-subscription and subscription-to-API-key moves are lossless, and only the Azure boundary costs the model's private reasoning. Both directions of that boundary are repaired the same way: the sealed items are dropped and the turn is retried, on the Azure route going in and on the pool route coming back.

A conversation that starts on the ChatGPT pool and then falls back carries reasoning blobs sealed by the provider that made them, and Azure answers `invalid_encrypted_content` with no field named. Those blobs are stripped and the turn is retried, keeping the user's messages, tool results, and any readable reasoning summary. The turn loses the model's earlier private reasoning trace, which is the cost of crossing providers mid-conversation, and it is the difference between a served answer and a hard failure. Each rejection is remembered per endpoint and deployment for six hours, so a long session does not re-upload its whole conversation every turn to rediscover the same refusal, and an Azure model upgrade that starts accepting the field is picked up on its own.

Azure is metered, unlike the subscription pool, so every served request is priced into `azure-codex-cost.jsonl` next to the session store and summarized at `/_subrouter/azure-codex-cost`. `sr az cost` prints it, and `sr` status grows a spend line once the fallback has run. Cached input is billed at the cached rate rather than the full one, and a model with no price entry contributes zero rather than a guess.

`curl -s http://127.0.0.1:31415/_subrouter/health` lists the armed endpoints by name under `azure_codex`. Only `/responses` falls back; `/responses/compact`, the model catalog, and `/alpha/search` are ChatGPT-backend endpoints with no Azure equivalent. Team credential storage (`sr storage team`) refuses this fallback, like the other personal-credential routes.

## Token usage

The server counts the tokens every successful model turn spent, per UTC hour, provider, serving account (the final one after any failover), model, and client. It reads only the usage block the provider reports at the end of a response: OpenAI Responses (`response.completed` over SSE or WebSocket, or a plain JSON reply), chat completions (`usage.prompt_tokens`/`completion_tokens`), and Anthropic messages (`message_start` plus `message_delta`, or a plain JSON reply). A turn whose usage could not be read still counts in `requests` and in `requests_without_usage`, never as a zero-token turn.

Counts follow OpenAI's convention: `input_tokens` is every prompt token, and `cached_input_tokens` and `cache_write_input_tokens` are parts of it (Anthropic's cache reads and writes are added back in to match). `reasoning_output_tokens` is part of `output_tokens`.

The client is, in order: the `X-Subrouter-Client` header (1-64 characters from `A-Za-z0-9._-`, otherwise ignored); `user:<hash>` from the user email header, the same short hash the request log uses; the tailnet node name behind the connection when the peer is on a tailnet; otherwise `unknown`. `sr codex`, `sr claude`, and the native provider relay send `X-Subrouter-Client` with this machine's short host name; set `SUBROUTER_CLIENT_NAME` to choose another. The header is stripped before the request leaves for the provider.

```sh
curl -s -H "Authorization: Bearer $SUBROUTER_ADMIN_TOKEN" \
  "https://subrouter.example/_subrouter/token-usage?since=24h"
```

`since` takes a duration (`24h`, the default) or an RFC3339 time, and reaches back at most 30 days. The reply is `{"since", "generated_at", "rows": [...]}`, one row per hour, provider, `account_id`, model, and client, with `requests`, `requests_without_usage`, `input_tokens`, `cached_input_tokens`, `cache_write_input_tokens`, `output_tokens`, and `reasoning_output_tokens`. The endpoint needs admin access.

For a team rollup by computer and connected account, use the private
`/_subrouter/device-usage` endpoint with the same `since` parameter. It
aggregates the retained rows by provider, serving account, model, and client
label and returns first/last hour, request and token totals, account switches,
and upstream errors. `X-Subrouter-Client` is the client label; the `sr`
launchers use the machine's short host name by default, or
`SUBROUTER_CLIENT_NAME` when a team wants a stable enrolled label. This view
contains counters only and is admin-gated; it does not store or return
prompts, completions, credentials, or raw IP addresses.

Rows also carry these fields, each left out when zero, so older logs and older readers still work:

- `account_switches`: turns served by an account that had not served the same session and model within the last hour, while another account had. Caches are per model, so the key is the session and its pool model, and each keeps the last four accounts that served it: concurrent requests of one session that finish out of order on the accounts one failover moved between count that failover once. `account_switch_input_tokens` is the cold part of those turns' input (input minus cache reads), the prompt that went upstream without a warm cache. `account_switches_in_request` is the part a retry layer caused mid-request (failover after the placed account failed); the rest moved at placement (eviction, rebalance, or a reconnect after a failed WebSocket turn). Turns the fallback chain answers (`account_id` `fallback`) are not tracked, and neither are sessions named only by a one-shot `Idempotency-Key` or the per-connection fallback id. The memory is in process, bounded at 20,000 sessions with the least recently seen forgotten first, so the first turn after a restart is never a switch.
- `ttfb_count`, `ttfb_ms_sum`, `ttfb_ms_max`, `ttfb_ms_buckets`, and the same four for `duration`: time from the request's arrival to the first response byte and to the end of the response (for a WebSocket turn, from its `response.create` to the first upstream message and to the terminal event). Buckets are counts per upper bound of 250 ms, 500 ms, 1 s, 2 s, 4 s, 8 s, 16 s, 32 s, 64 s, 128 s, 256 s, then everything slower, with trailing empty buckets dropped. Sums, counts, and buckets add across rows and the max takes the larger, so any set of rows can be merged and a percentile estimated from the buckets.
- `stop_reasons`: turns by the provider's stop or finish reason (`end_turn`, `tool_use`, `max_tokens`, `stop`, `length`, `completed`, `incomplete:max_output_tokens`, `failed`, ...). At most 16 labels per row; the rest count as `other`.
- `upstream_errors`: model requests whose final upstream response was not 2xx, by status (`{"429": 3}`). They are not counted in `requests`.

`sr status` against a server prints one line per provider for the last 24 hours: turns, input tokens and the cached share, account switches with the input tokens they sent cold, the estimated p95 time to first byte, and upstream errors. Rate-limit headroom per account is not repeated here; it is the quota windows `sr status` already shows from `/_subrouter/usage-status`.

Rows are written to `token-usage.jsonl` next to the session store every few minutes and at shutdown, and kept for 30 days. No prompt or completion text, email address, or credential is stored; only the counts above. A turn the Azure or Fable fallback answers after the pool gave up is counted under `account_id` `fallback`. Requests the Bedrock gateway or a pinned Azure session serve directly are not in this view yet; their spend stays in `bedrock-cost.jsonl` and `azure-codex-cost.jsonl`.

## Security defaults

- Bind to `127.0.0.1` unless explicitly exposed.
- Do not log tokens, refresh tokens, API keys, request bodies, or full Authorization headers.
- Keep Subrouter-managed credentials under `~/.subrouter/codex` locally and `/var/lib/subrouter/codex` on systemd servers.

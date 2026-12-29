# Subrouter

> **A maintained fork of [manaflow-ai/subrouter](https://github.com/manaflow-ai/subrouter).** [`ops/PATCHES.md`](ops/PATCHES.md) lists every change the fork makes, and [`ops/`](ops/) holds the tools that deploy and run it. To run your own subrouter on a Mac, and optionally a Linux box of your own, start with [`ops/GETTING-STARTED.md`](ops/GETTING-STARTED.md).

Subrouter is a local AI coding-agent proxy. It routes traffic across Codex accounts with sticky conversation-to-account assignment so cached context stays useful.

## Goals

- Run fast on a Mac Mini.
- Forward requests with normal Go reverse-proxy behavior, including headers and streaming responses.
- Support subscription accounts first, API keys second. Beside a plan, a key that costs money by use serves only once you allow it (`pay_when_plans_are_spent`).
- Keep each conversation pinned to one account.
- Pick a fresh account for a new conversation based on available rate-limit headroom.
- Provide the Codex account manager and daemon in one Go binary.

## What it sends by itself

By itself the daemon reads the usage page and the saved resets of each account, or what a provider says of a key, and renews each login; where you have switched it on, it also claims a saved reset (`claim_resets`), starts a Codex week with a tiny turn (`start_codex_weeks`) or asks AWS for a higher Bedrock quota (`--bedrock-autobump`). It also asks a model a question of one token about a Claude account: every 15 minutes at most while the account waits for a limit, and with each reading, so every two to ten minutes, where the usage page fails, names no limit for Fable or may not be read, as with a setup token. At Anthropic its readings, its claims and that question carry Claude Code's User-Agent, and at OpenAI its lists and claims of resets carry Codex's and a week that it starts says `codex_exec`; a renewal carries the ID of the program that the login was made for, and every other reading names no program. All of it but what goes to AWS and to Qwen's console stands, word for word and how often, in [this record](internal/edge/testdata/what-the-daemon-asks-by-itself.tape), and a test fails when anything is added.

## Install

### Install the release

On macOS, Linux or a BSD:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
```

The script downloads the latest release of this fork, checks it against the release's `SHA256SUMS`, and installs `subrouter` to `~/bin` (`/usr/local/bin` as root) with `sr` and `cx` linked to it. It installs no daemon. `SUBROUTER_VERSION=0.2.0` installs that release, and `SUBROUTER_INSTALL_DIR` changes the directory. With `SUBROUTER_VERSION_FILE=/etc/subrouter-version` it also writes the installed version into that file. Windows binaries are on the [releases page](https://github.com/discordwell/subrouter/releases).

Do you run upstream's Subrouter? Put this one in its place and start the service anew: it goes on with your accounts, chats, addresses and tokens. [What becomes of each setting](docs/upgrades.md#from-upstreams-subrouter).

### Build from source

On a Mac:

```bash
git clone https://github.com/discordwell/subrouter.git
cd subrouter
make build
```

[`ops/GETTING-STARTED.md`](ops/GETTING-STARTED.md) goes on from `bin/subrouter` to a working pool, and adds an optional Linux box.

### Updating and rolling back

Where the daemon runs under `subrouter supervise`, one command puts another build in its place and cuts no answer:

```bash
sr update                    # the newest release
sr update ./bin/subrouter    # a build of your own; also v0.4.0, a commit, and main for the newest one whose tests are green
sr update previous           # back to the build before
sr update --everywhere       # your boxes and this machine: one, then a few, then the rest
```

A build that does not come up, that has lost an account, or that does not serve its clients in its first minutes is taken back by itself, and `sr status` says why. On a Linux box it needs `sudo`, and `sr update --on <ssh destination> <build>` does it from here. Without a supervisor, run the install command again. A `make build` binary reports its mainline as `local-build`. See [docs/upgrades.md](docs/upgrades.md).

### Tab completion

`sr completion zsh` and `sr completion bash` print a tab-completion script for
`sr` on standard output. The script asks the binary what to offer
(`sr __complete`), so it stays in step with the build you run. It completes
the commands, the Claude and Codex verbs, Claude profile names, Codex accounts
by their login email, and the add options. Server names, `--server` and the
account names a server holds appear only on a machine that knows a box, and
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
~/bin/subrouter supervise --control-socket ~/.subrouter/supervisor.sock --worker-bin ~/bin/subrouter -- --cloud-config ~/.config/subrouter/cloud.json
```

It listens on `127.0.0.1:31415` alone, unless `config.json` names another address. `sr update ./bin/subrouter` puts a newer build in its place and cuts no answer ([docs/upgrades.md](docs/upgrades.md#worker-upgrade)).

Transcript recording is off by default. Enable it explicitly with `subrouter install-daemon --transcripts ~/.subrouter/transcripts`.

The 10 minute `sr` auto-switch interval is the default. Override it with `subrouter install-daemon --sr-switch-interval 5m`, or disable it with `--sr-switch-interval 0`.

To serve other machines from this Mac too, give it a tailnet address and each caller a token. See [docs/tailscale.md](docs/tailscale.md).

### Linux systemd service

On a Linux server, `sr install-systemd` installs the binary and service. [`ops/deploy/lightsail/README.md`](ops/deploy/lightsail/README.md) builds this fork for the server and runs it through `bootstrap.sh`, with an address on the tailnet and the tokens that it needs.

`install-systemd` creates a `subrouter` system user, stores state under `/var/lib/subrouter`, writes `/etc/systemd/system/subrouter.service`, installs `subrouter`, `sr`, and `cx` in `/usr/local/bin`, and starts:

```bash
/usr/local/bin/subrouter supervise --control-socket /var/lib/subrouter/supervisor.sock --worker-bin /usr/local/bin/subrouter --drain-timeout 7m -- --sessions /var/lib/subrouter/sessions.json --sr-switch-interval 10m
```

Transcript recording is off by default. Enable it explicitly with `sudo sr install-systemd --transcripts /var/lib/subrouter/transcripts`.

A service called `switchboard` or `gateway` is Subrouter from before it had its name, where `/etc/default/<name>` sets its extra args (`GATEWAY_EXTRA_ARGS`). `sr install-systemd` stops and disables it, merges its `/var/lib/...` state into `/var/lib/subrouter` and keeps those args. `--replace-legacy` does that to any service of these names, and `--replace-legacy=false` to none.

A second Subrouter on the same server gets a name with `--service` ([docs/production.md](docs/production.md#a-second-service-on-the-same-machine)).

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

`/_subrouter/health` is liveness. `/_subrouter/ready` returns 503 while the process is draining. `/_subrouter/drain` tells the process to reject new proxy sessions while allowing active sessions to continue; it takes a loopback caller or, in this fork, a configured admin credential: the admin token, or a tailnet identity that `tailscale_access` names (`ops/PATCHES.md` §38). `/_subrouter/resume` undoes it; once SIGTERM has begun the shutdown's drain, every resume answers 409. On the daemon's own machine, `subrouter drain`, `subrouter resume` and `subrouter drain-status` do the same with no token. They use the daemon's drain socket, `<state dir>/drain.sock`, a mode-0600 Unix socket that serves only those three and what `subrouter status` reads, and never TCP (`ops/PATCHES.md` §38.1); `SUBROUTER_DRAIN_SOCKET=<path>|off` moves it or turns it off. `GET /_subrouter/account-status` validates only expired OAuth tokens; `POST /_subrouter/account-status` force-refreshes token chains and should be reserved for explicit diagnostics. `GET /_subrouter/usage-status` returns the account usage data rendered by `sr box status <name>`, from the daemon's shared sweep cache. `?refresh=1` asks for a live provider sweep (the CLI does not send it in this fork: each sweep refreshes every account's token, `ops/PATCHES.md` §44), and `?snapshot=1` returns a read-only historical controller snapshot without another provider usage sweep.

A server that other machines reach needs an administrator's token before it gets their address, or each of them would be its administrator:

```bash
sudo sr install-systemd
sudo subrouter token mint me --role admin --sessions /var/lib/subrouter/sessions.json
sudo sr install-systemd --addr <tailnet-ip>:31415
```

[OPERATING.md](ops/OPERATING.md#give-the-laptop-a-box) has the steps that give another machine this server as a box.

On a Mac, `sr config set listen <tailnet-ip>:31415` does it; [docs/tailscale.md](docs/tailscale.md) covers that topology, including why tailnet membership is not itself authorization.

Requests from another machine to sensitive `/_subrouter/*` endpoints must send a token of role `admin`, as `Authorization: Bearer <token>` or `X-Subrouter-Admin-Token: <token>`. Loopback stays trusted for ordinary admin endpoints. Adding an account takes an `admin` token too, over loopback as well, or none on the server itself over `control.sock`, which `sr` uses.

A server without an administrator's token takes no account from another machine. `sr doctor` runs the same preflight `sr add` runs.

Serving processes accept and refresh only Codex OAuth credentials created by an isolated Subrouter login. This keeps proxy refresh-token chains independent from interactive `~/.codex/auth.json`. After upgrading a local store that contains older accounts without provenance metadata, run `sr codex migrate-isolation` (or add `--device-auth`) once; it enumerates the affected accounts, requires each login to match the expected identity, and leaves the active Codex login unchanged. For an account on a box use `SUBROUTER_CODEX_SERVER=<box> sr codex add <email>`, or repair an individual hosted credential with `sr account repair <account-id>`. Complete this migration before starting the upgraded serving process: upgraded serving rejects affected credentials immediately rather than continuing to use them until their access tokens expire. `sr status`, `sr doctor` and `sr codex isolation-check` name each local record that still needs it, by its login email (with `(workspace <id>)` added where two records share one), with its reason and the `sr codex add <email>` that fixes it, and print no credential material.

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

[An isolated store beside the old one](docs/upgrades.md#an-isolated-store-beside-the-old-one)
has the commands.

### Tailnet authentication for self-hosted servers

A server whose port is already restricted to a tailnet by ACL can take a caller's tailnet identity for an administrator's credential. Name who may in its `config.json`:

```json
{"tailscale_access": {"users": ["lawrence@example.com"], "tags": ["tag:dev-workstation"]}}
```

Identity comes from this machine's own tailscaled through `tailscale whois`, so it is an assertion about a WireGuard-authenticated peer rather than a claim carried in the request, and account imports are logged with the tailnet user or tags that made them.

Enabling it closes the unsecured legacy default: a caller the tailnet does not recognize gets only the token path, never open access. Configured tokens keep working alongside it. It is refused together with `--multi-tenant`, because a shared cloud deployment authenticates tenants rather than network peers, and `/_subrouter/health` reports the active mode as `"auth": "tailnet" | "token" | "tenant" | "open"`.

## Server deployment

See [ops/deploy/lightsail/README.md](ops/deploy/lightsail/README.md) for a small Linux server of your own.
See [docs/production.md](docs/production.md) for the production checklist before running a shared server.
See [deploy/docker/README.md](deploy/docker/README.md) for hardened local-account and cmux.com team containers.

Transcript recording is off by default. To persist raw Subrouter transcripts, pass a transcript directory:

```bash
subrouter serve --transcripts ~/.subrouter/transcripts
```

To keep every model call without local disk, stream transcripts to an Azure blob container instead: `--transcript-azure-container-url https://<account>.blob.core.windows.net/<container>` (or `SUBROUTER_TRANSCRIPT_AZURE_CONTAINER_URL`) with a create+write SAS in `SUBROUTER_TRANSCRIPT_AZURE_SAS_FILE` (or an account key in `SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE`). When both are set the recorder and `recompress` use the SAS (the key variables are shared with the raw-file syncer and may name another account), and `export`/`verify` use the key. The SAS never needs read, list or delete: every blob name is new.

- **Bodies.** Each agent session gets a segment blob, `bodies/v1/YYYY/MM/DD/HH/<host>/<agent>/<session>/<segment>.zst`: JSON lines of events in independent zstd frames (16 MiB of events each, best level) followed by a seekable-format seek table, staged as 4 MiB blocks while the session runs and committed after 15 idle minutes, one hour, or 256 MiB compressed. Each block carries its Content-MD5, which the service checks; each frame is decoded and compared before it is staged. Bodies are text when they are UTF-8; a request body is a `delta` (copy and insert operations) against one of the session's previous bodies whenever that is smaller, proven to rebuild before it is written, with chains capped at 48 so one call never needs more than that; compressed request bodies (Codex sends zstd) are stored decoded with their encoding and wire SHA-256. Every body carries its SHA-256.
- **Index.** Every model call is one JSON row in `index/v1/YYYY/MM/DD/HH/<host>-<pid>-<n>.jsonl.zst`, written every ten minutes once the segments it points into are committed: time, `client_node`/`client_user`/`client_ip` (tailnet whois, resolved on the writer goroutine and cached; `unknown` when unresolvable), agent, session, provider, upstream, route (`fable-bedrock-primary`, `fable-fallback`, `azure-codex`), `served_by` (from response headers: `bedrock`, `azure`, `anthropic`, `openai`), account and serving account, model, method, path, status, ttfb and duration, input/cached/cache-write/output/reasoning tokens (input is the whole prompt), stop reason, the client's own session and turn ids from its headers (`client_session_id`, `client_turn_id`, for joining to local Claude Code and Codex trajectories) and `session_grouping` (`fallback` when the request named no session), the requested reasoning settings (`thinking_type`, `thinking_display`, `thinking_budget_tokens`, `reasoning_effort`, `reasoning_summary`) and where the response's reasoning went (`thinking_blocks`, visible `thinking_chars`, `thinking_signature_bytes`, `redacted_thinking_bytes`, `reasoning_encrypted_bytes`, `reasoning_summary_chars`; sizes only, nothing is decrypted), request and response SHA-256 and size, and the blob plus byte range of the request (from the first frame its delta chain needs) and of the response. Websocket turns are one row per client message.
- **Tenants.** A tenant's calls lie in `tenants/<id>/` of the container, with an index of their own: `--container URL/tenants/<id>` reads them. The daemon can write there and not delete, so when a tenant is deleted, delete that folder yourself; the log says which.
- **Bounded.** Events wait in a 256 MiB queue and blocks in a 512 MiB upload backlog; open frames and delta bases are capped at 1 GiB by committing the least active sessions early. Past a cap events are dropped and counted, never waited for; blocks retry with backoff. `/_subrouter/transcript-stats` reports drops, commits, lost segments and backlog.

Query the index in place with DuckDB:

```bash
duckdb -c "INSTALL azure; LOAD azure; CREATE SECRET (TYPE azure, PROVIDER credential_chain, ACCOUNT_NAME '<account>'); SELECT client_node, model, count(*) AS calls, sum(output_tokens) AS output FROM read_json('az://<container>/index/v1/2026/10/*/*/*.jsonl.zst') GROUP BY ALL ORDER BY calls DESC"
```

`subrouter transcripts export --container URL --from 2026-10-15 [--to ...] [--session ID] [--call REQUEST_ID]` rebuilds calls from the index, reading only each row's byte ranges, and writes one JSON line per call (row, request body, response body); `subrouter transcripts verify` checks every rebuilt body against its SHA-256 and fails on any mismatch. Both also replay whole segment files given as arguments. Reading needs a read+list SAS or the account key. `subrouter transcripts recompress --local-dir DIR [--delete]` brings the files of `--transcripts` into a container (deleting each file only after its segments are committed), and `--source URL` does it from their copies in Azure without touching them; `--dry-run` measures without uploading. The index holds such calls under the day on which they were brought, so give `export` that day as `--to`.

Without a container URL, `--transcripts DIR` writes JSONL files keyed by agent type and session id under `by-agent/<agent-type>/by-session/<agent-session-id>.jsonl`. They include Subrouter metadata, redacted headers, HTTP/SSE body chunks, HTTP/SSE body summaries, and WebSocket message payloads as base64 with byte counts and SHA-256 hashes. Each event includes `agent_type` and `agent_session_id`; Codex events also include `codex_session_id` for matching `~/.codex/sessions` JSONL files. This is intentionally storage-heavy and can contain sensitive request/response payloads. Authorization-style headers are redacted, but bodies are stored in full. The dashboard's transcript list and the copies below are of these files only.

The synthetic model-catalog session is never recorded. Every Codex client polls `/models` continuously, all of it lands under one session id, and each poll would write the request metadata plus the whole catalog body: on the team server that single file reached 30 GB in two days, dwarfed every real transcript, saturated the upload, and filled the disk. Its responses are still inspected for quota signals; they are just not written down.

When transcript recording is enabled, `/_subrouter/dashboard` serves an internal HTML dashboard over the same Subrouter listener. It shows token usage over time, usage by user email, usage by selected account, session assignments, transcript summaries, and links to sanitized transcript event JSON under `/_subrouter/transcripts/<agent-type>/<session-id>`. Raw internal trajectory JSON with decoded body text is available under `/_subrouter/transcripts/<agent-type>/<session-id>/raw`.

The files can be copied to a bucket at Google, to a container at Azure, or to both:

```bash
export SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE=/var/lib/subrouter/transcript-azure-key   # or SUBROUTER_TRANSCRIPT_AZURE_SAS
subrouter serve \
  --transcripts /var/lib/subrouter/transcripts \
  --transcript-gcs-uri gs://bucket/prefix \
  --transcript-azure-url https://<account>.blob.core.windows.net/<container>/<prefix> \
  --transcript-local-retention 24h \
  --transcript-max-local-bytes 2GiB
```

Google works on Google's own machines alone, since the daemon signs in there as the machine. The machine's service account needs `storage.objects.get`, `.list`, `.create` and `.delete` on the bucket, which the role Storage Object User has. Azure takes the storage account's key, or a SAS of the container that may read, add, create and write (`sp=racw`). A server with tenants also has to list and delete there (`sp=racwdl`), or the copies of a deleted tenant's transcripts stay.

- The copy runs every 5 minutes (`--transcript-gcs-sync-interval`), never on the path of a request, and leaves out a file that was written to in the last 2 minutes. A pass that takes longer than 30 minutes (`--transcript-gcs-sync-timeout`) ends, and the next goes on where it stopped. One file that is refused holds up no other.
- `--transcript-local-retention` and `--transcript-max-local-bytes` delete the oldest files here. A file goes only once every destination that is set has all of it.
- Nothing in the cloud is written over by another file. A chat that goes on after its file was deleted here begins a new file, and its copy gets a name of its own beside the first: `<session>.<mark>.jsonl`.
- Azure gets each byte once, as an append blob, at 2 MiB/s at most (`--transcript-azure-max-bytes-per-second`, `0` for no cap), since the turns share the line. Google gets a file whole each time that it has grown.
- When a tenant is deleted, their keys, their logins and their files here go first, and then the copies. The log names a cloud that does not answer or refuses, and it is asked again until they are gone.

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

## Let one agent start another

`sr agent` starts Claude Code or Codex in its own unmodified CLI, through the pool, and prints the answer as one JSON object. A Claude agent can start a Codex agent with it, and a Codex agent a Claude one:

```bash
sr agent codex -m gpt-6-luna -e low -f brief.md
```

```json
{
 "id": "codex-d4cf55",
 "turn": 1,
 "status": "done",
 "answer": "heron",
 "cli": "codex",
 "model": "gpt-6-luna",
 "effort": "low",
 "access": "read",
 "dir": "/work",
 "conversation": "01900000-0000-7000-8000-000000000001",
 "accounts": ["you@example.com"],
 "usage": {"input": 22794, "cached": 15202, "output": 41},
 "seconds": 24.8,
 "files": "/home/you/.subrouter/agents/codex-d4cf55/1",
 "next": "sr agent resume codex-d4cf55"
}
```

The agent may change nothing unless you pass `--access write` or `--access full`. It goes on when the command that started it ends. `sr agent wait` prints the result later, and `sr agent resume` asks the same agent something more with the same settings. `sr agent help` has the options and the exit codes.

It launches through the `claude` and `codex` shims that `ops/bin/claude-route install` sets up, on a Mac, and never uses your own login. An agent that runs in a sandbox needs one permission first ([ops/OPERATING.md](ops/OPERATING.md#let-one-agent-start-another)).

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
the built-in local relay, `exec`) keep the `-c` flags, and
`sr config set codex_shared_daemon off` has every launch keep them.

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
before adding its own, preventing another provider or a retired URL from
overriding the current configuration. Session managers can preserve the
opt-in launcher identity via the exported `SUBROUTER_CODEX_LAUNCHER` and
`SUBROUTER_CODEX_RESUME_COMMAND` variables; their value follows the invoked
`sr`, `subrouter`, or `cx` alias.

Override the subrouter URL with `SUBROUTER_CODEX_BASE_URL` if needed. See [docs/codex.md](docs/codex.md) for details and the custom-provider fallback.

If `SUBROUTER_CODEX_BASE_URL` is not set, the wrapper uses this machine's daemon, `127.0.0.1:31415/v1`.

### Other machines

A daemon can use the accounts of other machines that run Subrouter. Each is a box with one record in this machine's `config.json`:

```bash
sr box add team --address https://203.0.113.10:31416 --pin <pin> --token-file turns.token --admin-token-file commands.token
sr box
```

Turns go there when one of its accounts is the better pick, so `sr codex` and `sr claude` always run on this machine's daemon and never name a box. The name is a nickname of your own.

`sr add`, `sr add-key`, `sr list`, `sr usage`, `sr pick`, `sr reset` and `sr remove` act on this machine's accounts. With `SUBROUTER_CODEX_SERVER=team` before one, it goes through this machine's daemon to that box. Commands without a remote-safe implementation then fail before they edit local auth. `sr status` shows this machine's accounts, then each box's. [OPERATING.md](ops/OPERATING.md#give-the-laptop-a-box) has the tokens and the two ways to a box.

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
nothing. The answer names the command under each provider that has it.

With `SUBROUTER_CODEX_SERVER=<box>`, `add`, `list`, `usage`, `pick` and `remove`
act on that box's pool. `switch` with an account and `import` refuse, and
`switch` with no account shows that box's status. `status` shows this machine's pool and then each box its daemon reaches.
`sr codex reset <account>` is not routed: it finds the one daemon that holds
the account by its exact name, and `--server <server>` names one.
`sr reset --list` shows every saved reset and uses none. `sr reset <email>` is
the redeem of a Codex account that is out, and `sr reset --best` chooses that
account itself, as upstream's bare `sr reset` does. All follow
`SUBROUTER_CODEX_SERVER` (`ops/PATCHES.md` §22, §46, §136).

| Command | What it does |
|---|---|
| `sr codex add [<email>] [--device-auth]` | Signs one account in through a throwaway `CODEX_HOME` and stores it in the selected pool. The email pins who must sign in, and a login as anyone else is refused before anything is stored. The email is the address alone, and `--email <email>` is the same pin. An email one character from a stored login of that pool asks first which one you meant; without a terminal it warns and keeps the email typed. `sr add codex`, `sr add openai`, `sr add chatgpt`, `sr codex addr` and `sr addr codex` are the same add. |
| `sr codex list [--ids]` | Lists the stored accounts. `(not serving)` after the plan marks one the daemon refuses. Where two records share a login email, each is named `<email> (workspace <id>)`, as in `sr status`. `--ids` adds each stored key. |
| `sr codex status [--json]` | Shows the usage tables. |
| `sr codex remove <account>` | Removes one account, named by its whole stored key, login email, display name or API-key label. |
| `sr codex switch [<email>]` | Makes a pool account your own Codex login in `~/.codex`. If the pool was serving the account's login, it no longer does, and the switch says so. An API key keeps serving, and OpenCode and pi get it too, where they are installed. `sr codex use` is the same. |
| `sr codex pick` | Switches to the recommended account, at the same cost. |
| `sr codex import` | Stores your own `~/.codex` login as a record. The pool does not serve it. |
| `sr codex reset <name\|email>` | Spends that account's saved reset credit. It does not come back. |
| `sr codex first [<name\|email>]` | Sends new chats to that account before all others until its week rolls. `--until roll\|empty\|TIME` names another end, `--off` takes it back, and without a name it lists what is on. |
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
before, and now it is.` An add to a server says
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
row's `Status` cell, without meters, and one line under the table for each
such account:

```text
alice@example.com does not serve the pool: it is your own Codex login (~/.codex). Its daemon does not read its usage. Give the pool its own login: sr codex add alice@example.com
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
copy a pool account into `~/.codex/auth.json`. The record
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
provider other than Codex, because `~/.codex` would take it as
an OpenAI key.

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

### The account store

Subrouter has a native Go implementation of the Codex account manager. It reads and writes its account store under Subrouter's data directory:

```text
~/.subrouter/codex/accounts/*.json
```

On first run, Subrouter migrates legacy `~/.codex-accounts` state into `~/.subrouter/codex`. Codex's own active auth file remains `~/.codex/auth.json`.

Server-owned OAuth accounts must be created with fresh logins because Codex refresh tokens rotate. Do not copy local OAuth account files to a server: `SUBROUTER_CODEX_SERVER=<box> sr codex add <email>` signs the account in there.

Account login first checks the protected endpoint with `GET`, then sends the new credential with authenticated `POST`. It never transfers credentials with SSH, SCP, or gcloud. The server validates and atomically stores the credential, hot-reloads the account pool, and leaves existing HTTP and WebSocket proxy connections running. Use `--device-auth` only when the browser and CLI cannot share a localhost callback, such as a headless or remote shell.

Account-management commands are built into the `subrouter` binary:

```bash
go run ./cmd/subrouter add
go run ./cmd/subrouter import
go run ./cmd/subrouter list
go run ./cmd/subrouter status
sr status
sr plot
sr stats
```

`sr status` prints one table per provider. The Claude and Codex tables give each account's week and Fable meter as percent left, the time to its weekly roll, its saved resets, and one Status cell, which prints the router's own verdict. Every figure is this machine's daemon's, for its own accounts and for the boxes that it reaches. `sr status <account>` shows one account with its tokens by kind and what they would cost at list prices. `sr stats` says what each account gave over the last weeks, what was used, what was lost to resets and to weeks that rolled, what a week of a plan is worth at API prices, and what moving chats between accounts cost ([how it counts](ops/OPERATING.md#read-what-the-accounts-gave)). The plan, with its monthly price, is in the title of `sr status` when every account shares it. [ops/OPERATING.md](ops/OPERATING.md#read-sr-status) explains each column (PATCHES §113).

`sr help` shows the commands of every day, `sr help all` each one, and `sr <command> --help` one with its options. [The table above](#codex-accounts) lists the Codex account commands. `cx`, the program's first name, is another name of `sr`.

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
and one server pool. Each login is one private file,
`~/.subrouter/codex/claude/<folder>/.credentials.json`, which only your user can
read and a backup copies. That holds on a Mac too, where Claude Code would keep
it in the Keychain: a turn does not wait for the Keychain.

In this fork a refresh-token profile is never left in two places (every refresh
rotates the token, and the second holder dies): `sr claude login`/`addr` never
copy, `sr claude push` on such a profile MOVES it, and `sr claude move` is the
explicit move. A setup token is still copied. See `ops/PATCHES.md` §22.

On a machine that knows a box, `sr claude login`/`addr` moves the new login to
the one box that already holds a Claude account of that name, as
`sr claude move <profile> <server>` would. A dead copy there counts, so this is
how a server's account is signed in again from this machine. When two or more
servers hold the name, nothing is sent and the move to each is printed. A
server that does not answer within 15 seconds is named and not checked. See
`ops/PATCHES.md` §109.

Both verbs take the box to send to. With no box named, they go to the only one.
With two or more, they send nothing and print the command for each. See
`ops/PATCHES.md` §108.

`sr claude addr`, `sr claude login` and `sr claude add` with a name that would
make a NEW profile ask first when the name is one character from an existing
Claude account, this machine's or a box's:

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

`sr claude list` reports the profiles on this machine and their login state.
`sr claude` starts Claude Code on this machine's daemon, which picks an account
for each chat from all it can reach, those on your boxes included.
`sr claude <profile>` and `sr claude run <profile>` do the same with that
profile's folder and settings, and each chat and each of its subagents begins on
that account for as long as it takes chats. Once it has run out they go on in the
pool like any chat, and stay where they went. When the account takes none from
the start, one line says why and that the chats begin in the pool. The name may
be that of an account on a box, which has no folder here: then the folder is the
one that `sr claude` alone takes.
`sr claude proxy` uses a folder of its own instead of a profile's, and
`sr claude proxy --account <profile>` pins one account with no failover. An
account can be usable in `sr status` while `sr claude list` does not have it,
because it is on a box. Claude arguments such as `--resume <session-id>` pass
through unchanged. In a chat of `sr claude proxy` sr says below the prompt, under
your own status line, which account serves it and what is left of that, and
`sr sessions` lists it with its folder and process. `sr config set status_line on`
gives that to each chat that `sr claude` starts, and `off` to none.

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
Every launch sets `cleanupPeriodDays`, to your own number or else to keep
transcripts for good: Claude's 30 days would delete them for all profiles.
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
retries it itself. A 500, 502, 503 or 504 from a pool account is waited out
instead: the client hears nothing while the whole turn runs again (selection,
token refresh, failover, and the two retries above each time) with growing
pauses, for up to 8 minutes. The same holds when a provider or another of your
machines cannot be reached, on every listener. If the wait ends without an
answer, the client gets a 502 or 503 that Claude Code and Codex try again, with
at most a minute in `Retry-After`, and the next try waits too.

To have a turn wait at its account instead, also through a 529, say for how
long. It is tried again after 1, 2, 4 and 8 seconds and then every 15, and what
that wait ends with is its answer:

```bash
sr claude --retry-interval 2s --retry-max-wait 20m   # this launch
sr config set overload_wait 20m                      # each Claude turn of this machine's accounts
```

Any client of this machine can send the same as the header `X-Subrouter-Retry:
interval=2s,max-wait=20m`, either key alone too, for an hour at most. The word of a
client on another machine counts after `sr config set clients_choose_waits on`.
Claude Code ends a request itself after some minutes and sends it again, which
begins a new wait.

A session whose prompt cache is warm waits for the machine that has its account
and goes nowhere else, so a short outage costs no cache. Once the cache is gone,
an hour after the session's last answer, there is nothing left to wait for: the
session goes on at another machine, and on this one only when every other has no
room or has been silent for a quarter of an hour. A session that asks for the
five-minute cache waits five minutes. It stays where it went. A new session does
not wait while anybody has room. [The front](docs/design/front.md) is one page
about all of this. If you really want to move a conversation, start or fork a
new session (it is placed fresh), or launch with
`sr claude proxy --account <profile>`. Codex capacity errors follow a
different rule: such a turn may move to another Codex account
(`ops/PATCHES.md` §27); see
[docs/codex.md](docs/codex.md#selected-model-is-at-capacity).

A new session goes to the account whose budget is lost first: when its week
rolls, or when its saved reset expires (`ops/PATCHES.md` §146). Accounts whose
weeks end in the same half of their last day share the new sessions by what each
has left, so fewer sessions have to move when one is spent. A Claude or Codex
account takes 16 live sessions as a rule, fewer on a smaller plan, and as many
as finish its week by the roll once 16 would not, up to 64. Both are settings,
`chats_per_account` and `most_chats_per_account` (`sr config`). They are for a
Claude Max 20x and a Codex Plus, and other plans go by their size. A Claude
account never takes more than `turns_per_account`, also 64. A session is
live while one of its requests is admitted and in flight; a request that waits
in the admission queue does not count. An idle account with
a full week is not kept for its last day: two days from its roll it takes its
number already (§110). A session on an account stays when its number falls.
`sr status --why` prints the order and the reason for each account.

A new session counts as live on the account it is placed on from the moment
the daemon chooses that account, not only once its request is under way
(`ops/PATCHES.md` §117). The daemon makes one choice at a time, each on the
counts with every placement already made, so twenty new sessions started at
once fill the first account to its number and the rest go to the next
accounts in order. A daemon counts its own placements on a peer's
account on top of the peer's last usage body, and the peer judges each turn
it is sent the same way on its own counts.

Once any model's admission queue on an account holds 16 waiting
requests, the account takes no new session until the queue drains below it.
It publishes `new_session.reason` `queue_closed`, a
peer's targeted new session gets 409 `queue_closed`, and a local new session
goes to another account, or gets the 503 `pool_exhausted` when none is left.
Sessions already on the account stay and wait in its queue. A turn may still
spill onto a closed account when its session keeps its pin, but a spill that
would move the session there does not. (`ops/PATCHES.md` §70).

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
routing values correctly.
Subrouter then selects a Claude OAuth account from its own store, strips client
auth before forwarding, and adds the OAuth beta header. Subrouter keeps the same
Claude conversation pinned to the same Claude account while it is warm, and
forwards the client `Anthropic-Beta` values and request body `cache_control`
blocks unchanged.

A Claude Code subagent sends its session's id, but it has its own
conversation and so its own prompt cache. Subrouter places it as a
conversation of its own, named `<session id>:agent-<agent id>`: its first turn is ranked as a new session's,
on its own model's pool, here and on every peer, and its later turns stay
where it went. The main thread does not move. A fork rides with its session,
whose cached prompt it starts from. `/_subrouter/sessions` lists such a
subagent with `parent_session_id` and `agent_id` (`ops/PATCHES.md` §115, §141).

A Fable turn spends a Claude account's Fable meter and its week; an Opus or
Sonnet turn spends the week alone. So an account whose Fable meter is read
and not spent holds back the share of its week that meter still needs, and an
Opus or Sonnet turn goes to an account at or under that line only when every
account that can take it is. A warm session there moves once when another
account can take the turn. It is never refused for the line alone, the line
lifts in the last 24 hours before the weekly roll (`ops/PATCHES.md` §118).

Prompt caching does need one client setting. `ANTHROPIC_AUTH_TOKEN` makes Claude Code behave as an API-key client, and an API-key client asks for the 5-minute prompt cache on the main thread; a signed-in subscriber gets the 1-hour cache by default. Without `CLAUDE_CODE_PROMPT_CACHE_TTL=1h`, every pause longer than five minutes re-writes the whole conversation prefix (measured 2026-09-24: zero 1-hour cache tokens through Subrouter until the variable was set). So every Subrouter writer and launcher (`sr setup`, `sr claude`, `sr claude push`, the storage/server switches) sets `CLAUDE_CODE_PROMPT_CACHE_TTL=1h`, unless you already chose a TTL: an existing `CLAUDE_CODE_PROMPT_CACHE_TTL` (any value, even empty), `FORCE_PROMPT_CACHING_5M`, or a top-level `promptCacheTtl` in the same settings file is left alone. Nothing is written either while the environment a writer runs in holds your own export, `FORCE_PROMPT_CACHING_5M` (any value) or `CLAUDE_CODE_PROMPT_CACHE_TTL` with a value other than `1h`: for a terminal launch Claude Code applies settings.json `env` over the environment it started with, so a written `1h` would beat the export. Such an export reaches only launches from a shell that has it; the desktop app and GUI-launched IDEs never see it and get the 5-minute default. An exported `1h` is no conflict, so it is written anyway and reaches every launch. A writer run inside a Claude Code session (`CLAUDECODE` set) ignores exported values altogether: that environment carries every settings file's `env` and the `1h` that `sr claude` injects, and cannot be told from your shell. (`sr claude` itself only adds the key to the environment of the Claude Code it launches, and never over a value already there.) Subagents are not changed (`CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL` stays unset, so they keep 5m: a 1-hour cache write costs 2x base input, a 5-minute one 1.25x). A `promptCacheTtl` in a project or managed settings file is invisible to these writers, and the env value they write beats it; to override, set `env.CLAUDE_CODE_PROMPT_CACHE_TTL` in the user `settings.json` the writer wrote (`~/.claude/settings.json`, or the profile's `settings.json`) to the value you want (every writer keeps an existing value, even an empty one).

Tool search is handled more narrowly. Claude Code turns it off whenever `ANTHROPIC_BASE_URL` is not a first-party Anthropic host, because most proxies drop `tool_reference` blocks; with it off, deferred tools (the desktop app's session tools, MCP tools) are unreachable and every MCP schema is loaded into context up front. Subrouter forwards the request body and the client's `Anthropic-Beta` values unchanged, so `sr claude` adds `ENABLE_TOOL_SEARCH=true` to the environment of a routed Claude Code it launches (never over a value already there, never to a direct profile launch; any settings.json value still wins), and the writers that route a Subrouter profile directory (`sr claude push`, `sr account import` for a profile) write it into that profile's `settings.json` unless the file already has the key. Nothing writes it into your own `~/.claude/settings.json` (or `$CLAUDE_CONFIG_DIR`): that is the file a plain `claude` reads, and `sr setup` and the storage/server switches leave the key out of it until the routed-session check in `ops/PATCHES.md` §29.9.1 has been signed off. Set it there yourself if you want it for plain `claude` launches.

## API-key providers

Beyond Codex and Claude, Subrouter routes a set of providers that authenticate
with an API key. Each one owns a path prefix, so a client picks a provider by
the URL it calls and Subrouter replaces the outbound credential with whichever
account it selects:

[Providers beside Claude and Codex](docs/provider-adapters.md) says how to add
one, what each answer of a provider does to a turn, and which of them have been
shown to work, and by what. A route here does not by itself change how the
vendor's own program is started.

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
| `/gemini` | Gemini, by API key | `https://generativelanguage.googleapis.com/v1beta/openai` |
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

A Grok subscription is added with `sr add grok`, and serves `/grok` beside the
keys.

Gemini takes an API key alone. The logins of Antigravity and the Gemini CLI stay
out, because Google's terms forbid using them in other software and an account
can be barred for it.

Aliases are accepted where a provider is named: `glm` for Z.AI, `xai` for Grok,
`dashscope` for the Coding Plan, `tokenplan` for the Token Plan, `together-ai`
for Together, `fireworks-ai` for Fireworks, and `zen` for OpenCode Zen.

DeepSeek, Together, Fireworks, and OpenCode Zen use the same account lifecycle
as the other API-key providers. Add more than one key under the same provider,
and a chat goes on with the next one when a key has no money left, is refused
or is asked too fast:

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

One Subrouter can serve many people, each with their own account pool under `<state-dir>/tenants/<id>/` (same layout as the state dir itself). `sr tenant create <name>`, run on the server, registers a tenant and prints an `srt_<32 hex>` key once; only its SHA-256 hash is stored in `tenants.json`. No flag is needed.

Clients authenticate by base URL prefix, because agent CLIs can only override base URLs: point Codex at `https://host/t/<key>/v1` and Claude Code at `ANTHROPIC_BASE_URL=https://host/t/<key>`. The key is also accepted as a Bearer token or `x-api-key` header (Claude Code's `ANTHROPIC_AUTH_TOKEN` lands there). Account selection, sticky sessions, usage scoring, and transcripts are all scoped to the tenant's pool; an unknown or revoked key gets a 401. Nothing of the server's own serves a tenant: not its accounts, its API keys, its Bedrock or Azure fallback, nor its other machines. Automatic resets never use a tenant's saved reset.

Whoever has `sr` types two lines, and needs no daemon of their own:

```bash
sr server add team --url https://sr.example.com --tenant-key <file|->
sr server use team
```

`sr codex`, `sr claude`, `sr status` and the commands for accounts work there from then on, with the accounts of that tenant. `sr server use local` ends it, and `SUBROUTER_CODEX_SERVER=local` before a command does for that one.

The `https://` comes from a web server in front, which hands on to the private address. With Caddy that is the whole of it:

```text
sr.example.com {
    reverse_proxy 127.0.0.1:31415
}
```

From its first tenant on, a server gives nothing to a caller for the place that they come from, since whoever comes through a web server on the machine looks like the machine itself. So without a tenant's key each turn needs a token (`subrouter token mint <name> --role membership`), and administration needs an administrator's (`--role admin`). There is nothing to set for this. On the server itself `sr` needs no token, as it goes over `control.sock`, and neither does Claude Code on the Claude socket. Other agents there that spend the server's own accounts send the `token` of `config.json` (`sr config set token --from <file>`, then start them again). `--allow-unauthenticated-proxy` takes this protection away from turns, so leave it off here. A server that has no tenants asks for a token too when a request says that it was made for another machine (`X-Forwarded-For`, `X-Real-IP` or `Forwarded`); [what to do before the upgrade](docs/upgrades.md#a-web-server-or-a-tunnel-in-front).

`--sharing-policy` is for a server that lends a team's logins to the daemons of its members, which then call the provider themselves. It says how many of them may share one account: six addresses in 30 days, and one at a time, until ten minutes after its last request. It refuses nobody until you start the server with `--multi-tenant --sharing-policy enforce`. The default, `observe`, only logs `machine sharing decision` with what it would have refused, and `off` does not even count. Each team has a record of its own, `machine-bindings.json` in its folder. A laptop that moves to another network counts as another machine, as it does for the provider.

Tenant CRUD lives on the admin-gated `/_subrouter/tenants` endpoints; tenant-scoped reads and account import (`/t/<key>/_subrouter/{accounts,account-status,usage-status,sessions,account-import}`) are authorized by the tenant key itself.

## Selection policy

On startup, Subrouter goes by what its last run read of its Codex and Claude accounts, fetches the usage of those that it has not asked about within ten minutes, and scores each account by its most constrained usage window. The scheduler keeps existing sessions sticky. For a new session it protects low-headroom accounts, spends healthy quota that resets soonest, then breaks ties by live assigned-session counts.

A Claude session also moves when its main model changes (`ops/PATCHES.md` §114). The provider keeps a prompt cache per model, so the first turn on a new model has none to lose. The daemon records the pool (Fable, Opus or Sonnet) of each session's last main-thread turn as `main_model`. A main-thread turn on another pool is ranked across every account and peer, as a cold session is, and stays only when the ranking picks its account again. Back on a model that it ran within the hour, it goes back to the account that served that model. Subagent turns, side requests and Haiku turns never count.
If all else ties, subscription OAuth accounts are preferred before API-key accounts.

The daemon refreshes usage scores used for routing every 10 minutes by default. It never rewrites interactive Codex auth; only an explicit account-manager command such as `sr switch` does that. Configure score refresh with `subrouter serve --sr-switch-interval 5m`, or disable it with `--sr-switch-interval 0`. If `--fetch-usage=false`, scheduled score refresh is disabled because fresh usage is required.

By default, OAuth accounts are forwarded to `https://chatgpt.com/backend-api/codex` and API-key accounts are forwarded to `https://api.openai.com`. Subrouter accepts either `/v1/responses` or `/responses` from clients and normalizes the path for the selected account type.

Live headroom comes from Codex subscription usage. API-key spend comes from the OpenAI organization usage endpoints through stored `sk-admin-*` keys. Claude profile usage comes from the Anthropic OAuth usage endpoint when profile credentials are readable.

See [docs/saturation.md](docs/saturation.md) for the 5h/7d placement strategy and simulation tests.

## Azure fallback for Codex

When the Codex pool cannot serve a Responses request, Subrouter can finish it on Azure OpenAI instead of returning the error. Azure costs money, so it needs your word beside the key: `sr config set pay_when_plans_are_spent on`. The pool stays primary: Azure runs only after the request has spent five pool retries (account failover and transport retries draw on one shared budget), or when account selection fails outright. Quota (429), broken credentials (401/403), upstream faults (408/5xx), and connections that break qualify. A 400 does not, because Azure would reject it the same way for money. Nor does "too many requests", which passes, or a connection that never opened, which says nothing of the plans: such a turn waits.

After Azure answers, the following turns go to the same endpoint for as long as no account here or on a box has room, and back to the pool as soon as one has. Which endpoint that is stands in `azure-codex-pins.json` beside the session store for 30 minutes after the last answer. So long a socket of that session is refused with a 426, since only over HTTPS is the reasoning that Azure sealed taken out again. Session identity is the Codex thread id, not its window index: `X-Codex-Window-ID` arrives as `<thread>:<window>`, the window number changes while the conversation does not, and treating each window as a new session reset both the pin and the account stickiness. Prompt caching is per-deployment and keyed on an identical prefix. Subrouter forwards the `prompt_cache_key` Codex sends, and derives a stable one from the session when it is absent. With several endpoints configured, a session hashes to one of them and stays there.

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

The fallback also catches turn failures that arrive inside an otherwise-200 stream rather than as a status code, on both transports. Failures classify by who can fix them. Client-caused ones (context length, invalid prompt, policy, unsupported parameters) pass through untouched, because every provider refuses them the same way. Quota failures (`usage_limit_reached`, `insufficient_quota`, `usage_not_included`) count as the 429 that they stand for: the turn goes to another account, here or on a box, and to Azure only when none has room. On WebSocket the connection closes with 1013, so that Codex reconnects on that account. Everything else, including any failure code this proxy has never seen, is provider-side by default and is absorbed: Codex treats an unrecognized `response.failed` as the end of the turn (`server_is_overloaded` renders as "Selected model is at capacity. Please try a different model."), so an unknown code forwarded is a turn lost, while an unknown code absorbed costs one Azure attempt and falls back to the original error if Azure refuses it. On SSE the stream is sniffed before any byte reaches the client; on WebSocket the event marks the session for Azure, closes with 1012, and the reconnect is refused with 426, the one status Codex answers by switching to the HTTP transport, where Azure serves the turn.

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

`curl -s http://127.0.0.1:31415/_subrouter/health` lists the endpoints by name under `azure_codex`, with `azure_codex_off` beside them while no turn goes there by itself. Only `/responses` falls back; `/responses/compact`, the model catalog, and `/alpha/search` are ChatGPT-backend endpoints with no Azure equivalent. Team credential storage (`sr storage team`) refuses this fallback, like the other personal-credential routes.

## Token usage

The server counts the tokens every successful model turn spent, per UTC hour, provider, serving account (the final one after any failover), model, and client. It reads only the usage block the provider reports at the end of a response: OpenAI Responses (`response.completed` over SSE or WebSocket, or a plain JSON reply), chat completions (`usage.prompt_tokens`/`completion_tokens`), and Anthropic messages (`message_start` plus `message_delta`, or a plain JSON reply). A turn whose usage could not be read still counts in `requests` and in `requests_without_usage`, never as a zero-token turn.

Counts follow OpenAI's convention: `input_tokens` is every prompt token, and `cached_input_tokens` and `cache_write_input_tokens` are parts of it (Anthropic's cache reads and writes are added back in to match). `reasoning_output_tokens` is part of `output_tokens`.

The client is, in order: the `X-Subrouter-Client` header (1-64 characters from `A-Za-z0-9._-`, otherwise ignored); `user:<hash>` from the user email header, the same short hash the request log uses; the tailnet node name behind the connection when the peer is on a tailnet; otherwise `unknown`. `sr codex`, `sr claude`, and the native provider relay send `X-Subrouter-Client` with this machine's short host name; set `SUBROUTER_CLIENT_NAME` to choose another. The header is stripped before the request leaves for the provider.

```sh
curl -s -H "Authorization: Bearer $ADMIN_TOKEN" \
  "https://subrouter.example/_subrouter/token-usage?since=24h"
```

`since` takes a duration (`24h`, the default) or an RFC3339 time, and reaches back at most 30 days. The reply is `{"since", "generated_at", "rows": [...]}`, one row per hour, provider, `account_id`, model, and client, with `requests`, `requests_without_usage`, `input_tokens`, `cached_input_tokens`, `cache_write_input_tokens`, `output_tokens`, and `reasoning_output_tokens`. The endpoint needs admin access.

For a team, `by=client` adds the hours up: one row for each client, provider, serving account, and model since then, with `first_hour` and `last_hour` in place of `hour`. `/_subrouter/device-usage` is another name for that page. The `sr` launchers send the machine's short host name as the client, or `SUBROUTER_CLIENT_NAME` when a team wants a stable label. The rows hold counters only, and no prompts, completions, credentials, or raw IP addresses.

Rows also carry these fields, each left out when zero, so older logs and older readers still work:

- `account_switches`: turns served by an account that had not served the same session and model within the last hour, while another account had. Caches are per model, so the key is the session and its pool model, and each keeps the last four accounts that served it: concurrent requests of one session that finish out of order on the accounts one failover moved between count that failover once. `account_switch_input_tokens` is the cold part of those turns' input (input minus cache reads), the prompt that went upstream without a warm cache. `account_switches_in_request` is the part a retry layer caused mid-request (failover after the placed account failed); the rest moved at placement (eviction, rebalance, or a reconnect after a failed WebSocket turn). Turns the fallback chain answers (`account_id` `fallback`) are not tracked, and neither are sessions named only by a one-shot `Idempotency-Key` or the per-connection fallback id. The memory is in process, bounded at 20,000 sessions with the least recently seen forgotten first, so the first turn after a restart is never a switch.
- `ttfb_count`, `ttfb_ms_sum`, `ttfb_ms_max`, `ttfb_ms_buckets`, and the same four for `duration`: time from the request's arrival to the first response byte and to the end of the response (for a WebSocket turn, from its `response.create` to the first upstream message and to the terminal event). Buckets are counts per upper bound of 250 ms, 500 ms, 1 s, 2 s, 4 s, 8 s, 16 s, 32 s, 64 s, 128 s, 256 s, then everything slower, with trailing empty buckets dropped. Sums, counts, and buckets add across rows and the max takes the larger, so any set of rows can be merged and a percentile estimated from the buckets.
- `stop_reasons`: turns by the provider's stop or finish reason (`end_turn`, `tool_use`, `max_tokens`, `stop`, `length`, `completed`, `incomplete:max_output_tokens`, `failed`, ...). At most 16 labels per row; the rest count as `other`.
- `upstream_errors`: model requests whose final upstream response was not 2xx, by status (`{"429": 3}`). They are not counted in `requests`.

Rows are written to `token-usage.jsonl` next to the session store every few minutes and at shutdown, and kept for 30 days. No prompt or completion text, email address, or credential is stored; only the counts above. A turn the Azure or Fable fallback answers after the pool gave up is counted under `account_id` `fallback`. Requests the Bedrock gateway or a pinned Azure session serve directly are not in this view yet; their spend stays in `bedrock-cost.jsonl` and `azure-codex-cost.jsonl`.

## Security defaults

- Bind to `127.0.0.1` unless explicitly exposed.
- Do not log tokens, refresh tokens, API keys, request bodies, or full Authorization headers.
- A box keeps the last long requests in memory for up to an hour, in no file and no log, so that a chat that pauses need not be sent again. The Linux service that `sr install-systemd` makes keeps them out of the swap file too.
- Keep Subrouter-managed credentials under `~/.subrouter/codex` locally and `/var/lib/subrouter/codex` on systemd servers.

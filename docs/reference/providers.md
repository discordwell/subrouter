# Providers with an API key

Beyond Codex and Claude, Subrouter routes a set of providers that authenticate
with an API key. Each one owns a path prefix, so a client picks a provider by
the URL it calls and Subrouter replaces the outbound credential with whichever
account it selects.

A route in the daemon does not change how the vendor's own CLI starts. The
[adapter and launcher matrix](../provider-adapters.md) says which providers also
have a launcher, and which were tested with a live account.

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

## Several keys for one provider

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
`/fireworks/v1`, and `/opencode-zen/v1` beneath the Subrouter origin.

Cursor and GitHub Copilot subscription credentials are not included in this API-key
support. Cursor's public API manages Cloud Agents rather than exposing raw
inference, and its CLI has its own authentication flow
([API](https://cursor.com/docs/cloud-agent/api/endpoints),
[CLI auth](https://docs.cursor.com/en/cli/reference/authentication)). The
Copilot SDK speaks JSON-RPC to a Copilot CLI agent/session server rather than an
OpenAI-compatible subscription endpoint
([compatibility](https://docs.github.com/en/copilot/how-tos/copilot-sdk/troubleshooting/compatibility),
[authentication](https://docs.github.com/en/copilot/how-tos/copilot-sdk/auth/authenticate),
[SDK](https://github.com/github/copilot-sdk)). So Subrouter
imports neither product's subscription and cannot fail over to it.

`sr status` groups these under their own provider rather than under Codex. Kimi
OAuth subscriptions report their independent 5-hour and weekly windows and
reset times from Kimi's usage endpoint. The condensed API-key rows report key
health and only quota data the provider actually exposes.

## Launchers for the vendors' CLIs

Native proxy launchers preflight the selected router before starting the vendor
CLI. Hosted or otherwise lease-required routers are rejected until Subrouter has
a native-launcher session-lease client; local and ordinary self-hosted routers
remain supported. New sessions keep provider-and-working-directory affinity.
Kimi's workspace-relative `--continue` operations keep that same affinity;
Qwen deliberately rejects continue and resume operations, as detailed below.
An explicit Kimi session ID instead keeps provider-and-session affinity across
working directories, without reading vendor session files.

## Kimi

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

## Qwen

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
[Upgrades](../upgrades.md#replacing-the-binary-in-place-on-macos).
Replacing a live executable with `cp` invalidates its code signature and macOS
kills every respawn.

## Two protocols against one subscription

Some vendors serve the same subscription over both the OpenAI and the Anthropic
wire protocol. Alibaba's Token Plan is the current example, which is why it has
two entries: `/qwen-token` speaks OpenAI-compatible JSON, and
`/qwen-anthropic` speaks Anthropic Messages. Subrouter forwards bodies
unchanged, so an Anthropic-shaped client can run on that subscription without
any translation in the proxy, the vendor does the adaptation:

```bash
ANTHROPIC_BASE_URL=http://127.0.0.1:31415/qwen-anthropic \
  ANTHROPIC_AUTH_TOKEN=subrouter claude
```

The two entries differ in one detail worth knowing if you add a provider like
this. The OpenAI base already ends in `/v1`, so a client's own `/v1` is
collapsed to avoid `/v1/v1`. The Anthropic base stops at `/apps/anthropic` and
the client appends `/v1/messages` itself, so there the version segment is
preserved, collapsing it produces the duplicated path the vendor documents as a
404.

## Declaring a provider without a release

A provider that differs only in its base URL does not need code. That covers a
subscription plan on its own host, a self-hosted gateway and a relay:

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

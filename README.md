# Subrouter

Subrouter is a local proxy that lets Claude Code and Codex share several accounts. It sends each new conversation to the account with the most budget about to expire, keeps it there so that the prompt cache stays warm, and moves it when that account runs out.

This is a maintained fork of [manaflow-ai/subrouter](https://github.com/manaflow-ai/subrouter). The proxy, the account manager and the supervisor are the work of its authors.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/status-dark.svg">
  <img src="docs/images/status-light.svg" alt="sr status lists two Codex and four Claude accounts, with the share of the week each has left, the time until it rolls, its saved resets and its state.">
</picture>

`Rolls` is the time until the week starts again. `draining 2/5` means that the router is spending what is left of that week, with 2 of at most 5 sessions.

## What this fork adds

- **Weekly pacing.** An account in its last day goes first, and takes only as many sessions as its budget can carry. [How accounts are chosen](docs/design/scheduling.md)
- **One pool on several machines.** Two daemons rank their accounts together, and each can serve the other's turns. A server keeps answering while it updates. [Set up a server](ops/deploy/lightsail/README.md)
- **Machines with no accounts.** `subrouter relay` sends each session straight to the server that holds its account. It is on trial. [Client machines](ops/OPERATING.md#give-a-client-machine-both-boxes)
- **Outages.** When a provider cannot be reached, a turn waits up to 8 minutes and runs again. [What happens when a provider fails](docs/design/failover.md)
- **Saved resets.** `sr status` shows each account's saved usage-limit resets and when they expire. The daemon can claim them. By default it only logs what it would claim. [Automatic resets](ops/OPERATING.md#automatic-resets)
- **Agents that start agents.** `sr agent` runs Codex for Claude, or Claude for Codex, and returns the answer as JSON. [Let one agent start another](docs/guides/start-agents.md)
- **A chart of the week.** `sr plot` shows how fast each provider's accounts spend their week, and how fast they could:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/plot-dark.svg">
  <img src="docs/images/plot-light.svg" alt="sr plot: Claude at 0.99 and Codex at 0.96 of an even weekly pace, a chart of the fastest pace the Claude accounts allow over the next 168 hours, and the three accounts whose budget expires soonest.">
</picture>

Both pictures show [invented accounts](CONTRIBUTING.md#draw-the-pictures-again). The [changelog](CHANGELOG.md) lists the other changes.

## Before you use subscription accounts

Subrouter stores the login of each account that you add and sends requests with it. **Your provider's terms may not allow that, even for accounts that are all your own.**

- [Anthropic](https://code.claude.com/docs/en/legal-and-compliance) says that developers "may not collect, store, or intermediate Claude.ai credentials or session tokens", and that plan limits "assume ordinary, individual usage".
- [OpenAI](https://openai.com/policies/row-terms-of-use/) forbids users to "circumvent any rate limits or restrictions".
- Both forbid making your account available to anyone else (Anthropic in its [consumer terms](https://www.anthropic.com/legal/consumer-terms)).

A provider can suspend an account. Read the terms and decide for yourself. Add only accounts that you own, and do not share them. API keys are the providers' own route for calling their models from other software, and Subrouter [routes those too](docs/reference/providers.md).

## Quick start

You need a Mac with Go 1.26 and the Xcode command-line tools, and Claude Code or the Codex CLI. [Install Subrouter](docs/guides/install.md) covers Linux and the release binaries.

1. Build it and start the daemon. It listens on `127.0.0.1:31415` only.

   ```bash
   git clone https://github.com/discordwell/subrouter.git
   cd subrouter
   make build
   ./bin/subrouter install-daemon
   export PATH="$HOME/bin:$PATH"
   ```

2. Add an account of each kind that you have. Each command opens a browser login of its own, so your present logins stay as they are.

   ```bash
   sr claude addr work
   sr codex add you@example.com
   ```

3. Check that both are there.

   ```bash
   sr status
   ```

4. Start a client on the pool. Plain `claude` and `codex` keep your own login.

   ```bash
   sr claude proxy
   sr codex
   ```

Run `sr` only with a subcommand. Bare `sr` ends in a prompt that switches accounts.

[Getting started](ops/GETTING-STARTED.md) puts plain `claude` and `codex` on the pool too, and adds a second machine.

## What it changes on your machine

`install-daemon` copies the binary to `~/bin` and adds one LaunchAgent. Logins and state are in `~/.subrouter`, and on a Mac Claude logins may be in the Keychain. Neither it nor the quick start edits the settings of Claude Code or Codex. `sr setup` and `sr server use` do. `subrouter cleanup` lists what it would remove, `--yes` removes the daemon, and `--purge` also deletes the stored logins.

## How it decides

A week of a subscription is lost when it rolls, used or not. So Subrouter spends first what is lost first. A conversation that is running stays on its account, because a move would rebuild its prompt cache. For a new one, it leaves out accounts that are spent or close to a short limit, then compares the share of the week each has left with the time until it rolls.

A list of rules makes that choice. `SUBROUTER_BUDGET_ROUTING=1` replaces it with one [budget model](docs/design/scheduling.md#the-budget-model), which works out when each account's budget is lost and measures what a session spends. **It is off by default.** In simulated weeks it wastes less of a large pool under heavy use. For two small accounts it makes no difference, or a slightly worse one.

## Documentation

The [index](docs/README.md) lists every page. The main ones:

- [Operate subrouter](ops/OPERATING.md): meters, deploys, peers, resets, settings and troubleshooting.
- [Claude Code](docs/claude.md) and [Codex](docs/codex.md) through Subrouter.
- [Codex accounts](docs/reference/codex-accounts.md) and [Claude accounts](docs/reference/claude-accounts.md).
- [HTTP routes and headers](docs/reference/http-api.md), and [token usage](docs/reference/token-usage.md).
- [Known issues](ops/KNOWN-ISSUES.md).

## Contributing and security

[CONTRIBUTING.md](CONTRIBUTING.md) has the build, the tests and the rules for a change. Run the tests with `make docker-test`: outside a container, some would reach your own logins. Report a security problem as [SECURITY.md](SECURITY.md) says.

## Upstream and license

The fork contains every upstream commit up to `ec86e8cb` of 26 October 2026. It leaves out upstream's cloud deployments and updater. [`ops/PATCHES.md`](ops/PATCHES.md) records each change against upstream and its reason.

MIT, as upstream. See [LICENSE](LICENSE).

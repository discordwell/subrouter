# Documentation

New here? [Getting started](../ops/GETTING-STARTED.md) takes a Mac from nothing to a working pool in about 30 minutes.

## Guides

- [Install Subrouter](guides/install.md): from source or a release, as a daemon on a Mac or a service on Linux, tab completion, updates.
- [Claude Code through Subrouter](claude.md) and [Codex through Subrouter](codex.md): the launchers, and what each client needs.
- [Let one agent start another](guides/start-agents.md): `sr agent`.
- [Serve over a tailnet](tailscale.md): one daemon for several of your machines.
- [Finish Codex turns on Azure](guides/azure-fallback.md) when the pool is empty.
- [Serve several tenants](guides/multi-tenant.md), and the [production checklist](production.md) for a shared server.

## Running it

- [Operate subrouter](../ops/OPERATING.md): read the meters, deploy and roll back, peer two machines, saved resets, troubleshooting, and the table of settings.
- [Run the Mac's daemon behind the supervisor](../ops/LAPTOP.md): deploys that cut no reply.
- [Set up a small Linux server](../ops/deploy/lightsail/GUIDE.md), measure it and change its size.
- [Give a client machine both servers](../ops/OPERATING.md#give-a-client-machine-both-boxes): `subrouter relay`, on trial.
- [Known issues](../ops/KNOWN-ISSUES.md).

## Reference

- [Codex accounts](reference/codex-accounts.md) and [Claude accounts](reference/claude-accounts.md): every account command.
- [Providers with an API key](reference/providers.md), and which have [a launcher](provider-adapters.md).
- [HTTP routes and request headers](reference/http-api.md).
- [Token usage](reference/token-usage.md) and [transcripts](reference/transcripts.md).

`sr --help` and `sr <command> --help` have the options of each command.

## Design

Six notes say what holds and why:

- [How accounts are chosen](design/scheduling.md).
- [What happens when a provider fails](design/failover.md).
- [When a saved reset is claimed](design/resets.md).
- [How logins are kept](design/logins.md).
- [Running it without a gap](design/running.md).
- [What clients and people see](design/clients.md).

[Where each ruling lives](design/rulings.tsv) is the table behind them. [The log of changes against upstream](../ops/PATCHES.md) is closed, long and in order of time.

These pages are mostly upstream's, about parts that this fork carries: [design notes](design.md) on session leases and session IDs, [team logins with local traffic](local-egress.md), [upgrades](upgrades.md) and [recovering interrupted agent work](recovery.md).

# Changelog

What this fork changes for someone who runs it. Each entry is against the version before it, and `0.2.0` is against [upstream](https://github.com/manaflow-ai/subrouter). Tags named `v0.1.x` are upstream's. [`ops/PATCHES.md`](ops/PATCHES.md) has the reason for each change.

## Unreleased

### Choosing accounts

- An account that would waste part of its week drains up to 72 hours before its roll. Before, draining began 24 hours before.
- An account that is behind on its last day takes more sessions than before.
- A Claude Code subagent is placed on its own and not on its session's account. A fork stays with its session.
- A conversation is placed again when its main model changes.
- Opus and Sonnet stay off the share of a week that an account's unspent Fable meter needs.
- A Fable turn looks for Fable on every machine before it is answered by Opus.
- Many sessions that start at once spread over the accounts, because each counts from the moment it is placed.
- Haiku is ranked on the limits that Anthropic applies to it.
- `SUBROUTER_BUDGET_ROUTING=1` places new conversations by one model of when each account's budget is lost, in place of the rules. The number of sessions on an account then follows what a session was measured to spend. It is off by default, and [helps large pools only](docs/design/scheduling.md#whether-to-turn-it-on). `srq pool --why` prints its view.

### Saved resets

These apply only where you have turned claims on.

- A saved reset is claimed in the last hour before it expires, whatever is left of the week.
- An empty account that no conversation is on claims its reset when the pool is short, one account at a time.

### Several machines

- `sr peer` adds, lists and removes a peer. The running daemon reads the change by itself.
- A peer that stops when idle can be given a command that wakes it.
- A client pinned to an account that this machine does not hold is served by the peer that does.
- A Linux server that is deployed with `ops/deploy/lightsail` keeps answering during a deploy.
- `subrouter relay` runs on a machine with no accounts and sends each session straight to the server that holds its account. It is on trial.
- For a client on another machine, a server ranks its own accounts and its peer's alike.

### Commands

- `sr agent` starts Claude Code or Codex through the pool and prints the answer as one JSON object.
- Every Codex account command can be spelled `sr codex <verb>`, and says what it did to the pool.
- `sr claude push` takes the name of a server. A browser login under a name that a server already holds moves to that server.
- `sr completion` prints tab completion for zsh and bash.
- `srq tokens` shows each account's tokens by kind, and their cost at API list prices.
- `sr status` prints each fact once: the week and Fable first, the plan in the title, and one `Status` column.
- `sr plot` finds a Codex week by its length, so an account that changed its plan stays in the chart.

### Fixed

- Subrouter and Claude Code no longer sign each other out when they refresh one login.
- A login that is being moved between machines ends in one place, even when the move is cut short.
- A daemon with thousands of stored sessions no longer spends most of its processor time on reading them.
- A request that has stopped moving no longer holds up a restart, and a large turn that changes accounts gives its upload slot back.

### Removed

- Google logins. `sr agy`, `sr antigravity`, `sr gemini` and the `/antigravity` route are gone, because Google's terms for Antigravity prohibit using its login in other software. **A `serve` that is started with `--antigravity-upstream` or `--antigravity-local-credential` now exits.** Remove the flag first.
- Upstream's Google Cloud, Cloudflare and macOS deployments, `subrouter front` and `subrouter listener-transfer`.
- The reader of browser cookies that showed a Claude account's prepaid balance.
- `srdash`, `claudemode`, `codexmode` and the Python `sr-plot` in `ops/bin`. `sr plot` stays.

## 0.2.0, 2026-11-25

The first release of the fork. It contains upstream's `main` up to `ec86e8cb`.

### Choosing accounts

- New conversations go by weekly pace: the share of the week that is left against the time until it rolls. An account in its last 24 hours drains first, with a limit on its sessions.
- A warm conversation keeps its account until that account cannot serve it.
- Fable has a meter of its own. When it is spent, Opus answers.
- An account whose weekly window has not started gets one request to start it.
- An owner can hold back a share of an account, or keep an account for pinned sessions only.
- The limit on requests at once for each account adjusts itself.

### Several machines

- Two daemons rank their accounts together, and each can serve the other's turns, over a pinned certificate or a tailnet.
- `sr claude move` takes a login to another machine. A login that renews itself is never left in two places.

### Outages

- A turn whose provider cannot be reached waits and runs again, for up to 8 minutes.
- A failed name lookup falls back to the last address that worked.
- A peer counts as down only after 15 minutes without an answer. Its conversations then move to other accounts.
- On a Mac, a stand-in can answer Claude Code from another machine while the daemon is gone.

### Saved resets

- `sr status` shows every saved reset with its kind and expiry. `sr claude reset` and `sr codex reset` claim one.
- The daemon can claim an account's reset when the account runs out. By default it only logs what it would claim.

### Seeing what happens

- `sr plot` charts the burn of the week and the most that is still possible.
- `/_subrouter/pool` is a page that shows the ranking, with the reason for each place.
- `srq` answers questions about the daemon: which account serves a session, what the pool looks like, and how fast it burns.

### Running it

- A deploy under the supervisor cuts no reply. A watchdog loads the daemon again if something unloads it.
- `ops/` holds the scripts that deploy and roll back a Mac and a small Linux server, with their tests.
- Releases, `install.sh` and `sr server install` use this repository. The Go module is `github.com/discordwell/subrouter`.

### Access

- A daemon that listens beyond this machine needs a proxy token to start. `--tailscale-auth` needs a list of users or tags.
- `sr token` makes a token with one role for each caller.
- Commands that send a login to another machine exist only where a `remote.key` file is present.

### Not carried from upstream

- `sr update`, `sr rollback` and the npm and PyPI packages.
- Upstream's retries of an overloaded request for up to 8 minutes on one account, with their settings. The wait described under Outages replaces them.

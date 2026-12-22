# How accounts are chosen

Subrouter answers two questions for each request. Does this conversation already have an account? If not, which account should take it?

The code is the `selectacct` package. `Scheduler.compare` in [`explain.go`](../../selectacct/explain.go) is the ranking, and every ranked account carries the reason for its place.

## A conversation stays where it is

A provider keeps a prompt cache for each account. A conversation that moves pays to write its whole history into a new cache. So a warm conversation keeps its account, whatever the ranking says about new work. Warm means that a turn is running, or that one ran in the last 60 minutes.

Three things move a warm conversation:

- Its account cannot serve it: a spent limit, a dead login, or the owner's reserve.
- Its main model changes. The cache is per model, so the first turn on a new model has none to lose. Subagents and Haiku turns do not count as a change. `SUBROUTER_RELEASE_ON_MODEL_CHANGE=0` turns the move off.
- It spends the week that the same account's Fable meter still needs ([below](#fable-and-the-week)). It moves once, and only when another account can take it.

A conversation that has been idle for an hour is ranked again on its next turn, as a new one is.

A Claude Code subagent has a conversation of its own and so a cache of its own. Subrouter places it by itself, under the name `<session id>:agent-<agent id>`. A fork stays with its session, because it starts from the session's cached prompt. `SUBROUTER_SUBAGENT_OWN_PLACEMENT=0` keeps every subagent on its session's account.

## Which accounts may take new work

An account is out of the ranking for new conversations when one of these holds:

| Condition | Detail |
|---|---|
| A limit is spent | Any window at 100%. A 429 for quota marks it at once. |
| The login is dead | Revoked, refused, or on hold. |
| The owner's reserve is reached | `SUBROUTER_RESERVED_ACCOUNTS` holds back a share of the week. The hold ends 24 hours before the roll. |
| Under 5% of the 5-hour window is left | Or the burn so far would overrun that window. An account that reports no 5-hour window is not held to one. |
| Its queue is closed | 16 or more requests wait for one model on it (`closed_queue` in `admission.json`, `0` turns this off). Conversations already there stay and wait. A new one goes elsewhere, or gets the 503 `pool_exhausted` when nothing else is left. |
| It takes pinned sessions only | `SUBROUTER_PIN_ONLY_ACCOUNTS`. |

An API key has no such conditions. So it can be billed while a subscription still has quota but is held back by its five-hour window.

A [peer](../../ops/OPERATING.md#peer-the-laptop-with-a-box) decides for its own accounts and publishes the verdict. The local daemon ranks them beside its own and never overrules a refusal.

## In what order

The first line that separates two accounts decides:

1. Subscription logins that can take new work, then API keys, then the rest.
2. Accounts that did not just refuse this model for capacity or rate.
3. For Opus and Sonnet, accounts whose week is not needed for Fable.
4. An account whose weekly window has not started. A Codex week starts at its first request, so one conversation is sent to start the clock.
5. Accounts that are draining, the one that rolls soonest first.
6. Accounts chosen for a saved reset. This applies only where `SUBROUTER_AUTO_RESET=1`.
7. **Weekly pace:** the share of the week that is left, divided by the time until it rolls.
8. The share of the 5-hour window that is lost soonest.
9. For an agent on this machine, a local account before a peer's. Then more left, then fewer sessions.

Weekly pace does most of the work. It is highest for the account that has the most to lose per hour. Two accounts with 40% left are not equal when one rolls tonight and the other in five days. Four factors adjust the pace. For an agent on this machine, a local account counts double. For one on another machine, all accounts count alike. One that holds an unclaimed weekly reset counts double again, because the week behind the reset can be spent too. For Opus and Sonnet, an account with little Fable left counts up to double. Each running session lowers an account's pace, by 13% for the first, so work spreads.

Two simpler rules were left behind. Taking turns ignores that an account near its limit will refuse. Taking the account with the most left, which is upstream's basis, lets a full week expire on an account that rolls tonight.

## Draining an account before its week rolls

What is left of a week at its roll is lost. So in the last 24 hours an account goes ahead of the others and takes a limited number of sessions, so that they do not all meet its limit together:

- One session for each 6.25% of the week that is left, up to 4. When that is too few to spend the week by the roll, the count goes higher, up to `SUBROUTER_PACED_SESSION_CEILING` (20).
- One session when its 5-hour window could not carry more.
- At most 4 for 15 minutes after a rate limit that is not about quota.

A lower allowance only stops new sessions. Those already there stay.

An account can drain up to 72 hours early. The daemon measures each local Claude account's burn over the last two hours. When that burn would leave more than 5% of the week unspent at the roll, the account joins the drain behind those that roll sooner, and leaves it once its sessions burn fast enough. `SUBROUTER_EARLY_DRAIN=0` turns this off, `SUBROUTER_EARLY_DRAIN_HOURS` moves the 72 hours, and `SUBROUTER_PACE_WASTE_THRESHOLD` the 5%. An account that holds an unclaimed weekly reset drains once under 25% of its week is left.

A session is live while one of its requests is under way. A request that waits in the queue burns nothing and does not count. An account with no measured burn is sized on 1.5% of a week an hour for each session, and the log says `burn_source=default`. That needs a current 5-hour reading, because the 5-hour window is what stops a wrong guess. `SUBROUTER_PACED_ALLOWANCE=0` keeps every account at the count of 1 to 4.

## Fable and the week

A Fable turn spends two meters: the account's Fable meter and its week. An Opus or Sonnet turn spends the week alone. If Opus empties the week, the Fable that is left can no longer be used. So an account with Fable left keeps back the share of its week that the Fable meter still needs. Opus and Sonnet go there only when every account that can take them is in the same state. The hold ends 24 hours before the roll. `SUBROUTER_FABLE_WEEK_HOLD=0` turns it off.

## Many conversations at once

A placement counts from the moment the daemon chooses, before the request is under way. The daemon makes one choice at a time. So twenty subagents that start together fill a draining account to its allowance, and the rest go to the next accounts in order. The daemon also counts what it sent to a peer since the peer's last report. `SUBROUTER_PLACEMENT_LIVE_AT_CHOICE=0` turns this off.

## The budget model

The order above grew one rule at a time, and its rules can disagree. The `internal/budget` package replaces the ranking with one rule: **spend first what is lost first.** An account's budget is lost when its week rolls or when its saved reset expires, whichever comes first. The week behind a saved reset is budget like any other. A five-hour window limits how fast a week can be spent, so such an account is started earlier.

**It is in use, and off by default.** `SUBROUTER_BUDGET_ROUTING=1` lets the model place new conversations. The table of conditions above still applies, a warm conversation still stays, and resets are still claimed by the old rules. If you run several machines, set it on every one. The switch goes away with the rules that the model replaces.

With the switch on, the number of sessions on an account follows what a session was measured to spend. An account of the largest Claude plan takes 16. As its deadline comes near, it takes the number that spends what is left in time, from 1 to 64. Smaller plans take fewer. The daemon measures Claude sessions over the last two hours and assumes a fixed figure for Codex. When Anthropic answers 429 to several sessions within five minutes, the most that the account takes falls to three quarters of what is running, and climbs back while it is quiet. No limit on sessions had been seen when this was written, so 64 is a chosen number.

With the switch off, the daemon still ranks the accounts both ways at each placement and logs both answers as `placement by budget and by the rules before it`. `srq pool --why` prints one line per account, such as "loses 3% of a week in 15h, when its week rolls".

### Whether to turn it on

`internal/poolsim` plays both through the same weeks, on a fake clock, against the most that any policy could have served. On one recorded pool, in Claude Max 20x weeks lost, over three draws of session lengths:

| Demand, against the recorded week | Rules above | Switch on, on every machine |
|---|---|---|
| 1x | 0.3 | 0.3 |
| 1.5x | 0.8 | 0.5 |
| 2x | 1.4 | 0.5 |
| 3x | 3.1 | 0.9 |
| 4x | 1.8 | 0.5 |
| A week of the whole pool in 2.5 days | 4.0 | 0.5 |

**A small pool gains nothing.** This is the share of the most possible work that was served:

| Pool and demand, against what it refills | Rules above | Switch on |
|---|---|---|
| 2 Claude Pro, 0.9x | 82.5% | 81.5% |
| 2 Claude Pro, 1.6x | 87.1% | 87.7% |
| 4 Claude Max 5x, 0.9x | 98.5% | 98.3% |
| 4 Claude Max 5x, 1.6x | 98.1% | 98.8% |

Session lengths and the five-hour windows of the small plans are assumed, and refused work does not come back. Do not read anything into a difference under half a week, or under one point. Run it yourself:

```bash
go run ./cmd/poolsim -policy '^(today|fleet)$' -seeds 3 \
  -scenario '^(live [0-9.]+x|ramp|(2 Pro|4 Max 5x) (steady|heavy))$'
```

## Where the readings come from

- **Codex:** the usage answer of each ChatGPT login. The window is recognized by its length, because its name has changed.
- **Claude:** Anthropic's OAuth usage endpoint.
- **API keys:** they have no window. Spend comes from OpenAI's organization usage endpoint, with a stored `sk-admin-` key.

The daemon reads usage when it starts and every 10 minutes after that. `--sr-switch-interval` changes the interval, and `0` stops the reads, as `--fetch-usage=false` does. A reading that is missing or old is treated as unknown, never as empty or full.

Reading usage never touches your own logins. Only a command such as `sr switch` writes to Codex, OpenCode or pi.

## See a decision

- `sr status` prints the router's verdict in its `Status` column.
- `srq pool` prints each account's meters, verdict and running sessions.
- `http://127.0.0.1:31415/_subrouter/pool` is the ranking as a page, with the reason for each place.
- `srq serving <session id>` names the account that serves a conversation.

[Operate subrouter](../../ops/OPERATING.md) explains every column, setting and log line.

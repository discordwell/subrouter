# Operate subrouter

This guide is for a Mac that runs the daemon as [GETTING-STARTED.md](GETTING-STARTED.md) sets it up, with an optional Linux box as a second daemon. The how-to sections come first, and the reference tables are at the end. A § number points to the section of [PATCHES.md](PATCHES.md) that records why the behavior exists.

## Read the pool correctly

### Ask the daemon, not the CLI

The daemon decides where a session goes, and it publishes that decision. Read it there:

- `srq pool` shows each account's meters and the daemon's new-session verdict.
- `srq serving` shows which account serves a session.
- `GET /_subrouter/usage-status` is the JSON both commands read.

`sr status` is a view for the human at the terminal. It and `sr plot` show what this machine's daemon knows: its own accounts, and each box as the daemon's link to it last read it. They work nothing out themselves and ask no provider. `sr status --why` shows the router's order. [Read `sr status`](#read-sr-status) explains the columns.

A Codex account enrolled with owner claims has the ID `codex-owner-<hash>`, and its `usage-status` row carries the hash in `email` as well. Its `label` normally holds its login email. `sr status`, `sr plot`, `srq pool` and the pool board name every account by its `label`, or by its ID when it has none, and `srq pool --json` gives both, as `id` and `name`. A command that takes an account, such as `srq dir`, takes the ID.

### Read `sr status`

The Claude and Codex tables print each fact once (§113):

```
Claude · Max 20x ($200) · % left
Account              Week  Fable          5h  Rolls  Resets       Status
───────────────────  ────  ─────────────  ──  ─────  ───────────  ──────────────────
alpha                100%   100%              6d15h
bravo                 48%     0%              5d13h               Fable out
charlie@example.com  100%   100%              4d15h               active
delta                  1%     0% (2h25m)  0%  3d2h   1 Fable 3/9  5h out, back 2h25m
echo                   0%    58%              3d     1 Fable 3/9  week out
foxtrot                7%    80%              1d1h   1 Fable 3/9  draining 0/2
```

- The title names the provider and, when every account shares it, the plan with its monthly price: `Pro ($20)`, `Max 5x ($100)` or `Max 20x ($200)` for Claude, and `Free`, `Go ($8)`, `Plus ($20)`, `Pro 100`, `Pro 200` or `Pro 500` for Codex. When the plans differ, a `Plan` column follows `Account` instead. A server from before §113 says only `Max`, with no price. A plan the table does not know prints as the provider names it.
- `Week`, `Fable`, `Opus`, `Sonnet` and `5h` are percent left. `Opus`, `Sonnet` and `5h` appear only when a row has that reading. A Fable, Opus or Sonnet meter that rolls more than an hour apart from the week carries its own time, as `0% (2h25m)`.
- `Rolls` is the time to the weekly roll. A spent week whose reading is past its roll reads `stale`.
- `Resets` is the account's saved resets ([Saved resets](#saved-resets)). An account with none left prints nothing.
- `Status` is the first of these that holds: `not serving` on a Codex record that its daemon refuses ([A Codex account that does not serve](#a-codex-account-that-does-not-serve)); a dead or unread login (`revoked`, `org disabled`, `error`, `usage throttled`, or for an API key `credit spent, probe in 3h`); a spent meter (`week out`, `5h out, back 2h25m`, `Fable out`; Codex also `limit reached` and `spend cap reached`); the router draining the account (`draining 0/2`, sessions in flight of its allowance); `active`; the router refusing a new session, in its verdict's words (`below reserve`, `at cap 2/2`, `5h low`, `holdout`). A row without a verdict says nothing of what the router would do.
- `Spend`, the server's cost tier, and the spend order in the title appear only when an account is not on its plan, an API key. `Extra usage` appears only when an account has paid usage on.

A Codex table has the same shape with no Fable column. The numbered table of bare `sr` adds `#` in front. On a narrow terminal the saved resets lose their date first, then the wordy columns shrink. Where two Codex records share a login email, each one's name adds `(workspace <id>)`.

The boxes follow this machine's accounts, each under `Server: <name> (<the address of the daemon's link>)`. A box that missed a question shows its last good reading and `last answer 20s ago, trying again`. Once it has been silent for two minutes, the line is red and says since when and why: `no answer since 14:05, trying again: ...`. The daemon asks again whenever somebody looks or a chat is placed, at most every ten seconds. `sr status --json` has both times for each box, under `boxes`. Under a table, `not a fresh reading` names each row whose last read failed.

A server that is only in `servers.json`, with no link from the daemon, is not in the table. `sr server status <name>` asks it.

While the daemon keeps an account out after a refused turn, a spent meter stands in that row's `windows` on its page (`/_subrouter/usage-status`), and `measured_windows` has the meters as they were read. The table shows the measured ones. `login_unusable` says what keeps a login from working, and the table then says `error`, with the repair below it.

`sr status --json` is this machine's accounts alone. A Claude or Codex account's `state` and its `Status` cell come from one function, so they cannot disagree: `error` for a dead login and for `not serving`, `cooked` for a spent week, `temp` for a spent 5h or credit, then `active`, `protected` where the router refuses a new session, `rec`, and `ready`. Each Codex account has `serving`, and `not_serving_reason` while it does not serve, when its daemon says so. An account that does not serve is left out of `summary.usable`.

### What only you can do

`sr status` ends with a line for each thing that waits for you. The same lines stand below the status line of a chat that `sr claude` started, and come after a chat of `sr codex` has ended. Each begins with what to do. A command in it is typed on this machine as it stands, also for an account of a box, which needs the box in `sr server list`:

```
sr claude addr alpha: its login ends between 2026-12-30 and 2027-01-02 (and 3 more)
```

There are three:

- A saved reset may go unused: in its last day when no daemon claims it by itself, in its last 20 minutes when one should have. With `--expiring` the command uses a reset that ends within a day, or none, so the line does no harm when it is typed twice or too late. Anthropic lets you use only the reset that it names next. When that is another one, the line comes without a command and says so.
- Every account of Claude, or of Codex, has under 5% of its week left, or its owner keeps what is left. A single account says so in its own row.
- A login no longer works, or ends within five days of its date. The line names the one that ends first, and last one that stopped working over five days ago. It counts every login that is due within eleven.

A line stands while it is true and goes when it is done. Nothing else is told this way: what the daemon can wait out or go around, it does.

### Without the daemon

With no daemon there is no table. `sr status` says so and how to start it (`sr daemon start`), names the boxes that `sr server status <name>` can ask meanwhile, and exits 1. It starts nothing itself. On a box, whose daemon listens on its tailnet address alone, only root and the daemon's own user may ask it: `sudo subrouter status`. A daemon that is still reading its accounts after 15 seconds gives its last figures, and a line above the table says how old they are.

### Read one account

`sr status --why` lists every account of the pool in the router's order: its machine, its chats of the most it takes, whether it takes new ones, and why or why not in a sentence.

The lines at the foot of `sr plot` say what is lost at the present pace, and what an hour would save it. Each line is for the accounts that the same agents reach: this machine's own, unless other machines send turns here, and those of the boxes. A saved reset counts as a week, which has to be spent before the reset can give another. The pace is by the last six hours. It does not know that a five-hour window slows an account down. `sr plot --json` has the same groups with every loss and its time, and what each provider's whole pool spent an hour over the last hour, six and 24, in weeks of the standard plan.

`sr status <chat id>` says which account a chat was sent to last, since when, why, and where it was before. The first eight characters of the id are enough. `sr status --chat` is the chat of the agent that runs it. The daemon that chose the account keeps the record, and this machine's daemon asks the boxes for theirs. Where the one that chose can't be asked, the page says "not recorded here", as for a chat that was placed before the records.

`sr claude first <account>` and `sr codex first <account>` send new chats to that account before all others, for the whole pool, and running chats stay where they are. The wish ends when the account's week rolls. `--until 18:00`, `--until 3h` or `--until "2006-01-02 15:04"` names another time, a week ahead at most, and `--until empty` ends it once the week is spent. `--off` takes it back. While the account takes no chats, because its window is out, its login is refused or its machine is away, the next account takes them, and it is first again when it does. The command then says why and exits 3. An account for pinned chats only is refused. Without a name the command lists what is on. `sr status` shows `first` in the Status cell, and below the table who asked, until when, and how to take it back. The daemon that holds the account keeps the wish in `first.json`, beside its record of the resets that it used. It must run a build that knows the command, and so must every daemon that is to go by the wish. With `SUBROUTER_BUDGET_ROUTING=0` a daemon does not go by it.

A script can go by the exit status of these commands and of `sr claude reset`, `sr codex reset`, `sr claude first` and `sr codex first`: 0 is done, or yes. 1 is that the command could not find out, or changed nothing. 2 is a wrong question, and nothing was sent. 3 is no: the account takes no new chats, or nobody knows the chat. 4 is a reset that was sent and whose answer is lost, so look before you try again.

`sr status <account>` is the page of one account, on this machine or on a box. It takes the name in the table, the login email or the ID, in full and in any case. A part of a name that several accounts share lists them. It begins with whether the account takes new chats and why, how fast it is spent and would have to be, and whether its saved reset can be used now. With `--json` it is the account's entry of `sr status --json`. Below the account's row it shows:

- each saved reset with its kind, its count and its expiry. A date that was not read is said so;
- the last decision on claiming one, with its reason;
- the tokens by kind over the last 24 hours and 7 days, and what they would cost at API list prices;
- the cache rebuilds by cause, with the tokens that they wrote;
- how far each meter rose in the same time, in points of 100.

The last three are the `tokenomics` block ([Read an account's tokenomics](#read-an-accounts-tokenomics)). `srq tokens` has all accounts side by side.

### A Codex account that does not serve

The daemon serves a stored Codex OAuth record only when an isolated login made it, or a server attested it (`sr codex attest-legacy`, or a box's attested transfer), and `~/.codex` does not hold the same refresh-token chain (§23). It never refuses an API-key record. Any other OAuth record reads `not serving` in its `Status` cell. Its daemon reads no meters for it. `sr status` prints one line under the table for each:

```
alice@example.com does not serve the pool: it is your own Codex login (~/.codex). Its daemon does not read its usage. Give the pool its own login: sr codex add alice@example.com
bob@example.com does not serve the pool: it was stored before isolated logins. Its daemon does not read its usage. Give the pool its own login: sr codex add bob@example.com
All at once: sr codex migrate-isolation
```

`sr status --json` gives the reason as `not_serving_reason`. It is `personal-login` for your own login, which a switch or `sr import` made, and `legacy` for a record stored before isolated logins. It is `shares-personal-login` for an isolated or attested record whose chain `~/.codex` holds. Run the `sr codex add <email>` the line names, or `sr codex migrate-isolation` for every such record at once. Each is a browser login. `sr list` marks such a record `(not serving)`, and `sr doctor` and `sr codex isolation-check` print the same lines (§136). Codex renews your own login, and no `sr` command does.

A Codex row whose credential fails shows a footnote with its repair: `re-add with: sr codex add <login email>` for a local login, `re-add with: sr add-key` for an OpenAI key, and `re-add with: sr add-key --provider <p>` for another provider's key. For a login on a server the command is typed on this machine too, as `SUBROUTER_CODEX_SERVER=box sr codex add <login email>`. For a server's key a machine with `remote.key` says `re-add on that server with: …`.

### Read the router's verdict

`sr status` prints the router's own verdict in `Status`, and the JSON's `protected` is the same verdict. An account below the reserve or at its cap is refused a new session, and still keeps the sessions it has. The router also routes an account in its burndown window, and there it ranks the account above every healthy one until the account reaches its session allowance (`at_cap`). Burndown covers the last 24 hours before the weekly roll. It also covers an account that holds an unclaimed reset that gives back the week once less than 25% of its week is left (§56). A Fable reset, which clears only the Fable limit, holds nothing (§64). It also covers an account whose own burn would leave budget unspent at a roll up to 72 hours away ([An account that would waste its week drains early](#an-account-that-would-waste-its-week-drains-early), §110). An account at 8% left can be the router's first pick for a new session, and so can an idle one at 100%.

The router's verdict is `normalized.new_session` on each `usage-status` row. `srq pool` prints it as `new=`:

| `new=` | Meaning |
|---|---|
| `yes` | Preferred for a new session. |
| `yes (burndown n/m)` | Draining before its roll. `n/m` is the sessions in flight against its allowance. |
| `fallback (<reason>)` | Takes a new session on this daemon only when nothing preferred is left. |
| `NO (<reason>)` | Evicted. It takes no new session. |
| `NO (pin_only)` | Takes pinned sessions only ([Keep an account for pinned sessions only](#keep-an-account-for-pinned-sessions-only)). It takes no new session from the pool. |
| `?` | The daemon published no verdict. |

The reasons are `eligible`, `burndown`, `exhausted`, `holdout`, `at_cap`, `short_floor`, `below_reserve`, `burn_projection`, `queue_closed`, and `pin_only`, plus `auth_invalid` for a login this daemon checked and found dead. A peer that refuses a forwarded turn names one of these, or `unknown_account`, `machine_policy`, or `not_oauth`. The order the router itself uses is `rank` and `reason` in `GET /_subrouter/pool.json`.

An Opus or Sonnet turn ranks an account whose Fable meter is spent at up to twice its weekly pace: the Fable-spent preference (§65). So Opus and Sonnet work goes to accounts with no Fable left, and the accounts with Fable left keep their week for Fable. The reason names it, `higher weekly pace after the Fable-spent preference and the live-session discount`, when it decided. It is a factor in the weekly pace clause, below the drain and the accounts chosen for a reset, so it never takes a new session from an account in its last day or from a chosen one, and it never moves a session. A peer's account ranks on the Fable meter its owner publishes, `normalized.fable_week_spent`. Since §104 that holds too when this daemon ranks the peers' accounts alone because its own pool cannot serve the turn, which on a laptop whose own account is held out is most new sessions. A Fable or Haiku turn never ranks on it. `SUBROUTER_FABLE_SPENT_PREFERENCE=0` turns it off.

### Window names differ by provider

`usage-status` rows carry the provider's own window names. A lookup that uses one provider's names on the other provider's rows finds nothing, and a script that reads nothing as zero headroom reports healthy accounts as spent.

| Provider | Window | Meaning |
|---|---|---|
| Claude | `5h` | The short window. Since about 2026-10-31 Anthropic sends none for Claude Max accounts. A Claude account with no `5h` reading is not floored on it (§62). |
| Claude | `7d` | The week. This is the budget that runs out. |
| Claude | `oauth-apps-weekly` (header `7d_oi`) | The Fable meter, read from the usage answer's `limits[]` Fable row, else from `seven_day_oauth_apps` (§64). It is independent of `7d`, and it can read over 100%. |
| Claude | `opus-weekly`, `sonnet-weekly` | Present only when Anthropic reports them. Opus and Sonnet spend `5h` and `7d` (§24). |
| Codex | `primary`, `<model>/primary` | The week. Codex has no short window. |
| Codex | `reached` | The limit is reached. |
| Codex | `spend`, `spend/reached` | A usage-based seat's monthly spend cap (§42). |

Prefer each row's `normalized` block, which is the scheduler's own reading: `headroom`, `short_headroom`, `weekly_headroom`, `seconds_to_weekly_reset`, `fresh` (§13), and `weekly_unstarted` (§86). `srq` already does this.

### A missing window means unknown

A window that is absent means the daemon has no reading. It never means unspent, and it never means spent. `srq pool` prints `??` for a value it does not have, and `-` for a window the provider does not send. A row with `"fresh": false` carries the last good reading past a failed fetch, and a row with `sweep_cut: true` was cut by the sweep's deadline (§18). Treat both as stale.

### Meters that mislead

- `ResetAfterSeconds: 0` on `5h` alone is normal. Nothing has been spent in that window. `5h` and `7d` both at zero means the account was never activated. Sign in on the provider's site and accept the terms.
- `normalized.weekly_headroom` is not the week left. It is the measured week less this daemon's live debit since its last reading. Read the week from `windows`.
- A new subscription inherits the account's running week. It can arrive with a day of week left and go straight into burndown.
- A Claude account carries an email in `/_subrouter/accounts` only when its profile is named after one. The profile name is the identity. Codex accounts carry their email.

### New sessions go where budget is lost first

A new session goes to the account whose budget is lost first: when its week rolls, or when its saved reset expires (§146). An account takes 16 sessions as a rule and up to 64 when it has to be spent (§156), fewer on a smaller plan. A warm session stays. An API key, and a Codex seat that is billed by use, take a session only when no plan can. `srq pool --why` prints the order and the reason for each account. The rules on draining, pace and the Fable hold below order new sessions only with `SUBROUTER_BUDGET_ROUTING=0`.

### An unstarted week is started at once

A Codex weekly window starts on the account's first request, then counts down whether or not anyone spends. This happens at first and again after every weekly roll, so an idle account is unstarted once a week. Until its first request the account reads its whole week as left: the reset equals the window's length. Two things start such a week.

The daemon that holds the account starts it itself (§90). Within seconds of a reading that says one of its own Codex accounts has not started its week, it sends one tiny Codex turn on that account: "Reply with one word: ok", asked of `gpt-6.2-sol` at low effort, with no tools. The turn goes to that account's own upstream, the way a turn pinned to the account goes, and never to another account, a peer or a fallback. It leaves no session and no transcript, and its answer is read and thrown away, never logged. The daemon marks the account as a new session would, so the next new session is not also pulled there, and a new session that got there first leaves it nothing to send. It never sends for a peer's account: the peer sends for its own. It never sends for an account whose credential is dead or that the router would not serve, or for one under a capacity or rate-limit mark. If a newer reading still says unstarted once the mark has expired, it sends again: 10 minutes after the first send, then 20, 40 and so on, at most 6 hours apart. A failed send counts too.

The router also gives such an account the next new session ahead of every other account that can take one, on this daemon or on a peer (§86). Only machine policy, a worse selection tier, a capacity or rate-limit mark, the new-session test, and the machine-binding clauses rank above it. After that session, or the daemon's own turn, the daemon marks the account for 10 minutes, and the account ranks on its pace like any other. If a reading still says unstarted when the mark expires, the account takes the next new session first again. So a send that failed, or that did not start the clock, still leaves the next new session to start it. A warm session never moves for this. Only a new session, or a cold session that ranks again anyway, goes there.

To see it:

- `srq pool` prints `unstarted` beside the account's roll, and `start sent HH:MM` beside that once the daemon sent its turn, in this machine's time. `x3` after it means the third send in a row. `srq pool --json` carries `weekly_unstarted`, `self_start_sent_at` and `self_start_sends`.
- The account's `usage-status` row has `"weekly_unstarted": true` in `normalized`. A quota pool's entry has it for that pool's own week, such as the Spark pool's. It is left out when false. Once the daemon sent its turn, `normalized` also has `"self_start": {"sent_at": ..., "sends": N}`: the last send, to the second in UTC, and how many it has sent in a row. It is left out before the first send, and again once a reading shows the clock running.
- `GET /_subrouter/pool.json` gives the row `"weekly_unstarted": true`, the state `pristine` and a PRISTINE fuse, and `self_start` as `usage-status` has it. Its `state_note` says, in words, whether the account's daemon sent its request and when, whether the next new session goes there, and until when the priority is off. A peer's row says what the peer's daemon sent. Its `reason` is `its weekly window has not started; one new session starts its clock` where that clause set its rank. The board at `/_subrouter/pool` shows `start sent HH:MM` beside the fuse.
- Each send logs `weekly window not started; the daemon sent one request to start its clock` at Info, or `weekly window not started; the daemon's request to start its clock failed` at Warn. Both carry `account`, `model`, `status` (0 when no answer came), `sends` (the count in a row), `duration_ms`, `priority_off_until` and `next_send_after`, and a failure carries `error`.
- After three sends without the week starting, `weekly window still not started after the daemon's requests` is logged once at Warn. When a reading shows the clock running after sends, `weekly window started after the daemon's request` is logged at Info with `sends`.
- Each session sent to start a week logs `weekly window not started; this new session starts its clock`, with `account`, `peer` for a peer's account, and `priority_off_until`. The `remote pool decision` line names the same clause in `clause`.

A peer's send changes no ranking here. Until the peer's reading turns, this daemon can still send that account one new session of its own.

`SUBROUTER_SELF_START_WEEK=0` turns the daemon's own turn off. `SUBROUTER_SELF_START_MODEL` names another model for it. `SUBROUTER_START_UNSTARTED_WEEK=0` turns the priority and the session marks off. The two are independent: with the priority off, the daemon still sends its turn and marks the account. Either way the daemon still reads and publishes the fact, and a peer ranks on it by its own switch.

### An account that would waste its week drains early

An account that nobody spends keeps its week to the roll, and the roll takes it. So a local Claude account whose own burn would leave more than `SUBROUTER_PACE_WASTE_THRESHOLD` (5 points) of its week unspent at a roll up to 72 hours away joins the drain then, not in its last 24 hours (§110). The burn is what the daemon measured on the account over the last 2 hours, from its own readings: 0 for an idle account.

- It drains behind every account that rolls sooner, those in their last 24 hours included, and ahead of the accounts chosen for a saved reset and every steady account. It takes the drain's allowance: up to 4 sessions by the taper, more if the time left needs them (§72).
- It needs a current reading and 30 minutes of its own readings. After a restart, an account is not in it until its readings span 30 minutes.
- The owner's reserve is not counted as waste: only the week above it.
- When the sessions it takes burn fast enough to spend its week by the roll, it leaves the drain and ranks on its pace again. Its sessions stay. When they end and its burn falls, it comes back.
- An account chosen for its week reset is never in it. An account chosen for its Fable reset is in it on every pool but the Fable pool, while its Fable meter is not behind its week: the Fable meter's used share is at least the week's (§111). It leaves at the first reading that puts the week ahead, and its sessions stay. On the Fable pool it is loaded in its holder's order. `srq pool` then prints `burndown·pace` on a row that also ends `chosen Fable #1`. A peer's account is in it only on the peer's own verdict, and a peer from before §110 publishes none. Codex accounts are not measured and are never in it.

To see it, `srq pool` prints `burndown·pace n/m` on the account, with a legend line. Its `usage-status` verdict reads `"reason": "burndown"`, `"burndown_cause": "pace"`. The board's row reads `drain` with the note `early burndown: at its present burn its week would roll with budget unspent`, and that is its `reason` in `pool.json` where the clause set its rank. Its `paced allowance` log line reads `in_burndown=true burndown_cause=pace` with `burn_now`, `hours_to_roll`, `projected_waste` and `danger=true`.

`SUBROUTER_EARLY_DRAIN=0` turns it off. `SUBROUTER_EARLY_DRAIN_HOURS` moves the 72 hours, to any whole number from 25 to 168. A change needs a restart, on the box too, because this daemon drains a box's account on the box's verdict.

### A session moves when its main model changes

A warm session keeps its account, except when its main model changes (§114). The provider keeps a prompt cache per model, so a turn on a new model has no cache to lose. The daemon records each Claude session's main model: the pool (`claude-fable`, `claude-opus` or `claude-sonnet`) of its last main-thread turn, as the client asked for it. When a main-thread turn asks for another pool, the session's hold on a box ends and its local pin does not keep it. The turn is ranked across the local accounts and every box, on the new model's pool, as a cold session is. If the ranking picks the account the session was on, it stays.

A session that goes back to a model within an hour of its last answer on it goes back to the account that served that model, because its cache is still there. It is ranked only when that account can no longer take it.

- These never set the main model or move the session: a subagent's turn, a side request such as `count_tokens`, a turn placed elsewhere (an account pin, a box's targeted forward, a lease), the `X-Subrouter-No-Retry` canary, and Haiku. Claude Code sends small Haiku requests on the main thread for titles and summaries, and nothing but the model tells them from a turn.
- A session's first turn, and a session placed before §114, records the model and moves nothing.
- The model is kept in `sessions.json` (`main_model`), so a restart, a deploy and a handover keep it. A session that a box serves with no local pin gets a record that names no account.
- The laptop decides for the sessions it holds on a box. A box from before §114 serves the account the laptop targets.

To see it, `/_subrouter/sessions` carries `main_model` on each row, and each release logs `session released on main model change` (Info) with `from_model`, `to_model`, `from_account`, `from_peer`, `to_account` and `to_peer`. Each return to an earlier model logs `session went back to the account that served its model`. When it still pays a cache write is in [KNOWN-ISSUES](KNOWN-ISSUES.md#residual-gaps-114-leaves-open).

`SUBROUTER_RELEASE_ON_MODEL_CHANGE=0` and a restart keep a session on its account when its main model changes. The main model is still recorded.

### Haiku on a spent week

Haiku, and any Claude model outside the Fable, Opus and Sonnet families, is the other pool (§130). It is ranked on the account's own windows, but a window the usage endpoint reads as 100% does not refuse it: Anthropic admits Haiku on a week it refuses Opus and Sonnet on. Such an account ranks last for Haiku. A rejection of a Haiku turn holds the account for Haiku until the reset the answer names; an Opus, Sonnet or Fable rejection does not. usage-status publishes it among the pools as `claudeother`.

### A subagent is placed on its own

In the owner's words, "yeah I would really like to have subagents placed separately!" A Claude Code subagent sends its session's id, but it has a conversation and a prompt cache of its own. The daemon serves it as a session of its own, named `<session id>:agent-<agent id>` (§115), whatever its model (§141). Its first turn is ranked as a new session's is, on its own model's pool, across this Mac's accounts and every peer's, so a session's fan-out spreads over the pool. Its later turns stay on the account that served it. The main thread's account, hold and row do not change.

- A fork rides with its session: it starts from the session's own prompt, which is cached on the session's account. So does every subagent of a session that has had no main-thread model turn since the deploy.
- A Haiku subagent is always placed on its own, and ranked on the other pool: the account's own windows, a full one read as all but spent (§130).
- A Fable subagent of an Opus session is served real Fable where Fable is left. §71's rewrite to Opus on the session's account now covers only a subagent that rides with its session.
- Each subagent placed on its own counts as a live session on its own account, for the drain allowance and the refugee cap.
- Only the daemon the client talks to places a subagent on its own. A box serves a turn the laptop forwarded under the session id the laptop sent, so a laptop and a box on different builds still serve every turn, and the main thread does not move.

To see it, read `/_subrouter/sessions`: a subagent placed on its own has its own row, whose `session_id` is its key, with `parent_session_id` and `agent_id`. `srq serving` still names the main thread's account. Each placement logs `claude subagent placed on its own` once, with `session`, `agent_id`, `agent_type`, `main_model`, `model`, `subagent_session`, `account` and, for a peer, `remote`.

`SUBROUTER_SUBAGENT_OWN_PLACEMENT=0` and a restart serve every subagent's turn on its session's account again, as before §115.

### An Opus or Sonnet turn stays off the week an account's Fable needs

A Fable turn spends an account's Fable meter and its week; an Opus or Sonnet turn spends the week alone. So an account whose Fable meter is read and not spent holds back the share of its week that meter still needs: half its week times the share of the meter left (§118). An Opus or Sonnet turn has room only above that line, which sits above the owner's reserve when there is one. In the owner's words, asked "Hold back week for Fable? Opus would stay off the share of an account's week that its unspent Fable needs, whenever another account can take the turn": "1) yes".

- A new Opus or Sonnet session goes to an account at or under its line only when every account that can take it is. It is never refused for the line alone.
- A warm Opus or Sonnet session on an account that reaches its line moves once, to an account that can take the turn and is not held, here or on a box. With none, it stays. A session held on a box moves the same way, on the box's published `fable_held`.
- The line lifts in the last 24 hours before the roll, so the drain spends the whole week; in a week-reset holder's early burndown; and on an account chosen to run its week to its limit for a saved reset.
- A Fable turn, a Haiku turn, a side request and a Codex account are unaffected. A missing or unread Fable meter holds nothing.

To see it, `srq pool` flags a held account `FABLE-HELD (45% of week)`, the board marks it `FH45` and says so in its state note, and the usage-status row carries `normalized.fable_week_hold` and `normalized.new_session.fable_held`. The ranking reason reads `the other is held for Fable: an Opus or Sonnet turn there spends the week its unspent Fable meter needs`. The daemon logs `claude new session kept off an account held for fable` with the account it kept the session off, and `claude session leaving an account held for fable` when a warm session moves; a session held on a box logs `remote pool hold ended` with `reason=fable_held`. With the week short across the pool, Opus still overflows onto held accounts once the others are spent, and some Fable is lost there.

`SUBROUTER_FABLE_WEEK_HOLD=0` and a restart rank every account as before §118.

### A Fable turn goes where Fable is left before it becomes Opus

When none of this Mac's accounts has Fable left, a Fable turn is ranked on the Fable pool across every box's accounts before it is rewritten to Opus (§116). A box account with Fable left serves it as Fable, and the session is held there. Only when no account on this Mac or a box has Fable left is the turn rewritten to Opus and ranked on the Opus pool, where an account whose Fable is spent leads (§65). A session placed that way on a box stays there: its next Fable turns are sent to that account as Opus while no account has Fable left. §116 lists the whole order of stages, Bedrock and the API key included.

To see it, a `remote pool decision` line with the reason `local cannot serve on the Fable pool; best eligible peer account, before Opus` names the box account that took the turn. `substituting claude opus for exhausted fable pool` means no account had Fable left, and `claude fable served as opus on held account; no account has fable left` is a held session kept on its account as Opus.

### A new session counts on its account from the moment it is placed

The owner approved this on 2026-11-29: "I say yes to burst fix". A new session counts as a live session on the account it is placed on from the moment the daemon chooses that account, not only once its request is under way (§117). So twenty new sessions that start at once, such as a fan-out of subagents, fill a draining account to its allowance and no further, and the rest go to the next accounts in drain order.

- The daemon chooses one placement at a time. Each choice reads the live counts with every placement already made, and records its own before the next choice reads them.
- This Mac counts its own placements on a box's account on top of the box's last usage body, until a body read after them counts them, and stops sending new sessions to an account they fill. The box judges each turn it is sent the same way on its own counts, so two Macs at once cannot fill a box account past its allowance either: the box refuses the extra turns `at_cap`, and each Mac places them again.
- A placement ends with its turn, also when the turn is refused or fails, or its client leaves. A turn that fails over to another account counts there. A warm session's turn is not a placement and counts as before, once its request is under way.

To see it, the `remote pool decision` line has `target_live_sessions`, the box account's live count as this Mac ranked it, and `target_placed`, how many of those are this Mac's own placements since the box's last body. On the box, the `targeted placement` line's `live_sessions` and `allowed_sessions` are what the turn was judged on.

`SUBROUTER_PLACEMENT_LIVE_AT_CHOICE=0` and a restart count a placement as live only once its request is under way, as before §117. The box reads its own copy of the setting.

### Read the pool's burn

Burn says how fast the pool spends each weekly meter (§92.2). Each daemon keeps a history of its own accounts' meter readings, and from it each account's burn over the last hour, 6 hours and 24 hours: the rise in the meter's used fraction in that time, divided by that time's share of the week. 1.00 spends the budget exactly as fast as the week lasts, 2.00 twice as fast, and 0 not at all. A roll or a claim that gives budget back adds nothing. The meters are Claude's week, Claude's Fable meter and Codex's week. This is not `sr plot`'s burn pace, which divides what each week has spent so far by how much of it has passed: burn reads only the last hours, so a change in demand shows the same day.

The pool figure is the mean over the accounts on this daemon and on every peer, each account weighing the same. Read it with `srq burn`, or one line at the end of `srq pool`:

```text
pool burn over 24 hours (1.00 = on pace): Claude week 0.80 (40% at the limit), Claude Fable 1.10, Codex week not enough history yet; srq burn says more
```

- The trend compares the last 6 or 24 hours with the 6 or 24 hours before them. `up 0.20 on the 6 hours before` means the burn over the last 6 hours is 0.20 higher than over the 6 hours before.
- The share at the limit is how much of the accounts' time was spent at 99.5% used or more. A spent account cannot take more work, so it burns 0 however much is sent to it. A low burn with a high share at the limit means the pool is short, not idle.
- A figure needs readings over at least half its window: 30 minutes for the last hour, 3 hours for 6 hours and 12 hours for 24 hours. A trend needs 9 hours of history for 6 hours and 36 hours for 24 hours. Until then `srq burn` says `not enough history yet`, never 0.
- A peer that publishes no burn, a build from before §92 or one with the history off, is named as not counted. Its accounts are left out, not read as 0. So is a peer whose last answer is more than 15 minutes old.

`srq burn` also says, under each meter, whether the pool needs its saved resets (§94.1):

```text
Claude week
  resets needed  yes: the 24-hour pressure is 0.80, under 1.0, but the 6-hour pressure 0.95 plus its trend +0.20 is 1.15, at or above 1.1
```

- Pressure is the burn of the accounts that are not at their limit: the burn divided by the share of account-time not at the limit. A burn of 0.84 with 30% at the limit is a pressure of 1.20. When every counted account was at its limit the whole window, the pressure is `all at the limit`.
- The answer is `yes` when the 24-hour pressure is 1.0 or more, or when the 6-hour pressure plus its trend (the change from the 6 hours before) is 1.1 or more. It is `no` otherwise. While the 24 hours have too little history, the 6-hour pressure alone decides at 1.0, then the 1-hour one. With no figure the answer is `not known yet`.
- Once `yes`, the answer stays `yes` until the pressure that decides it falls under 0.9 (§96). So a pressure that sits at 1.0 does not turn the answer, and the accounts chosen for a reset, on and off with each reading. The held answer reads `resets needed  still yes: the 24-hour pressure is 0.96, and it turns no under 0.9`. With no figure at all, a `yes` holds for up to 30 minutes and then reads `not known yet`. Each daemon keeps this memory for itself, in memory only, so a daemon that has just started answers from the figures alone. burn.json, the automatic decision and the choice of accounts on one daemon read the same answer.
- burn.json carries the same per meter as `need`: `answer`, `window`, `pressure` per window (a number, `"all_at_limit"` or null), `trend`, `why`, and `held: true` on a held `yes`. A daemon from before §94 has no `need`, and `srq burn` prints no line for it.
- Automatic resets read it. Outside a reset's expiry window, its last chance and its last hour (§142), an automatic claim needs `yes` on the meter the reset gives back (§94.2, [Automatic resets](#automatic-resets)), and so does the choice of an account to run to its limit for its reset (§95.1, [Accounts chosen for a reset](#accounts-chosen-for-a-reset)).

What the figures cannot say. Each account weighs the same, because plan sizes are not known. A pool figure is only as good as each daemon's history: a daemon that was down has a gap, and the rise across it is spread evenly. A meter that reads in whole percents makes the 1-hour figure move in steps of about 1.7.

The history is `usage-history.jsonl`, beside `token-usage.jsonl` and `sessions.json` in the folder of the daemon's `--sessions` file (`~/.subrouter` by default; `SUBROUTER_STATE_DIR` does not move it), kept for 35 days. It loads at start, so a restart or a deploy keeps the figures. Each `usage-status` row carries its account's figures as `burn`, outside `normalized`, and `GET /_subrouter/burn.json` gives the pool figure with each account's figures. Nothing ranks or routes on any of it. `SUBROUTER_USAGE_HISTORY=0` turns the history and the figures off.

### Read an account's tokenomics

Tokenomics says, for each account, how many tokens of each kind it spent over the last 24 hours or 7 days, what those tokens would cost at Anthropic's API list prices, and how far its meters rose meanwhile (§119). Put the dollars beside the rise to judge what the subscription buys: an account that spent $400 of list-price tokens for 10 points of its week cost $40 per 1% of the week.

```bash
srq tokens                     # every account on this daemon and each peer, over 24 hours
srq tokens --window 7d --json  # 7 days, as JSON
```

The token kinds:

- Cache reads are the prompt read back from the cache, the cheapest kind.
- Cache writes are the prompt written to the cache: 1-hour writes cost twice the input price and 5-minute writes 1.25 times. Routed main-thread Claude Code writes 1-hour entries (§21), and subagents write 5-minute ones. Unsplit writes came with no breakdown and are priced at the 1-hour rate.
- Uncached input is input that neither read nor wrote the cache. Output is the reply, reasoning included.

A rebuild is a turn that wrote more of the cache than it read: most of the prompt written again. Each is counted under its cause. `switch` (another account within the hour) and `substitution` (subrouter served Opus for the Fable asked for, or went back) are subrouter's doing. `first` (a new session, a subagent's first turn, or the first since the daemon started), `model` (the client asked for another model), `expired` (over an hour idle, or 5 minutes with only 5-minute writes) and `other` (the client changed its prompt's prefix, as a compaction does) are the client's. `untracked` is a turn with no session to judge.

What the figures cannot say:

- The prices are the API's, not what the subscription costs. Fast mode counts at twice its model's price, under `<model>:fast`. Codex models are not priced, and each is named as unpriced. Haiku 5.5's higher price above 100K prompt tokens is not applied.
- Each daemon counts the turns its own accounts serve, and remembers only the threads it served. A warm session that subrouter moves to the other daemon reads `first` there, which counts subrouter's move as the client's. A turn the laptop rewrote to Opus before sending it to a box reads `substitution` on the box, because the forward carries the model the client asked for. The first rebuild of each thread after a restart reads `first`.
- A meter's rise needs its usage history: `covered` under 1 means part of the window had no readings. The rise sums every increase, and a claimed reset or a roll takes nothing off it, so over a window with claims it can pass 100 points. Only the few minutes across each claim or roll go uncounted.
- The block is computed at most once a minute, so `to` can be a minute old.

With `?detail=1`, each own row of `/_subrouter/usage-status` carries the block as `tokenomics`, keyed `24h` and `7d`, and `/_subrouter/peers/usage-status` asks each box for it. §119.2 lists every field. A daemon from before §119 publishes none, and neither does a box that is too slow just then: `srq tokens` says so for its accounts. The counts come from `token-usage.jsonl` (30 days), whose rows carry `cache_write_5m_input_tokens`, `cache_write_1h_input_tokens`, `cache_rebuilds` and `cache_rebuild_write_tokens` since §119. Nothing ranks or routes on any of it.

## Avoid the dangerous commands

These commands change state that every running client depends on, or spend something that does not come back. Run them only when you mean to.

| Command | What it does | Instead |
|---|---|---|
| bare `sr` | Ends at a `Switch to (#):` prompt. A digit and Enter switch your active account. | `sr status </dev/null`, or `srq`. |
| `sr switch`, `sr g`, `sr gui`, `sr pick`, or the prompt's digit, on a Codex pool account | Exports that pool login into `~/.codex/auth.json`, which takes the record out of serving (§23). When `~/.codex` held another pool account's login, the switch first copies it into that account's record, unless that record's own login is newer, which takes that one out too. The switch prints a line for each record that stopped serving, the copied-over one even when the switch is then refused, unless this machine's daemon serves another account store or the CLI cannot tell (§136). | Leave pool accounts in the pool. Give a demoted one its own login with the `sr codex add <email>` its line names, or run `sr codex migrate-isolation` for several. |
| `sr setup` | Installs the daemon, mints a proxy token, and can point Claude Code and Codex at the daemon in their config files. Those files override `claude-route`, and the `claude-route` launches they do not override get 401. | `install-daemon` and `claude-route`. See [Fix 401s after `sr setup`](#fix-401s-after-sr-setup). |
| `sr storage`, `sr login`, `sr logout`, `sr server add`, `sr server use` | Rewrite `cloud.json`, `servers.json`, or the Codex config that clients read. | Run them in an isolated home first, with its own `remote.key` (below). |
| `sr server add <name> ... --default` | Makes the box the default server for `sr codex`, and writes the four Codex base-URL keys into `~/.codex/config.toml`, so `codex local` still goes to the daemon. It also switches `cloud.json` to legacy storage and restarts the daemon outside `deploy-laptop.sh`. | Leave out `--default`, as in [Move accounts to the box](#move-accounts-to-the-box). |
| `subrouter serve` by hand | Starts a second daemon against the same store. | `deploy-laptop.sh`. |
| `sr daemon restart`, `sr daemon stop`, and, with `remote.key`, `sr server restart` and `sr server down` | Restart or boot out the LaunchAgent outside `deploy-laptop.sh`'s lock, route checks, and rollback. On a supervised job, a restart also closes the port and the Claude socket. | `deploy-laptop.sh`, with `--restart-supervisor` when the supervisor itself must restart. |
| `sr cleanup --purge --yes` | Removes the daemon and deletes every local credential. Each account then needs a new browser login. | `sr cleanup --yes` keeps the credentials. |
| `sr claude add <name>` | Stores a one-year setup token with no refresh token. A new name one character from an existing Claude account, the laptop's or a server's, asks `Did you mean "<existing>"? [Y/n]` first, and refuses without a terminal. A name that differs from a server's account only in letter case asks the same, after the line `"<name>" differs only in letter case from "<existing>", a Claude account on server <server>.` `--new` says the name is new and skips the question. | `sr claude addr <name>` for a browser login. |
| `sr claude reset`, `sr codex reset`, `sr reset` | Spend a saved reset. | See [Saved resets](#saved-resets). |
| `codex login` or `codex logout` with `CODEX_HOME` set to a pool store | Replaces or ends that account's login chain. | `sr codex login` and `sr codex logout` run on your own `~/.codex`. |
| `install.sh`, npm, pipx | Replace `~/bin/subrouter` outside `deploy-laptop.sh`. The npm and PyPI `subrouter` packages install upstream's build. | `make build` and `deploy-laptop.sh`. |
| `cp` over `~/bin/subrouter` | Leaves a stale code signature. launchd then kills every start, and KeepAlive restarts it forever. | `deploy-laptop.sh`, which stages, signs, and renames. |
| `go test` on `./internal/proxy`, `./internal/agents/claude`, or `./cmd/subrouter` | Reaches the real Keychain. | `ops/bin/sr-local-ci <packages>`, or `make docker-test`. |
| one Claude or Codex login on two daemons | Each refresh rotates the token. The other daemon's copy dies for good. | `sr claude move <name> <server>`. |

To try a command without touching the live pool, give it an isolated home. Unset every variable that points back at the real one:

```bash
go build -o /tmp/sr-try ./cmd/subrouter
t=$(mktemp -d)
env -u CODEX_HOME -u SUBROUTER_CLOUD_CONFIG SUBROUTER_STATE_DIR=$t/state HOME=$t CLAUDE_CONFIG_DIR=$t/claude /tmp/sr-try setup --plan --storage local
```

`sr storage`, `sr login`, `sr logout`, and `sr server` are remote commands (§17). The build hides them until it finds a `remote.key` in `codex/` under `SUBROUTER_STATE_DIR`, so a key under the isolated `HOME` does not count. Give the isolated store a key of its own:

```bash
mkdir -p $t/state/codex && (umask 077; head -c 32 /dev/urandom | base64 > $t/state/codex/remote.key)
env -u CODEX_HOME -u SUBROUTER_CLOUD_CONFIG SUBROUTER_STATE_DIR=$t/state HOME=$t CLAUDE_CONFIG_DIR=$t/claude /tmp/sr-try server list
```

`server list` then prints `No servers configured`. Without the key, it fails with `unknown account command "server"`.

## Query the daemon

### Use srq

`ops/bin/srq` answers the common questions and reads the daemon's own verdicts. A hand-written query is how five untouched Codex accounts were once reported as spent.

| Command | Answer |
|---|---|
| `srq serving [<session-id>] [--json]` | The account that serves the session. With no ID, it reads `CLAUDE_CODE_SESSION_ID`. |
| `srq pool --why [--json]` | What becomes of each account's budget, on this daemon and each peer, soonest lost first, with the sessions on it and the most it can pay for (§146.2). |
| `srq pool [--local\|--remote] [--json]` | Each provider's accounts, meters, and `new=` verdicts, on this daemon and each peer, with the accounts chosen for a reset (§95). |
| `srq dir <label>` | The profile directory of one account, from the daemon. |
| `srq selftest` | The regression fixtures. It needs no daemon. |
| `srq resets [--json]` | Every saved reset in the pool, soonest expiry first, with when each one's expiry window opens, then the totals per kind and expiry date (§91, §95). |
| `srq burn [--json]` | How fast the pool spends each weekly meter, with the trend and the share at the limit (§92.2). |
| `srq tokens [--window 24h\|7d] [--json] [--local\|--remote]` | Each account's tokens by kind, rebuilds by cause, the API list price of its tokens and its meters' rise, with the pool's totals (§119). |

`srq serving` prints `<account>` for a local session, and `<account> on <peer>  [remote]` for one a peer serves, with exit code 0. It prints `unassigned (session ...)` and exits 1 when the daemon has no row for the session. That happens before the session's first model turn, for a client that does not route through subrouter, and after a peer hold lapses.

Do not derive the session ID from transcript file names. The newest file under `~/.claude/projects` belongs to whichever session wrote last.

`srq` reads `SUBROUTER_ADDR` as a URL (default `http://127.0.0.1:31415`). The deploy scripts read the same variable as `host:port`. Set it for one command, and never export it. For a daemon that is not on loopback, set `SUBROUTER_ADMIN_TOKEN` or `SUBROUTER_ADMIN_TOKEN_FILE`.

Another tool in `ops/bin`, `sr-triage`, explains, read-only, why `sr` does nothing.

To see whether the pool serves a turn, send one with the real Claude Code, and ask which account served it. `claude <account> -p ...` through the `claude-route` shim aims it at one account, on this Mac or on a box:

```bash
sid=$(uuidgen | tr '[:upper:]' '[:lower:]')
claude -p "Reply with one word: ready" --model haiku --session-id "$sid"
srq serving "$sid"
```

`srq serving` does not list a pinned turn that a box served. The daemon's log does, as `serving from remote pool` with `served_account`.

### Read the JSON routes

From this Mac, the routes answer with no token. Route names are hyphenated, and an unlisted `/_subrouter/` path answers 404. [Routes](#routes) lists the useful ones.

```bash
curl -fsS http://127.0.0.1:31415/_subrouter/usage-status | python3 -m json.tool | less
curl -fsS http://127.0.0.1:31415/_subrouter/sessions | python3 -m json.tool | less
```

A 403 `admin request host must be a loopback address` means the `Host` header named something other than this Mac. A 403 `cross-site admin request rejected` means a web page on another origin made the call.

### Read the log

The daemon logs to `~/Library/Logs/subrouter.err.log`. The daemon caps the file itself and keeps three rotated copies, `.1` to `.3` (§39). Search all of them with `subrouter.err.log*`.

```bash
grep -h 'proxy request' ~/Library/Logs/subrouter.err.log* | tail -20
```

An `ERROR` line with a `do` waits for you, and `do` says what to do. One without is a fault that you may have to look at yourself: most say in their words what goes on without it. A `WARN` line says that something is worse than it should be and that the daemon copes. Either is written when it begins. While it goes on, and once more when the daemon leaves, a line says how often it came since the last one (`times`), since when, and the newest error. A request whose client hung up writes neither.

```bash
grep -h ' ERROR .* do=' ~/Library/Logs/subrouter.err.log* | tail
```

Each `proxy request` line names the `agent`, `session`, `account`, `path`, and `upstream`. A `remote pool decision` line says why a turn went to a peer, with `target_peer`, `target_account`, and `session_state`. A `weekly window not started; this new session starts its clock` line names each account a new session was sent to so that its week starts (§86), and a `weekly window not started; the daemon sent one request to start its clock` line each account the daemon sent its own turn to (§90). A `claude subagent placed on its own` line names where a subagent on another model than its session's went (§115); the lines about its turns name its own key, `<session id>:agent-<agent id>`, as `session`. A turn kept on its account logs that line at Debug. To see those, set `SUBROUTER_LOG_LEVEL=debug` in the daemon's environment.

## Point clients at the pool

### Use claude-route

`ops/bin/claude-route` decides each client's route once, at launch, through the `claude` and `codex` shims in `~/.claude-route/bin`. It never edits a file that a running session reads, so a switch cannot strand one.

| Command | Effect |
|---|---|
| `claude-route status` | The mode, the shims, the socket (`STAND-IN` when a stand-in holds it, PATCHES §84), the identity account, and the last test. |
| `claude-route pool`, `claude-route off` | New Claude Code launches use the pool over the socket, or your own login. |
| `claude-route codex pool`, `claude-route codex off` | The same switch for new Codex launches. |
| `claude-route advisor on`, `claude-route advisor off` | Claude Code's experimental advisor tool in new pool launches. It is off until you turn it on. `claude local` never gets it from the shim (§97, §100). |
| `claude-route flags on`, `claude-route flags off` | Whether a new pool launch first writes the feature flags Anthropic serves the daemon's identity into its Claude Code config. It is on until you turn it off (§134). |
| `claude-route test` | The wet test. `pool` refuses without a pass today. Without the Paradev app, the checks of its wrapper print `SKIP` and count as neither a pass nor a failure. |
| `claude-route check`, `claude-route check codex` | One real launch, made as a new session makes it. It goes through Paradev's wrapper when this Mac has one, and through the shim otherwise. `codex pool` refuses without a passing `check codex` today. |
| `claude-route socket-on`, `claude-route socket-off` | Start or stop the daemon's Claude socket through `deploy-laptop.sh`. A supervised job also needs `--restart-supervisor`. |
| `claude-route accounts` | The account names that route words accept. |
| `claude-route install`, `claude-route uninstall` | Add or remove the shims and their PATH lines. |

Route words are one-launch exceptions, typed first:

- `claude local ...` launches on your own login, with subrouter dropped.
- `claude <account> ...` launches through subrouter, pinned to that account. A pin never falls back to your login. On this build, a pin to a Claude account on this Mac must name `SUBROUTER_IDENTITY_ACCOUNT`. A word the shim cannot honor launches nothing and exits 2, or 75 when the daemon is down.
- `codex local` and `codex <account>` do the same for Codex.
- `CLAUDE_ROUTE=off claude` and `CLAUDE_ROUTE=pool claude` override the mode for one launch. `CLAUDE_ROUTE=pool-only` and `CODEX_ROUTE=pool-only` are `pool` without the fallback to your own login: they exit 75 when there is no pool to use (§144).

A pool launch whose socket does not answer falls back to the daemon's TCP port, then to your own login. A Claude Code session that started in socket mode does not fall back if the socket dies later. It retries for minutes. Watch `claude_socket` in `/_subrouter/health`. A running daemon binds a deleted or dead socket path again within about 2 seconds (§77.1), so the session hangs only while the daemon itself is down.

A credential command (`claude auth`, `claude login`, `claude logout`, `claude setup-token`) bypasses the route, so a login lands in the store its environment names (§73). `claude-route status` warns when the shim's login-free store holds a login (`pool store:`).

A pool launch's token names no plan, so the shim names the one every pooled account has: pool and pool-tcp launches set `CLAUDE_CODE_SUBSCRIPTION_TYPE=max`, unless you set it yourself. With it, Claude Code runs its built-in web-fetch agent on Haiku, as it does for your own Max login. Without it, the agent ran on the session's own model (§100).

Your own login sends Claude Code's advisor tool with each request. The plan brings a pool session the same tool as a standby: it is in each request, but asked to call it, the model found no such tool. While the advisor is off, pool and pool-tcp launches therefore also set `CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1`, and their requests carry no advisor tool. To add it, run `claude-route advisor on`. New pool and pool-tcp launches then leave out `CLAUDE_CODE_DISABLE_ADVISOR_TOOL`, set `CLAUDE_CODE_ENABLE_EXPERIMENTAL_ADVISOR_TOOL=1` and pass `--settings '{"advisorModel":"opus"}'`. The `--settings` is needed: without it, a pool session gets at most the standby, which its model cannot call. Each request is then about 1,360 tokens larger, and each `advisor()` call has a second model read the conversation on the pool account. In one measured call, Opus read about 38,000 uncached tokens. A launch with its own `--settings` keeps that file, so it gets no advisor model unless its settings name one. `claude-route advisor off` turns it off. `claude-route status` shows the state on its `advisor:` line (§97, §100).

A pool session never fetches Claude Code's feature flags. It reads the copy saved in its config's `.claude.json`, which any other Claude Code process may have written. Some of those flags gate models: with a copy that was not your own login's answer, Claude Code said "Fable requires usage credits" and switched pool sessions to Opus. So before a pool or pool-tcp launch, the shim asks the daemon for the flags Anthropic serves the daemon's identity, `SUBROUTER_IDENTITY_ACCOUNT`, the login that already answers a pool session's account calls. It then writes their values into that config (`$CLAUDE_CONFIG_DIR/.claude.json`, else `~/.claude.json`). It changes only the two saved flag maps and their two stamps, under Claude Code's own config lock, and leaves every other byte of the file as it was. It never makes up a value. If anything fails, it changes nothing, and the launch goes on. Each launch's line in `~/.claude-route/launch.log` says `flags=refreshed N flags`, `flags=fresh` (the shim saved the copy within the hour, so it did not ask), `flags=pending` (the answer was slow, and is saved for the next launch) or `flags=skipped (<why>)`, and `CLAUDE_ROUTE_DRYRUN=1 claude` shows what a launch would do. A launch waits 3 seconds at most for the answer (`CLAUDE_ROUTE_FLAGS_WAIT`), usually under one, and not at all on a fresh copy. `claude-route flags off` stops the refresh. `claude-route status` shows the switch on its `flags:` line. Its `flags now:` line says whether a launch would be served at this moment, and when the copy that pool sessions read was saved. A session that is already running is not refreshed, so restart it (§134, §147).

### Let one agent start another

`sr agent claude|codex -m MODEL -e EFFORT -f BRIEF.md` starts the other vendor's agent through the pool and prints one JSON object (§144). `sr agent help` has the options, `sr agent list` shows the last 20 runs, and each run's files are in `~/.subrouter/agents/<id>/` until 30 days after its last question. The shims must know `pool-only`, so run `claude-route install` once after you update from a build before §144. The sandboxes of Codex and Claude Code block the daemon, so an agent inside one gets exit code 4 and the line to add. For Codex, add `prefix_rule(pattern=["sr", "agent"], decision="allow")` to `~/.codex/rules/default.rules`. For Claude Code's Bash sandbox, add `"sr agent *"` to `sandbox.excludedCommands` and `"Bash(sr agent *)"` to `permissions.allow` in `~/.claude/settings.json`. Either line lets a sandboxed agent start one outside its sandbox, so only you can decide to add it. The agent must then type the command alone on its line, with no `<`, `|` or `&&`. A run may start one more, which can do no more than the run itself, and that one starts none.

### Keep an account for pinned sessions only

`SUBROUTER_PIN_ONLY_ACCOUNTS` lists account IDs, separated by commas, that the daemon holding them serves only for a session pinned to them by name (`claude <account>`, which sends `X-Subrouter-Account-ID`). Use it for an account that the pool must leave alone, such as one you measure. The owner set it up on 2026-11-23 for a meter test (§98).

For a listed account, the daemon does these things:

- It places no new session there, by its ranking or by any fallback. It moves no session there when another account is spent, evicted or refused, and it spills, overflows and places no refugee there.
- It moves a session that is already there without its pin, at that session's next turn.
- It publishes the verdict `new=NO (pin_only)` (`eligible: false`, `reason: pin_only`), so no peer places a session there either.
- It claims none of the account's resets automatically (§93), never chooses the account for a reset (§95), and leaves the account out of the pool figures that need and the expiry windows read (§94, §96). The account's own `burn` stays on its row, and the usage history still records it. `sr claude reset` and `sr codex reset` still work.
- It sends the account no paid Messages probe and no tiny turn to start a Codex week (§90).
- Its sr auto-switch never makes the account the active Claude profile, which a bare `sr claude` launch would run on with no pin. It still reads the account's usage. `sr claude pick`, which you run by hand, does not read the verdict, so do not run it while the account is listed.
- It serves a pinned session as before. When the account is spent or refused, the pin gets the provider's answer, or §89's, and never moves to another account.

`srq pool` prints the account as `new=NO (pin_only)` with a legend line. Its `pool.json` row carries `"pin_only": true`, with a state note that says the account takes pinned sessions only.

To set it, see [Change the daemon's environment](#change-the-daemons-environment). On the supervised laptop job, add the variable to `env` in `~/.subrouter/worker-config.json`, such as `"SUBROUTER_PIN_ONLY_ACCOUNTS": "test-account"`, then deploy. Set it before you add the account, so that no new session reaches the account in between. An ID that the daemon does not hold yet is harmless. To undo it, remove the variable and deploy.

`claude-route` still applies its own checks to a pin. It reads `pin_only` as a refused verdict. So it refuses the launch when the account can bill past its plan, or reports no extra-usage state, unless `CLAUDE_ROUTE_ALLOW_PAID=1` is set. Otherwise it launches with a note. On this build it also refuses a pin to a Claude account on this Mac other than `SUBROUTER_IDENTITY_ACCOUNT` (see [Use claude-route](#use-claude-route)).

### Fix 401s after `sr setup`

`sr setup` mints a proxy token in `~/.config/subrouter/cloud.json`, and the daemon then refuses any request without it. The `claude-route` launches send a placeholder, so each one gets `401 unauthorized`. Setup can also write the daemon's address into each client's config file, which takes the route away from `claude-route`. To give it back, quit every Claude Code and Codex session, then:

1. Run `claude-route status`. If its `settings:` line reads `route keys in` and names `~/.claude/settings.json`, setup wrote the daemon's TCP address and the token into that file's `env`. Claude Code applies that `env` over the environment `claude-route` sets. Every launch then follows the file, and a route word such as `claude local` refuses with `can't be honoured` and exits 2. Remove `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`, and `ANTHROPIC_CUSTOM_HEADERS` from that `env`. Remove all three, because `claude-route` counts each one as a route.
2. If `~/.codex/config.toml` sets `openai_base_url` or `chatgpt_base_url`, setup pointed Codex at the daemon, and `codex local` still goes there. Remove those two keys and the two `experimental_realtime_*_base_url` keys.
3. Set `SUBROUTER_ALLOW_LOOPBACK_PROXY=1` in the daemon's environment, which lets callers on this Mac in without the token. See [Change the daemon's environment](#change-the-daemons-environment). Remote callers still need the token.

### Run Claude Code on a profile the daemon serves

`sr claude run <name>` launches Claude Code in the profile's own config directory. `claude remote-control` on a server with `CLAUDE_CONFIG_DIR` set to that directory does the same. Claude Code then uses the profile's login directly, and both it and the daemon can refresh that login. They take turns: subrouter refreshes only under Claude Code's own refresh lock and reads the login again under it, so whichever comes second uses what the first wrote. A turn in flight when Claude Code refreshes can get one 401, and the turn after it uses the new login. When the provider refuses a refresh Claude Code sends, Claude Code clears the login, and `sr status` then says the profile has no access token and needs a new login (§129).

Stop that Claude Code before you move the profile ([Move accounts to the box](#move-accounts-to-the-box)).

### Point clients with sr setup instead

If you do not want the shims, `sr setup --storage local` writes the daemon's TCP address and proxy token into `~/.claude/settings.json`, and writes the four Codex base-URL keys into `~/.codex/config.toml`. Claude Code over TCP does not get the first-party features of the socket. A running client can read the changed files mid-session, so run it with no client open. `sr setup --plan` previews the change, and `sr doctor` checks the result.

## Deploy and roll back the laptop

[LAPTOP.md](LAPTOP.md) is the full runbook for the laptop scripts. This section covers the common tasks.

### Deploy a build

```bash
git pull
make build
ops/deploy/macos/deploy-laptop.sh bin/subrouter
```

The script installs the build where the job runs it, restarts the job or upgrades the supervised worker, and checks the routes. It ends with `DEPLOY OK`, or it restores this run's backup and exits 1. Exit 3 (`INCOMPLETE`) keeps the new build. It names Codex accounts that fail its credential-isolation check, with the fix. It also exits 3, with `claude socket not served`, when the plist names a Claude socket that neither build serves. It exits 3, with `claude socket not owned by the daemon`, when something other than the daemon holds that socket: a stand-in, or another process, or the supervisor let go of it on purpose (PATCHES §84). Its message says which, and what to do. `ops/deploy/macos/deploy-laptop.sh bin/subrouter --check` verifies the running daemon and changes nothing, and ends with `CHECK OK`, `CHECK FAILED` or `CHECK INCOMPLETE`.

Each run that changes the job continues in a detached process and logs to `~/.subrouter/transitions/<script>-<stamp>-<pid>.log`, with the exit code in `.rc`. Closing the terminal does not stop it.

### Change the daemon's environment

The daemon reads its settings from its environment. How you change it depends on whether the job runs under the supervisor. To tell which, run `launchctl print gui/$(id -u)/ai.manaflow.subrouter`. A supervised job's arguments start with `subrouter-supervisor supervise`.

- On a plain job, set or remove one variable per deploy:

  ```bash
  PLIST_SET_ENV=SUBROUTER_LOG_LEVEL=debug ops/deploy/macos/deploy-laptop.sh bin/subrouter
  PLIST_DELETE_ENV=SUBROUTER_LOG_LEVEL ops/deploy/macos/deploy-laptop.sh bin/subrouter
  ```

- On a supervised job, add the variable to `env` in `~/.subrouter/worker-config.json`, then deploy. The new worker starts with it, and nothing restarts:

  ```json
  {"args": ["serve", "..."], "env": {"SUBROUTER_LOG_LEVEL": "debug"}}
  ```

  Keep `args` as the file has it. A change to the plist itself needs `--restart-supervisor`, which closes the port until the new supervisor's first worker is ready.

Put settings in the environment, never as flags in the plist. A rolled-back binary that predates a flag exits on it, and launchd restarts it forever.

### Roll back

A deploy whose checks fail puts this run's backup back by itself. Each run also keeps the replaced binary as `~/bin/subrouter.bak-<stamp>`, the newest five by default (`KEEP_BACKUPS`). To return to one, deploy it:

```bash
ops/deploy/macos/deploy-laptop.sh ~/bin/subrouter.bak-<stamp>
```

Prefer a fix forward. An older binary can undo a one-way migration, and the script refuses a build from before Codex credential isolation once a migrated Codex record exists ([KNOWN-ISSUES.md](KNOWN-ISSUES.md)). `ops/deploy/macos/rollback-laptop-peer.sh` restores a `~/.subrouter/laptop-cutover-backup-*` directory, which only an earlier cutover made. On a new Mac there is none.

### Use supervised mode

Under `subrouter supervise`, a deploy starts a new worker while the supervisor keeps the port and the Claude socket open. A streaming reply finishes on the old worker, and new turns go to the new one (§69). The supervisor reads its plist, its flags, and `SUBROUTER_CLAUDE_SOCKET` only when it starts.

```bash
ops/deploy/macos/activate-laptop-supervisor.sh bin/subrouter --dry-run       # preview
ops/deploy/macos/activate-laptop-supervisor.sh bin/subrouter --wait-quiet 300
ops/deploy/macos/activate-laptop-supervisor.sh --rollback                    # back to a plain serve
curl -s --unix-socket ~/.subrouter/supervisor.sock http://supervisor/_subrouter/supervisor-status
```

`supervisor-status` gives the active worker's CDHash as `active_worker.executable_identity`, and the Claude socket's state as `claude_socket`. `serving` is the only word that means the supervisor serves the socket. `waiting` and `displaced` mean that another process has the socket's lock or its path, and the supervisor takes the path back as soon as it can (§77.1). `yielded` means that the supervisor let go of the socket on purpose, and `claude_socket_yield` gives the reason and the time until which it stays away. The reason is `operator` after `POST /_subrouter/claude-socket/yield?for=2m` on the control socket, which `POST /_subrouter/claude-socket/reclaim` ends early. The reason is `worker_exits` after the third failure of the active worker within 10 minutes. With nothing standing by on the socket's lock, the supervisor takes the socket back 5 seconds later and keeps it (§77.3). `worker_probe` shows the supervisor's check of its worker. `misses` counts the probes in a row that the active worker has not answered. After 3 the supervisor starts a new worker and retires the silent one, and `last_replacement` says when and why (§77.2).

### Recover from an interrupted run

Read the newest log in `~/.subrouter/transitions/`. A `.log` with no `.rc` beside it belongs to a run that is still going.

- If a script says launchd refused to answer (launchctl rc 141, 153, or 125), run it again from a new Terminal.app window (§47).
- If a script refuses because the plist and the running job disagree, run the command the refusal names.
- If the daemon is down and nothing is running, the watchdog, once installed, loads it within about 5 s unless a stop is announced (§81, [LAPTOP.md](LAPTOP.md#keep-the-job-loaded-with-the-watchdog)). Without the watchdog, load it from Terminal.app:

  ```bash
  launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/ai.manaflow.subrouter.plist
  ```

## Run a box and peer with it

A box is a second daemon on an always-on Linux machine. The laptop ranks the box's accounts beside its own. The laptop decides, so it names the one box account it chose, and the box serves exactly that account or refuses with a reason before it calls the provider (§31).

### Deploy the box

[ops/deploy/lightsail/GUIDE.md](deploy/lightsail/GUIDE.md) creates the box, installs this fork on it, measures it, and moves it to a bigger or smaller plan. [ops/deploy/lightsail/README.md](deploy/lightsail/README.md) says how to deploy an upgrade. The box serves its private listener on its tailnet address, port 31415, and a TLS public listener on port 31416. The public listener mounts no admin route unless the box sets `SUBROUTER_PUBLIC_ADMIN=1`.

The laptop needs a `remote.key` before it arms the peer link or runs `sr server` and `sr claude move` ([GETTING-STARTED.md](GETTING-STARTED.md), "Unlock the remote commands"). The box needs none. The key gates only the daemon that sends turns away and the commands that reach a server, and the box only serves.

### Mint tokens on the box

Named access tokens give each caller its own secret, role, and expiry, and each request logs `caller=<name>` (§43). Mint them on the box. Pass the `--sessions` path the box's daemon runs with, which is `SUBROUTER_SESSIONS` in `/etc/default/subrouter`:

```bash
sudo subrouter token mint laptop --role peer --expires 90d --sessions <sessions-path>
sudo subrouter token list --sessions <sessions-path>
sudo subrouter token revoke laptop --sessions <sessions-path>
```

The token is shown once.

| Role | Can |
|---|---|
| `peer` | Spend the pool and read `usage-status` on the public listener. It is for a daemon's peer link. |
| `membership` | Spend the pool, and nothing else. |
| `admin` | Admin routes. On the public listener only with `SUBROUTER_PUBLIC_ADMIN=1`. |

`subrouter token list` marks a token `RENEW` within 14 days of its expiry.

### Peer the laptop with a box

The laptop finds its peers in its peers file. A peer link reads the box's `usage-status` to rank its accounts, so use the box's public listener with a `peer` token.

1. On the box, print the public listener's certificate pin. Pass the same `--sessions` path as the token commands, because `fingerprint` reads no setting from the environment. Bootstrap's output also shows the pin.

   ```bash
   sudo subrouter fingerprint --sessions <sessions-path>
   ```

2. On the laptop, add the peer. Put the token in a file, or pass `--token-file -` and type it on stdin. The token never goes on the command line (§121):

   ```bash
   sr peer add box --url https://203.0.113.10:31416 --token-file ~/box.token --fingerprint <pin>
   ```

   This writes `~/.subrouter/peers.json`, mode 0600. If the daemon's environment names `SUBROUTER_REMOTE_POOLS_FILE`, it writes that file instead. `sr peer list` shows the peers without their tokens, and `sr peer remove box` takes one out.
3. Nothing to restart: the running daemon reads the peers file again within a second of a change, keeps the peers it already had, and logs `peers file reloaded` with the peers added and removed (§125). To dial the box over Tailscale first, add `SUBROUTER_PEER_TAILNET=box=100.64.x.x` to the daemon's environment (§68), which does need a restart. See [Change the daemon's environment](#change-the-daemons-environment).
4. Check the link. `srq pool --remote` prints the box's accounts, and `GET /_subrouter/peers/usage-status` shows `reachable` and `as_of` for each peer.

Any peer that has been quiet for 10 seconds must answer `/_subrouter/health` before a turn goes to it. One that takes the check and does not answer it, as a box that stops itself when idle, is skipped for 30 seconds, and no turn is held for it (§132).

A client pinned to an account (`X-Subrouter-Account`) that this daemon does not have is sent to the peers, each in turn, until one holds it. A pin to a local account never leaves the laptop. When the peer that holds it refuses the connection, the pinned turn is held until it is back (§124).

The settings:

- The peers file lists every peer: `SUBROUTER_REMOTE_POOLS_FILE`, or, with that unset, `peers.json` in the daemon's state folder when it exists. Each entry has `name`, `url`, and `token`, plus `fingerprint` for an `https` URL and an optional `allow` string. `allow` is a comma-separated list of the CIDRs or IPs of the local callers that may spend the peer's accounts. With no `allow`, or with `*`, every caller can spend them. A file that does not parse, is readable by others, or holds an invalid entry arms no peer at all.
- `SUBROUTER_REMOTE_POOL`, `SUBROUTER_REMOTE_POOL_TOKEN`, `SUBROUTER_REMOTE_POOL_FINGERPRINT`, and `SUBROUTER_REMOTE_POOL_ALLOW` configure a single peer. They are ignored while there is a peers file.
- `SUBROUTER_PEER_TAILNET` takes `name=IP` pairs, with each IP in `100.64.0.0/10` or `fd7a:115c:a1e0::/48`. While this Mac is on the tailnet, a new connection dials that IP on the URL's port first and falls back to the URL. A malformed value logs one warning and leaves every peer on its URL. The activation script's `--peer-tailnet` writes it into the worker config.

None of these arm without `remote.key`. The daemon reads the variables when it starts, and the peers file again whenever it changes.

### Give a client machine both boxes

A machine with no accounts of its own runs `subrouter relay` and nothing else of subrouter. Each session goes from there straight to the box that holds its account. The boxes decide which, as they do for every turn, and when one is down the machine goes on with the other (§153). A box that falls silent in the middle of a turn is given up after a minute, and the agent then sends the turn again. One that is only slow is waited for.

1. On either box, mint the machine's token. It is good at both, for turns and nothing else:

   ```bash
   sudo subrouter token mint build-7 --role membership --expires 30d --sessions <sessions-path>
   ```

2. On the client machine, put the token in a file only you can read, and start the relay with each box's public address and its pin (`subrouter fingerprint` on the box). The order does not matter:

   ```bash
   subrouter relay --token-file ~/.subrouter-token \
     --box https://203.0.113.10:31416#<pin> --box https://203.0.113.20:31416#<pin>
   ```

3. Point the agents at it: `ANTHROPIC_BASE_URL=http://127.0.0.1:31415` with any `ANTHROPIC_AUTH_TOKEN` for Claude Code, and `base_url = "http://127.0.0.1:31415/v1"` for Codex. The relay puts its own token on every request.
4. On Linux, run `sudo sysctl -w net.ipv4.tcp_slow_start_after_idle=0` once. Otherwise each upload after a pause starts slowly (§153 has the times).

`curl -s 127.0.0.1:31415/_subrouter/health` shows which boxes the relay reaches. To withdraw the token, run `subrouter token revoke build-7` at either box. The other one refuses it within 15 seconds. The machine's agents then get a 503 that names the boxes and says how to give the relay a new token. A box that refuses the token for less than a minute, as while it reads its list again, keeps its chats.

For this the boxes must be each other's peers over `https` with a pin, and each must name the other in `SUBROUTER_SHARED_CLIENTS`. A client that has no relay, or that reaches only one box, is served as before: that box passes its turns on.

### Move accounts to the box

Register the box for the `sr` commands that move and change accounts there. `sr status` and `sr plot` need no such entry: they show each box that the daemon has as a peer.

```bash
sr server add box --url http://100.64.x.x:31415 --tailscale-node-id <node-id> --admin-token <box-admin-token>
sr server list
```

`--admin-token` puts the box's admin token in your shell history. Clear that line afterward. Leave out `--default`, even when a command you copy has it ([Avoid the dangerous commands](#avoid-the-dangerous-commands)).

`<node-id>` is the box's stable Tailscale node ID. It is the `ID` of the box's entry under `Peer` in `tailscale status --json` on the laptop. Without it, and with no public admin path, `sr claude move` to a plain `http` URL sends nothing.

Move Claude accounts one at a time. `sr claude move` uploads the login, waits for the box to confirm that it can use it, and only then removes the local copy. Any failure keeps the local profile. When the box already lists the name, the move first compares the two logins by their end dates and never puts a worse one over a better one (§162):

```bash
sr claude move <name> box
```

Stop every Claude Code running on the profile before you move it: `sr claude run <name>`, or `claude remote-control` with `CLAUDE_CONFIG_DIR` set to the profile's directory. Claude Code does not know the moving mark below. After a move cut short, one left running refreshes the login here while the box refreshes it there, and after a finished move it loses its login (§129).

When the box's login is the newer one, nothing is sent. The message has both end dates and the two ways on: `sr claude remove <name>` drops the copy here, and `sr claude addr <name>` signs in anew. When the box's login has ended, the move goes on. A login that the provider has refused is sent nowhere, by a move or by a push. When the two cannot be compared, mostly because one has no end date, nothing is sent and the message says why. If you know that the login here is the better one, run `sr claude remove <name> --server box` and then the move again. `sr claude addr <name>` needs none of this.

A move cut short anywhere, killed or with its connection lost, leaves the local profile marked as moving to the box. A marked profile is neither served nor refreshed on the laptop, so the box is the only place its refresh token can rotate. An upload that certainly never left the laptop takes the mark off again. Run the same `sr claude move <name> box` again to finish a move: it compares the login here with the box's by their end dates. When the box holds this very login, renewed or not, it removes the local copy. When the box holds nothing of the name, or an older login, it sends the local copy. When it cannot tell, it changes nothing and says so. Then sign in again with `sr claude addr <name>`, which is safe whatever the box holds. `sr claude move <name> --cancel` takes the mark off instead, unless the box holds this login or that cannot be told; with the box gone for good, `--cancel --force` skips that check. Do not remove the box's copy to get out of a stuck move: it may be the only one that still works (§123, §161).

`sr claude push <name> box` sends a profile to that server too. It copies a setup token and moves a refresh-token profile, as `sr claude move` does. With no server named, both go to the default server, else to the only configured one. With two or more and no default, they send nothing and print the command for each server (§108).

A Claude login ends some weeks after its browser sign-in, however much it is used. From eight days before the earliest day it may end, `sr status` says so under the table, as `login ends between 2026-12-25 and 2026-12-28`, with the command to run (§159).

To sign a box's account in again, for example when its status says `re-auth with: sr claude addr <name>`, run that on the laptop. When exactly one configured server holds a Claude account of that name, the new login moves there as `sr claude move <name> <server>` would, and the laptop keeps no copy. A dead copy on the server counts. With two or more holders it sends nothing and prints the move to each. A server that does not answer within 15 seconds is named and not checked (§109). A login under a new name one character from an existing Claude account, the laptop's or a server's, asks `Did you mean "<existing>"? [Y/n]` before the browser opens, and refuses without a terminal; `--new` says the name is new (§136). A name that differs from a server's account only in letter case asks too, its first line `"<name>" differs only in letter case from "<existing>", a Claude account on server <server>.` A browser login with `--new` (`sr claude addr`, `sr claude login`, `sr claude add --oauth`) under a name a server holds exactly is refused before the browser opens: `--new: server <server> already has a Claude account named "<name>"; nothing was created. The same command without --new signs that account in again there.` With two or more such servers the line names them all and ends at `nothing was created.`

Keep the profile that `SUBROUTER_IDENTITY_ACCOUNT` names on the laptop. `sr claude move` does not check for it, and neither does `sr claude addr`: a login under that name moves to the one server that holds the name. With the socket on, moving it leaves `control_plane_identity` `missing` in `/_subrouter/health`. Every socket session's `/api/*` call then gets 503, and Claude Code withholds WebFetch. `claude-route status` shows which profile that is.

`sr server login box` signs a Codex account in directly on the box, and so does `SUBROUTER_CODEX_SERVER=box sr codex add <email>`. Either prints `✓ Added Codex account <email> (<plan>) to server box.`, or `✓ Signed in again as <email> (<plan>): server box has the new login.` for an account the box already holds, and that the new refresh token is stored on the box. The email pins who must sign in.

`sr claude remove <name> --server box` deletes only the box's Claude account of that name. `SUBROUTER_CODEX_SERVER=box sr codex remove <email>` deletes only a Codex account there, by its whole name, and prints `Removed Codex account <email> from server box.` A name the box holds only as a Claude account gets the `sr claude remove` command that removes it, and another provider's key gets the answer that `sr remove` does not remove it from a server. Both send a request that only a build with §136 accepts. A box on an older build refuses it, nothing is removed, and the command says the box runs an older build and to update it, so deploy the box before you remove from it with a new laptop build.

When the box's tailnet address is out of reach, `sr` can fall back to the box's public admin path. That needs `SUBROUTER_PUBLIC_ADMIN=1` on the box and a named admin token on the laptop. `sr` reads the token from a file and never prints it:

```bash
sr server set-public box --url https://203.0.113.10:31416 --fingerprint <pin> --token-file <token-file>
```

Take the pin only from bootstrap's output or from `sudo subrouter fingerprint --sessions <sessions-path>` on the box, never from the endpoint. A pin mismatch can be an impersonator, and `sr` then sends nothing. A leaked named admin token opens every public admin route until you revoke it.

## Turns held through an outage

### A held turn

A long silence from the daemon can be a hold, not a hang (§58). When the upstream cannot be reached and nothing has reached the client yet, the daemon waits and runs the turn again. The wait starts at 1 second, doubles to 30 seconds, and has jitter. It continues for up to 8 minutes from the request's arrival. Then the client gets the failure it would have got at once. A turn that had left for the box of its chat when the connection broke does not wait: the box may be running it, so the client gets a 502 and sends it again.

The daemon holds failed lookups, refused or timed-out dials, connection resets, a token refresh with no answer, and an upstream 500, 502, 503, or 504. It also holds a turn whose only accounts pause after a rate limit, until the first of them may work again, if that is within a minute (`reason=admission_paused`). A client that it does not hold is told that time in `Retry-After`. It answers at once on any other 429, a 529, an exhausted pool, a refusal, a drain, a 401, and anything after the first byte. It never holds a websocket turn (most Codex turns), a request a peer forwarded, or anything on the public listener. Nothing runs while the Mac sleeps.

```bash
L=~/Library/Logs/subrouter.err.log
grep -h 'proxy hold' $L* | tail -20
grep -h 'proxy hold ended' $L* | grep -o 'outcome=[a-z_]*' | sort | uniq -c
grep -h 'proxy hold started' $L* | grep -o 'reason=[^ ]*' | sort | uniq -c
```

Each hold logs `proxy hold started` and `proxy hold ended`. `outcome=answered` means some answer went out, so read its `status=`. `proxy hold refused; failing this request now` means a cap was reached. At start, the daemon logs `proxy hold is on` with its settings.

The settings are `SUBROUTER_HOLD_DEADLINE` (default `8m`, and `0` turns holding off), `SUBROUTER_HOLD_MAX_REQUESTS` (256), and `SUBROUTER_HOLD_MAX_BYTES` (512 MiB). Keep the deadline under 9 minutes, because Claude Code gives up on a request with no response headers after 600 seconds.

The daemon writes two 503s itself, one for a spent pool and one for a held chat that gives up (see [A box that goes quiet](#a-box-that-goes-quiet)). Each tells an end client to wait at most `SUBROUTER_CLIENT_RETRY_AFTER_MAX` in `Retry-After`. The default is `60s`, and `0` turns the cap off (§78). A session that sleeps out a `Retry-After` then tries again each minute instead of sleeping for an hour. The spent pool's body keeps the real wait, and a request a peer daemon forwarded gets the whole wait. At start, the daemon logs `Retry-After cap is on` or `Retry-After cap is off`.

### A failed lookup, and the outage spill

Two mechanisms act before a hold when this Mac's own path to the provider breaks (§59):

- Sticky DNS. Each upstream dial remembers the public address it connected to. When a later lookup fails, the dial goes to that address if it is under a week old. TLS still checks the certificate against the real host name. The log line is `dialing its last good address`.
- The outage spill. A turn whose request never left this Mac, or whose account pauses after a rate limit, goes to a peer for that turn only. The session keeps its local account, and its next turn tries local first. Each spill logs `outage spill` with `outcome=served`, `capped`, or `not_served`.

The settings are `SUBROUTER_STICKY_DNS_MAX_AGE` (default `168h`, and `0` turns it off), `SUBROUTER_OUTAGE_SPILL_RATE` (turns a second, default 5, and `0` turns it off), and `SUBROUTER_OUTAGE_SPILL_BURST` (default 10). The spill needs a peer.

### A box that goes quiet

A network that refuses new connections while old ones work can make a healthy box look dead. The laptop finds a box down only after the box answers nothing for `SUBROUTER_PEER_DOWN_GRACE`, 15 minutes by default (§67). Any answer restarts the count. Until then, a chat held for that box waits for its account across retries, and an opening inside the grace logs `holds kept` with `why=within_grace`.

When a box is found down, each of its chats becomes a refugee. It goes to another box first, and to the laptop only when no other box can take it. A refugee gives up after an hour with `stranded chat gave up; answered 503`, and resumes when room appears. A full admission queue also holds the turn, with `reason=admission_queue_full`, instead of answering 503.

### The stand-in, when the daemon itself is gone

None of the above helps when the supervisor is not running: a Claude Code session talks only to the daemon's socket. `subrouter standby` (§79.3) is a second process for that case. It waits on the lock of the Claude socket. When the supervisor lets go of the lock, the stand-in binds the same path, holds new requests for 30 seconds in case the daemon comes straight back, and after that sends turns to a box. It gives the path back when the supervisor asks for it and the daemon has answered ready 3 times in a row. `ops/deploy/macos/install-standby.sh` runs it as its own LaunchAgent, `ai.manaflow.subrouter-standby` (§79.5).

It needs the peers file, one `membership` token for each box in `~/.subrouter/standby-tokens/<box name>` (mode 0600, §79.2), the remote gate's key (§17), and a supervisor that waits for the socket's lock: `claude_socket_waits_for_lock` in `supervisor-status`. Beside an older supervisor it stays disarmed and touches nothing.

Install it from the checkout. Mint one `membership` token on each box (see [Mint tokens on the box](#mint-tokens-on-the-box)) and give it to the stand-in through standard input, so it never shows on screen or in your shell's history:

```bash
pbpaste | bash ops/deploy/macos/install-standby.sh token <box name> --expires <its last day, YYYY-MM-DD>
bash ops/deploy/macos/install-standby.sh install bin/subrouter --dry-run   # what it would write and run
bash ops/deploy/macos/install-standby.sh install bin/subrouter
bash ops/deploy/macos/install-standby.sh status
bash ops/deploy/macos/install-standby.sh uninstall                       # turns it off; the tokens stay
```

`install` copies the build to `~/.subrouter/standby/subrouter-standby`, which no deploy of the daemon replaces, and loads the job with the daemon's own settings, read from the daemon's plist. First it asks the build, with `subrouter standby --check`, whether the stand-in would arm, and refuses with one line when it would not: the gate is locked, the peers file is missing, no supervisor answers, or the supervisor lacks `claude_socket_waits_for_lock` and must be restarted on a newer build first. A box without a token is a warning. Run `install` again with a new build to upgrade; it refuses while the stand-in holds the socket, because the restart would cut every session it carries. It adds the job to the watchdog's list (§81), and `uninstall` takes it off. `status` shows the job, the copy's sha256, the state, each box's token word and last day (`renew_soon` in the last 7 days, `lapsed` after), the age of the saved `policy_limits` answer, and whether the watchdog watches the job. Its log is `~/Library/Logs/subrouter-standby.log`.

```bash
cat ~/.subrouter/standby-state.json                                          # its state, written at each change
curl -s --unix-socket ~/.subrouter/claude.sock http://x/_subrouter/health    # "claude_socket": "standby" while it holds the path
```

`state` is `disarmed` (with a `reason`), `armed` (it waits on the lock), `holding` (it has the path, and requests wait), `serving` (requests go to a box), `yielding` or `stopped`. `boxes` gives the word for each box's token, tested every 10 minutes while the stand-in is idle, so a token that lapsed shows as `refused` before the day it is needed. `takes` counts the times it took the path in the last 10 minutes. From the third, it keeps the path until the daemon has stayed ready for a minute or more, shown as `hand_back_after_seconds`.

To try it without breaking the daemon, let the supervisor yield its socket for a stated time, and end the yield early with `reclaim` (§77.3):

```bash
curl -s --unix-socket ~/.subrouter/supervisor.sock -X POST 'http://supervisor/_subrouter/claude-socket/yield?for=2m'
curl -s --unix-socket ~/.subrouter/supervisor.sock -X POST http://supervisor/_subrouter/claude-socket/reclaim
```

A stand-in ends itself, which frees the lock, when it cannot free the lock within 5 seconds of setting out to give the path back, and when it stops answering its own health through the path. A launch pinned to one account gets a 503 for as long as a stand-in serves, except on `policy_limits` when the stand-in holds the saved answer below.

While the daemon serves its socket, the stand-in asks it for `policy_limits` as a starting session does, once when it is armed and then every 30 minutes (`--policy-every`), and keeps the last 200 in `~/.subrouter/standby-policy.json` (§79.4). A session that starts while the stand-in holds the path gets that answer at once, so it keeps WebFetch, DesignSync and RemoteTrigger. A copy 24 hours old or more is not used, and the request goes to a box instead. `policy_copy` in the state file and in health says whether a copy is held, when it was saved, and its age in seconds.

## Saved resets

A saved reset clears an account's meters once. Anthropic has granted Claude accounts saved resets of two kinds, and Codex accounts hold rate-limit reset credits. A week reset clears the general week and the Fable meter, and discards what is left of the week. It keeps the week's roll time: on 2026-11-23 a week reset claimed at 100% used left the roll the same instant, and took the week from 100% to 3% or less and the Fable meter from 79% to 3% or less (§94.1). A Fable reset clears only the Fable limit and gives back the part of the week that Fable spent, so it loses nothing left in the week (§64). Each claim spends one for good. Never claim one unless the account owner asked for that claim, and never switch automatic resets to real mode for them (below).

- `sr status` shows a `Resets` column on Claude and Codex tables (§46; titled `1x reset` before §113). A Claude cell names Fable resets: `2 Fable 3/9`, or `1 +1F 12/10` for a week reset with a Fable reset behind it (§64). A Codex cell shows the soonest expiry the daemon read beside the count, `3 left 12/14` (§91). `?` (Codex: `unknown`) is not read. A Claude reset that was read once stays shown while the usage page cannot be read, and once the last answer is over an hour old the cell says so, `1 left 1/5, read 2h ago` (§171.1). An account with none left, used, expired or never granted, prints nothing (§113). A cell ends in `^` while the daemon knows the account's saved resets from the claim just made and not from a reading, such as `1 Fable 3/9^`, or `0^` when the claim used the last one (§102).
- `sr claude reset <name|email>` claims one Claude account's next reset, of either kind, through the daemon that holds it, and says which kind it claimed and what it cleared. It asks first only when more than 10% of the week is left or the week rolls within a day. When the answer to a claim gets lost, the command says whether the usage page shows the reset used, or that nobody knows yet. The same command again then finds out, and uses that same reset or none (§170.5). `sr codex reset` does the same with the list of credits. Both mean the week and the resets that the row showed. When the daemon claimed meanwhile, or the week rolled, they use nothing and say so (§170.6).
- `sr codex reset <name|email>` redeems one Codex credit at any time. Both commands, and `sr reset <name>`, take the name that `sr status` or `sr codex list` shows for the account, or its id (§170.3).
- `sr reset [email]` redeems a Codex credit only for an account that is out of quota.
- `SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET=1` lets failover spend a Codex credit when the whole Codex pool is out. It is off by default, and automatic resets in real mode turn it off (below).

An account that holds an unclaimed Claude week reset ranks at twice a non-holder until the reset is claimed or expires, and it enters burndown below 25% of its week (§56). The hold ends the moment the provider says a claim used the week reset, before any reading of the account (§102.1). A Fable reset does neither (§64). `SUBROUTER_RESET_HOLD_PRIORITY=0` turns that off. `srq pool` marks week holders `2x` and their burndown as `burndown·reset`. It marks each kind of saved reset an account holds with its count and its soonest expiry: `W1 12/10` for a week reset, `F2 3/9` for Fable resets, `R3 12/14` for Codex credits, and `U1` for a kind the daemon does not know (§91). The board shows the same marks, and its legend explains them.

Each `usage-status` row lists every reset the account holds in `resets`, one entry per kind and expiry date (§91). An entry gives the `kind` (`week`, `fable`, `codex_rate_limits`, or `unknown`), the `count`, `expires_at`, what a claim gives back, whether a claim restarts the seven days (`measured_no` for a week reset, measured on 2026-11-23, and for a Fable reset, measured on 2026-11-24; `assumed_yes` for a Codex credit), whether it needs the limit reached, and its `order`, the order the provider uses them in. `expiry` says where the date came from: `read`, `last_good`, `not_read`, or `none_given`. A Codex reading carries only a count, so the daemon that holds the account reads the dates from the credit list Codex.app reads. It reads at most once an hour per account, and at once when the count changes. It never reads for a count of 0 or for a peer's account, and it never redeems. A failed read keeps the last good dates, shown as `last_good` with `expiry_age_seconds`. A kind the daemon does not know is listed as `unknown` with its `raw_type` and `manual_only: true`, and logs `saved reset of a kind this daemon does not know; shown, never claimed automatically` at Warn once an hour. `complimentary_reset` says beside it, of the reset that expires first, whether Anthropic lets it be used now (`usable_now`, absent when not known) and what stands in the way (`not_usable_why`, §160). Nothing ranks on the list. Automatic resets read it for the expiry window of each kind and date (§94.2), and for each account's next reset when they choose the accounts to run to their limit (§95.1). `SUBROUTER_READ_CODEX_RESET_EXPIRY=0` stops the credit list reads, and every Codex count then reads `not_read`.

Right after a claim the provider says it used, the daemon knows the account's saved resets without reading them: the block it last read, with the claimed reset counted as used (§102.1). Until a usage read of the account carries the block again, the row carries that block in `complimentary_reset`, builds `resets` from it, and says `resets_from_claim: true`. A reading then stands. A Codex redeem's own read after the consume, when it is answered, is that reading: a row read before the redeem (the snapshot the failover's redeem leaves in place) or built over a refused read carries its count, unmarked, and automatic decisions go by it. If it still lists the reset the claim used, the daemon logs `saved resets: the first reading after a claim still lists the reset the claim used; the reading stands` at Warn. No automatic claim goes by a block from a claim: a decision says `its saved resets were last known from the claim at <time>, not from a reading`. `not_read_since_claim` names each meter the claim gave back (`7d`, `oauth-apps-weekly`, `5h`, or a Codex week window) that no figure measured after the claim shows yet. The row shows such a meter as the claim left it, with nothing used and `from_claim` set, and never a figure from before the claim. New sessions go to the account as to any other with that much left, and the figures their replies carry replace it (§171.2). It is no reading, so it settles and decides no claim.

When the claim's own read after it did not read the block, the daemon reads the account again by itself (§102.2). The read was refused, failed on the network, or carried no block. The daemon never reads while the provider holds the account's usage reads off, since a read then can only extend the hold. It reads within one 10-second pass of the end of the hold-off. After a failure that names no deadline, it reads within 30 seconds, and then waits twice as long after each failure in a row, up to 10 minutes. It makes the read the sweep makes, so a sweep that reads the account at the same moment shares it. When the usage answer carries no block, it reads the block with Claude Code's own query, which the sweep's hourly fallback leaves to it in the meantime. A Codex redeem whose read failed gets the same, and the daemon reads the account's credit list at once after the reading, not an hour later. These reads stop at the first reading of the block by any path, when the daemon drains, and two hours after the claim. At two hours the daemon logs `saved resets: no reading of the account's saved resets in the two hours since the claim; the daemon stops reading it for the claim` at Warn. The first reading after a claim, whichever read takes it, logs `saved resets: the first reading after a claim was taken` at Info, with the account's label, `after_seconds` and `read_by`: `claim` (the claim's own read), `follow_up`, `sweep`, `fallback` or `claim_route`.

To see every saved reset in the pool, run `srq resets`. It prints one line per account, kind and expiry date, soonest first: when the reset expires and in how long, the kind, the count, the account's label, where the account lives, how much of its week and of its Fable meter is used, and when its week rolls. The last line totals each kind and date, such as `totals: 14 week resets expire 12/10; 3 Codex credits expire 12/14`. It reads this daemon and every peer that this daemon reads, through `/_subrouter/peers/usage-status`, so it needs no peer token. An account that two daemons hold is listed once, with both places.

- `expiry not read`, or `?` in a mark, means the daemon has not read that account's credit list yet, or `SUBROUTER_READ_CODEX_RESET_EXPIRY=0` stops the reads. It never means that the credit does not expire.
- `from the last good read, 3h 0m old`, or `*` after a date, is a date kept after a failed read of the credit list.
- `its daemon gives no full list`, or `~` after the marks, is a daemon from before §91. The entries are what its `complimentary_reset` says, and a date that it does not give reads `no date given`.
- `unknown <type>`, or `U`, is a kind that the daemon does not know. Nothing claims it automatically.
- `^` after the marks, or after the count in `srq resets`, means that the account's daemon knows its saved resets from the claim just made, not from a reading: the last block it read, with the reset the claim used counted as used (§102). `0^` is a claim that used the last one. No automatic claim goes by them, and the mark goes with the first reading.
- `measured_no` in `restarts_clock` was measured: one week reset, claimed by hand on 2026-11-23, kept the account's roll time. One Fable reset, claimed automatically on 2026-11-24, also kept the roll: it took the Fable meter from 100% used to 0 and the week from 97% to 47% (§103). `assumed_yes` (a Codex credit) is an assumption that no claim has settled yet.

Each entry of a kind the daemon knows, with a date still ahead, also carries `expiry_window` on the rows of the daemon that holds the account (§94.1): `opens_at`, `lead_seconds` and `why`. The window opens before the expiry by 1.5 times the time the pool needs, at its present demand on that meter, to spend what the holders of that kind and date still have left. It is never under 24 hours and never longer than the time left. When the demand is not known, the lead is 24 hours. The holders and the demand are this daemon's accounts and each peer's as its last usage body gave them. The daemon's background pass reads a peer again when that body is more than 5 minutes old (§95.1). A peer's rows, through `/_subrouter/peers/usage-status`, carry the peer's own windows. Inside the window an automatic claim needs only demand at the limit, and every holder of that kind and date is chosen and loaded: the expiry burndown (below). `srq resets` shows each window in its `window` column, `opens 12/8 10:00 in 15d 2h` or `OPEN since 12/8 10:00` (§95.3).

pool.json carries each row's list in `resets` (`kind`, `count`, `expires_at`, `expiry`), with `resets_partial: true` for a daemon from before §91, and `resets_from_claim: true` while the list is known from a claim and not from a reading (§102). A daemon from before §102 sends no `resets_from_claim`, and every view reads its rows as before.

Each daemon records every claim it makes, by hand or by the Codex failover and background spender, in `usage-history.jsonl` beside its `sessions.json`, with each meter's used fraction and roll time from the last reading before the claim and the first reading after it (§92.1). A usage read the endpoint refuses with 429 but that carries Anthropic's own figures for a meter counts as that reading (§99). It logs the same as `reset claim recorded` at Info: `before` and `after` hold one group per meter. A claim that did not reset the account is marked `failed` and has no `after`. A redeem `sr reset` makes from the CLI itself (`--local`, `SUBROUTER_CODEX_SERVER=local`, or a machine with no server configured) reaches no daemon and is not recorded. The same file holds the daemon's own meter readings for 35 days, at most 32 MiB. `SUBROUTER_USAGE_HISTORY=0` turns it off.

### Automatic resets

The daemon that holds an account can claim the account's next saved reset by itself at the moment the account runs out, without moving the work that runs on it (§93), when the claim is worth making (§94.2). It also claims a reset that is about to expire, however much of the account is left (§142, below). Only that daemon decides for the account, never a peer. When an account runs out, it considers a claim at two moments: a real request meets the provider's usage-limit refusal on a meter a saved reset gives back (the week, or for Claude the Fable meter), or a reading says such a meter is at least 99.5% used while the next reset can be claimed now. With no warm session on the account, the pool has to ask for the reset (§157, below). It always takes the provider's next reset, and never one of a kind it does not know. There is no cap on claims and no list of excluded accounts.

`SUBROUTER_AUTO_RESET` sets the mode:

- `shadow`, the default when it is unset: the daemon decides and logs what it would claim, and claims nothing. Nothing waits, and every turn gets exactly what it gets with the mode off.
- `1` (real): the daemon claims the reset itself, through the same code `sr claude reset` and `sr codex reset` use, and the account's turns wait for it on the same account.
- `0`: off. Nothing is decided, logged or claimed.

The owner's condition stays on until the owner turns it off. While it is on, an automatic claim happens only when the account has under 1% left on the meter the next reset gives back: the week for a week reset or a Codex credit, the Fable meter for a Fable reset. That is known from the refusal on that meter, or from a reading at most 5 minutes old; an unread or older meter fails it. So a spent Fable meter with a week reset next is claimed only when the week is under 1% too. `SUBROUTER_AUTO_RESET_NEAR_EMPTY=0` turns off this condition alone, and only the owner sets it.

A reset about to expire is claimed whatever is left (§142). An unused reset is lost when it expires. In the owner's words (2026-12-21), "If it's not automatically claimed, we 100% want to be claiming it right before expiration." So in the last hour before the account's next reset expires, the background pass claims it with no request and no session behind it. The owner's under-1% condition, §103's 24-hour gate and §94's rule do not hold it back. The claim must add at least 1% of the meter:

- A Claude week or Fable reset keeps the roll, so it adds the share of the meter that is used.
- A Codex credit restarts the window, so it adds the time to the roll as a share of the window, less the share that is left. With 84 of 168 hours to the roll and 20% left it adds 30%. An account on pace gains nothing and one behind it loses, so its credit is let go.
- When the meter rolls before the reset expires, the daemon waits for a reading after the roll, and then claims for what was spent since.

The claim reads the account live and judges this again before it sends. In the last 20 minutes a Claude claim whose reading fails goes by the last answered one, up to 24 hours old, as a claim by hand does, and Anthropic's answer decides (§169). A page that answers without the resets, or calls them unavailable, counts as one that failed (§170.7). A try that sends nothing, or that the provider answers with a definite no, is repeated after 10 minutes, so an hour holds six (§160.2, §170.1). A try that sent nothing does not hold off the first one in the last 20 minutes. After a claim whose answer got lost the next try asks the usage page (for Codex the list of credits) first: a reset that is gone was used, and one still listed ten minutes after the claim was not, so the same request goes out again. While no reading can be had nothing is sent (§170.4). Each daemon starts at most one such claim in a 10-second pass, so accounts that share an expiry are claimed one after another, and a slow or failed one holds up none of the others. Turns on an account that is not at its limit do not wait for the claim. Shadow mode logs these claims and `0` makes none. A pin-only account's reset stays yours to claim (§98).

For an account that runs out, the owner's condition comes first, and nothing below changes it: a claim the condition refuses is not made then. After it, the daemon claims only when the claim is worth making (§94.2). In the owner's words, "only reset if we are over burn rate, or the second derivative is taking it well over 1.0 to 1.1". The daemon reads the pool's need and pressure on the meter the reset is claimed on, as `srq burn` shows them (§94.1), with each peer's figures from its last usage body, which the background pass keeps at most about 5 minutes old (§95.1), and then goes in this order:

1. The owner's 24-hour gate comes before the rest (§103). When the meter the reset gives back rolls in under 24 hours, it holds the claim back, unless the reset is in its last chance; the expiry window does not pass it. Otherwise the claim waits for the roll, which gives the meter back free, and the last hour before the expiry claims the reset (§142). In the owner's words (2026-11-24), "it shouldn't be firing automatically for anything with under 24 hours left". A roll that is not read claims nothing, inside the expiry window too. The account's week does not enter the gate: a Fable reset is claimed on an account out of Fable however little of its week is left, or with its week not read (§105). In the owner's words (2026-11-24), "it should not matter how much Opus is left. It's just: do we have a Fable reset, is Fable out, and is the week in a reasonable time?"
2. Inside the reset's expiry window, or in its last chance, it claims at any value. The window opens before the reset expires by 1.5 times the time the pool needs, at its present demand, to spend what the holders of that kind and date have left, and never less than 24 hours before. A reset that expires before the roll is always in its last chance. One that expires in the week after the roll is in its last chance when less is lost by using it before the roll, should the work stop at an hour that nobody knows. The daemon works that out by itself, from how many chats run on this machine and what they spend: with 4 chats, 18 hours before the roll and 19 after claims, and 20.5 before and 61.5 after waits. Such an account is burned down for its reset from the start, however little is left of its week, and its `usage-status` row says `reset_next`. With several of them and few chats, one is emptied after the other. An account whose reset expires before the roll takes the usual number of chats to its end as well, in the last two days before the expiry. When the window is open too, the reason names last chance: `its last chance: less is lost when its fresh week is spent before the week rolls at ... than after that, before the reset expires at ...`.
3. When the pool's burn on that meter is not known yet, it claims nothing.
4. When the pool does not need its saved resets on that meter, it holds the claim back: the rest of the pool can carry the work. The pool needs them when its 24-hour pressure is 1.0 or more, or when its 6-hour pressure plus the change from the 6 hours before is 1.1 or more. While the 24 hours have too little history, the 6-hour pressure decides at 1.0, then the 1-hour one. Once the pool needs them, it keeps needing them until that pressure falls under 0.9 (§96, [Read the pool's burn](#read-the-pools-burn)).
5. When a claim would add less than a quarter of a week (0.25) before the roll, it holds the claim back. A week or Fable reset keeps the roll, so a claim adds what the account can spend again before it: its rate times the hours to the roll, over 168, at most 1. The rate is the account's own pressure, and never less than the pool's. A Codex credit restarts the seven days, so a claim adds the hours to the roll, over 168.
6. Otherwise it claims.

An account that ran out and has no warm session on it gets no request either, since no session is placed on an empty account. There the pool's need asks for the reset (§157). Step 2 then also needs the pool to need its resets, and such accounts are claimed one at a time. The next waits while another account that takes new sessions, here or on a peer, has the whole meter left, by a reading or because a claim gave it back and nobody has read it since (§171.2), and for 10 minutes after any other automatic claim of this daemon for that provider. It stops waiting for its turn 24 hours before its own roll, when only a last chance is still claimed. The last hour before the expiry claims whatever is left over. A pool that does not need its resets claims nothing on such an account before that hour, unless the reset is in its last chance before a roll that comes first.

Pressure, not burn. An account at its limit burns nothing, however much work is sent to it, so the pool's mean burn reads low exactly when the pool is short. Pressure is the burn of the accounts that can still spend: the burn divided by the share of account-time not at the limit. A burn of 0.84 with 30% of the time at the limit is a pressure of 1.20, and the pool needs its resets. The same pool read by its burn would not.

A held-back decision changes nothing: no line is logged, nothing is claimed, nothing waits, and the turn gets what it gets without automatic resets. The account is decided again at its next reading or its next wall, so a rise in the pool's pressure or the opening of the expiry window is picked up without a restart. A reset of a kind whose `restarts_clock` is `unknown` is never claimed automatically. With `SUBROUTER_USAGE_HISTORY=0` the pool's burn is never known, so nothing is claimed outside the expiry window and last chance. `SUBROUTER_AUTO_RESET_WORTH=0` returns the decision to §93's rule: claim at the limit when there is demand. It changes nothing else that came with §94: in real mode a Claude claim at a reading moment still reads the account live first, and the two older Codex settings still spend nothing (below). Unset or `1` is the rule above. Any other value stops the daemon from starting, and a change needs a restart.

Read the decisions in the log:

```bash
grep -h 'auto reset:' ~/Library/Logs/subrouter.err.log* | tail
```

- `auto reset: would claim the next saved reset` (Info, shadow mode) is what real mode would claim now, and its `reason` ends with why the claim is worth making: the expiry window, last chance, that it is about to expire, or the pool's pressure and what a claim adds. It names the `account`, the `kind` (`week`, `fable` or `codex_credit`), the `reset` it would spend and its `reset_expires_at`, `left` (what is left on the meter that reset gives back, or why that is not known), the `moment` (`wall`, `reading`, or `expiry` for a reset about to expire), the `reason`, and for a wall the `turn`: what the turn got instead, such as `moved to another account (<label>)`. There is at most one line per account and kind in 10 minutes, however many requests meet the limit. A decision the condition stops, or that is held back, logs nothing; `usage-status` keeps it.
- `auto reset: a saved reset is about to expire and is not claimed` (Warn) is a reset in its last hour that the daemon does not claim, and its `reason` says why (§160.1): Anthropic's block calls it not usable, another reset is offered next, the block or the login cannot be read, an earlier claim is not settled, the account is pin-only, or a claim would add nothing. It comes once for each reset and reason, and the row's `auto_reset` says the same. For a pin-only account, `sr claude reset <account>` claims it by hand before `reset_expires_at`. That command refuses what Anthropic's block refuses, too.
- In real mode, `auto reset: claiming the next saved reset` (Warn) starts a claim, a Claude claim logs `claude reset claim` as a manual one does, and `auto reset: claim finished` (Warn) ends it with `verdict` (`claimed`, `failed` or `may_have_landed`), `landed`, `back` and `sent`, and for a claim the provider used, `reading_after`: `back` (the usage read after it shows the meter back), `still_spent` (it shows the meter still spent) or `not_taken` (no reading could be taken: the usage endpoint refused it with 429, served only figures from before the claim, or carried none for the meter; the reason says which). A reason that starts `never twice:` means the account's last automatic claim is not settled: no second one follows within 10 minutes, nor, after one that may have landed, before a reading shows the meter back. The last hour is the exception (§170.4). A claim by hand that landed, or may have, counts as the last claim too.

See it without the log:

- `srq pool` prints the mode once for each daemon, as `--- automatic resets @ local (§93): shadow, it logs what it would claim and claims nothing; the owner's under-1% condition is on; §94's rule decides whether a claim is worth it`. With `SUBROUTER_AUTO_RESET_WORTH=0` the end reads `§94's rule is OFF, §93's alone decides`. Beside an account it prints its last decision in a few words, in this machine's time: `auto=would claim week 14:05`, `auto=claiming week since 14:05`, `auto=claimed week 14:05`, `auto=CLAIM FAILED Fable 14:05`, `auto=MAY HAVE LANDED credit 14:05`, `auto=refused <1% week (2.0% left) 14:05`, `auto=no claim (never twice) 14:05`, or `auto=no claim (burn not known) 14:05`. A claim that the expiry window or last chance decided ends `(expiry window)` or `(last chance)`, as `auto=would claim week (expiry window) 14:05`, and one made because the reset was about to expire ends `(about to expire)`. In a peer's section they are the peer's own, and nothing here ranks on them. `srq pool --json` carries `auto_reset_mode`, `auto_reset_near_empty`, `auto_reset_worth`, `auto_reset_claiming`, `auto_reset_verdict`, `auto_reset_kind`, `auto_reset_at`, `auto_reset_left`, `auto_reset_reason`, `auto_reset_moment`, and what the rule used: `auto_reset_decided_by`, `auto_reset_need`, `auto_reset_pressure`, `auto_reset_value` and `auto_reset_hours_to_roll`.
- A held-back line reads one of four ways. `auto=held back week (not needed, pressure 0.70) 14:05` means the pool does not need its saved resets on that meter: its pressure is 0.70, under 1.0, so the rest of the pool can carry the work. `auto=held back week (adds 0.21 wk, rolls in 30h) 14:05` means the pool needs them, but the account's week rolls in 30 hours and a claim now would add 0.21 of a week, under the floor of 0.25. `auto=held back Fable (rolls in 6h, under 24h) 14:05` is §103's gate: the meter rolls in under 24 hours and the reset is not in its last chance. `auto=held back credit (one at a time) 14:05` means no session is on the account and another one goes first, which the reason names (§157). A daemon built before §105 can still show `auto=held back Fable (week under 25%)` or `auto=no claim (week not read)`, from §103's Fable week room, which §105 removed; a rebuilt daemon never does. None claims, logs or holds a turn. The account is decided again at its next reading or wall.
- Each `usage-status` row of an account the daemon holds has `"auto_reset": {"mode": ..., "near_empty": ..., "worth": ..., "claiming": ..., "last": {...}}`. `mode` is `off`, `shadow` or `real`. `worth` is whether §94's rule decides. `claiming` is there while a claim runs. `last` is the last decision, with `at`, `verdict` (`would_claim`, `refused_by_condition`, `held_back`, `no_claim`, `claimed`, `failed` or `may_have_landed`), `moment`, `kind`, `reset`, `left`, `reason`, `turn` and `rule`. It is left out before the first decision, and the daemon forgets it at a restart. A `held_back` reason says why: `held back: the pool does not need its saved resets on the Claude week (the 24-hour pressure is 0.70, under 1.0, ...)`, `held back: the roll is 30h away, and a claim would add 0.21 of a week, under the floor of 0.25`, or `held back: the Fable meter rolls in 6h23m, under 24h, and gives itself back then; that near the roll only a reset's last chance is claimed`. A `no_claim` whose reason says `the pool's burn on the Claude week is not known yet` is a pool with too little history for any figure.
- `rule` is what §94's rule used, on a decision the rule made: `decided_by`, the step it stopped at (`expiry_window`, `last_chance`, `need`, `value`, §103's `roll_gate`, §157's `one_at_a_time`, or for no claim `unknown_clock` and `roll_unread`; a daemon built before §105 can also give `week_room`); `need` (`yes`, `no` or `unknown`); `pressure` and `window`, the pool's pressure over the window that decided need (null when need is unknown); `trend`, the 6-hour pressure trend; `value`, the share of a week a claim adds now; and `hours_to_roll`. `value` and `hours_to_roll` are null when the account's roll was not read. A decision with the rule off, one the owner's condition or another check of §93 stopped first, or one on a reset about to expire has no `rule`.
- `/_subrouter/health` has `"auto_reset": {"mode": "shadow", "near_empty": true, "worth": true}`.

What a client sees in real mode. A turn that waits gets nothing at all while the claim runs: no headers and no bytes. To Claude Code it is a slow answer, since it waits up to 600 s for an answer's headers (§58). A turn waits at most 3 minutes from the claim's start for Claude and 1 minute for Codex. When the provider says it used the reset, the turn is answered from the same account as an ordinary answer, and the session stays where it was, unless the usage read right after the claim still shows the meter spent. A usage read that cannot be taken, such as one the usage endpoint refuses with 429, does not stop it (§99); if the turn sent again meets the limit again, it is moved as below, and no second claim is made. When the claim fails, may have landed, or takes longer, or the read after it still shows the meter spent, the turn gets the answer it would get without §93: it is moved to another account, or gets the provider's refusal or the pool's 503. A turn a peer forwarded waits 10 seconds at most, since the peer soon takes a silent box for a dead one (§171.5). A Codex websocket turn, a pinned turn and a turn that has sent output never wait; the claim still runs, and they get today's answer.

To switch to real mode, which is the owner's call: set `SUBROUTER_AUTO_RESET=1` in the daemon's environment and restart it. In real mode only automatic resets spend Codex credits: `SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET=1` no longer redeems at failover, and `--reset-credit-autospend=spend` only advises, as `warn` does. The daemon starts and logs one Warn for each that is set. In shadow mode and with automatic resets off, both behave as before. To go back, unset it (shadow) or set it to `0`, and restart. A claim already sent stays spent. If a claim says `may_have_landed`, check the `1x reset` column in `sr status` before any claim by hand.

Before a claim at a reading moment, the daemon reads the account live: a Claude week or Codex week that rolled since the reading, so that it no longer reads at least 99.5% used, is not claimed on. At the wall the provider's refusal is the evidence, and nothing more is read. At either moment, just before it sends, the claim judges §103's gate again on the read it goes by and the time then: a roll that came under 24 hours since the decision sends nothing. A week that fell low does not hold a Fable claim (§105). Its reason reads `nothing was sent: §103 holds it on the reading before the claim: ...`, and its verdict `failed`.

When a claim's record has a reading before and after it, the daemon compares it with the kinds table. When the roll moved and the table says the kind keeps it, or the roll stayed and the table says the kind restarts it, or a meter the kind gives back did not fall, it logs `reset claim contradicts the kinds table; the table is unchanged` at Warn, with the `kind`, what the `table` says and what the `claim` showed. The table changes only in a new build.

### Accounts chosen for a reset

A saved reset is worth something only on an account that reaches its limit. So the daemon that holds an account chooses which of its accounts the pool should run to their limit, so that the next saved reset is claimed there (§95). In the owner's words, "with resets in hand the aim is to load, not to balance". Only the daemon that holds an account chooses it, never a peer. A choice names the meter the account is run down on: `week` (a Claude week), `fable` (a Claude Fable meter) or `codex_week` (a Codex week), and an order number among this daemon's accounts chosen for that meter, 1 first.

An account is chosen when all of these hold:

1. It is this daemon's own, its credential is alive, and it has no owner's reserve (`SUBROUTER_RESERVED_ACCOUNTS`). Its last automatic claim, if any, is settled: an account whose claim was sent, or still runs, and that no reading since shows back is not chosen, since no other claim can follow on it until one does (§96). For Codex the next account is chosen in its place.
2. Its next reset, the one a claim at its limit spends, is of a kind the daemon knows, and its clock is known. For a Claude account that is the grant Anthropic names next. For a Codex account it is the credit that expires soonest. The meter is the one that reset gives back: the week for a week reset or a Codex credit, the Fable meter for a Fable reset.
3. The pool needs its saved resets on that meter (`resets needed  yes` in `srq burn`), or the reset is inside its expiry window.
4. §94's rule would claim at the wall the account is heading for. That wall is when the account would reach its limit if the pool's whole present demand on the meter went to it: what it has left, divided by the pool's pressure times the accounts counted, in weeks. A claim there must add at least a quarter of a week before the roll, or the reset must be in its last chance or its expiry window.
5. §103's gate would let that claim through: the roll is read and at least 24 hours past that wall (from now when the wall is not known), unless the reset is in its last chance. The gate reads the roll alone (§105). This holds inside the expiry window too, so no account is loaded toward a claim the gate would hold. Its reason says `a claim of its week reset at its limit would be held: the week rolls in 19h58m, under 24h, ...`.
6. For a Fable reset, outside the expiry window: the account's week is read and has at least as much left as its Fable meter (§112). In the owner's words, "As long as a Fable-chosen account is staying, its Fable usage is staying ahead of its Opus usage so it can end the week with Fable 100% out and then we can use the reset." Sessions that run Fable also run Opus work on the same account, so the week moves almost as fast as the Fable meter. An account whose week runs out first moves every session on it at once, and no Fable claim can follow. Such an account is not chosen, and its reason says `its week would run out before its Fable meter: 7.0% of its week is left and 49.0% of its Fable meter, ...`. A chosen account whose week falls behind is dropped at once and keeps no place. The decision to claim a Fable reset still reads no week (§105).

How many, and in what order:

- Claude week: every week-reset holder that qualifies, the one whose claim at its wall adds the most first. That is the holder with the most time left to its roll.
- Claude Fable: at most `SUBROUTER_FABLE_CHOICES` accounts (1 by default) of those whose next reset is a Fable reset and that qualify on the Fable meter (§112). In the owner's words, "We can choose one or two for Fable I guess". The account already chosen keeps its choice while it qualifies, even when another account's claim comes to add more. When it stops qualifying, the one whose claim adds the most is chosen. A qualifier left out says `this daemon chooses at most 1 of its accounts for the Fable meter outside the expiry window (SUBROUTER_FABLE_CHOICES=1), ...`. The holders inside their expiry window are chosen beyond the cap. An account whose next reset is a week reset is never chosen for Fable, even with its Fable meter spent: that reset is claimed on the week.
- Codex: one account at a time, the one whose claim at its wall adds the most, as the owner put it: "pick one account, burn it to the ground, use its reset, then pick a new account". It stays chosen for as long as it qualifies, even when another account's claim comes to add more, and through a short gap in the pool's need (below). When its credit is spent, or it stops qualifying for any other reason, the next one is chosen.

A short gap in the pool's need (§96). A chosen account that stops qualifying only because the pool's need on its meter turned `no` or `not known yet` keeps its place for 30 minutes. While it waits it is not loaded: no choice is published and nothing ranks on it. If the need returns within the 30 minutes, the same account is chosen again in its old order, ahead of an account chosen for the first time, and keeps that order until the 30 minutes are up. For Codex, the account being burnt down stays the one loaded, and a fresh account is not loaded in its place. For Fable, the account takes its place inside the cap, never beside it. After 30 minutes it is weighed again as any other account. An account that stops for any other reason is dropped at once: its reset is spent, its credential died, a reserve appeared, or its automatic claim is not settled.

The expiry burndown. In the owner's words, "when resets are running out of time, be aggressive". It starts when a reset kind's expiry window opens (see Saved resets above). The window opens before the expiry by 1.5 times the time the pool needs, at its present demand on that meter, to spend what the holders of that kind and date still have left, and never less than 24 hours before. So a pool that spends slowly, or holds many such resets, starts earlier. From then every holder of that kind and date is chosen, whatever the pool's need, the soonest expiry first, then by what a claim adds. For Codex that lifts "one at a time" to as many accounts as the window holds, and for Fable it lifts `SUBROUTER_FABLE_CHOICES` and the week rule of item 6 the same way. A holder that would reach its limit only after its reset expires, even with the pool's whole demand on it, is still chosen, last, and its reason says that it is not likely to reach its limit in time, so only a claim just before the expiry uses its reset (§142).

The modes follow `SUBROUTER_AUTO_RESET`:

- `0` (off): nothing is chosen.
- `shadow`: the daemon chooses and logs, and publishes `would_choose` on the account's `usage-status` row, beside `normalized`. `normalized` is what it would be without the choice, and nothing ranks on it.
- `1` (real): the daemon publishes the choice inside `normalized`, as `reset_choice`, where every daemon that ranks the account reads it. A daemon from before §95 ignores it.

Both carry `{"meter": "week", "order": 1, "why": "..."}`.

What a choice does to routing (§95.2). Only a choice published in real mode moves anything, and it moves only new sessions:

- A chosen account that can take a new session ranks above every steady account. The drain stays above it: an account in its last 24 hours before its roll, a reset holder in early burndown that is not chosen, and an account in early burndown on its pace (§110). An account whose week has not started still takes one session first (§86). Where machine policy is on, an account this machine is already bound to also comes first, and a chosen account that is shedding the model's requests (a capacity mark, which lasts minutes) goes after the accounts that are not.
- Among chosen accounts the holder's order decides, 1 first. The next one takes new sessions only when the ones before it carry their allowance. On the Fable pool a `fable` choice goes before a `week` choice. The local-over-peer preference, the live-session spread and the per-request debit do not reorder chosen accounts.
- A `week` or `codex_week` choice loads every model pool of the account. A `fable` choice loads the Fable pool only.
- The allowance of a chosen account is `SUBROUTER_PACED_SESSION_CEILING` (20 by default), not the taper. A 5h window that cannot sustain more sessions still holds it at 1, and a 429 that is not a quota rejection holds it at 4 for 15 minutes. At its allowance it ranks below every other account that can take a session, and its verdict says `at_cap`.
- The 5% short floor does not stop a chosen account, so a Codex account takes new sessions down to its limit. Its verdict reason is `chosen`. Exhaustion, the owner's holdout, a dead credential and a closed admission queue still refuse it.
- A chosen account is not in the reset holder's early burndown: it is loaded in its holder's order instead. Nor is it in the early burndown on its pace, with one exception (§111): an account chosen for its Fable meter is in it on every pool but the Fable pool, while its Fable meter is not behind its week. In its last 24 hours a chosen account drains like any account.
- An Opus or Sonnet turn does not rank an account chosen for its Fable meter up for its spent Fable (the Fable-spent preference): that work would eat the week under its Fable reset. Every other account keeps the preference.
- A session that already has an account never moves for a choice. A warm session stays where it is when another account becomes chosen, and it stays on a chosen account when the choice ends. A session idle for 70 minutes re-ranks as a new one, as it always did.

Every daemon honours a choice published in real mode, the holder's own and its peers', whatever its own mode: the holder decides for its accounts. In shadow mode this daemon's own choices rank nowhere. `pool.json` and the board show the ranking with each `reason`, such as `chosen to run to its limit for its next saved reset`.

`SUBROUTER_RESET_LOADING=0` stops this daemon from choosing in any mode, and it then ignores a peer's choice too. Unset or `1` is on, the default. Any other value stops the daemon from starting, and it logs a Warn at startup when it is `0`. A change needs a restart.

See the choices without the log (§95.3):

- `srq pool` prints the choice at the end of the account's line, in this daemon's section and in a peer's: `chosen week #1` is an account chosen in real mode for its week, first in its holder's order; `chosen Fable #1` is one chosen for its Fable meter; a Codex account reads `chosen week #1` too. In shadow mode the same choice reads `would choose week #1`, and nothing ranks on it. The verdict of a chosen account reads `new=yes (chosen 3/20)`: 3 sessions in flight of the 20 it will take. At its allowance it reads `at_cap 20/20`. A section with no choice prints no mark and no legend line. `srq pool --json` carries `reset_choice_mode` (`real` or `shadow`), `reset_choice_meter`, `reset_choice_order` and `reset_choice_why`.
- `srq resets` has a `window` column wherever a daemon publishes expiry windows: `opens 12/8 10:00 in 15d 2h` is when the expiry burndown of that kind and date starts, `OPEN since 12/8 10:00` means it has started, and `-` means none is published (a kind the daemon does not know, no date, or a daemon from before §94). `srq resets --json` carries each `expiry_window`.
- The board marks a chosen account after its reset marks: `chosen week #1`, or `would choose week #1` in shadow mode. The mark's title is the reason, and the legend explains both.
- `pool.json` carries `reset_choice` (real mode) or `would_choose` (shadow mode) on each row, `{"meter": ..., "order": ..., "why": ...}`, as the account's holder published it, this daemon's rows and a peer's alike.

Read the choices in the log:

```bash
grep -h 'reset loading:' ~/Library/Logs/subrouter.err.log* | tail
```

- `reset loading: chose an account to run to its limit for its next saved reset` (Info, real mode), or `reset loading: would choose an account ...` in shadow mode, is logged once when an account becomes chosen, with the `account` label, `provider`, `mode`, `meter`, `order` and `reason`.
- `reset loading: an account is no longer chosen` (Info), or `reset loading: would no longer choose an account` in shadow mode, is logged once when it stops, with the meter and order it had and the `reason` it stopped, such as `it holds no saved reset` after its reset was claimed. A reason that ends `it keeps its place until <time>, should the need return` is a gap in the pool's need, and one that starts `its automatic claim started at <time> is not settled` is a claim that was sent and that no reading has shown back yet.
- Nothing is logged while a choice stays, even when its order changes.

The pool these choices and §94's decisions read. Each daemon reads its peers' usage when a routing decision, `burn.json` or the board needs it. The background pass, every 10 seconds, also reads a peer again when its last usage body is more than 5 minutes old, through the same read. So a daemon that routes nothing still counts every peer that answers, where before it judged need, value and the expiry windows on its own accounts alone once no peer had been read for 15 minutes. A turn at the wall and a read of `usage-status` never read a peer, so two daemons cannot set off each other's reads. With automatic resets off, no pass reads anything.

To go back, restart the daemon with one of these:

- `SUBROUTER_AUTO_RESET=shadow`, or unset (the default): this daemon's own choices rank nowhere, and it still honours a peer's real-mode choice.
- `SUBROUTER_RESET_LOADING=0`: this daemon chooses nothing and ranks on no choice, its own or a peer's.
- `SUBROUTER_FABLE_CHOICES=64`: this daemon chooses every account that qualifies for its Fable meter, as before §112. The week rule of item 6 has no switch.
- `SUBROUTER_AUTO_RESET=0`: automatic resets are off, so this daemon claims and chooses nothing and no pass reads a peer. It still honours a peer's real-mode choice.

A session that went to a chosen account stays there, as every warm session does.

## Troubleshoot

**A client gets `503 no accounts available`.** The daemon holds no account for the provider it picked. This is not a quota problem. An exhausted pool answers `no non-exhausted <provider> accounts available` instead. Run `srq pool`. If it prints no section for the client's provider, add an account, or run `curl -fsS -X POST http://127.0.0.1:31415/_subrouter/reload-accounts` if you added one since the daemon last read the store. If that section is there, the daemon picked the other provider for the request. The daemon picks the provider from the agent type, and the default is Codex. A request is Claude when `X-Subrouter-Agent` says `claude`, or when the header is absent and the request has one of these:

- a `User-Agent` that contains `claude-cli` or `claude-code`;
- `X-Claude-Session-ID`, `X-Claude-Code-Session-Id`, or `Anthropic-Conversation-ID`;
- any `Anthropic-Version` or `Anthropic-Beta` header;
- the path `/v1/messages` or one under it, `/v1/complete`, or `/api/hello`.

**A hand-written request to `/v1/messages` gets `429 rate_limit_error` with `"message":"Error"`.** Anthropic refuses raw requests on subscription logins because they do not look like Claude Code. Test with a real client (`claude -p`) and check the pool with `srq pool`.

**Claude Code reports `no non-exhausted claude accounts available`.** Run `srq pool`. If an account shows headroom, it can still be refused after its 429 mark lapses, until a usage fetch for it succeeds. See "Left open by §44" in [KNOWN-ISSUES.md](KNOWN-ISSUES.md).

**After `sr setup`, launches get `401 unauthorized`, or `claude local` refuses with `can't be honoured`.** See [Fix 401s after `sr setup`](#fix-401s-after-sr-setup).

**A socket session lacks WebFetch, or `/api/*` calls get 503.** In socket mode, Claude Code's account calls need `SUBROUTER_IDENTITY_ACCOUNT`. Check `control_plane_identity` in `/_subrouter/health`. Its `state` must be `pinned`.

**A pinned launch, `claude <account>`, is refused before it starts.** On this build, a pin to a Claude account on this Mac must name the identity account. `claude-route status` shows which account that is.

**`sr server` or `sr claude move` is missing.** This Mac holds no `remote.key` (§17). That is the intended state without a box.

**A script says launchd refused to answer, or `sr` fails on the Keychain or TLS in an old terminal.** The terminal outlived a logout (§47). Open a new Terminal.app window.

**`/_subrouter/ready` stays 503 while `/_subrouter/health` is 200.** No Codex record can be scored yet. Run `sr codex isolation-check`. It names each record the daemon refuses, with its reason and the `sr codex add <email>` that fixes it, and `--json` lists them as `accounts_to_migrate`. Sign those in again, or remove the dead record ([KNOWN-ISSUES.md](KNOWN-ISSUES.md)).

**A command answers `Did you mean: …` and does nothing.** A mistyped command gets the one command it was likely meant to be, and nothing runs (§136). If it is the command you meant, type it. Read it first: `sr go`, `sr gs` and `sr gh` suggest `sr g`, which switches your active account ([Avoid the dangerous commands](#avoid-the-dangerous-commands)). A word is near a command when it is the same word in another letter case, one edit from it, or two edits for a word of six letters or more, and a blank or one-letter word is near nothing. Only a command the help on this machine shows is suggested, never an alias. Not every mistyped word is caught:

- The first word after `sr`, `subrouter` or `cx`. A word near exactly one command gets `Did you mean`. Any other unknown word gets the unknown-command answer and no suggestion. Nothing runs either way, except for a provider word before or after the verb, as in `sr codex list` for `sr list`: the first two words of such a spelling can be read in any letter case, so `sr Remove claude work` removes the Claude profile `work`, and `sr Pick codex` and `sr Codex List` run.
- A word after `sr claude`. A word near exactly one Claude verb, or a Claude verb in another letter case such as `sr claude LIST`, gets `Did you mean`, and nothing runs. An alias or a verb the help on this machine does not show, in another case, such as `sr claude LS`, gets the unknown-command line and the Claude help instead, and nothing runs either. The one exception is `add`, which is read in any case: `sr claude ADD` runs `sr claude add`. A word a profile answers to launches that profile, unless it is a verb in another case. A word near no verb is not caught: where bare `sr claude` launches Claude Code, that word goes to the launch.
- A word after `sr codex`. Only a word typed right after `sr codex`, one edit from exactly one Codex account verb, is refused, with the `sr codex -- <word>` form that sends the word to Codex as a prompt, and so are the spellings in the next entry. `sr codex <email>` with no other word shows that account, as `sr <email>` does. Every other word goes to the real Codex CLI: a word it knows, such as `login` or `exec`, runs as its command, and any other word is its prompt.

`sr add <email>` answers `unknown provider "<email>"; a Codex account is added with 'sr codex add <email>'`.

**A Codex account command is refused and runs nothing.** Account words after `sr codex` are read in any letter case, so `sr codex List` is `sr codex list`. Three spellings are refused, and each answer says what to type instead (§136):

- A command that names both providers, such as `sr codex remove claude work`. The later word used to win. The answer names the command under each provider that takes it, a Codex add only with an email or no account, or, for a `--server` spelling of any verb but `reset`, says only to name one. A provider word counts in the account slot only right after a verb and before an account, so `sr claude remove codex` removes the Claude profile named `codex`.
- An account command after Codex's own options, such as `sr codex -m o3 list`. The answer names `sr codex list`, and `sr codex -m o3 -- list`, which sends `list` to Codex as a prompt.
- A Claude verb with no Codex meaning, such as `sr codex move`. The answer lists every Codex account command, the isolation verbs too, and the `sr codex -- move` form.

**`sr claude addr` fails with `login finished but was saved outside this profile's credential store`.** A `claude` on your `PATH`, or `CLAUDE_SECURESTORAGE_CONFIG_DIR` in the environment, saved the login to another store (§73). The command removes a profile it created. Run `claude-route install` again to update the shims, then sign in again.

**`srq pool` marks every Claude row from a peer `UNMEASURED (sweep cut before this row; not a verdict)`.** The rows carry `sweep_cut: true`. The peer's usage sweep hit its deadline before it checked those accounts, and they are fine (§18). Wait for the next sweep.

**An agent cannot reach anything after a switch.** Run `claude-route off` and `claude-route codex off`, then quit and reopen the client. Running sessions keep their route, so a new launch is the fix.

## Reference

### Files on the Mac

| Path | Holds |
|---|---|
| `~/Library/LaunchAgents/ai.manaflow.subrouter.plist` | The LaunchAgent. Its `EnvironmentVariables` are the daemon's settings. |
| `~/bin/subrouter`, `~/bin/sr`, `~/bin/cx` | The installed build and its two names. |
| `~/bin/subrouter-supervisor` | The supervisor, under supervised mode. |
| `~/bin/subrouter.bak-<stamp>` | Builds that deploys replaced. |
| `~/.subrouter/` | The store, with the accounts, `sessions.json`, `peer-holds.json`, and the sockets. |
| `~/.subrouter/codex/remote.key` | The remote gate (§17). |
| `~/.subrouter/claude.sock` | The daemon's Claude socket. |
| `~/.subrouter/supervisor.sock` | The supervisor's control socket. |
| `~/.subrouter/worker-config.json` | The supervised worker's `serve` arguments and extra environment. |
| `~/Library/LaunchAgents/ai.manaflow.subrouter-standby.plist` | The stand-in's LaunchAgent, written by `install-standby.sh` (§79.5). |
| `~/.subrouter/standby/subrouter-standby` | The build the stand-in runs, a copy of its own. |
| `~/Library/Logs/subrouter-standby.log` | The stand-in's log. |
| `~/.subrouter/standby-tokens/<box name>` | The stand-in's `membership` token for one box (§79.2). |
| `~/.subrouter/standby-token-expiry/<box name>` | The last day of that token, when `install-standby.sh token --expires` recorded one. |
| `~/.subrouter/standby-state.json`, `~/.subrouter/standby-supervisor.json` | The stand-in's state, and the supervisor's last answer to it (§79.3). |
| `~/.subrouter/standby-policy.json` | The daemon's last 200 to `policy_limits`, which the stand-in answers sessions with while it holds the socket (§79.4). |
| `~/.subrouter/agents/` | The runs of `sr agent`: each one's settings, briefs, event streams and results (§144). |
| `~/.subrouter/transitions/` | Logs of deploy, activation, and rollback runs. |
| `~/.claude-route/` | The shims, the mode files, and `claude-route`'s launch log. |
| `~/.config/subrouter/cloud.json` | Written by `sr setup`. It holds the proxy token. |
| `~/Library/Logs/subrouter.err.log` | The daemon log, with rotated copies `.1` to `.3`. |
| `~/.subrouter/usage-history.jsonl` | The daemon's own meter readings and reset claims, 35 days, at most 32 MiB (§92). |
| `~/.subrouter/session-burn.json` | What a running session was measured to spend on each account, kept for the next start (§156.2). Deleted, it is measured anew. |
| `~/.subrouter/token-usage.jsonl` | The daemon's own accounts' tokens per hour, model and client, with cache writes by lifetime and rebuilds by cause (§119), 30 days. |

### Routes

All are on `127.0.0.1:31415` and answer loopback with no token.

| Route | Answer |
|---|---|
| `GET /_subrouter/health` | Liveness, `claude_socket`, `control_plane_identity`, and the build. |
| `GET /_subrouter/ready` | 503 while draining. With Codex accounts in the pool, also 503 until their first scores load. |
| `GET /_subrouter/usage-status` | Each account's `windows` and `normalized` block, with `new_session`, and on this daemon's own accounts `burn` (§92.2). `?detail=1` adds `tokenomics` (§119). |
| `GET /_subrouter/sessions` | Each session's account, with `served_by` and, for a peer, `served_peer` and `served_account`. A subagent placed on its own has its own row, with `parent_session_id` and `agent_id` (§115). |
| `GET /_subrouter/accounts` | The pool: ID, provider, and auth mode. |
| `GET /_subrouter/pool.json` | The router's order, with `rank` and `reason`. `/_subrouter/pool` is the same as a page. |
| `GET /_subrouter/peers/usage-status` | Each peer's `usage-status` as the peer link last read it. `?detail=1` asks each peer for its `tokenomics` too. |
| `GET /_subrouter/peers/account-names` | The accounts this daemon's peers hold, as a list of `peer`, `provider` and `name`, for tab completion (§136). The names come from the usage body the peer link last read for each peer: a Claude account by its profile name, and a Codex browser login by its login email or label, never its stored key. It starts no read of a peer and reads no credential. Loopback only: a tailnet caller gets 403 even with the admin token, the public listener does not serve it, and any method but GET gets 405. |
| `POST /_subrouter/reload-accounts` | Re-reads the store. |
| `GET /_subrouter/drain-status` | Whether the daemon is draining. `sr drain`, `sr resume`, and `sr drain-status` use the drain socket. |
| `POST /_subrouter/claude-reset` | Claims a saved Claude reset. Use `sr claude reset` only, and only when asked. |
| `GET /_subrouter/burn.json` | The pool's burn per meter over this daemon's and every peer's accounts, with the trend, the share at the limit, each account's figures (§92.2), and whether the pool needs its saved resets (`need`, §94.1). |

`DELETE /_subrouter/accounts` removes one account's credential, which cannot be undone. Unlike the routes above, it needs a credential even on loopback: the account-import token, the admin token, a tailnet identity the daemon allows, or a connection that proved it reads this machine's account store. `confirm` must repeat the account. With `provider=codex` or `provider=claude` (§136), only that provider's store is touched, a Codex account must match its whole name, and `confirm` is `<provider>:<account>`. With `provider=codex`, a name that two records share answers 409 and names neither, because the import token may remove accounts but not list them, and a name with no Codex account answers 404 with JSON, `{"error":"account not found","held_as":[...]}`: `claude` for a Claude profile of exactly that name, or another provider's id for its key. The reply carries `removed_from` and, when it removed a Codex record, `codex_label`, the name views print for it. Without `provider`, both stores are tried and a Codex account is matched by any unique part of its email, as before §136. Use `sr codex remove` or `sr claude remove --server` rather than the route.

### Settings

The daemon reads these from its environment when it starts.

| Variable | Default | Effect |
|---|---|---|
| `SUBROUTER_CLAUDE_SOCKET` | unset | Serves Claude Code on this Unix socket (§30). |
| `SUBROUTER_IDENTITY_ACCOUNT` | unset | The Claude account that answers Claude Code's account calls. Required in socket mode. |
| `SUBROUTER_ALLOW_LOOPBACK_PROXY` | unset | `1` lets loopback callers in without the proxy token. |
| `SUBROUTER_LOG_LEVEL` | info | `debug` adds the lines for turns kept on their account. |
| `SUBROUTER_RESERVED_ACCOUNTS` | unset | Comma-separated account IDs, each optionally `id=fraction`. The router holds back that share of each one's week (default 0.05), so you keep a way in, and releases it in the last 24 hours before the roll (§60). |
| `SUBROUTER_PIN_ONLY_ACCOUNTS` | unset | Comma-separated IDs of this daemon's accounts that take pinned sessions only: no new session, failover or refugee from the pool, here or from a peer (verdict `pin_only`), no automatic reset, and no part of the pool's figures ([Keep an account for pinned sessions only](#keep-an-account-for-pinned-sessions-only), §98). On the supervised laptop job it goes in `env` in `~/.subrouter/worker-config.json`. Unset or empty lists none. |
| `SUBROUTER_REMOTE_POOLS_FILE` | unset | The peers file. Unset, `peers.json` in the state folder when it exists (§121). |
| `SUBROUTER_REMOTE_POOL` and its `_TOKEN`, `_FINGERPRINT`, `_ALLOW` | unset | A single peer. |
| `SUBROUTER_PEER_TAILNET` | unset | `name=IP` pairs to dial over Tailscale first (§68). |
| `SUBROUTER_SHARED_CLIENTS` | unset | Peers, by name and separated by commas, whose client machines' tokens (`membership`) are good here too. Set it on both boxes (§153). |
| `SUBROUTER_PEER_DOWN_GRACE` | `15m` | Silence before a box is found down (§67). |
| `SUBROUTER_HOLD_DEADLINE` | `8m` | How long a turn is held. `0` is off (§58). |
| `SUBROUTER_HOLD_MAX_REQUESTS` | 256 | Held requests at once. |
| `SUBROUTER_HOLD_MAX_BYTES` | 512 MiB | Held request bodies at once. Never more than half of what all waiting turns may keep. |
| `GOMEMLIMIT` | none | Go's own limit for the process, such as `1200MiB`. Turns that wait for an answer may keep a third of it in request bodies, or 1 GiB without it. Past that a turn gets a 503 with `X-Subrouter-Reason: request_memory_full` and `Retry-After: 5`. `request_bodies` in the health body says how much is kept. |
| `SUBROUTER_CLIENT_RETRY_AFTER_MAX` | `60s` | The longest `Retry-After` an end client gets in a spent pool's 503 or a held chat's give-up. The body keeps the real wait, and a peer daemon gets the whole wait. `0` is off (§78). |
| `SUBROUTER_STICKY_DNS_MAX_AGE` | `168h` | How long a last good address is used. `0` is off (§59). |
| `SUBROUTER_OUTAGE_SPILL_RATE` | 5 | Outage spills a second. `0` is off. |
| `SUBROUTER_OUTAGE_SPILL_BURST` | 10 | The spill's burst. |
| `SUBROUTER_RESET_HOLD_PRIORITY` | on | `0` stops ranking reset holders at 2x (§56). A value it does not recognize stops the daemon. |
| `SUBROUTER_EARLY_DRAIN` | on | `0` stops an account whose own burn would leave budget unspent at its roll from draining before its last 24 hours (§110). Only `1` or `0`; any other value stops the daemon. |
| `SUBROUTER_EARLY_DRAIN_HOURS` | 72 | How many hours before its roll such an account may start to drain (§110). Whole hours from 25 to 168; any other value stops the daemon. |
| `SUBROUTER_FABLE_RESERVATION` | off | `1` holds back weekly budget for Fable (§57). A value it does not recognize stops the daemon. |
| `SUBROUTER_FABLE_SPENT_PREFERENCE` | on | `0` stops ranking an Opus or Sonnet turn's accounts by their spent Fable meter (§65, §104). A value it does not recognize stops the daemon. |
| `SUBROUTER_START_UNSTARTED_WEEK` | on | `0` stops giving the next new session first to an account whose weekly window has not started (§86). A value it does not recognize stops the daemon. |
| `SUBROUTER_RELEASE_ON_MODEL_CHANGE` | on | `0` keeps a session on its account when its main model changes ([A session moves when its main model changes](#a-session-moves-when-its-main-model-changes), §114). The main model is still recorded. A value it does not recognize stops the daemon. |
| `SUBROUTER_SELF_START_WEEK` | on | `0` stops the daemon from sending one tiny turn itself on its own account whose weekly window has not started (§90). A value it does not recognize stops the daemon. |
| `SUBROUTER_SELF_START_MODEL` | `gpt-6.2-sol` | The model of that turn (§90). |
| `SUBROUTER_FABLE_WEEK_HOLD` | on | `0` stops keeping an Opus or Sonnet turn off the share of an account's week its unspent Fable meter needs, and stops publishing that line to peers (§118). A value it does not recognize stops the daemon. |
| `SUBROUTER_BUDGET_ROUTING` | on | New sessions go to the account whose budget is lost first (§146.3). `0` places them by the rules before it. `srq pool --why` says which of the two places them. Temporary: it goes with the rules it replaces. A value it does not recognize stops the daemon. |
| `SUBROUTER_SUBAGENT_OWN_PLACEMENT` | on | `0` serves every subagent's turn on its session's account again, instead of placing each subagent but a fork as a session of its own (§115, §141). A value it does not recognize stops the daemon. |
| `SUBROUTER_PLACEMENT_LIVE_AT_CHOICE` | on | `0` counts a new placement as live on its account only once its request is under way, as before §117, so new sessions placed at once can fill a draining account past its allowance ([A new session counts on its account from the moment it is placed](#a-new-session-counts-on-its-account-from-the-moment-it-is-placed)). A value it does not recognize stops the daemon. |
| `SUBROUTER_READ_CODEX_RESET_EXPIRY` | on | `0` stops the daemon from reading its own Codex accounts' reset credit list for the credits' expiry dates (§91). A value it does not recognize stops the daemon. |
| `SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET` | off | `1` lets failover spend a Codex reset credit, except in real mode of `SUBROUTER_AUTO_RESET`, which turns it off with a Warn at startup (§94.2). |
| `SUBROUTER_AUTO_RESET` | `shadow` | Automatic resets (§93, [Automatic resets](#automatic-resets)): `shadow` logs what the daemon would claim and claims nothing, `0` is off, `1` claims in place (§93.2), and turns off the failover redeem of `SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET` and the spending of `--reset-credit-autospend=spend` (§94.2). Only `shadow`, `0` or `1`; any other value stops the daemon. |
| `SUBROUTER_AUTO_RESET_WORTH` | on | An automatic claim is made only when it is worth making: the pool needs the reset and a claim adds at least a quarter of a week before the roll, or the reset is in its expiry window or last chance (§94.2); and never with the roll under 24 hours away but in its last chance (§103), whatever the account's week (§105). A reset about to expire is claimed without it (§142). `0` returns the decision to §93's rule, and turns §103's gate off in the decision and in the claim's last check: claim at the limit when there is demand. The choice of accounts to load (§95) keeps the gate and §94's value whatever this says; `SUBROUTER_RESET_LOADING=0` turns it off. The live read before a Claude claim at a reading moment, and the fold of the older Codex settings in real mode, stay. Only `1` or `0`; any other value stops the daemon. |
| `SUBROUTER_AUTO_RESET_NEAR_EMPTY` | on | The owner's condition on automatic claims: under 1% left on the meter the reset gives back. A reset about to expire is claimed without it (§142). It stays on until the owner turns it off with `0`. Only `1` or `0`; any other value stops the daemon. |
| `SUBROUTER_RESET_LOADING` | on | The daemon chooses which of its accounts to run to their limit for their saved resets, in shadow or real mode of `SUBROUTER_AUTO_RESET` ([Accounts chosen for a reset](#accounts-chosen-for-a-reset), §95.1), and routes new sessions to the accounts chosen in real mode, its own and its peers' (§95.2). `0` chooses none and ranks on no choice, a peer's included. Only `1` or `0`; any other value stops the daemon. |
| `SUBROUTER_FABLE_CHOICES` | 1 | At most how many of this daemon's accounts are chosen for their Fable meter outside the expiry window (§112). `0` chooses none there, and `64` chooses every account that qualifies, as before §112. Only whole numbers from 0 to 64; any other value stops the daemon. |
| `SUBROUTER_PUBLIC_ADMIN` | off | On a box, `1` serves admin routes on the public listener to named admin tokens. |
| `SUBROUTER_USAGE_HISTORY` | on | `0` stops recording this daemon's own meter readings and reset claims in `usage-history.jsonl` (§92.1), and with them the burn figures (§92.2). A value it does not recognize stops the daemon. |

Most of these log an unreadable value and start with the default. Eighteen do not. `SUBROUTER_RESET_HOLD_PRIORITY`, `SUBROUTER_FABLE_RESERVATION`, `SUBROUTER_START_UNSTARTED_WEEK`, `SUBROUTER_RELEASE_ON_MODEL_CHANGE`, `SUBROUTER_SELF_START_WEEK`, `SUBROUTER_SUBAGENT_OWN_PLACEMENT`, `SUBROUTER_PLACEMENT_LIVE_AT_CHOICE`, `SUBROUTER_FABLE_WEEK_HOLD`, `SUBROUTER_BUDGET_ROUTING`, `SUBROUTER_READ_CODEX_RESET_EXPIRY` and `SUBROUTER_USAGE_HISTORY` accept only `1` or `0`, or `true` or `false`, `yes` or `no`, `on` or `off`. `SUBROUTER_AUTO_RESET` accepts only `shadow`, `0` or `1`, `SUBROUTER_AUTO_RESET_NEAR_EMPTY`, `SUBROUTER_AUTO_RESET_WORTH`, `SUBROUTER_RESET_LOADING` and `SUBROUTER_EARLY_DRAIN` only `1` or `0`, `SUBROUTER_EARLY_DRAIN_HOURS` only whole hours from 25 to 168, and `SUBROUTER_FABLE_CHOICES` only whole numbers from 0 to 64. Any other value stops `serve` from starting, and on a plain job launchd then restarts it forever. The other on/off settings read any value but `1`, `true`, `yes`, or `on` as off, and log nothing.

The deploy scripts read `SUBROUTER_LABEL`, `SUBROUTER_PLIST`, `SUBROUTER_ADDR` (as `host:port`), and `SUBROUTER_CONTROL_SOCKET` to find the job, and default to the LaunchAgent above.

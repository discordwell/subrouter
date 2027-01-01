# Operate subrouter

This guide is for whoever runs subrouter from a clone of this repository and has to look inside. [The documents for users](../docs/README.md) come first, and say the same in fewer words. The guide is for a Mac that runs the daemon as [GETTING-STARTED.md](GETTING-STARTED.md) sets it up, with an optional Linux box as a second daemon. The how-to sections come first, and the reference tables are at the end. A § number points to the section of [PATCHES.md](PATCHES.md) that records why the behavior exists.

## Read the pool correctly

### Ask the daemon, not the CLI

The daemon decides where a session goes, and it publishes that decision. Read it there:

- `sr status --why` shows every account in the router's order, whether it takes new chats, and why.
- `sr status <session id>` shows which account serves a chat, since when and why. `sr status --chat` says it of the chat that runs it.
- `GET /_subrouter/usage-status` has each account's meters and verdict as JSON.

`sr status` is a view for the human at the terminal. It and `sr plot` show what this machine's daemon knows: its own accounts, and each box as the daemon's link to it last read it. They work nothing out themselves and ask no provider. `sr status --why` shows the router's order. [Read `sr status`](#read-sr-status) explains the columns.

A Codex account enrolled with owner claims has the ID `codex-owner-<hash>`, and its `usage-status` row carries the hash in `email` as well. Its `label` normally holds its login email. `sr status`, `sr plot` and the pool board name every account by its `label`, or by its ID when it has none. A command that takes an account takes either.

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
foxtrot                7%    80%              1d1h   1 Fable 3/9
```

- The title names the provider and, when every account shares it, the plan with its monthly price: `Pro ($20)`, `Max 5x ($100)` or `Max 20x ($200)` for Claude, and `Free`, `Go ($8)`, `Plus ($20)`, `Pro 100`, `Pro 200` or `Pro 500` for Codex. When the plans differ, a `Plan` column follows `Account` instead. A server from before §113 says only `Max`, with no price. A plan the table does not know prints as the provider names it.
- `Week`, `Fable`, `Opus`, `Sonnet` and `5h` are percent left. `Opus`, `Sonnet` and `5h` appear only when a row has that reading. A Fable, Opus or Sonnet meter that rolls more than an hour apart from the week carries its own time, as `0% (2h25m)`.
- `Rolls` is the time to the weekly roll. A spent week whose reading is past its roll reads `stale`.
- `Resets` is the account's saved resets ([Saved resets](#saved-resets)). An account with none left prints nothing.
- `Status` is the first of these that holds: `not serving` on a Codex record that its daemon refuses ([A Codex account that does not serve](#a-codex-account-that-does-not-serve)); a dead or unread login (`revoked`, `org disabled`, `error`, `usage throttled`, or for an API key `credit spent, probe in 3h`); a spent meter (`week out`, `5h out, back 2h25m`, `Fable out`; Codex also `limit reached` and `spend cap reached`); `active`; the router refusing a new session, in its verdict's words (`below reserve`, `at cap 2/2`, `5h low`, `holdout`). A row without a verdict says nothing of what the router would do.
- `Spend`, the server's cost tier, and the spend order in the title appear only when an account is not on its plan: an API key, or extra usage. `Extra usage` appears only when an account has paid usage on.

A Codex table has the same shape with no Fable column. The numbered table of `sr switch` adds `#` in front. On a narrow terminal the saved resets lose their date first, then the wordy columns shrink. Where two Codex records share a login email, each one's name adds `(workspace <id>)`.

The boxes follow this machine's accounts, each under `Server: <name> (<the address of the daemon's link>)`. A box that missed a question shows its last good reading and `last answer 20s ago, trying again`. Once it has been silent for two minutes, the line is red and says since when and why: `no answer since 14:05, trying again: ...`. The daemon asks again whenever somebody looks or a chat is placed, at most every ten seconds. `sr status --json` has both times for each box, under `boxes`. Under a table, `not a fresh reading` names each row whose last read failed.

A box whose record has no `token` for turns is not in the table. `sr box status <name>` asks it.

While the daemon keeps an account out after a refused turn, a spent meter stands in that row's `windows` on its page (`/_subrouter/usage-status`), and `measured_windows` has the meters as they were read. The table shows the measured ones. `login_unusable` says what keeps a login from working, and the table then says `error`, with the repair below it.

`sr status --json` is this machine's accounts alone. A Claude or Codex account's `state` and its `Status` cell come from one function, so they cannot disagree: `error` for a dead login and for `not serving`, `cooked` for a spent week, `temp` for a spent 5h or credit, then `active`, `protected` where the router refuses a new session, `rec`, and `ready`. Each Codex account has `serving`, and `not_serving_reason` while it does not serve, when its daemon says so. An account that does not serve is left out of `summary.usable`.

### What only you can do

`sr status` ends with a line for each thing that waits for you. The same lines stand below the status line of a chat that `sr claude` started, and come after a chat of `sr codex` has ended. Each begins with what to do. A command in it is typed on this machine as it stands, also for an account of a box, which needs the box in `sr server list`:

```
sr claude addr alpha: its login ends between 2026-12-30 and 2027-01-02 (and 3 more)
```

There are four:

- A saved reset may go unused: in its last day when no daemon claims it by itself, in its last 20 minutes when one should have. With `--expiring` the command uses a reset that ends within a day, or none, so the line does no harm when it is typed twice or too late. Anthropic lets you use only the reset that it names next. When that is another one, the line comes without a command and says so.
- Every account of Claude, or of Codex, has under 5% of its week left, or its owner keeps what is left. A single account says so in its own row.
- A login no longer works, or ends within five days of its date. The line names the one that ends first, and last one that stopped working over five days ago. It counts every login that is due within eleven. Kimi, Grok and the key of a Qwen Token Plan are named too.
- A box does not answer any more.

What was heard of a login that does not work stands in one record: a turn, the choice for a new chat, `sr status`, these lines and health say the same of it. It lasts until somebody signs in anew, in whichever way, or until the provider takes the same login again. A refresh token that the provider refused is not sent again.

A line stands while it is true and goes when it is done. Nothing else is told this way: what the daemon can wait out or go around, it does.

### Without the daemon

With no daemon there is no table. `sr status` says so and how to start it (`sr daemon start`), and exits 1. The boxes are asked through the daemon, so no command reaches one meanwhile. It starts nothing itself. On a box, whose daemon listens on its tailnet address alone, only root and the daemon's own user may ask it: `sudo subrouter status`. A daemon that is still reading its accounts after 15 seconds gives its last figures, and a line above the table says how old they are.

### Read one account

`sr status --why` lists every account of the pool in the router's order: its machine, its chats of the most it takes, whether it takes new ones, and why or why not in a sentence.

`sr plot` draws how far each provider's pool is with its weeks: 1.00× is on course to end them at exactly 100%. Each account counts by the size of its plan (§178), a Codex Pro 200 as 15 Plus accounts. Gemini is there by the last answer of Google's own program, with its week for Google's models.

`sr plot --json` says what is lost at the present pace, and what an hour would save it, for each group of accounts that the same agents reach: this machine's own, unless other machines send turns here, and those of the boxes. An account's page has its own line. A saved reset counts as a week, which has to be spent before the reset can give another. The pace is by the last six hours. It does not know that a five-hour window slows an account down. The JSON has every loss and its time, and what each provider's whole pool spent an hour over the last hour, six and 24, in weeks of the standard plan.

`sr status <chat id>` says which account a chat was sent to last, since when, why, and where it was before. The first eight characters of the id are enough. `sr status --chat` is the chat of the agent that runs it. The daemon that chose the account keeps the record, and this machine's daemon asks the boxes for theirs. Where the one that chose can't be asked, the page says "not recorded here", as for a chat that was placed before the records.

`sr claude first <account>` and `sr codex first <account>` send new chats to that account before all others, for the whole pool, and running chats stay where they are. The wish ends when the account's week rolls. `--until 18:00`, `--until 3h` or `--until "2006-01-02 15:04"` names another time, a week ahead at most, and `--until empty` ends it once the week is spent. `--off` takes it back. While the account takes no chats, because its window is out, its login is refused or its machine is away, the next account takes them, and it is first again when it does. The command then says why and exits 3. An account for pinned chats only is refused. Without a name the command lists what is on. `sr status` shows `first` in the Status cell, and below the table who asked, until when, and how to take it back. The daemon that holds the account keeps the wish in `first.json`, beside its record of the resets that it used. It must run a build that knows the command, and so must every daemon that is to go by the wish.

A script can go by the exit status of these commands and of `sr claude reset`, `sr codex reset`, `sr claude first` and `sr codex first`: 0 is done, or yes. 1 is that the command could not find out, or changed nothing. 2 is a wrong question, and nothing was sent. 3 is no: the account takes no new chats, or nobody knows the chat. 4 is a reset that was sent and whose answer is lost, so look before you try again.

`sr status <account>` is the page of one account, on this machine or on a box. It takes the name in the table, the login email or the ID, in full and in any case. A part of a name that several accounts share lists them. It begins with whether the account takes new chats and why, how fast it is spent and would have to be, and whether its saved reset can be used now. With `--json` it is the account's entry of `sr status --json`. Below the account's row it shows:

- each saved reset with its kind, its count and its expiry. A date that was not read is said so;
- the last decision on claiming one, with its reason;
- the tokens by kind over the last 24 hours and 7 days, and what they would cost at API list prices;
- the cache rebuilds by cause, with the tokens that they wrote;
- how far each meter rose in the same time, in points of 100.

The last three are the `tokenomics` block ([Read an account's tokenomics](#read-an-accounts-tokenomics)). [`sr stats`](#read-what-the-accounts-gave) has all accounts side by side, by the week.

### A Codex account that does not serve

The daemon serves a stored Codex OAuth record only when an isolated login made it, or a server attested it (`sr codex attest-legacy`, or a box's attested transfer), and `~/.codex` does not hold the same refresh-token chain (§23). It never refuses an API-key record. Any other OAuth record reads `not serving` in its `Status` cell. Its daemon reads no meters for it. `sr status` prints one line under the table for each:

```
alice@example.com does not serve the pool: it is your own Codex login (~/.codex). Its daemon does not read its usage. Give the pool its own login: sr codex add alice@example.com
bob@example.com does not serve the pool: it was stored before isolated logins. Its daemon does not read its usage. Give the pool its own login: sr codex add bob@example.com
All at once: sr codex migrate-isolation
```

`sr status --json` gives the reason as `not_serving_reason`. It is `personal-login` for your own login, which a switch or `sr import` made, and `legacy` for a record stored before isolated logins. It is `shares-personal-login` for an isolated or attested record whose chain `~/.codex` holds. Run the `sr codex add <email>` the line names, or `sr codex migrate-isolation` for every such record at once. Each is a browser login. `sr list` marks such a record `(not serving)`, and `sr doctor` and `sr codex isolation-check` print the same lines (§136). Codex renews your own login, and no `sr` command does.

A Codex row whose credential fails shows a footnote with its repair: `re-add with: sr codex add <login email>` for a local login, `re-add with: sr add-key` for an OpenAI key, and `re-add with: sr add-key --provider <p>` for another provider's key. For a login on a server the command is typed on this machine too, as `SUBROUTER_CODEX_SERVER=box sr codex add <login email>`. For a server's key it says `re-add on that server with: …`.

### Read the router's verdict

`sr status` prints the router's own verdict in `Status`, and the JSON's `protected` is the same verdict. An account below the reserve or at its number of sessions is refused a new session, and still keeps the sessions it has. An account at 8% left can be the router's first pick for a new session, and so can an idle one at 100%.

The router's verdict is `normalized.new_session` on each `usage-status` row: `eligible`, the `reason`, `live_sessions` and `allowed_sessions`. `sr status --why` says it in words.

The reasons are `eligible`, `exhausted`, `holdout`, `at_cap`, `short_floor`, `below_reserve`, `burn_projection`, `queue_closed`, and `pin_only`, plus `auth_invalid` for a login this daemon checked and found dead. A peer that refuses a forwarded turn names one of these, or `unknown_account`, `machine_policy`, or `not_oauth`. The order the router itself uses is `rank` and `reason` in `GET /_subrouter/pool.json`.

### Window names differ by provider

`usage-status` rows carry the provider's own window names. A lookup that uses one provider's names on the other provider's rows finds nothing, and a script that reads nothing as zero headroom reports healthy accounts as spent.

| Provider | Window | Meaning |
|---|---|---|
| Claude | `5h` | The short window. Since about 2026-10-31 Anthropic sends none for Claude Max accounts. A Claude account with no `5h` reading is not floored on it (§62). |
| Claude | `7d` | The week. This is the budget that runs out. |
| Claude | `oauth-apps-weekly` (header `7d_oi`) | The Fable meter, read from the usage answer's `limits[]` Fable row, else from `seven_day_oauth_apps` (§64). It is independent of `7d`, and it can read over 100%. |
| Claude | `<family>-weekly`, such as `opus-weekly` | The weekly limit of one other family, present only while Anthropic's page shows one. Opus and Sonnet have none and spend `5h` and `7d` (§24). |
| Codex | `primary`, `<model>/primary` | The week. Codex has no short window. |
| Codex | `reached` | The limit is reached. |
| Codex | `spend`, `spend/reached` | A usage-based seat's monthly spend cap (§42). |

Prefer each row's `normalized` block, which is the scheduler's own reading: `headroom`, `short_headroom`, `weekly_headroom`, `seconds_to_weekly_reset`, `fresh` (§13), and `weekly_unstarted` (§86).

### A missing window means unknown

A window that is absent means the daemon has no reading. It never means unspent, and it never means spent. A row with `"fresh": false` carries the last good reading past a failed fetch, and a row with `sweep_cut: true` was cut by the sweep's deadline (§18). Treat both as stale.

### Meters that mislead

- `ResetAfterSeconds: 0` on `5h` alone is normal. Nothing has been spent in that window. `5h` and `7d` both at zero means the account was never activated. Sign in on the provider's site and accept the terms.
- A new subscription inherits the account's running week. It can arrive with a day of week left and take new sessions first.
- A Claude account carries an email in `/_subrouter/accounts` only when its profile is named after one. The profile name is the identity. Codex accounts carry their email.

### New sessions go where budget is lost first

A new session goes to the account whose budget is lost first: when its week rolls, or when its saved reset expires (§146). Accounts whose weeks end in the same half of their last day share the new sessions by what each has left. An account takes `chats_per_account` sessions as a rule and up to `most_chats_per_account` when it has to be spent ([Settings](#settings)), fewer on a smaller plan. While enough five-hour windows are left to use up the week, it takes no more than its window carries until it refills (§175). A warm session stays. An API key, and a Codex seat that is billed by use, take a session only when no plan can. `sr status --why` prints the order and the reason for each account. An idle account with a full week is not kept for its last day: two days from its roll it takes its number of sessions already (§110).

### An unstarted week is started at once

A Codex weekly window starts on the account's first request, then counts down whether or not anyone spends. This happens at first and again after every weekly roll, so an idle account is unstarted once a week. Until its first request the account reads its whole week as left: the reset equals the window's length. Two things start such a week.

The daemon that holds the account starts it itself (§90). Within seconds of a reading that says one of its own Codex accounts has not started its week, it sends one tiny Codex turn on that account: "Reply with one word: ok", asked of the newest Sol model at low effort, with no tools. The turn goes to that account's own upstream, the way a turn pinned to the account goes, and never to another account, a peer or a fallback. It leaves no session and no transcript, and its answer is read and thrown away, never logged. The daemon marks the account as a new session would, so a new session that got there first leaves it nothing to send. It never sends for a peer's account: the peer sends for its own. It never sends for an account whose credential is dead or that the router would not serve, or for one under a capacity or rate-limit mark. If a newer reading still says unstarted once the mark has expired, it sends again: 10 minutes after the first send, then 20, 40 and so on, at most 6 hours apart. A failed send counts too.

The router also gives such an account the next new session ahead of every other account that can take one, on this daemon or on a peer (§86). Only machine policy, a worse selection tier, a capacity or rate-limit mark, the new-session test, and the machine-binding clauses rank above it. While a session runs on it, it ranks as an account that rolls in a week. After that session, or the daemon's own turn, the daemon sends no turn of its own for 10 minutes. A warm session never moves for this. Only a new session, or a cold session that ranks again anyway, goes there.

To see it:

- The account's `usage-status` row says `weekly_unstarted` in its `normalized` block, and once the daemon sent its turn `self_start`, with `sent_at` and `sends`, the number of tries in a row.
- The account's `usage-status` row has `"weekly_unstarted": true` in `normalized`. A quota pool's entry has it for that pool's own week, such as the Spark pool's. It is left out when false. Once the daemon sent its turn, `normalized` also has `"self_start": {"sent_at": ..., "sends": N}`: the last send, to the second in UTC, and how many it has sent in a row. It is left out before the first send, and again once a reading shows the clock running.
- `GET /_subrouter/pool.json` gives the row `"weekly_unstarted": true`, the state `pristine` and a PRISTINE fuse, and `self_start` as `usage-status` has it. Its `state_note` says, in words, whether the account's daemon sent its request and when, and that the next new session goes there. A peer's row says what the peer's daemon sent. Its `reason` is `its week has not started, and this session starts the clock` where that clause set its rank. The board at `/_subrouter/pool` shows `start sent HH:MM` beside the fuse.
- Each send logs `weekly window not started; the daemon sent one request to start its clock` at Info, or `weekly window not started; the daemon's request to start its clock failed` at Warn. Both carry `account`, `model`, `status` (0 when no answer came), `sends` (the count in a row), `duration_ms`, `priority_off_until` and `next_send_after`, and a failure carries `error`.
- After three sends without the week starting, `weekly window still not started after the daemon's requests` is logged once at Warn. When a reading shows the clock running after sends, `weekly window started after the daemon's request` is logged at Info with `sends`.
- Each session sent to start a week logs `weekly window not started; this new session starts its clock`, with `account`, `peer` for a peer's account, and `priority_off_until`. The `remote pool decision` line names the same clause in `clause`.

A peer's send changes no ranking here. Until the peer's reading turns, this daemon can still send that account one new session of its own.

Without `start_codex_weeks` in its `config.json` the daemon sends no such turn. Either way it still reads and publishes the fact, and a peer ranks on it by its own switch.

### A session moves when its main model changes

A warm session keeps its account, except when its main model changes (§114). The provider keeps a prompt cache per model, so a turn on a new model has no cache to lose. The daemon records each Claude session's main model: the pool (`claude-fable`, `claude-opus` or `claude-sonnet`) of its last main-thread turn, as the client asked for it. When a main-thread turn asks for another pool, the session's hold on a box ends and its local pin does not keep it. The turn is ranked across the local accounts and every box, on the new model's pool, as a cold session is. If the ranking picks the account the session was on, it stays.

A session that goes back to a model within an hour of its last answer on it goes back to the account that served that model, because its cache is still there. It is ranked only when that account can no longer take it.

- These never set the main model or move the session: a subagent's turn, a side request such as `count_tokens`, a turn placed elsewhere (an account pin, a box's targeted forward, a lease), the `X-Subrouter-No-Retry` canary, and Haiku. Claude Code sends small Haiku requests on the main thread for titles and summaries, and nothing but the model tells them from a turn.
- A session's first turn, and a session placed before §114, records the model and moves nothing.
- The model is kept in `sessions.json` (`main_model`), so a restart, a deploy and a handover keep it. A session that a box serves with no local pin gets a record that names no account.
- The laptop decides for the sessions it holds on a box. A box from before §114 serves the account the laptop targets.

To see it, `/_subrouter/sessions` carries `main_model` on each row, and each release logs `session released on main model change` (Info) with `from_model`, `to_model`, `from_account`, `from_peer`, `to_account` and `to_peer`. Each return to an earlier model logs `session went back to the account that served its model`. When it still pays a cache write is in [KNOWN-ISSUES](KNOWN-ISSUES.md#residual-gaps-114-leaves-open).

### Haiku on a spent week

Haiku, and any Claude model outside the Fable, Opus and Sonnet families, is the other pool (§130). It is ranked on the account's own windows, but a window the usage endpoint reads as 100% does not refuse it: Anthropic admits Haiku on a week it refuses Opus and Sonnet on. Such an account ranks last for Haiku. A rejection of a Haiku turn holds the account for Haiku until the reset the answer names; an Opus, Sonnet or Fable rejection does not. usage-status publishes it among the pools as `claudeother`.

### A subagent is placed on its own

In the owner's words, "yeah I would really like to have subagents placed separately!" A Claude Code subagent sends its session's id, but it has a conversation and a prompt cache of its own. The daemon serves it as a session of its own, named `<session id>:agent-<agent id>` (§115), whatever its model (§141). Its first turn is ranked as a new session's is, on its own model's pool, across this Mac's accounts and every peer's, so a session's fan-out spreads over the pool. Its later turns stay on the account that served it. The main thread's account, hold and row do not change.

- A fork rides with its session: it starts from the session's own prompt, which is cached on the session's account. So does every subagent of a session that has had no main-thread model turn since the deploy.
- A Haiku subagent is always placed on its own, and ranked on the other pool: the account's own windows, a full one read as all but spent (§130).
- A Fable subagent of an Opus session is served real Fable where Fable is left. §71's rewrite to Opus on the session's account now covers only a subagent that rides with its session.
- Each subagent placed on its own counts as a live session on its own account, for its number of sessions.
- Only the daemon the client talks to places a subagent on its own.

To see it, read `/_subrouter/sessions`: a subagent placed on its own has its own row, whose `session_id` is its key, with `parent_session_id` and `agent_id`. `sr status <session id>` names the main thread's account, and how many of the chat's subagents are there too. Each placement logs `claude subagent placed on its own` once, with `session`, `agent_id`, `agent_type`, `main_model`, `model`, `subagent_session`, `account` and, for a peer, `remote`.

### Other work leaves the week that Fable needs, as soon as Fable runs short

A Fable turn spends an account's Fable meter and its week. An Opus or Sonnet turn spends the week alone, and with it the Fable that then has no week left. While Fable is hardly used, that costs nothing, and such a turn sees the whole week. The daemon measures when that changes. In the owner's words, 2026-12-25: "Ideally subrouter will Just Work because it's looking at Fable quotas and once that starts being a rate-limiting factor all the fable preservation code kicks in!" No setting turns it on or off, and it goes by the provider's meter, not by the name of a Fable model.

Every 30 seconds each daemon compares what Fable spent in the last hour, or in the last six when that is more, with the Fable that is left on all accounts that its chats can reach, until each account's roll and with the saved resets. When half of what is left would be lost at that pace or more, Fable is not short (0%). When nothing would be lost, it is short in full (100%), and in between the share rises evenly. For a new Opus or Sonnet chat, as far as Fable is short:

- An account's room is what is left of its week less its unspent Fable, which is half a week when the meter is full (§118; the owner, asked whether Opus should stay off that share "whenever another account can take the turn": "1) yes"). An account with only that share left comes after every other one that can take the chat, and it still takes it when none can. No turn is refused for Fable.
- An account counts up to twice as early the more of its Fable is spent, so Opus goes first where no Fable is lost (§65). What is lost within a day still goes first.
- Nothing is kept in the last 24 hours before the roll, nor on an account that holds a week reset, which gives the Fable back.

A chat in use stays where it is. A Haiku turn sees the whole week, because a chat often begins with one. A Fable turn goes where Fable is lost first, as before.

`scarce` in `sr status --why --json` says by how much Fable is short.

### A Fable turn goes where Fable is left before it becomes Opus

When none of this Mac's accounts has Fable left, a Fable turn is ranked on the Fable pool across every box's accounts before it is rewritten to Opus (§116). A box account with Fable left serves it as Fable, and the session is held there. So does one that has its number of sessions, when no account is open. Only when no account on this Mac or a box has Fable left is the turn rewritten to Opus and ranked on the Opus pool. A session placed that way on a box stays there: its next Fable turns are sent to that account as Opus while no account has Fable left. §116 lists the whole order of stages, Bedrock and the API key included.

To see it, a `remote pool decision` line with the reason `local cannot serve; best eligible peer account` names the box account that took the turn. `substituting claude opus for exhausted fable pool` means no account had Fable left, on the Mac for a session of its own account, and on the box for one that lives there.

### A new session counts on its account from the moment it is placed

The owner approved this on 2026-11-29: "I say yes to burst fix". A new session counts as a live session on the account it is placed on from the moment the daemon chooses that account, not only once its request is under way (§117). So twenty new sessions that start at once, such as a fan-out of subagents, fill the first account to its number and no further, and the rest go to the next accounts in order.

- The daemon chooses one placement at a time. Each choice reads the live counts with every placement already made, and records its own before the next choice reads them.
- This Mac asks each box at that moment what it has. It counts its own placements that the box had not taken yet when it answered, and stops sending new sessions to an account they fill. The box judges each session it is told to take the same way on its own counts, so two Macs at once cannot fill a box account past its allowance either: the box refuses the extra ones `at_cap`, and each Mac places them again.
- A placement ends with its turn, also when the turn is refused or fails, or its client leaves. A turn that fails over to another account counts there. A warm session's turn is not a placement and counts as before, once its request is under way.

To see it, the `remote pool decision` line has `target_live_sessions`, the box account's live count as this Mac ranked it, and `target_placed`, how many of those are this Mac's own placements that the box had not counted. `boxes` says how long each box took to answer, and `waited` how long the turn waited. On the box, the `targeted placement` line's `live_sessions` and `allowed_sessions` are what the turn was judged on.

### Read the pool's burn

Burn says how fast the pool spends each weekly meter (§92.2). Each daemon keeps a history of its own accounts' meter readings, and from it each account's burn over the last hour, 6 hours and 24 hours: the rise in the meter's used fraction in that time, divided by that time's share of the week. 1.00 spends the budget exactly as fast as the week lasts, 2.00 twice as fast, and 0 not at all. A roll or a claim that gives budget back adds nothing. The meters are Claude's week, Claude's Fable meter and Codex's week. This is not `sr plot`'s burn pace, which divides what each week has spent so far by how much of it has passed: burn reads only the last hours, so a change in demand shows the same day.

The pool figure is the mean over the accounts on this daemon and on every peer, each account weighing the same. Read it with `curl -fsS http://127.0.0.1:31415/_subrouter/burn.json`.

- The trend compares the last 6 or 24 hours with the 6 or 24 hours before them. `up 0.20 on the 6 hours before` means the burn over the last 6 hours is 0.20 higher than over the 6 hours before.
- The share at the limit is how much of the accounts' time was spent at 99.5% used or more. A spent account cannot take more work, so it burns 0 however much is sent to it. A low burn with a high share at the limit means the pool is short, not idle.
- A figure needs readings over at least half its window: 30 minutes for the last hour, 3 hours for 6 hours and 12 hours for 24 hours. A trend needs 9 hours of history for 6 hours and 36 hours for 24 hours. Until then the figure is `null`, never 0.
- A peer that publishes no burn, a build from before §92 or one with the history off, is named as not counted. Its accounts are left out, not read as 0. So is a peer whose last answer is more than 15 minutes old.

burn.json also says, for each meter, whether the pool needs its saved resets (§94.1), in `need`, with the reason in words in `why`:

- Pressure is the burn of the accounts that are not at their limit: the burn divided by the share of account-time not at the limit. A burn of 0.84 with 30% at the limit is a pressure of 1.20. When every counted account was at its limit the whole window, the pressure is `all at the limit`.
- The answer is `yes` when the 24-hour pressure is 1.0 or more, or when the 6-hour pressure plus its trend (the change from the 6 hours before) is 1.1 or more. It is `no` otherwise. While the 24 hours have too little history, the 6-hour pressure alone decides at 1.0, then the 1-hour one. With no figure the answer is `not known yet`.
- Once `yes`, the answer stays `yes` until the pressure that decides it falls under 0.9 (§96). So a pressure that sits at 1.0 does not turn the answer on and off with each reading. A held answer has `held: true`. With no figure at all, a `yes` holds for up to 30 minutes and then reads `not known yet`. Each daemon keeps this memory for itself, in memory only, so a daemon that has just started answers from the figures alone. burn.json and the automatic decision on one daemon read the same answer.
- burn.json has it as `need` of each meter: `answer`, `window`, `pressure` per window (a number, `"all_at_limit"` or null), `trend`, `why`, and `held: true` on a held `yes`.
- Automatic resets read it. Outside a reset's expiry window, its last chance and its last hour (§142), an automatic claim needs `yes` on the meter the reset gives back (§94.2, [Automatic resets](#automatic-resets)).

What the figures cannot say. Each account weighs the same here, whatever its plan. `sr plot` weighs them by size. A pool figure is only as good as each daemon's history: a daemon that was down has a gap, and the rise across it is spread evenly. A meter that reads in whole percents makes the 1-hour figure move in steps of about 1.7.

The history is `usage-history.jsonl`, beside `token-usage.jsonl` and `sessions.json` in the folder of the daemon's `--sessions` file (by default the state folder: `~/.subrouter`, or what `SUBROUTER_STATE_DIR` names), kept for 35 days. It loads at start, so a restart or a deploy keeps the figures. Each `usage-status` row carries its account's figures as `burn`, outside `normalized`, and `GET /_subrouter/burn.json` gives the pool figure with each account's figures. Nothing ranks or routes on any of it.

### Read an account's tokenomics

Tokenomics says, for each account, how many tokens of each kind it spent over the last 24 hours or 7 days, what those tokens would cost at the provider's API list prices, and how far its meters rose meanwhile (§119). Put the dollars beside the rise to judge what the subscription buys: an account that spent $400 of list-price tokens for 10 points of its week cost $40 per 1% of the week.

```bash
sr status <account>         # both windows of one account
sr status <account> --json  # the same as JSON
sr stats                    # all accounts by the week
```

The token kinds:

- Cache reads are the prompt read back from the cache, the cheapest kind.
- Cache writes are the prompt written to the cache: 1-hour writes cost twice the input price and 5-minute writes 1.25 times. Routed main-thread Claude Code writes 1-hour entries (§21), and subagents write 5-minute ones. Unsplit writes came with no breakdown and are priced at the 1-hour rate.
- Uncached input is input that neither read nor wrote the cache. Output is the reply, reasoning included.

A rebuild is a turn that wrote more of the cache than it read: most of the prompt written again. Each is counted under its cause. `switch` (another account within the hour) and `substitution` (subrouter served Opus for the Fable asked for, or went back) are subrouter's doing. `first` (a new session, a subagent's first turn, or the first since the daemon started), `model` (the client asked for another model), `expired` (over an hour idle, or 5 minutes with only 5-minute writes) and `other` (the client changed its prompt's prefix, as a compaction does) are the client's. `untracked` is a turn with no session to judge.

What the figures cannot say:

- The prices are the API's, not what the subscription costs. Fast mode counts at twice its model's price, under `<model>:fast`. A model without a row in `internal/models/table.go` is named as unpriced. The higher prices of Haiku 5.5 above 100K prompt tokens and of OpenAI's models above 272K are not applied.
- Each daemon counts the turns its own accounts serve, and remembers only the threads it served. A warm session that subrouter moves to the other daemon reads `first` there, which counts subrouter's move as the client's. A turn the laptop rewrote to Opus before sending it to a box reads `substitution` on the box, because the forward carries the model the client asked for. The first rebuild of each thread after a restart reads `first`.
- A meter's rise needs its usage history: `covered` under 1 means part of the window had no readings. The rise sums every increase, and a claimed reset or a roll takes nothing off it, so over a window with claims it can pass 100 points. Only the few minutes across each claim or roll go uncounted.
- The block is computed at most once a minute, so `to` can be a minute old.

With `?detail=1`, each own row of `/_subrouter/usage-status` carries the block as `tokenomics`, keyed `24h` and `7d`, and `/_subrouter/peers/usage-status` asks each box for it. §119.2 lists every field. A daemon from before §119 publishes none, and neither does a box that is too slow just then, and the page says so. The counts come from `token-usage.jsonl` (30 days), whose rows carry `cache_write_5m_input_tokens`, `cache_write_1h_input_tokens`, `cache_rebuilds` and `cache_rebuild_write_tokens` since §119. Nothing ranks or routes on any of it.

### Read what the accounts gave

`sr stats` says what each account gave, what was used of it, what was lost and why, and what its tokens would have cost at the API. `sr stats <account>` lists the budgets of one, `--weeks N` looks back further than 12 weeks or less far, and `--json` gives every figure.

A budget is one full weekly meter. An account is given one when its week rolls, one when it uses a saved reset, and one when the provider resets it by surprise. A saved reset of Claude's Fable limit gives part of a week back, and counts as that part. Used is the highest reading of a budget. Lost is the rest, by what ended the budget: the week rolled, a surprise reset cut it off, or a saved reset was used early. A Codex week that has not begun is no budget, and counts as time that was never begun. The share of what the plans alone would have given divides what was used by one budget for each week that passed, so over 100% means that resets were turned into work. A surprise reset is one line for all the accounts that it reached within six hours, with how much of them was used by then: at 100% it came at the perfect time. What a week is worth is the API price of what was done with a budget over the share of it that was used, as the median of the budgets of which 40% or more was used, nine tenths of that by one model. A budget that comes to under a third of the median was used outside subrouter too, so it is left out and counted. What was lost as subrouter moved a chat is what it cost to write a cache again, or for Codex to send the input as new, over what reading it would have cost. A chat that moves from one machine to another counts there as a new one, and is not in this figure. A saved reset that was used outside subrouter counts as a surprise.

Each daemon keeps these figures for ever in `account-ledger.jsonl`, some 120 KB a year for each account, while the records that they come from are dropped after 30 and 35 days. It writes a day (UTC) an hour after its end, and a budget once its week would have rolled, since OpenAI's page has gone back to a week that it had left. Until then `sr stats` takes them from the records.

## Avoid the dangerous commands

These commands change state that every running client depends on, or spend something that does not come back. Run them only when you mean to.

| Command | What it does | Instead |
|---|---|---|
| `sr switch` without a name | Ends at a `Switch to (#):` prompt. A digit and Enter switch your active account. Bare `sr` did so until 2026-12-31, and a machine with an older build still does. | `sr status`. |
| `sr switch`, `sr g`, `sr gui`, `sr pick`, or the prompt's digit, on a Codex pool account | Exports that pool login into `~/.codex/auth.json`, which takes the record out of serving (§23). When `~/.codex` held another pool account's login, the switch first copies it into that account's record, unless that record's own login is newer, which takes that one out too. The switch prints a line for each record that stopped serving, the copied-over one even when the switch is then refused, unless this machine's daemon serves another account store or the CLI cannot tell (§136). | Leave pool accounts in the pool. Give a demoted one its own login with the `sr codex add <email>` its line names, or run `sr codex migrate-isolation` for several. |
| `sr setup` | Lists what the machine lacks and asks once. Then it installs the daemon, and writes its address into the config files of Claude Code and Codex when each has answered through it. Those files override `claude-route`. A client that is a `claude-route` shim on your `PATH` stays as it is. | `install-daemon` and `claude-route`. See [Fix 401s after `sr setup`](#fix-401s-after-sr-setup). |
| `sr storage`, `sr login`, `sr logout` | Rewrite `cloud.json` or the Codex config that clients read. | Run them in an isolated home first (below). |
| `subrouter serve` by hand | Starts a second daemon against the same store. | `deploy-laptop.sh`. |
| `sr daemon restart`, `sr daemon stop` | Restart or boot out the LaunchAgent outside `deploy-laptop.sh`'s lock, route checks, and rollback. On a supervised job, a restart also closes the port and the Claude socket. | `deploy-laptop.sh`, with `--restart-supervisor` when the supervisor itself must restart. |
| `sr cleanup --purge --yes` | Gives Claude Code and Codex their own way back, removes the daemon and deletes the whole state folder: every login, the settings and the records. Each account then needs a new browser login. | `sr cleanup --yes` keeps the folder. |
| `sr claude add <name>` | Stores a one-year setup token with no refresh token. A new name one character from an existing Claude account, the laptop's or a server's, asks `Did you mean "<existing>"? [Y/n]` first, and refuses without a terminal. A name that differs from a server's account only in letter case asks the same, after the line `"<name>" differs only in letter case from "<existing>", a Claude account on server <server>.` `--new` says the name is new and skips the question. | `sr claude addr <name>` for a browser login. |
| `sr claude reset`, `sr codex reset`, `sr reset <email>` | Spend a saved reset. | See [Saved resets](#saved-resets). |
| `codex login` or `codex logout` with `CODEX_HOME` set to a pool store | Replaces or ends that account's login chain. | `sr codex login` and `sr codex logout` run on your own `~/.codex`. |
| `install.sh`, npm, pipx | Replace `~/bin/subrouter` outside `deploy-laptop.sh`. The npm and PyPI `subrouter` packages install upstream's build. | `make build` and `deploy-laptop.sh`. |
| `cp` over `~/bin/subrouter` | Leaves a stale code signature. launchd then kills every start, and KeepAlive restarts it forever. | `deploy-laptop.sh`, which stages, signs, and renames. |
| `go test` on `./internal/proxy`, `./internal/agents/claude`, or `./cmd/subrouter` | Reaches the real Keychain. | `make docker-test`, or on a Mac `ops/bin/sr-local-ci <packages>`. |
| one Claude or Codex login on two daemons | Each refresh rotates the token. The other daemon's copy dies for good. | `sr claude move <name> <server>`. |

To try a command without touching the live pool, give it an isolated home. Unset every variable that points back at the real one:

```bash
go build -o /tmp/sr-try ./cmd/subrouter
t=$(mktemp -d)
env -u CODEX_HOME -u SUBROUTER_CLOUD_CONFIG SUBROUTER_STATE_DIR=$t/state HOME=$t CLAUDE_CONFIG_DIR=$t/claude /tmp/sr-try setup --plan --storage local
```

## Query the daemon

### Ask with `sr`

A hand-written query is how five untouched Codex accounts were once reported as spent. `sr` prints the daemon's own verdicts, and changes nothing with these:

| Command | Answer |
|---|---|
| `sr status <session id>`, `sr status --chat` | The account that serves the chat, the machine it is on, since when, why, and where the chat was before. With `--chat` it is the chat that runs the command. |
| `sr status --why` | Every account of this machine and the boxes in the router's order, with the sessions on it, the most it can pay for, and why it takes new chats or not (§146.2). |
| `sr status <account>` | One account: whether it takes new chats, its meters, its saved resets, the last decision on a claim, and its tokens. |
| `sr reset --list` | Every saved reset and when it ends, the first to end first. It uses none. |
| `sr plot`, `sr stats` | What is lost at the present pace, and what each account gave by the week. |

The three spellings of `sr status` take `--json`. The exit code is 0 for an answer, 3 when no daemon knows the chat or the account takes no new chats, and 1 when it could not be found out. No daemon knows a chat before its first model turn, or when its client does not route through subrouter.

Do not derive the session ID from transcript file names. The newest file under `~/.claude/projects` belongs to whichever session wrote last.

Another tool in `ops/bin`, `sr-triage`, explains, read-only, why `sr` does nothing.

To see whether the pool serves a turn, send one with the real Claude Code, and ask which account served it. `claude <account> -p ...` through the `claude-route` shim aims it at one account, on this Mac or on a box:

```bash
sid=$(uuidgen | tr '[:upper:]' '[:lower:]')
claude -p "Reply with one word: ready" --model haiku --session-id "$sid"
sr status "$sid"
```

The daemon's log says of a turn that a box served `serving from remote pool`, with `served_account`.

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

Each `proxy request` line names the `agent`, `session`, `account`, `path`, and `upstream`. A `remote pool decision` line says why a turn went to a peer, with `target_peer`, `target_account`, and `session_state`. A `weekly window not started; this new session starts its clock` line names each account a new session was sent to so that its week starts (§86), and a `weekly window not started; the daemon sent one request to start its clock` line each account the daemon sent its own turn to (§90). A `claude subagent placed on its own` line names where a subagent on another model than its session's went (§115); the lines about its turns name its own key, `<session id>:agent-<agent id>`, as `session`. A turn kept on its account logs that line at Debug. To see those, run `sr config set log_level debug`.

To see where the time to the first byte of a turn goes, run `sr-times`. It reads this machine's log of the last 24 hours and tells apart what subrouter waits for by its own choice, the way to a box and back, and the provider. `sr-times gate` shows one part by hour and by size. The figures are `took` in the lines `turn times`, of a turn that this machine served, and `serving from remote pool`, of one that a box served.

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
- `claude <account> ...` launches through subrouter, pinned to that account. A pin never falls back to your login. On this build, a pin to a Claude account on this Mac must name the account that `identity` in `config.json` names. A word the shim cannot honor launches nothing and exits 2, or 75 when the daemon is down.
- `codex local` and `codex <account>` do the same for Codex.
- `CLAUDE_ROUTE=off claude` and `CLAUDE_ROUTE=pool claude` override the mode for one launch. `CLAUDE_ROUTE=pool-only` and `CODEX_ROUTE=pool-only` are `pool` without the fallback to your own login: they exit 75 when there is no pool to use (§144).

A pool launch whose socket does not answer falls back to the daemon's TCP port, then to your own login. A Claude Code session that started in socket mode does not fall back if the socket dies later. It retries for minutes. Watch `claude_socket` in `/_subrouter/health`. A running daemon binds a deleted or dead socket path again within about 2 seconds (§77.1), so the session hangs only while the daemon itself is down.

A credential command (`claude auth`, `claude login`, `claude logout`, `claude setup-token`) bypasses the route, so a login lands in the store its environment names (§73). `claude-route status` warns when the shim's login-free store holds a login (`pool store:`).

A pool launch's token names no plan, so the shim names the one every pooled account has: pool and pool-tcp launches set `CLAUDE_CODE_SUBSCRIPTION_TYPE=max`, unless you set it yourself. With it, Claude Code runs its built-in web-fetch agent on Haiku, as it does for your own Max login. Without it, the agent ran on the session's own model (§100).

Your own login sends Claude Code's advisor tool with each request. The plan brings a pool session the same tool as a standby: it is in each request, but asked to call it, the model found no such tool. While the advisor is off, pool and pool-tcp launches therefore also set `CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1`, and their requests carry no advisor tool. To add it, run `claude-route advisor on`. New pool and pool-tcp launches then leave out `CLAUDE_CODE_DISABLE_ADVISOR_TOOL`, set `CLAUDE_CODE_ENABLE_EXPERIMENTAL_ADVISOR_TOOL=1` and pass `--settings '{"advisorModel":"opus"}'`. The `--settings` is needed: without it, a pool session gets at most the standby, which its model cannot call. Each request is then about 1,360 tokens larger, and each `advisor()` call has a second model read the conversation on the pool account. In one measured call, Opus read about 38,000 uncached tokens. A launch with its own `--settings` keeps that file, so it gets no advisor model unless its settings name one. `claude-route advisor off` turns it off. `claude-route status` shows the state on its `advisor:` line (§97, §100).

A pool session never fetches Claude Code's feature flags. It reads the copy saved in its config's `.claude.json`, which any other Claude Code process may have written. Some of those flags gate models: with a copy that was not your own login's answer, Claude Code said "Fable requires usage credits" and switched pool sessions to Opus. So before a pool or pool-tcp launch, the shim asks the daemon for the flags Anthropic serves the daemon's `identity`, the login that already answers a pool session's account calls. It then writes their values into that config (`$CLAUDE_CONFIG_DIR/.claude.json`, else `~/.claude.json`). It changes only the two saved flag maps and their two stamps, under Claude Code's own config lock, and leaves every other byte of the file as it was. It never makes up a value. If anything fails, it changes nothing, and the launch goes on. Each launch's line in `~/.claude-route/launch.log` says `flags=refreshed N flags`, `flags=fresh` (the shim saved the copy within the hour, so it did not ask), `flags=pending` (the answer was slow, and is saved for the next launch) or `flags=skipped (<why>)`, and `CLAUDE_ROUTE_DRYRUN=1 claude` shows what a launch would do. A launch waits 3 seconds at most for the answer (`CLAUDE_ROUTE_FLAGS_WAIT`), usually under one, and not at all on a fresh copy. `claude-route flags off` stops the refresh. `claude-route status` shows the switch on its `flags:` line. Its `flags now:` line says whether a launch would be served at this moment, and when the copy that pool sessions read was saved. A session that is already running is not refreshed, so restart it (§134, §147).

### Let one agent start another

`sr agent claude|codex -m MODEL -e EFFORT -f BRIEF.md` starts the other vendor's agent through the pool and prints one JSON object (§144). `sr agent help` has the options, `sr agent list` shows the last 20 runs, and each run's files are in `~/.subrouter/agents/<id>/` until 30 days after its last question. The shims must know `pool-only`, so run `claude-route install` once after you update from a build before §144. The sandboxes of Codex and Claude Code block the daemon, so an agent inside one gets exit code 4 and the line to add. For Codex, add `prefix_rule(pattern=["sr", "agent"], decision="allow")` to `~/.codex/rules/default.rules`. For Claude Code's Bash sandbox, add `"sr agent *"` to `sandbox.excludedCommands` and `"Bash(sr agent *)"` to `permissions.allow` in `~/.claude/settings.json`. Either line lets a sandboxed agent start one outside its sandbox, so only you can decide to add it. The agent must then type the command alone on its line, with no `<`, `|` or `&&`. A run may start one more, which can do no more than the run itself, and that one starts none.

`sr agent gemini` is the same for Google's `agy`, past the pool, on the login that `agy` has (§173) or on the one of several that is next (§177.2). It needs no shim. It looks at Google's limits before and after, and exit code 75 then means that they are used up. Exit code 4 means that somebody has to sign in (`agy login`, `sr google add <name>`), that Google has closed an account (`sr google resume`), or that a rule in `~/.gemini/config` allows more than `--access` says.

### Keep an account for pinned sessions only

An account with `pinned_only` is served by the daemon that holds it only for a session pinned to them by name (`claude <account>`, which sends `X-Subrouter-Account-ID`). Use it for an account that the pool must leave alone, such as one you measure. The owner set it up on 2026-11-23 for a meter test (§98).

For such an account, the daemon does these things:

- It places no new session there, by its ranking or by any fallback. It moves no session there when another account is spent, evicted or refused, and none overflows there.
- It moves a session that is already there without its pin, at that session's next turn.
- It publishes the verdict `eligible: false` with the `reason` `pin_only`, so no peer places a session there either.
- It claims none of the account's resets automatically (§93), never chooses the account for a reset (§95), and leaves the account out of the pool figures that need and the expiry windows read (§94, §96). The account's own `burn` stays on its row, and the usage history still records it. `sr claude reset` and `sr codex reset` still work.
- It sends the account no paid Messages probe and no tiny turn to start a Codex week (§90).
- Its sr auto-switch never makes the account the active Claude profile, which a bare `sr claude` launch would run on with no pin. It still reads the account's usage. `sr claude pick`, which you run by hand, does not read the verdict, so do not run it for such an account.
- It serves a pinned session as before. When the account is spent or refused, the pin gets the provider's answer, or §89's, and never moves to another account.

`sr status <account>` says that it is for pinned chats only. Its `pool.json` row carries `"pin_only": true`, with a state note that says the account takes pinned sessions only.

To set it, run `sr config set accounts.<account>.pinned_only true`, and it counts with the next worker. Set it before you add the account, so that no new session reaches the account in between. An account that the daemon does not hold yet is harmless. To undo it, `sr config unset accounts.<account>.pinned_only`.

`claude-route` still applies its own checks to a pin. It reads `pin_only` as a refused verdict. So it refuses the launch when the account can bill past its plan, or reports no extra-usage state, unless `CLAUDE_ROUTE_ALLOW_PAID=1` is set. Otherwise it launches with a note. On this build it also refuses a pin to a Claude account on this Mac other than `identity` (see [Use claude-route](#use-claude-route)).

### Fix 401s after `sr setup`

Until 2026-12-29 `sr setup` gave a new machine a `token`, and the daemon then refuses any request without it. The `claude-route` launches send a placeholder, so each one gets `401 unauthorized`. Setup also writes the daemon's address into each client's config file, which takes the route away from `claude-route`. `sr cleanup --yes` puts both files back as they were and removes the daemon, which `install-daemon` installs again. To keep the daemon, quit every Claude Code and Codex session, then:

1. Run `claude-route status`. If its `settings:` line reads `route keys in` and names `~/.claude/settings.json`, setup wrote the daemon's TCP address and the token into that file's `env`. Claude Code applies that `env` over the environment `claude-route` sets. Every launch then follows the file, and a route word such as `claude local` refuses with `can't be honoured` and exits 2. Remove `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`, and `ANTHROPIC_CUSTOM_HEADERS` from that `env`. Remove all three, because `claude-route` counts each one as a route.
2. If `~/.codex/config.toml` sets `openai_base_url` or `chatgpt_base_url`, setup pointed Codex at the daemon, and `codex local` still goes there. Remove those two keys and the two `experimental_realtime_*_base_url` keys.
3. Run `sr config unset token`. From then on callers on this Mac need none.

### Run Claude Code on a profile the daemon serves

`sr claude <name>` launches Claude Code on the pool, with the profile's folder and settings, and its chats begin on that account while it takes chats. To run it on the profile's own login, as `claude remote-control` on a server needs, set `CLAUDE_CONFIG_DIR` to the profile's directory (`sr claude env <name>` prints it). Claude Code then uses the profile's login directly, and both it and the daemon can refresh that login. They take turns: subrouter refreshes only under Claude Code's own refresh lock and reads the login again under it, so whichever comes second uses what the first wrote. A turn in flight when Claude Code refreshes can get one 401, and the turn after it uses the new login. When the provider refuses a refresh Claude Code sends, Claude Code clears the login, and `sr status` then says the profile has no access token and needs a new login (§129).

Stop that Claude Code before you move the profile ([Move accounts to the box](#move-accounts-to-the-box)).

### Point clients with sr setup instead

If you do not want the shims, run `sr setup`. Each client has to answer once through the daemon. Then setup writes the daemon's TCP address into `~/.claude/settings.json`, and the four Codex base-URL keys into `~/.codex/config.toml`. Claude Code over TCP does not get the first-party features of the socket. An open Claude Code goes over with its next message, and an open Codex when you start it again. `sr setup --plan` prints the list and changes nothing, `sr doctor` checks the result, and `sr cleanup` puts both files back.

## Deploy and roll back the laptop

[LAPTOP.md](LAPTOP.md) is the full runbook for the laptop scripts. This section covers the common tasks.

### Deploy a build

```bash
git pull
make build
ops/deploy/macos/deploy-laptop.sh bin/subrouter
```

On a supervised job, `sr update bin/subrouter` does it as well, on a box too, and `sr update previous` goes back ([Updates](../docs/upgrades.md#how-an-update-goes)).

The script installs the build where the job runs it, restarts the job or upgrades the supervised worker, and checks the routes. It ends with `DEPLOY OK`, or it restores this run's backup and exits 1. Exit 3 (`INCOMPLETE`) keeps the new build. It names Codex accounts that fail its credential-isolation check, with the fix. It also exits 3, with `claude socket not served`, when the plist names a Claude socket that neither build serves. It exits 3, with `claude socket not owned by the daemon`, when something other than the daemon holds that socket: a stand-in, or another process, or the supervisor let go of it on purpose (PATCHES §84). Its message says which, and what to do. `ops/deploy/macos/deploy-laptop.sh bin/subrouter --check` verifies the running daemon and changes nothing, and ends with `CHECK OK`, `CHECK FAILED` or `CHECK INCOMPLETE`.

Each run that changes the job continues in a detached process and logs to `~/.subrouter/transitions/<script>-<stamp>-<pid>.log`, with the exit code in `.rc`. Closing the terminal does not stop it.

### Change the daemon's environment

The [settings of a machine](#settings) are in `config.json`. What is left in the environment is where things are, such as `SUBROUTER_STATE_DIR`, and how the log is kept, such as `SUBROUTER_LOG_MAX_MB`. How you change it depends on whether the job runs under the supervisor. To tell which, run `launchctl print gui/$(id -u)/ai.manaflow.subrouter`. A supervised job's arguments start with `subrouter-supervisor supervise`.

- On a plain job, set or remove one variable per deploy:

  ```bash
  PLIST_SET_ENV=SUBROUTER_LOG_MAX_MB=128 ops/deploy/macos/deploy-laptop.sh bin/subrouter
  PLIST_DELETE_ENV=SUBROUTER_LOG_MAX_MB ops/deploy/macos/deploy-laptop.sh bin/subrouter
  ```

- On a supervised job, add the variable to `env` in `~/.subrouter/worker-config.json`, then deploy. The new worker starts with it, and nothing restarts:

  ```json
  {"args": ["serve", "..."], "env": {"SUBROUTER_LOG_MAX_MB": "128"}}
  ```

  Keep `args` as the file has it. A change to the plist itself needs `--restart-supervisor`, which closes the port until the new supervisor's first worker is ready.

Put settings in the environment, never as flags in the plist. A rolled-back binary that predates a flag exits on it, and launchd restarts it forever.

### Roll back

A deploy whose checks fail puts this run's backup back by itself. Each run also keeps the replaced binary as `~/bin/subrouter.bak-<stamp>`, the newest five by default (`KEEP_BACKUPS`). To return to one, deploy it:

```bash
ops/deploy/macos/deploy-laptop.sh ~/bin/subrouter.bak-<stamp>
```

A renewed login whose file could not be replaced, as on a full disk, waits beside it, where a build from before 2026-12-26 does not look. The scripts put it in place before they put an older build back. If you put one back by hand, run this first, on a box with its state folder and as root: `bash -c '. ops/deploy/macos/laptop-deploy-lib.sh; settle_logins ~/.subrouter'`.

Prefer a fix forward. An older binary can undo a one-way migration, and the script refuses a build from before Codex credential isolation once a migrated Codex record exists ([KNOWN-ISSUES.md](KNOWN-ISSUES.md)). `ops/deploy/macos/rollback-laptop-peer.sh` restores a `~/.subrouter/laptop-cutover-backup-*` directory, which only an earlier cutover made. On a new Mac there is none.

### Use supervised mode

Under `subrouter supervise`, a deploy starts a new worker while the supervisor keeps the port and the Claude socket open. A streaming reply finishes on the old worker, and new turns go to the new one (§69). A build that keeps dying makes way for the one before, and `sr status` says so ([Inside an update](../docs/design/updates.md#when-a-build-or-a-worker-fails)). The supervisor reads its plist, its flags, and `SUBROUTER_CLAUDE_SOCKET` only when it starts.

```bash
ops/deploy/macos/activate-laptop-supervisor.sh bin/subrouter --dry-run       # preview
ops/deploy/macos/activate-laptop-supervisor.sh bin/subrouter --wait-quiet 300
ops/deploy/macos/activate-laptop-supervisor.sh --rollback                    # back to a plain serve
curl -s --unix-socket ~/.subrouter/supervisor.sock http://supervisor/_subrouter/supervisor-status
```

The last line reads `supervisor-status`, which is a page on the supervisor's socket and no command. It gives the active worker's CDHash as `active_worker.executable_identity`, and the Claude socket's state as `claude_socket`. `serving` is the only word that means the supervisor serves the socket. `waiting` and `displaced` mean that another process has the socket's lock or its path, and the supervisor takes the path back as soon as it can (§77.1). `yielded` means that the supervisor let go of the socket on purpose, and `claude_socket_yield` gives the reason and the time until which it stays away. The reason is `operator` after `POST /_subrouter/claude-socket/yield?for=2m` on the control socket, which `POST /_subrouter/claude-socket/reclaim` ends early. The reason is `worker_exits` after the third failure of the active worker within 10 minutes. With nothing standing by on the socket's lock, the supervisor takes the socket back 5 seconds later and keeps it (§77.3). `worker_probe` shows the supervisor's check of its worker. `misses` counts the probes in a row that the active worker has not answered. After 3 the supervisor starts a new worker and retires the silent one, and `last_replacement` says when and why (§77.2).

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

[ops/deploy/lightsail/GUIDE.md](deploy/lightsail/GUIDE.md) creates the box, installs this fork on it, measures it, and moves it to a bigger or smaller plan. [ops/deploy/lightsail/README.md](deploy/lightsail/README.md) says how to deploy an upgrade. The box serves its private listener on its tailnet address, port 31415, and a TLS public listener on port 31416. The public listener shows the internet no admin route unless the box says so (`public_admin`).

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
| `import` | Add and remove accounts on the private listener, and nothing else. |
| `membership` | Spend the pool, and nothing else. |
| `admin` | Admin routes. On the public listener over the tailnet always, and from the internet only with `public_admin`. |

`subrouter token list` marks a token `RENEW` within 14 days of its expiry.

### Give the laptop a box

A box has one record on the laptop, in `config.json`. Turns go there and `sr` commands go there by it, both through the laptop's daemon.

1. On the box, print the certificate's pin. Pass the same `--sessions` path as the token commands, because `fingerprint` reads no setting from the environment. Bootstrap's output also shows the pin.

   ```bash
   sudo subrouter fingerprint --sessions <sessions-path>
   ```

2. On the box, mint a `peer` token for turns and an `admin` token for commands, as above. Put each into a file on the laptop. A token never goes on the command line (§121).
3. On the laptop, add the box:

   ```bash
   sr box add box --address https://203.0.113.10:31416 --pin <pin> --near 100.64.x.x --token-file ~/box.token --admin-token-file ~/box.admin
   ```

   It counts within two seconds, and nothing has to be restarted. `add` changes a box that is there already, and leaves what you do not name. With another address or pin it wants new tokens, or `--keep-tokens` when it is the same box. `sr box remove box` takes it out.
4. `sr box` shows the boxes. It asks each of them, over Tailscale and at its address, whether it takes a command there, and says which has no second way in. `sr status` prints the boxes' accounts, and `GET /_subrouter/peers/usage-status` shows `reachable` and `as_of` for each.

`near` is the box's Tailscale address. While this Mac is on the tailnet, turns and commands go there first, on the port of `--address` and with the same pin, and to the address when no connection is made. A command never goes out twice. The box takes a command over the tailnet from any named `admin` token, and from the internet only with `public_admin`: `sr config set public_admin true` there. A leaked `admin` token then opens every admin route from anywhere until you revoke it.

Take the pin only from bootstrap's output or from the box itself, never from the address. Another certificate there can be an impersonator, and then nothing is sent. Plain `http` goes only to this machine or a Tailscale address, and there no Claude login.

A new chat goes to a box only once the box has answered whether it takes the chat ([How several machines choose one account](../docs/design/offers.md)).

A client pinned to an account (`X-Subrouter-Account`) that this daemon does not have is sent to the peers, each in turn, until one holds it. A pin to a local account never leaves the laptop. When the peer that holds it refuses the connection, the pinned turn is held until it is back (§124).

### Give a client machine both boxes

A machine with no accounts of its own runs `subrouter relay` and nothing else of subrouter. Each session goes from there straight to the box that holds its account. The boxes decide which, as they do for every turn. When one is down, new sessions go on with the other. A session waits for its box while its prompt cache there lives, and then goes on with the other too ([A box that goes quiet](#a-box-that-goes-quiet)). A box that is only slow is waited for.

The relay keeps where each session lives in `~/.subrouter/relay-places.json` and beside it, so a restart moves none.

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

For this each box must have the other as a box over `https` with a pin and `--shares-clients`. A client that has no relay, or that reaches only one box, is served as before: that box passes its turns on.

### Move accounts to the box

The commands below need the `admin` token in the box's record ([Give the laptop a box](#give-the-laptop-a-box)).

Move Claude accounts one at a time. `sr claude move` uploads the login, waits for the box to confirm that it can use it, and only then removes the local copy. Any failure keeps the local profile. When the box already lists the name, the move first compares the two logins by their end dates and never puts a worse one over a better one (§162):

```bash
sr claude move <name> box
```

Stop every Claude Code running on the profile's own login before you move it, such as `claude remote-control` with `CLAUDE_CONFIG_DIR` set to the profile's directory. Claude Code does not know the moving mark below. After a move cut short, one left running refreshes the login here while the box refreshes it there, and after a finished move it loses its login (§129).

When the box's login is the newer one, nothing is sent. The message has both end dates and the two ways on: `sr claude remove <name>` drops the copy here, and `sr claude addr <name>` signs in anew. When the box's login has ended, the move goes on. A login that the provider has refused is sent nowhere, by a move or by a push. When the two cannot be compared, mostly because one has no end date, nothing is sent and the message says why. If you know that the login here is the better one, run `sr claude remove <name> --server box` and then the move again. `sr claude addr <name>` needs none of this.

A move cut short anywhere, killed or with its connection lost, leaves the local profile marked as moving to the box. A marked profile is neither served nor refreshed on the laptop, so the box is the only place its refresh token can rotate. An upload that certainly never left the laptop takes the mark off again. Run the same `sr claude move <name> box` again to finish a move: it compares the login here with the box's by their end dates. When the box holds this very login, renewed or not, it removes the local copy. When the box holds nothing of the name, or an older login, it sends the local copy. When it cannot tell, it changes nothing and says so. Then sign in again with `sr claude addr <name>`, which is safe whatever the box holds. `sr claude move <name> --cancel` takes the mark off instead, unless the box holds this login or that cannot be told; with the box gone for good, `--cancel --force` skips that check. Do not remove the box's copy to get out of a stuck move: it may be the only one that still works (§123, §161).

`sr claude push <name> box` sends a profile there too. It copies a setup token and moves a refresh-token profile, as `sr claude move` does. With no box named, both go to the only one. With two or more, they send nothing and print the command for each (§108).

A Claude login ends some weeks after its browser sign-in, however much it is used. From eight days before the earliest day it may end, `sr status` says so under the table, as `login ends between 2026-12-25 and 2026-12-28`, with the command to run (§159).

To sign a box's account in again, for example when its status says `re-auth with: sr claude addr <name>`, run that on the laptop. When exactly one box holds a Claude account of that name, the new login moves there as `sr claude move <name> <server>` would, and the laptop keeps no copy. A dead copy on the server counts. With two or more holders it sends nothing and prints the move to each. A server that does not answer within 15 seconds is named and not checked (§109). A login under a new name one character from an existing Claude account, the laptop's or a server's, asks `Did you mean "<existing>"? [Y/n]` before the browser opens, and refuses without a terminal; `--new` says the name is new (§136). A name that differs from a server's account only in letter case asks too, its first line `"<name>" differs only in letter case from "<existing>", a Claude account on server <server>.` A browser login with `--new` (`sr claude addr`, `sr claude login`, `sr claude add --oauth`) under a name a server holds exactly is refused before the browser opens: `--new: server <server> already has a Claude account named "<name>"; nothing was created. The same command without --new signs that account in again there.` With two or more such servers the line names them all and ends at `nothing was created.`

Keep the profile that `identity` in `config.json` names on the laptop. `sr claude move` does not check for it, and neither does `sr claude addr`: a login under that name moves to the one server that holds the name. With the socket on, moving it leaves `control_plane_identity` `missing` in `/_subrouter/health`. Every socket session's `/api/*` call then gets 503, and Claude Code withholds WebFetch. `claude-route status` shows which profile that is.

`SUBROUTER_CODEX_SERVER=box sr codex add <email>` signs a Codex account in directly on the box. It prints `✓ Added Codex account <email> (<plan>) to server box.`, or `✓ Signed in again as <email> (<plan>): server box has the new login.` for an account the box already holds, and that the new refresh token is stored on the box. The email pins who must sign in.

`sr claude remove <name> --server box` deletes only the box's Claude account of that name. `SUBROUTER_CODEX_SERVER=box sr codex remove <email>` deletes only a Codex account there, by its whole name, and prints `Removed Codex account <email> from server box.` A name the box holds only as a Claude account gets the `sr claude remove` command that removes it, and another provider's key gets the answer that `sr remove` does not remove it from a server. Both send a request that only a build with §136 accepts. A box on an older build refuses it, nothing is removed, and the command says the box runs an older build and to update it, so deploy the box before you remove from it with a new laptop build.

## Turns held through an outage

### A held turn

A long silence from the daemon can be a hold, not a hang (§58). When the upstream or a box cannot be reached and nothing has reached the client yet, the front inside the daemon waits and runs the turn again. The wait starts at 1 second, doubles to 30 seconds, and has jitter. It continues for up to 8 minutes from the request's arrival. Then the client gets the failure it would have got at once. When the connection to a box breaks during a turn, the front asks the box whether it has the turn. If the box doesn't have it, the turn goes out again. If the box may be running it, the client gets a 502 and sends it again. [The front](../docs/design/front.md) is one page about all of this.

The daemon holds failed lookups, refused or timed-out dials, connection resets, a token refresh with no answer, and an upstream 500, 502, 503, or 504. It also holds a turn whose only accounts pause after a rate limit, until the first of them may work again, if that is within a minute (`reason=admission_paused`), and one that nobody else takes while a reset is being used for its chat's account (`reason=reset_under_way`). A client that it does not hold is told that time in `Retry-After`. It answers at once on any other 429, a 529, a refusal by everybody, a drain, a 401, and anything after the first byte. It never holds a websocket turn (most Codex turns) or a request that another machine's front or daemon brought, since that one waits. Nothing runs while the Mac sleeps.

```bash
L=~/Library/Logs/subrouter.err.log
grep -h 'proxy hold' $L* | tail -20
grep -h 'proxy hold ended' $L* | grep -o 'outcome=[a-z_]*' | sort | uniq -c
grep -h 'proxy hold started' $L* | grep -o 'reason=[^ ]*' | sort | uniq -c
```

Each hold logs `proxy hold started` and `proxy hold ended`. The `outcome` is `answered`, `deadline` after 8 minutes, `client_gone`, `refused`, `failed` when the box may have run the turn, or `leaving` and `draining` during an update. At most 256 turns wait at once, and one more gets its failure at once.

The 503 for a spent pool tells an end client to wait at most 60 seconds in `Retry-After` (§78). A session that sleeps out a `Retry-After` then tries again each minute instead of sleeping for an hour. The body keeps the real wait, and a request a peer daemon forwarded gets the whole wait.

### A failed lookup

Each upstream dial remembers the public address it connected to. When a later lookup fails, the dial goes to that address if it is under a week old (§59). TLS still checks the certificate against the real host name. The log line is `dialing its last good address`.

While this machine reaches no provider, a chat on one of its own accounts waits. A new chat goes to a box.

### A box that goes quiet

A chat waits for its silent box while its prompt cache there lives: an hour after its last answer, or five minutes for a chat that asks for the five-minute cache. It waits across its agent's retries, also through an update of the daemon. Then it goes on at another box, and on the laptop only when every other box has no room or has been silent for 15 minutes. It stays there when its old box returns. The log line is `a chat went on at another box`, with `from`, `to`, `why` and `last_answer_ago`. A new chat never waits for a box that is silent.

A box that is silent for two minutes while this machine is online logs `a box does not answer` once. After 15 minutes `sr status` asks a person to look at it, and a turn that everybody else has refused no longer waits for it. A full admission queue holds a turn too, with `reason=admission_queue_full`.

### The stand-in, when the daemon itself is gone

None of the above helps when the supervisor is not running: a Claude Code session talks only to the daemon's socket. `subrouter standby` (§79.3) is a second process for that case. It waits on the lock of the Claude socket. When the supervisor lets go of the lock, the stand-in binds the same path, holds new requests for 30 seconds in case the daemon comes straight back, and after that sends turns to a box. It gives the path back when the supervisor asks for it and the daemon has answered ready 3 times in a row. `ops/deploy/macos/install-standby.sh` runs it as its own LaunchAgent, `ai.manaflow.subrouter-standby` (§79.5).

It needs the peers file, one `membership` token for each box in `~/.subrouter/standby-tokens/<box name>` (mode 0600, §79.2), and a supervisor that waits for the socket's lock: `claude_socket_waits_for_lock` in `supervisor-status`. Beside an older supervisor it stays disarmed and touches nothing.

Install it from the checkout. Mint one `membership` token on each box (see [Mint tokens on the box](#mint-tokens-on-the-box)) and give it to the stand-in through standard input, so it never shows on screen or in your shell's history:

```bash
pbpaste | bash ops/deploy/macos/install-standby.sh token <box name> --expires <its last day, YYYY-MM-DD>
bash ops/deploy/macos/install-standby.sh install bin/subrouter --dry-run   # what it would write and run
bash ops/deploy/macos/install-standby.sh install bin/subrouter
bash ops/deploy/macos/install-standby.sh status
bash ops/deploy/macos/install-standby.sh uninstall                       # turns it off; the tokens stay
```

`install` copies the build to `~/.subrouter/standby/subrouter-standby`, which no deploy of the daemon replaces, and loads the job with the daemon's own settings, read from the daemon's plist. First it asks the build, with `subrouter standby --check`, whether the stand-in would arm, and refuses with one line when it would not: the peers file is missing, no supervisor answers, or the supervisor lacks `claude_socket_waits_for_lock` and must be restarted on a newer build first. A box without a token is a warning. Run `install` again with a new build to upgrade; it refuses while the stand-in holds the socket, because the restart would cut every session it carries. It adds the job to the watchdog's list (§81), and `uninstall` takes it off. `status` shows the job, the copy's sha256, the state, each box's token word and last day (`renew_soon` in the last 7 days, `lapsed` after), the age of the saved `policy_limits` answer, and whether the watchdog watches the job. Its log is `~/Library/Logs/subrouter-standby.log`.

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
- `sr reset --list` lists every saved reset of this machine's accounts and the boxes', the first to end first, and uses none. `sr reset` alone now does the same, but an older `sr` spends a Codex credit on those words, on an account of its own choice. So type `--list`. An older `sr` then lists the Codex credits only.
- `sr reset <email>` redeems a Codex credit only for an account that is out of quota. `sr reset --best` does so for the one that a credit helps most, without asking, as upstream's bare `sr reset` does.

The pool board marks each kind of saved reset an account holds with its count and its soonest expiry: `W1 12/10` for a week reset, `F2 3/9` for Fable resets, `R3 12/14` for Codex credits, and `U1` for a kind the daemon does not know (§91). Its legend explains the marks.

Each `usage-status` row lists every reset the account holds in `resets`, one entry per kind and expiry date (§91). An entry gives the `kind` (`week`, `fable`, `codex_rate_limits`, or `unknown`), the `count`, `expires_at`, what a claim gives back, whether a claim restarts the seven days (`measured_no` for a week reset, measured on 2026-11-23, and for a Fable reset, measured on 2026-11-24; `assumed_yes` for a Codex credit), whether it needs the limit reached, and its `order`, the order the provider uses them in. `expiry` says where the date came from: `read`, `last_good`, `not_read`, or `none_given`. A Codex reading carries only a count, so the daemon that holds the account reads the dates from the credit list Codex.app reads. A date does not change, so it reads again only when the count is not what the last list explains, and else once a day. It keeps the list in `codex-credits.json`, so a restart asks nothing. A claim reads the list once more before it uses a credit. The daemon never reads for a count of 0 or for a peer's account, and reading redeems nothing. A failed read keeps the last good dates, shown as `last_good` with `expiry_age_seconds`, and is tried again after an hour. A kind the daemon does not know is listed as `unknown` with its `raw_type` and `manual_only: true`, and logs `saved reset of a kind this daemon does not know; shown, never claimed automatically` at Warn once an hour. `complimentary_reset` says beside it, of the reset that expires first, whether Anthropic lets it be used now (`usable_now`, absent when not known) and what stands in the way (`not_usable_why`, §160). Nothing ranks on the list. Automatic resets read it for the expiry window of each kind and date (§94.2), and for each account's next reset when they choose the accounts to run to their limit (§95.1).

Right after a claim the provider says it used, the daemon knows the account's saved resets without reading them: the block it last read, with the claimed reset counted as used (§102.1). Until a usage read of the account carries the block again, the row carries that block in `complimentary_reset`, builds `resets` from it, and says `resets_from_claim: true`. A reading then stands. A Codex redeem's own read after the consume, when it is answered, is that reading: a row read before the redeem (the snapshot the failover's redeem leaves in place) or built over a refused read carries its count, unmarked, and automatic decisions go by it. If it still lists the reset the claim used, the daemon logs `saved resets: the first reading after a claim still lists the reset the claim used; the reading stands` at Warn. No automatic claim goes by a block from a claim: a decision says `its saved resets were last known from the claim at <time>, not from a reading`. `not_read_since_claim` names each meter the claim gave back (`7d`, `oauth-apps-weekly`, `5h`, or a Codex week window) that no figure measured after the claim shows yet. The row shows such a meter as the claim left it, with nothing used and `from_claim` set, and never a figure from before the claim. New sessions go to the account as to any other with that much left, and the figures their replies carry replace it (§171.2). It is no reading, so it settles and decides no claim.

When the claim's own read after it did not read the block, the daemon reads the account again by itself (§102.2). The read was refused, failed on the network, or carried no block. The daemon never reads while the provider holds the account's usage reads off, since a read then can only extend the hold. It reads within one 10-second pass of the end of the hold-off. After a failure that names no deadline, it reads within 30 seconds, and then waits twice as long after each failure in a row, up to 10 minutes. It makes the read the sweep makes, so a sweep that reads the account at the same moment shares it. When the usage answer carries no block, it reads the block with Claude Code's own query, which the sweep's hourly fallback leaves to it in the meantime. A Codex redeem whose read failed gets the same. These reads stop at the first reading of the block by any path, when the daemon drains, and two hours after the claim. At two hours the daemon logs `saved resets: no reading of the account's saved resets in the two hours since the claim; the daemon stops reading it for the claim` at Warn. The first reading after a claim, whichever read takes it, logs `saved resets: the first reading after a claim was taken` at Info, with the account's label, `after_seconds` and `read_by`: `claim` (the claim's own read), `follow_up`, `sweep`, `fallback` or `claim_route`.

To see every saved reset in the pool, run `sr reset --list`. It prints a line for each account, kind and expiry, the first to end first, with the machine that has the account, for this machine's accounts and every box's. It uses none.

- `its expiry was not read`, or `?` in a mark, means the daemon has not read that account's credit list yet. It never means that the credit does not expire.
- `by an earlier reading`, or `*` after a date, is a date kept after a failed read of the credit list.
- `2 left` with no kind comes from a daemon from before 2026-11-23, which gives their number and no list.
- `can't be used` is a reset of an account that the provider calls ineligible, with the provider's reason.
- `of an unknown kind`, or `U`, is a kind that the daemon does not know. Nothing claims it automatically.
- `^` after the marks, or in the `Resets` column of `sr status`, means that the account's daemon knows its saved resets from the claim just made, not from a reading: the last block it read, with the reset the claim used counted as used (§102). `0^` is a claim that used the last one. No automatic claim goes by them, and the mark goes with the first reading.
- `measured_no` in `restarts_clock` was measured: one week reset, claimed by hand on 2026-11-23, kept the account's roll time. One Fable reset, claimed automatically on 2026-11-24, also kept the roll: it took the Fable meter from 100% used to 0 and the week from 97% to 47% (§103). `assumed_yes` (a Codex credit) is an assumption that no claim has settled yet.

Each entry of a kind the daemon knows, with a date still ahead, also carries `expiry_window` on the rows of the daemon that holds the account (§94.1): `opens_at`, `lead_seconds` and `why`. The window opens before the expiry by 1.5 times the time the pool needs, at its present demand on that meter, to spend what the holders of that kind and date still have left. It is never under 24 hours and never longer than the time left. When the demand is not known, the lead is 24 hours. The holders and the demand are this daemon's accounts and each peer's as its last usage body gave them. The daemon's background pass reads a peer again when that body is more than 5 minutes old. A peer's rows, through `/_subrouter/peers/usage-status`, carry the peer's own windows. Inside the window an automatic claim needs only demand at the limit.

pool.json carries each row's list in `resets` (`kind`, `count`, `expires_at`, `expiry`), with `resets_partial: true` for a daemon from before §91, and `resets_from_claim: true` while the list is known from a claim and not from a reading (§102). A daemon from before §102 sends no `resets_from_claim`, and every view reads its rows as before.

Each daemon records every claim it makes, by hand or by itself, in `usage-history.jsonl` beside its `sessions.json`, with each meter's used fraction and roll time from the last reading before the claim and the first reading after it (§92.1). A usage read the endpoint refuses with 429 but that carries Anthropic's own figures for a meter counts as that reading (§99). It logs the same as `reset claim recorded` at Info: `before` and `after` hold one group per meter. A claim that did not reset the account is marked `failed` and has no `after`. The same file holds the daemon's own meter readings for 35 days, at most 32 MiB.

### Automatic resets

The daemon that holds an account can claim the account's next saved reset by itself at the moment the account runs out, without moving the work that runs on it (§93), when the claim is worth making (§94.2). It also claims a reset that is about to expire, however much of the account is left (§142, below). Only that daemon decides for the account, never a peer. When an account runs out, it considers a claim at two moments: a real request meets the provider's usage-limit refusal on a meter a saved reset gives back (the week, or for Claude the Fable meter), or a reading says such a meter is at least 99.5% used while the next reset can be claimed now. With no warm session on the account, the pool has to ask for the reset (§157, below). It always takes the provider's next reset, and never one of a kind it does not know. There is no cap on claims and no list of excluded accounts.

`claim_resets` in `config.json` sets the mode:

- `false`, the default (shadow): the daemon decides and logs what it would claim, and claims nothing. Nothing waits, and every turn gets exactly what it would get without the rule.
- `true` (real): the daemon claims the reset itself, through the same code `sr claude reset` and `sr codex reset` use, and the account's turns wait for it on the same account.

The owner's condition stays on until the owner turns it off. While it is on, an automatic claim happens only when the account has under 1% left on the meter the next reset gives back: the week for a week reset or a Codex credit, the Fable meter for a Fable reset. That is known from the refusal on that meter, from a reading at most 5 minutes old, or from an older one that says the meter is spent, until it rolls: nobody reads such an account again before that, and the claim reads it live before it sends. An unread meter fails it. So a spent Fable meter with a week reset next is claimed only when the week is under 1% too. It has no switch: the daemon is changed when the owner says so.

A reset about to expire is claimed whatever is left (§142). An unused reset is lost when it expires. In the owner's words (2026-12-21), "If it's not automatically claimed, we 100% want to be claiming it right before expiration." So in the last hour before the account's next reset expires, the background pass claims it with no request and no session behind it. The owner's under-1% condition, §103's 24-hour gate and §94's rule do not hold it back. The claim must add at least 1% of the meter:

- A Claude week or Fable reset keeps the roll, so it adds the share of the meter that is used.
- A Codex credit restarts the window, so it adds the time to the roll as a share of the window, less the share that is left. With 84 of 168 hours to the roll and 20% left it adds 30%. An account on pace gains nothing and one behind it loses, so its credit is let go.
- When the meter rolls before the reset expires, the daemon waits for a reading after the roll, and then claims for what was spent since.

The claim reads the account live and judges this again before it sends. A provider may take 30 seconds over each page, and the claim takes that much longer. The log says so (`saved resets: a claim waits for a page of its provider`). In the last 20 minutes a Claude claim whose reading fails goes by the last answered one, up to 24 hours old, as a claim by hand does, and Anthropic's answer decides (§169). A page that answers without the resets, or calls them unavailable, counts as one that failed (§170.7). A reset that Anthropic gives only at a limit is tried all the same, since its refusal uses nothing. It holds back the next such try for 10 minutes and nothing else: a turn that meets the limit meanwhile has the reset used at once. A try that sends nothing, or that the provider answers with a definite no, is repeated after 10 minutes, so an hour holds six (§160.2, §170.1). A try that sent nothing does not hold off the first one in the last 20 minutes. After a claim whose answer got lost the next try asks the usage page (for Codex the list of credits) first: a reset that is gone was used, and one still listed ten minutes after the claim was not, so the same request goes out again. While no reading can be had nothing is sent (§170.4). Each daemon starts at most one such claim in a 10-second pass, so accounts that share an expiry are claimed one after another, and a slow or failed one holds up none of the others. Turns on an account that is not at its limit do not wait for the claim. Shadow mode logs these claims and `0` makes none. A pin-only account's reset stays yours to claim (§98).

For an account that runs out, the owner's condition comes first, and nothing below changes it: a claim the condition refuses is not made then. After it, the daemon claims only when the claim is worth making (§94.2). In the owner's words, "only reset if we are over burn rate, or the second derivative is taking it well over 1.0 to 1.1". The daemon reads the pool's need and pressure on the meter the reset is claimed on, as burn.json has them (§94.1), with each peer's figures from its last usage body, which the background pass keeps at most about 5 minutes old (§95.1), and then goes in this order:

1. The owner's 24-hour gate comes before the rest (§103). When the meter the reset gives back rolls in under 24 hours, it holds the claim back, unless the reset is in its last chance; the expiry window does not pass it. Otherwise the claim waits for the roll, which gives the meter back free, and the last hour before the expiry claims the reset (§142). In the owner's words (2026-11-24), "it shouldn't be firing automatically for anything with under 24 hours left". A roll that is not read claims nothing, inside the expiry window too. The account's week does not enter the gate: a Fable reset is claimed on an account out of Fable however little of its week is left, or with its week not read (§105). In the owner's words (2026-11-24), "it should not matter how much Opus is left. It's just: do we have a Fable reset, is Fable out, and is the week in a reasonable time?"
2. Inside the reset's expiry window, or in its last chance, it claims at any value. The window opens before the reset expires by 1.5 times the time the pool needs, at its present demand, to spend what the holders of that kind and date have left, and never less than 24 hours before. A reset that expires before the roll is always in its last chance. One that expires in the week after the roll is in its last chance when less is lost by using it before the roll, should the work stop at an hour that nobody knows. The daemon works that out by itself, from how many chats run on this machine and what they spend: with 4 chats, 18 hours before the roll and 19 after claims, and 20.5 before and 61.5 after waits. Such an account is burned down for its reset from the start, however little is left of its week, and its `usage-status` row says `reset_next`. With several of them and few chats, one is emptied after the other. An account whose reset expires before the roll takes the usual number of chats to its end as well, in the last two days before the expiry. When the window is open too, the reason names last chance: `its last chance: less is lost when its fresh week is spent before the week rolls at ... than after that, before the reset expires at ...`.
3. When nobody else in the pool has 1% of that meter left, the pool needs the reset now, whatever it burned until then, and the claim counts as worth all that the time to the roll allows. That is how somebody with one account gets his reset used. It takes a turn that has just met the limit, or a chat that needs the meter: for a week one that is not on Haiku alone, for Fable one on Fable. An account that was not read counts as one with room, and so does one whose meter rolls within five hours. One whose login is over, or that has met its limit since it was read, has none. One claim gives the pool a whole week, so accounts that run out together use one reset where step 4 does not say that the pool needs them: whoever comes while a claim is under way on another account waits for it, and is decided by what the pool has then. A turn that waited goes on to the account that got its week back, and the next reset is used only when the first gave nothing back. Otherwise, when the pool's burn on that meter is not known yet, it claims nothing.
4. When the pool does not need its saved resets on that meter, it holds the claim back: the rest of the pool can carry the work. The pool needs them when its 24-hour pressure is 1.0 or more, or when its 6-hour pressure plus the change from the 6 hours before is 1.1 or more. While the 24 hours have too little history, the 6-hour pressure decides at 1.0, then the 1-hour one. Once the pool needs them, it keeps needing them until that pressure falls under 0.9 (§96, [Read the pool's burn](#read-the-pools-burn)). Such a pool uses the resets of all accounts that ran out with chats on them at once, and none waits for another's claim.
5. When a claim would add less than a quarter of a week (0.25) before the roll, it holds the claim back. A week or Fable reset keeps the roll, so a claim adds what the account can spend again before it: its rate times the hours to the roll, over 168, at most 1. The rate is the account's own pressure, and never less than the pool's. A Codex credit restarts the seven days, so a claim adds the hours to the roll, over 168.
6. Otherwise it claims.

An account that ran out and has no warm session on it gets no request either, since no session is placed on an empty account. There the pool's need asks for the reset (§157). Step 2 then also needs the pool to need its resets, and such accounts are claimed one at a time. The next waits while another account that takes new sessions, here or on a peer, has the whole meter left, by a reading or because a claim gave it back and nobody has read it since (§171.2), and for 10 minutes after any other automatic claim of this daemon for that provider. It stops waiting for its turn 24 hours before its own roll, when only a last chance is still claimed. The last hour before the expiry claims whatever is left over. A pool that does not need its resets claims nothing on such an account before that hour, unless the reset is in its last chance before a roll that comes first.

Pressure, not burn. An account at its limit burns nothing, however much work is sent to it, so the pool's mean burn reads low exactly when the pool is short. Pressure is the burn of the accounts that can still spend: the burn divided by the share of account-time not at the limit. A burn of 0.84 with 30% of the time at the limit is a pressure of 1.20, and the pool needs its resets. The same pool read by its burn would not.

A held-back decision changes nothing: no line is logged, nothing is claimed, nothing waits, and the turn gets what it gets without automatic resets. The account is decided again at its next reading, at its next wall, and every 5 minutes while it is spent, so a rise in the pool's pressure or the opening of the expiry window is picked up without a restart. A reset of a kind whose `restarts_clock` is `unknown` is never claimed automatically. In real mode a Claude claim at a reading moment begins with a live read of the account.

Read the decisions in the log:

```bash
grep -h 'auto reset:' ~/Library/Logs/subrouter.err.log* | tail
```

- `auto reset: would claim the next saved reset` (Info, shadow mode) is what real mode would claim now, and its `reason` ends with why the claim is worth making: the expiry window, last chance, that it is about to expire, or the pool's pressure and what a claim adds. It names the `account`, the `kind` (`week`, `fable` or `codex_credit`), the `reset` it would spend and its `reset_expires_at`, `left` (what is left on the meter that reset gives back, or why that is not known), the `moment` (`wall`, `reading`, or `expiry` for a reset about to expire), the `reason`, and for a wall the `turn`: what the turn got instead, such as `moved to another account (<label>)`. There is at most one line per account and kind in 10 minutes, however many requests meet the limit. A decision the condition stops, or that is held back, logs nothing; `usage-status` keeps it.
- `auto reset: a saved reset is about to expire and is not claimed` (Warn) is a reset in its last hour that the daemon does not claim, and its `reason` says why (§160.1): Anthropic's block calls it not usable, another reset is offered next, the block or the login cannot be read, an earlier claim is not settled, the account is pin-only, or a claim would add nothing. It comes once for each reset and reason, and the row's `auto_reset` says the same. For a pin-only account, `sr claude reset <account>` claims it by hand before `reset_expires_at`. That command refuses what Anthropic's block refuses, too.
- `saved resets: a claim waits for a page of its provider` (Warn) names an `account` whose claim, by itself or by hand, has `waited` for 10 seconds, and the `reset` that it is about to use. `saved resets: the claim that waited for the page goes on` or `saved resets: the claim that waited for the page is given up, and nothing was sent`, with the `reason`, ends it. While every claim on the account is given up, the pair comes once an hour. `sr status <account>` says it too, after the last decision, for as long as a claim waits.
- In real mode, `auto reset: claiming the next saved reset` (Warn) starts a claim, a Claude claim logs `claude reset claim` as a manual one does, and `auto reset: claim finished` (Warn) ends it with `verdict` (`claimed`, `failed` or `may_have_landed`), `landed`, `back` and `sent`, and for a claim the provider used, `reading_after`: `back` (the usage read after it shows the meter back), `still_spent` (it shows the meter still spent) or `not_taken` (no reading could be taken: the usage endpoint refused it with 429, served only figures from before the claim, or carried none for the meter; the reason says which). A reason that starts `never twice:` means the account's last automatic claim is not settled: no second one follows within 10 minutes, nor, after one that may have landed, before a reading shows the meter back. The last hour is the exception (§170.4). A claim by hand that landed, or may have, counts as the last claim too.

See it without the log:

- `sr status <account>` shows the last decision on a claim for the account, with its reason.
- Each `usage-status` row of an account the daemon holds has `"auto_reset": {"mode": ..., "near_empty": ..., "worth": ..., "claiming": ..., "last": {...}}`. `mode` is `off`, `shadow` or `real`. `worth` is whether §94's rule decides. `claiming` is there while a claim runs. `last` is the last decision, with `at`, `verdict` (`would_claim`, `refused_by_condition`, `held_back`, `no_claim`, `claimed`, `failed` or `may_have_landed`), `moment`, `kind`, `reset`, `left`, `reason`, `turn` and `rule`. It is left out before the first decision, and the daemon forgets it at a restart. A `held_back` reason says why: `held back: the pool does not need its saved resets on the Claude week (the 24-hour pressure is 0.70, under 1.0, ...)`, `held back: the roll is 30h away, and a claim would add 0.21 of a week, under the floor of 0.25`, or `held back: the Fable meter rolls in 6h23m, under 24h, and gives itself back then; that near the roll only a reset's last chance is claimed`. A `no_claim` whose reason says `the pool's burn on the Claude week is not known yet` is a pool with too little history for any figure.
- `rule` is what §94's rule used, on a decision the rule made: `decided_by`, the step it stopped at (`expiry_window`, `last_chance`, `need`, `value`, §103's `roll_gate`, §157's `one_at_a_time`, or for no claim `unknown_clock` and `roll_unread`; a daemon built before §105 can also give `week_room`); `need` (`yes`, `no` or `unknown`); `pressure` and `window`, the pool's pressure over the window that decided need (null when need is unknown); `trend`, the 6-hour pressure trend; `value`, the share of a week a claim adds now; and `hours_to_roll`. `value` and `hours_to_roll` are null when the account's roll was not read. A decision with the rule off, one the owner's condition or another check of §93 stopped first, or one on a reset about to expire has no `rule`.
- `/_subrouter/health` has `"auto_reset": {"mode": "shadow", "near_empty": true, "worth": true}`.

What a client sees in real mode. A turn that waits gets nothing at all while the claim runs: no headers and no bytes. To Claude Code it is a slow answer, since it waits up to 600 s for an answer's headers (§58). A turn waits at most 3 minutes from the claim's start, and for Codex over a few seconds only while the provider is slow. One that waited for a claim on another account may then wait as long again for the claim on its own, so 6 minutes in all. When the provider says it used the reset, the turn is answered from the same account as an ordinary answer, and the session stays where it was, unless the usage read right after the claim still shows the meter spent. A usage read that cannot be taken, such as one the usage endpoint refuses with 429, does not stop it (§99); if the turn sent again meets the limit again, it is moved as below, and no second claim is made. When the claim fails, may have landed, or takes longer, or the read after it still shows the meter spent, the turn gets the answer it would get without §93: it is moved to another account, or gets the provider's refusal or the pool's 503. A turn a peer forwarded waits 10 seconds at most, since the peer soon takes a silent box for a dead one (§171.5). A Codex websocket turn, a pinned turn and a turn that has sent output never wait; the claim still runs, and they get today's answer.

To switch to real mode, which is the owner's call: run `sr config set claim_resets true`. Only automatic resets spend Codex credits. To go back, `sr config set claim_resets false`. The running daemon takes both within two seconds. A claim already sent stays spent. If a claim says `may_have_landed`, check the `1x reset` column in `sr status` before any claim by hand.

Before a claim at a reading moment, the daemon reads the account live: a Claude week or Codex week that rolled since the reading, so that it no longer reads at least 99.5% used, is not claimed on. At the wall the provider's refusal is the evidence, and nothing more is read. At either moment, just before it sends, the claim judges §103's gate again on the read it goes by and the time then: a roll that came under 24 hours since the decision sends nothing. A week that fell low does not hold a Fable claim (§105). Its reason reads `nothing was sent: §103 holds it on the reading before the claim: ...`, and its verdict `failed`.

When a claim's record has a reading before and after it, the daemon compares it with the kinds table. When the roll moved and the table says the kind keeps it, or the roll stayed and the table says the kind restarts it, or a meter the kind gives back did not fall, it logs `reset claim contradicts the kinds table; the table is unchanged` at Warn, with the `kind`, what the `table` says and what the `claim` showed. The table changes only in a new build.

## Troubleshoot

**A client gets `503 no accounts available`.** The daemon holds no account for the provider it picked. This is not a quota problem. An exhausted pool answers `no non-exhausted <provider> accounts available` instead. Run `sr status`. If it prints no section for the client's provider, add an account, or run `curl -fsS -X POST http://127.0.0.1:31415/_subrouter/reload-accounts` if you added one since the daemon last read the store. If that section is there, the daemon picked the other provider for the request. The daemon picks the provider from the agent type, and the default is Codex. A request is Claude when `X-Subrouter-Agent` says `claude`, or when the header is absent and the request has one of these:

- a `User-Agent` that contains `claude-cli` or `claude-code`;
- `X-Claude-Session-ID`, `X-Claude-Code-Session-Id`, or `Anthropic-Conversation-ID`;
- any `Anthropic-Version` or `Anthropic-Beta` header;
- the path `/v1/messages` or one under it, `/v1/complete`, or `/api/hello`.

**A hand-written request to `/v1/messages` gets `429 rate_limit_error` with `"message":"Error"`.** Anthropic refuses raw requests on subscription logins because they do not look like Claude Code. Test with a real client (`claude -p`) and check the pool with `sr status`.

**Claude Code reports `no non-exhausted claude accounts available`.** Run `sr status`. If an account shows headroom, it can still be refused after its 429 mark lapses, until a usage fetch for it succeeds. See "Left open by §44" in [KNOWN-ISSUES.md](KNOWN-ISSUES.md).

**After `sr setup`, launches get `401 unauthorized`, or `claude local` refuses with `can't be honoured`.** See [Fix 401s after `sr setup`](#fix-401s-after-sr-setup).

**A socket session lacks WebFetch, or `/api/*` calls get 503.** In socket mode, Claude Code's account calls need `identity`. Check `control_plane_identity` in `/_subrouter/health`. Its `state` must be `pinned`.

**A pinned launch, `claude <account>`, is refused before it starts.** On this build, a pin to a Claude account on this Mac must name the identity account. `claude-route status` shows which account that is.

**`sr help` does not name a command.** Its first page has the commands of every day. `sr help all` has each one, and `sr <command> --help` one with its options. `sr claude move` and `sr claude push` stand there once this Mac knows a box (`sr box add`).

**A script says launchd refused to answer, or `sr` fails on the Keychain or TLS in an old terminal.** The terminal outlived a logout (§47). Open a new Terminal.app window.

**A command answers `Did you mean: …` and does nothing.** A mistyped command gets the one command it was likely meant to be, and nothing runs (§136). If it is the command you meant, type it. Read it first: `sr go`, `sr gs` and `sr gh` suggest `sr g`, which switches your active account ([Avoid the dangerous commands](#avoid-the-dangerous-commands)). A word is near a command when it is the same word in another letter case, one edit from it, or two edits for a word of six letters or more, and a blank or one-letter word is near nothing. Only a command that `sr help all` shows on this machine is suggested, never another name for one. A word that is gone, such as `sr server`, names what there is now and exits 2. Not every mistyped word is caught:

- The first word after `sr`, `subrouter` or `cx`. A word near exactly one command gets `Did you mean`, and so does a verb without its provider, such as `sr move`. Any other unknown word gets the unknown-command answer and no suggestion. Nothing runs either way, except for a provider word before or after the verb, as in `sr codex list` for `sr list`: the first two words of such a spelling can be read in any letter case, so `sr Remove claude work` removes the Claude profile `work`, and `sr Pick codex` and `sr Codex List` run.
- A word after `sr claude`. A word near exactly one Claude verb, or a Claude verb in another letter case such as `sr claude LIST`, gets `Did you mean`, and nothing runs. The one exception is `add`, which is read in any case: `sr claude ADD` runs `sr claude add`. A word a profile answers to launches that profile, unless it is a verb in another case. Any other word gets the verbs that there are, and nothing starts. A name also counts when a box has the account. A task for Claude goes behind `-p`.
- A word after `sr codex`. Only a word typed right after `sr codex`, one edit from exactly one Codex account verb, is refused, with the `sr codex -- <word>` form that sends the word to Codex as a prompt, and so are the spellings in the next entry. `sr codex <email>` with no other word shows that account, as `sr <email>` does. Every other word goes to the real Codex CLI: a word it knows, such as `login` or `exec`, runs as its command, and any other word is its prompt.

`sr add <email>` answers `unknown provider "<email>"; a Codex account is added with 'sr codex add <email>'`.

**A Codex account command is refused and runs nothing.** Account words after `sr codex` are read in any letter case, so `sr codex List` is `sr codex list`. Three spellings are refused, and each answer says what to type instead (§136):

- A command that names both providers, such as `sr codex remove claude work`. The later word used to win. The answer names the command under each provider that has it. A provider word counts in the account slot only right after a verb and before an account, so `sr claude remove codex` removes the Claude profile named `codex`.
- An account command after Codex's own options, such as `sr codex -m o3 list`. The answer names `sr codex list`, and `sr codex -m o3 -- list`, which sends `list` to Codex as a prompt.
- A Claude verb with no Codex meaning, such as `sr codex move`. The answer lists every Codex account command, the isolation verbs too, and the `sr codex -- move` form.

**`sr claude addr` fails with `login finished but was saved outside this profile's credential store`.** A `claude` on your `PATH`, or `CLAUDE_SECURESTORAGE_CONFIG_DIR` in the environment, saved the login to another store (§73). The command removes a profile it created. Run `claude-route install` again to update the shims, then sign in again.

**`sr status` says `not a fresh reading` of all Claude accounts of a box.** Their rows carry `sweep_cut: true`. The box's usage sweep hit its deadline before it checked those accounts, and they are fine (§18). Wait for the next sweep.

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
| `~/.subrouter/claude.sock` | The daemon's Claude socket. |
| `~/.subrouter/control.sock` | How `sr` gives the daemon a command, whatever address it listens on. Root and the daemon's own user get in with no token. It takes no turns. On a box it is in the service's state folder, so `sudo sr status` works there. |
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
| `~/.config/subrouter/cloud.json` | Written by `sr login` and `sr storage`: the login to cmux.com, and where logins are kept. Most machines have none. |
| `~/Library/Logs/subrouter.err.log` | The daemon log, with rotated copies `.1` to `.3`. |
| `~/.subrouter/codex-credits.json` | The saved credits of each Codex account as last listed, with their dates (§91.1). Without it each list is read once more. |
| `~/.subrouter/usage-history.jsonl` | The daemon's own meter readings and reset claims, 35 days, at most 32 MiB (§92). |
| `~/.subrouter/account-ledger.jsonl` | What each account gave and what was done with it, a line for each budget and for each day and model. Kept for ever, and made from the two files beside it, which forget. `sr stats` reads it. |
| `~/.subrouter/session-burn.json` | What a running session was measured to spend on each account, kept for the next start (§156.2). Deleted, it is measured anew. |
| `~/.subrouter/token-usage.jsonl` | The daemon's own accounts' tokens per hour, model and client, with cache writes by lifetime and rebuilds by cause (§119), 30 days. |

### Routes

All are on `127.0.0.1:31415`, where they answer loopback with no token, and on `control.sock`: `curl --unix-socket ~/.subrouter/control.sock http://x/_subrouter/health`.

| Route | Answer |
|---|---|
| `GET /_subrouter/health` | Liveness, `claude_socket`, `control_plane_identity`, and the build. |
| `GET /_subrouter/ready` | 503 while draining, and for the first seconds of a worker, until it has asked once what its accounts have left, whatever they answer, and never for more than ten. |
| `GET /_subrouter/usage-status` | Each account's `windows` and `normalized` block, with `new_session`, and on this daemon's own accounts `burn` (§92.2). `?detail=1` adds `tokenomics` (§119). |
| `GET /_subrouter/sessions` | Each session's account, with `served_by` and, for a peer, `served_peer` and `served_account`. A subagent placed on its own has its own row, with `parent_session_id` and `agent_id` (§115). |
| `GET /_subrouter/chat/line?agent=claude&id=<id>` | What one chat shows under its prompt: its account and box, how that account stands, the one it was on before, and what waits for you. By what the daemon knows already. |
| `GET /_subrouter/accounts` | The pool: ID, provider, and auth mode. |
| `GET /_subrouter/pool.json` | The router's order, with `rank` and `reason`. `/_subrouter/pool` is the same as a page. |
| `GET /_subrouter/peers/usage-status` | Each peer's `usage-status` as the peer link last read it. `?detail=1` asks each peer for its `tokenomics` too. |
| `GET /_subrouter/peers/account-names` | The accounts this daemon's peers hold, as a list of `peer`, `provider` and `name`, for tab completion (§136). The names come from the usage body the peer link last read for each peer: a Claude account by its profile name, and a Codex browser login by its login email or label, never its stored key. It starts no read of a peer and reads no credential. Loopback only: a tailnet caller gets 403 even with the admin token, the public listener does not serve it, and any method but GET gets 405. |
| `POST /_subrouter/reload-accounts` | Re-reads the store. |
| `GET /_subrouter/drain-status` | Whether the daemon is draining. `sr drain`, `sr resume`, and `sr drain-status` use the drain socket. |
| `POST /_subrouter/claude-reset` | Claims a saved Claude reset. Use `sr claude reset` only, and only when asked. |
| `GET /_subrouter/account-ledger` | The ledger of the last 12 weeks, or `?weeks=N`, and the budgets that still run. `?boxes=1` adds that of each box. |
| `GET /_subrouter/metrics` | For Prometheus: requests and answers, and for each account its chats, turns, failovers, refusals for want of room and what is left of its week. It is what this worker has counted, so a new one begins at 0. |
| `GET /_subrouter/account-state` | How the router sees each account of Claude and Codex now: what is left, whether it takes a chat, until when it is held out. `?provider=claude`, and `?pool_model=claude-fable` for the limit of one model. |
| `GET /_subrouter/claude-credential-deaths` | Which Claude logins are over, and the history of that, the newest first. `?account=NAME`, `?limit=N`. |
| `GET /_subrouter/codex-capacity` | How often OpenAI had no room for a model over 15 minutes, an hour and a day, by region and by what became of the turn, and the last turns whose client saw it. |
| `GET /_subrouter/burn.json` | The pool's burn per meter over this daemon's and every peer's accounts, with the trend, the share at the limit, each account's figures (§92.2), and whether the pool needs its saved resets (`need`, §94.1). |

`DELETE /_subrouter/accounts` removes one account's credential, which cannot be undone. Unlike the routes above, it needs a credential even on loopback: the account-import token, the admin token, or a tailnet identity the daemon allows. Over `control.sock` it needs none. `confirm` must repeat the account. With `provider=codex` or `provider=claude` (§136), only that provider's store is touched, a Codex account must match its whole name, and `confirm` is `<provider>:<account>`. With `provider=codex`, a name that two records share answers 409 and names neither, because the import token may remove accounts but not list them, and a name with no Codex account answers 404 with JSON, `{"error":"account not found","held_as":[...]}`: `claude` for a Claude profile of exactly that name, or another provider's id for its key. The reply carries `removed_from` and, when it removed a Codex record, `codex_label`, the name views print for it. Without `provider`, both stores are tried and a Codex account is matched by any unique part of its email, as before §136. Use `sr codex remove` or `sr claude remove --server` rather than the route.

### Settings

A machine has its settings in one file, `config.json` in the state folder (mode 0600). A machine without one runs with the default of each.

Until December 2026 the settings stood in the environment and flags of the service, `worker-config.json`, `cloud.json`, `admission.json`, a peers file and `servers.json`. A machine without `config.json` gets one from them, once, from whoever comes first: the daemon at its start, an install, or a command that changes a setting. After that nothing there is read. The shared tokens become access tokens with a name and an end, and the servers of `servers.json` become boxes. What is left for you to do is named in the daemon's log, by the command, and for a week in `sr doctor`; `install-daemon --dry-run` names it beforehand. The old places stay as they are, so going back needs nothing but the build of before. [Each place and what becomes of it](../docs/upgrades.md#what-is-taken-over-by-itself).

`sr config` shows every setting, its value, and where it comes from. `sr config set <key> <value>` and `sr config unset <key>` change the file, and `sr box` its boxes. A setting whose key has an account in it is written `accounts.<name>.keep`.

| Key | Default | Effect |
|---|---|---|
| `listen` | `127.0.0.1:31415` | The private address. One that other machines reach needs an administrator's token first. |
| `public_listen`, `public_admin` | none, `false` | The address that the internet reaches, and whether named admin tokens are taken there. Over the tailnet they always are. |
| `token` | none | What this machine's own programs send the daemon. It opens nothing for a caller from elsewhere. It is read from a file: `sr config set token --from <file>`. |
| `tailscale_access` | nobody | `users` and `tags` whose Tailscale login is an administrator's credential. |
| `claude_socket`, `identity` | none | The Unix socket for Claude Code (§30), and the account that answers its account calls there. |
| `host_id` | none | The name under which this machine renews its Codex logins. Then a copy of the state folder on another machine renews none of them ([docs/production.md](../docs/production.md#who-renews-a-codex-login)). |
| `claim_resets` | `false` | Whether a saved reset is claimed, or only logged ([Automatic resets](#automatic-resets)). While it is not set, `--reset-credit-autospend spend` on the service's line turns it on for Codex's alone, and `sr status` says so. |
| `start_codex_weeks` | `false` | Whether the daemon starts a Codex week that has not begun (§90). |
| `spare_scarce_models` | `auto` | Whether chats on other models leave alone the week that a model with a limit of its own (Fable) still needs: `auto`, as far as it runs short, `on`, always, `off`, never. Fable becomes Opus when no account has any left, whatever this says. |
| `pay_when_plans_are_spent` | none | Whether a turn may cost money by use: Azure, Bedrock, the key for Fable, an API key of Anthropic or OpenAI. `on`, once no plan and no credit of any machine has room. `off`, never. Without a word a key serves only where no machine has a plan of its provider; beside a plan it is off, and `sr status` names what is set up and not used. Each machine decides about its own keys. `extra_usage` is `on`, and has a Claude account that is past its plan go on with the extra usage that its owner has at Anthropic. |
| `status_line` | none | Which chats of Claude Code get sr's line below the prompt and are remembered with their folder and process. Without a word those of `sr claude proxy`. `on`, each that `sr claude` starts too. `off`, none. |
| `codex_moves_at_capacity` | `on` | Whether a short Codex turn goes to another account while OpenAI has no room for its model. `off` has every turn wait on its own account. |
| `clients_choose_waits` | none | Whose word counts on how long a turn waits while a provider has no room (`sr codex --retry-max-wait`, `sr claude --retry-max-wait`, the header `X-Subrouter-Retry`). Without a word that of this machine's programs and of other daemons. `on`, everybody's. `off`, nobody's. |
| `codex_shared_daemon` | none | `off` has `sr codex` never start a chat on Codex's own background server. |
| `codex_chatgpt_auth` | none | `on` has `sr codex` show your own ChatGPT login to a server on this machine or on Tailscale, where the launch names its account and no token is asked. Codex then offers the models that only the plan of that account has. |
| `bedrock_hour_cache` | `on` | Whether what goes to Bedrock without a word on the time of its cache asks for an hour of it. |
| `claude_code_version`, `log_level` | the built-in one, `info` | The version named in calls about resets. `debug` for more lines. |
| `accounts.<name>` | | `keep`, a share of the week held back for you (§60). `pinned_only`, for pinned sessions only (§98). `last`, for new chats only when no other account has room. `turns`, its own `turns_per_account`. |
| `shared_servers`, `works_on` | none | Somebody else's servers where you have a tenant's key, each with `name`, `address` and `tenant_key`, and the one where `sr codex`, `sr claude` and the commands for accounts go instead of to this machine's daemon. `sr server add <name> --url <url> --tenant-key <key>` and `sr server use <name>` write them. |
| `boxes` | none | Each with `name`, `address`, `pin`, `token` for turns, `admin_token` for commands, and if wanted `near` (its Tailscale address), `shares_clients` (§153) and `ssh` (what ssh calls it, for `sr update --everywhere`, where that is not its name). One of the two tokens is enough for its half. |

The numbers that the daemon goes by, such as `chats_per_account`, `last_day` or `memory`, stand in a second table of `sr config`, each with its default, its bounds and what it does. That is `Numbers` in `internal/config/numbers.go`, and no other list of them exists. For example `sr config set chats_per_account 24`, or `sr config set last_day 36h`.

`most_chats_per_account` is how many chats live on an account at most, and `turns_per_account` how many answers it gives at once. All of those run right after a start, and the rest wait. After a refusal that names no limit, whoever the provider is, a quarter fewer run than ran then, and one more again each half minute. A Claude account whose week ends soon takes no more chats than `turns_per_account` either, though never fewer than `chats_per_account`: so for more than 64 raise both.

A change counts within two seconds and cuts nobody, and the log says it once. What a worker opens at its start waits for the next one, which is a deploy or the command that `sr config set` prints: `listen`, `public_listen`, `public_admin`, `token`, `tailscale_access`, `claude_socket`, `identity` and `claude_code_version`. On a supervised machine do not run `sr daemon restart` for it: that cuts every agent.

A new `token` is taken at once. Each one before it stays good on this machine until the next worker starts, and then the agents that run with it are refused. So to end a token that leaked, ask for a new worker with the command that `sr config set token` prints. Without a `token` in the file, a misspelt key included, every program on this machine gets turns at once with none.

To cut a box off, take its entry out of the file (`sr box remove <name>`) or blank its `token`. Nothing goes there from then on, and with a blank `token` `sr config set` and `sr box` write nothing until it has one again. That is the only way to take a machine off its boxes: `remote.key` is read no more, so a machine that lost its key uses the boxes of its file. A slip in its entry, such as a wrong pin, cuts nothing until the daemon starts again.

An unknown key or a bad value is named, by `sr status` and `sr config` too. In place of a bad value the last good one counts, for the running daemon and for the next. `sr config unset <key>` takes out a key that is no setting. `sr config set` and `sr box` then write nothing until it is corrected, since they would drop it. Behind another program that writes the file they wait ten seconds and say so. While the file cannot be read at all, or is gone, the running daemon goes on with what it read last, and a new worker starts on the last good copy (`config.last-good.json`). A change while it is gone begins with that copy, so to begin anew remove both. `sr status`, `sr doctor` and `settings` in the health body say so. Without a copy, a file that cannot be read stops the start. Until the supervisor reads the file itself, an address that the service opens is served beside the file's, and it opens the Claude socket that its own environment names.

Each caller from another machine has a named token of its own (`subrouter token mint`). There is no shared one. A web page on this machine, or an app that sends an `Origin`, needs one too, and so does whoever reaches the daemon here under a host name that it does not know.

Turns that wait for an answer may keep a third of `memory` in request bodies, or 1 GiB without it. Past that a turn gets a 503 with `X-Subrouter-Reason: request_memory_full` and `Retry-After: 5`, for which a front waits. `request_bodies` in the health body says how much is kept.

Beside them a box keeps the last long bodies for an hour, so that only what is new in a chat has to cross (`docs/design/front.md`): at most what the turns leave of that third, or 128 MiB without a `memory`. `for_later_bytes` there says how much. The front's log lines about a turn at a box have `bytes`, the turn's length, and `sent`, what crossed of it in all its tries. A service made before 2026-12-28 may have these bodies in the swap file. `sudo systemctl set-property subrouter.service MemorySwapMax=0` ends that, once for each box and without a restart.

The deploy scripts read `SUBROUTER_LABEL`, `SUBROUTER_PLIST`, `SUBROUTER_ADDR` (as `host:port`), and `SUBROUTER_CONTROL_SOCKET` to find the job, and default to the LaunchAgent above.

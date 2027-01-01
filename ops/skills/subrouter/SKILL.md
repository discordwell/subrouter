---
name: subrouter
description: This skill should be used when an agent inspects, debugs, or operates a subrouter install, for example "which account is serving this session", "why did the router pick that account", pool quota or exhaustion, a "503 no non-exhausted accounts" error, a turn that goes silent during a network outage, a saved usage-limit reset, adding a Claude or Codex account, or any use of `sr` or the `/_subrouter/*` routes. Read it before running `sr`, because `sr switch` without a name is interactive and switches accounts on a stray digit, and `sr status` shows only what the daemon knows.
---

# Subrouter

Subrouter is a local proxy that pools Claude (Pro and Max) and Codex (ChatGPT) subscription accounts behind one address, `127.0.0.1:31415` by default. It pins each conversation to one account, so the provider's prompt cache stays warm. This repository is a maintained fork of the MIT-licensed `manaflow-ai/subrouter`, and `ops/PATCHES.md` records every change against upstream by section number (§).

- On a Mac the daemon runs as the LaunchAgent `ai.manaflow.subrouter` and logs to `~/Library/Logs/subrouter.err.log`.
- An optional second daemon on a small Linux box is a peer. Each daemon can serve a turn on the other's accounts over Tailscale (§16, §31). On the box, read the log with `journalctl -u subrouter`, the system unit that `sr install-systemd` writes by default. On a box that `sr setup` installed, the unit is per-user, so use `journalctl --user -u subrouter`.
- The person who runs the install is the operator. Paths below are relative to the checkout root. To find the checkout from the installed link, run `git -C "$(readlink -f ~/.claude/skills/subrouter)" rev-parse --show-toplevel`.

## Get three things right

### 1. `sr status` and `sr plot` say what the daemon says

They print this machine's daemon's page of its accounts, and each box as the daemon's link to it last read it. The last lines of `sr status` are what only the person can do, each with the command first. Tell the person, and run none of them yourself. They ask no provider, sign in nowhere and work in any shell. With no daemon they say how to start it and exit 1. `sr status <account>` is the page of one account: its saved resets, its tokens by kind with their API list price, its cache rebuilds by cause and the rise of its meters. Its first lines say whether it takes new chats and why, and whether its saved reset can be used now. `sr status --why` says the first for every account, in the router's order. `sr status --chat` says which account serves the chat that runs it, since when, why, and where it was before; `sr status <chat id>` says it of another chat. The foot of `sr plot` says what is lost at the present pace and what an hour would save it. All take `--json`. Exit status 3 is the answer no: the account takes no new chats, or no daemon knows the chat. 2 is a wrong question, 1 is that it could not find out, and 4, of a reset, is that it was sent and its answer is lost.

`sr claude first <account>` and `sr codex first <account>` send the whole pool's new chats to that account first, until its week rolls or `--until` says. That changes where everybody's chats go, so put an account first only when the person asks for it. `--off` takes it back, and without a name the command lists what is on.

The `Status` cell is the router's own verdict, `normalized.new_session` on the row: a refusal in the verdict's words such as `below reserve` or `at cap 2/2`. A spent meter comes first (`week out`, `5h out, back 2h25m`, `Fable out`). In `sr status --json` a Claude or Codex account's `state` comes from the same function as the cell, and `protected` is the router's refusal. A Codex account that its daemon refuses to serve reads `not serving`, and in the JSON it has the state `error`, `serving` false and `not_serving_reason` (`personal-login`, `legacy`, or `shares-personal-login`). A daemon from before this leaves `serving` out. The `usable` count of the summary has every account that is not `cooked`, `temp` or `error`.

A new session goes to the account whose budget is lost first, when its week rolls or its saved reset expires (§146), as long as the account carries fewer sessions with a request in flight than `allowed_sessions` in its verdict: 16 as a rule, and up to 64 when it has to be spent (§156), and no more than its five-hour window carries until it refills, while enough windows are left to use up the week (§175). Of accounts whose weeks end in the same half of their last day, it goes to the one with the most left for each session. The verdict refuses it for a spent window, the 5h window under its 5% floor or burning too fast to last, a closed admission queue (`queue_closed`, §72), the owner's reserve (`keep` in `config.json`, lifted in the last 24 hours before the roll, §60) and a dead credential.

So an account at 8% that rolls tonight comes before every full one, except one whose weekly window has not started, which takes the next new session first (§86). Never report the table as the routing decision. The router's own order is `rank` and `reason` on `/_subrouter/pool.json`. Each account's verdict is `normalized.new_session` on `/_subrouter/usage-status`, with `eligible`, `reason`, `at_cap`, `live_sessions`, and `allowed_sessions`. `sr status --why` says it in words.

### 2. `sr switch` and bare `sr claude` are interactive

Bare `sr` is `sr status` and asks nothing. `sr switch` and `sr g` without a name print the same table and end at `Switch to (#):`, as bare `sr` did in builds from before 2026-12-31. A stray digit switches the active account. Escape, Ctrl-C, or Ctrl-D on an empty line dismisses the prompt. Use `sr status` or `sr status --json`, which never prompt, or read the JSON routes below.

Bare `sr claude` is a launcher. It starts an interactive Claude Code session through this machine's pool, and the daemon first when that is not running. Never run it. Read the profiles with `sr claude list`.

A Codex switch does more harm than a Claude one. The digit, `sr switch`, `sr use`, `sr g`, and `sr pick` each copy the pool account's credential chain into `~/.codex/auth.json`. The record then becomes `interactive-import` and stops serving. When `~/.codex` held another pool account's login, the switch first copies that login into the account's record, unless the record's own login is newer, and that one stops serving too. Since §136 the switch prints one line for each record it took out of serving, the copied-over one even when the switch is then refused, and each line names `sr codex add <email>`, a browser login that gives the pool its own login again (`sr codex migrate-isolation` does several). When this machine's daemon serves another account store, or the CLI cannot tell, it prints no such line, though the cost is the same. Never switch to a pool account.

### 3. Never run setup, login, and the like against the host

These commands rewrite the files that every local agent authenticates through (`~/.claude/settings.json`, `~/.codex/config.toml`, and `~/.config/subrouter/cloud.json`). If the daemon rejects the new token, every running Claude Code session fails with 401 at once, the agent's own session included.

- `sr setup`, `sr storage`, `sr login`, `sr logout`, and `subrouter serve`.
- `sr switch`, `sr use`, `sr g`, and `sr pick` on a Codex pool account (above).
- `codex login` or `codex logout` with `CODEX_HOME` pointing at a pool store. Either one kills that account's chain.
- `sr update`, or any script under `ops/deploy/` against the live machine, unless the operator asks for that deploy. `ops/LAPTOP.md` describes the laptop scripts.

To check a command's usage or plan, build the tree and run it with every store path moved. An exported store variable overrides `HOME`, so unset each one:

```bash
go build -o /tmp/sr-check/sr ./cmd/subrouter
env -u SUBROUTER_STATE_DIR -u SUBROUTER_CLOUD_CONFIG -u CODEX_HOME \
  HOME="$(mktemp -d)" CLAUDE_CONFIG_DIR="$(mktemp -d)" /tmp/sr-check/sr setup --plan
```

The binary must be named `sr` to take the `sr` grammar. The recipe moves the stores, not the LaunchAgent label `ai.manaflow.subrouter` or the live daemon's `127.0.0.1:31415`. A lifecycle verb from it, such as `sr daemon restart`, can boot out the live daemon. Use the recipe only for `--help`, `--plan`, and usage errors.

Prefer a Go test or `make docker-test` to running the CLI. Run tests of `./internal/proxy`, `./internal/agents/claude`, and `./cmd/subrouter` through `ops/bin/sr-local-ci <packages>`, never bare `go test`, because those packages reach the keychain.

`sr help` shows the commands of every day, `sr help all` each one, and `sr <command> --help` one with its options. `sr claude move` and `sr claude push` stand there once the machine knows a box (`sr box add`).

### A shell from an ended login session

If `launchctl managername` does not print `Aqua`, the shell belongs to a macOS login session that has ended. A shell from a tmux server, or from a terminal app's daemon, that started before the last logout is in this state. It has no Keychain, no TLS verification, and no launchd. In such a shell, read the daemon with `sr status` or `sr reset --list`, and run no writing verb and no deploy script. Ask the operator to open a new Terminal.app window (§47).

## Ask `sr`, then the JSON routes

```bash
sr status --chat           # which account serves this chat, on which machine, since when and why
sr status <chat id>        # the same of another chat; exit 3 when no daemon knows it
sr status --why            # every account in the router's order, and why it takes new chats or not
sr status <account>        # one account: its meters, saved resets, last decision on a claim, tokens; exit 3 when it takes no new chats
sr reset --list            # every saved reset of the pool, the first to end first; never without --list, see Saved resets
sr stats [<account>] [--weeks N] [--json]   # what each account gave, what was used and lost and why, and its tokens at API list prices, by the week
```

A daemon knows no chat before its first model turn, or when its client does not route through subrouter. Earlier hand-written queries for these questions returned plausible wrong answers instead of failing. Never derive the session id from transcript filenames, since the newest file belongs to whichever session wrote last: `CLAUDE_CODE_SESSION_ID` is in the environment.

`ops/bin/sr-triage`, which is read-only, explains why `sr` does nothing. `ops/README.md` lists every tool.

Loopback callers need no token. Routes are hyphenated, and a guessed route such as `/_subrouter/status` or `/_subrouter/usage` returns 404.

| Route | Answers |
|---|---|
| `/_subrouter/usage-status` | Each account's windows, its `normalized` capacity, and its new-session verdict (§13). This is the authoritative source. Provider `google` is the login of Google's own program, which is not in the pool and takes no turn (§177). |
| `/_subrouter/sessions` | Each `session_id` with its `account_id` and `served_by`, plus `served_peer` and `served_account` for a session that a peer serves (§49). A subagent placed on its own has its own row, with `parent_session_id` and `agent_id` (§115). |
| `/_subrouter/pool.json` | The router's own ranking, as `rank` and `reason`. |
| `/_subrouter/peers/usage-status` | Each peer's usage-status as this daemon's peer link last read it, with `reachable` and `as_of`. Loopback only (§32). |
| `/_subrouter/peers/account-names` | The `peer`, `provider` and `name` of each Claude account and Codex browser login the peers hold, from those same last reads. It starts no read of a peer. Loopback only, for tab completion (§136). |
| `/_subrouter/burn.json` | The pool's burn per meter, over this daemon's and every peer's accounts (§92.2). |
| `/_subrouter/accounts` | The account registry. |
| `/_subrouter/health`, `/_subrouter/ready` | Liveness, and readiness to serve. |

### Explain why the router picked an account

- `sr status --why` prints the accounts in the order in which new sessions take them, each with its reason and with its sessions beside the most it can pay for (§146.2).
- In the last day before an account's weekly roll, the daemon lifts the account's reserve, and the account is spent to its wall (§60).
- An account whose weekly window has not started reads its whole week as left, and takes the next new session ahead of the others (§86). A warm session never moves for this. The daemon also starts such a week itself: it sends one tiny Codex turn on its own account, and again while a newer reading still says unstarted (§90). The account's `usage-status` row says `weekly_unstarted`, and `self_start` with `sent_at` and `sends`.
- A warm session moves only on a forced switch, such as a spent window, a dead credential, or a peer that refuses or is down (§20). A session idle past 70 minutes is cold and ranks again across the local accounts and every peer (§31).
- A Claude session whose main-thread turn asks for another pool model than its main model (`main_model` in `/_subrouter/sessions`, the pool of its last main-thread turn) is ranked as a cold session on that turn: its hold on a box ends and its pin does not keep it, and it stays only if the ranking picks its account again (§114). Back on a model that it ran within the hour, it goes back to the account that served that model, and logs `session went back to the account that served its model`. A subagent's turn, a side request, a targeted forward, a lease, the no-retry canary and a Haiku turn never set the main model or move the session. A session's first turn, and one placed before §114, only records it. Each release logs `session released on main model change` with `from_model`, `to_model`, `from_account`, `from_peer`, `to_account` and `to_peer`.
- A subagent is a session of its own, `<session id>:agent-<agent id>`, whatever its model (§115, §141; the owner: "yeah I would really like to have subagents placed separately!"). Its first turn ranks as a new session on its own pool, and its later turns stay where it went. A fork and a subagent of a session with no main-thread model turn since the deploy ride with the session, and only those still get §71's Fable-to-Opus rewrite. A Haiku subagent is always placed on its own. Each placement logs `claude subagent placed on its own` with `session`, `agent_id`, `main_model`, `model`, `account` and `remote`. `sr status <chat id>` names the main thread's account, and how many of the chat's subagents are there too.
- As far as Fable runs short in the pool, a new Opus or Sonnet chat goes first to accounts whose Fable is spent (§65) and leaves the share of a week that unspent Fable needs to Fable, whenever another account can take it (§118). It is measured, by the spending of the last hours against what is left until the rolls, and nothing turns it on. While Fable is hardly used it changes nothing. `scarce` in `sr status --why --json` says by how much Fable is short.
- A Fable turn that no local account can take as Fable is placed on what every peer offers for Fable before it is rewritten to Opus (§116). `substituting claude opus for exhausted fable pool` means no account on this daemon or a peer had Fable left. A session placed that way stays on its account, a peer's too, as Opus while that holds, and goes back to Fable once an account has some.
- A new session counts as live on the account it is placed on from the moment it is chosen, not once its request is under way (§117; the owner: "I say yes to burst fix"). Choices are made one at a time, each on the counts with every placement already made, so a burst of new sessions, such as a parallel fan-out of subagents, fills the first account to its `allowed_sessions` and the rest go to the next accounts in order. A daemon asks each peer at that moment what it offers, counts its own placements that the peer had not taken yet on top, and stops targeting an account they fill. The `remote pool decision` line's `target_live_sessions` is the count it ranked on and `target_placed` how many of those are its own placements. A peer judges each targeted turn on its own counts the same way and refuses one past the allowance with `at_cap`. A warm session's turn is not a placement.
- The `remote pool decision` log line names `target_peer`, `target_account`, `session_state`, `clause`, and `runner_up`. A warm session that stays on its local account logs it at Debug, so `sr config set log_level debug` shows those lines (§39).

## Read the meters per provider

Window names differ by provider. No single window name means the week for every provider.

| Provider | Windows |
|---|---|
| Claude | `5h`, `7d`, and `oauth-apps-weekly` (the Fable meter, from the usage answer's Fable row, else `seven_day_oauth_apps`; §64). Any other family has a window `<family>-weekly`, opus-weekly for one, only while Anthropic's page shows a weekly limit for it (§24). |
| Codex | `primary`, `secondary`, `<model>/primary`, and `reached`. On a plan with a 5h window `primary` is that window and `secondary` is the week. On the others `primary` is the week, or a free plan's month. Go by `LimitWindowSeconds`, never by the name. |
| Codex, usage-based seat (`rate_limit: null`) | `spend` and `spend/reached`, the monthly workspace spend cap (§42). |

- A missing window is unknown, never empty. A lookup of `7d` on a Codex row returns nothing, which reads as "no headroom" and blanks the whole Codex pool. Read each row's `normalized` block (`headroom`, `short_headroom`, `weekly_headroom`, `seconds_to_weekly_reset`, `fresh`) first, and fall back to `windows` (§13).
- Most Claude Max accounts have returned no `five_hour` bucket since about 2026-10-31. No `5h` on a measured Claude row means not applicable, not unmeasured (§62).
- Opus and Sonnet have no meter of their own. Both spend the account's `7d` budget (§24).
- A spent Fable meter refuses Fable turns while `5h` and `7d` look healthy, and it can read above 100%. `sr status` says `Fable out` of such an account.
- A row with `auth_checked` false or `sweep_cut` true is unmeasured, not a dead login. When every Claude row from a peer reads `context canceled` or has a dead login at once, the sweep was cut, and the accounts are not dead (§18). Confirm with `/_subrouter/pool.json` or `curl -m 90` on `/_subrouter/usage-status`. Never `POST` to `/_subrouter/account-status`, because a POST forces a credential refresh.

## A silent turn may be a held turn (§58)

The daemon holds a turn whose upstream or box it cannot reach, instead of failing it. Causes are a DNS failure, a refused or timed-out dial, a token refresh with no answer, and an upstream 500, 502, 503, or 504. The client sees nothing while the daemon runs the whole turn again with backoff (1 s doubling to 30 s, jittered) for up to 8 minutes. Then the client gets the error it would have got at once.

The daemon holds a turn while its only accounts pause after a rate limit, for a minute at most, and logs the reason `admission_paused`. It never holds another 429, a 529, a 401, a refusal by everybody, or anything after the first byte. It also never holds websocket turns, turns that another machine's front or daemon brought, or `X-Subrouter-No-Retry` canaries. A laptop that is asleep holds nothing.

So a long silence during an outage is a hold, not a hang. Do not kill the client or restart the daemon. Each hold logs one start line and one end line:

```bash
grep -h 'proxy hold' ~/Library/Logs/subrouter.err.log* | tail
```

The `proxy hold started` line carries the `reason`, and the `proxy hold ended` line carries the `outcome` and how long the turn was `held`.

- Before a hold, a failed lookup dials the host's last good public address and logs `upstream lookup failed; dialing its last good address` (§59).
- A chat on a box that cannot be reached waits for its account across the client's retries, for an hour after its last answer, or for five minutes if it asks for the five-minute cache. Then it goes on at another box, or last on this machine, and logs `a chat went on at another box`. It does not return.
- When the connection to a box breaks during a turn, the front asks the box whether it has the turn. If the box may be running it, the client gets a 502 that reads `the box failed during this turn`, and sends it again.
- The 503 of a spent pool tells a session to wait at most 60 s in `Retry-After`, so a session that sleeps out a Retry-After tries again each minute. The spent pool's body keeps the real wait in `(retry after <N>s)`, and a peer daemon gets the whole wait in the header.
- None of this has a setting.

## Saved resets: never claim one

`sr reset --list` lists every saved reset of the pool with its account, machine and end, the first to end first, and uses none. Always type `--list`: on an older `sr` the bare `sr reset` spends one, unasked, on an account of its own choice. With `--list` that `sr` names Codex's only, and `sr status` has the count of every account. `sr status <account>` says whether the account's reset can be used now, and the daemon's last decision on a claim with its reason. In the `Resets` column of `sr status` a blank is none, `?` or `unknown` is not read and never "none", `2 Fable 3/9` is two that clear only the Fable limit, `1 left !elig` is one that Anthropic calls ineligible, and `^` is what is known from the claim just made and not read since (§102). The `resets` list on a `usage-status` row has each kind (`week`, `fable`, `codex_rate_limits`, `unknown`) with its count and `expires_at`. An `expiry` of `not_read` is no "never expires".

The daemon that holds an account can claim its next reset by itself (§93). `claim_resets` in `config.json` turns that on. Without it the daemon claims nothing and logs `auto reset: would claim the next saved reset`. These rules are the owner's, and neither they nor the setting are yours to change:

- A claim needs under 1% left on the meter that the reset gives back, read at most 5 minutes ago.
- None is made while that meter rolls in under 24 hours, unless the reset would be lost by waiting (§103).
- The pool must need it: the accounts that can still spend run through their week too fast to last. And it must add a quarter of a week, unless the reset ends soon (§94.2, §96).
- In its last hour a reset is claimed with no demand, if that adds at least 1% (§142; the owner, 2026-12-21: "we 100% want to be claiming it right before expiration").

A turn at its limit waits for the claim on the same account, with no headers until it answers, for at most 3 minutes for Claude and 1 for Codex. The log says `auto reset: claiming the next saved reset` and then `auto reset: claim finished` with a `verdict` of `claimed`, `failed` or `may_have_landed`. A claim that was sent stays spent.

- Never claim a reset unless the operator asks for that account. `sr claude reset <name|email>`, `sr codex reset <name|email>`, and `sr reset` with an email, `--all` or `--gto` each spend a credit that does not come back. `sr codex reset` spends one even on an account below its limit (§46.8).
- Never send a request to `/_subrouter/claude-reset` or `/_subrouter/rate-limit-reset` directly.
- Never show or suggest `--dry-run` to the operator. It is a hidden testing flag (§46.11).
- Name the account by its exact profile name or email. A near miss gets `did you mean ...? nothing was sent`.
- The command asks y/N only when the week has more than 10% left, rolls within a day, or is unread. Without a terminal it refuses, and `--yes` answers. Pass `--yes` only after the operator answers yes to that question.
- The command prints one line. If it says `not known whether the ... was used`, the same command again finds out, and uses that same reset or none (§170.5). If it says `may have landed`, the answer of the daemon itself got lost: check the `Resets` column in `sr status` before any retry. If it says `the account is not as you saw it`, nothing was used, and only the operator decides whether to ask again (§170.6).
- The daemon that makes a claim records it in `usage-history.jsonl`, with each meter's used fraction and roll time before and after, and logs `reset claim recorded` (§92.1). `sr reset` has the daemon redeem too, so its redeems are recorded as well.

## Read the pool's burn (§92.2)

`curl -fsS http://127.0.0.1:31415/_subrouter/burn.json` gives, per meter (Claude week, Claude Fable, Codex week), the pool's burn over the last hour, 6 hours and 24 hours, and the share of account-time at the limit.

- 1.00 spends the week's budget exactly as fast as it lasts, 2.00 twice as fast, 0 not at all. Each account weighs the same.
- A low burn with a high share at the limit means spent accounts, not an idle pool: an account at its limit burns 0. `need` says whether the pool needs its saved resets, and goes by the accounts that can still spend.
- `null` is not 0: a figure needs readings over half its window. A peer that is not counted has given none for 15 minutes, and its accounts are left out.
- Nothing ranks or routes on the figures.

## Read an account's tokenomics (§119)

`sr status <account>` shows the tokens that one account spent over the last 24 hours and 7 days by kind: cache reads, 1-hour and 5-minute cache writes, writes that came with no breakdown, other input and output. Beside them it gives what they would cost at the provider's API list prices, the rebuilds (turns that wrote more of the cache than they read) by cause with their write tokens, and the rise of its meters in points. `switch` (another account within the hour) and `substitution` (Opus served for the Fable asked for, or back) are subrouter's doing. `first`, `model`, `expired` and `other` are the client's, and `untracked` is unknown. `sr stats` has all accounts side by side by the week, with the weeks that each was given, used and lost (`ops/OPERATING.md`, "Read what the accounts gave", says how it counts).

- The source is the `tokenomics` block, keyed `24h` and `7d`, on each own row of `/_subrouter/usage-status`, and for the boxes of `/_subrouter/peers/usage-status`, when either is asked with `?detail=1`. A row without it is a daemon from before §119, one with its token recorder off, or a box that was too slow to answer just then.
- The dollars are list prices, not the subscription's cost. A `<model>:fast` label is fast mode at twice the price. A model without a list price is named as such.
- Each daemon remembers only the threads it served, so a warm session that moves between daemons reads `first` on the one it lands on, which undercounts subrouter's share.
- A meter's `covered` under 1 means part of the window had no readings. Its rise sums every increase, and a claimed reset or a roll takes nothing off it, so with claims it can pass 100 points.
- Each daemon computes the block at most once a minute. Nothing ranks or routes on it.

## A pool session that Claude Code switched from Fable to Opus (§134)

When Claude Code itself says "Fable requires usage credits" and moves a pool session to Opus, the cause is the session's feature flags, not the router. A pool session never fetches its flags. It reads the copy saved in its config's `.claude.json`. Since §134 the `claude` shim writes the flags Anthropic serves the daemon's identity into that copy before each pool launch. The `flags=` field of the launch's line in the shim's `launch.log` (in `~/.claude-route`) says what happened: refreshed, fresh (saved within the hour), pending (a slow answer, saved for the next launch), skipped with the reason, or off (`claude-route flags on` turns the refresh back on). The `flags now:` line of `claude-route status` says whether a launch would be served at this moment and how old the saved copy is. A session that started before the refresh keeps its flags, so the operator restarts it. Do not edit the saved copy by hand. The next pool launch writes Anthropic's answer over it.

## Start another vendor's agent (§144)

To give work to a Codex agent from Claude, or to a Claude agent from Codex, run `sr agent codex|claude -m MODEL -e EFFORT -f BRIEF.md`. It prints one JSON object with `status`, `answer` and `next`, the line to type next. Exit code 3 means that the agent still works after 9 minutes: run `sr agent wait ID`. It changes nothing unless you pass `--access write`, and it keeps working if your tool call is stopped, so use `sr agent stop ID` to end it. Read `fix` when the exit code is 4: it is a line for the operator, not for you. For Gemini it is `sr agent gemini -m gemini-4-neon -e high -f BRIEF.md` (`agy models` lists the models). That runs on the operator's Google login, and Google may read the brief and the files. Exit code 75 names the time until which Google's limit is used up: do not try again before. For an agent of your own kind, use your own subagent tool.

## Add an account

Give these commands to the operator to run. Each sign-in needs a person at a browser.

| Goal | Command |
|---|---|
| A Codex account into the pool | `sr codex add [<email>] [--device-auth]`. The email pins who must sign in, and it is the address alone. It signs in through a throwaway `CODEX_HOME`, then names the account, its plan, and the pool it went to. Over a record the daemon refused, it adds `It was not serving the pool before, and now it is.` An email one character from a stored login of that pool asks which was meant; without a terminal it prints a `warning:` line and keeps the email. |
| A Claude account with browser OAuth (a refresh token) | `sr claude addr [<name>] [--new]`. It prints a URL and waits for the browser, or for a pasted code. Under a name that the pool has it takes no login of another account, and asks where it cannot tell (§172). |
| A Claude account from a 1-year setup token | `sr claude add <name> [--new]`. |
| A dead Claude account on the box, signed in again | `sr claude addr <name>` on a machine that knows the box. When exactly one box holds a Claude account of that name, the new login moves there. With two or more it sends nothing and prints the move to each (§109). |
| A Claude account onto the box | `sr claude move <name> [<server>]` on a machine that knows the box. With no box named it goes to the only one. With several it sends nothing and names them (§108). |
| A setup-token Claude profile copied to the box | `sr claude push <name> [<server>]`. It picks the server as `move` does. On a refresh-token profile it moves instead. |
| The operator's own Codex CLI login | `sr codex login`. It runs the real Codex CLI against `~/.codex`, never a pool account. |

Every Codex account verb can also be spelled `sr codex <verb>`, in any letter case after `sr codex`. A command that names both providers, Codex and Claude, is refused and runs nothing. Its answer names the command under each provider that has it. An account command after Codex's own options, such as `sr codex -m o3 list`, is refused too, and its answer names the command without the options. A Claude add whose new name is one character from an existing profile, or from a server's Claude account, or differs from a server's Claude account only in letter case, asks first, and without a terminal, as for an agent, it refuses and ends `If it is a new account, add --new.` Pass `--new` only when the operator says the account is new. A browser login with `--new` (`sr claude addr`, `sr claude login`, `sr claude add --oauth`) under a name a server holds exactly is refused. With one such server its answer ends `The same command without --new signs that account in again there.`, and with two or more it names them all and ends `nothing was created.` `sr completion zsh|bash` prints a completion script. Its hidden helper, `sr __complete <words>`, only reads: this machine's account files and the account names the local daemon lists on loopback.

A mistyped command is caught only where the program can tell it is a mistake (§136). A word is near a command when it is the same word in another letter case, one edit from it, or two edits for a word of six letters or more. A blank or one-letter word is near nothing. Only a command that `sr help all` shows on this machine is suggested, never another name for one. A word that is gone, such as `server`, names what there is now and exits 2.

- After `sr`, `subrouter` or `cx`, a first word near exactly one command gets an answer that ends `Did you mean:` and that command, and so does a Claude verb without its provider, such as `move`. Any other unknown first word gets the unknown-command answer with no suggestion. Nothing runs either way, except for a provider word before or after the verb, as in `sr codex list` for `sr list`: the first two words of such a spelling can be read in any letter case, so `sr Remove claude work` removes the Claude profile `work`, and `sr Pick codex` and `sr Codex List` run.
- After `sr claude`, a word near exactly one Claude verb gets the same answer, and nothing runs, unless a profile answers to the word: that profile then launches. A Claude verb in another letter case is refused whatever profile answers to it, and nothing runs. The one exception is `add`, which is read in any case: `sr claude ADD` runs `sr claude add`. Any other word that no profile and no account of a box answers to gets the verbs that there are, and nothing runs.
- After `sr codex`, only a word typed right after it, one edit from exactly one Codex account verb, is refused, with the `sr codex -- <word>` form that sends the word to Codex as a prompt. The spellings above, and `rename`, `move`, `push`, `upload` and `env`, which mean nothing to Codex, are refused too. `sr codex <email>` with no other word shows that account. Every other word goes to the real Codex CLI: a word it knows, such as `login` or `exec`, runs as its command, and any other word is its prompt.

So never type a command under `sr claude` or `sr codex` to find out whether it exists. Read `sr help all` or `sr claude help` instead.

A refresh-token Claude profile is never in two places. Anthropic rotates refresh tokens on use, so a copy dies at the next refresh. `sr claude move` uploads the profile, confirms that the server can use it, and only then removes the local copy (§22). It refuses when the server holds a newer login of the name, when the login here was refused by the provider, or when it cannot tell. The message names the commands to go on with (§162). `sr claude add` takes a setup token, and `sr claude addr` is the OAuth login.

## Remove an account

Remove an account only when the operator asks. `sr codex remove <account>`, the same command as `sr remove <account>`, takes only a whole name: the stored key, login email, display name, or API-key label, in any case. A fragment removes nothing and answers `did you mean` with the account it is part of. With a server selected (`SUBROUTER_CODEX_SERVER`), it removes that Codex account from the server; a name the server holds as a Claude account gets the `sr claude remove` command for it, and another provider's key the answer that this route does not remove it. `sr claude remove <name>` also takes a whole profile name only, and with `--server <server>` it removes only that server's Claude account. A server older than §136 refuses both server removals, and nothing is removed until it runs this build.

## Where the docs live

- The folder docs in the checkout has the documents for users, and its README is the index: accounts, resets, logins, machines, running, updates, clients.
- `ops/GETTING-STARTED.md` has each `claude` and `codex` on a Mac choose the pool or the own login.
- `ops/OPERATING.md` covers daily operation in long form.
- `ops/LAPTOP.md` covers the laptop supervisor, deploys, and rollback.
- `ops/PATCHES.md` records every change against upstream and why. Cite it by § number.
- `ops/KNOWN-ISSUES.md` lists meters that mislead and the gaps that each change leaves open, and the page known-issues.md in the folder docs what a user meets.
- `ops/README.md` lists the tools in `ops/bin` and how to test them.
- `AGENTS.md` has the development rules for this repository.

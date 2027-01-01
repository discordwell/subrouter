# Changelog

What changes for somebody who uses Subrouter. Tags that begin with `v0.1.` are those of the [original project](https://github.com/manaflow-ai/subrouter).

## 0.3.1

Not released yet.

- Many chats that start at the same moment use all the room of the account whose budget would be lost first, also through another machine. One of twenty could pass it by. Your boxes need this build for it.
- `sr doctor` names a Claude login that lies in a Keychain which does not answer, and says what to do.
- `sr update --auto` has each release come by itself, once a day at most. It is off until you type it, and `sr update --auto off` ends it. [What it does and does not take](docs/running.md#each-release-by-itself)
- `sr host attach <ssh-host>` has a machine that you reach by ssh use your pool, with a token of its own and no login. `sr host status`, `watch` and `detach` go with it. [How](docs/machines.md#a-machine-that-you-reach-by-ssh)
- `sr claude` works on a machine where nobody has signed in to Claude. It said "Not logged in" there.
- `subrouter relay` takes a new token from its file at once, without a restart.
- `sr config set accounts.<name>.last true` has an account of this machine go last, for a line that is thin. New chats go to a box while one has room, and to that account when none has or no box answers. It is off until you type it. What is left of the week of such an account is lost when it rolls. [How](docs/accounts.md#an-account-that-goes-last)
- `sr agent gemini` gives a job to Gemini, through Google's own program on the login that it has itself. `sr agy` and `sr gemini` start that program, and `sr status` shows what is left of Google's limits. The pool never has that login. [What Google allows](docs/design/google.md)
- `sr image a hover tank, seen from above -o tank.png` has Google's own program make a picture.
- A key or a label no longer begins with what the terminal says by itself, for example that you left its window to copy the key. `sr add-key` refuses a key with a sign in it that no key has, and a provider whose name is a slip of a known one, such as `gemini.`.
- `sr try-key gemini` asks one short question on an API key and says what it cost.
- `sr update`, also with `--auto` and `--everywhere`, asks GitHub again when the line breaks for a moment.

## 0.3.0, December 2026

**Coming from 0.2.0 or from upstream?** Run the install line, and then the command that it prints at its end. Your accounts, chats, addresses and tokens come along. [What is taken over, and what you have to do](docs/upgrades.md).

### Setting it up

- `sr setup` goes from the bare program to a real answer. It lists what is missing, waits for one Enter, signs you in, and sends Claude Code and Codex to the pool only after each has answered through it. It makes no token any more, so plain `codex` works too.
- `sr cleanup` gives both programs their settings back before it takes the service away.
- One installer for a Mac, for Linux and for a server. It keeps what you added to the service. Two services can run on one server.
- Settings are in one file. `sr config` shows and changes them, and most count at once in the running daemon.

### Which account gets a chat

- One rule in place of many: budget that would be lost first is spent first. The largest Claude plan and Codex Plus take 16 chats as a rule, and up to 64 when they have to be spent. A smaller plan takes its share. All of these are settings. [How it works](docs/accounts.md)
- `sr claude <name>` begins its chats on that account, and they go on in the pool when it has run out. `sr claude first <name>` puts one account before all others for a time.
- Subagents of Claude Code get accounts of their own, so a chat that starts many no longer empties one week.
- Switch a chat to another model, and it may change its account. Switch back within the hour, and it returns to its cache.
- A request for Fable looks for Fable on every machine before Opus answers it. Opus leaves Fable its share as soon as Fable runs short.
- Haiku goes on after the week is spent.
- Many chats that start at the same moment spread out.

### When something goes wrong

- A short "too many requests" is waited out, on Codex's WebSocket too, and the chat keeps its account and its cache.
- You can say how long a chat waits while a provider has no room: `sr claude --retry-max-wait 20m`, `sr codex --retry-max-wait 10m`, or `overload_wait` and `capacity_wait` in the settings.
- An answer that breaks off looks broken, also from Azure, Bedrock and a paid key.
- A login that the provider refuses is not tried again and again. `sr status` says how to sign in, for Kimi and Grok too.

### Saved resets

- The daemon uses one only when the other accounts cannot carry the work, and not shortly before the week refills by itself. Somebody with one account gets theirs used at the limit. The switch is `sr config set claim_resets true`.
- A reset that would end unused is used in its last hour, where the provider allows it.
- No reset is used twice for one need, also when an answer got lost.
- `sr reset` lists all of them and uses none. In 0.2.0 it used one, as `sr reset --best` does now.
- A service that still has upstream's `--reset-credit-autospend spend` uses Codex's by itself, until `config.json` has `claim_resets`. That setting is about Claude's too.
- A Codex week that has not begun is not begun by itself any more, as 0.2.0 did unless you had turned it off. `sr config set start_codex_weeks true` has the daemon do it.

### Several machines

- A chat goes from your machine straight to the one that has its account. Of a long one only the new part crosses.
- When a machine is silent, its chats wait for it as long as their cache lives. Then they go on elsewhere. A new chat with every other machine away begins after 2 to 12 seconds.
- Before a chat is placed, every machine is asked at that moment what it would give it.
- `sr box` adds, lists and removes another machine. `sr server` and `sr remote` do the same.
- `subrouter relay` serves a machine that has no accounts.
- [A guide](ops/deploy/lightsail/GUIDE.md) for a small server on AWS, written for an agent too.

### Updating

- `sr update` brings another build and cuts no answer. A build that does not serve its clients in its first ten minutes is taken back by itself, and `sr update previous` goes back by hand.
- `sr update --everywhere` does that on all your machines, one after the other, and stops where one fails. It asks before it leaves out one that cannot be reached.
- After an update or a restart the daemon goes on from what it knew, so it asks the providers less.

### Commands and figures

- `sr status` says each thing once, names the plan with its price, and ends with what only you can do.
- `sr status --why` says why each account gets chats or not, and `sr status <chat>` where one lives and why.
- `sr stats` says what each account gave, what was used and lost, and what that would have cost at API prices. `sr sessions` says what each chat used, and by which accounts.
- `sr config set status_line on` puts a line below the prompt of each chat that `sr claude` starts, with its account and what is left of that. The chats of `sr claude proxy` have it anyway.
- `sr agent` lets Claude start Codex, and Codex start Claude.
- `sr help` shows the commands of every day, and `sr help all` each one. A mistyped command says what it may have meant, and runs nothing. Tab completes names.

### Logins

- Subrouter and Claude Code can use the same login without ending it.
- On a Mac, too, a login is a private file. A silent Keychain holds up nothing.
- A login that is about to end is announced some days before.
- A login that is being moved to another machine ends in one place, even if the move breaks off.
- `sr team use` that failed halfway signed the machine out of its team. It does not any more.
- `SUBROUTER_SERVER=<box> sr claude remove <name>` removes the login on that box. It removed the one of that name on this machine.
- `host_id` gives a server's Codex logins to it alone, so a copy of its folder ends none of them.

### Other providers

- Beside a plan nothing costs money until you say so: `sr config set pay_when_plans_are_spent on`. That holds for API keys of Claude and OpenAI, Azure and Bedrock, also where they were set up before. A chat that is there goes back to a plan as soon as one has room. Where none of your machines has a plan of a provider, its keys work by themselves.
- A Codex account with credits of its own goes on with them after its limit, once no plan has room. A Claude account goes on with its extra usage only after `sr config set pay_when_plans_are_spent extra_usage`.
- A key that has no money left hands the chat to the next key, at every provider. A key on one machine serves the chats of the others.
- Z.AI is reached at its real address. Kimi and Grok stay signed in through a slow renewal.
- [What has been shown for each](docs/providers.md), and how.

### For whoever serves others

- From the first tenant on, a server trusts nobody for the place that they come from. A tenant gets nothing of the operator's: no account, no key, no saved reset.
- A request that comes through a web server or a tunnel needs a token on every server. [What to do before you update](docs/production.md#a-web-server-or-a-tunnel-in-front)
- A token can be for adding and removing accounts alone (`--role import`).
- Whoever has a tenant's key works on that server with `sr server use`, and needs no daemon.
- `/_subrouter/metrics` for Prometheus.
- A saved chat is deleted here only once every cloud that is set has all of it.

### Not there yet

- `sr update --auto` and `sr host attach`, which upstream has. They came with 0.3.1.

### Gone

- Google logins, with `sr agy`, `sr antigravity` and `sr gemini`. Google allows them in its own programs alone. A key for Gemini works.
- `sr peer` and `install-launchd`. Each says what does its work now.
- Most `SUBROUTER_` variables about the choice of an account, resets and waiting. Each rule runs as it did without them, and `sr config` has the numbers that you can change.
- The original project's own deployments, and its reader of browser cookies.

## 0.2.0, 25 November 2026

The first release of this fork.

- New chats go by the pace of each week: what is left against the time until it starts again.
- Two machines can use each other's accounts.
- A request whose provider cannot be reached waits for up to 8 minutes.
- `sr status` shows saved resets. `sr claude reset` and `sr codex reset` use one, and the daemon can.
- You can keep back a share of an account for yourself, or keep an account for chats that name it.
- `sr plot` shows how fast the week is spent.
- Each caller from another machine has a token with a name, a role and an end.
- A daemon that other machines can reach does not start without a token.

## Since upstream v0.1.54

What this fork does that [manaflow-ai/subrouter](https://github.com/manaflow-ai/subrouter) did not when the two parted on 3 August 2026, in nine lines. Upstream's work until 25 October 2026 is in here as well.

1. **A chat stays on its account** for an hour after its last answer, on Claude and on Codex. Outages, restarts and updates no longer move it.
2. **Several machines are one pool.** Each decides about its own accounts.
3. **What would be lost first is spent first**, and you can keep back a share.
4. **Saved resets** are shown, can be used with one command, and by the daemon.
5. **A lost network is waited out**, for up to 8 minutes.
6. **An update cuts no answer**, on a Mac and on Linux.
7. **A token for each machine**, with a role and an end, that can be taken back alone.
8. **Logins** are moved and never copied, and survive a full disk. Your own `~/.codex` and plain `claude` stay yours.
9. **Different for those who come from upstream:** a first setup keeps the logins on this machine and not at cmux.com. Settings are in one `config.json`. `sr update` is another command than upstream's. [All of it](docs/upgrades.md#what-answers-differently)

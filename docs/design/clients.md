# What clients and people see

A client is Claude Code or Codex. This note says what setup may change on a machine, what a launch carries, what the pages show, who may ask the daemon for what, and what never leaves it.

Two goals decide most of it. The owner, 2026-11-23: a pooled session behaves and costs like plain Claude Code on a normal login, with nothing extra that Anthropic charges or sees. And each page says what matters now, once.

## Setup

Setup changes two things that a person can lose by: where the logins are, and what their clients talk to.

- **A fresh machine keeps its logins on itself.** A login that has been uploaded cannot be called back. So a first run never picks a remote store. Someone has to name one.
- **The preview is what the run does.** `sr setup --plan` writes nothing. Its first line says where logins are kept, and that line is no switch, because a switch would suggest that the screen can undo an upload.
- **A client is pointed at the pool only when the pool can serve it.** A client in front of an empty pool fails every request, and the pool's variables also override its own login, so nothing falls back. The count is per provider. One Codex login does not unblock Claude Code. A box that serves the provider counts as an account.
- **A client gets the token that the daemon checks.** A placeholder where the daemon enforces a token is a 401 on every request, with no login left to fall back on.
- **Only first-time setup makes that token.** Every running client holds it. A settings file that does not parse is an error that names the file, and never a reason for a new token.
- **A client's file is written whole or not at all, and not written when nothing changes.** Claude Code reads the file while it runs. The old file is kept beside the new one.
- **Our own state files are written the same way.** After a power loss a torn session file would stop every start. So a torn one is set aside and the daemon goes on, and one that is running writes the file again from memory, so that warm conversations keep their accounts.
- **A program that somebody else put at `~/bin/sr` or `~/bin/cx` is left alone** unless they ask for it to be replaced.
- **A command never acts on part of a line.** An argument that a command does not know is an error before anything is written. A stray word once hid `--plan`, and the setup ran. A flag after the email hid `--dry-run`, and a credit was spent.

`sr setup` makes a token that `claude-route` launches do not carry, so they get 401 after it. A machine uses one or the other.

## What plain Claude Code reads belongs to the person

**Nothing that `sr claude` writes may change a plain `claude`.** This is the owner's rule. Every running session reads those files, and agents have cut themselves off by writing them.

- A routed session gets the person's hooks, permissions, status line, skills, commands and folder trust. They are layered in for that launch, or linked. Their own files are only read.
- What names a provider or a credential is left out of the copy, in any spelling: `claude.RoutingEnvKeys`, and helpers such as `apiKeyHelper`.
- A value that the person chose wins over ours, whatever it is.
- Folder trust is copied one way, and an explicit no stays a no. Every plain session rewrites `.claude.json`, so a write back would race all of them.

There is one exception, the [feature flags](#feature-flags).

### An address in `settings.json` is checked before it is trusted

Claude Code takes `ANTHROPIC_BASE_URL` from `settings.json` and ignores `ANTHROPIC_UNIX_SOCKET` there. The socket's recipe in that file sent whole conversations to api.anthropic.com in clear text, past the pool (measured 2026-09-28). So the socket's variables go into the environment of one launch and nowhere else, and `sr doctor` fails on such a file.

Clear text is allowed to this machine and to a Tailscale node that is online, because WireGuard encrypts that hop. Everything else needs HTTPS. The owner ruled on 2026-09-29 that refusing the tailnet too was too strict. The rest of the rule follows from how Claude Code reads the address:

| The address | `sr doctor` says |
|---|---|
| HTTPS, loopback, the daemon's own, or a Tailscale node verified online | ok, for as long as this run |
| A tailnet name or address while Tailscale cannot be asked, or a node shown offline | a warning that says what could leak |
| `http://api.anthropic.com` in any spelling, a name that only resolves to loopback, a user name, password or fragment in the URL, anything else | a failure that names the fix |

The address is read the way Claude Code's own parser reads it. `http:api.anthropic.com` has no host for Go and reaches Anthropic from Claude Code. What `sr` writes itself is stricter: never a clear-text tailnet address, since a plain `claude` does not check it again.

## A launch

### Claude Code's socket

Claude Code gives its first-party features, deferred tools above all, only to a session whose base URL names Anthropic's host. A session over the daemon's Unix socket is one. Over TCP the client loads every tool at the start unless `ENABLE_TOOL_SEARCH` is set, which each routed launch does.

- **The socket answers for as long as the session lives.** Claude Code has no way back to TCP from a dead socket. It hangs.
- **A launch asks the socket before it uses it,** and takes TCP when nothing answers.
- **A socket that cannot be opened is logged and stops nothing.** TCP clients go on.
- **A 401 never reaches a client on the socket.** Claude Code answers a 401, or a 403 that says "has been revoked", by taking the login stored on the machine. From then on the session runs as the person and not on the pool. On 2026-11-19 a daemon gave 39 such answers in two hours. The client gets a 503 with other words instead, at once, from every source: a provider, a box, the daemon itself. A `claude-route` launch also points Claude Code at an empty credential store, so that there is nothing to take.

### A pooled session is a plain one

Claude Code decides much by what it knows of its login. A placeholder token tells it nothing, so a launch has to.

- **A pooled session names the plan that a plain login would.** The owner, 2026-11-23: pooled sessions present the plain login's subscription type. Without it Claude Code runs its web-fetch agent on the session's own model and not on Haiku. In three days that cost about $172 at list prices, where Haiku costs $2.50. Every account of the owner's pool is a Max plan, so the shims say `max`.
- **The advisor is an option, and off.** The owner, 2026-11-23: "I'm fine giving the option to turn it on but leaving it off by default if we can." Naming the plan also brings a standby advisor that the model cannot call, so off means that the launch disables the tool. `claude-route advisor on` turns it on for new launches. It adds about 1,360 tokens to a request, and a second model reads the conversation at each call.
- **The advisor's model goes in as a setting and never as the hidden flag.** Claude Code skips a setting that it cannot use, and stops at a flag that it does not know. An alias, `opus`, follows the newest one.
- **What a launch adds, the launch takes back.** A `claude local` or a login command started inside a pooled session carries none of it.
- **A value that the caller set wins.**

### Feature flags

A session on the socket never asks Anthropic for its feature flags. It reads the copy in `.claude.json`, whoever wrote that. On 2026-11-30 another process had saved another login's answer. It gated Fable behind usage credits, and seven sessions were switched to Opus.

The owner, 2026-12-01: subrouter substitutes the right answer for a pooled session's feature flags, the way socket mode already does for the account calls. So a launch asks for the flags of the daemon's identity account and puts them into the copy that this launch will read.

- **It writes Anthropic's answer and never a value of its own.**
- **It changes the two saved maps and their two time stamps, and no other byte.** A JSON library would rewrite numbers that it was not asked to touch. It takes Claude Code's own lock, replaces the file in one step, and never creates one.
- **A failure changes nothing and the launch goes on.** `claude-route status` says so, because a silent failure lasts: from 2026-12-17 to 2026-12-21 no launch had fresh flags, and only a log said it.
- **A copy counts as fresh for an hour, and only when this launcher wrote it.** A time stamp alone does not say whose answer it is.
- **The client key is looked for in the build and tried.** Claude Code changes how it packs its program. Any rule about the text around the key breaks with it.
- **A launch waits 3 seconds at most.** The work goes on behind it, and the next launch has the result. On 2026-12-21, on a loaded Mac, the answer took 12 seconds, so each launch waited and still got nothing.
- `claude local` and the other routes never ask. A session that is already running is started again to be sure of the new flags.

### On the pool, or not at all

- A plain `claude` falls back to the person's own login when the daemon is gone. That is what a person at a keyboard wants.
- An agent that another agent starts never does. `CLAUDE_ROUTE=pool-only` and `CODEX_ROUTE=pool-only` serve through the pool or exit 75. In a sandbox a blocked daemon looks like a dead one, and a launcher that falls back then spends the owner's own login.
- A pinned launch keeps its account or is refused. A pin on an account that cannot recover gets a 403 that names the account, the reason and the next step, and says not to retry. A refusal that a client retries goes on for ever. A failure with no verdict, such as a token endpoint that does not answer, stays a 503.
- New sessions go to the pool only after one real turn has come back from it, by the path that they will take. A refusal, or a session that no account served, is no proof.

### One agent starts another

The owner wants a Claude agent to start a Codex one and the reverse, each in its own environment. `sr agent` starts the vendor's own unmodified program and prints the same JSON fields for both.

- The answer comes from the program's event stream and never from its exit code.
- The run belongs to a process outside the caller's tree, because stopping a tool call stops its children.
- `resume` keeps the sandbox, model and effort of the first turn. `codex exec resume` drops them without a word.
- Reading is the default access. The access levels prevent mistakes and stop no attacker. A run may start one more, which may do no more than itself.

## What never reaches a provider

**Nothing that only subrouter reads goes to a provider.** The owner's goal of 2026-11-23 stands behind this. Until that day each turn that a box served told Anthropic that it had come through another machine.

- The rule goes by prefix: every `X-Subrouter-*` name, `X-Pool-Hop`, `X-Model` and `X-User-Email`. A new internal name needs no new entry. A list of names let through what it left out.
- They come off where the request leaves for the provider, and not sooner. The layers above still read them.
- Each exit that builds its own request strips its own. A new exit needs a case in the test that records what a fake provider received.
- The daemon's own requests, such as usage reads, renewals and claims, are built new and copy nothing from a client.
- Only another subrouter that asked for them gets the session headers.

## Who may ask for what

The rules here protect two things: an account's money, and who the accounts are.

| Caller | Turns | Who the accounts are | Administration |
|---|---|---|---|
| A process on this machine that names this machine | yes, with the token if `sr setup` made one | yes | yes |
| `membership` token | yes | no, nor which one served | no |
| `peer` token, held by a box | yes, and may name the account | usage only | no |
| `admin` token, private address | yes | yes | yes |
| `admin` token, public address | never | only with the opt-in | only with the opt-in, on a fixed list |
| The one shared proxy token | yes | on the public address | no |
| The one shared admin token | private address only | private address only | private address only |

### Named tokens

The owner, 2026-09-24: named tokens, each with a role chosen when it is made, an expiry, a way to revoke it, and the caller's name in the log. A shared secret cannot be taken from one holder.

- Every token expires, after 90 days unless told otherwise. That is long enough to be no chore, and a forgotten one ages out. A role has no default.
- Only a hash is kept. A name is written to the log, and the secret never is.
- A revocation or an expiry holds from the next request on. A turn that is running ends by itself.
- A row that this build cannot read refuses that token and no other. A file that cannot be read refuses every named token.
- No route makes a token. An administrator who could make one could outlive a revocation.
- The commands refuse a state folder that no daemon has used. A token made in the wrong folder does not work, and a revocation there says "done" about one that does.

### A box's token is not an administrator's

The owner, 2026-09-29: a `peer` role that grants exactly what a deciding daemon needs from another box. It spends, names accounts and reads usage. It reads no account list and changes nothing. It reads usage on the private address too, because a box behind a relay has no other.

### Administration over the public address

The owner, 2026-09-29: administration on the public address is behind an opt-in that is off by default. The same day, for the boxes: "go ahead and turn it on". On 2026-09-30 the claim of a saved reset was added: "make them work over public admin".

- The routes are a fixed list. A new route is private until somebody marks it. The limit on requests comes before every check, so a new wrong token does not start it anew.
- Only a named `admin` token opens them. The shared admin token, the caller's position and a tailnet identity count for nothing there, since a relay on the box makes every caller look local.
- An `admin` token never pays for a turn on the public address. So the stronger secret is never sent with each request.
- Recorded conversations are never on that list.
- `sr` tries the private address first and the public one only when no connection was made. After a connection the request may have arrived, and a reset that is sent twice spends two.
- The certificate is pinned. A stored token belongs to its address and its pin, and a change of either needs a new token or a clear word. A pin that does not match may be somebody else's machine, so nothing is sent. The new pin is read on the box itself.
- The opt-in is a setting and not a flag. An older build stops at a flag that it does not know, and the way back then ends in a restart loop.

What a leaked `admin` token can do is everything on that list, from anywhere, until it is revoked or expires. That includes every saved reset. It is full administration on the private address, opt-in or not.

### Beyond this machine

- **A daemon that other machines can reach needs a proxy token to start.** Without one it serves turns to every host that finds the port, on subscriptions that are paid for. A test run on 2026-09-24 opened such a port beside the live daemon.
- **Tailscale decides who reaches the port and not what they may do.** The owner, 2026-09-24: Tailscale stays allowed and is never the default path. Its identity check is off by default and refuses an empty list.
- **A daemon with no admin token and no import token takes any caller of its private address as administrator.** This is upstream's rule, taken by the owner on 2026-09-24. `install-daemon` refuses to install such a daemon beyond loopback. `serve` starts one. Browsers and callers through a relay are still refused. Drain and resume are not opened this way.
- A secret never stands in a program's arguments, where every local user can read it.

### Position is not identity

- **A web page in the person's browser is on this machine too.** So a request for administration must name this machine in `Host`, and must not be marked as coming from another site. Without this check any open page could spend saved resets or read the accounts. A caller who must use another name sends the token.
- **A relay on a box makes the internet look like loopback.** It keeps the public `Host`, so the same check refuses it. A new route asks it too, even a counter of requests. One that did not gave a box's numbers to anybody.
- A box that sets `--public-url` to the address that its relay publishes lets the relay's callers pass this check. Do not.

## `sr status`

The owner, 2026-11-28: "Can you just redesign this grid? A lot of the information is repeated." And: "we do need a 5-hour occasionally just to show but the most important things are like 7 days, 7 days of Fable. I guess showing what's active and burn down is fine." And: "It feels just kind of janky and more words than necessary."

- **Each fact is printed once.** The week and the Fable week come first, as percent left. The time to the roll has its own column. A meter carries a time of its own only when it rolls apart from the week.
- **The 5-hour column is there only when an account of the group has a reading.**
- **A column that says the same in every row goes.** What the rows share is in the title.
- **An empty cell means nothing to say.** `?` means not read. The two are never mixed up.
- **One Status cell says what matters now,** in a few words, and the first that holds wins: a login that is dead or not read, a spent meter with the time it is back, the account being drained, the active one, and then the reason why no new session goes there. A spent 5-hour window comes before a spent Fable meter, because it stops every model.
- **An account chosen for its saved reset prints nothing.** The owner, 2026-12-21: turn it off, it confused more than it told.
- **The Status is the router's own verdict.** A second judgement inside the command disagreed with the router and sent people to the wrong account.
- On a narrow terminal the week, Fable, the 5 hours and the roll never go. The dates of saved resets go first.

### A plan is named by its price

The owner, 2026-11-28: "It should indicate when it says Pro: basically is it the $20 plan, the $100 plan, or the max plan? Can we do the same for Claude because right now it just says tier 1 plan and it's really just kind of useless?"

| Provider | Named |
|---|---|
| Claude | `Pro ($20)`, `Max 5x ($100)`, `Max 20x ($200)` |
| Codex | `Free`, `Go ($8)`, `Plus ($20)`, `Pro 100`, `Pro 200`, `Pro 500` |

The owner confirmed the Claude prices and gave those of Codex Pro the same day. They are list prices of 2026-11 in one table, `usagePlanLabels`, and somebody has to change it when a provider does. A plan that the table does not know is printed as the provider names it, and never guessed. OpenAI documents no names for its Pro tiers, so those three rest on reports and one live reading.

### Every box, with or without Tailscale

The owner wants to see a box whether or not the laptop is on Tailscale. The daemon reaches the box over its pinned link when `sr` cannot, so the page also asks the daemon.

- An old reading says how old it is. A box that does not answer is named with the reason, beside its last good reading.
- Two views are one box only when every account agrees. A shared name proves nothing.
- One slow box holds up neither the local table nor the exit code.
- A machine that has no box names none, in help or in a refusal. `remote.key` decides that today. It hides and does not protect: the boxes' own tokens do.

### A reading says what it knows

Each account's row carries `normalized`, the scheduler's own capacity. A reader takes that and not the raw windows, whose names differ by provider and change. A guess at a name once showed five untouched accounts as spent. A value that is absent is unknown, and never full.

## `sr plot`

- **A change of plan is not a warning.** The owner, 2026-12-14: "Just because a plan change types shouldn't mean that I get a persistent warning". An account that was read and has no week is named on a quiet line. It is still named, because a window of a new shape would otherwise drop out of the numbers without a word.
- **An account whose plan is metered by more than a week is not on the page.** The owner, 2026-12-15, of a free plan: "that one's fine. You can just remove that from my list."
- An account that could not be read keeps the amber line, and so does a box.
- A Codex week is known by its length, 604,800 seconds, in whichever slot it comes.
- A reading that is too old is left out of the numbers and said to be. A page with nothing read is a failure and not an empty chart.

## What an account's tokens would cost

The owner, 2026-11-29: "I want to track, for each account, how many tokens of each type it's spending: how many refreshes, how many caches. I want to track the tokenomics by account and see if it makes sense because I'm on the subscription plan." The owner also plans an account outside subrouter to compare with, because "I feel like I'm using a lot more Claude, more quickly than I remember".

`srq tokens` shows it for every account of every box.

- **Tokens by kind:** input, cache reads, cache writes by lifetime, output. Fast mode is a line of its own, at twice the price.
- **Rebuilds and whose doing they are.** A rebuild is a turn that writes more to the cache than it reads. The cause is the first that fits: the session moved, subrouter changed the model, the client changed the model, the cache expired, or the client changed its prompt. This is the number that says whether subrouter costs the owner anything.
- **List price beside what the meters rose.** A rise counts only increases, so a roll or a claimed reset does not hide what was spent.
- **A model without a price is named and not priced.** An unknown version never takes an older one's price.
- Nothing is routed by any of it. No prompt, answer or address is stored.

Known gaps: Codex has no prices. A session that moves between daemons, and the first turn after a restart, count as the client's doing. A Haiku side request on the main thread makes the next rebuild read as a change of model.

## Names, hints and secrets in what we print

- **An account is shown by the name that a person knows.** A Codex account's ID is a hash, and on 2026-11-22 `sr plot` listed one by it. Pages show the label. What takes an ID, such as a pin, keeps the ID.
- **A command that decides where a login is written takes the whole name.** On 2026-08-28 `sr claude env <name>` ignored the name and gave the folder of the account in use. A sign-in there replaced that account. An unknown name prints nothing, so that `eval` sets nothing.
- **A hint is the command that repairs this login, on the machine that holds it.** On 2026-09-27 a hint that was right for the other kind of login led to one-year tokens for accounts that needed a sign-in.
- **What people paste into a chat carries no secret.** Diagnosis prints the names of variables and never their values, and redacts addresses. It names a session or a box to its own operator only, and never to a tenant.
- **Not known is said as not known.** `srq serving` tells "no account" apart from "the daemon did not answer".

# How accounts are chosen

Subrouter answers two questions for each request. Does this conversation already have an account? If not, which account should take it?

The first answer protects the prompt cache. The second spends budget before it is lost. The owner, 2026-11-19: "No token should be wasted ... we want to be as token efficient as possible, and we want to be using everything."

This page describes a daemon with `SUBROUTER_BUDGET_ROUTING=1`. A daemon without it places new conversations by [the older ranking](#the-older-ranking). Everything else here holds for both.

## A conversation stays where it is

A provider keeps a prompt cache for each account. A conversation that moves writes its whole history into a new cache, and loses its earlier thinking, which the provider ties to the account. So a warm conversation keeps its account, whatever the ranking says about new work (the owner, 2026-09-24, for Claude and Codex alike). Warm means that a turn is running, or that one ran in the last 60 minutes, which is how long the cache lives. After a restart, a conversation that the new process has not seen counts as warm for as long.

It moves for these reasons and no others:

- Its account cannot serve it: a spent limit, a dead login, a box that is down or refuses it.
- The account is down to [what its owner keeps back](#what-an-owner-keeps-back).
- Its [main model changes](#a-new-main-model-frees-it).

A forecast, a better place elsewhere, a side request and an error that passes are not on the list. Moves on a mere forecast of the five-hour window once cost 437 warm caches in two weeks (2026-09-24). An account of this machine and one of a box are equally sticky. A conversation that has been idle for an hour is ranked again on its next turn, as a new one is.

[What moves a conversation](failover.md#what-moves-a-conversation) has the failures, and how a move is made to stick (the owner, 2026-09-28).

### A new main model frees it

The cache is kept for each model. The first turn on another model finds none anywhere, so a move at that turn costs nothing. The owner, 2026-11-28: "so when I change the model, it should trigger unlocking the account!" That day an account with a third of its week left and 9 hours to its roll led the order for Opus and got almost nothing, because the conversations that had switched to Opus sat where they had been placed for Fable.

- The main model is what the client asked for on its last main turn: Fable, Opus or Sonnet. A model that Subrouter put in its place does not count.
- A subagent's turn, a token count and a Haiku turn neither set it nor free anything. Claude Code sends small Haiku requests on the main thread for titles and summaries, and only the model tells them apart.
- A turn that something else placed, such as a pin or another daemon, sets nothing.
- The model is kept with the conversation's record, so a restart does not lose it. A conversation without one records it and stays.

A switch back to a model of a few minutes ago is ranked like any other change, and may write a cache that was still warm. Codex is not covered, because a Codex socket names its model after the account is chosen.

### Subagents

A Claude Code subagent is placed on its own, as a conversation of its own (the owner, 2026-11-28: "yeah I would really like to have subagents placed separately!"). It has its own prompt and so its own cache, whatever its model. Its first request costs at most 11,000 tokens more on another account than on its session's (2026-12-21). Kept on its session's account, a whole fan-out spends one week and waits in one queue.

- A fork stays with its session. It starts from the session's whole prompt, which is cached there. So does a subagent of a session with no recorded main model.
- The main conversation is never moved by what a subagent does. A subagent that rides with its session and asks for Fable on an account whose Fable is spent gets Opus there. The owner, 2026-11-20: "Ideally, it doesn't switch. It just pins to Opus. The only thing that forces you to move to a Fable box is if you're switching the main model from Opus [to] Fable." Without that rule one subagent's turn moved a whole session onto a cold cache.
- Every daemon that sees the turn must see the subagent's own key. A box that saw the session's id on a turn for another account would take it for the session moving, and would pin the main conversation there. Only the daemon the client talks to makes this choice.

A subagent's turns do not keep its session warm. A main thread that waits for more than an hour is ranked again, and its own cache had expired by then too.

## The budget model

`internal/budget` has one rule: **spend first what is lost first.** An account's budget is lost when its week rolls or when its saved reset expires, whichever comes first. The week behind a saved reset is budget like any other.

The owner asked for it on 2026-12-21: "there's probably a clean model that captures all the competing priorities", and "just give me the best defaults here because I want this to be something that just works for other people". Before that, 27 rules ranked accounts and 23 more dealt with resets, each added after an account had wasted something. That day one account was first in the pool by one rule and last by another.

**A new case is a field or a number in the model, never a rule beside it.** The owner, 2026-12-22, of the whole program: "it has become bloated because I'm only really developing by adding patches on top whenever I see something break." What differs between providers is data: which model a meter counts, how long its window is, what a reset gives back, and whether a claim starts a new window.

It needs no forecast of demand and no setting. It reads each account's last reading, the clock, and what a session was measured to spend.

### In what order

The first line that separates two accounts decides:

1. An account that may take new work before one that may not ([what keeps an account out](#what-keeps-an-account-out)). An API key comes after every plan that may.
2. An account that did not just refuse this model for capacity or rate.
3. An account with room that its running conversations will not use. Then one that nobody has a current reading of. Then one whose conversations are expected to use all it has.
4. The one whose budget has to be started first. That is the moment of its loss, less the time that short windows make its week take.
5. In the same hour, the one with less left. It reaches its limit, and the other keeps its room.
6. For an agent on this machine, an account of this machine. For anyone else all accounts count alike.

There is no last day and no horizon in this. An account with a full week and two days to go comes before every account that rolls later, from the moment that is true. The owner approved that on 2026-11-27, for "an account projected to waste budget joins the drain when that projection appears, not at 24 hours": "Yeah that's a good fix." The week before, an account had read 100% left for seven days, taken work only in its last 18 hours, and lost nearly all of it, while four others sat empty.

Two simpler rules do worse. Taking turns ignores that an account near its limit will refuse. Taking the account with the most left lets a full week expire on an account that rolls tonight. When every account is taken, the next conversation goes where the budget leaves each one most.

### How many conversations an account takes

A standard account, the largest Claude plan, takes 16 conversations however far off its loss is. When 16 would not finish the week in time, or would finish it within two hours, it takes a target instead: what is left, divided by the hours until it is lost and by what a conversation spends an hour. That is at least 1 and at most 64. Smaller plans take their share of these numbers.

- **16 and 64.** The owner, 2026-12-21: "How about instead of 4 it could be 10 or 16 and then let's just do 16 and 64 because why not?" In the simulator no pool gains from more than 64. It knows no 429s, so it cannot say what the provider takes.
- **A target, not a limit.** The owner, 2026-12-21: "If it has 2% and 20 hours left, it absolutely can just aim for a target of 2 or 1".
- **The time left counts, not only the share.** The owner, 2026-11-20, after an account rolled with 17% unspent while it was held to 3 conversations: "it needs to count time left as well".
- **A lower number moves nobody.** It "just does not allow new sessions on" (the owner, 2026-11-19). Those above the number stay until they end.
- **Conversations pause.** A number that would spend the week only if none ever paused falls behind and stays behind. On 2026-12-21 two accounts with 18 and 20 hours to the roll were allowed 4 and 5, and one was on its way to lose 42% of a week.

### A limit is found, not assumed

The provider may refuse to serve so many conversations at once on one account. The owner, 2026-12-21: "I'm just going to try ramping it, and then if we keep getting rate limit errors, we actually need to start decreasing the cap. It should not be like, 'Oh we'll refuse it if it's more than 4.' It should be, 'If it's more than the cap that we found.'"

So three 429s of different conversations within five minutes lower an account's cap to three quarters of what is running, and not under 8. After ten quiet minutes it climbs back, 4 every five minutes. New conversations stay out above the cap, and running ones stay.

- 429s within ten seconds of each other count as one.
- A refusal for a spent limit does not count. It says nothing about how many run.
- A 429 to a request that names no conversation does not count. One program that called the API by itself got the same answer from every account it was tried on, and lowered the limits of all of them 108 times in 60 hours, while those accounts served hundreds of others (2026-12-22).

Nobody has yet seen a real one: none came to a conversation in those 60 hours, with up to 48 active on one account. The numbers are chosen.

### What a conversation spends is measured

What a conversation spends changes from day to day: 0.012 to 0.040 of a week an hour from 2026-12-19 to 12-21, and 0.004 to 0.007 the day after, when most of them were subagents. With a constant in its place the model allowed 14 where 20 were needed.

The measure is what the week's meter rose, over the hours of conversations with a request under way, in the last two hours. An account's own figure counts as much as its pool's at 10 such hours. Only Claude is measured. Codex is taken at 0.015 of a Plus week an hour. The daemon that has the account measures it, and the others count by its figure.

Each of these gave a wrong figure once:

- **A request that waits spends nothing,** so it does not count as running.
- **A restart keeps the figure.** On 2026-12-22 three daemons started again from the default, and accounts that needed 16 conversations took 1 or 4.
- **Budget spent before the daemon started to count is not burn.** The first reading after a start is an old one, and what was spent since then would count against conversations that had run for no time. That doubled the figure on the same day.
- **The first rise of a meter after a start is left out.** The usage page often reads one percent higher than the headers of an answer, so a change from one to the other looks like a percent spent.
- **A claim starts the measure again,** because the meter falls.

### A five-hour window slows a week down

A full five-hour window holds 0.22 of a week on the largest Claude plan and 0.159 on Codex Plus. So a full week takes 23 and 31 hours to spend at the fastest. The owner, 2026-12-22: it "limits how fast you can spend it down that changes the 12 hour rule to a 25 hour one". Such an account is started that much earlier. Where nothing limits it, the fastest day on record spent a full week. The other Claude plans are taken to hold the same share, which nobody has measured.

### How it is judged

`internal/poolsim` plays the model and the older ranking through recorded and made-up weeks on a fake clock, against the most that any policy could have served. Judge a change to the model by it, over all scenarios and several draws, and not by the one account that wasted something. On one recorded pool of 30 accounts, in weeks of the largest Claude plan lost, over three draws:

| Demand, against the recorded week | Older ranking | Budget model on every machine |
|---|---|---|
| 1x | 0.3 | 0.3 |
| 1.5x | 0.8 | 0.5 |
| 2x | 1.4 | 0.5 |
| 3x | 3.1 | 0.9 |
| 4x | 1.8 | 0.5 |
| A week of the whole pool in 2.5 days | 4.0 | 0.5 |

Session lengths are assumed, refused work does not come back, and moves are undercounted. Do not read anything into a difference under half a week, or under one point of the work served. The trade is that more conversations are on an account when it runs dry, so somewhat more of them move. To play it again: `go run ./cmd/poolsim -policy '^(today|fleet)$' -seeds 3`.

## A week that has not started

A Codex week starts with the account's first request, after every roll, and then runs down whether anyone spends or not. Until then the pool holds a full week that it cannot spend. So such an account takes the next new conversation, before every other. The owner, 2026-11-22: "accounts that are at exactly 7 days need some traffic as soon as possible to start it."

In a quiet pool the next conversation may be hours away, so the daemon that has the login starts the week itself. The owner, 2026-11-22: "Daemon sending a tiny request by itself to start a Codex clock seems based." It works: on 2026-11-23 the week was running 37 seconds after the request.

- One request starts a clock. The daemon sends no other for ten minutes, since a reading can lag. If a newer reading still says that nothing runs, it asks again after 10, 20 and 40 minutes, and so on up to 6 hours.
- The request goes to that account or nowhere. It leaves no conversation, and its failure marks nothing.
- An account with a refused login, one that is [for pinned sessions only](#pinned-sessions-only), and one that the provider is refusing get none.
- `SUBROUTER_SELF_START_WEEK=0` turns it off.

## What keeps an account out

An account takes no new conversation, whatever its budget, when one of these holds:

| Condition | Detail |
|---|---|
| A limit is spent | Any window at 100%, or a 429 that says so. [Haiku](#haiku-and-the-other-models) is the exception. |
| The login is dead | Refused or revoked. A store that gives no answer is [not a dead login](logins.md#no-answer-is-not-a-dead-login). |
| Its owner keeps the rest | [Below](#what-an-owner-keeps-back). |
| Its five-hour window is nearly empty | Under 5% left, or it would be empty before it refills at the present rate. |
| Its queue is full | [Below](#requests-at-once-on-one-account). |
| It is for pinned sessions only | [Below](#pinned-sessions-only). |

**The last percent of a week is spent.** The 5% is about a five-hour window and about nothing else. The owner, 2026-11-03: "I want that last 5%". Anthropic had stopped sending a five-hour window for its largest plans. The week was read in its place, and an account with 4% left and two hours to go was refused until it rolled. A window that is not reported is no limit, and never a stand-in for another one. A daemon decides all of this for its own accounts, and the others take its word.

### What an owner keeps back

`SUBROUTER_RESERVED_ACCOUNTS` keeps a share of an account's week for its owner, 5% unless it says otherwise. It is a hard line: no conversation starts there, and a warm one leaves (the owner, 2026-09-24). It is judged on the week as last measured. A reading from before the roll does not hold anyone out of a fresh week.

In the last 24 hours before the roll nothing is kept, because the roll wipes it. The owner, 2026-10-29: "the 5% main account holdout--can you turn that holdout feature off for the final 24 hours?" The price is that the owner has no way in on that account on that day if everything else is spent. The line is back with the new week. The 24 hours count to the roll of the week, also for a Fable turn.

A pin on such an account is refused once and for good, with the reason and the time of the roll. The line does not end between two tries. A client that is told to try again asked 13 times in 4 minutes and would have asked for hours (2026-11-22).

### Pinned sessions only

`SUBROUTER_PIN_ONLY_ACCOUNTS` names accounts that serve only a request that asks for them by name. The owner approved it on 2026-11-23 to measure one account undisturbed, "with a switch so it takes pinned sessions only".

The pool leaves such an account alone in every way: no new conversation, no fallback when all else is spent, no conversation from a box that is down, no start of its week, no probe, no automatic claim, no part in the pool's figures, and never the account that `sr claude run` starts on. A conversation that is on it without a pin leaves. Its readings and claims by hand go on. Each new way to place or send something has to leave it out as well.

## Fable, Opus and the rest

Only Fable has a limit of its own on Claude. A Fable turn spends the Fable meter and the week. An Opus or Sonnet turn spends the week alone. A full Fable meter costs half a week, by 22 claims.

**A model without a limit of its own shows none** (the owner, 2026-09-27). An invented meter at 0% used does harm: accounts that could not be asked had no such meter, counted as empty, and took 0 of 120 Opus requests with a week unspent.

### Fable before Opus

A Fable turn looks for Fable on every account of every machine. Only when none has any left is it answered by Opus, and then its conversation stays where it is. The order matters. With the look elsewhere second, one laptop turned 371 Fable turns into Opus in five hours while a box had 80% of a Fable meter left (2026-11-29).

- The Opus it becomes is one name in the code, the newest, and it is set by hand. Opus and Fable versions do not come out in step, so a version number copied from the one to the other named an old Opus.
- Opus does not read Fable's earlier thinking. The provider leaves it out.
- When Fable comes back somewhere, the conversation's next Fable turn moves there, on a cold cache.

### Opus and the week that Fable needs

When Opus empties a week, the Fable that is left there is lost. The owner decided three times for keeping it: on 2026-11-12, that Opus turns "should preferentially be using those" accounts whose Fable is spent; on 2026-11-24, that work which is not Fable goes where Fable is out and week is left; and on 2026-11-29, asked whether Opus should stay off the share of a week that unspent Fable needs whenever another account can take the turn: "1) yes".

The budget model has no term for this. It ranks an Opus turn by the week alone. In the simulator that loses no Fable: up to twice the recorded demand neither ranking refuses any Fable work, at three times it the model refuses 3.0 weeks of it and the older ranking 3.8, and at four times 8.5 and 8.8. Nobody has counted it on a live pool. If Fable is lost there, what it needs belongs into the model as budget that an Opus turn does not see, and not as a rule beside it.

### Haiku and the other models

Anthropic serves Haiku on a week that it refuses to the three large models (measured on one account, 2026-11-30). Claude Code uses it for titles, summaries and web pages, so a spent week must not stop it. So a full reading of the week does not refuse such a model. Only Anthropic's own refusal of it does. What those answers say about the week is not learned. They read 99% on a week that was spent, and the next Opus turn was sent there for nothing.

## Many conversations at once

**To choose is to count.** A conversation counts on its account from the moment it is chosen, and one choice is made at a time. The owner, 2026-11-29: "I say yes to burst fix". Before, a conversation counted once its request was under way. Twenty that started together all read the same account as nearly free, and all went to one that was to take four, directly and through a box.

- The daemon that has the account has the last word. It judges and counts in one step, so two others that choose at the same moment cannot overfill it.
- The chosen place counts until the turn ends, and moves with the turn when another account serves it.
- No conversation counts twice, once as chosen and once as running. A warm conversation's turn chooses nothing, and counts once it is under way.

## Requests at once on one account

A gate limits how many requests run at once for one model on one account. The rest wait.

- **The number can change while the daemon runs.** The owner, 2026-11-19: "6 feels kind of tight, honestly. Maybe it's not, but I want to start tracking this, and I want to make that number something that we can change dynamically." `admission.json` beside the session store holds it and is read every two seconds. A damaged file changes nothing.
- **It tunes itself.** The owner, 2026-11-19: "I want self-tuning". The limit rises by one each half minute while turns wait, up to 64 on Claude, and falls by a quarter at a 429 that is not about quota. Codex keeps the number it is given.
- **It is logged.** Each minute with work leaves a line with what ran, what waited and for how long, so that a number can be chosen from the record.
- **A long queue closes the account to new conversations.** The owner, 2026-11-19: "over like a quarter of the way to the cap, we just say no more ... This one will not take more". That is 16 of 64. Those already there stay and wait. It closes the whole account, because one Claude Code session runs several models.

On the day of these rulings a fixed limit of 6 had 28 to 54 requests waiting on one account, refused 1,778, and kept the others for 40 to 120 seconds.

## Paid use comes after plans

An API key has no window and no budget that is lost, so it comes after every plan that may take work. It is used while a plan still has quota that its five-hour window holds back.

A Codex seat that is billed by use has a spending cap and no week. The cap keeps work off when it is reached. It never pulls work on, because money that is not spent is not lost. To prefer billed use would be a decision for its owner. No saved reset lifts such a cap. The budget model reads the seat as an account that nobody has a reading of, so the seat goes before plan accounts whose conversations will use all they have.

## Readings

For Codex they come from the usage answer of each ChatGPT login, and for Claude from Anthropic's usage page and the headers of each answer. An API key has no window. Its spend comes from OpenAI's organization usage, with a stored `sk-admin-` key. Reading usage never touches your own logins. The rules, each paid for once:

- **No reading is neither empty nor full.** An account that nobody can read comes after those known to have room and before those known to be full. A sweep that asked Codex's address about Claude accounts got a 401 for each, scored all of them as empty, and refused traffic with every account full.
- **A reading goes stale** after 15 minutes, and at the moment its window rolls.
- **A window is known by its length, never by its name.** Codex has sent its week as `primary` and as `secondary`.
- **Reading a status changes nothing.** On 2026-09-28 each look at the status page put off the refresh that clears the router's own estimates. The more often a box was watched, the fuller it seemed to be.
- **A guess does not go into a measurement.** Each request once took 2% off an account until the next reading, about 200 times its real cost. Four requests made an account that could take three conversations look as if it could take one (2026-10-10).
- **What a model can use is worked out from the account and never kept as a copy.** Each new fact about accounts was forgotten in the copy at least once. In one such case no account of a box was ever offered for Fable (2026-10-10).
- **Fable's meter is the row that names Fable** in the list of limits, which is the one Claude Code shows. A row that cannot be read is left out, and the rest still counts.
- **A saved reset with an unknown expiry or kind is left out,** or it would look like the first budget to be lost.

## The older ranking

Without `SUBROUTER_BUDGET_ROUTING=1` a new conversation goes to the first account by this list: Fable is not held back there; its week has not started; it drains, the soonest roll first; it is chosen for a saved reset; the most weekly pace, which is the share left over the time to the roll. Fable is held back where an account's week is down to what its Fable meter still needs, half a week for a full one, until 24 hours before the roll. An account drains in its last 24 hours, or up to 72 hours early when its measured burn would leave over 5% unspent, and takes 1 to 4 conversations then, or up to 20 to finish in time. One 429 that is not about quota holds it at 4 for 15 minutes. An account of this machine counts double for an agent on this machine.

### Whether to turn it on

Turn the budget model on at every machine or at none. With one machine on it, Codex does worse than with none, because the other still holds an account to four conversations on its last day.

**A small pool gains nothing.** This is the share of the most possible work that was served:

| Pool and demand, against what it refills | Older ranking | Budget model |
|---|---|---|
| 2 Claude Pro, 0.9x | 82.5% | 81.5% |
| 2 Claude Pro, 1.6x | 87.1% | 87.7% |
| 4 Claude Max 5x, 0.9x | 98.5% | 98.3% |
| 4 Claude Max 5x, 1.6x | 98.1% | 98.8% |

## See a decision

Every placement says why, in the words of the ranking itself. A second explanation beside the ranking would drift from it.

- `srq pool --why` prints one line for each account in the model's order, such as "loses 3% of a week in 15h, when its week rolls".
- `srq pool` prints each account's meters, verdict and running conversations. `sr status` prints the verdict in its `Status` column.
- `http://127.0.0.1:31415/_subrouter/pool` is the ranking as a page.
- `srq serving <session id>` names the account that serves a conversation.
- When no account can take a turn, the log line `account selection failed` names each one with its reason, read at that moment.

The daemon also counts where conversations went. Before it did, one account served all of a pool's Codex traffic for five hours, and it was found only afterwards (2026-08-18).

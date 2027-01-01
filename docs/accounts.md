# How an account is chosen

Subrouter answers two questions for each request. Does this chat have an account already? If not, which one should take it?

The first answer protects the prompt cache. A provider remembers the text of a chat for a while, on Claude for up to an hour, and only for the account that sent it. Reading it again is then cheap. A chat that moves has to write all of it again. The second answer spends budget before it is lost. The weekly limit of a plan starts again at a fixed time, and what was left of it is gone.

## A chat stays where it is

A chat that had an answer within the last hour keeps its account, whatever the order says about new ones. The hour is a setting, `chat_stays_warm`. A chat moves for these reasons only:

- Its account cannot serve it: a limit is spent, the login is dead, or its machine is gone ([Several machines](machines.md)).
- What is left of the account is what you [keep back for yourself](#keep-a-part-for-yourself).
- On Claude: you switch it to another model, such as from Fable to Opus. The provider keeps a cache for each model, so the new one has none anywhere, and a move costs nothing. Go back to the first model within the hour, and the chat goes back to the account that has its cache.

A chat that was quiet for longer than an hour is placed like a new one.

Trouble that passes should move nothing: a short "too many requests", an overload, a lost connection. [Running and updating](running.md#when-something-is-away) says what happens then. There is one exception. When Codex says twice in a row that the model is at capacity on an account, a chat of up to 32,000 tokens moves.

## Which account a new chat gets

**What is lost first is spent first.** Budget is lost when the week rolls, or when a saved reset expires. The first line that separates two accounts decides:

1. The one that you named when you started the chat, or that you [put first](#say-it-yourself). One that you have [go last](#an-account-that-goes-last) comes after all others with room.
2. The one that has to be started first. Take the time when its budget is lost. Where there is a five-hour limit, what is left cannot be spent at once, so subtract the hours that it takes. The earliest result goes first. A Codex Pro has no such limit and counts as if it had a Plus account's, so the two are spent in step.
3. Of two in the same hour, the one with less left. It reaches its limit, and the other keeps its room.

Weeks that end in the same half of their last day are one group. Their accounts share the new chats by what each has left, so fewer chats have to move when one is spent.

An account whose saved reset is lost first counts double, unless something is lost within a day. An account that nobody has a current reading of comes after those that are known to have room.

After every plan come the credits of a Codex account, then a Codex seat that is billed by use, then API keys of Claude and OpenAI and the extra usage of a Claude account, and last Azure. Fable goes to Bedrock before any key. The seat costs money too, and needs no word. [What comes after it](providers.md#a-paid-way-out) is not used beside a plan before you have said so. A chat that went past the plans goes back to one once it has room.

### How many chats an account takes

| Plan | As a rule | At most |
|---|---|---|
| Claude Max 20x, Codex Plus, Pro 100 and Pro 500 | 16 | 64 |
| Claude Max 5x | 4 | 16 |
| Claude Pro | 1 | 4 |
| Codex Pro 200 | 15 times as many as Plus | |

Where there is a five-hour limit, two things decide how much it counts: how many five-hour windows are left until the week ends, and how much of the week is left. With enough windows to use up the week, an account takes only as many chats as its window carries until it refills, and the others go to an account with more room, such as a Codex Pro, before the limit is met. Once the week needs every window, the account goes first and may run into it.

The rule holds until it would leave some of the week unused, or would spend it too early. Then the number becomes a target: as many as use up what is left just before the week ends, and one at least. A chat counts from the moment it is placed, so twenty that start together spread out.

Claude may refuse so many at once. Three such refusals of different chats within five minutes lower the number to three quarters of what is running, and not under 8. After ten quiet minutes it climbs again. Nobody is moved for it.

What a chat spends is measured on Claude, from the last hours of the weekly meter. On Codex it is assumed: 0.015 of a week each hour.

### Requests at once

A second limit counts requests and not chats. An account runs up to 64 at once for each model, and the rest wait in a line. When a provider says that it is too much, a quarter fewer run than ran then. Two quiet minutes later it is one more again, and then one more each half minute. An account with 16 in its line takes no new chat.

### Change the numbers

`sr config` lists each of these numbers with its bounds and what it does. A change counts within two seconds, and nobody is cut:

```bash
sr config set chats_per_account 24          # the 16 of the table. Smaller plans follow
sr config set most_chats_per_account 40     # the 64
sr config set turns_per_account 12          # requests at once
sr config unset turns_per_account           # back to the default
```

## What keeps an account out

An account takes no new chat when one of these holds:

- A limit is spent.
- The login was refused.
- Less than 5% of a five-hour limit is left, or it would run out before it refills. This is about the five-hour limit alone. A week is spent to its last percent.
- 16 requests wait in its line.
- What is left is what you keep back.
- It is for pinned chats only.

`sr status --why` prints the plans of the pool in this order, with the reason beside each. Accounts for pinned chats and API keys are not on that list.

## Subagents

A subagent of Claude Code gets an account of its own, as if it were a new chat. It has its own prompt and so its own cache. If it stayed with its session, a session that starts many would empty one week. A fork is different: it starts from the whole text of its session, so it stays where that is cached.

## Fable, Opus and Haiku

Fable has a weekly limit of its own beside the limit that all Claude models share. That gives three rules:

- **Fable first, Opus last.** A Fable request looks for Fable on every account of every machine. Only when none has any left is it answered by the newest Opus. When an account has Fable again, the chat goes back to it.
- **Opus leaves room for Fable, as far as Fable runs short.** A Fable request needs the week too. So when Fable is being used up faster than it comes back, new Opus chats go to accounts whose Fable is spent. While nobody uses Fable, this changes nothing. The program measures it every half minute. `sr config set spare_scarce_models on` keeps the room always, and `off` never.
- **Haiku goes on after the week is spent.** Anthropic still serves it then ([What we measured](what-we-measured.md#haiku-is-served-on-a-spent-week)). An account with a spent week is the last choice for Haiku, but it is one.

## A Codex week that has not begun

A Codex week begins with the first request, and not at a fixed time. Until then a full week lies there, and its clock does not run. So such an account gets the next new chat. The daemon can also begin the week itself, with one tiny request on that account. That is off until you turn it on: `sr config set start_codex_weeks true`.

## Say it yourself

| You want | Type |
|---|---|
| New chats on one account first | `sr claude first home`, or `sr codex first you@example.com`. It ends when the week rolls. `--until 18:00` or `--until 3h` names another time, and `--until empty` lasts until the week is spent, seven days at most. `--off` ends it at once |
| Chats that begin on one account | `sr claude home`. They and their subagents begin there for as long as it takes chats. Once it has run out they go on in the pool, and stay where they went |
| One chat on one account, and nowhere else | `sr claude proxy --account home`. It never moves. When the account is spent, you get the provider's refusal |
| An account that only such pinned chats use | `sr config set accounts.home.pinned_only true` |
| New chats on an account only when no other has room | `sr config set accounts.home.last true` |

### An account that goes last

This is for a machine with a thin line up and [boxes](machines.md) beside it. A chat on a box's account sends only what is new over that line. A chat on this machine's own account sends all of its text and pictures to the provider each time a thread begins anew.

With `last`, new chats and subagents go first to every other account that has room, or that nobody has read lately. They go to `home` when no box answers or none has room. Only accounts whose chats already use all that they have come after it. A chat waits for a box that is only slow, up to `wait_for_boxes`. A chat that runs on `home` stays there. An account that you name for a chat, or put first for a time, still goes first.

**The price:** what is left of the week of `home` is lost when it rolls. `sr config unset accounts.home.last` ends it.

### Keep a part for yourself

`sr config set accounts.home.keep 0.05` keeps 5% of the week of `home` for you, for your own use beside Subrouter. No chat begins there once only that is left, and those that run there leave. Nothing is kept in the last 24 hours before the week rolls, because it would be lost (`last_day`).

## See what it did

| Question | Command |
|---|---|
| What is left, and until when? | `sr status` |
| Which account is next, and why? | `sr status --why` |
| Where is this chat, and why? | `sr status <the first eight characters of its id>` |
| Do I spend fast enough? | `sr plot`. 1× ends the week at exactly 100%. A large plan counts by its size there: a Codex Pro 200 as much as 15 Plus accounts |
| What did each account give, and what was lost? | `sr stats` |

[How several machines choose one account](design/offers.md) goes on where this page ends.

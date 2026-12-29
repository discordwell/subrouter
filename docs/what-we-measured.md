# What we measured

The providers do not say everything about their plans. This page has what we found out by using several of them at once. Each finding has its date and how it was measured, because all of it can change on any day. The accounts were Claude plans of the largest size, unless it says otherwise, and Codex plans.

## What a saved reset gives back

| Kind | Before | After | When, and how often |
|---|---|---|---|
| Claude, week | week 100% used, Fable 79% | both 3% or less. The week still ended at the same instant as before | 2026-11-23, by hand. Four more by the next day, all alike |
| Claude, Fable | Fable 100% used, week 97% | Fable 0%, week 47%. The same end | 2026-11-24, once |
| Codex | week 100% used, five days to its end | 0% used. A whole new week, which had not begun yet | 2026-12-21, once |

Read from the provider's usage page just before and just after.

So a Claude reset late in the week gives you a full week and little time for it. A Codex reset gives you both, but throws away what was left.

For a moment after a Codex reset, OpenAI's page can still show the old week. Do not use a second one because of that.

## Haiku is served on a spent week

On 2026-11-30 the usage page of one account said that its week was 100% used, with three days to go. One request each:

| Model | Answer |
|---|---|
| Haiku | 200, with the remark that the week is 99% used |
| Opus 4.8, Sonnet 4.5 | 429 |

Claude Code uses Haiku for titles, for summaries and to read web pages. All of that can go on.

## What Fable costs of a week

**A full Fable limit costs about half a week.** Whoever uses nothing but Fable has half of the week left when Fable is spent.

- A Fable reset gives back what Fable had taken from the week. In 22 resets that came to half a week for a full limit (December 2026).
- On accounts that did almost nothing but Fable, the week rose by 0.48 to 0.57 of what the Fable limit rose, over 6 and 24 hours (2026-11-30).

## A five-hour limit slows a week down

A full five-hour window holds only a part of the week. So it takes about a day or longer to spend a full one:

| Plan | One window holds | A full week takes at least | Measured |
|---|---|---|---|
| Codex Plus | 0.159 of a week | 31 hours | 18 windows, December 2026 |
| Claude Max 20x | 0.22 of a week | 23 hours | one window, 2026-12-22 |

Since about 31 October 2026 most large Claude plans have shown no five-hour limit at all.

## How long a login lives

**A Claude login ends about four weeks after you sign in,** however much you use it and however often it renews itself.

- One login was timed from its sign-in to its end. It lived between 25 days 20 hours and 28 days 14 hours (December 2026).
- In the month before 22 December 2026 nearly every Claude account on two servers ended in that way, and was away for 1 to 18 hours until somebody noticed.
- Claude Code knows the date and says that a login may end up to three days before it.

## How two programs share one login

A login has a token that works once. Whoever uses it gets the next one, and the old one is dead. So two programs that renew the same login end it, unless they take turns.

Claude Code does take turns, with others of its kind. Watched on 2026-11-30 with version 2.1.332:

- It renews five minutes before the token ends. That takes about 0.2 seconds.
- Before that it makes two folders as a sign that it is at work: `.oauth_refresh.lock` inside its settings folder, and `<folder>.lock` beside it. A sign that nobody has touched for 60 seconds counts as forgotten.
- When it finds the sign of another, it waits. A program that kept the sign fresh for 25 seconds held it off for all 25.
- When its own renewal is refused, it wipes the login out of the store. Whoever else uses that store has lost it too.
- While it writes the login it holds a third sign, `.storage-write.lock` in the same folder.

So another program can share a login with Claude Code, if it makes the first two folders before it renews, then reads the login again, and holds the third while it writes. Subrouter does that. From 26 to 28 December 2026 it renewed 177 Claude logins on three machines, and none was lost.

## What moving a chat costs

- The cache of a chat belongs to one account and one model. It lives for an hour, and for a subagent mostly five minutes. A chat that moves writes all of its text again. At the list prices of December 2026, writing costs 40 times what reading costs for Opus 5.6, and 80 times for Fable 5.2.
- With a token in `ANTHROPIC_AUTH_TOKEN`, Claude Code asks for a cache of five minutes. Until we set `CLAUDE_CODE_PROMPT_CACHE_TTL=1h`, not one request through Subrouter had used the longer one (2026-09-24).
- A subagent has a prompt of its own. On another account than its session's, its first request costs at most 11,000 tokens more (2026-12-21).

## What a running chat uses

Between 0.004 and 0.040 of a week each hour, on the largest Claude plan. From 19 to 21 December 2026 it was 0.012 to 0.040, and the day after 0.004 to 0.007, when most were subagents. It differs so much from day to day that Subrouter measures it all the time.

## When a Codex week begins

With the first request after the last one ended, and not at a fixed time. On 2026-11-23 one tiny request was sent on an account whose week had just ended, and 37 seconds later its clock ran. An account that nobody uses keeps a full week, but its next one comes later for each day that you wait.

## What Subrouter itself costs

Its own work is under 1% of the time until the first word of an answer: 14 to 19 milliseconds of processor time for each request, against 2.8 seconds (a laptop's log, 24 to 28 December 2026). A request that goes to another machine and back takes about a tenth of a second more. What you can feel is waiting, when a box is slow or a line is thin.

[The front](design/front.md) has measured how long Claude Code and Codex get by while the network is away.

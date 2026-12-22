# How saved resets are used

A provider sometimes gives an account a saved reset: one claim, and a spent limit is empty again. A claim cannot be undone, and a reset that nobody uses is gone when it expires. Subrouter knows every reset of every account and can claim them by itself, so that each one adds as much work as it can. The owner, 2026-11-22: "the idea is that subrouter handles all your account resetting for you", and "maximize the value got from each reset".

The kinds are one table in [`reset_kinds.go`](../../internal/accounts/reset_kinds.go).

## The kinds of reset

| Kind | Gives back | The week's roll | Known from |
|---|---|---|---|
| Claude, week | The week whole, and the Fable meter with it. What was left of the week is lost. | Stays | Five claims by 2026-11-24 |
| Claude, Fable | The Fable meter, and the part of the week that Fable had spent. Nothing is lost. | Stays | A claim of 2026-11-24: Fable from 100% used to 0, the week from 97% to 47% |
| Codex credit | The limits of the account. What was left is lost. | Taken to start again at the claim | Assumed. No claim on record has settled it |

What a claim adds follows from the roll. A reset that keeps the roll gives back what was used, and that can be spent only until the roll. One that starts the window again skips the wait to the roll and throws away what is left.

A Claude account holds at most one week reset, and any further ones are Fable resets behind it. Anthropic uses the week reset first and then the Fable resets (the owner, 2026-11-22). Only the reset that Anthropic names next can be claimed. So an account that is out of Fable and has a week reset next waits until its week is spent. Codex credits are used in the order of their expiry.

A provider can bring out a new kind on any day. A reset of an unknown kind, or one whose effect on the roll is not known, is shown to people and left to them. It is never claimed automatically, never dropped from the list and never guessed at.

A usage answer that says nothing about resets means "not read". It never means "none", and it never removes a reset that an earlier answer named.

## When a reset is claimed

There are two moments: an account is at its limit, or its reset is about to expire. Only the daemon that holds the account's login decides, and it never decides for another machine's account.

There is no cap on the number of claims, and no list of accounts that are left out (the owner, 2026-11-23). An account for pinned sessions only is not part of the pool, so its resets are claimed by hand. A dead login claims nothing.

### At the limit

**Under 1% left.** At a limit, a reset is claimed only while the account has under 1% left on the meter that the reset gives back: the week for a week reset or a Codex credit, the Fable meter for a Fable reset. The owner set this on 2026-11-23, "for my comfort", and it stays until the owner takes it away. The provider's own refusal proves it, even where the last reading said 95% used, and so does a current reading. A meter that nobody has read proves nothing.

A five-hour limit is no reason to claim. That window is back within five hours, and a Codex claim would throw away what is left of the week.

**The conversations stay.** An account is claimed under its running conversations, and they go on there with their caches. Running work is not moved off (the owner, 2026-11-22), and a claim comes under 1% "so that you don't bust [cache], so that the account continues" (the owner, 2026-12-21).

**Fable does not wait for the week.** A Fable reset is claimed whatever is left of the account's week. The owner, 2026-11-24: "it should not matter how much Opus is left. It's just: do we have a Fable reset, is Fable out, and is the week in a reasonable time?"

### Only when the pool needs it

A reset is extra budget, and extra budget adds work only when there is more demand than the weeks can serve. The owner, 2026-11-22: "only reset if we are over burn rate, or the second derivative is taking it well over 1.0 to 1.1". A burn rate of 1.0 spends the budget exactly as fast as the weeks last.

A reset that will soon be lost is not held to this. Once its expiry is near, or comes before the roll, a conversation at the limit is reason enough.

The burn must be measured on the accounts that can still spend. An empty account burns nothing, so the plain average of the pool reads lowest exactly when the pool is short.

An answer that sits at the bar must not flip with each reading. On 2026-11-23 three daemons read 0.98, 1.02 and 1.04 within one minute, and gave two different answers.

**An empty account with no conversation on it counts too.** Nobody places a conversation on an empty account, so nothing on it can ask for its reset. On 2026-12-22 a Codex account sat spent with 113 hours to its roll, in a pool where one account was open and answered turn after turn with a 429. A claim then would have added 0.67 of a week, and one in the last hour 0.10. The owner, 2026-12-22: "unblocking all my accounts and working at capacity". Such accounts are claimed one at a time. The next waits until the last has taken work, so demand that stops costs one reset and not all of them.

### Not shortly before a free refill

A roll gives the meter back for nothing. So no reset is claimed at a limit when the roll is near. The owner, 2026-11-24: "it shouldn't be firing automatically for anything with under 24 hours left". That day a Fable reset good until March had been claimed 6 hours before the roll, because the account had burned fast and so the claim looked worth a quarter of a week. A fast burn makes nearly any claim look good. The hours to the roll do not.

**The side with more time gets the fresh week.** Near the roll, a reset is claimed only when less time is left between the roll and its expiry than before the roll. The owner, 2026-12-21, of a claim 20.5 hours before a roll with 61.5 hours after it: "we shouldn't be doing that by default ... then we have 2 days to use the whole thing versus half a day". With equal times it waits. Waiting loses nothing, because the last hour before the expiry still claims whatever was used.

**Near means less time than a full week takes to spend.** That is 24 hours, or more where a five-hour window slows the account down. The owner, 2026-12-22, of that window: it "limits how fast you can spend it down that changes the 12 hour rule to a 25 hour one". On a Codex account with such a window it is about 31 hours.

A roll that is not read claims nothing at a limit, since nobody knows how near it is. The roll is checked again on the reading just before the claim is sent.

### In the last hour before it expires

A reset that is about to expire is claimed, whatever is left of the week. The owner, 2026-12-21: "If it's not automatically claimed, we 100% want to be claiming it right before expiration". It needs no request, no conversation, no need of the pool and no 1%.

- **An hour, and not less,** because a claim that sent nothing is tried again after ten minutes. An hour holds six tries, and an outage of 50 minutes leaves one. More than an hour costs budget: what is spent after the claim is not given back.
- **It must add at least 1% of the meter.** A Codex credit on an account that is behind its pace would throw away more than it skips, so it is let go.
- **A missing reading is no reason to let it lapse.** The claim reads the account first, as every claim does.
- **When the roll comes first,** the claim waits for a reading after the roll and gives back what was spent since.
- **Accounts that expire together are claimed one after another.** The pass goes by the list of accounts and not by the last usage page. A claim empties that page, and a daemon that nobody asked for usage would claim one reset and stop.
- Conversations on such an account do not wait for the claim, because it still serves them.

A daemon that is down or asleep for that whole hour loses the reset. Claim by hand before you close a laptop.

## Which accounts are led to their limit

A reset is worth something only on an account that is empty. So with resets in hand "the aim is to load, not to balance. Pick which accounts will be reset and load work onto them. A little balancing is fine" (the owner, 2026-11-22). Spreading work evenly brings every account near its limit and none to it. Only new conversations are led, never running ones.

- **A reset that is about to be lost comes first.** Accounts with an expiring reset get "a higher priority until reset", on whichever machine they are, and once under a quarter of the week is left they are emptied first (the owner, 2026-10-15). About 24 hours before the expiry their holders are loaded hard, "so the resets get used" (the owner, 2026-11-22).
- **Codex: one account at a time.** "Pick one account, burn it to the ground, use its reset, then pick a new account" (the owner, 2026-11-22). An account that has just rolled usually looks better than one that is half spent. Changing over at each look leaves half-spent accounts behind.
- **Fable: one or two accounts at most.** Fable resets last for months, so nothing presses. The owner, 2026-11-28: "I think we need to be less aggressive about choosing things for Fable", and "we can choose one or two for Fable I guess".
- **Fable has to run out before the week does.** An account is loaded with Fable work only while it has as much left of its week as of its Fable meter. The owner, 2026-11-28: "its Fable usage is staying ahead of its Opus usage so it can end the week with Fable 100% out and then we can use the reset". While that holds, "that's totally fine" for Opus work on the account. On that day an account with 7% of its week and 49% of its Fable meter was chosen. Its week ran out within half an hour, no Fable reset could be claimed, and five conversations moved at once with cold caches.
- **Opus goes where Fable is already out.** "We should be prioritizing chats where we're out of Fable but still have some Opus" (the owner, 2026-11-24). It uses a week that Fable work cannot use, and keeps Fable elsewhere.

Under real load the week moves almost as fast as the Fable meter, because conversations on Fable run Opus subagents on the same account. Fable alone costs about half a week for a full Fable meter.

## How a claim is sent

**The daemon that holds the login claims.** A claim needs a live token, and a second process that renews a Claude login ends it for the first. A command only asks that daemon. A claim that gets a 401 reports it, and renews and repeats nothing.

**One code path sends every claim,** by hand or automatic, so that each follows the same protocol and is recorded the same way.

**The claim reads the account first, or uses a recent answer.** Two reads of Anthropic's usage page a few seconds apart draw a 429 for that login. On 2026-09-29 that made the owner's first two claims fail. So a claim goes by the last answer when it is under 30 minutes old, was read with the same token and after the last claim. A refusal in an old answer is read again. A claim that was decided on a reading, and not on a refusal, reads the meter live, because the week may have rolled since.

**It spends the reset that was judged.** If the provider offers another one next, nothing is sent.

**A 429 on the way is waited out** within one budget, and the claim is sent again under the same request id. The command waits longer than the daemon does. When it gave up first, claims that had landed were reported as unknown.

### Never twice

A reset is claimed at most once. The record of a claim is on disk before the claim is sent, so the next process after a restart or an update knows of it.

- **Only a reading that shows the meter back settles a claim** that may have reached the provider. A later reading is not enough by itself. If it still shows the meter spent, the provider may only be late. For a claim made at 40% used, back means half of that or less, since the old figure would otherwise pass as proof.
- An answer that leaves the result open is settled in the same way, and never by a second try. This can cost a reset whose claim did not land in its last hour. A person can still claim it by hand.
- At least ten minutes lie between two automatic claims on one account. A claim that the provider refused does not run again at every look.
- A daemon that is leaving starts no claim, and one that has started finishes.
- Automatic claims are the only thing that spends resets by itself. Where they are on, no other mechanism spends Codex credits.

### Turns that wait for the claim

A turn that meets the limit waits while the claim runs, and so does every turn that arrives for the account meanwhile. To the client it is a slow answer. The wait ends after 3 minutes for Claude and 1 minute for Codex. It has to stay under the time that the client, and every program between, waits for the head of an answer. When the claim fails or takes longer, the turn is served as if there were no reset.

The provider's word that the reset was used is enough to send the waiting turns to the same account. The usage page often refuses the read right after a claim. On the first automatic claim, on 2026-11-23, it did, and by the rule of that day every waiting turn would have moved. A wrong guess costs one refused request, and a turn is sent again only once.

Some turns cannot wait: one on a Codex socket, a pinned turn, one that another machine forwarded, and one whose answer has begun. The claim still runs, for the turns after them.

### After a claim

**An account is read again at once after a claim.** The owner, after the first automatic claim on 2026-11-23: "once a rate limit claims it should trigger an immediate usage check update". When the provider refuses that read, the next one goes out as soon as the provider allows it and never sooner, since asking early can only lengthen the wait.

**Until a reading comes, the account shows what the claim itself proves.** The reset is gone from its list, and what depended on it ends at once. A meter that was given back is unread, and no older figure stands in for it, not even one that arrives late with the answer to an earlier request. No further claim goes by such a list, because it is not a reading. After the first automatic claim the account showed wrong or missing figures for about an hour, and it was still ranked as the holder of a reset that it had used.

**A figure belongs to the moment its request was sent,** and never to the moment it was looked at. A cached figure read against a later clock once moved an account's roll by a minute at each look, and its measured burn read zero.

### What each claim teaches

Every claim that a daemon makes is written to `usage-history.jsonl` with the meters and the roll before and after it. That record turns assumptions into facts. When a claim contradicts the table of kinds, the daemon logs a warning, and the table changes in the next build and not by itself.

## A claim by hand

`sr claude reset <name or email>` and `sr codex reset <name or email>` spend one saved reset of one account. The owner, 2026-09-29: "it should just be one command, no confirmation". The rules for automatic claims do not hold a person back.

- **It asks y/n only when much would be wasted:** more than 10% of the week is left, or the week rolls within a day. "Otherwise just do it" (the owner, 2026-10-01). A week that is not read counts as waste. Without a terminal it needs `--yes`.
- A Codex credit may be claimed by hand at any time (the owner, 2026-09-29: "sure"). A Claude reset may be claimed early too. Commands that choose an account themselves spend a credit only at a limit.
- The account is named whole. A near miss gets a suggestion, and nothing is sent.
- `--dry-run` is for tests, and no help or error text names it. Do not invent words, hints or refusals that the other commands do not have (the owner, 2026-10-01).
- It works through a box's public address when public admin is on: "make them work over public admin" (the owner, 2026-09-30), since a box's reset could not be claimed while the tailnet was down. Only a named admin token can do it. A leaked one can spend every reset the box holds, and revoking it is the remedy.

An agent never claims a reset, and never turns automatic claims on, unless the owner of the account asks for it.

## Turning automatic claims on

A new daemon only logs what it would claim. The owner of the accounts turns claims on, and can turn them off again. The owner, 2026-11-23, asked for this order: watch first, then claim. The setting is `SUBROUTER_AUTO_RESET`, for each daemon by itself.

## What a person sees

- Every reset is shown with its kind, its count and its expiry. An expiry that was not read says so and never reads "no expiry". The dates of Codex credits are on a list of their own, which is read at most once an hour.
- `sr status` has a column for resets on the Claude and the Codex table (the owner, 2026-09-29). It does not say which accounts are chosen for a reset, because that confused more than it told (the owner, 2026-12-21).
- Each decision about a claim gives its reason in words and is kept with the account, a decision not to claim included.
- A claim has one of three ends: claimed, failed, or may have landed. The last one is never shown as a failure.
- A reset that is known only from the claim before it is marked, until a reading confirms it.

## What the providers do not document

The Claude claim copies the request of Claude Code, and Anthropic has not published it. It can change on any day.

- The saved resets come with the usage page only when it is asked for them by the program name `cedar_ember`. The plain page answers nothing, which is easily read as "none".
- Anthropic judges a claim by the client and its version, so the daemon presents Claude Code's own `User-Agent`. When it wants a newer version, set `SUBROUTER_CLAUDE_CODE_VERSION`. When it refuses the client itself, nothing is spent and the reset can be claimed on claude.ai. Do not pose as another client to get around that.
- The usage page limits reads for each login. A claim can be refused for a while after another one.
- A login without the scope `user:profile`, such as a one-year token, cannot read or claim resets.
- A grant says for itself whether it needs the limit, whether it is paused and whether it can be used now. One that waits only for the limit can be used at the limit.
- A Codex consume that is answered with a 4xx used no credit. One that is answered with a 5xx or not at all may have used it.

Not known yet: whether a Codex credit starts the week again, whether one is accepted while budget is left, how long Anthropic refuses reads after a claim, and what becomes of a request that is under way when a reset lands.

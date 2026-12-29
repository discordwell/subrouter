# Saved resets

Sometimes a provider gives an account a saved reset. It is a one-time refill: use it, and a spent limit is full again. It cannot be taken back, and it ends on a date if nobody uses it.

Subrouter shows every saved reset with its date. It can use them by itself. **That is off until you turn it on.** (A service that still starts with upstream's `--reset-credit-autospend spend` has it on for Codex's alone, and `sr status` says so.) Until then it writes into its log what it would have done.

## The kinds

| Kind | Gives back | When the week ends | Known from |
|---|---|---|---|
| Claude, week | the week and the Fable limit | as before | measured five times by 2026-11-24 |
| Claude, Fable | the Fable limit, and the part of the week that Fable had spent | as before | measured on 2026-11-24 |
| Codex | the limits of the account | a whole new week, which begins with the next request | measured on 2026-12-21 |

So a Claude reset gives back what was spent, and you have until the old time to spend it. A Codex reset begins a new week, and what was left of the old one is gone.

Anthropic decides the order: first the reset of the week, then those of Fable. Only the next one can be used. A kind that Subrouter does not know is shown and left to you.

## Use one by hand

```bash
sr claude reset home
sr codex reset you@example.com
```

Each uses one reset of the account that you name. It asks first when more than 10% of the week is left, or when the week starts again within a day by itself. Otherwise it just does it. If the answer gets lost on the way, the same command looks first whether the reset was used, and uses no second one.

Anthropic can tie a reset to a spent limit. All that we have seen were. Below the limit the command then says so, and uses nothing.

`sr reset` lists the resets of all accounts, the first to end first, and uses none. [For several accounts at once](codex.md#use-saved-resets-of-several-accounts) it has options, which are for Codex. In a script write `sr reset --list`: at upstream and in builds before 0.3.0 the bare word uses a reset, as `sr reset --best` does here.

## Let it use them

```bash
sr config set claim_resets true
```

It counts at once, for the accounts of this machine. Type it on each machine that has accounts. `sr config set claim_resets false` turns it off again. A reset is then used in two cases.

### An account is empty

All of this has to hold:

- Under 1% is left of the limit that the reset gives back, by the provider's own refusal or a reading of the last five minutes (`claim_under`).
- The free refill is more than 24 hours away (`last_day`). Nearer than that, waiting costs little. A reset that would end unused sooner is not held to this.
- The other accounts cannot carry the work. That is so when none of them has 1% left, as for somebody with one account, or when they are being spent faster than their weeks last. Subrouter measures that over the last hours.
- It is worth it: the account can still use at least a quarter of a week before the free refill.

A reset that ends soon is held to the first point only. Accounts that run out together use one reset, and the others wait for it, unless the pool needs them all.

The chats stay on the account. A request that met the limit waits for up to 3 minutes while the reset is used, and is then answered from the same account. One that waited for another account's reset first can wait 6 minutes in all. A Codex chat on its usual WebSocket does not wait: it goes on with another account, or shows the limit if there is none, and the reset is there for what comes next.

### A reset is about to end

In its last hour a reset is used, whatever is left of the week, if you gain at least 1% by it and the provider allows it (`claim_before_expiry`). A Codex reset throws away what is left, and that is counted. Codex does. Anthropic has so far allowed it only at a spent limit. An hour is enough for six tries, ten minutes apart. A machine that is off or asleep for that hour loses the reset. So use it by hand before you close a laptop.

### Never two for one

The daemon writes down each use before it asks the provider. If an answer is lost, or the provider's page still shows the old figures, it does not ask for a second reset until a new reading has settled what happened to the first.

Accounts for pinned chats only are left alone. Their resets are yours to use.

## What a person sees

- `sr status` has the column `Resets`. `1 left 1/9` is one reset that ends on 9 January, and `1 Fable 1/9` one of Fable. `?`, or `unknown` on Codex, means that nobody has read it yet, and not that there is none.
- `sr status home` lists each reset of an account with its kind and date, and says whether it can be used now.
- Below the table stands a line when a reset is about to be lost and only you can prevent it, with the command to type.
- `sr status home` also has the last decision about one, with its reason. In the log these lines begin with `auto reset:`.

## What you should know

Neither provider has published how another program may use a reset. Subrouter sends what the provider's own program sends. That can stop working on any day. If Anthropic refuses, nothing is spent, and you can still use the reset on claude.ai.

A Claude account that was added with a one-year token (`sr claude add`) can neither show nor use resets. Add it with `sr claude addr`.

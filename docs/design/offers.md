# How several machines choose one account

Several machines hold accounts, and each runs a daemon that judges its own. When a chat needs an account, the daemon that places it asks the other machines, at that moment, what they would give the chat. It takes the best place, its own or an offered one. No daemon ranks a copy of another one's accounts. The code is in `internal/proxy/offer.go` and `asking.go`.

## One question, one place

1. The daemon describes the turn without its body and asks every other box at once (`/_subrouter/offer`).
2. A box answers "that chat is mine" if the chat lives on it. A chat that has just changed its main model is free of its account, so then only a box says so that has served it on the new model within the hour. Then the chat goes there. If the box has only given the chat a place and nobody has answered it yet, the box says that too, and nobody waits for a cache that does not exist.
3. Otherwise the box lists its accounts for this turn. Each is a `budget.Offer`: what is left, when it is lost, how many chats share it. A reason stands beside an account that takes no new chat. The list comes from the same choice that places a chat on that box, so the two cannot disagree.
4. The daemon orders all places by one rule (`compareOffers`): first by what a turn there is paid with (the table below), then an account that takes the chat, then one where the provider has capacity, then one whose owner does not have it go last (`last` in the offer; an account whose chats already use all that it has comes after that one), then the budget that is lost first (weeks that end in the same half of their last day share the chats by what is left), then this machine's own account for an agent on this machine, then fewer chats. An account counts no more for being on the agent's own machine (the owner, 2026-12-28: "yes, agreed with the double rule"). The daemon counts the chats that it has sent to an account since it asked. Before all that comes the account that the launch of the chat names (`sr claude <name>`, the header `X-Subrouter-Preferred-Account-ID`), wherever it is, as long as it takes chats and the chat is on no other account yet.
5. It tells the winner's box to take the chat on that account (`/_subrouter/place`). The box takes it on exactly that account or refuses. After a refusal the daemon asks that box again and chooses anew, twice at most. If the turn has waited long enough, it goes by what else the box had offered.
6. It answers the turn's front with the name of that box, and the front takes the turn there. The body crosses once. The box counts the chat from the moment that it took it until its first turn is over.

If no account has room, the chat goes to one that has its number of chats already, and then to one whose five hours run low. Its box is told that this is known.

The order of what pays is the order of `budget.Standing`, whichever machine holds the account:

| What pays | Which accounts | |
|---|---|---|
| 1. the week of a plan | each subscription with some of its week left, one that runs low too | |
| 2. credits | a Codex account that is past a limit and has credits | never switched off. The owner, 2026-12-29: "codex credits came free and eventually expire" |
| 3. a seat that is billed by use | a Codex seat of a workspace that has no plan | |
| 4. an API key of Anthropic or OpenAI | those that lie on that machine | only where `pay_when_plans_are_spent` is on there, or where no machine has a plan of that provider |
| 4. as well, extra usage | a Claude account that is past a limit, and whose owner has extra usage at Anthropic with some of it left | only where `pay_when_plans_are_spent` is `extra_usage` on that machine, and after a saved reset of it that may be used |
| 5. Azure for Codex; Bedrock and then the key of its own for Fable | no accounts, so no box offers them: they serve the chats that their own daemon decides on | the same |

A chat in rows 2 to 4 stays where its cache is until a row above has room. One on credits looks every five minutes and leaves for a plan with room for all of it. One that costs money looks at each turn. Where the account lies on a box and another daemon decides, the box sends the chat back to it for each look, for money every minute.

A daemon that asks chooses as one daemon with all the accounts would. `TestWhoAsksTheBoxesChoosesAsOneThatKnowsAll` compares the two.

## How long a turn waits for the boxes

| The turn | waits for the other boxes |
|---|---|
| has a place with room, here or on a box that answered | 2 seconds in all, however often it has to choose. A turn of Fable that becomes Opus asks something new, and has 2 seconds for that |
| has none, but an account that nobody has read lately, or one with room that goes last, here or on a box that answered | 2 seconds for a box that is silent, and as below for one that is only slow |
| has none | until each box has answered, or is known to be down, for a minute at most |

- The turn goes by this machine's accounts as they stand at the moment: a reading that comes while it waits counts. When a lid opens, every reading is old, and the new ones come within seconds.
- An account that nobody has read may have a full week. If it turns out to be spent, the turn goes on as after any refusal and waits for the rest of its minute. One that is known to be full or to run low is no place yet: the turn waits for a silent box as if it had none.
- The front says whether a box is there (`docs/design/front.md`). A box that a look does not find is silent. Most silences last seconds, so a turn without a place waits for a silent box as well, until the front has known it as down for two minutes.
- The minute is the front's own: after a minute without a sign of life it gives a connection up. It is the same for every kind of turn. The owner agreed on 2026-12-27 that a Codex socket waits up to a minute.
- An account that goes last is there to spare a thin line. If a turn went to it after 2 seconds, each new chat on a full line would begin there and send all of its text over that line.
- The box that was chosen gets 4 seconds to take the chat if another place has room, and otherwise the rest of the minute. An account that goes last is no such place.
- After that the chat goes to what there is, in the order above, and at last to an account of Codex that reads as spent: only a refusal says that for sure. The owner, 2026-12-27, of credits: "those are my promotional credits! I'm fine spending those!"
- Only an answer may say that a box has no Fable left. While a box is silent and not yet down, a Fable turn is brought again and does not become Opus. A chat that did become Opus is placed as one and stays on its account. Before each of its turns the daemon asks for Fable again, and the chat goes back to it once an account has some.

A question goes over a connection that is open already, and over a new one beside it after 0.7 seconds. A gateway can refuse new connections for minutes and let open ones pass. A question that nobody waits for any more runs to its end, because giving it up would close its connection.

The log says for each choice which box answered, after how long, and how long the turn waited (`remote pool decision`, `boxes` and `waited`).

## What is still read from another box's usage page

The page (`/_subrouter/usage-status`) decides no place. It is read for `sr status` and the pool page, when somebody looks. Beside that each daemon reads it every five minutes, for three things that need the whole pool: how short Fable runs, whether a saved reset is worth its use, and the account names that Tab offers.

## Why a list, and why two seconds

A box can't say which of its accounts is best for a chat: an account whose saved reset expires counts double for an agent on the machine that asks, and once for others. So it sends them all, about 200 bytes each.

On the laptop's ordinary line of 2026-12-26 and -27, 157 chats got their place on a box in 0.67 seconds on average, with up to four round trips each. About nine in ten were through within 2 seconds. 20 more ran out of the 3 seconds that a place had then. On a line that was full, 51 of 155 did.

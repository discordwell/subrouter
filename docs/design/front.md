# The front

Several machines hold accounts. Each of them runs a daemon and is called a box here. A chat should stay on one account, because the provider keeps the chat's prompt in a cache for an hour, and only on that account.

An agent knows one address on its own machine, and the front answers there. For each request, called a turn, the front finds the box of the chat, carries the turn to it, and carries the answer back. If the box is away, the front waits. It chooses no account. The boxes do that.

The front runs inside the daemon on a machine with accounts, and alone on a machine without. The code is in `internal/relay`.

## What happens to a turn

1. The front looks up where the chat was last answered. If that was within the hour, that box is the chat's home. A chat without a home starts at the daemon on the same machine, or, where there is none, at a box picked by a hash of the chat's id. So does a chat that asks for another main model than last time, because only that daemon sees every account. A chat that goes on with several models has a cache for each, on one box or on several. That daemon knows which box is whose, and names it.
2. It asks that box. What the box says decides the next step:

   | The box | The front |
   |---|---|
   | answers | passes the answer on and notes the place |
   | names another box (421) | goes there, three times at most |
   | says that the chat has to leave its account, whose limit is reached (421) | has the daemon on this machine place it, which also sees this machine's accounts |
   | has no account for the turn | asks the next box |
   | passes on a 403 of Claude that says nothing of the account | asks the next box for the same model, and the chat goes there if that one serves it. Else the client gets this 403, and the turn waits for nobody |
   | says "later": it restarts, reaches no provider, has no memory free for one more turn, meets too many requests from this machine at once, or its account rests for up to a minute or puts the turn off without a word of when | waits if the chat's cache is there, and else asks the next one |
   | says that its account rests, and names no time for which it waits itself: the rest is longer than a minute, or its window may be spent | passes that on if the chat's cache is there, and else asks the next one |
   | says "later, and only here": a provider may be running the turn | waits, and asks no other box |
   | does not know this machine's token (401) | treats that as "later" for a minute, and then as "no account" |
   | is silent | waits if the chat's cache is there, and else asks the next one |
   | shows another certificate | refuses the turn if the chat's cache is there, and else asks the next one |

3. If nobody took the turn and one of them still may, the turn waits. A wait ends when a box that it waits for is back, or after the time that a box named, or else after a pause that grows from 1 to 30 seconds. Then the front forgets what the boxes said, takes in addresses that changed meanwhile, and starts again at step 2.
4. After 8 minutes, or when everybody has refused, the client gets the last refusal, or that of the daemon on this machine if there was one. If no box said anything, it gets a 502 or 503 that its agent tries again. Before that, the front asks the boxes that are gone once more.

The front tells a box for how long the account has put the turn off by now. For a minute the box says "later". Then it lets the chat go where there is room, and if nobody has any, the client gets the provider's refusal.

Only the front waits, but for one thing: a turn for which a provider has no room is tried again by the daemon that has its account, since that costs nothing but time and keeps the cache. If somebody has said how long that may take (`capacity_wait`, `overload_wait`, or the header that `sr codex --retry-max-wait` and `sr claude --retry-max-wait` send), the daemon leads: the front passes on what it ends with. Otherwise the front goes on after it, until its own 8 minutes are over. A box that placed the chat on another box names that box, even while it is away, and the front judges the silence itself.

A box that has no account for a chat names another box only to a machine without a daemon. Otherwise the daemon on the front's machine places the chat.

No box passes a turn on to another one. A box names only those that the front says it can reach, and places a chat among them and itself. So a machine without a daemon needs every box in its list.

One function, `next` in `front.go`, decides steps 2 and 3, from the table of what the boxes said. `TestAChatLeavesABoxOnlyWhenItsCacheIsGone` is the table of when a chat leaves its box, and where it goes then.

A token count or a title goes to the chat's home too, but it never changes the home.

## How long a chat waits for its box

The owner decided this on 2026-12-25: "can we run them on another box without busting cache. If we can't, we should wait for an hour."

A chat waits until its prompt cache is gone. That is an hour after its last answer. A chat that asks for the short cache waits five minutes. Which one it asks for stands in the `cache_control` marks of each request, and the longest counts. If a request has no such mark, as each of Codex, the chat waits for the hour.

Then the chat goes on elsewhere, also in the middle of a turn that waits. The other boxes come first and this machine last. The daemon on this machine ranks the accounts of the other boxes as for a new chat, and names the box. If none has room, the chat goes to an account of this machine once each other box has refused, is gone (see below), or has said "later" for two minutes. A machine without a daemon asks one box after the other.

How many chats an account takes is up to the ranking. If every account has its number, the chats go to them all the same, as new chats do, and none is left waiting. A chat stays where it went, and does not return when its old box does.

Nobody has to know why the box is silent. If this machine slept or was offline, the chat's cache ran out all the same or it did not, so no chat leaves early.

A turn that was on its way when its box fell silent is an exception. The box may be running it, so it goes nowhere else. After 8 minutes its agent gets a 502 and sends it again, and that turn goes on elsewhere if the cache is gone by then.

## Whether a box is there

Only a look tells. A look asks the box on an open connection. If that fails, or stays silent for 2.5 seconds, it asks on a new one too. A new chat looks before it goes to a box that has said nothing for 5 seconds, which costs it one round trip once. A chat that lives there goes at once. A turn that does not get through asks for a look too.

A box that a look does not find is silent. No turn goes to it, and one goroutine looks for it every 5 seconds until it answers.

A silent box is gone after 15 minutes. From then on a turn that everybody else has refused gets that refusal and does not wait for the box, and a person is told to look at it. No chat leaves its box for that. The minutes count only while this machine is online. So every 30 seconds the front opens a new connection to another box or to a provider, and a failed look counts only if that works. After 2 minutes in which no look counted, because the machine slept or was offline, the 15 minutes start again. They go on through an update.

## What is sent again

A turn of which nothing has left is tried again. Once a byte of its body has left, the box may be running it, whatever breaks after that. Then only the box can tell.

A box begins at the provider when all of the turn has come, and not before: the provider closes a connection on which nothing follows the head for 15 seconds, and a long chat needs more than that on a thin line.

Each sending has a random number. When its connection says nothing for 5 seconds, the front asks the box over a new connection whether it has that number. It asks again after growing pauses, one question at a time.

- "No" means that the turn did not come, or that nothing ran. It binds the box: if the turn comes later, it does not run, and the box answers that nothing ran, in case its "no" was lost. The front sends it again at once.
- "Coming" means that the box is still getting it, for all it knows. If the connection has broken, the front asks again each second, for 10 seconds at most: the box notices that later than the front, and then says "no". A build from before 2026-12-29 says "running" here.
- "Running" means that the front waits for the answer on the first connection. If that breaks, the client gets a 502.
- "Ended" means that the answer is written. If it does not come within 10 more seconds, the client gets a 502.
- "Unknown" is the answer in every doubt: another process took over, the box was restarted, or it had to forget a number. An older box gives no answer. Both count as "running".

If the provider breaks off without an answer, the box says so, and the front sends the turn there again after each pause, as the agent would. Each time may be paid for, so the log warns, "a turn is sent again that a provider may be running", and counts the tries.

A box that can't be asked is waited for, and asked when it is back. It keeps a number for 10 minutes and at most 16384 of them. When it has no room it forgets the oldest turns that have ended, and says "unknown" of all that is as old. It never forgets a "no" early.

## What crosses of a long chat

The owner, 2026-12-23: "send only what is new". After a pause of five minutes an agent sends its whole chat again, tens of megabytes where it has seen many pictures.

1. The front cuts a body of 32 KB or more where its own content says, about every 40 KB (`internal/pieces`). So a picture gives the same pieces wherever it stands. The list of their hashes goes in the head of the turn.
2. From 1 MB on, and at a box where the chat does not live, the front sends the head alone. The box looks up which pieces it still has, says in a `103` which it lacks, and then asks for the body.
3. Only those cross, packed. A box that says nothing gets all of it.
   A box says with its readiness that it takes pieces. An older build gets the whole body packed and with its length, as before, since it would tell the provider of one without a length. So machines can be updated in any order.
4. The box puts the body together and checks the hash of the whole. If that is wrong, nothing runs, the box forgets that body, and the front sends the turn again without a list.

A piece stays from the moment that it is there. So an upload that breaks goes on where it was, and it is tried again as long as each try finds that the box lacks less.

What a box keeps for this is a help and never the only copy. It is in memory alone, for an hour after it came, and it ends with the process. It takes what the turns leave of the memory for bodies, which is a third of the setting `memory`, and 128 MiB without one. When the room is short, the first to go is a body that would not fit alone, then those of a machine on a quick line, which sends them again in seconds, and then the oldest. Nobody learns from it whether another caller's text is there.

## What is kept

| What | Where | Who changes it |
|---|---|---|
| The home of each chat | `places`, and one file for each box | a turn that was answered. A chat that begins or moves is in the files within 5 seconds, and when each was answered last within a minute |
| Whether a box is silent, since when, and the words for it | `Silence` in `Box`, and one file | looks |
| How many turns wait | `Room` | a turn when it begins to wait and when that ends |
| Which turns came to a box | `Numbers`, in the box | a turn when it comes, begins, and ends, and a question |
| The pieces of long bodies | `Kept`, in the box | a turn when its pieces come and when it ends, the hour, and turns that need the room |
| What the boxes said to a turn | `round` | that turn alone |

So a crash can lose the place of a chat that began or moved in the last 5 seconds. Such a chat starts as a new one does, and the boxes are asked whose it is. It can also lose a minute of the hour for which a chat waits for its box. A process that ends by itself writes everything first.

Each of the first five has a lock, and nobody holds one while waiting. During an update two processes write the same files. Each reads them before it writes, and the later use of a chat stands. So no lock on the files is needed, and a process that hangs holds up nobody.

A box that a look did not find is asked again after 1, 2 and 4 seconds and then every 5. For two minutes nobody is told more than the time of its last answer, since most silences last seconds. Then it is down, which is one warning in the log, and the page, a refusal and `sr status` say since when. It is gone after 15 minutes, and that is for a person. Only looks that failed while this machine was online count.

A turn waits for 8 minutes at most, and its agent then sends it again. Most agents leave sooner by themselves: Claude Code after 3 to 5 minutes. A wait that ends costs an agent one of its tries, so a shorter wait has it give up sooner.

How long an agent gets by while its own machine is offline (played on 2026-12-23 with Claude Code 2.1.355 and Codex 0.177.4, for 62 minutes):

| | Without the front | With it |
|---|---|---|
| Claude Code with its retry watchdog on | all 62 minutes | all 62 minutes |
| Claude Code as it comes, on a machine with accounts | all 62, with its last try | all 62; by arithmetic about 94 |
| the same behind a relay | 9 minutes | 59 minutes |
| Codex on a machine with accounts | all 62 | all 62; by arithmetic about 4 hours |
| Codex behind a relay | 19 minutes | all 62 |

At most 256 turns wait at once. A socket, a request marked `X-Subrouter-No-Retry` and a turn for which there is no room get their failure at once.

## What it cannot do

- If the network changes less than 5 seconds after the box last spoke, the next turn can go out on a dead connection. That costs it 5 seconds. If the box got the turn and only its answer is lost, the client gets a 502, after a minute at the latest.
- A turn on an open Codex socket has no number. If its connection stands still, the turn waits until the connection moves again, or until the connection ends after a minute of silence and Codex opens another.
- If a chat goes on on another machine while its box is away, nobody there knows where it lived. It starts anew on another box.
- A box that answers looks and hangs on turns is waited for as long as the client waits.
- A chat that a client pinned to an account never leaves the box of that account.

# What happens when a provider fails

A conversation that moves to another account loses its prompt cache, and an error that reaches the client can end an agent's work. So Subrouter first asks what the failure says about the account. It moves a conversation only when its account cannot serve it. It waits out everything else, and it tells the client something that the client will try again.

A *box* is a machine whose daemon holds accounts. A conversation is *warm* for an hour after its last answered turn, which is how long its prompt cache lasts.

## What each failure does

| The provider answers | Claude | Codex |
|---|---|---|
| 429, the quota is spent | Another account serves the turn, and the conversation stays there. | The same, over HTTP or WebSocket. |
| 429 that names no spent quota | Another account serves this turn. The conversation keeps its account. | The same over HTTP, and the account ranks last for new conversations for 30 seconds to 5 minutes. |
| 401, the login is dead | Another account serves the turn. | The same. |
| 403, the organization or the login is on hold | Another account serves the turn, and the conversation stays there. | |
| 529, overloaded | Two more tries on the same account, after about 1 and 2 seconds. Then the client gets the 529, and Claude Code retries it. | Claude only. |
| 500, 502, 503 or 504 | Two more tries on the same account, and then a [hold](#a-hold). | A hold, for a turn over HTTP. |
| "Model at capacity" | Codex only. | See [below](#codex-at-capacity). |
| No connection | A hold. | A hold, for a turn over HTTP. |

An overload is the provider's and not the account's. It is usually over in seconds, and every account sees it. Moving would cost the cache and gain nothing. To move a conversation on purpose, start or fork a new one, or pin an account with `sr claude proxy --account <name>`.

## What moves a conversation

A conversation leaves its account only when the account cannot serve it: its window is spent, its login is dead, the account is gone, its box refuses it, or a Codex model is at capacity there twice in a row. Trouble that passes keeps the account and serves at most that one turn elsewhere: an overload, a burst 429, a refresh that got no answer, a network error (the owner, 2026-09-28, for Claude and then for Codex).

- **A move that worked sticks.** A conversation that moved to an account that answered stays there, and an account that failed does not take it (the owner, 2026-09-28). A streamed answer counts when its last event says success, so the daemon must be able to read the stream. When the provider compressed it unread, no move ever stuck, and one box picked again 28,600 times a day.
- **A new main model frees a conversation, and a subagent never moves its main one.** [How accounts are chosen](scheduling.md#a-new-main-model-frees-it) has both.
- **A side request reads the place of a conversation and never sets it.** Token counts, analytics and tool posts carry the conversation's key. They once made 2,029 of 4,893 moves in a week (2026-09-24).
- **A client that hangs up says nothing about an account.** One press of Escape marked a whole pool as spent, 2,725 times in two weeks (2026-09-24).
- **An account whose queue is paused refuses at once,** and the turn goes elsewhere. Waiting behind a pause that lasts until a reset filled the queue and turned away 1,393 turns in 19 minutes (2026-10-14).
- **A new process starts with the last readings, not with "all full".** One conversation walked through fourteen spent accounts in four seconds after a start (2026-10-14).

## Codex at capacity

"Selected model is at capacity" is load that the provider sheds for one model and one service tier. It says nothing about quota, and it is a lasting trait of the account and not of the region or the hour (measured 2026-09-10). So another account is the best second try, and the cache is the reason not to take it.

The owner took upstream's rule for the marks and for the retries "as written", kept the warm rule over upstream's retention floor "because it captures cache", and said "ship it on" (2026-09-28).

- The turn is tried once more on its account, then on up to 3 others, within about 10 seconds.
- A conversation over 32,000 tokens never moves for this. It waits on its account for up to 4 minutes.
- A failure only ranks the account last for that model and tier. The second in a row releases its conversations, and each moves only to an account that is not shedding. The first success clears the mark.
- A failure after visible output goes to the client. A second try would print the answer twice.
- The stream from chatgpt.com names no content type. A failure inside it has to be read from its content, or it counts as a success.

[Codex](../codex.md#selected-model-is-at-capacity) has the settings.

## A hold

A hold keeps the client waiting and runs the whole turn again: selection, token refresh, failover and the tries above. "Subrouter holds and retries" (the owner, 2026-10-21). On the day before, a laptop had lost its network for four hours. 2,410 turns failed at once, and an agent that gives up is dead. The goal: "sometimes I close my computer and subrouter or something like it just handles that gracefully".

The pause starts at 1 second and doubles to 30. The hold lasts up to 8 minutes from the request's arrival. It must stay under about 9, because Claude Code gives up after 10 minutes without response headers. If it ends first, the client gets a 502, which Claude Code sends again, and that is held again.

- **It starts only while no byte of an answer has reached the client.**
- **Never held:** a 429, a 529, a 401, a refusal, a spent pool, a client that left, a request marked `X-Subrouter-No-Retry`, a WebSocket upgrade (its HTTPS fallback is held), and a turn that another daemon forwarded, since that daemon holds it. A certificate that does not verify is not held either. That is a network that lies, not one that is down.
- **A dial that timed out is held.** Go reports it as a passed deadline, like a client that gave up. The two must be told apart: 426 turns failed at once for this in one night (2026-10-20).
- **It has room for 256 requests and 512 MiB.** Beyond that a failure is answered at once.
- **The caller is checked before the body is read.** A caller without a token gets its 401 and cannot make the daemon keep 128 MiB.
- **Nothing on the public listener is held.**
- **A drain ends it** at its next check, 30 seconds later at most.
- **A try that the provider never served costs the account nothing.** Twenty tries in one hold would otherwise make a full account look 40% spent.
- **It ends early when the box it waits for answers,** and only for that box.

`SUBROUTER_HOLD_DEADLINE`, or `--hold-deadline`, sets the 8 minutes, and `0` turns holds off. Settings like this one belong in the environment and not in a service file's flags: a build that does not know a flag exits, and is started again for ever.

## When only this machine's network is broken

- **A failed name lookup uses the last address that worked,** for up to a week. On 2026-10-20 lookups failed for hours while traffic by address still moved: 3,148 turns. TLS still checks the certificate against the real name, so a wrong address cannot answer. An address that is not public is never remembered, because a broken resolver and a captive portal hand those out. A lookup that answers is always believed.
- **A turn whose request never left the machine may be served by another box, for that turn alone.** The owner approved this on 2026-10-21, so that a laptop survives another such night. The conversation keeps its account. The limit is 5 turns a second, under what a box accepts from one caller.
- **A box is dialed over Tailscale first.** "if I have Tailscale on, it should prefer Tailscale" (the owner, 2026-11-19), and nothing else changes its route. A busy gateway dropped new connections and passed the tunnel: 2,033 forwards failed that day. With Tailscale off, its address is not tried at all. When it fails, the public address is used, and the tunnel is left alone for a minute.
- **On a Mac, `subrouter standby` can answer** in place of a daemon that is gone.

## When a box goes quiet

A conversation on another box has its cache there. So it waits for the box as it would for a provider.

### When a box counts as down

A box is down when it has answered nothing for 15 minutes (`SUBROUTER_PEER_DOWN_GRACE`) and the silence is its own. "it needs to wait for a while before marking the boxes dead. at least 5 min b/c cache. probably longer" (the owner, 2026-11-19). On that day a gateway refused new connections and let open ones pass. A laptop found its boxes down six times, each 2 to 4 seconds after they had answered, and put all their conversations on its one account. 1,731 turns were refused, 506 of them after the network was back. In a later two weeks 430 waits for a box ended in an answer, 262 of them after more than 30 seconds and all within 6 minutes.

- **Any answer starts the 15 minutes again:** any status, on any connection. A box that says "not now" is not silent.
- **An outage of this machine is not a box's silence.** "whenever I reset my computer, which session goes to which box gets reset" (the owner, 2026-10-09). A laptop that started with no network yet had forgotten where every conversation was. The box is to blame only when this machine has made a new connection somewhere since the silence began. A connection that was already open proves nothing.
- **"No route" is this machine's own word,** and never counts against a box. That was half of the failures in the week before 2026-10-09.
- **A gap of over 5 minutes between two failures is a sleep** or an idle spell. The silence starts again after it.
- **One failure after the network is back proves nothing.** An idle tunnel drops its first packet, and a kept connection may be dead.
- **A box that takes a connection and never answers is found by asking.** A stopped machine behind its provider's edge does that, and each turn sent to it waited 30 seconds (2026-11-30). A box that has been quiet for 10 seconds is asked for its health first, for 3 seconds at most. If it does not answer, new turns pass it by for 30 seconds. An ask that never left the machine says nothing.

### Where its conversations go

Until then they wait. After that they move, as *refugees* (the owner, 2026-11-19, for all of this):

- **To other boxes first, and to this machine last.** "Can we have refugees try to go to the other box first? ... I'm like Switzerland". A local account takes one only when every other box is down, full or not an option. A box that cannot be asked at this moment is none of these, so the conversation waits for it.
- **Spread out.** Each goes to the account with the most free places. Many move in the same second, so an account counts a place as taken before the turn is sent.
- **Only as many as an account can take.** "any given home chat can only take 4 refugees". Now the daemon that has the account says how many, and four is the number for an account whose week is unknown. An account with a closed queue takes none.
- **With no place anywhere they wait.** "then they're just left, and they keep trying subrouter."
- **They never go back.** "if they return, then that's like bussing cash twice ... No returning. Connections try to drain normally." The cache is in the new place.
- **One turn of a conversation finds the place.** The others wait and follow it.

A conversation of this machine's own account waits in the same way when the provider cannot be reached from here.

### Where a conversation lives is written down

The place of each conversation is on disk and survives a restart and a reboot, because a machine that starts without a network can ask nobody. Times are kept on the wall clock. The other clock of a Mac stops in sleep, and a conversation from before the night would look warm. During an update two processes write these files, and the later use wins. One file belongs to one box for as long as the box is listed.

## Giving up

"claude code should give up just after an hour, because cache", and "I'd rather they go unlinked at 60" (the owner, 2026-11-19). An hour after its last answered turn there is no cache left to wait for. The held turn gets a 503 with `X-Subrouter-Reason: stranded_gave_up`, and the conversation is no longer tied to its account.

It can still be resumed. "it's not so bad if a refugee stops and is then restarted ... we should still be able to resume the refugees when the box has space", or "when the new box comes back up again" (the owner, 2026-11-19). So its next turn goes home if its box answers, and else wherever there is room. The hour survives a restart. `SUBROUTER_STRANDED_GIVE_UP` changes it, and `0` removes it.

**No answer tells a client to wait for more than a minute.** Sessions run with `CLAUDE_CODE_RETRY_WATCHDOG` so that they survive a daemon that goes away (the owner's goal, 2026-11-21), and such a session sleeps for the whole `Retry-After`. An hour in that header is an hour of silence after the pool is back. The body names the real wait. Another daemon gets the whole wait, and caps it for its own client. `SUBROUTER_CLIENT_RETRY_AFTER_MAX` changes the minute.

A turn that waited for its box in vain gets a 502, and never the pool's 503 or a rewritten 429 or 401. A pool with nothing left answers 503 at once, unless a box that could serve the turn is out of reach.

## What may be sent twice

A turn that a box may be running is not sent again, to that box or to another. Only the client sends it again. Of 172 turns that waited in that state, none was answered.

- **It never left** when the lookup, the dial or the TLS handshake failed, or when there was no route. Such a turn may go anywhere.
- **It may be running** once its head or body was sent. A timeout after that proves nothing, also on a connection that had been open before.
- **One exception:** a kept connection that the other side closes under the turn, with nothing of an answer. A box that reloads does that to every idle connection. The turn is sent once more, to the same box, on a new connection. In 311,680 turns over 320 reloads none failed, and 76 reached the provider twice.
- **Providers close an idle connection after 15 seconds** (measured 2026-07-27). It is given up before that, or the next turn fails on it.

## Streams and time limits

A stream has no limit on its length. A limit on the whole request cut every forwarded turn after 5 minutes, and gave it a clean end, so neither the client nor a log could tell (2026-09-28, a third of a laptop's traffic). Each phase has its own limit:

| Phase, toward another box | Limit |
|---|---|
| Connect, and TLS | 2 seconds each |
| Sending | 30 seconds in which nothing moves |
| Until the answer's head | 30 seconds |
| Between two pieces of the answer | 5 minutes, counted only while reading from the box |
| A usage read that somebody waits for | 3 seconds |
| A usage read in the background | 15 seconds |
| What a choice waits for a box | A quarter of a second. Then its last reading is used |

- **A broken answer looks broken.** When the box's stream breaks, the client's connection is torn. A partial answer with a clean end passes for a whole one. The log says who ended it: silence, the box or the client.
- **A socket may be quiet between two turns.** The 5 minutes are for an answer that is awaited, and not for a Codex socket whose user is thinking.
- **A slow network is not a missing box.** One box's usage page, over 200 kB, did not arrive in 3 seconds. From a restart on none of its accounts was ranked, and two of them had most of a week to spend in 15 hours (2026-12-22). The page is compressed, and read to its end.

## When one box needs another

These are the owner's rules of 2026-09-28. They came from one night on which a laptop judged a box's account from published numbers. The box knew that the account was full and spread some 23 conversations over accounts with nothing left, while two accounts on the laptop were idle.

- **The daemon that has an account decides whether it takes work.** Nobody works that out from numbers. It alone sees its live conversations and what is held back.
- **One ranking covers every account on every box,** wherever a choice is made. How it orders them is in [How accounts are chosen](scheduling.md).
- **A named account is served or refused, and never swapped.** A refusal says why, and comes before anything reaches the provider. The asker then chooses again, twice at most.
- **A conversation on a box is tied to its account there,** as on its own machine. When that is spent, every box is considered.
- **A request from another box is never passed on again.** `X-Pool-Hop` marks it.
- **There can be any number of boxes.**

Later rules:

- **Boxes are equals.** "instead of having a main box and a secondary box, I consider them equal citizens" (the owner, 2026-12-22). An account counts double only for an agent on its own machine: "The 2x priority is only for local system accounts ... all box accounts are considered the same."
- **A pin goes to the box that has the account,** the one that last listed it first. Its answer is the answer, a refusal too. When no box has it, the 503 says that it is not here or on any box. When a box that may have it cannot be asked, the turn is held.
- **A box gets the turn as the client sent it.** A Fable turn that was already rewritten to Opus here changed its model for one turn and then lost its cache.
- **The list of boxes is read again while the daemon serves.** A box whose entry did not change keeps its conversations. A list that cannot be read changes nothing.

## A client machine without accounts

`subrouter relay` runs there and sends each conversation straight to the box that has its account. "It looks like they are the best option so instead of serving to me, you're going to serve to them" (the owner, 2026-12-22). One box had passed on 61% of all it sent, and both boxes held every one of those turns in memory.

- **The boxes decide, and the relay carries.** A box that has the wrong conversation answers 421 with the certificate of the right one, before it has the body.
- **A box asks the others before it takes a conversation that it does not know.** The box that used it last has it. So a relay that restarts moves nothing.
- **A conversation counts at its new box from the moment it is placed,** before its first turn.
- **A warm conversation waits 30 seconds for a box that is gone,** as for a restart, and then goes to the other one. A new conversation goes on at once.
- **No account's token leaves its box.** One client token is good at every box and opens turns only. A withdrawn one is good at the other box for up to 15 seconds.
- **A relay's word for a body's length is held to 128 MiB** before memory is set aside for it.
- Linux shrinks an idle connection's window, so each turn starts slowly. `net.ipv4.tcp_slow_start_after_idle=0` is most of the gain on a fast link.

## Work that others wait for

A client that leaves ends its own request and nothing else. On 2026-09-08 a peer hung up in the middle of a usage read. The box then reported every account as a dead login for 30 seconds, and the peer sent it nothing.

- **A read of all accounts and a token refresh run on a clock of their own.** A refresh token is spent when it is used, so a refresh that is cut off can lose the login.
- **"Not read" is not "refused" and not "empty".** An account that a read did not reach keeps its last reading for up to 15 minutes. A real refusal is never replaced by an older reading.
- **No turn waits for a read of the whole pool.** It is placed on the readings there are, and the read goes on beside it.
- **A shutdown waits for a refresh** that is between the exchange and the file.
- **An account whose mark has run out gets one try** before the client is refused, when nothing else can serve.

## What upstream does differently

Upstream retries an overloaded request on the same account for up to 8 minutes, with the `SUBROUTER_CLAUDE_OVERLOAD_*` settings, the `X-Subrouter-Retry` header and `sr claude --retry-interval`. It can also move the conversation if you opt in. This fork has none of these. The hold replaces them.

## See it in the log

```bash
grep -h 'proxy hold' ~/Library/Logs/subrouter.err.log | tail
```

Each hold logs `proxy hold started` with the reason and `proxy hold ended` with the outcome. `refugee placed` says where a conversation went, and `remote pool stream cut` says who ended an answer.

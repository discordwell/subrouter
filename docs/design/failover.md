# What happens when a provider fails

A conversation that moves to another account loses its prompt cache. An error that reaches the client can end an agent's work. So Subrouter first decides whether the failure is about the account or about the provider. It moves for the first and waits for the second.

## What each failure does

| The provider answers | Claude | Codex |
|---|---|---|
| 429, the quota is spent | Another account serves the turn, and the conversation stays there. | The same, over HTTP or WebSocket. |
| 401, the login is dead | Another account serves the turn. | The same. |
| 529, overloaded | Two more tries on the same account, after about 1 and 2 seconds. Then the client gets the 529, and Claude Code retries it. | Claude only. |
| 500, 502, 503 or 504 | Two more tries on the same account, and then a [hold](#a-hold). | A hold, for a turn over HTTP. |
| "Model at capacity" | Codex only. | One more try, then up to 3 other accounts, for a conversation under 32,000 tokens. [Codex](../codex.md#selected-model-is-at-capacity) has the details. |
| No connection | A hold. | A hold, for a turn over HTTP. |

An overload is the provider's and not the account's. It is usually over in seconds, and every account sees it. Moving would cost the cache and gain nothing. If you do want to move a conversation, start or fork a new one, or pin an account with `sr claude proxy --account <name>`.

## A hold

A hold keeps the client waiting and runs the whole turn again: selection, token refresh, failover and the tries above. It starts only while no byte of an answer has reached the client. The pause starts at 1 second and doubles to 30. The hold lasts up to 8 minutes from the request's arrival, because Claude Code gives up after 10 minutes without response headers.

If the hold ends first, the client gets a 502. Claude Code retries it, and the retry is held again. So the conversation waits across retries until its account answers.

- `SUBROUTER_HOLD_DEADLINE`, or `--hold-deadline`, sets the 8 minutes. `0` turns holds off.
- The daemon holds at most 256 requests and 512 MiB.
- A drain, a full hold, and a turn that a peer forwarded are never held. Neither is anything on the public listener.

Three more steps cover a network that is broken on this machine only. A failed name lookup uses the last address that worked, for up to a week. TLS still checks the certificate against the real name. A turn whose request never left the machine can be served by a peer for that turn alone, at 5 turns a second. And on a Mac, [`subrouter standby`](../../ops/OPERATING.md#the-stand-in-when-the-daemon-itself-is-gone) can answer in place of a daemon that is gone.

## When a peer goes quiet

Two daemons can serve turns on each other's accounts. A conversation that a peer serves has its cache there, so it waits for the peer as it would for a provider.

The peer counts as down after it has answered nothing for 15 minutes (`SUBROUTER_PEER_DOWN_GRACE`). Any answer starts the count again. Then its conversations move as refugees:

- They go to other peers first, to the account with the most free refugee places. A local account takes one only when every other peer is down, full or not an option.
- A refugee never goes back, because its cache is now in the new place.
- One turn of a conversation finds the place. The others wait and follow it.
- With no place anywhere, the conversation keeps its hold.

The owner of each account publishes how many refugees it takes, so that they do not drain it: one for each 10% of the week left above the reserve, and more near the roll, down to one for each 5%. An account with a closed queue takes none. One whose week is unknown takes 4. The log line `refugee went dark` says what a refugee cost its account.

## Giving up

A held conversation gives up an hour after its last answered turn, or, when the pool is spent, an hour after its first held turn. `SUBROUTER_STRANDED_GIVE_UP` changes the hour, and `0` removes the limit. The client gets a 503 with `X-Subrouter-Reason: stranded_gave_up`. A conversation that a peer served then waits for room, and any other is placed as a new one on its next turn. The hour survives a restart, because the session store keeps it.

A pool with nothing left answers 503 at once, unless a peer that could serve the turn is out of reach. Both 503s tell a client to wait at most a minute in `Retry-After`, so a session that retries by itself, with `CLAUDE_CODE_RETRY_WATCHDOG`, notices an account that came back. The body names the real wait. `SUBROUTER_CLIENT_RETRY_AFTER_MAX` changes the minute, and `0` sends every caller the whole wait. A peer daemon always gets the whole wait.

## What upstream does differently

Upstream retries an overloaded request on the same account for up to 8 minutes, with the `SUBROUTER_CLAUDE_OVERLOAD_*` settings, the `X-Subrouter-Retry` header and `sr claude --retry-interval`. It can also move the conversation if you opt in. This fork has none of these. The hold replaces them.

## See it in the log

```bash
grep -h 'proxy hold' ~/Library/Logs/subrouter.err.log | tail
```

Each hold logs `proxy hold started` with the reason and `proxy hold ended` with the outcome. [Turns held through an outage](../../ops/OPERATING.md#turns-held-through-an-outage) explains the rest.

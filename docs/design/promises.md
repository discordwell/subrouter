# What subrouter promises

Each promise holds in any situation that a test makes up. The inside of the program may change, and these may not.

`go test ./internal/edge` runs the whole program against made-up providers, and a turn that breaks a promise fails it with the anchor of the heading here. A scenario is a fixed story in `internal/edge/scenarios_test.go`. A world is made up from a number, in `internal/edge/worlds_test.go`. What today's program still breaks is listed in `internal/edge/testdata/known-breaks`, each with the step of the rebuild that ends it.

### Warm chat stays

A chat answered within the hour keeps its account through a restart, a deploy, a closed lid, a network drop, a silent Keychain and a limit for which a reset is claimed, as long as the account can serve it, its owner's share is not reached and the chat stays on its main model.

Held by `place-and-stay`, `a-failing-provider-is-asked-again`, `a-restart-keeps-the-chats`, `a-deploy-under-a-turn`, `a-closed-lid`, `an-outage-of-five-minutes`, and the worlds `calm`, `faults` and `restarts`. Not tested yet: a silent Keychain, and a limit for which a reset is claimed.

### Own outage moves nothing

An outage of your own machine moves no chat: a closed lid, a restart with no network yet, or a gateway that refuses new connections.

Held by `a-closed-lid`, `an-outage-of-an-hour` and the worlds `restarts`, for one machine. Not tested yet: a gateway that refuses new connections while open ones pass.

### Served while anyone can

A turn is served while any account on any reachable box can serve it, except the turn of a warm chat that waits for its silent box.

Held by every turn of every scenario and world.

### Outage waited out

A turn waits out an outage of up to 8 minutes. Then the client gets a status that it tries again: never a provider's 401, and never a wait of over 60 seconds.

Held by `an-outage-of-five-minutes`, `an-outage-of-an-hour`, `no-login-is-left` and the worlds `faults` and `restarts`.

### Answer whole

An answer arrives whole or visibly broken, and only the client sends a turn again that a box may be running.

Held by `a-failing-provider-is-asked-again` and every turn of the worlds.

### Refresh token once

A refresh token is presented once, by one machine, by Subrouter or by Claude Code but not both, and its successor is kept whoever leaves.

Held by `a-login-is-renewed-once`, `a-login-is-kept-though-its-asker-left`, `a-renewal-that-takes-twenty-seconds` and every world.

### Login survives commands

A command that fails or is cut short never costs a login that worked.

No test holds this yet.

### Own login untouched

Subrouter never writes, renews or spends the login that you use yourself, and a session on the pool never changes to it.

No test holds this yet.

### Logins stay here

No login leaves a machine until you name the place it goes to.

No test holds this yet.

### Fable last

Fable becomes Opus only when every reachable box has said that it has no Fable left. A fork gets Opus where its session is.

Held by `fable-is-opus-only-at-the-end` and the worlds. Not tested yet: a box that says nothing, and a fork.

### Nothing internal leaks

Nothing that only Subrouter reads goes to a provider: no `X-Subrouter-*` name, `X-Pool-Hop`, `X-Model` or `X-User-Email`, on any exit, sockets included.

Held by every request that a scenario or a world sends to a provider. Each turn carries an invented name too.

### Pooled like plain

A Claude Code session on the pool sends what a plain one on the same plan sends.

No test holds this yet.

### Silent box

A chat waits 15 minutes for a box that answers nothing. Then it moves for good, to another box first, and to this machine only when every other box is down too or has no room.

No test holds this yet.

### Reset once, never lapses

A saved reset is claimed at most once. Where claims are on, it is claimed in its last hour at the latest, if it still adds something, and its chats stay.

No test holds this yet.

### Nothing spent unasked

Subrouter spends a saved reset only for somebody who asked for that.

No test holds this yet.

### Haiku on spent week

Haiku goes on where the week is spent for the big models.

Held by `haiku-goes-on`.

### Week spent to the end

An account is used to the last percent of its week, and one that would lose a week is used first, however far off its roll is.

No test holds this yet.

### Pin served or refused

A pin gets its account wherever it lives, or a refusal that names it and that the client does not send again. While a box that may have it is out of reach, the turn waits.

Held by `a-pin`, for one machine.

### Pinned only untouched

An account that you keep for pinned sessions serves those and nothing else.

No test holds this yet.

### Burst fits

A burst puts no more chats on an account than it takes while another account has room.

No test holds this yet.

### Holdout kept

What you keep back on an account stays back, from chats that run there too, until the last 24 hours of its week.

No test holds this yet.

### No token, no service

Beyond this machine nothing answers without a token but health and readiness. A client's token opens turns, and tells it neither which accounts there are nor which one served it.

Held by `who-may-call`, for one private address with a proxy token. Not tested yet: a public address.

The owner decides about a gap: a daemon with neither an admin token nor an import token takes any caller of its private address as its administrator (his ruling of 2026-09-24), and the one shared proxy token also reads addresses and spend.

### Refusal names all

A refusal names every account, the reason, and a time still to come.

No test holds this yet.

### Update without a gap

An update, a changed setting or a refused build cuts no answer and closes no address.

Held by `a-deploy-under-a-turn`, without the supervisor.

### One real turn first

No client is pointed at a new daemon before a real turn has gone through it.

No test holds this yet.

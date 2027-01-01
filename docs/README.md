# Documents

New here? The [front page](../README.md) has a start in four steps.

## Using it

| Question | Page |
|---|---|
| How do I put Claude Code and Codex on the pool? | [Claude Code and Codex](clients.md) |
| How do I add an account, and what happens to my logins? | [Logins](logins.md) |
| Which account gets a chat, and why? | [How an account is chosen](accounts.md) |
| What is a saved reset, and who uses it? | [Saved resets](resets.md) |
| How do I install, set and remove it? What does it send by itself? | [Running and updating](running.md) |
| How do I come from upstream, or from an older build? How does an update go, and how do I go back? | [Updates](upgrades.md) |
| How do I use several machines? | [Several machines](machines.md) |
| Does it work with my provider? | [Providers](providers.md) |
| What is wrong today? | [Known issues](known-issues.md) |

## Knowing more

- [What we measured](what-we-measured.md): what the plans do that nobody has written down.
- [Codex in detail](codex.md): what `sr codex` does, and the commands for its accounts.
- [Routes and headers](http.md), for programs that talk to the daemon.
- [A server](production.md), [serving other people](hosting.md), and [saving whole chats](transcripts.md).
- [Team vault with local egress](local-egress.md): logins that a team keeps at cmux.com.
- [Operate subrouter](../ops/OPERATING.md): for whoever runs it from a clone of this repository, with the tools in `ops/`.
- [A server on AWS Lightsail](../ops/deploy/lightsail/GUIDE.md), step by step, also for an agent.

## Changing it

- [Contributing](../CONTRIBUTING.md): build, test, send a change.
- [Add a provider](provider-adapters.md): one row, and what each answer of a provider does.
- [What Subrouter promises](design/promises.md): the rules that hold whatever changes inside, each with its test.
- [The front](design/front.md): how a request finds the machine of its chat.
- [How several machines choose one account](design/offers.md).
- [Google's models, and what Google allows](design/google.md): why its login is not in the pool.
- [Inside an update](design/updates.md): what a new build is judged by, and how the supervisor holds the service together.

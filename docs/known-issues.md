# Known issues

What is wrong or surprising today, and what to do about it. The list was held against the program of 29 December 2026.

## Setting it up

**Nobody has shown it on Windows or a BSD.** There are builds, and they compile.

**The first account that `sr setup` adds is called by its email address.** `sr claude rename you@example.com home` gives a Claude account another name.

**Plain `claude` on the pool loads the description of every tool at its start.** It does that at any address but Anthropic's own. Add `"ENABLE_TOOL_SEARCH": "true"` to `env` in `~/.claude/settings.json` ([why](clients.md#by-hand)). `sr claude` does it by itself.

**`sr naked codex` still uses the pool after `sr setup codex`,** because `~/.codex/config.toml` leads there. `sr naked claude` does go past it.

## Chats

**Claude Code over a socket waits as long as the daemon is away.** It has no other way. Over the ordinary address it gives up after some tries, or never with `CLAUDE_CODE_RETRY_WATCHDOG=1`.

**A folder that you trust inside `sr claude proxy` is asked for again elsewhere.** Trust it once in plain `claude`, and every pooled start knows it.

**A Codex chat can hear once of its limit though another machine has room.** That is rare. Send the message again.

**`sr codex stats` asks whether you meant `sr codex status`.** A first word that is one letter from a command for accounts is not sent to Codex. Put `--` before it: `sr codex -- stats`.

**A wrong answer from the name server is believed.** In a hotel network that sends every name to its own login page, requests wait or fail until you have signed in there.

## Several machines

**Some seconds pass after a move** until `sr status` shows the account on its new machine.

**A new chat can wait for a box that has just gone silent, up to a minute.** That happens only while every account on this machine runs low, since the box may have more. After about two minutes the box counts as away, if this machine itself is online, and nobody waits for it. Somebody who does not want to wait: `sr config set wait_for_boxes 5s`.

## Saved resets

**A machine that sleeps through the last hour of a reset loses it.** Use the reset by hand before that.

**A Fable reset can be stuck behind a reset of the week.** Anthropic lets you use only the next one. An account that has no Fable left, but still has some of its week, waits until the week is spent.

**The way in which resets are used is not public.** Both providers can change it on any day. If Anthropic refuses, use the reset on claude.ai.

## Figures

**After a restart or an update `sr status` can show figures that are up to ten minutes old,** until somebody looks again. The new process goes on from what the last one read, so that the providers are asked no more often.

**Prices and names of plans are a table in the program,** as they were in December 2026. A plan that it does not know is shown under the provider's name for it. The names of the three larger Codex plans rest on reports and one account. Higher prices for very long prompts are not counted.

**`sr spend` and `sr az cost` are sums of list prices.** The bill of the provider is what counts.

## Providers other than Claude and Codex plans

Nobody here has had a real answer from any of them. [Providers](providers.md) says what has been shown for each.

## Is it none of these?

`sr doctor` looks for the usual causes. Whoever runs the tools in `ops/` finds more in [ops/KNOWN-ISSUES.md](../ops/KNOWN-ISSUES.md).

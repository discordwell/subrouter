# Known issues

What does not work, surprises, or has not been shown, and what to do about it. The list was held against the program of 29 December 2026. In brackets stands where somebody who mends it begins.

## Setting it up

**Nobody has shown it on Windows or a BSD.** There are builds, and they compile. (`cmd/subrouter/windows_task.go`)

**The first account that `sr setup` adds is called by its email address.** `sr claude rename you@example.com home` gives a Claude account another name. (`cmd/subrouter/sr_setup.go`)

**Plain `claude` on the pool loads the description of every tool at its start.** It does that at any address but Anthropic's own. Add `"ENABLE_TOOL_SEARCH": "true"` to `env` in `~/.claude/settings.json` ([why](clients.md#by-hand)). `sr claude` does it by itself. (`cmd/subrouter/clients.go`)

**A Mac with an Intel chip** is set up, updated and cleaned up in a test with made-up providers, each night that GitHub has one. Nobody here works on one. (`ops/deploy/tests/new-mac.sh`)

**A Claude login that Claude Code has put into the Keychain waits until the Keychain is open.** The daemon takes it out at its next start and keeps it in a private file. If the Keychain is locked then, chats go to another account, and with no other one they wait. `sr status`, `sr claude list` and `sr doctor` say why. (`internal/agents/claude/login_file.go`)

## Chats

**Claude Code over a socket waits as long as the daemon is away.** It has no other way. Over the ordinary address it gives up after some tries, or never with `CLAUDE_CODE_RETRY_WATCHDOG=1`. That is Claude Code's own doing.

**`sr claude` knows neither your skills, commands and output styles nor the folders that you trust.** It runs in the folder of an account, and asks once in each. Plain `claude` after `sr setup` has them, and `sr claude proxy` takes them from it. (`ShareUserConfigDir` in `internal/agents/claude/store.go`)

**A Codex chat can hear once of its limit though another account has room.** That is rare. Send the message again. (`served-while-anyone-can` in `internal/edge/testdata/known-breaks`)

**`sr codex stats` asks whether you meant `sr codex status`.** A first word that is one letter from a command for accounts is not sent to Codex. Put `--` before it: `sr codex -- stats`. (`cmd/subrouter/sr_near_miss.go`)

**A wrong answer from the name server is believed.** In a hotel network that sends every name to its own login page, requests wait or fail until you have signed in there. (`internal/proxy/upstream_last_good.go`)

## Several machines

**Some seconds pass after a move** until `sr status` shows the account on its new machine.

**A new chat can wait for a box that has just gone silent, up to a minute.** That happens only while every account on this machine runs low, since the box may have more. After about two minutes the box counts as away, if this machine itself is online, and nobody waits for it. Somebody who does not want to wait: `sr config set wait_for_boxes 5s`. (`internal/proxy/asking.go`)

## Saved resets

**A machine that sleeps through the last hour of a reset loses it.** Use the reset by hand before that. (`internal/proxy/auto_reset_expiry.go`)

**A Fable reset can be stuck behind a reset of the week.** Anthropic lets you use only the next one. An account that has no Fable left, but still has some of its week, waits until the week is spent.

**The way in which resets are used is not public.** Both providers can change it on any day. If Anthropic refuses, use the reset on claude.ai. (`internal/proxy/claude_reset.go`, `codex_redeem.go`)

## Figures

**After a restart or an update `sr status` can show figures that are up to ten minutes old,** until somebody looks again. The new process goes on from what the last one read, so that the providers are asked no more often. (`cmd/subrouter/serve_scores.go`)

**Prices and names of plans are a table in the program,** as they were in December 2026. A plan that it does not know is shown under the provider's name for it. The names of the three larger Codex plans rest on reports and one account. Higher prices for very long prompts are not counted. (`internal/models/table.go`, `cmd/subrouter/sr_status_table.go`)

**After you allow extra usage, a Haiku chat that has just met the week's limit is refused once more.** Some seconds later it is answered.

**`sr spend` and `sr az cost` are sums of list prices.** The bill of the provider is what counts.

## Providers other than Claude and Codex plans

Nobody here has had a real answer from any of them, but for Google's own program and a key for Gemini. [Providers](providers.md) says what has been shown for each, and [Add a provider](provider-adapters.md) where one begins.

**A run of `sr agent gemini` that meets Google's limit on its way sits still.** Google's program tries again and says nothing of it. Before a run the limit is looked at, so this hits only one that uses the last of it. `--limit 30m` ends such a run, and its answer then says until when the limit is used up. (`geminiEnded` in `internal/agentrun/gemini.go`)

**A run of `sr agent gemini` whose command never ends goes on for ever.** Google's program waits for each command and each helper of the run, also for a server that Gemini forgot to declare as one. `--limit 30m` or `sr agent stop <id>` ends it.

**Gemini's answer can be `failed` though it has worked.** What Google's program would have to ask a person ends its turn, such as a command that is to run outside the sandbox. The error names it, and `answer` has Gemini's last words, which may be a remark on the way. If a helper of Gemini's was refused, they can also be the whole answer: Google's program does not say which. `sr agent resume <id>` goes on, with a word on how to do without. (`readGemini` there)

**`sr image` rests on a place that Google has not written down.** `agy` 1.6.7 puts its pictures into `~/.gemini/antigravity-cli/brain/<conversation>`. If another version puts them elsewhere, the command says that Gemini made none. `sr agy` shows then where it is. (`Picture` in `internal/agy/agy.go`)

**Several Google accounts rest on two switches that Google has not written down.** They are the option `--app_data_dir` and the variable `AGY_CLI_FORCE_FILE_TOKEN_STORAGE` of `agy` 1.6.7. If a version has lost one, `sr gemini`, `sr agent gemini` and `sr image` say so and use the login that `agy` has itself, no account can be added, and conversations of the others wait. (`KeptApart` in `internal/agy/accounts.go`)

**The first chat on another Google account begins with the welcome of Google's program.** It asks for the colours, whether Google may use what you send, and whether you trust the folder. That was seen with a made-up login on Linux.

**The first `sr status` shows nothing of Google's limits, and the next one does.** It waits for nobody and asks for the next look, and only at a terminal. (`renewAgyUsage` in `cmd/subrouter/sr_agy.go`)

**What OpenAI answers a Codex account that goes on with its credits** has not been seen either. The daemon logs the first answer of that kind. (`CreditsInfo.Left` in `internal/accounts/codex_usage.go`)

## Is it none of these?

`sr doctor` looks for the usual causes. Then [open an issue](https://github.com/discordwell/subrouter/issues) with the line that `sr version` prints. Whoever changes the program finds more in [ops/KNOWN-ISSUES.md](../ops/KNOWN-ISSUES.md#not-mended-today-for-the-one-who-builds).

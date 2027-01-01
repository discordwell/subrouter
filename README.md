# Subrouter

Use several Claude and Codex plans as one. Subrouter is a small program on your own machine that Claude Code and Codex talk to. Each chat stays on one account, because the provider remembers it there and reads it again cheaply. Each new chat goes to the account whose budget would be lost first.

```text
$ sr status

Codex · Plus ($20) · % left
Account          Week  Rolls  Resets
───────────────  ────  ─────  ───────────
you@example.com   64%  3d6h   1 left 1/17

Claude · Max 5x ($100) · % left
Account           Week  Fable  Rolls   Resets      Status
────────────────  ────  ─────  ──────  ──────────  ──────
work               78%    90%  5d2h    1 left 1/9
home@example.com   12%    31%  13h59m              active

Total: 1 Codex, 2 Claude profiles (3 accounts)
```

These accounts are made up. The numbers are what is left. `Fable` is Claude's largest model, which has a weekly limit of its own. The next Claude chat goes to `home@example.com`: its week ends in 14 hours, and what is left of it then is lost.

It is for one person with two or more plans. With one plan it still waits out a lost network and shows what is left of your week, but there is nothing to choose.

<!-- The owner's wording, 2026-12-25: keep it as it is. -->
Subrouter is designed for individual power users and is not intended to circumvent model provider ToS. As long as they allow multiple accounts per person you're probably fine; please don't be the reason the rest of us can't have nice things.

## Quick start

You need a Mac or a Linux machine, and Claude Code, Codex or both. The program's own part takes under a minute. The rest is three sign-ins in the browser.

1. Install the program. The script checks the download against the release's checksums and starts nothing. Its last lines say where the program is, and what to type next.

   ```bash
   curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
   ```

   If they say that the folder is not on your `PATH`, add it, so that your shell finds `sr`. Put `export PATH="<that folder>:$PATH"` at the end of `~/.zshrc` on a Mac or `~/.bashrc` on Linux, and open a new terminal.

2. Set it up. `sr setup` lists what it will do and waits for Enter. Then it starts the program in the background, opens the browser for one Claude and one Codex sign-in, and has each of the two answer once through Subrouter. For Claude, paste the code that the browser shows. Only a program that has answered is sent to Subrouter from then on. The logins that Claude Code and Codex have now stay as they are.

   ```bash
   sr setup
   ```

3. Add your second Claude plan. `work` is a name that you choose. If your browser is signed in to the first plan, sign out there before. The line `Added Claude profile` names the email address that it added.

   ```bash
   sr claude addr work
   ```

4. Look. All three accounts are in the table.

   ```bash
   sr status
   ```

Now start `claude` and `codex` as you always do. `sr codex add` adds another Codex plan, and `sr cleanup` takes everything back.

## Six words

| Word | What it means here |
|---|---|
| account | one Claude or Codex plan that you signed in to |
| pool | all your accounts together |
| week | the weekly limit of a plan. It *rolls* when it starts again, and what was left is lost |
| saved reset | a one-time refill that a provider gave an account |
| daemon | the part of Subrouter that runs in the background |
| box | another machine of yours whose daemon has accounts too |

## What it changes on your machine

- **A program**, `subrouter`, with `sr` and `cx` as short names for it.
- **A service** that runs it: a LaunchAgent on a Mac, a systemd user service on Linux. It listens on `127.0.0.1` only.
- **A folder**, `~/.subrouter`, with the logins of the pool, the settings and the records.
- **Two settings files**, `~/.claude/settings.json` and `~/.codex/config.toml`, which send Claude Code and Codex to the daemon. A file that was there is kept beside it with `.bak` at the end.

A login goes to its own provider and nowhere else, unless you move it to another machine of yours. The daemon writes down no prompt and no answer, and reports nothing to us. By itself it asks the providers only what your accounts have left, and renews the logins. [What it sends by itself](docs/running.md#what-it-sends-by-itself) has the exceptions.

`sr cleanup --yes` gives both programs their settings back and takes the service away. With `--purge` it deletes the folder too.

## What it does

- **It spends first what would be lost first**, and keeps a running chat where its cache is. [How an account is chosen](docs/accounts.md)
- **It waits out an outage.** When your network or a provider is away, a request waits for up to 8 minutes. An update cuts no answer. [Running and updating](docs/running.md)
- **It shows saved resets, and can use them** before they are lost. That is off until you turn it on. [Saved resets](docs/resets.md)
- **It joins several machines into one pool.** [Several machines](docs/machines.md)
- **It keeps each login in one place** and says some days before one ends. [Logins](docs/logins.md)
- **It costs nothing on top of your plans** until you say so. Extra usage at Claude waits for that, and beside a plan so do API keys of Claude and OpenAI, Azure and Bedrock. [A paid way out](docs/providers.md#a-paid-way-out)

[What we measured](docs/what-we-measured.md) has what we learned about the plans on the way.

## Which providers

| Provider | What has been shown, and how |
|---|---|
| Claude and Codex plans | Real work, every day, on the owner's three machines: two of them Linux, one a Mac |
| Kimi, API keys of OpenAI and Claude, Azure, Amazon Bedrock | The authors of the original project wrote that they used them. Here they have answered in tests with made-up providers only |
| A Google AI plan, in Google's own program and past the pool | Some runs on a real login, on a Mac. Otherwise Google's program, led by a made-up model |
| Qwen, Grok, a key for Gemini, OpenRouter, DeepSeek, Together, Fireworks, OpenCode Zen, Z.AI, any other that speaks as OpenAI does | Tests with made-up providers, written from the providers' own pages. Nobody has written down a real answer |

[Providers](docs/providers.md) has a line for each. If you use one of them for real, please [tell us](https://github.com/discordwell/subrouter/issues) what happened.

## More

[All documents](docs/README.md) · [Coming from upstream, or from an older build](docs/upgrades.md) · [Known issues](docs/known-issues.md) · [Changelog](CHANGELOG.md) · [Report a security problem](SECURITY.md) · [Contributing](CONTRIBUTING.md)

This is a maintained fork of [manaflow-ai/subrouter](https://github.com/manaflow-ai/subrouter), and has every commit of its main branch up to 25 October 2026. The proxy, the account manager and the idea are the work of its authors. The [changelog](CHANGELOG.md#since-upstream-v0154) says what the fork adds. It has the same license, [MIT](LICENSE).

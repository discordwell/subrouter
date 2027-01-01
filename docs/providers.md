# Providers

Claude and Codex plans are what Subrouter is made for and used with. It can do more. This page says of each provider what has been shown, and how, so that you know what you are the first to try.

- **Used** means real work, every day.
- **Upstream reports** means that the authors of the original project wrote that they had used it, by October 2026. Here only tests have.
- **Made-up only** means that tests play the provider: the address, the sign-in, the change to another key and each refusal work as this page says. How a provider refuses is taken from its own pages, read on 2026-12-29, where the last column does not say otherwise. Such a test is not a real answer, and cannot see that a provider changed something.

| Provider | Address on the daemon | Shown | A key without money is known by |
|---|---|---|---|
| Claude, a plan | `/` | Used | |
| Codex, a ChatGPT plan | `/v1` | Used | |
| Claude, a key | `/` | Upstream reports | |
| OpenAI, a key | `/v1` | Upstream reports | |
| Kimi, a subscription or a key | `/kimi/v1/messages` | Upstream reports | 429, where the words say if it is the plan, too many requests or no room |
| Qwen Token Plan | `/qwen-token/v1`, and `/qwen-anthropic/v1/messages` for programs that speak to Anthropic | Upstream reports its status page. An answer: made-up only | 429 with `insufficient_quota` or "allocated quota exceeded" |
| Qwen Coding Plan | `/qwen/v1` | Made-up only | the same |
| Grok, a key | `/grok/v1` | Made-up only | 403, from memory |
| Grok, a subscription | `/grok/v1` | Made-up only. One login, and on its own machine alone | nobody has seen it |
| Gemini, a key | `/gemini/v1`, and `/` for Claude Code with one of its models | Neon on a real key, on 2027-01-01: a short answer, and a chat of four turns with tools in Claude Code. The change to another key: made-up only. Its words for a refused key are from Google's forum and its pages of 2027-01-01 | 402 |
| Gemini, a Google AI plan | none: `sr agy` and `sr agent gemini` start Google's own program | Some runs on a real login, on a Mac on 2027-01-01. Otherwise Google's program led by a made-up model | |
| OpenRouter | `/openrouter/v1` | Made-up only | 402, and 403 for the key's own limit |
| DeepSeek | `/deepseek/v1` | Made-up only | 402 |
| Together | `/together/v1` | Made-up only | 402 |
| Fireworks | `/fireworks/v1` | Made-up only | 402, and 412 for a suspended account |
| OpenCode Zen | `/opencode-zen/v1` | Made-up only | 401 with `CreditsError`, from memory |
| Z.AI | `/zai/v1` | Made-up only | 429 with 1113, 1308, 1309, 1310 or 1314 |
| Any other that speaks as OpenAI does | `/<name>/v1` | Made-up only | 402, or the usual words |
| Azure OpenAI, when no Codex account can answer | none | Upstream reports | |
| Amazon Bedrock | `/bedrock` | Upstream reports | |

A Google login is never in the pool, since Google allows it in its own programs alone: see [Gemini](#gemini). Subscriptions of Cursor and GitHub Copilot are not supported.

## A provider with a key

```bash
sr add-key --provider deepseek
```

It asks for a name and the key. Then point your program at `http://127.0.0.1:31415/deepseek/v1`, with any word as its key, or the [token of the daemon](running.md#settings) if it has one. Subrouter puts the real key in its place.

Add a second key, and a chat goes on with that one when the first has no money left, is refused, or is asked too fast. When no key is left, the program gets the provider's own answer. A key on a box serves the chats of your other machines too.

What a key has left is shown only where the provider tells it. For most of them `sr status` says whether the key works, and no more. A key for Gemini says `unchecked` until its first answer, since the daemon does not ask Google about it.

Each provider's address can be changed with a word for `serve`, such as `--qwen-upstream`, for another region or a gateway. For Beijing, Qwen's are `https://coding.dashscope.aliyuncs.com/v1` (`--qwen-upstream`), `https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1` (`--qwen-token-upstream`) and `https://token-plan.cn-beijing.maas.aliyuncs.com/apps/anthropic` (`--qwen-anthropic-upstream`).

**A provider that is not in the list** needs no new version, if it speaks as OpenAI does: `subrouter serve --openai-compatible acme=https://gateway.acme.test/v1`. On a server that goes into `SUBROUTER_EXTRA_ARGS` in `/etc/default/subrouter`. After `sr setup`, add it behind `--` in the file of the service, the LaunchAgent or the systemd service. A later `sr setup` leaves it there. Its key goes in with `sr add-key --provider acme`, and with `--new` as well when the name is one letter from a provider of the list. To add one to the program itself, see [Add a provider](provider-adapters.md).

## Kimi, Qwen and Grok with a subscription

`sr kimi add <label>` signs a Kimi subscription in, beside the login of the Kimi program itself. `sr kimi -p "..."` starts Kimi on the pool. Only `-p` works: in its window the Kimi program could switch to another login.

`sr qwen` starts Qwen Code on your Token Plan keys. It leaves out your saved settings, extensions and tools, and cannot go on with an old session. `sr qwen login <account>` signs in at Alibaba's console, with Alibaba's own program `bl`. That is only for the figures in `sr status`.

With both, `--account <name>` stays on one account, and then nothing goes to another one. `sr kimi --help` and `sr qwen --help` say the rest. Plain `kimi` and `qwen` go past Subrouter.

`sr grok add` signs a Grok subscription in. It has no program of its own here: point one at `/grok/v1`.

## Gemini

There are two ways, and they have nothing to do with each other.

**With a Google AI plan**, through Google's own program, the [Antigravity CLI](https://antigravity.google/docs/install/). Sign in there once:

```bash
sr agy login
sr agy                     # Google's program as it is
sr gemini                  # the same, on the account that is next once you have several
sr agent gemini -m gemini-4-neon -e high -f brief.md
sr image a hover tank on sand, seen from above -o tank.png
```

`sr image` has that program make a picture of your words, in about half a minute, and puts it where `-o` says, as `.png` or `.jpg`. Without `-o` it goes into the folder that you are in. It counts on the same limits.

The login stays in that program. Subrouter never reads it, and nothing of it goes through the daemon. `sr status` has a table for Gemini with what is left of Google's limits, as `agy` said it last, and asks anew behind a look at a terminal. Claude's and GPT's models in `agy` have limits of their own, and a line of their own there. So the first look shows nothing of it. [One agent starts another](clients.md#one-agent-starts-another) has the rest, and [What Google allows](design/google.md) the reasons.

**Another Google account** is one command, and a sign-in on Google's page:

```bash
sr google add work
```

From then on `sr gemini`, `sr agent gemini` and `sr image` each begin on the account that the router would choose, as chats of Claude Code and Codex do: the one that loses most, and none that is used up. When all are, they say until when the first is, with exit code 75. A conversation goes on in the account where it began, also by `sr gemini --continue` and `--conversation <id>`. `sr` has a row for each account. The login that `agy` has already is the first, called `agy`.

`sr google add work` also signs an account in again, and `sr google remove work` takes it out. If Google closes one, the others beside `agy`'s own stand still until `sr google resume`. Whether Google's terms allow you several accounts is your own decision.

**With an API key** from [Google AI Studio](https://aistudio.google.com/apikey), on the pool. **Each question then costs money**, whatever plan you have:

```bash
sr add-key --provider gemini
sr try-key gemini          # one short question, for a fraction of a cent
```

Google AI Pro and Ultra include credits for such a key each month. They are spent before your own money, and only who [claims them](https://aistudio.google.com/learn/claim-google-ai-plan-credits-in-ai-studio) gets them. [AI Studio](https://aistudio.google.com/billing) shows what is left.

**In Claude Code** such a model works like one of Claude's:

```bash
sr claude --model gemini-4-neon
```

In a chat that is open, `/model gemini-4-neon` goes over to it, and `/model opus` back. Plain `claude` does the same after `sr setup`. Naming such a model is what lets it cost money: nothing goes over to it by itself.

- **Thinking, tools, pictures and PDFs** work as with Claude, and `/effort` counts. `max` is Google's `xhigh`. A model without that level gets `high`.
- **The window.** Claude Code says at the start that it does not know the model, and takes it to have a million tokens (2.1.358). That is right for Gemini 4.
- **After a change of model** the other one reads the whole chat anew, and not what the first one thought.
- **What is missing:** Claude Code's own web search, which Anthropic runs. Claude Code's price counts the model as one that it does not know. `sr stats` goes by Google's list.

**Any other program** that speaks as OpenAI's chat completions do goes to `http://127.0.0.1:31415/gemini/v1`.

- **Models:** `gemini-4-carbon`, `gemini-4-neon`, `gemini-helium` and `gemini-4-hydrogen`, and the older ones. Any name goes through as it is.
- **Thinking:** `reasoning_effort` `low`, `medium` or `high`. Google refuses `minimal` with a 400, but for `gemini-helium`. Thinking is paid as output.
- **Cache:** Google keeps the beginning of a chat by itself, and reading it costs a twentieth. From 2027-01-12 on, writing it costs a quarter more than other input.
- **A key without money** gets 402, one over its day's limit 429 with the time to wait, and a refused one 400, 401 or 403. Each hands the turn to the next key.

## A paid way out

When no plan has room, Codex can go on with an API key of OpenAI or at Azure OpenAI, Claude with an API key, and Claude's Fable at Amazon Bedrock. Each request then costs money. So beside a plan nothing of it is used before you say so, on each machine that has such a key:

```bash
sr config set pay_when_plans_are_spent on
```

- Until then `sr status` names what is set up and not used. `off` in place of `on` ends that line.
- Such a key answers once no plan and no credit of any machine has room, and the chat goes back as soon as a plan has some.
- Where no machine has a plan of Claude, its keys serve without a word, and so do those of OpenAI where none has a Codex plan. `off` ends that too.
- What you start by its name needs no word: a chat that names its key, `sr az codex`, `sr oai codex` and `sr claude-aws`. Nor do the other providers on this page, which have nothing but keys.

**Extra usage at Claude** needs its own word, wherever it is on: `sr config set pay_when_plans_are_spent extra_usage`. That is `on`, and has a Claude account that is past a limit go on with the extra usage that you turned on at claude.ai, after every plan and after a saved reset that may be used. `sr status` says `on extra usage` then. A request that meets the limit on its way is billed by Anthropic whatever stands here.

**The credits of a Codex account** are no such case. An account that has some goes on with them after its limit, once no plan has room, and `sr status` says `on credits`. Nobody has seen yet what OpenAI answers there: what the program does rests on OpenAI's usage page.

**Codex.** Set these for the daemon:

```bash
SUBROUTER_AZURE_CODEX_ENDPOINT=https://<resource>.openai.azure.com/openai/v1
SUBROUTER_AZURE_CODEX_API_KEY_FILE=<file with the key>
SUBROUTER_AZURE_CODEX_MODELS="gpt-6*"          # which models may go there; without it all
```

`https://api.openai.com/v1` with an OpenAI key works in the same way. A request that the provider refuses because of what it says is not sent there. Nor is one that met a refusal which passes, or that could not leave this machine: it waits. What a box has of this serves only the chats that the box itself places. `SUBROUTER_AZURE_CODEX_DEPLOYMENTS="<model>=<deployment>"` is for a deployment with another name than its model, and `SUBROUTER_AZURE_CODEX_CONFIG_FILE` names a file with several resources.

`sr az` shows what is set. `sr az test gpt-6.2-sol` sends one request to Azure only, and `sr az codex` starts Codex there. `sr oai codex` starts it on an OpenAI key that is set here, and not on one of `sr add-key`. `SUBROUTER_AZURE_CODEX_DISABLED=1` turns all of it off.

**Claude.** `serve --bedrock --bedrock-region us-east-1` opens Bedrock with the AWS login of the daemon's user. `sr claude-aws` starts Claude Code there. A Fable request goes there when no plan of any machine has Fable left, before Opus stands in. Set `--bedrock-gateway-token` too on a machine that others can reach.

`sr az cost` and `sr spend` add up what both have cost, at the list prices that the program knows. A model that it does not know counts as nothing. The bill of the provider is what counts.

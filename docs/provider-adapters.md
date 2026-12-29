# Providers beside Claude and Codex

A provider that takes a key is one row in `internal/providers/table.go`, and Kimi and Grok by login are rows too. What a row leaves out goes by a common rule, so most rows are a name and an address.

If a provider speaks as OpenAI does and you only want to use it yourself, you need no row: `subrouter serve --openai-compatible name=https://host/v1`.

## Add a provider

1. **Write the row.** The path of its door is the first part of the address here, and `--PATH-upstream` is made from it.

   ```go
   {Name: "acme", Pays: "credits, per token", Doors: door("acme", "https://api.acme.example/v1")},
   ```

   | Field | Fill it in when |
   |---|---|
   | `Also` | people type other names for it |
   | `Models` | its bare model names all begin alike: `"glm-"` |
   | `Slash` | its models are called `vendor/model` |
   | `KeyPage` | `/models` does not open for a good key alone. With `NotAsked` the daemon asks nothing, and a key shows by its turns whether it is good, as at Gemini |
   | `Doors` | it has two protocols, or another address for somebody who signed in (`Login`), or speaks Anthropic's messages (`Speaks: Messages`) |
   | `Prepare` | it wants a header beside `Authorization: Bearer` |
   | `Read` | step 3 shows that an answer means something else there |

   Give the address with its version, as the provider's documents do. A client's own `/v1` is dropped where the address ends in a version.

2. **Write a line in `internal/edge/keys_test.go`,** in `vendors`: where the provider's documents put a turn, a model, and what it answers when a key has no money. `TestEachDoorOfTheTableHasALine` fails until it is there.

3. **Play it:** `go test ./internal/edge -run TestScenarios -kind what-each-answer-does-to-a-turn-by-key`. The new provider should stand in each line beside the others. If a key without money does not hand the turn on, the common rule (`Common` in `read.go`) does not know the words. Write a `Read` that asks `common` first and corrects it, as `zaiRead` does.

4. **Write the new tape** with `-update`, and look at the difference.

5. **Tell people:** a row in the table of the README under "API-key providers", and one under "What has been shown" below, with what showed it.

If a program does not reach the provider, look at the first part of its address. One that is no door is taken for a Codex turn: it goes to a Codex account, or gets 503 `no accounts available` where there is none. A door whose provider has no key here gets the same 503.

## What an answer does to a turn

| It means | The turn | The key |
|---|---|---|
| no money or plan left | goes to the next key, here or on another machine | rests until the time that the provider named, or for ten minutes |
| the key or login is refused | goes to the next key | takes no turn until there is a new one, or for an hour |
| the plan lacks the model | goes to the next key | stays good for other models |
| too many at once | goes to the next key | rests only if the provider named a time |
| the provider has no room | goes out again with the same key, twice | stays good |
| the request is at fault | the client gets the answer | stays good |

When no key is left, the client gets the provider's own answer.

## What has been shown, and by what

"In the net" means that `internal/edge` plays the whole program against a **made-up provider**: the address, the change of key and the sign-in work as this page says. It is not a real turn, and it cannot see that a provider changed something. No real turn is on record for any row below. If you make one, write its date here.

| Provider | Address here | In the net | A key without money, by |
|---|---|---|---|
| OpenRouter | `/openrouter/v1` | yes | its page on errors: 402, and 403 for the key's own limit |
| DeepSeek | `/deepseek/v1` | yes | its page on errors: 402 |
| Together | `/together/v1` | yes | its page on errors: 402 |
| Fireworks | `/fireworks/v1` | yes | its page on errors: 402, and 412 for a suspended account |
| OpenCode Zen | `/opencode-zen/v1` | yes | memory: 401 with `CreditsError` |
| Z.AI | `/zai/v1` | yes | its page on error codes: 429 with 1113, 1308, 1309, 1310 or 1314 |
| Kimi, by key | `/kimi/v1/messages` | yes | its page on errors: 429, where the words say if it is the plan, too many turns or no room |
| Kimi, by login (`sr kimi login NAME`) | the same | sign-in, a slow renewal, a full disk, a login that ended | the same |
| Grok, by key | `/grok/v1` | yes | memory: 403 |
| Grok, by login (`sr add grok`) | the same | as Kimi's. One login at a time, and on this machine only | not shown |
| Gemini, by key | `/gemini/v1` | yes | its page on errors: 402 for spent credit. Its words for a refused key and a day's limit are from Google's forum |
| Qwen Coding Plan | `/qwen/v1` | yes | its page on errors: 429 with `insufficient_quota` or "allocated quota exceeded" |
| Qwen Token Plan | `/qwen-token/v1`, `/qwen-anthropic/v1/messages` | yes, both | the same |
| One that you declare | `/NAME/v1` | yes | 402, or the usual words |
| Azure, for Codex | none: it stands in when no Codex account can | that it takes the turn, the next one and a new chat | not shown |

The pages were read on 2026-12-29. For Beijing, Qwen's addresses are `https://coding.dashscope.aliyuncs.com/v1`, `https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1` and `https://token-plan.cn-beijing.maas.aliyuncs.com/apps/anthropic`: give them with `--qwen-upstream`, `--qwen-token-upstream` and `--qwen-anthropic-upstream`.

## Programs that are started for you

`sr kimi` and `sr qwen` start the provider's own program with its address set to this router, for that one start. `sr kimi` takes a question on the command line and never a chat. Plain `kimi` and `qwen` go past the router. A leading `--account NAME` holds the program to one account, and then nothing goes to another one. `sr kimi --help` and `sr qwen --help` say the rest. Any other program is pointed at the address above by hand.

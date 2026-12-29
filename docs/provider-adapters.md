# Add a provider

A provider that takes a key is one row in `internal/providers/table.go`, and Kimi and Grok by login are rows too. What a row leaves out goes by a common rule, so most rows are a name and an address.

[Providers](providers.md) says which ones there are and what has been shown for each. If a provider speaks as OpenAI does and you only want to use it yourself, you need no row: `subrouter serve --openai-compatible name=https://host/v1`.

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

5. **Tell people:** a row in the table of [Providers](providers.md), with what showed it.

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

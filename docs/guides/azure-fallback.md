# Finish Codex turns on Azure

When the Codex pool cannot serve a Responses request, Subrouter can finish it on Azure OpenAI instead of returning the error. The pool comes first: Azure runs only after the request has spent five pool retries (account failover and transport retries draw on one shared budget), or when account selection fails outright. Quota (429), broken credentials (401/403), upstream faults (408/5xx), and transport failures qualify; a 400 does not, because Azure would reject it the same way for money.

This is upstream's feature. It is off until you name an endpoint.

## Set it up

One Azure resource:

```bash
export SUBROUTER_AZURE_CODEX_ENDPOINT="https://YOUR_RESOURCE.openai.azure.com/openai/v1"
export SUBROUTER_AZURE_CODEX_API_KEY="<azure-key>"          # or SUBROUTER_AZURE_CODEX_API_KEY_FILE
export SUBROUTER_AZURE_CODEX_DEPLOYMENTS="gpt-5.6-codex=my-codex-deployment"   # only if the deployment name differs from the model
export SUBROUTER_AZURE_CODEX_MODELS="gpt-5.6*"   # optional allow list; empty serves every model
```

Several resources go in a file named by `SUBROUTER_AZURE_CODEX_CONFIG_FILE`:

```json
{"models":["gpt-5.6*"],
 "endpoints":[
  {"name":"eastus2","base_url":"https://east.openai.azure.com/openai/v1","api_key":"..."},
  {"name":"openai","base_url":"https://api.openai.com/v1","api_key_file":"/var/lib/subrouter/openai-api-key"}
]}
```

An endpoint may be `https://api.openai.com/v1` with an OpenAI API key: it speaks the same Responses surface with real model names, so it backs the pool when Azure itself is out. `api_key_file` reads the key from a file instead of carrying it inline. `models` limits which requested models the fallback serves; an entry matches exactly or as a prefix when it ends with `*`. A model outside the list keeps the pool's own failure, because paying a metered provider to answer with a different model than the one requested is worse.

Set `SUBROUTER_AZURE_CODEX_DEFAULT_DEPLOYMENT` to catch models Azure has not shipped yet. Azure trails the ChatGPT model list, and the request that needs the fallback is the one the pool refused, so an unmapped model lands on that deployment instead of 404ing. Prefer the `models` allow list plus same-named deployments when Azure does host the requested models, so the fallback never answers with a silently different model.

## Turn it off

`SUBROUTER_AZURE_CODEX_DISABLED=1` switches the whole route off while leaving the endpoint and its key in place, so turning it back on is one environment variable rather than a credential to find again. The switch wins over every other Azure setting, and the daemon says so at startup, because a route that is off looks identical to one that was never set up right up until the pool runs out of quota. Sessions already pinned to Azure fall back to the pool, which drops the reasoning Azure sealed and retries, so they keep working rather than stranding.

## Which failures reach Azure

A turn can also fail inside a stream that started with status 200. The fallback reads the stream before any byte reaches the client and sorts the failure by who can fix it:

- **The client.** Context length, invalid prompt, policy and unsupported parameters pass through untouched. Every provider refuses them the same way.
- **The account.** `usage_limit_reached`, `insufficient_quota` and `usage_not_included` mark the account spent, as a 429 does. Over SSE, Azure then serves the turn. Over WebSocket, the connection closes with 1012 and Codex reconnects on another pool account. Azure serves it only when nothing in the pool can start it.
- **The provider.** Everything else counts as the provider's failure, a code that this proxy has never seen included. Codex ends the turn on an unknown `response.failed`, so forwarding one loses the turn, while catching one costs a single Azure attempt. If Azure refuses it, the client gets the original error. Over WebSocket, the session is pinned to Azure and closed with 1012. The reconnect is refused with 426, which makes Codex switch to HTTP, where Azure serves it.

## A session stays where it was served

After Azure answers, the session is pinned to that endpoint for 30 minutes of activity, and the following turns skip the pool entirely. The pin is written to `azure-codex-pins.json` beside the session store, so a restart does not strand a thread whose history only Azure can read. Session identity is the Codex thread id, not its window index: `X-Codex-Window-ID` arrives as `<thread>:<window>`, the window number changes while the conversation does not, and treating each window as a new session reset both the pin and the account stickiness. Prompt caching is per-deployment and keyed on an identical prefix, so alternating between ChatGPT and Azure turn by turn would re-upload the whole conversation as a cache miss on both sides. Subrouter forwards the `prompt_cache_key` Codex sends, and derives a stable one from the session when it is absent. With several endpoints configured, a session hashes to one of them and stays there.

## Test it

Send a request through the route without waiting for an outage:

```bash
sr az status          # which endpoints the daemon armed
sr az test            # one forced request; run twice, the second reports cached tokens
sr az cost            # what the fallback has spent
sr az codex exec "..."  # Azure only, also: sr azure codex
sr oai codex exec "..." # OpenAI API keys only, also: sr openai codex
```

`sr az codex` and `sr oai codex` use the daemon's configured API keys and require a daemon that advertises `codex_provider_selection` in its health response. Azure selects `/openai/v1` endpoints; OpenAI selects `/v1` endpoints from the same configuration. Failures never cross providers or reach the subscription pool. Unsupported paths (including remote compaction and the subscription model catalog) return an error. Both launchers disable WebSockets and use HTTP Responses.

`sr az test` sends a fixed prompt long enough to be cacheable, so the second run's `cached=` count is real evidence that the prompt cache is being reused. Forced requests skip the pool and never pin the session; a broken endpoint surfaces as an error instead of a silent ChatGPT answer.

## What changes in the request

Codex bodies carry fields the Responses API does not take (`session_id` on every turn), and a Codex release can send a value an older Azure model version refuses (`reasoning.context="all_turns"`). Known ChatGPT-only fields are stripped, and a 400 that names one field is retried once without it, up to three times. That includes a settings key inside a single input item (`input[39].namespace`), but never a whole turn or the keys that carry one (`content`, `role`, `arguments`, and the like): dropping those would quietly send a different conversation. Reasoning moves freely inside OpenAI and not at all across providers. Measured on gpt-5.6-sol: a reasoning blob produced by a ChatGPT subscription account is accepted by any other subscription account and by an OpenAI API key, and the reverse holds; Azure refuses every OpenAI blob and OpenAI refuses every Azure blob. So subscription-to-subscription and subscription-to-API-key moves are lossless, and only the Azure boundary costs the model's private reasoning. Both directions of that boundary are repaired the same way: the sealed items are dropped and the turn is retried, on the Azure route going in and on the pool route coming back.

A conversation that starts on the ChatGPT pool and then falls back carries reasoning blobs sealed by the provider that made them, and Azure answers `invalid_encrypted_content` with no field named. Those blobs are stripped and the turn is retried, keeping the user's messages, tool results, and any readable reasoning summary. The turn loses the model's earlier private reasoning trace, which is the cost of crossing providers mid-conversation, and it is the difference between a served answer and a hard failure. Each rejection is remembered per endpoint and deployment for six hours, so a long session does not re-upload its whole conversation every turn to rediscover the same refusal, and an Azure model upgrade that starts accepting the field is picked up on its own.

## Cost

Azure is metered, unlike the subscription pool, so every served request is priced into `azure-codex-cost.jsonl` next to the session store and summarized at `/_subrouter/azure-codex-cost`. `sr az cost` prints it, and `sr` status grows a spend line once the fallback has run. Cached input is billed at the cached rate rather than the full one, and a model with no price entry contributes zero rather than a guess.

`curl -s http://127.0.0.1:31415/_subrouter/health` lists the armed endpoints by name under `azure_codex`. Only `/responses` falls back; `/responses/compact`, the model catalog, and `/alpha/search` are ChatGPT-backend endpoints with no Azure equivalent. Team credential storage (`sr storage team`) refuses this fallback, like the other personal-credential routes.

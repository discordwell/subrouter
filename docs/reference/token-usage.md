# Token usage

The server counts the tokens every successful model turn spent, per UTC hour, provider, serving account (the final one after any failover), model, and client. It reads only the usage block the provider reports at the end of a response: OpenAI Responses (`response.completed` over SSE or WebSocket, or a plain JSON reply), chat completions (`usage.prompt_tokens`/`completion_tokens`), and Anthropic messages (`message_start` plus `message_delta`, or a plain JSON reply). A turn whose usage could not be read still counts in `requests` and in `requests_without_usage`, never as a zero-token turn.

Counts follow OpenAI's convention: `input_tokens` is every prompt token, and `cached_input_tokens` and `cache_write_input_tokens` are parts of it (Anthropic's cache reads and writes are added back in to match). `reasoning_output_tokens` is part of `output_tokens`.

`srq tokens` shows this machine's accounts, with their cost at API list prices and how far the tokens moved each meter.

## Read it over HTTP

```sh
curl -s -H "Authorization: Bearer $SUBROUTER_ADMIN_TOKEN" \
  "https://subrouter.example/_subrouter/token-usage?since=24h"
```

`since` takes a duration (`24h`, the default) or an RFC3339 time, and reaches back at most 30 days. The reply is `{"since", "generated_at", "rows": [...]}`, one row per hour, provider, `account_id`, model, and client, with `requests`, `requests_without_usage`, `input_tokens`, `cached_input_tokens`, `cache_write_input_tokens`, `output_tokens`, and `reasoning_output_tokens`. The endpoint needs admin access.

For a team rollup by computer and connected account, use the private
`/_subrouter/device-usage` endpoint with the same `since` parameter. It
aggregates the retained rows by provider, serving account, model, and client
label and returns first/last hour, request and token totals, account switches,
and upstream errors. `X-Subrouter-Client` is the client label; the `sr`
launchers use the machine's short host name by default, or
`SUBROUTER_CLIENT_NAME` when a team wants a stable enrolled label. This view
contains counters only and is admin-gated; it does not store or return
prompts, completions, credentials, or raw IP addresses.

## Which client

The client is, in order: the `X-Subrouter-Client` header (1-64 characters from `A-Za-z0-9._-`, otherwise ignored); `user:<hash>` from the user email header, the same short hash the request log uses; the tailnet node name behind the connection when the peer is on a tailnet; otherwise `unknown`. `sr codex`, `sr claude`, and the native provider relay send `X-Subrouter-Client` with this machine's short host name; set `SUBROUTER_CLIENT_NAME` to choose another. The header is stripped before the request leaves for the provider.

## Fields of a row

Rows also carry these fields, each left out when zero, so older logs and older readers still work:

- `account_switches`: turns served by an account that had not served the same session and model within the last hour, while another account had. Caches are per model, so the key is the session and its pool model, and each keeps the last four accounts that served it: concurrent requests of one session that finish out of order on the accounts one failover moved between count that failover once. `account_switch_input_tokens` is the cold part of those turns' input (input minus cache reads), the prompt that went upstream without a warm cache. `account_switches_in_request` is the part a retry layer caused mid-request (failover after the placed account failed); the rest moved at placement (eviction, rebalance, or a reconnect after a failed WebSocket turn). Turns the fallback chain answers (`account_id` `fallback`) are not tracked, and neither are sessions named only by a one-shot `Idempotency-Key` or the per-connection fallback id. The memory is in process, bounded at 20,000 sessions with the least recently seen forgotten first, so the first turn after a restart is never a switch.
- `ttfb_count`, `ttfb_ms_sum`, `ttfb_ms_max`, `ttfb_ms_buckets`, and the same four for `duration`: time from the request's arrival to the first response byte and to the end of the response (for a WebSocket turn, from its `response.create` to the first upstream message and to the terminal event). Buckets are counts per upper bound of 250 ms, 500 ms, 1 s, 2 s, 4 s, 8 s, 16 s, 32 s, 64 s, 128 s, 256 s, then everything slower, with trailing empty buckets dropped. Sums, counts, and buckets add across rows and the max takes the larger, so any set of rows can be merged and a percentile estimated from the buckets.
- `stop_reasons`: turns by the provider's stop or finish reason (`end_turn`, `tool_use`, `max_tokens`, `stop`, `length`, `completed`, `incomplete:max_output_tokens`, `failed`, ...). At most 16 labels per row; the rest count as `other`.
- `upstream_errors`: model requests whose final upstream response was not 2xx, by status (`{"429": 3}`). They are not counted in `requests`.

## In `sr status`

`sr status` against a server prints one line per provider for the last 24 hours: turns, input tokens and the cached share, account switches with the input tokens they sent cold, the estimated p95 time to first byte, and upstream errors. Rate-limit headroom per account is not repeated here; it is the quota windows `sr status` already shows from `/_subrouter/usage-status`.

## Where it is stored

Rows are written to `token-usage.jsonl` next to the session store every few minutes and at shutdown, and kept for 30 days. No prompt or completion text, email address, or credential is stored; only the counts above. A turn the Azure or Fable fallback answers after the pool gave up is counted under `account_id` `fallback`. Requests the Bedrock gateway or a pinned Azure session serve directly are not in this view yet; their spend stays in `bedrock-cost.jsonl` and `azure-codex-cost.jsonl`.

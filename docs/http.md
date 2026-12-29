# Routes and headers

For programs that talk to the daemon. A path under `/_subrouter/` asks the daemon itself. Nearly every other one goes to a provider.

## Headers that a client can send

| Header | What it does |
|---|---|
| `X-Subrouter-Session` | the id of the chat. It decides which account answers, and so whether the cache is there. Claude Code and Codex send ids that Subrouter knows. Another program should send one |
| `X-Subrouter-Agent` | `claude` or `codex`. Without it the daemon goes by the other headers and the path, and takes Codex when nothing tells |
| `X-Subrouter-Account-ID` | this account and no other. A key of another provider is `<provider>:<name>`. With a token of the role `membership` it is ignored |
| `X-Subrouter-Preferred-Account-ID` | the account on which a new chat begins, as long as it takes chats |
| `X-Subrouter-User-Email` | who is working, for the figures. Nobody checks it. It is kept with the chat for up to 30 days, and the log has a hash of it |
| `X-Subrouter-Client` | a name for the machine, for the figures. `SUBROUTER_CLIENT_NAME` sets what `sr` sends |
| `X-Subrouter-No-Retry` | the first failure comes back at once |
| `X-Subrouter-Retry` | `interval=2s,max-wait=20m`, either alone too: how a turn waits at its account while the provider has no room, for an hour at most. From another machine it counts after `sr config set clients_choose_waits on` |

None of them reaches a provider. The login that the client sends does not either.

When no account can take a request, `X-Subrouter-Reason` says why in one word, and the body says it in a sentence. A 401 is about your token and has neither.

## Routes

On this machine they need no token, until the server has [tenants](hosting.md#tenants). A web page in a browser cannot call them. From another machine most need [a token of the role `admin`](machines.md#tokens), as `Authorization: Bearer <token>`. Some answer on this machine only, and the address for the internet has the fewest.

| Route | What it answers |
|---|---|
| `/_subrouter/health` | whether it runs, and which build. Needs no token from anywhere |
| `/_subrouter/ready` | 503 while it stops, and after a start until the limits have been read once, for ten seconds at most. Needs no token either |
| `/_subrouter/usage-status` | each account: what is left, and whether it takes new chats |
| `/_subrouter/peers/usage-status` | the same for each box |
| `/_subrouter/pool`, `/_subrouter/pool.json` | the accounts in their order, as a page and as data |
| `/_subrouter/sessions` | which account each chat is on |
| `/_subrouter/burn.json` | how fast the limits are being used |
| `/_subrouter/token-usage?since=24h` | tokens by hour, account, model and client, 30 days back at most. With `by=client` the hours are added up, and `/_subrouter/device-usage` is another name for that |
| `/_subrouter/account-ledger?weeks=12` | what each account gave and what was used |
| `/_subrouter/metrics` | for Prometheus: requests, answers, chats, failovers and what is left of each account. A new process begins at 0 |
| `/_subrouter/account-state` | how each Claude and Codex account counts now, and until when one is held out |
| `/_subrouter/claude-credential-deaths`, `/_subrouter/codex-capacity` | which Claude logins ended, and how often OpenAI had no room |
| `POST /_subrouter/reload-accounts` | reads the logins again |
| `POST /_subrouter/drain`, `/_subrouter/resume` | takes no new chats, and takes them again |

`routeTable` in `internal/proxy/routes.go` has them all. Those that use up a reset or remove an account are left out here on purpose. Take `sr` for that: it looks before it asks.

The same routes answer on a socket, `control.sock` in the folder of the daemon, which only its user can open. There they need no token on a server with tenants either:

```bash
curl --unix-socket ~/.subrouter/control.sock http://x/_subrouter/usage-status
```

### The rows of `token-usage`

Each row is one hour, provider, `account_id`, model and client, in the time of UTC. It counts `requests`, `input_tokens` (every token of the prompt), of these `cached_input_tokens` and `cache_write_input_tokens`, `output_tokens`, and of these `reasoning_output_tokens`. A request whose tokens could not be read stands in `requests_without_usage` too. Beside them:

| Field | What it says |
|---|---|
| `account_switches`, `account_switch_input_tokens` | how often another account answered than the hour before, and what that sent without a cache |
| `ttfb_*`, `duration_*` | the time to the first byte and to the end: count, sum, most, and how many fell under 250 ms, 500 ms, 1 s and so on, doubling |
| `stop_reasons`, `upstream_errors` | how answers ended, and which refusals were final, by status |

A field of this table that is zero is left out. No text and no login is stored there. The `account_id` of a Codex account is `codex-owner-` with a hash, or its email address if it was stored long ago. What Azure or Bedrock answered in place of the pool stands under the account `fallback`.

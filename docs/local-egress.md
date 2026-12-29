# Team vault with local egress

Each developer runs Subrouter on `127.0.0.1:31415`. Codex and Claude send requests to that daemon. The daemon asks `cmux.com` for a credential lease, then sends the provider request from the developer's machine.

The central service stores provider refresh tokens and API keys in the team's Subrouter Durable Object. A client receives only the selected provider access token or API key, account metadata, a credential generation, and lease timestamps. It never receives a provider refresh token or ID token.

## Refresh invariants

- Only the team's Durable Object calls provider token endpoints.
- OAuth upload and repair complete one forced central refresh before success. This adopts the current refresh chain and makes the laptop's copied chain stale when the provider rotates it.
- Refreshes for one account are single-flight.
- A successful refresh atomically stores the new access, refresh, and ID tokens before a lease is issued.
- `invalid_grant` and explicit refresh-token failures mark the account as needing repair.
- A transport failure or malformed success response is ambiguous because the provider may have rotated the token. The account is frozen and the old refresh token is never retried.
- `sr account repair <id>` replaces the credential chain in place and clears its sticky sessions.

The logical lease lasts five minutes and the local daemon discards it fifteen seconds early. OAuth access tokens remain usable until the provider's own expiry, even after the logical lease ends. API keys cannot be made short-lived by Subrouter, so they remain the highest-impact credential type.

Provider failures reported by a lease holder create only best-effort, process-local avoidance bound to an opaque session capability issued by the server rather than the caller-supplied session name. They never modify shared account scores, cannot target a different issued capability, and may be evicted under load rather than reduce service availability. Durable sticky assignment remains keyed by the client session ID for compatibility and is not an ownership boundary. Terminal reports consume sibling leases for the same capability and account (within the same model pool for quota failures); a credential repair clears credential-bound avoidance immediately, while untrusted quota avoidance is capped at 15 minutes. This defensive memory is intentionally volatile: restarting the central serving process clears it, after which authoritative usage refresh and fresh provider responses rebuild routing evidence.

The local machine stores a revocable Stack session in `~/.config/subrouter/cloud.json` with mode `0600`. This session authenticates the user and team to `cmux.com`; it is separate from provider refresh-token custody. `sr logout` revokes that exact session, removes its tokens, and switches credential storage to local. It takes no arguments: `sr logout codex` refuses and points at `sr codex logout`, which signs your own Codex CLI out of `~/.codex`.

## Credential storage

`sr storage` reports the authoritative credential source. `sr storage team` leases shared credentials from the selected Stack team. `sr storage local` keeps provider credentials on the current machine while still sending requests through its loopback daemon. `sr storage legacy` leaves them with this machine's daemon.

A command goes to another machine only when it names one (`--server <box>`, or `SUBROUTER_CODEX_SERVER=<box>` before it). `sr box` lists them. Existing configurations with a complete cmux.com login migrate to team mode, while configurations without a login retain legacy behavior.

## Authorization

The API resolves Stack membership and permissions on every request. `subrouter:use` can list accounts and lease access credentials. `subrouter:manage_accounts` can upload, repair, and delete credentials.

The local daemon binds only to loopback and asks this machine's own programs for the `token` of `config.json`, which `sr setup` makes and `sr` gives them. This prevents another operating-system user on a shared Linux host from spending team credentials through the loopback port. Health and readiness probes remain unauthenticated. Cloud mode fails closed if login, team selection, or the local daemon is unavailable. It never silently routes through a legacy shared host or a local personal credential store.

## Begin

`sr login` signs in at `cmux.com`, the service of upstream's company. This repository holds no part of it, so whether a team gets in is decided there.

1. `sr login`, then `sr storage team`.
2. Import one low-use account with `sr account import --only <label>`.
3. Make a real Codex or Claude request from that machine. It must leave from here.
4. Only then run `sr account import --all --dry-run`, review the list, and confirm it with `sr account import --all --yes`.

An import moves a login that has a refresh token: the vault renews it from then on, and this machine no longer has it. Keys and setup tokens are copied. Your own logins in `~/.claude` and `~/.codex` are never among them. `sr logout` selects local storage; to use an imported login here again, sign in anew.

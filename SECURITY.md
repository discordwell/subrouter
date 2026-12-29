# Security

Subrouter holds logins and sends requests with them. A hole in it can cost somebody an account.

## Report a problem

Report it in private: open the [Security tab](https://github.com/discordwell/subrouter/security/advisories/new) and choose **Report a vulnerability**. Do not open an issue for it.

Say which version you run (`sr version`), what an attacker needs, and what they get. Steps on a throwaway home folder help most. Never send a real token, login file or chat.

Repairs go to `main` and into the next release. Older releases get none. If upstream has the same problem, we tell its authors in private too.

## Where the secrets are

| What | Where |
|---|---|
| Logins and API keys of the pool | files under `~/.subrouter/codex/`, for your user only. On a Linux server under `/var/lib/subrouter/codex/` |
| Tokens of this machine and of its boxes | `~/.subrouter/config.json`, and its copy `config.last-good.json` |
| Tokens that this machine gave to others | `~/.subrouter/access-tokens.json`, as hashes only |
| The key of the address for other machines | `~/.subrouter/public-tls-key.pem`, where there is such an address |
| Chats | nowhere, unless you [turn that on](docs/transcripts.md). Then in full. A box keeps the last long requests in memory for up to an hour, in no file |

The log names accounts and chats. It must not hold a token, a key, the body of a request or a whole `Authorization` header. If you find one there, report it as above.

## What it assumes

- The daemon listens on `127.0.0.1` only.
- **Whoever can run a program on the machine is trusted.** Any program there can use the pool, read its figures, stop the daemon and use up saved resets, whichever user runs it. A token (`token` in `config.json`) guards chats only, and nothing of the rest. Do not run Subrouter on a machine that you share with people you don't trust. On a server with [tenants](docs/hosting.md#tenants) nobody is trusted for that.
- A web page in a browser on the machine cannot use the pool or give commands. A request that a web server or a tunnel brings needs a token.
- From another machine every chat and every command needs a token with a name. Only `health` and `ready` answer without one. `sr config` does not open an address for others while no token is good there.
- An administrator's token can use up every saved reset and remove accounts. Over the internet it is good only where `public_admin` is on. Revoke one that leaked: `subrouter token revoke <name>`, on a server with `sudo` and `--sessions /var/lib/subrouter/sessions.json`.
- Tailscale decides who reaches the daemon, and not what they may do. It gives nobody commands, unless you name them in `tailscale_access`.
- A box is known by the fingerprint of its certificate. When that is another one, nothing is sent.

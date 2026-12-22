# Security

Subrouter holds logins and sends requests with them, so a hole in it can cost someone an account.

## Report a problem

Report it in private: open the repository's [Security tab](https://github.com/discordwell/subrouter/security/advisories/new) and choose **Report a vulnerability**. Do not open an issue or a pull request for it.

Say which version you run (`sr version`), what an attacker needs, and what they get. Steps that reproduce the problem on a throwaway home folder help most. Never send a real token, login file or transcript.

Fixes go to `main` first, and then into the next release. Older releases get no fixes of their own.

## Where secrets are

| What | Where |
|---|---|
| Codex logins and API keys | `~/.subrouter/codex/accounts/`, one file for each account, mode 0600. On a Linux server, `/var/lib/subrouter/codex`. |
| Claude logins | A folder for each profile under `~/.subrouter/codex/claude/`, or the macOS Keychain. |
| Admin, import and proxy tokens | The daemon's environment, or a file that it names. |
| Transcripts | Nowhere, unless you turn them on. Then they hold every prompt and answer in full. |

The log names accounts and sessions. It must not hold tokens, API keys, request bodies or full Authorization headers. If you find one there, it is a bug to report as above.

## What the defaults assume

- The daemon listens on `127.0.0.1` only.
- **Everything on that address is trusted.** Any program on the same machine can spend the pool and read the admin routes, whichever user runs it. Do not run Subrouter on a machine that you share with people you do not trust.
- On any other address, `serve` refuses to start without a proxy token. Set an admin token too. With neither an admin token nor an import token, every caller that reaches the port is an admin.
- Reaching the daemon over a tailnet is not permission. `--tailscale-auth` admits only the users and tags that you name.

[HTTP routes and request headers](docs/reference/http-api.md#who-may-call-what) says what each token opens.

# Codex accounts

An account is a ChatGPT login or an OpenAI API key that the daemon may spend. `sr codex add <email>` signs one in with a login of its own, so your own `~/.codex` login is not touched.

## Commands

| Command | What it does |
|---|---|
| `sr codex add [<email>] [--device-auth]` | Signs one account in through a throwaway `CODEX_HOME` and stores it in the selected pool. The email pins who must sign in, and a login as anyone else is refused before anything is stored. The email is the address alone, and `--email <email>` is the same pin. An email one character from a stored login of that pool asks first which one you meant; without a terminal it warns and keeps the email typed. `sr add codex`, `sr add openai`, `sr add chatgpt`, `sr codex addr` and `sr addr codex` are the same add. |
| `sr codex list [--ids]` | Lists the stored accounts. `(not serving)` after the plan marks one the daemon refuses. Where two records share a login email, each is named `<email> (workspace <id>)`, as in `sr status`. `--ids` adds each stored key. |
| `sr codex status [--json]` | Shows the usage tables. |
| `sr codex remove <account>` | Removes one account, named by its whole stored key, login email, display name or API-key label. |
| `sr codex switch [<email>]` | Makes a pool account your own Codex login in `~/.codex`, OpenCode and pi. If the pool was serving the account's login, it no longer does, and the switch says so. An API key keeps serving. `sr codex use` is the same. |
| `sr codex pick` | Switches to the recommended account, at the same cost. |
| `sr codex import` | Stores your own `~/.codex` login as a record. The pool does not serve it. |
| `sr codex reset <name\|email>` | Spends that account's saved reset credit. It does not come back. |
| `sr codex trace <email>` | Shows the account's OAuth refresh breadcrumbs. |
| `sr codex usage [days]` | Shows API-key spend. |
| `sr codex isolation-check [--json]` | Names each record the daemon refuses, with its reason, and changes nothing. |
| `sr codex migrate-isolation [--device-auth]` | Signs each refused record in again, one isolated login at a time. |
| `sr codex attest-legacy [--only ACCOUNT]...` | Proves records stored before isolated logins isolated, without a browser. |
| `sr codex enroll-isolated --retiring-state-dir PATH` | Stages a whole isolated store for a cutover ([Upgrades](../upgrades.md)). |
| `sr codex login`, `sr codex logout` | Run the real Codex CLI against your own `~/.codex`, never a pool account. |

## How a command is read

Every command in the table can be spelled `sr codex <verb>`. The bare verb
(`sr list`) and the verb-first spelling (`sr list codex`) are the same command,
and so are `cx <verb>` and `subrouter cx <verb>`. After
`sr codex`, an account word is read in any letter case, and the aliases `ls`,
`rm`, `use` and `addr` are the commands they stand for. A command that names
both providers, such as `sr codex remove claude work`, is refused and runs
nothing. The answer names the command under each provider that takes it, a
Codex add only with an email or no account, or, for a `--server` spelling of
any verb but `reset`, says only to name one.

With a server selected (`sr server use`, or `SUBROUTER_CODEX_SERVER`), `add`,
`list`, `usage`, `pick` and `remove` act on that server's pool. `switch` with an
account and `import` refuse, and `switch` with no account shows that server's
status. `status` shows this machine's pool and then each configured server's.
`sr codex reset <account>` is not routed: it finds the one daemon that holds
the account by its exact name, and `--server <server>` names one. Bare
`sr reset` is another command, the redeem of a Codex account that is out, and
it follows the selected server.

Every other word after `sr codex` goes to the real Codex CLI, with these
exceptions, which start nothing:

- A word that reads as an account command and means nothing to Codex
  (`rename`, `move`, `push`, `upload`, `env`) is answered with one line.
- A single word one letter from an account verb, such as `sr codex ad`, gets
  `Did you mean: sr codex add`.
- An account command after Codex's own options, such as
  `sr codex -m o3 list`, is answered with the command without them.
- `sr codex <email>`, with no other word, shows that account, as `sr <email>`
  does.

To send such a word to Codex as a prompt, put `--` before it:
`sr codex -- move`. `sr codex g`, `sr codex gui` and `sr codex add-key` are
not among the account words, and they reach Codex as prompts. Use `sr g` and
`sr add-key`.

## Two workspaces with one email

Personal and team ChatGPT workspaces can use the same email. Add each workspace
with a separate `sr codex add <email>` login and select the workspace in the
browser. New accounts use a stable key derived from the provider user ID and
workspace ID. Email is display data. Existing identifiers stay valid, including
after an email change. `sr status`, `sr status --json` and `sr list` name one
email's two workspaces `<email> (workspace <id>)`. Use `sr list --ids` when an
exact stable identifier is needed for a script or removal; `sr list` points at
it only when two names still collide. Adding, refreshing, or repairing one
workspace does not replace another workspace's credentials.

## What an add prints

An add on this machine's pool ends with three lines:

```text
Added Codex account alice@example.com (Plus ($20)) to this machine's pool.
Your own Codex login (~/.codex) was not touched.
See it with: sr status
```

The account is named by its login email, and the plan by the status table's
label, which is left out when the login names none. A Pro login that does not
say which tier prints `Pro`, with no number. Signing in again as an
account the pool already stores says `Signed in again as alice@example.com
(Plus ($20)): this machine's pool has the new login.` When the stored record
was one the daemon refused, the next line is `It was not serving the pool
before, and now it is.` When `sr daemon bind-state` binds this machine's
daemon to another account store, every add on this machine, a first add too,
says after its first line that the daemon serves that store and so does not
serve this account, and never prints the line above. When the binding cannot
be read, the add says nothing about serving. An add to a server says
`✓ Added Codex account alice@example.com (Plus ($20)) to server box.` and that
the new refresh token is stored on the server. A server that already held the
account says `✓ Signed in again as alice@example.com (Plus ($20)): server box
has the new login.` To know, the add reads the server's account list first,
which needs the server's admin token. A team or hosted add says
`to the shared team.` or `to hosted cmux.`, and never says it signed in again.

## An account that does not serve

The daemon serves a Codex OAuth record only when an isolated login made it,
or a server attested it (`attest-legacy`, or a box's attested transfer), and
`~/.codex` does not hold the same refresh-token chain. An API-key record is
never refused. ChatGPT refresh tokens rotate on use, and two holders of
one chain sign each other out. `sr status` prints `not serving` in such a
row's `Status` cell, or its spent meter while one is spent, and one line
under the table for each such account:

```text
alice@example.com does not serve the pool: it is your own Codex login (~/.codex). Give the pool its own login: sr codex add alice@example.com
```

| `not_serving_reason` | The record | The line says |
|---|---|---|
| `personal-login` | Your own login, made by a switch or by `sr import` | `it is your own Codex login (~/.codex)`, or `it came from your own Codex login (~/.codex)` once `~/.codex` holds another account |
| `legacy` | Stored before isolated logins, with no credential origin | `it was stored before isolated logins` |
| `shares-personal-login` | An isolated or attested record whose refresh token is the one in `~/.codex` | `it holds the same login as your own Codex login (~/.codex)` |

For each one, `sr codex add <email>` gives the pool its own login. With two or
more, the last line names `sr codex migrate-isolation`, which signs them all
in again. A `legacy` record can also be proved isolated without a browser by
`sr codex attest-legacy`, which rotates its chain once and so ends every other
copy of it. `sr status --json` gives each local Codex account `serving` and,
while it does not serve, `not_serving_reason`, and leaves it out of
`summary.usable`. `sr list` marks it ` (not serving)`, and `sr doctor` and
`sr codex isolation-check` name it with the same line.

## What a switch costs the pool

`sr switch`, `sr use`, `sr g`, `sr pick` and the digit at bare `sr`'s prompt
copy a pool account into `~/.codex/auth.json`, OpenCode and pi. The record
then becomes your own login, and the pool stops serving it. An API-key record
is left as it is and keeps serving. When `~/.codex`
already holds the login of another pool account, the switch first copies that
login into the account's record, unless the record's own login is newer, and
that record stops serving too. The switch prints one line for each record that
served before it. The line for a record that first copy overwrote is printed
even when the switch is then refused or fails:

```text
alice@example.com is now your own Codex login (~/.codex), so the pool no longer serves it. To give the pool its own login for it: sr codex add alice@example.com
bob@example.com now holds your own Codex login, copied from ~/.codex, so the pool no longer serves it. To give the pool its own login for it: sr codex add bob@example.com
```

`sr import` says the same of the record it makes or overwrites. When this
machine's daemon serves another account store, or the CLI cannot tell which,
neither command prints these lines. `sr switch` refuses an API key of a
provider other than Codex, because `~/.codex`, OpenCode and pi would take it as
an OpenAI key.

A switch writes compatible ChatGPT Codex credentials into these files:

```text
~/.codex/auth.json
~/.local/share/opencode/auth.json      # provider key: openai
~/.pi/agent/auth.json                  # provider key: openai-codex
```

OpenCode uses XDG data home, so `XDG_DATA_HOME` changes its auth path. pi uses `PI_CODING_AGENT_DIR` when set. Existing unrelated provider credentials in those files are preserved.

## Give the pool logins of its own

The daemon uses and refreshes a Codex login only when an isolated Subrouter login made it. That keeps its refresh-token chain apart from the one in your own `~/.codex/auth.json`.

After you upgrade a store with older accounts, sign them in again once:

```bash
sr codex migrate-isolation
```

It goes through each affected account, requires each login to match the expected person, and leaves your own Codex login alone. `--device-auth` uses a device code. For a server, use `sr server sync <name> --all`, or `sr account repair <account-id>` for one account. Do this before you start the upgraded daemon, because it refuses the older logins at once and not when they expire. `sr status`, `sr doctor` and `sr codex isolation-check` name each account that still needs it, the reason, and the `sr codex add <email>` that fixes it. They print no credential.

Choose one of three ways for a sensitive move:

- **Upgrade in place.** Keep the store and run `sr codex migrate-isolation` where it is needed. You cannot go back to the old credentials afterwards.
- **Move everything to a new store.** `sr codex enroll-isolated` without `--only` signs every account in again into a second store. The old service stays usable until the new one has passed its checks. [Upgrades](../upgrades.md#an-isolated-store-beside-the-old-one) has the commands.
- **Try a few accounts.** `sr codex enroll-isolated --only ACCOUNT`, repeated, signs in only those. Such a store cannot go live. `--only` takes the login email, the stored key, or `<email> (workspace <id>)`, as a whole name in any case. A name that two records answer to is refused, and the error names both ([Known issues](../../ops/KNOWN-ISSUES.md) has the case where nothing selects one alone).

`sr codex isolation-check --allow-shared-active ACCOUNT` passes one account that is known to share your own login and is already kept out of routing. `SUBROUTER_CODEX_ISOLATION_ALLOW_SHARED` takes a comma-separated list for one host. Name an account by its stored key, as `sr list --ids` prints it, or by its ChatGPT account ID. A login email works only where it is the stored key. The option changes only the check: the daemon still refuses the shared login. Keep the list out of public repositories.

## Remove an account

`sr codex remove <account>` removes one account from this machine's pool,
named by its whole stored key, login email, display name or API-key label, in
any case. A fragment removes nothing and answers `no account is named "ali";
did you mean alice@example.com? nothing was removed`. A login email that two
workspaces share answers that more than one account has that name, and points
at the IDs `sr list --ids` prints.

With a server selected, the same command removes that Codex account from the
server and prints `Removed Codex account alice@example.com from server box.`
A server with a build older than December 2026 refuses the request, nothing is
removed, and the command says to update the server. For a name the server holds only as a Claude
account, the command says so and names `sr claude remove <name> --server
<server>`. For another provider's key, such as a Qwen Token key, it says that
`sr remove` does not remove that key from a server. It never suggests a
removal on this machine.

`sr claude remove <name> --server <server>` removes only the server's Claude
account of that name, never a Codex one. Against an older server it removes
nothing and says to update the server first. On this machine,
`sr claude remove <name>` takes only a whole profile name too, and a fragment
gets `did you mean <name>? nothing was removed`.

## The account store, and syncing a server

Codex accounts are files in Subrouter's state folder:

```text
~/.subrouter/codex/accounts/*.json
```

On first run, Subrouter migrates legacy `~/.codex-accounts` state into `~/.subrouter/codex`. Codex's own active auth file remains `~/.codex/auth.json`.

Server-owned OAuth accounts must be created with fresh logins because Codex refresh tokens rotate. Do not copy local OAuth account files to a server. To compare local OAuth emails with a configured server, validate server refresh-token chains, and reauth missing or invalid accounts on the server, run:

```bash
sr server sync team
```

To only show the diff:

```bash
sr server diff team
```

`sr server sync` prints the plan and asks before opening login. Use `--yes` for unattended sync, `--email you@example.com` to reauth one email, or `--all` to replace every local OAuth email on the server with a new server-owned refresh-token chain. Each login it makes prints the add's lines, and an account the server already held is reported as `Signed in again as <email> (<plan>): server team has the new login.` The server status check may refresh valid server-owned OAuth chains in place because Codex refresh tokens rotate.

Account login first checks the protected endpoint with `GET`, then sends the new credential with authenticated `POST`. It never transfers credentials with SSH, SCP, or gcloud. The server validates and atomically stores the credential, hot-reloads the account pool, and leaves existing HTTP and WebSocket proxy connections running. Use `--device-auth` only when the browser and CLI cannot share a localhost callback, such as a headless or remote shell.

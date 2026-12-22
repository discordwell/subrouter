# Claude accounts

An account is a Claude login that the daemon may spend. `sr` calls the place where it is stored on this machine a profile.

## Commands

```bash
sr claude addr [<name>]                 # browser login, which renews itself
sr claude add <name>                    # one-year setup token, which cannot
sr claude add <name> --token -          # an existing setup token, on stdin
sr claude list                          # this machine's accounts and their state
sr claude rename <old> <new>
sr claude remove <name> [--server <server>]
sr claude move <name> [<server>]        # to a server: upload, check, then drop the local copy
sr claude push <name> [<server>] [--copy]   # copies a setup token; moves a browser login
sr claude switch <name>                 # the active local profile
sr claude env [<name>]                  # prints CLAUDE_CONFIG_DIR for a profile
sr claude run <name>                    # Claude Code on one local profile
sr claude proxy [claude args...]        # Claude Code through the pool
```

`sr add claude`, `sr addr claude` and the other verb-first spellings are the same commands. [Claude Code through Subrouter](../claude.md) covers the launchers.

## Two kinds of login

`sr claude addr` runs Claude Code's browser login. It stores an access token and a refresh token, so the account stays signed in. Without a name, the profile is named after the account's email. `sr claude login` is the same command.

`sr claude add` runs `claude setup-token`, which mints an access token that is valid for one year and has no refresh token. Subrouter reads the printed token, and asks for it when it cannot. `--token` passes one that you have. Subrouter checks it against Anthropic, records when it expires, and never tries to refresh it. `sr claude list` and `sr status` print the expiry, warn in the last 30 days, and name the command that replaces an expired token. `sr claude add <name> --oauth` is the browser login.

Both kinds can be in one pool.

## Accounts on a server

A browser login is never left in two places. Each refresh replaces the refresh token, and the holder that did not refresh is signed out. So `addr` and `login` never copy, `push` moves such a login, and `move` is the explicit move. A setup token is copied.

The verbs that send a login need a machine with `remote.key`.

- **Which server.** `move` and `push` take the server's name. Without one, they use the default server, or the only one there is. With two or more and no default, they send nothing and print the command for each.
- **Signing a server's account in again.** `sr claude addr <name>` moves the new login to the one server that already holds a Claude account of that name, even a dead one. When two or more servers hold the name, nothing is sent and the move to each is printed. A server that does not answer within 15 seconds is named and not checked.
- **Removing one there.** `sr claude remove <name> --server <server>` removes only that server's Claude account, never a Codex one. A server with a build older than December 2026 removes nothing, and the command says to update it.

## When a name looks like a typing mistake

`sr claude addr`, `sr claude login` and `sr claude add` with a name that would
make a NEW profile ask first when the name is one character from an existing
Claude account, this machine's or, with `remote.key`, a configured server's:

```text
"alce@example.com" is one character from "alice@example.com", a Claude account on server box2.
Did you mean "alice@example.com"? [Y/n]
```

Enter or `y` carries on as the existing name, so the login moves to the server
that holds it. `n` creates the new profile. Without a terminal the add is
refused and creates nothing; add `--new` when the name really is a new
account. `--new` on a name this machine already holds is refused. Names that
differ only in their digits, such as `box2` and `box12`, are not asked about.
A name that differs from a server's account only in letter case is asked about
too, with its own first line:

```text
"Alice" differs only in letter case from "alice", a Claude account on server box2.
Did you mean "alice"? [Y/n]
```

A name this machine holds in another letter case signs that profile in again,
and `--new` on it is refused. `--new` skips the question. `--new` on a browser
login, `sr claude addr`, `sr claude login` or `sr claude add --oauth`, with a
name a server holds exactly is refused before the browser opens, since that
login would move to the server:

```text
--new: server box2 already has a Claude account named "alice"; nothing was created. The same command without --new signs that account in again there.
```

With two or more such servers the line names them all and ends at
`nothing was created.` A setup-token `sr claude add <name> --new` is not

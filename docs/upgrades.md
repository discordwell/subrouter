# Updates

| You have | Read |
|---|---|
| Upstream's Subrouter, from `manaflow-ai/subrouter`. Its versions begin with `0.1.` | [From upstream's Subrouter](#from-upstreams-subrouter) |
| An older build of this fork: 0.2.0, or `main` of any day | [From an older build of this fork](#from-an-older-build-of-this-fork) |
| This one, and want the next | [How an update goes](#how-an-update-goes), [How to go back](#how-to-go-back) |

`sr version` says which one you have.

## From upstream's Subrouter

**Install this program over it and run its setup. It goes on with your accounts, your chats, your addresses and your tokens.**

1. On your own machine, install it, and then type the command that the install prints at its end. On a Mac that is:

   ```bash
   curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
   sr setup
   ```

   On Linux the program goes to another folder than upstream's, so give its whole name. `sr` alone would still start the old one:

   ```bash
   curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
   ~/.local/bin/sr setup
   ```

   On a server:

   ```bash
   curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sudo sh
   sudo sr install-systemd
   ```

2. Stop upstream's own updater, if there is one. It goes on after the change. On a server it puts upstream's program back at its next release, and an older one on a Mac does so too. `sr setup` and `sr doctor` say whether one runs here, with the command that stops it. On a Mac and on a server that is:

   ```bash
   launchctl bootout gui/$(id -u)/ai.manaflow.subrouter-cli-autoupdate; rm ~/Library/LaunchAgents/ai.manaflow.subrouter-cli-autoupdate.plist
   sudo systemctl disable --now subrouter-autoupdate.timer
   ```

3. Read what `sr status` says under "Settings of this machine", if it says anything. That is [what you have to do](#what-you-have-to-do).

If the install says that another program comes first on your `PATH`, that is the old one. Once setup is through, delete `subrouter`, `sr` and `cx` in that folder, and open a new terminal. The packages on npm and PyPI are upstream's, so remove those with the tool that installed them.

Setup is one way. A daemon that you start in your own way goes on as well: put the program in the place of the old one, and start it again.

### What is taken over by itself

At its first start the program writes `config.json` from the places where upstream keeps its settings, and never looks there again. It changes none of them. `sr setup` then writes the file of your own service anew and leaves out what `config.json` has now, so [keep a copy](#back-to-upstreams) if you may want to go back.

| At upstream | Here |
|---|---|
| Your accounts, and the account of each chat | the same files. No login is renewed for it |
| `--addr` | `listen` |
| `SUBROUTER_PROXY_TOKEN`, its `_FILE`, `localProxyToken` in `cloud.json` | `token` for this machine's programs, and the access token `shared-proxy` for callers from other machines |
| `--admin-token`, `SUBROUTER_ADMIN_TOKEN`, its `_FILE` | the access token `shared-admin`. It opens chats too, as each administrator's does here |
| `--account-import-token`, `SUBROUTER_ACCOUNT_IMPORT_TOKEN`, its `_FILE` | the access token `shared-import`, which adds and removes accounts and nothing else |
| `--tailscale-auth` with `-users` or `-tags` | `tailscale_access` |
| `servers.json` | `boxes`, for commands |
| `sessions.json` in `~/.subrouter` while `SUBROUTER_STATE_DIR` names another folder | copied to that folder |
| `SUBROUTER_LOG_LEVEL`, `GOMEMLIMIT` | `log_level`, `memory` |
| The words and variables for saved chats, tenants, Stack, Bedrock, Azure, Codex exits, providers and intervals | read where they stand, as before |
| The tokens of a server with `--multi-tenant` | stay where they stand, and are read there |
| A service called `switchboard` or `gateway`, as Subrouter was before it had its name | `sr install-systemd` ends it and takes over its accounts and its words |

The log has one line about it at that start. `sr config` and `sr doctor` say for a week what came from where. `sr status` names only what is left for you to do.

### What you have to do

1. **Give each other machine a token, if yours have none.** Here a caller from another machine shows one, unless the service has `--allow-unauthenticated-proxy`: `subrouter token mint <name> --role membership`. Programs on the machine itself need none, unless they did before.
2. **Behind a web server or a tunnel,** give each agent that comes that way a token before you update ([how](production.md#a-web-server-or-a-tunnel-in-front)).
3. **Give each caller a token of its own within 90 days.** The shared ones end then, as every access token does. After that, take a shared one back: `subrouter token list`, `subrouter token revoke shared-admin`.
4. **Name your people on Tailscale,** if you had `--tailscale-auth` without a list: `sr config set tailscale_access.users you@example.com`.
5. **Look at your boxes** with `sr box`. Chats go to one only when it has given this machine a token of the role `peer` ([how](machines.md#add-a-box)). A server at plain `http` outside Tailscale, or a tenant's place on one, is named and not taken over.
6. **Look at `--reset-credit-autospend spend`,** if your service has it. It goes on using saved resets by itself, and here Claude's too. `sr config set claim_resets false` ends that, and `true` keeps it without the flag.
7. **Say whether paid keys may be used,** if you have an API key of Claude or OpenAI, Azure or Bedrock beside a plan. Nothing of it is used until `sr config set pay_when_plans_are_spent on` ([A paid way out](providers.md#a-paid-way-out)).

`subrouter supervise` does not start with `--expect-proxy-protocol`, `--takeover-listener-pid` or `--takeover-listener-fd`, and says what to do instead. In the same way `install-systemd` refuses its old options for tokens, and `install-daemon` its `--addr`. Any other word of upstream's that nothing reads any more stops nothing. The log names most of them once, with what there is in their place.

### What answers differently

| You type or send | At upstream | Here |
|---|---|---|
| `sr reset` | uses a saved reset | lists them and uses none. `sr reset --best` does what the bare word did |
| `sr claude` | a line below the prompt, with the account | only with `sr claude proxy`. `sr config set status_line on` has it for each |
| `sr claude`, on a machine that knows a server | asks which account | starts on the pool and asks nothing |
| `sr claude <name>`, `sr claude run <name>` | runs on that login itself, or in its folder only | the chats begin on that account, and go on in the pool when it has run out. `sr claude proxy --account <name>` holds to it |
| `sr naked claude`, `sr naked codex` | go through the pool where your shell, `settings.json` or `config.toml` says so | run on your own login |
| `sr claude push`, with several logins | sends the active one | asks which. A script has to name it |
| `sr setup` | a plan with questions, and a token for the programs of this machine | a list and one Enter. It makes no token, and takes the old one away, since plain `codex` cannot show it. With no terminal it needs `--yes`, or ends with 1 |
| a first setup | keeps logins at cmux.com | keeps them on this machine. `sr setup --storage hosted` is the other way |
| `sr cleanup --purge` | deletes accounts and settings | gives Claude Code and Codex their settings back, and deletes the whole folder |
| `sr server`, `sr remote` | servers | the same as `sr box` and `sr daemon`. `add` takes the pin of the box's certificate, and tokens from a file. `use`, `sync`, `install` and `rename` say what there is now: no machine is chosen for good any more, each chat finds its own |
| `sr rollback`, `--list`, `--to` | one of the last three releases | the build before, since one is kept. An older release comes by `sr update v0.3.0` |
| `sr update` | asks before it goes on, unless `--yes` | asks nothing. `--check` and `--version` are the same. `--auto` is [not there yet](#what-is-not-there-yet) |
| `sr switch` to a login | gives it to Codex, OpenCode and pi | gives it to Codex alone, since the first of them to renew it would sign the others out. An API key goes to all three |
| `sr help` | every command | those of every day. `sr help all` has each one |

### What is not there yet

| What | Until then |
|---|---|
| `sr host attach` and the rest of `sr host`, which have a machine that you reach by ssh use the pool | `subrouter relay` on that machine ([how](machines.md#a-machine-without-accounts)) |
| `sr update --auto`, which brings each release by itself | type `sr update` |

### What stays out, and where its code is

| What | Why, and what there is now |
|---|---|
| Google's logins: `sr agy`, `sr antigravity`, `sr gemini` | Google allows them in its own programs alone. `sr naked agy` starts that program on your own login. A key for Gemini works: `sr add-key --provider gemini` |
| `sr codex --persist-capacity`, `--retry-interval`, `--retry-max-wait`, `X-Subrouter-*Retry*` | The waits are fixed ([When something is away](running.md#when-something-is-away)). The words go on to Codex and Claude Code as if they were theirs |
| Paid extra usage of a Claude plan, once all plans are spent | Never used. What is left of it stands in `sr status` |
| `front`, `listener-transfer`, the weighted canary | `subrouter supervise` holds the sockets, and a new build is on trial with all chats |
| `/_subrouter/metrics` | `sr errors`, `sr stats`, [routes](http.md) |
| `failures` on `/_subrouter/traffic` | `sr errors`, and `error-events.jsonl` in the state folder |
| `/_subrouter/cutover-challenge`, `SUBROUTER_SHADOW_HEALTH_KEY_FILE` | `sr update` tries a new build on real requests, and takes it back by itself |
| The build tag `subrouter_bakefault` | `EDGE_FAULT` in [the net](../internal/edge/README.md) |
| `/etc/subrouter-version`, written without being asked | `subrouter version`, or the file that `SUBROUTER_VERSION_FILE` names for `install.sh` |
| `claude-credential-last-ok.state` | `last_ok_at` in `claude-credential-deaths.jsonl` |
| `reset_advice` on the usage page | `auto_reset` there |
| 30 days for old keys of Stack teams, without being asked | `--stack-legacy-key-grace 720h`, off unless you name it |
| The prepaid balance of a Claude account, read with a browser's cookies | nothing |
| The deploy to Google Cloud, the Cloudflare worker, the scripts for a Mac, the npm and PyPI packages, and of the [recipe for Fly](../deploy/fly-egress/README.md) the steps for upstream's own Mac server | `install.sh`, `sr install-systemd`, `sr update` |

All of that code is in the history of this repository, at commit `ec86e8cb`: `git show ec86e8cb:README.md` shows a file of then, and `git checkout ec86e8cb -- <folder>` brings a folder back.

### Back to upstream's

Put upstream's program where this one is, with this name, and then:

- **On your own machine** start the service again: `launchctl kickstart -k gui/$(id -u)/ai.manaflow.subrouter` on a Mac, `systemctl --user restart subrouter` on Linux.
- **On a server** have it write its service itself, with `sudo subrouter install-systemd`. A new start alone does not do, since the service of this program is not one for upstream's.

It finds the accounts, `cloud.json` and `/etc/default/subrouter` as they were. What you had written into the file of your own service, the LaunchAgent or the systemd service, `sr setup` here took out: set it again from your copy. What you set in `config.json` since then does not count there, and tokens that you made since then open nothing. Upstream's daemon asks for its token again, which plain `codex` cannot show: start that with `sr codex`.

## From an older build of this fork

**From 0.2.0:** 0.2.0 has no `sr update`, so install it as if it were new. On a Mac:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
sr setup
```

On Linux, where `sr` alone would still start the old one in `~/bin`:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
~/.local/bin/sr setup
```

On a server it is `| sudo sh` and `sudo sr install-systemd`. The daemon is started anew once: answers that are under way end first, and until then nobody is served, some minutes at most. After that an update cuts nothing.

On Linux the program now lies in `~/.local/bin`, where the daemon has it. Once setup is through, delete `sr`, `cx` and `subrouter` in `~/bin` and open a new terminal, or you go on typing the old one.

**From a `main` since 27 December 2026:** `sr update`. A `main` from before that takes the same commands as 0.2.0.

### What moved

Without a `config.json`, one is begun from the old places, as [for upstream's](#what-is-taken-over-by-itself). These went with 0.2.0's:

| Before | Now in `config.json` |
|---|---|
| `SUBROUTER_AUTO_RESET=1` | `claim_resets` |
| `SUBROUTER_SELF_START_WEEK` | `start_codex_weeks` |
| `--public-addr`, `--public-admin` | `public_listen`, `public_admin` |
| `SUBROUTER_CLAUDE_SOCKET`, `--unix-socket` | `claude_socket` |
| `SUBROUTER_IDENTITY_ACCOUNT`, `SUBROUTER_CLAUDE_CODE_VERSION` | `identity`, `claude_code_version` |

These you set again yourself, and the log and `sr status` name each:

| Before | Type |
|---|---|
| `SUBROUTER_RESERVED_ACCOUNTS` | `sr config set accounts.<name>.keep 0.05` |
| `SUBROUTER_PIN_ONLY_ACCOUNTS` | `sr config set accounts.<name>.pinned_only true` |
| `SUBROUTER_REMOTE_POOL`, `SUBROUTER_REMOTE_POOLS_FILE`, `SUBROUTER_PEER_TAILNET`, `peers.json` | `sr box add` ([how](machines.md#add-a-box)) |

An address that others reach opens only when a token is good there. If yours had none, the install says which one to make, and `sr status` says it until you have.

Every other `SUBROUTER_` variable of 0.2.0 about the choice of an account, saved resets or waiting is not read any more. The rule behind it runs as it did without it, and [the settings](running.md#settings) have the numbers that you can change. What stood in `admission.json` is `turns_per_account` now: set it again if you had changed it.

### What to do besides

- **A `turns` in `config.json`,** from `main` of 24 to 28 December, is no setting any more. The new name is `turns_per_account`. `sr config set` and `sr box` write nothing until you have typed `sr config unset turns`.
- **A web server or a tunnel in front of the daemon:** make a token for each agent that comes that way before you update. A request that names another machine needs one now ([how](production.md#a-web-server-or-a-tunnel-in-front)).
- **A token in your clients:** 0.2.0's setup made one, which plain `codex` could not show. `sr setup` now takes it away.
- **A Codex account that says `not serving`** was stored before each had a login of its own: `sr codex migrate-isolation` signs them in again.
- **API keys of Claude and OpenAI, Azure and Bedrock** are not used beside a plan any more until you have typed `sr config set pay_when_plans_are_spent on` ([A paid way out](providers.md#a-paid-way-out)).
- `sr reset` alone lists the saved resets. It used one in 0.2.0.
- `sr server` and `sr remote` do what `sr box` and `sr daemon` do. `sr peer` is gone: type `sr box`. `srq` is gone: `sr status --why` and `sr reset` have what it said.

## How an update goes

```bash
sr update                    # the newest release
sr update v0.3.0             # a certain one
sr update main               # the newest commit whose tests are green, as GitHub built it. A commit works too
sr update ./subrouter        # a file that you built
sr update previous           # back to the build before
sr update --everywhere       # your boxes and this machine. If this one is up to date already, name the version
```

On a server it needs `sudo`. `sr update --on you@server v0.3.0` does it from here, over ssh.

1. The new build starts beside the old one. It has to come up with all accounts before it gets a single request. Then the public address, if you have one, has to refuse strangers.
2. Then it takes the new requests, and the old one ends the answers that it has begun. Nothing is cut.
3. For about a minute the command looks how the new build serves, and says what it saw. The daemon goes on looking until it has served for ten minutes.
4. **If the new build is no good, the one before serves again by itself,** and `sr update` and `sr status` say why. No good is a build that does not come up, has lost an account, fails more than half of its callers itself, or ends. What a provider, a slow network or a wrong request does is not held against it.

If nobody asked for anything in that minute, the command says that nothing shows yet, and `sr doctor` says so until somebody was served. A build that keeps dying later on makes way for the one before too.

A command that was cut off can be given again, and goes on. It asks neither launchd nor systemd for anything, so it works over ssh.

**`sr update --everywhere`** goes through the boxes of `config.json` over ssh, with this machine last: the first alone, then the rest, and with more than five machines three before the rest. It stops at the first that did not take the build, and says why and which build runs on each. When a machine cannot be reached, the command names it and asks `Update the others Y/N?`, or `Roll back the others Y/N?` on the way back. Until you answer it goes on trying. In a script, `--yes` says that the others go without it. The ssh user has to be root there, or to have `sudo` without a password. If ssh calls a box by another name: `sr box add <name> --ssh <destination>`.

**A service that runs `subrouter serve` itself,** without `supervise`, can't do any of this. `sr setup`, or `sudo sr install-systemd` on a server, gives it a supervisor.

**On a Mac, never copy a new file over the running program** with `cp`. The system then refuses to start it. `sr update` does it right, and [Inside an update](design/updates.md#replace-the-program-by-hand-on-a-mac) has the way by hand.

[Inside an update](design/updates.md) has the whole table of what a build is judged by, and what the supervisor does when something hangs, dies or is gone.

## How to go back

```bash
sr update previous
```

That goes back by one build, and cuts nothing either. A build that was seen to fail is not kept for that, unless there is no other. `sr update previous --name` says which one it is. `sr update --everywhere previous` takes all machines to the build that the first one had before.

**Back to 0.2.0** it goes by hand, with a new start, since that build cannot take over the sockets:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | SUBROUTER_VERSION=0.2.0 sh
sr daemon restart
```

The second command can say that the daemon `did not become healthy`: it serves about half a minute later. If 0.2.0 had a token, plain `codex` is refused again, as it was. What you had written into the file of the service yourself, `sr setup` took out: set it again.

On a server a new start alone does not do. Have 0.2.0 write its service itself:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sudo SUBROUTER_VERSION=0.2.0 sh
sudo subrouter install-systemd
```

### One border

Codex logins say since September 2026 that they were made for the pool alone. A build from before that wipes the note when it renews a login, and may write a login of the pool into your own `~/.codex`. The next newer build then refuses these accounts until somebody signs in again. So do not go back behind that border. If it happened, stop the old build and type `sr codex migrate-isolation`. Upstream's `ec86e8cb` and 0.2.0 are both on this side of it.

### Keep the old service beside the new one

To have both for a while, give the new one a folder of its own, and sign the Codex accounts in again there. Two services must never share a login:

```bash
SUBROUTER_STATE_DIR="$HOME/.subrouter-new" subrouter codex enroll-isolated \
  --retiring-state-dir "$HOME/.subrouter" --device-auth
```

`--only <account>`, given once for each, takes some of them. `subrouter codex isolation-check --json --retiring-state-dir <path>` compares the two and changes nothing. It is about Codex only: add every other login to the new folder by its own command. API keys may be in both.

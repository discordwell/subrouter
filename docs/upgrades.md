# Updates

| You have | Read |
|---|---|
| Upstream's Subrouter, from `manaflow-ai/subrouter`. Its versions begin with `0.1.` | [From upstream's Subrouter](#from-upstreams-subrouter) |
| An older build of this fork: 0.2.0, or `main` of any day | [From an older build of this fork](#from-an-older-build-of-this-fork) |
| This one, and want the next | [How an update goes](#how-an-update-goes), [How to go back](#how-to-go-back) |

`sr version` says which one you have.

## From upstream's Subrouter

**Install this program over it and run its setup. It goes on with your accounts, your chats, your addresses and your tokens.**

1. On your own machine:

   ```bash
   curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
   sr setup
   ```

   On a server:

   ```bash
   curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sudo sh
   sudo sr install-systemd
   ```

   The last lines of the first command say what the second one is on your machine. If your shell does not find `sr`, type the whole name that stands there. Until the second one is through, the old daemon goes on.

   **A server with `--multi-tenant` that other machines reach** needs a token before the second command, unless it has a `SUBROUTER_PROXY_TOKEN`. Without one the daemon does not start, since a tenant's key does not count for that:

   ```bash
   sudo -u subrouter subrouter token mint <name> --role membership --sessions /var/lib/subrouter/sessions.json
   ```

2. Stop upstream's own updater, if there is one. It goes on after the change. On a server it puts upstream's program back at its next release, and an older one on a Mac does so too. `sr setup` and `sr doctor` say whether one runs here, with the command that stops it. On a Mac and on a server that is:

   ```bash
   launchctl bootout gui/$(id -u)/ai.manaflow.subrouter-cli-autoupdate; rm ~/Library/LaunchAgents/ai.manaflow.subrouter-cli-autoupdate.plist
   sudo systemctl disable --now subrouter-autoupdate.timer
   ```

3. Read what `sr status` says under "Settings of this machine", if it says anything. That is [what you have to do](#what-you-have-to-do).

On Linux the program lies in `~/.local/bin`. A copy of upstream's in `~/bin` becomes a link to it, so every shell goes on with the new one. The packages on npm and PyPI are upstream's, so remove those with the tool that installed them.

Setup is one way. A daemon that you start in your own way goes on as well: put the program in the place of the old one, and start it again.

### What is taken over by itself

At its first start the program writes `config.json` from the places where upstream keeps its settings, and never looks there again. It changes none of them, and an install leaves the variables and `--addr` in the service. Every other word that `config.json` has now, such as `--admin-token`, `sr setup` takes out of the command line of your own service. So [keep a copy of its file](#back-to-upstreams) if you may go back.

| At upstream | Here |
|---|---|
| Your accounts, and the account of each chat | the same files. No login is renewed for it |
| `--addr` | `listen` |
| `SUBROUTER_PROXY_TOKEN`, its `_FILE`, `localProxyToken` in `cloud.json` | `token` for this machine's programs. Where other machines reach the daemon, also the access token `shared-proxy` for them, which opens chats and shows what is left |
| `--admin-token`, `SUBROUTER_ADMIN_TOKEN`, its `_FILE` | the access token `shared-admin`. It opens chats too, as each administrator's does here |
| `--account-import-token`, `SUBROUTER_ACCOUNT_IMPORT_TOKEN`, its `_FILE` | the access token `shared-import`, which adds and removes accounts and nothing else |
| `--tailscale-auth` with `-users` or `-tags` | `tailscale_access` |
| `servers.json` | `boxes`, for commands. A tenant's place on a server is `shared_servers`, and `works_on` where it was the one you worked on |
| `SUBROUTER_HOST_ID` | `host_id`, with the same names in the logins ([why](production.md#who-renews-a-codex-login)) |
| `SUBROUTER_CODEX_OVERLOAD_*`, `SUBROUTER_CODEX_CAPACITY_RETRY*`, `SUBROUTER_CLAUDE_OVERLOAD_*` | how long a chat waits while a provider has no room: `codex_moves_at_capacity`, `capacity_wait` and its kin, `overload_wait` ([the settings](running.md#settings)). `SUBROUTER_CLAUDE_OVERLOAD_REROUTE` has no equal |
| `SUBROUTER_FABLE_CACHE_1H_OFF`, `SUBROUTER_CODEX_SHARED_DAEMON`, `SUBROUTER_CODEX_CHATGPT_AUTH` | `bedrock_hour_cache`, `codex_shared_daemon`, `codex_chatgpt_auth` |
| `sessions.json` in `~/.subrouter` while `SUBROUTER_STATE_DIR` names another folder | copied to that folder |
| `SUBROUTER_LOG_LEVEL`, `GOMEMLIMIT` | `log_level`, `memory` |
| The words and variables for saved chats, tenants, Stack, Bedrock, Azure, Codex exits and providers, and `--sr-switch-interval` | read where they stand, as before |
| The tokens of a server with `--multi-tenant` | stay where they stand, and are read there |
| A service called `switchboard` or `gateway`, as Subrouter was before it had its name | `sr install-systemd` ends it and takes over its accounts and its words |

The log has one line about it at that start. `sr config` and `sr doctor` say for a week what came from where. `sr status` names what is left for you to do, until you change the first setting or token.

### What you have to do

1. **Give each other machine a token, if yours have none.** Here a caller from another machine shows one, unless the service has `--allow-unauthenticated-proxy`: `subrouter token mint <name> --role membership`. Programs on the machine itself need none, unless they did before.
2. **Behind a web server or a tunnel,** give each agent that comes that way a token before you update ([how](production.md#a-web-server-or-a-tunnel-in-front)).
3. **Give each caller a token of its own within 90 days.** The shared ones end then, as every access token does. After that, take a shared one back: `subrouter token list`, `subrouter token revoke shared-admin`.
4. **Name your people on Tailscale,** if you had `--tailscale-auth` without a list: `sr config set tailscale_access.users you@example.com`.
5. **Look at your boxes** with `sr box`. Chats go to one only when it has given this machine a token of the role `peer` ([how](machines.md#add-a-box)). A server at plain `http` is taken over only by its number on Tailscale. One with a name is named, with the command.
6. **Look at `--reset-credit-autospend spend`,** if your service has it. It goes on using Codex's saved resets by itself. `sr config set claim_resets false` ends that. `true` keeps it without the flag, and has the daemon use Claude's too.
7. **Say whether it may cost money,** if you have an API key of Claude or OpenAI, Azure or Bedrock beside a plan, or extra usage at Claude. The keys are used after `sr config set pay_when_plans_are_spent on`, and extra usage too with `extra_usage` in place of `on` ([A paid way out](providers.md#a-paid-way-out)).
8. **Say how long a Claude chat waits while Anthropic is overloaded,** if you want the 8 minutes back: `sr config set overload_wait 8m`. Without it the daemon tries twice more, and then Claude Code tries again by itself.

`subrouter supervise` does not start with `--expect-proxy-protocol`, `--takeover-listener-pid` or `--takeover-listener-fd`, and says what to do instead. So does `install-daemon` with `--addr`. Any other word of upstream's that nothing reads any more stops nothing: the log says once what there is in its place.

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
| `sr server`, `sr remote` | servers | the same as `sr box` and `sr daemon`. `add` takes the pin of the box's certificate, and tokens from a file. `sync`, `install` and `rename` say what there is now, and so does `use` with a box: each chat finds its own. With [a tenant's key](hosting.md#work-on-somebodys-server) `add` and `use` do what they did |
| `sr rollback`, `--list`, `--to` | one of the last three releases | the build before, since one is kept. An older release comes by `sr update v0.3.0` |
| `sr update` | asks before it goes on, unless `--yes` | asks nothing. `--check` and `--version` are the same |
| `sr update --auto` | one update, once a day at most, which each command of `sr` also starts by itself. The variable `SUBROUTER_NO_AUTO_UPDATE` ends that | off until you type it. Then [each release comes by itself](running.md#each-release-by-itself), once a day at most. The variable has none come |
| `sr host attach`, `status`, `watch`, `detach` | that machine signs in to your team, or gets your server's address and key | it gets [a token of its own and a relay](machines.md#a-machine-that-you-reach-by-ssh), and no login. So `--route team` is refused. `--version` takes a release, `main` or a commit that GitHub built, and builds nothing there. A tunnel works from Linux too. A machine that upstream's `sr` attached: attach it once more |
| `sr switch` to a login | gives it to Codex, OpenCode and pi | gives it to Codex alone, since the first of them to renew it would sign the others out. An API key goes to all three, but where OpenCode or pi has a login of its own |
| `sr help` | every command | those of every day. `sr help all` has each one |
| Codex at capacity, a short chat | stays on its account | goes to another one. `sr config set codex_moves_at_capacity off` has it stay |

### What is not there yet

Nothing that we know of. `sr update --auto` and `sr host attach` were missing in 0.3.0, and have come since. If you miss something, please [tell us](https://github.com/discordwell/subrouter/issues).

### What has another name

| At upstream | Here |
|---|---|
| `failures` on `/_subrouter/traffic` | `sr errors`, and `error-events.jsonl` in the state folder |
| `/_subrouter/placement-stats`, and the figures over an hour in `/_subrouter/metrics` | the counts in [`/_subrouter/metrics`](http.md#routes), from which Prometheus makes them: `increase(subrouter_failovers_total[1h])` |
| `/_subrouter/cutover-challenge`, `SUBROUTER_SHADOW_HEALTH_KEY_FILE`, the weighted canary | `sr update` tries a new build on real requests, and takes it back by itself |
| `front`, `listener-transfer` | `subrouter supervise`, which holds the sockets |
| `/etc/subrouter-version`, written without being asked | `subrouter version`, or the file that `SUBROUTER_VERSION_FILE` names for `install.sh` |
| `claude-credential-last-ok.state` | `last_ok_at` in `claude-credential-deaths.jsonl` |
| `reset_advice` on the usage page | `auto_reset` there |
| 30 days for old keys of Stack teams, without being asked | `--stack-legacy-key-grace 720h`, off unless you name it |
| The build tag `subrouter_bakefault` | `EDGE_FAULT` in [the net](../internal/edge/README.md) |

### What stays out, and where its code is

| What | Why, and what there is now |
|---|---|
| Google's logins in the pool, with the daemon's route `/antigravity` | Google allows them in its own programs alone. `sr agy` and `sr antigravity` start its program on the login that it has, past the pool, `sr gemini` on any of several (`sr google add`), and `sr agent gemini` gives it a job. A key for Gemini works on the pool: `sr add-key --provider gemini`. [Gemini](providers.md#gemini) |
| The ways of installing: the deploy to Google Cloud, the Cloudflare worker, the scripts for a Mac, the npm and PyPI packages, and of the [recipe for Fly](../deploy/fly-egress/README.md) the steps for upstream's own Mac server | `install.sh`, `sr install-systemd`, `sr update` |
| The prepaid balance of a Claude account, read with a browser's cookies | nothing |

All of that code is in the history of this repository, at commit `ec86e8cb`: `git show ec86e8cb:README.md` shows a file of then, and `git checkout ec86e8cb -- <folder>` brings a folder back.

### Back to upstream's

Put upstream's program where this one is, with this name, and then:

- **On your own machine** start the service again: `launchctl kickstart -k gui/$(id -u)/ai.manaflow.subrouter` on a Mac, `systemctl --user restart subrouter` on Linux.
- **On a server** have it write its service itself, with `sudo subrouter install-systemd`. A new start alone does not do, since the service of this program is not one for upstream's.

It finds its accounts and variables as they were. What stood on the command line of your own service you set again from your copy. What you set in `config.json` since then does not count there, and tokens that you made since then open nothing. Upstream's daemon asks for its token again, which plain `codex` cannot show: start that with `sr codex`.

## From an older build of this fork

**From 0.2.0:** it has no `sr update`, so install this one over it. On your own machine:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
sr setup
```

On a server:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sudo sh
sudo subrouter install-systemd
```

The last lines of the first command say what the second one is on your machine. The daemon starts anew once: answers that are under way end first, and until then nobody is served, some minutes at most. After that an update cuts nothing.

On Linux the program now lies in `~/.local/bin`, where the daemon has it, and the old one in `~/bin` becomes a link to it. Whoever uses `claude-route` types `subrouter install-daemon` in place of `sr setup`.

**From a `main` since 27 December 2026:** `sr update`. A `main` from before that takes the same commands as 0.2.0.

### What is taken over from 0.2.0

What [upstream's](#what-is-taken-over-by-itself) table has, and these:

| In 0.2.0 | Now |
|---|---|
| `SUBROUTER_AUTO_RESET`, `SUBROUTER_SELF_START_WEEK`, `SUBROUTER_FABLE_RESERVATION` | `claim_resets`, `start_codex_weeks`, `spare_scarce_models` |
| `SUBROUTER_RESERVED_ACCOUNTS` | `accounts.<name>.keep`, 5% where you had named no share |
| `SUBROUTER_PIN_ONLY_ACCOUNTS`, `SUBROUTER_IDENTITY_ONLY` | `accounts.<name>.pinned_only` |
| `admission.json` | `turns_per_account`, and `accounts.<name>.turns` for one account |
| `SUBROUTER_REMOTE_POOLS_FILE`, `SUBROUTER_REMOTE_POOL`, `SUBROUTER_PEER_TAILNET` | `boxes`, with their pins, tokens and Tailscale addresses |
| `--public-addr`, `--public-admin`, `SUBROUTER_PUBLIC_ADMIN` | `public_listen`, `public_admin` |
| `--unix-socket`, `SUBROUTER_CLAUDE_SOCKET`, `SUBROUTER_IDENTITY_ACCOUNT`, `SUBROUTER_CLAUDE_CODE_VERSION` | `claude_socket`, `identity`, `claude_code_version` |
| `SUBROUTER_ALLOW_LOOPBACK_PROXY=1` | no program on this machine is asked for a token |

A few you set again yourself. The log names each that you had, with the command, and `sr config` does so for a week. `sr status` does until you change the first setting or token:

| In 0.2.0 | Type |
|---|---|
| `SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET=1` | `sr config set claim_resets true`, which has the daemon use Claude's saved resets too |
| `SUBROUTER_PACED_SESSION_CEILING`, `SUBROUTER_PACED_ALLOWANCE=0` | `sr config set most_chats_per_account <number>` |
| `SUBROUTER_AUTO_RESET_NEAR_EMPTY=0` | `sr config set claim_under <share>` |
| A box without a token for this machine, or one that only certain callers could use | `sr box add` ([how](machines.md#add-a-box)) |
| `per_model` in `admission.json` | `sr config set turns_per_account <number>`, for all models |

The other variables, about waiting and about the choice of an account, have nothing to do any more. The log, `sr config` and `sr doctor` say what holds in their place.

### What to do besides

- **Codex weeks that have not begun:** 0.2.0 began them by itself, unless you had turned that off. This build does it after `sr config set start_codex_weeks true` ([why one would](accounts.md#a-codex-week-that-has-not-begun)).
- **Each caller from another machine** needs a token of its own within 90 days. The one that all shared ends then.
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
sr update --auto             # from now on each release by itself. sr update --auto off ends it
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

**On a Mac with an Intel chip** the second command is `subrouter install-daemon`. 0.2.0 serves there only under the service that it sets up itself.

The second command can say that the daemon `did not become healthy`: it serves about half a minute later. If 0.2.0 had a token, plain `codex` is refused again, as it was. Its variables are where they were. Words that stood on the command line of your own service, such as `--public-addr` and `--unix-socket`, `sr setup` took out: keep a copy of its file before you update, and set them again from it.

On a server a new start alone does not do. Have 0.2.0 write its service itself:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sudo env SUBROUTER_VERSION=0.2.0 sh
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

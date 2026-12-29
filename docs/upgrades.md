# Subrouter upgrades

> **This fork runs the laptop daemon behind `subrouter supervise`, with the
> scripts in `ops/deploy/macos/`.** `activate-laptop-supervisor.sh` moves the
> LaunchAgent under the supervisor once, and `--rollback` moves it back.
> `deploy-laptop.sh <binary>` then installs each build as the worker and asks
> the supervisor to upgrade, so turns already streaming finish on the old
> worker. `ops/LAPTOP.md` has the steps and `ops/PATCHES.md` §69 the reasons.
> `ops/deploy/lightsail/deploy-box.sh` deploys the Linux box.
> Upstream's migration scripts, autoupdaters and release tools are not in this
> fork (`ops/PATCHES.md` §158). The
> [credential-origin rollback boundary](#credential-origin-rollback-boundary)
> does apply here.

## From upstream's Subrouter

Put this program in the place of upstream's (`manaflow-ai/subrouter`) and start the service anew. That is all, for a systemd service, a
LaunchAgent, `subrouter supervise` and a daemon that you start by hand. At its first start it writes `config.json` from the places where
upstream keeps its settings, and never looks there again. It changes none of them, so upstream's program goes on where you put it back.
Your logins, and the account that each chat has, stay as they are.

| At upstream | Here |
|---|---|
| `--addr` | `listen` |
| `SUBROUTER_PROXY_TOKEN`, its `_FILE`, `localProxyToken` in `cloud.json` | `token` for this machine's programs, and the access token `shared-proxy` for callers from other machines |
| `--admin-token`, `SUBROUTER_ADMIN_TOKEN`, its `_FILE` | the access token `shared-admin`. It opens turns too, as each administrator's does here |
| `--account-import-token`, `SUBROUTER_ACCOUNT_IMPORT_TOKEN`, its `_FILE` | the access token `shared-import`, which adds and removes accounts and nothing else |
| `--tailscale-auth` with `-users` or `-tags` | `tailscale_access`. Without a list it let the whole tailnet in, and has to name somebody here |
| `servers.json` | `boxes`, for commands. Turns go to a box once it gave this machine a token (`--role peer`). A tenant's place on one is `shared_servers`, and `works_on` where it was the default. A server at plain `http` outside Tailscale is named and not taken |
| `sessions.json` in `~/.subrouter` while `SUBROUTER_STATE_DIR` names another folder | copied to that folder |
| `SUBROUTER_LOG_LEVEL`, `GOMEMLIMIT` | `log_level`, `memory` |
| the flags and variables of transcripts, tenants, Stack, Bedrock, Azure, Codex exits, providers and intervals | read where they stand, as before |
| `--multi-tenant` | the shared tokens stay where they stand, and are read there |

**What is asked of callers.** Upstream serves everybody who reaches an address without a token for turns, and takes commands from
everybody without an administrator's token. Here a caller from another machine shows a token for either. This machine's own programs show
none unless `token` is set. So where upstream had no token, other machines wait for one: `subrouter token mint <name> --role membership`.

The shared tokens end after 90 days, as each access token does. Until then give each caller one of their own, and take the shared one
back: `subrouter token list`, `subrouter token revoke shared-admin`. The log warns 14 days before the end.

**Where you read it.** The log has one line at that start, and `sr config` and `sr doctor` say for a week what came from where, what sets
nothing any more, and what is left for you to do. `sr status` names only the last, until you have changed a setting or a token.

`subrouter supervise` ends with a sentence over three words of upstream's that change what arrives at the address:
`--expect-proxy-protocol`, `--takeover-listener-pid` and `--takeover-listener-fd`.

## Keys that cost money are off until you say so

From the build of 2026-12-29 on, a key that costs money by use and stands beside a plan serves no turn unless you allow it, also where it has been set up for long. This is about Azure, Bedrock as a way out for Fable, the key for Fable (`SUBROUTER_CLAUDE_FABLE_API_KEY`), and API keys of Anthropic and OpenAI among the accounts. To allow it, on each machine that has such a key:

```bash
sr config set pay_when_plans_are_spent on
```

- **What you see at the first start.** The log and `sr status` each have one line that names what is set up and not used, with that command. A turn that ends in a 503 for want of a plan says it too. `off` in place of `on` keeps it off and ends the line. Nothing is written into your `config.json` by itself.
- **What it does.** Such a key serves a turn once no plan and no Codex credit of this machine or of a box has room, and the chat is back on a plan as soon as one has.
- **A key that stands alone serves as before.** Where neither this machine nor a box has a plan of Claude, or of OpenAI, there is nothing else that could serve, so the keys for it need no word. The same holds for a hosted team by its own accounts. `off` ends that too. A box that has never answered yet counts as one that may have a plan.
- **What needs no word.** A key of OpenRouter, Z.AI, Kimi, Qwen and every other provider that a key opens: whoever starts `sr qwen` has chosen it. A session that names its key (`SUBROUTER_CODEX_ACCOUNT_ID`), `sr az codex`, `sr oai codex` and `sr claude-aws`. And a seat of a Codex workspace that is billed by use, which is no key: it serves after every plan and every credit, as before.
- **`--fable-bedrock-primary`** on the line of a service does what it says, Bedrock before the plans, once the setting is on. Without it Bedrock serves no turn beside a plan of Claude.

**The extra usage of a Claude plan** serves too, once you name it:

```bash
sr config set pay_when_plans_are_spent extra_usage
```

That is `on`, and one thing more: a Claude account that is past a limit, and whose owner has turned extra usage on at claude.ai, goes on with it as long as some is left. It comes after every plan of every machine and after a saved reset of that account that may be used, and a chat is back on a plan as soon as one has room. `sr status` says `on extra usage`, the log has a line for each such turn, and its answer has the header `X-Subrouter-Claude-Extra-Usage`. Upstream's daemon spent it without being asked. A turn that meets the limit is billed by Anthropic whatever stands here, where extra usage is on at claude.ai. When you have bought more after it ran out, look at `sr status`: that has the daemon read the account again.

Codex accounts with credits need nothing. Past a limit they go on with them, after every plan and before any key, and `sr status` says `on credits`.

## A laptop on macOS

Use this runbook for local macOS daemon upgrades when Codex is already pointed at `127.0.0.1:31415`.

## Replacing the binary in place on macOS

A LaunchAgent that runs `subrouter serve` directly, rather than behind
`subrouter supervise`, is upgraded by replacing its executable. **Do not
overwrite the live executable with `cp`.** Writing through the existing inode
invalidates the binary's code-signing state, and macOS then kills every respawn
with `OS_REASON_CODESIGNING` (SIGKILL, exit 137). The daemon appears to
flap: launchd restarts it, the kernel kills it, and the log shows nothing
useful.

Restoring the previous binary to the same path does **not** recover it. The
pathname stays poisoned even when `codesign --verify --strict` passes and the
restored file is byte-identical to the original. Recovery requires deleting the
file first, so the copy lands on a fresh inode:

```bash
set -euo pipefail
cp ~/bin/subrouter.backup ~/bin/subrouter.restore
chmod 755 ~/bin/subrouter.restore
codesign --verify --strict --verbose=4 ~/bin/subrouter.restore
~/bin/subrouter.restore --help >/dev/null
launchctl bootout gui/$(id -u)/<label>
mv -f ~/bin/subrouter.restore ~/bin/subrouter
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/<label>.plist
```

The upgrade procedure that avoids this staged the new binary under its own name,
signs and proves it runs *before* the old one is taken out of service, and puts
it in place with an atomic rename:

```bash
set -euo pipefail
cp subrouter.new ~/bin/subrouter.new
# Preserve release signatures. A failed release verification is fatal; only an
# explicitly selected local build may replace its absent signature ad hoc.
if ! codesign --verify --strict ~/bin/subrouter.new 2>/dev/null; then
  [ "${SUBROUTER_LOCAL_BUILD:-0}" = 1 ] || {
    echo "release artifact signature verification failed" >&2
    exit 1
  }
  codesign --force --sign - ~/bin/subrouter.new
fi
codesign --verify --strict --verbose=4 ~/bin/subrouter.new
~/bin/subrouter.new --help >/dev/null            # prove it executes first
cp -p ~/bin/subrouter ~/bin/subrouter.rollback
launchctl bootout gui/$(id -u)/<label>
mv ~/bin/subrouter.new ~/bin/subrouter           # rename, never cp
if ! launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/<label>.plist; then
  mv -f ~/bin/subrouter.rollback ~/bin/subrouter
  launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/<label>.plist
  exit 1
fi
rm -f ~/bin/subrouter.rollback
```

On macOS versions whose launchd policy accepts ad-hoc signatures, the explicit
local-build fallback makes an unsigned build runnable without replacing a valid
release signature. A deployment using `SpawnConstraint` with a
`team-identifier` must instead use a certificate-backed signature for that team;
an ad-hoc signature has no Team ID and cannot satisfy the constraint.

### What a restart costs

`serve` drains on SIGTERM: it stops accepting, finishes in-flight requests, and
exits, bounded by `--shutdown-timeout` (default 10 minutes). In this fork that
covers the public listener and the websocket turns in flight too; an
idle websocket is not waited for (`ops/PATCHES.md` §38). launchd is the
shorter fuse. The plist of `install-daemon` gives it two minutes
(`ExitTimeOut`), and one without that key five seconds;
a stream still running when launchd escalates is cut, and
`ThrottleInterval` delays the restart by its value. Sticky session assignments
survive, because the session store is read back from its file at startup; the
scheduler's exhaustion marks do not, since they are in-memory only.

During a supervised worker upgrade the supervisor keeps the sockets open, and
the old worker ends the answers that it began. Nobody is refused and no answer
is cut. Restarting the service still closes the sockets and uses the normal
drain/restart behavior.

## Credential-origin rollback boundary

The rollback binary must understand the stored Codex
`oauthCredentialOrigin` field once `sr codex migrate-isolation` has run. A
binary from before that field existed ignores it while reading an account and
can erase it the next time it refreshes and rewrites the credential. The next
upgraded daemon then rejects that account as unisolated.

Do not keep a pre-isolation binary as the post-migration rollback artifact;
retain the last build that preserves credential origin instead. If an emergency
rollback did run an older binary, stop it and rerun
`sr codex migrate-isolation` before starting an isolation-enforcing build. That
re-enrollment may require browser approval for every account the older binary
rewrote.

## Supervised handoff

`subrouter supervise` opens the addresses that `config.json` names, keeps them open for as long as it runs, and gives each worker the open sockets. It accepts nobody and copies no byte. Its `--addr` is no longer read.

- A worker accepts nobody until the supervisor says that it is the one. Before that the supervisor waits until it is ready and compares its accounts with those of the worker that serves. One that has fewer is refused, and has answered nobody.
- The worker that is replaced lets go of the sockets at once, tells each client on its next answer to connect anew, and exits after its last answer. After an hour its own `--shutdown-timeout` begins. One that says nothing to the supervisor for 15 minutes is killed, or for `--worker-stop-grace` when it was silent already.
- `sr` gives the daemon its commands over `control.sock` in the state folder. The worker that serves has that path.
- An address that this machine does not have refuses an update, with the reason. Until `config.json` is corrected, what was open stays open. When the address comes, the workers get it by themselves.
- A worker whose supervisor is gone leaves, so the next supervisor finds the addresses free.
- The supervisor changes its own build too. Within a probe's interval after the old worker has gone and the new build's trial is over it has the new build take over copies of its sockets (`supervise --check`), and then goes on in it, in the same process and with the same worker. Nobody is refused meanwhile, and launchd and systemd see nothing. A build that can't take them over is not asked again: the supervisor stays as it is, and `sr status` says why.

A build that keeps dying makes way for the one before, at its first exit while it is on trial ([Worker upgrade](#worker-upgrade)) and later at the third. When its worker ended or fell silent three times in ten minutes, or the service was started three times in ten minutes, the supervisor starts `<program>.previous` in its place and says so in `sr status`. That holds until the next `sr update`. If that one's worker ends three times in ten minutes too, the two take turns, unless the refused one turned its clients away. A build that has been worker and supervisor for an hour is never sent away like that. `builds.json` in the state folder remembers this, and nobody else writes it.

**The supervisor never ends for want of a worker.** Where the build that should serve does not start, because its file is broken, gone or cut short or the disk is full, the next best that is kept here serves in its place: the program, `.previous`, the one that the supervisor itself runs (on Linux also when its file is gone), what an update left halfway, and last of all one that was refused. The one that should serve is tried again after a second, then after twice as long each time, up to an hour, and `sr status` says why it does not serve. One that starts and never answers is waited for each time as long as `--ready-timeout` says: 60 seconds on a box, two minutes on a laptop. Where nothing starts at all the supervisor stays, keeps the addresses open and tries again after 30 seconds at the latest, and `sr status` gives its reason although no daemon answers. Only a service that is just being started ends when none of its builds starts, and the service manager starts it again.

The supervisor holds the Claude Code socket too, when `claude_socket` in `config.json` or `SUBROUTER_CLAUDE_SOCKET` in its environment names one. It binds it once, as `.<name>.own` beside the path, and the path is a second name of that. A worker reports `claude_socket: owned_by_supervisor` in `/_subrouter/health`. The socket's own state is `claude_socket` in `supervisor-status`. That is a page on the supervisor's control socket and no command: `curl -s --unix-socket ~/.subrouter/supervisor.sock http://supervisor/_subrouter/supervisor-status` reads it, and on a server [the line further down](#supervisor-status). As in `serve`, a socket that cannot open is logged and reported, and TCP keeps serving.

The supervisor keeps that socket for as long as it runs, and `claude_socket` is one of six words.

- `serving` means that the supervisor holds the socket's lock (`<path>.lock`) and its socket is at the path. If the path is deleted, or replaced by a dead socket, the supervisor puts it there again within about 2 seconds without releasing the lock. Connections keep working. If its own name is gone too, a new worker gets a new socket at the next probe.
- `waiting` means that another process holds the lock or answers at the path, or that the bind failed. The supervisor tries again every 250 ms and serves the path once a try succeeds.
- `displaced` means that the supervisor holds the lock and a socket it does not own answers at the path. The supervisor never removes a socket that answers. It binds the path again once nothing answers there.
- `unavailable` means that the path cannot be served as configured (relative, too long, or in a folder that is not private), and nothing is tried again. The supervisor also reports `unavailable` while it holds the lock and cannot bind the path again, for example because a regular file is there, and then it tries again every 2 seconds.
- `stopped` means that the accept loop ended. The supervisor has unlinked the socket and released the lock.
- `yielded` means that the supervisor let go of the socket and its lock on purpose, so that another process can serve the path, and that it is not asking for them yet. `claude_socket_yield` gives the `reason` and `until`. When that time is up, the word becomes `waiting`.

`supervisor-status` also reports `claude_socket_waits_for_lock: true` and `claude_socket_rebinds`, the number of times the supervisor bound the path after the first. A supervisor with no Claude socket reports none of these fields.

This fork: the supervisor yields its Claude socket in two cases. An operator asks with `POST /_subrouter/claude-socket/yield?for=<time>` on the control socket, where the time is a Go duration of at most `60m`, and ends the yield early with `POST /_subrouter/claude-socket/reclaim`. The yield call answers after the lock is free. Both calls answer with the `claude_socket` fields of `supervisor-status`, and a supervisor that keeps no Claude socket answers 409. The supervisor also yields by itself, with the reason `worker_exits`, on the third failure of an active worker within 10 minutes. A failure is an exit, or a worker that the probe found silent. It then asks for the path only after 90 seconds in which the active worker stayed up and answered every probe. That time doubles, up to 15 minutes, when the supervisor yields again within 10 minutes of a return. Five seconds into a yield for worker exits the supervisor tries the path once. If the lock is free, nobody stands by, so the supervisor has the path back and does not yield for worker exits again until it has seen another process hold the lock. `--claude-socket-yield-exits` sets the number of failures, and `0` turns the yield for worker exits off. `supervisor-status` reports the guard as `claude_socket_exit_guard`, with `recent_exits`, `standing_by` (`unknown`, `seen` or `nobody`) and `return_after_seconds`. A yield is kept in memory only, and the time a machine sleeps counts toward every time above.

This fork: the supervisor also probes its active worker. Every 15 seconds it sends `GET /_subrouter/ready` to the worker's private socket and waits up to 10 seconds. Any HTTP answer counts, a 503 included. After 3 probes in a row with no answer, the supervisor starts a new generation and retires the silent worker the way an upgrade does, so the streams that worker still sends finish. When no new worker comes up twice in a row, the supervisor kills the silent one, which may hold a lock that each new worker waits for. `--worker-probe-interval`, `--worker-probe-timeout` and `--worker-probe-misses` set the three numbers, and an interval of `0` turns the probe off. The supervisor skips a probe while an upgrade is under way and while it shuts down. A tick that arrives more than 10 seconds late, as after the machine slept, sets the count of misses to 0. `supervisor-status` reports the probe as `worker_probe`, with the current `misses`, a `replace_error` while a replacement cannot be made, and the `last_replacement` with its time and reason.

### An isolated store beside the old one

An ordinary upgrade keeps its state root and uses `sr codex migrate-isolation`
when it is needed. To keep the old service independently usable instead, give
the new one a state root of its own, and sign every served OAuth account in
again there, so the two never share a rotating refresh-token chain:

```bash
candidate_state="$HOME/.subrouter-candidate"
retiring_state="$HOME/.subrouter"
SUBROUTER_STATE_DIR="$candidate_state" subrouter codex enroll-isolated \
  --retiring-state-dir "$retiring_state" \
  --device-auth
```

`--only ACCOUNT`, repeated, enrolls the accounts it names and no others. Then
`subrouter codex isolation-check --json --retiring-state-dir PATH` compares the
two stores and changes nothing. It covers Codex only. Add every other OAuth
account to the new root through its own login command. Static API keys may be in
both. Never copy a refresh token to avoid a login.

### Worker upgrade

```bash
sudo sr update ./subrouter      # as root where the program belongs to root; also v0.4.0, main, a commit, and nothing for the newest release
sudo sr update previous
sr update --everywhere main     # the boxes of config.json and this machine
```

`sr update` puts the build beside the program, signs it on a Mac and asks the supervisor for a worker of it. The supervisor first asks the build whether it could be the supervisor itself, with the flags and the settings of this machine (`supervise --check`), and looks at the worker before it serves. Then `sr update` looks at what serves: the public address, if there is one, has to answer and to refuse the list of the accounts to somebody with no token. Then the clients judge it, as the next section says. Only after that, a minute later at most, does the build get the program's name. If anything of that fails, the old build serves and no file has changed. `<program>.previous` is the build that ran before, whether anybody had asked it for something yet or not, so `sr update previous` goes back by one build. Only one that was seen to fail is not kept for that, and then the command says what was wrong with it. Where the build before was still on trial, `<program>.proven` is the last one that was not. No command goes there: the supervisor starts it when both builds after it turn out to be no good. It goes on when its terminal closes or the ssh connection is lost, and one that was killed is brought to an end by the next. It asks neither launchd nor systemd for anything, so it works over ssh. The supervisor goes on in the new build by itself, once the old worker has gone.

A supervisor from before 2026-12-27, as a Mac runs until its next login, starts what has the program's name and nothing else, and copies each connection. There the build gets the name first and the old one has it back if need be, and `.previous` is always the one before. Such a supervisor never changes its own build: only a start anew does that. `sr status` says so, with its build and the way out. On a Mac that is to log out and in. `activate-laptop-supervisor.sh` gave the supervisor a file of its own, `~/bin/subrouter-supervisor`, which `sr update` leaves as it is, so there the new build has to be copied over it first, and `sr status` has the command. On Linux it is `sr daemon restart`, when nobody works.

**A new build is on trial until it has served its clients for ten minutes.** The supervisor asks the new worker every second, and after its first minute every 15 seconds, what became of its callers. It judges the build by what the build did itself, and by nothing that somebody else did. A caller is a chat, or an address where a request names no chat, and counts once however often it asks. The measure is whom the last build that was judged had served with their last turn. The build before serves again by itself when

- the new one fails more than half of those callers itself, at a path or at all paths together, with five turns in a row between them. To fail a turn is to refuse it (5xx of its own, a login that was good before, or an account that is there and that it does not find), to keep it for more than ten seconds that nobody else took, or to break its answer off. A turn of Codex on a socket counts as any other, once however often it goes out again, and the opening of a socket as none;
- nobody at all gets an answer, and three callers or more are refused, or were served before and are now told by the provider that their request is wrong. New chats that are refused count here too;
- it refuses more than half of the new chats itself, keeps them waiting or breaks them off, and five of them at least;
- an account is gone or its login works no more, in the first minute;
- the worker ends, or does not answer the supervisor three times in a row.

| What goes wrong | Whose doing | What happens |
|---|---|---|
| The build refuses, keeps turns waiting, asks again and again for an answer that it had, breaks answers or sockets off, spoils requests, finds no account, loses one | its own | the build before serves again, within seconds, and `sr update` and `sr status` say why |
| It refuses everybody from its fifth minute on | its own | the same, within 15 seconds |
| It fails fewer than half of its callers | perhaps its own | it stays, and both say how many it fails |
| A provider is slow, silent, says 401, 429 or 5xx, hangs up, breaks off, or takes its time over a login or a saved reset. A box is slow, stopped or away. Nobody has room. So many large requests come at once that the memory set aside for them is full | others | it stays |
| A stranger asks with no login or a wrong one. One client loops on a wrong request, or many new chats begin with one. A chat is pinned to an account that is gone | the caller's | it stays |
| Nobody asks, or only callers who say nothing about it, or another box answers each chat | nobody's | it stays on trial until somebody has been served, and `sr update` and `sr doctor` say that nothing shows yet |
| The build before is too old to say whom it served | | only what befalls everybody counts, for the first minute, and wrong requests only once nobody has had an answer for ten seconds |

A build is called good only when it has served somebody. `sr update` waits for a hundred turns and 15 seconds, or for a minute, and then says what it saw. The trial goes on after that, also when the same command is given again, when somebody applies a setting and when the service starts anew: `builds.json` keeps the callers by whom it is judged, as hashes. A build that turns its clients away lets go of the sockets as soon as the build before answers, so they wait for that one and are not refused any longer. Answers under way end whole. The supervisor goes on in the new build only after the trial. Under a supervisor from before, `sr update` itself judges the first minute.

**Where nobody has asked the new build for anything** in that minute, the command says so in its last line and ends well all the same. The supervisor goes on looking, and takes the build back if it turns out to be no good. Until somebody was served, `sr doctor` on that machine says that nothing shows yet. `sr status` speaks when the build was taken back, and says why. A supervisor from before judges nothing after the first minute, and then the line says that. `--everywhere` keeps these lines for its end, one for each such machine by its name. Where there is no such line, the build has served somebody on each machine, or is too old to say.

**`sr update --everywhere`** goes through the `boxes` of `config.json` in their order, over ssh, with this machine last: the first alone, then the rest, and with more than five machines three before the rest. It stops at the first that did not take the build, and says why and which build runs on each. Given again it goes on: a machine that has the build says so, and an update that still runs is waited for. `previous` is one build there, the one that the first machine had before, and every machine is given its name. Before the first one goes back all are asked whether they have it, and one that lacks it fetches it from GitHub by its commit. While a machine can't be reached or can't get it, the command asks `Can't reach <names>`, `Roll back the others Y/N?` (forward: `Update the others Y/N?`), and goes on trying. Once all answer the question goes away. After a yes the others go, and the last lines name each machine that stayed, the build it was on when last seen (`builds-seen.json`) and the command for it. Without a terminal the command tries for a minute, changes nothing and names `--yes`. So neither a line that breaks nor the same command after it was cut off (within an hour) sends a machine forward again. `sr update previous --name` says that name, and `sr update previous <name>` goes back to that build and to no other. `ssh` in a box's entry (`sr box add <name> --ssh <destination>`) is what ssh calls it, where that is not its name. The ssh user has to be root there or to have `sudo` without a password.

**Where the build comes from.** GitHub builds each commit of main for Linux and macOS (`.github/workflows/builds.yml`) and keeps the last thirty as pre-releases with the name `build-<commit>`, for anybody and with no login. `main` is the newest one whose "Build, vet, test" is green, since nobody watches what is put on every machine. CI says which one that is with the branch `main-tested`, and which one is red with `main-red`. The tests and the build of a commit that has just landed are waited for, and where they are red `sr update` says so and takes the one before. A commit that is named is taken whatever its tests say. Each machine downloads the file for itself. Which bytes are right says the machine where the command was typed: it reads `SHA256SUMS` from GitHub once and names the hash to every other machine, which runs nothing else. The same commit of main gives the same bytes in each clone that knows `origin/main`, since `scripts/build-release.sh devel linux/amd64` fixes the version of Go and leaves out what git's tags say. In one that does not, the program says `local-build` of itself, and its bytes are others. So what GitHub keeps can be checked.

The control socket lives in the service's state directory (`/var/lib/subrouter/supervisor.sock` for a `_subrouter` service user) because a non-root service cannot bind inside root-owned `/var/run`. Its path is the supervisor's `--control-socket` argument.

## Linux

A box runs the same supervisor. `ops/deploy/lightsail/deploy-box.sh` moves it
there and upgrades it, and something serves throughout (`ops/PATCHES.md`
§151.3).

### What socket activation does and does not preserve

Measured on a Linux VM:

| upgrade path | new connections | established connection | in-flight stream |
| --- | --- | --- | --- |
| `systemctl restart` (socket-activated) | accepted | closed by peer | cut |
| supervised worker upgrade | accepted | preserved | continued to completion |

Socket activation keeps the listener open, so clients are never refused. It does
not keep established connections alive: those descriptors belong to the worker
being replaced. For agent traffic, where one turn is one long streaming
response, that difference is a cancelled turn.

## A web server or a tunnel in front

From the end of December 2026 a request that says that it was made for another machine needs a token, on a server without tenants too. It says so by `X-Forwarded-For`, `X-Real-IP` or `Forwarded`, which web servers and tunnels write. Until then it counted as this machine's own, so whoever reached the web server could spend the accounts. Without a token it now gets `401 unauthorized`, which Claude Code takes for the end of its own login.

If agents reach your Subrouter that way, make a token for each of them before you upgrade. The older build takes them too.

```bash
subrouter token mint <name> --role membership   # shown once
```

Claude Code sends it when it stands in `ANTHROPIC_AUTH_TOKEN`; any other client sends `Authorization: Bearer <token>`. Pages and commands need a token with `--role admin`. Nothing changes for programs on the machine itself that call its loopback address.

## Commands that answer differently

- `sr claude push` without a name asks which login goes when there are several. It took the active one, which the daemon changes every few minutes. Without a terminal it sends nothing, names the logins and ends with an error, so a script has to say `sr claude push <name>`. The only login of a machine goes without a question, as before.
- `sr claude` starts on this machine's pool and asks nothing, also where a box is known. `sr claude <name>` begins its chats on that login while it takes chats, and they go on in the pool when it has run out.
- The line below the prompt with a chat's account and what is left of it, and the note by which `sr sessions` knows a chat's folder and process, are there for the chats of `sr claude proxy`. `sr config set status_line on` gives them to each chat that `sr claude` starts, as upstream's sr does, and `off` to none. `SUBROUTER_CLAUDE_STATUSLINE=0` leaves the line out of one launch.
- `sr naked claude` runs on your own login, also where your shell or `settings.json` leads Claude Code to Subrouter.
- Gemini comes in by an API key: `sr add-key --provider gemini`. `sr agy` and its route took the login of Antigravity from the Keychain. They stay out, since Google's terms forbid using that login in other software, and an account can be barred for it. `sr naked agy` and `sr naked gemini` start those programs on your own login.
- `sr update` has upstream's `--check`, `--version` and `--yes` again, and `sr rollback` its `--list` and `--to`. One build is kept beside the program and not three, so `--list` names one, and an older release comes by `sr update v0.4.0`. Neither asks before it goes on, with or without `--yes`. No update comes by itself, so `SUBROUTER_NO_AUTO_UPDATE` holds without being set. `sr update --auto` comes in a later release, switched off.
- `sr host attach`, `status`, `watch` and `detach` come in a later release too. Until then you set up [`subrouter relay`](../ops/OPERATING.md#give-a-client-machine-both-boxes) on the other machine by hand.
- `sr server` and `sr remote` do what `sr box` and `sr daemon` do: `list`, `add`, `remove`, `status`, `up`, `down`, `restart`, and `login <box>` for a Codex login there. `add` takes `--url`, or the address behind the name, but a box also needs the pin of its certificate, and its tokens come from a file and never from the command line. `sync`, `install` and `rename` answer with one line that says what there is now, and so does `use` with a box: none is chosen for good any more, since each chat finds its own.
- A tenant's key works again: `sr server add <name> --url <https://host> --tenant-key <key>`, then `sr server use <name>`. From then on `sr codex`, `sr claude`, `sr status` and the commands for accounts go to your place on that server, and no daemon has to run here. `sr server use local` ends that. The key may come from a file or `-`, so that it does not stand in the shell's history. What only a daemon on this machine knows (`sr plot`, `sr stats`, `sr errors`, `sr status --why`) is not to be had there.
- `serve` takes `--min-new-session-headroom`, `--antigravity-upstream` and `--antigravity-local-credential`, does nothing with them, and names them once in its log. `supervise` refuses `--expect-proxy-protocol`, `--takeover-listener-pid`, `--takeover-listener-fd`, `--upgrade-inhibit-file` and `--release-state` by name, and so do `install-systemd` its options for tokens and `install-daemon` its `--addr`. Each did something that nothing does now, so the refusal says what there is instead: a service that has one does not start until it is taken out.
- `sr switch` to an API key gives the key to OpenCode and pi too, where they have a folder on this machine. One that has an OpenAI login of its own keeps that. A login goes to `~/.codex` alone: it went to all three, and the first of them to renew it signed the others out.
- What upstream's daemon does while OpenAI has no room for a model stands in `config.json`, and its variables are read once, at the first start: `SUBROUTER_CODEX_OVERLOAD_FAILOVER` is `codex_moves_at_capacity`, `_FAILOVER_MAX_INPUT` is `capacity_keeps_over`, `_MAX_ACCOUNTS` is `capacity_accounts`, `_MARK_TTL` is `capacity_mark`, and `SUBROUTER_CODEX_CAPACITY_RETRY_MAX_WAIT` and `_INTERVAL` are `capacity_wait` and `capacity_pause`. Where 0 was for no limit there is the highest value. `codex_moves_at_capacity` is on unless you turn it off, and was off there.
- `sr codex` and `sr claude` take `--retry-interval` and `--retry-max-wait` again, and `sr codex` `--persist-capacity`. The daemon needs no switch for that: it takes the word of the programs on its own machine, and that of others after `sr config set clients_choose_waits on`, which is what the two variables ending in `_RETRY_HEADER` were for. A turn that says how long it waits stays on its account and goes to no other. `SUBROUTER_CLAUDE_OVERLOAD_MAX_WAIT` and `_RETRY_INTERVAL` are `overload_wait` and `overload_pause`, `SUBROUTER_CODEX_CAPACITY_RETRY=persist` is `capacity_pause 1s`, and its `_BUDGET` is `capacity_wait`. Without any of them a Claude turn is tried twice more within seconds and then Claude Code tries again by itself, where upstream's daemon held it for 8 minutes: `sr config set overload_wait 8m` does that. `SUBROUTER_CLAUDE_OVERLOAD_REROUTE` has no equal.
- `SUBROUTER_HOST_ID` is `host_id`, with the same claim in the same records, so what upstream's daemon has claimed stays claimed. `sr` reads it from `config.json` too, and no shell has to export it. The name counts on the machine where it was set: a mark of that machine stands behind it ([who renews a Codex login](production.md#who-renews-a-codex-login)).
- `SUBROUTER_FABLE_CACHE_1H_OFF=1` is `bedrock_hour_cache off`. `SUBROUTER_CODEX_SHARED_DAEMON=0` and `SUBROUTER_CODEX_CHATGPT_AUTH` stood in the shell of each launch: the first `sr codex` that finds one takes it into `config.json` as `codex_shared_daemon` or `codex_chatgpt_auth`, says so, and only the file counts after that. The second is off unless you turn it on, and was on there, and your login goes to this machine and to Tailscale alone.
- `/_subrouter/metrics` answers Prometheus again under upstream's names, for an administrator and for programs on the machine itself. The figures over an hour (`subrouter_failovers_1h`, `subrouter_failover_peak_1m`, `subrouter_pool_placements_1h`, `subrouter_pool_busiest_share_1h`) are not among them: Prometheus makes them itself, as `increase(subrouter_failovers_total[1h])`. `/_subrouter/placement-stats` stays out, since it had the same counts. `/_subrouter/account-state` and `/_subrouter/claude-credential-deaths` answer as before. `/_subrouter/codex-capacity` has its `events` as before, and no table of accounts: the bans and streaks that it showed are no rules here, and how often each account had no room is `subrouter_capacity_marks_total`.
- The recipe for Codex exits on Fly.io is in [deploy/fly-egress](../deploy/fly-egress/README.md) again, without the steps that needed upstream's own Mac server: its firewall, `sync-router` and the live test. `up` wants the regions named, since each costs money.
- What upstream built and this fork does not is in the history of this repository, at commit `ec86e8cb`: the deploy to Google Cloud, the Cloudflare worker, `front`, the weighted canary, the macOS scripts, and the tools that measured traffic, billing and a cutover. `git ls-tree -r --name-only ec86e8cb` lists the files, and `git checkout ec86e8cb -- <folder>` brings one back.

## Coming from upstream's program

The clean-up of December 2026 went through all of the code that came from manaflow-ai/subrouter, up to its commit ec86e8cb. What somebody could type, set, call or read there stayed, but for this. What this fork had left out before that stands in `ops/PATCHES.md`.

| Upstream | What there is now |
|---|---|
| `failures` on `/_subrouter/traffic`, the last 32 requests that failed | `sr errors`, and `error-events.jsonl` in the state folder. They have more of each, and outlive a restart. The daemon's own refusals are in its log |
| `/_subrouter/cutover-challenge`, by which a new worker proves itself before it takes over | `sr update`. The supervisor tries a new build on real turns and takes it back by itself ([Worker upgrade](#worker-upgrade)) |
| `SUBROUTER_SHADOW_HEALTH_KEY_FILE`, and the header `X-Subrouter-Shadow-Challenge` on `/_subrouter/health` | Nothing reads them. The log says so at the start when the variable is set |
| The build tag `subrouter_bakefault`, a build that fails on purpose | `EDGE_FAULT`, which plants a fault of yours and plays the net on it (`internal/edge/README.md`) |
| `persistent_retries`, and the counters of Claude, in `recovery_counters` on `/_subrouter/health` | Nothing. The way of trying again that they counted is gone, and they stood at 0 |
| `/etc/subrouter-version`, which `install.sh` writes as root without being asked | `subrouter version`. The file is written where `SUBROUTER_VERSION_FILE` names it |
| `claude-credential-last-ok.state`, when each Claude login last worked | `last_ok_at` in `claude-credential-deaths.jsonl`, as far as the running daemon knows it. The file made turns wait for the disk |
| `reset_advice` on the usage page, and the rule by which `--reset-credit-autospend spend` uses a credit | `spend` has the daemon use Codex's credits by the rule of `claim_resets`, and never Claude's resets. The start's log and `sr status` say so until `config.json` has `claim_resets`, which is about both and stronger than the flag. `auto_reset` on the usage page says what it did or would do |
| A bare `sr reset`, and `sr reset --min-wait D`, which use a saved reset on the account that it helps most | `sr reset --best`, with `--min-wait D` beside it. A bare `sr reset` lists the saved resets and uses none |
| `--stack-legacy-key-grace` of 30 days without being asked | The flag, off unless you name it. With `--stack-legacy-key-grace 720h` a key that a Stack team got before such keys named their rights opens everything of that team for 30 days from the first start with it, and no later start puts that off |

## Rules

- Keep the public URL stable. Codex desktop and long-running CLI processes do not reliably adopt a new base URL mid-session.
- Check `/_subrouter/ready` before sending traffic to a process. A draining process returns 503.
- Use `POST /_subrouter/drain` from loopback before controlled shutdowns when you can.
- Use `install-daemon` for local macOS binary upgrades so launchd refreshes its launch constraint for the new binary. (This fork: `deploy-laptop.sh`, which reloads the job when a kickstart is not enough; see the banner.)
- On Linux, install with `install-systemd` and keep `subrouter.socket` enabled. systemd owns the public TCP listener and passes it to the Subrouter worker, so new client connections queue across worker restarts instead of hitting a closed port.
- Do not edit the live binary in place. Build a separate binary, smoke-test it, then let `install-daemon` copy it into place.
- Do not use `kill -9`. Launchd owns restart policy and environment.
- Keep a backup binary until the new daemon has served real traffic.
- Do not work around upstream write failures by globally disabling connection pooling. Keep the outbound transport pooled, keep ChatGPT traffic on HTTP/1.1 to avoid HTTP/2 stream fanout, limit concurrent replayable `/responses` uploads, and handle transient `broken pipe`, `closed network connection`, `connection reset`, `unexpected EOF`, and TLS record errors with several replay attempts for buffered `/responses` and `/responses/compact` POSTs.

## Verifying compact failures

The daemon logs show request starts and proxy transport errors. A client-side compact error can be stale if the retry later completes, so check the transcript for the same session before changing code:

```bash
session_id="<codex-session-id>"
tail -n 50000 "$HOME/.subrouter/transcripts/by-agent/codex/by-session/$session_id.jsonl" \
  | jq -r 'select(.type=="subrouter_meta" or .type=="http_body") | [.timestamp,.type,(.payload.direction // "" ),(.payload.method // "" ),(.payload.path // "" ),(.payload.status // "" ),(.payload.bytes // "" ),(.payload.headers."Content-Length"[0] // "" ),(.payload.headers."Content-Encoding"[0] // "" )] | @tsv' \
  | tail -120
```

For a successful compact, expect a `subrouter_meta` row for `POST /responses/compact`, a full `client_to_upstream` body byte count matching `Content-Length`, then an `upstream_to_client` row with status `200`.

## Supervisor status

`supervisor-status` is a page on the supervisor's control socket, and no command. It names the build of the supervisor (`version`), the worker that serves, how many workers there are with those that still end their answers, the trial of a new build and the builds that were taken back. What a person should know of it stands in `sr status`. Only root and the daemon's own user can read it, and no browser page reaches this socket:

```bash
curl -s --unix-socket ~/.subrouter/supervisor.sock http://supervisor/_subrouter/supervisor-status | jq                   # a Mac
sudo curl -s --unix-socket /var/lib/subrouter/supervisor.sock http://supervisor/_subrouter/supervisor-status | jq        # a server
```

There is intentionally no drain timeout. A routine upgrade never terminates a worker that still owns a client connection.

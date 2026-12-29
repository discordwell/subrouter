# A box on AWS Lightsail: what the scripts do

A box is a second subrouter daemon on a small Linux machine that stays on while the laptop comes and goes. The laptop reaches it over Tailscale.

**To set one up, measure it or move it to another plan, follow [GUIDE.md](GUIDE.md).** It is written for a coding agent, and a person can follow it as well. This page is the reference behind it.

| File | Runs on | What it does |
|---|---|---|
| `box.py` | the laptop | Makes the machine, measures the box, chooses its plan, and moves it to a bigger or smaller machine and back. |
| `on_box.py` | the box | The part of `box.py` that needs root there. `box.py` sends it over ssh, and it is not installed. |
| `push-box.sh` | the laptop | Uploads a Linux build and one of the two scripts below to the box over ssh, and runs it there. |
| `bootstrap.sh` | the box | Installs Tailscale and the daemon, writes its `config.json`, mints two tokens for the laptop, and prints the laptop's configuration. |
| `deploy-box.sh` | the box | Swaps in a new build, verifies both listeners, and rolls back on a failed check. |

Upstream's `sr server install` installs the release and then runs `install-systemd` on the host. `bootstrap.sh` adapts the same recipe, and its header names the two differences.

## Read this before you move an account

Refresh tokens rotate, and the daemon saves each new one. Both providers send `grant_type=refresh_token` and store what comes back (`internal/agents/claude/store.go` for Claude, `internal/accounts/codex_auth.go` for Codex).

So two daemons that hold the same account invalidate each other. The first to refresh gets the new token, and the other keeps a superseded one. A refresh is serialized only within one process.

A dead credential still parses and still looks unexpired, and it gets 401 forever. Only a new interactive login recovers it, and a Claude login cannot finish by itself: it prints a URL and waits for a pasted code. Ten accounts cost ten of those.

Move one account at a time, and never let both daemons hold the same one. A move is a cutover, not a copy.

`box.py` moves a whole box, with every account on it, from one machine to another. A lock on each machine names the one that may run the daemon, and the other one's daemon and Tailscale do not start, a reboot included. `on_box.py`'s header describes the lock.

## What bootstrap takes

`push-box.sh bootstrap <linux-binary> --host <ssh-target>` passes these on:

- `SUBROUTER_BOX_NAME` names the box. It becomes the box's Tailscale host name on the first run, and the name in the laptop configuration that bootstrap prints. The default is `box`.
- `SUBROUTER_PUBLIC_PORT=31416` adds the TLS listener, on every address. The laptop's daemon peers with the box there, pinned to the box's certificate. Until you open the port in the Lightsail firewall, only the tailnet reaches it. Left unset, a re-run keeps what is configured, and `off` removes the listener.
- The private listener, on `:31415`, carries the admin surface. It binds only the box's tailnet address, and bootstrap checks that.

Bootstrap runs the build before it replaces the installed binary, and refuses one that does not run on the box or that lacks the guard against a non-loopback bind without a token (PATCHES §12). On a box whose settings do not stand in `config.json` yet, it begins that file with them and names what it did not take. One that others reach needs an administrator's token before that. A re-run keeps the tokens, so the laptop's configuration stays valid. If the connection drops during bootstrap, run it again: a re-run converges. Bootstrap refuses to cross the Codex credential-isolation boundary (PATCHES §23). Use `push-box.sh deploy` with `ATTEST_FIRST=1` for that.

## Reach the box when the tailnet is down

Once port 31416 is open in the Lightsail firewall, the box's record on the laptop can have both addresses. The laptop's daemon then dials the tailnet first, with the same pin, and falls back to the public address (PATCHES §68):

```bash
sr box add box --address https://203.0.113.10:31416 --near 100.64.0.10 --pin <pin> --keep-tokens
```

`sr box` says whether the box takes commands by each of the two ways.

The pin is the trust decision, because no CA signs this certificate. Take it from bootstrap's output, or from `sudo subrouter fingerprint --sessions /var/lib/subrouter/sessions.json` on the box over the tailnet. Never take it from the public address: whoever answers there gives you their own.

Bootstrap mints two tokens for the laptop, `laptop` for turns and `laptop-commands` for `sr`, and shows them once. Each can be revoked by itself (`subrouter token revoke`).

## Close public SSH

Once the tailnet path works, you can delete the SSH (22) rule in the Lightsail console, under Networking. You keep access as `ssh ubuntu@box` over Tailscale SSH. Do this before Tailscale works, and you are locked out of a box that holds your credentials. Then tell `box.py` the way in: add `"ssh": "ubuntu@box"` to `~/.config/subrouter/boxes/box.json`. A move opens port 22 on the new machine while it needs it, and closes it again.

## Update it

`sudo sr update` on the box takes the newest release, and `sr update --on <ssh name> <build>` sends a build of yours ([GUIDE.md](GUIDE.md#update-it)). Neither closes a connection.

## The script of before

`deploy-box.sh` did this until `sr update` came, on 2026-12-27.

```bash
ops/deploy/lightsail/push-box.sh deploy /tmp/subrouter-linux --host ubuntu@box
```

`--host` can come from `SUBROUTER_BOX_SSH` instead. Without either, nothing is sent. `push-box.sh` uploads the build and `deploy-box.sh` to a new directory on the box, `/tmp/subrouter-push-<stamp>-<pid>`, and runs `deploy-box.sh <sha256> - <build>` there. The box checks that it got the bytes that were sent, and reads the admin token from its own env file, so the token is never in `ps`. `push-box.sh` removes the directory when the deploy exits 0, and keeps it otherwise. The exit code is the box's:

| Exit | Line | Meaning |
|---|---|---|
| 0 | `DEPLOY OK` | The new build serves, and every check passed. |
| 1 | `DEPLOY FAILED` | A check failed. The previous build was restored, unless the message says why it was not. |
| 2 | | The detached run ended without an exit code. Read its log. |
| 3 | `DEPLOY INCOMPLETE` | The new build serves and is kept, but Codex records fail its credential-isolation gate. The message prints the commands that fix it. |
| 64 | | `push-box.sh` stopped before the box script ran, for example without a host or on a failed upload. |
| 255 | | ssh failed, or the connection dropped. A deploy that started goes on, and `push-box.sh` prints how to follow it. |

`deploy-box.sh` stages the build beside the running binary and renames it, never writing over a running file. Then the new build takes over with something serving throughout (PATCHES §151.3), and the script checks:

- that the provider path is there on each listener, asked with `TRACE`, which the daemon answers itself, so no provider sees a deploy;
- that the admin path answers on the private listener;
- that the box lists at least as many accounts as before the swap;
- that the public listener, when there is one, reads stats with a peer token, refuses the shared admin token of a box that has one, and answers 404 on every private route;
- that `/_subrouter/ready` turns ok, which only warns, and that the Codex records pass the isolation check.

The private listener is `SUBROUTER_BOX_ADDR`, else `SUBROUTER_ADDR` in `/etc/default/subrouter`. It refuses to run with neither, and it refuses an IPv6 address without brackets, such as `2001:db8::1:31415` instead of `[2001:db8::1]:31415`. The public listener's port is the one that `public_listen` names in the box's `config.json`, and no variable overrides it. When it names one and nothing listens there after the restart, the deploy rolls back.

The first deploy of a build with §151.3 moves the box from the plain unit to a supervised one. A second process, the bridge, serves while the unit changes, and the deploy waits for the old process to finish its requests, 10 minutes at most. Every deploy after that is a `systemctl reload`: the supervisor starts the new worker, sends it the new connections, and lets the old one finish. See which shape a box has with `systemctl cat subrouter.service`: the supervised one ends with `50-supervised.conf`.

To go back to the plain unit, deploy any build with `PLAIN=1`:

```bash
PLAIN=1 ops/deploy/lightsail/push-box.sh deploy <linux-binary> --host <ssh-target>
```

After you edit `/etc/default/subrouter` on a supervised box, run `sudo systemctl reload subrouter`. It applies the file and closes no connection. A `systemctl restart` closes `:31416` until the open requests have ended.

The deploy runs detached on the box, as the laptop's does (PATCHES §69.5). If the connection drops, the deploy goes on, verifies, and rolls back on a failed check. It writes its output to `~/.subrouter/transitions/deploy-box-<stamp>-<pid>.log` on the box, and its exit code to the `.rc` file beside the log. After a drop, follow the deploy, and do not push again until it ends:

```bash
ssh ubuntu@box 'tail -f "$(ls -t ~/.subrouter/transitions/deploy-box-*.log | head -1)"'
```

The box runs one deploy or bootstrap at a time. Each holds `/run/lock/subrouter-deploy.lock` for the whole run. A second one is refused before it changes anything, and the message names the run that holds the lock, with a deploy's log. The deploy needs `python3` on the box, and both scripts need `flock`. Ubuntu images include both.

`push-box.sh` passes these to the box when they are set, and nothing else:

| Variable | Effect |
|---|---|
| `DRAIN_GRACE_SECONDS` | How long the old process may drain before it is forced. The default is the drain ceiling: the shorter of the daemon's `--shutdown-timeout` and the unit's `TimeoutStopSec`, 600 s on a bootstrapped box, and never more than 900 s. A bridge serves meanwhile. A reload does not wait, so it ignores this. |
| `ROLLBACK_DRAIN_GRACE_SECONDS` | The same for the build a rollback abandons. The default is 60 s, or `DRAIN_GRACE_SECONDS` when that is shorter. |
| `PLAIN=1` | Leaves the box on the plain unit, or takes it back there. |
| `RESTART_SUPERVISOR=1` | Renews the supervisor process too, behind a bridge. A deploy otherwise replaces only the worker. |
| `DRAIN_REPORT_SECONDS` | How often the wait reports the turns in flight. The default is 30. |
| `READY_WAIT_SECS` | How long to wait for `/_subrouter/ready`. The default is 60. |
| `ATTEST_FIRST=1` | For the first deploy past the Codex credential-isolation boundary. It stops the old daemon, attests the Codex store with the new binary, and then starts it: an outage of about a minute. `deploy-box.sh`'s header lists each step. |
| `ALLOW_PRE_ISOLATION_ROLLBACK=1` | Lets a deploy or a rollback restore a build from before the isolation boundary after a Codex record was migrated. Without it, both refuse. |
| `SUBROUTER_BOX_ADDR` | The private listener's `host:port`. It overrides `SUBROUTER_ADDR` in the env file. |

A value that is not a whole number stops the deploy before it changes anything. Do not drain by hand before a deploy: the old process finishes its requests by itself (PATCHES §38).

A request that moves no bytes for 5 minutes does not hold a leaving process: it is cut, and its client sends it again (PATCHES §151.2). `sudo journalctl -u subrouter | grep 'stuck request cut'` lists them, with the session, the account, and what each waited for. `SUBROUTER_STUCK_AFTER` in `/etc/default/subrouter` changes the time.

A box whose unit `install-systemd` wrote since 2026-12-27 runs `subrouter supervise` by itself, and each deploy reloads it. With `PLAIN=1`, `RESTART_SUPERVISOR=1`, or a build that cannot take the supervisor's sockets, it is restarted instead, and so is a unit whose `ExecStart` was edited by hand into something else. The deploy says so. `:31416` then refuses connections while the old process drains.

Re-running `bootstrap.sh` with a newer build also upgrades the box, and keeps the tokens and the shape. It checks only `/_subrouter/health`, though, and its restart waits out the whole drain.

## Drain the box by hand

A manual drain takes the box out of rotation until a resume, a deploy or the next restart.

- On the box, with no token: `sudo subrouter drain`, `sudo subrouter drain-status`, and `sudo subrouter resume`. They use `/var/lib/subrouter/control.sock`, which takes commands from root and the daemon's own user alone (PATCHES §38.1).
- From any machine on the tailnet that holds an admin token of the box: `curl -X POST -H "Authorization: Bearer <admin token>" http://100.64.0.10:31415/_subrouter/drain`. `/_subrouter/resume` undoes it.
- With `public_admin` in the box's `config.json`, a named admin token can also drain over `:31416` (PATCHES §43.1).

A deploy that stops before its restart, on a sha mismatch or a failed backup, leaves a drained box drained.

## Notes

- The daemon logs to stderr, which systemd keeps: `sudo journalctl -u subrouter`. An empty log file does not mean no traffic.
- The box's socket unit binds the tailnet address, which does not exist yet at boot. `install-systemd` writes `FreeBind=true` for that (PATCHES §37.2), but `deploy-box.sh` never renders the units. On a box bootstrapped before §37, check with `systemctl cat subrouter.socket | grep FreeBind`, and re-run bootstrap to add it.
- The endgame concurrency taper counts per account across every client of the box. Two laptops draw against the same cap.

## Test

The harness stubs ssh, sudo, systemctl, curl and the binary, and moves every fixed path under its own directory. It never reaches a real box. The same harness drives the laptop scripts, so on a Mac it runs only in a sandbox (`ops/PATCHES.md` §76):

```bash
deploy/docker/test.sh ops ./deploy/tests -run 'TestDeployScripts/(box|boot|push)-'
DEPLOY_TESTS_SANDBOX=1 bash ops/deploy/tests/deploy-scripts-test.sh '=box-default-ok'
```

`box.py`, `on_box.py` and the commands of `GUIDE.md` have their own cases, on stand-ins for AWS, ssh and the boxes. They start no Mac tool, so they need no sandbox:

```bash
python3 ops/deploy/tests/lightsail_test.py
```

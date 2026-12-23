# Subrouter upgrades

> **This fork runs the laptop daemon behind `subrouter supervise`, with the
> scripts in `ops/deploy/macos/`.** `activate-laptop-supervisor.sh` moves the
> LaunchAgent under the supervisor once, and `--rollback` moves it back.
> `deploy-laptop.sh <binary>` then installs each build as the worker and asks
> the supervisor to upgrade, so turns already streaming finish on the old
> worker. `ops/LAPTOP.md` has the steps and `ops/PATCHES.md` §69 the reasons.
> `ops/deploy/lightsail/deploy-box.sh` deploys the Linux box.
> Upstream's migration scripts, autoupdaters and release tools are not in this
> fork (`ops/PATCHES.md` §158). Do not run `sr server install` against the
> laptop or the box. It rewrites the plist or unit that this fork's deploy
> scripts write, and replaces the binary they installed. The
> [credential-origin rollback boundary](#credential-origin-rollback-boundary)
> does apply here.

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
covers the `--public-addr` listener and the websocket turns in flight too; an
idle websocket is not waited for (`ops/PATCHES.md` §38). launchd is the
shorter fuse. Without an explicit `ExitTimeOut` in the direct `install-daemon`
plist, the escalation timeout is system-defined and may be shorter than
`--shutdown-timeout`; a stream still running when launchd escalates is cut, and
`ThrottleInterval` delays the restart by its value. Sticky session assignments
survive, because the session store is read back from its file at startup; the
scheduler's exhaustion marks do not, since they are in-memory only.

During a supervised worker upgrade, the supervisor keeps owning the listener
and hands existing connections to their original worker, avoiding listener
interruption and connection drops. Restarting the supervisor itself still
closes the listener and uses the normal drain/restart behavior.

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

On macOS, run Subrouter behind `subrouter supervise`. The supervisor owns the public listener, starts each worker on an inherited private socket, and pins accepted connections to that worker generation. Configure `--local-data-socket` in a current-user-owned mode-0700 directory; the supervisor creates that stable socket mode 0600 and routes local credential-bearing CLI traffic through the same generation switch. Publish it with `sr daemon bind-state STATE_DIR --local-data-socket PATH` only after the socket's exact supervisor ownership, kernel identity, and store handshake succeed. The v2 binding pins that socket identity, and each new connection repeats the mutual store handshake before credentials can be sent. Preserve the exact prior binding for rollback and restore it together with the prior socket/service state. Root or system services must explicitly provide a user-readable private metadata handoff or use a named authenticated remote; never infer a per-user path. An upgrade starts and health-checks the replacement before switching new connections. Old WebSockets, SSE streams, HTTP requests, and keep-alive connections remain on the old worker. The old worker exits only after its connection count reaches zero.

This fork: when the supervisor's own environment sets `SUBROUTER_CLAUDE_SOCKET`, the supervisor serves that Claude Code socket through the same router, so its connections pin to a generation the way TCP connections do. A worker leaves the variable alone and reports `claude_socket: owned_by_supervisor` in `/_subrouter/health`. `GET /_subrouter/supervisor-status` reports the socket's own state as `claude_socket`. As in `serve`, a socket that cannot open is logged and reported, and TCP keeps serving.

The supervisor keeps that socket for as long as it runs, and `claude_socket` is one of six words.

- `serving` means that the supervisor holds the socket's lock (`<path>.lock`) and its socket is at the path. If the path is deleted, or replaced by a dead socket, the supervisor binds it again within about 2 seconds without releasing the lock. Connections it already accepted keep working.
- `waiting` means that another process holds the lock or answers at the path, or that the bind failed. The supervisor tries again every 250 ms and serves the path once a try succeeds.
- `displaced` means that the supervisor holds the lock and a socket it does not own answers at the path. The supervisor never removes a socket that answers. It binds the path again once nothing answers there.
- `unavailable` means that the path cannot be served as configured (relative, too long, or in a folder that is not private), and nothing is tried again. The supervisor also reports `unavailable` while it holds the lock and cannot bind the path again, for example because a regular file is there, and then it tries again every 2 seconds.
- `stopped` means that the accept loop ended. The supervisor has unlinked the socket and released the lock.
- `yielded` means that the supervisor let go of the socket and its lock on purpose, so that another process can serve the path, and that it is not asking for them yet. `claude_socket_yield` gives the `reason` and `until`. When that time is up, the word becomes `waiting`.

`supervisor-status` also reports `claude_socket_waits_for_lock: true` and `claude_socket_rebinds`, the number of times the supervisor bound the path after the first. A supervisor with no Claude socket reports none of these fields.

This fork: the supervisor yields its Claude socket in two cases. An operator asks with `POST /_subrouter/claude-socket/yield?for=<time>` on the control socket, where the time is a Go duration of at most `60m`, and ends the yield early with `POST /_subrouter/claude-socket/reclaim`. The yield call answers after the lock is free. Both calls answer with the `claude_socket` fields of `supervisor-status`, and a supervisor that keeps no Claude socket answers 409. The supervisor also yields by itself, with the reason `worker_exits`, on the third failure of an active worker within 10 minutes. A failure is an exit, or a worker that the probe found silent. It then asks for the path only after 90 seconds in which the active worker stayed up and answered every probe. That time doubles, up to 15 minutes, when the supervisor yields again within 10 minutes of a return. Five seconds into a yield for worker exits the supervisor tries the path once. If the lock is free, nobody stands by, so the supervisor has the path back and does not yield for worker exits again until it has seen another process hold the lock. `--claude-socket-yield-exits` sets the number of failures, and `0` turns the yield for worker exits off. `supervisor-status` reports the guard as `claude_socket_exit_guard`, with `recent_exits`, `standing_by` (`unknown`, `seen` or `nobody`) and `return_after_seconds`. A yield is kept in memory only, and the time a machine sleeps counts toward every time above.

This fork: the supervisor also probes its active worker. Every 15 seconds it sends `GET /_subrouter/ready` to the worker's private socket and waits up to 10 seconds. Any HTTP answer counts, a 503 included. After 3 probes in a row with no answer, the supervisor starts a new generation and retires the silent worker the way an upgrade does, so the streams that worker still sends finish. A stopped or stuck worker never closes a connection, so the router drops a connection 15 minutes after its client ended its side if the worker has not ended its own. Such a worker then goes idle and the supervisor stops it. `--worker-probe-interval`, `--worker-probe-timeout` and `--worker-probe-misses` set the three numbers, and an interval of `0` turns the probe off. The supervisor skips a probe while an upgrade or a canary is under way and while it shuts down. A tick that arrives more than 10 seconds late, as after the machine slept, sets the count of misses to 0. `supervisor-status` reports the probe as `worker_probe`, with the current `misses`, a `replace_error` while a replacement cannot be made, and the `last_replacement` with its time and reason.

The supervisor is deliberately separate from the replaceable worker binary. Routine releases update `/usr/local/bin/subrouter`; they do not replace or restart `/usr/local/libexec/subrouter-supervisor`.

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

Replace the worker binary atomically, then ask the stable supervisor to create a generation:

```bash
install -m 0755 ./subrouter /usr/local/bin/subrouter.new
mv -f /usr/local/bin/subrouter.new /usr/local/bin/subrouter
curl -fsS --unix-socket /var/lib/subrouter/supervisor.sock -X POST http://localhost/_subrouter/upgrade
curl -fsS --unix-socket /var/lib/subrouter/supervisor.sock http://localhost/_subrouter/supervisor-status | jq
```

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

## Legacy unsupervised handoff

The following guarded path is only for installations that have not migrated yet. It still has a listener restart. New builds enter drain mode and wait for in-flight proxy requests on SIGTERM/SIGINT, but clients can see a connection gap because the worker owns the public listener.

On macOS, use the new binary's `install-daemon` path so launchd re-registers the LaunchAgent. Modern launchd can attach launch constraints to the binary it bootstrapped; a plain `mv` plus `launchctl kickstart -k` can fail with `OS_REASON_CODESIGNING | Launch Constraint Violation`.

> **This fork: upgrade the laptop with `ops/deploy/macos/deploy-laptop.sh <binary>`, not this recipe.** Under the supervisor it installs the build as the worker and upgrades through the control socket (see the banner). On a LaunchAgent that still runs `serve` directly, it stages beside the live binary, re-signs and renames, restarts the job (with a full bootout and bootstrap when a kickstart is not enough), probes real routes, and rolls back. It never re-renders the plist. `install-daemon` does re-render it: the recipe below resets `--addr`, `--transcripts`, the switch interval and the working directory to what it passes. Since PATCHES §37 it keeps the `EnvironmentVariables` keys it does not write (the remote pool, the Claude socket, reservations); before that it deleted them.

Run from the Subrouter checkout:

```bash
set -euo pipefail

bin="${SUBROUTER_BIN:-$HOME/bin/subrouter}"
label="${SUBROUTER_LABEL:-ai.manaflow.subrouter}"
service="gui/$(id -u)/$label"
health_url="${SUBROUTER_HEALTH_URL:-http://127.0.0.1:31415/_subrouter/health}"
backup="$bin.backup-$(date +%Y%m%d-%H%M%S)"
next="$(mktemp "$bin.next.XXXXXX")"
smoke_log="${TMPDIR:-/tmp}/subrouter-upgrade-smoke.log"

rollback() {
  if [ -x "$backup" ]; then
    "$backup" install-daemon \
      --addr 127.0.0.1:31415 \
      --sr-switch-interval 10m \
      --working-directory "$PWD"
  fi
}

go build -ldflags=-linkmode=external -o "$next" ./cmd/subrouter
chmod 0755 "$next"
if command -v codesign >/dev/null 2>&1; then
  codesign --force --sign - "$next" >/dev/null
  codesign --verify --verbose=4 "$next"
fi
"$next" help >/dev/null
curl -fsS "$health_url" >/dev/null

rm -f "$smoke_log"
"$next" serve --addr 127.0.0.1:31416 --fetch-usage=false --sr-switch-interval 0 >"$smoke_log" 2>&1 &
smoke_pid="$!"
smoke_ok=0
for _ in $(seq 1 40); do
  if curl -fsS http://127.0.0.1:31416/_subrouter/health >/dev/null; then
    smoke_ok=1
    break
  fi
  sleep 0.25
done
kill "$smoke_pid" >/dev/null 2>&1 || true
wait "$smoke_pid" >/dev/null 2>&1 || true
if [ "$smoke_ok" != 1 ]; then
  cat "$smoke_log" >&2
  exit 1
fi

before_pid="$(launchctl print "$service" | awk '/pid =/ {print $3; exit}')"
before_sha="$(shasum -a 256 "$bin" | awk '{print $1}')"

cp -p "$bin" "$backup"
"$next" install-daemon \
  --addr 127.0.0.1:31415 \
  --sr-switch-interval 10m \
  --working-directory "$PWD"

ok=0
for _ in $(seq 1 80); do
  if curl -fsS "$health_url" >/tmp/subrouter-health.json; then
    ok=1
    break
  fi
  sleep 0.25
done

after_pid="$(launchctl print "$service" | awk '/pid =/ {print $3; exit}')"
after_sha="$(shasum -a 256 "$bin" | awk '{print $1}')"

printf 'before_pid=%s\nafter_pid=%s\nbefore_sha=%s\nafter_sha=%s\nbackup=%s\nhealth_ok=%s\n' \
  "${before_pid:-missing}" "${after_pid:-missing}" "$before_sha" "$after_sha" "$backup" "$ok"
cat /tmp/subrouter-health.json

if [ "$ok" != 1 ]; then
  rollback
  exit 1
fi
if [ "${before_pid:-}" = "${after_pid:-}" ]; then
  echo "subrouter pid did not change" >&2
  rollback
  exit 1
fi
```

Rollback uses the printed backup path:

```bash
set -euo pipefail

backup="<printed-backup-path>"

"$backup" install-daemon \
  --addr 127.0.0.1:31415 \
  --sr-switch-interval 10m \
  --working-directory "$(pwd)"
curl -fsS http://127.0.0.1:31415/_subrouter/health
```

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

The permissioned Unix control socket reports the active generation and the connection count pinned to every draining generation. Browser pages cannot reach this socket or trigger upgrades:

```bash
curl -fsS --unix-socket /var/lib/subrouter/supervisor.sock http://localhost/_subrouter/supervisor-status | jq
```

There is intentionally no drain timeout. A routine upgrade never terminates a worker that still owns a client connection.

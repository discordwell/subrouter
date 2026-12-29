# Production readiness

Use this checklist before putting a shared Subrouter on a tailnet or a public-facing VM.

## Listener

- Bind public/shared servers to the tailnet address or a private network. Avoid raw internet exposure.
- Keep `/_subrouter/health` unauthenticated for liveness checks.
- Use `/_subrouter/ready` for readiness checks. It returns 503 while the process is draining.
- Give each caller a token of its own (`subrouter token mint`): `membership` for turns, `peer` for the daemon of another machine, `import` for adding and removing accounts and nothing else, `admin` for commands. Each has an expiry, and is revoked alone.
- Credential transfer uses authenticated HTTP `GET` and `POST`, never SSH, SCP, or gcloud.

## Linux install

```bash
sudo sr install-systemd
sudo subrouter token mint me --role admin --sessions /var/lib/subrouter/sessions.json
sudo sr install-systemd --addr <private address>:31415
```

The first run makes the service on `127.0.0.1:31415`. The daemon does not listen where other machines reach it while no token is good on it, and `install-systemd` refuses such an address while it has no administrator's.

To give it commands from another machine, mint that machine tokens of its own on the server (`subrouter token mint <machine> --role admin`, and `--role peer` for turns), and add the server there with `sr box add` ([OPERATING.md](../ops/OPERATING.md#give-the-laptop-a-box)).

The settings of the service are in `/var/lib/subrouter/config.json` ([OPERATING.md](../ops/OPERATING.md#settings)). `install-systemd` begins that file and writes `--addr` into it as `listen`. Without `--addr` it keeps the address that the file names, and it keeps the switch interval, the session store and `--extra-args` whenever their flags are omitted, so a binary upgrade changes none of them. When a reinstall changes the listen address, it restarts `subrouter.socket` as well as the service, because an active socket keeps its old address until the socket unit itself restarts. Every other line of `/etc/default/subrouter` that sets a key it does not write (a hand-set `CODEX_HOME`) is carried over as written.

The program goes to `/usr/local/bin`. On a machine that keeps `/usr` as it is, `--install-path /opt/bin/subrouter` names another place. `--user` and `--group` say whose the service and its files are. A later install keeps all three when they are omitted.

### A second service on the same machine

A second Subrouter has a name, an address and accounts of its own:

```bash
sudo sr install-systemd --service second --addr 127.0.0.1:31500
sudo -H -u subrouter env SUBROUTER_STATE_DIR=/var/lib/second /usr/local/bin/sr claude addr work
```

Its settings and logins lie in `/var/lib/second` (`--home` names another folder), its environment file is `/etc/default/second`, and systemd knows it as `second.service`. Give `--service second` again to install it anew, and `SUBROUTER_STATE_DIR=/var/lib/second` to any other `sr` command that is about it. Both services run the one program in `/usr/local/bin`, unless `--install-path` gives the second its own.

`sudo sr cleanup --service second --yes` takes it away and leaves the first alone, and `--purge` deletes its folder too.

## Who renews a Codex login

OpenAI takes each refresh token once. If a state folder is copied to a second server that runs too, both show the same token, and the login ends until somebody signs in again. To guard against that, give each server a name of its own:

```bash
sr config set host_id team-east-1
```

The daemon writes that name into the record of each Codex login that it holds, and into each new one. A daemon or a command with another name, or with none, renews no such login and gives none to Codex with `sr switch`. Its turns go to other accounts, and `sr status` names the host that has the login. `sr config set` puts a mark of the machine behind the name, so a folder that is copied with its `config.json` counts as another host.

- Keep the name. After another one, or none, no claimed login is renewed until the old name is back or the account is signed in again.
- To move an account, stop serving it on the old host and sign it in on the new one with `sr codex add <email>`. That login is the new host's.
- When the whole folder moves to a new machine and the old one is gone, type the same `sr config set host_id` there.
- Without `host_id` nothing is claimed, and a claim that a login has still counts.

## Docker

Use [`deploy/docker/compose.yaml`](../deploy/docker/compose.yaml) for local-account or cmux.com team mode. Both profiles run non-root on a read-only root filesystem, bind loopback by default, and enforce a 256 MiB memory limit. See [`deploy/docker/README.md`](../deploy/docker/README.md).

## Transcripts

Transcript recording is off by default because it stores full request and response payloads and can grow quickly. For a shared server, only enable it with cloud upload and local cleanup:

```bash
sudo sed -i 's|^SUBROUTER_TRANSCRIPTS=.*|SUBROUTER_TRANSCRIPTS=/var/lib/subrouter/transcripts|' /etc/default/subrouter
sudo sed -i 's|^SUBROUTER_TRANSCRIPT_ARGS=.*|SUBROUTER_TRANSCRIPT_ARGS="--transcripts=/var/lib/subrouter/transcripts"|' /etc/default/subrouter
sudo sed -i 's|^SUBROUTER_EXTRA_ARGS=.*|SUBROUTER_EXTRA_ARGS="--transcript-gcs-uri=gs://<bucket>/<prefix> --transcript-gcs-sync-interval=5m --transcript-gcs-sync-timeout=30m --transcript-local-retention=24h --transcript-max-local-bytes=2GiB"|' /etc/default/subrouter
sudo install -d -o subrouter -g subrouter -m 0750 /var/lib/subrouter/transcripts
sudo systemctl restart subrouter
```

That is for a machine of Google's own. For Azure give `--transcript-azure-url` instead, or both ([README](../README.md#server-deployment)). A local file is deleted only once every destination that is set has all of it.

## Draining

Before replacing a process, ask it to drain:

```bash
curl -fsS -X POST http://127.0.0.1:31415/_subrouter/drain
curl -fsS http://127.0.0.1:31415/_subrouter/drain-status
```

Drain mode rejects new proxy sessions but allows active sessions to continue. This is enough for a controlled shutdown, but it does not keep the listener available for new clients while the old process drains.

## Upgrades

Current production-safe behavior:

- SIGTERM/SIGINT switches the process into drain mode.
- The HTTP server waits up to `--shutdown-timeout` for in-flight proxy requests to finish.
- systemd units use `TimeoutStopSec=10min`.
- `subrouter supervise` opens the addresses that `config.json` names and holds the sockets. It copies no byte: each worker accepts on them itself. `sr` gives the daemon its commands over `control.sock` in the state folder, a mode-0600 socket of the active worker that takes no token and no turns. An update starts the next worker, looks at it and only then has it accept, and the old one ends its answers and leaves ([upgrades.md](upgrades.md#supervised-handoff)).
- SIGTERM/SIGINT closes the sockets, and the workers have `--drain-timeout` (default `10m`) and `--worker-stop-grace` (default `2m`) to end their answers.

This fork's deploy scripts put a daemon behind the supervisor and upgrade it: `ops/deploy/macos/` for a Mac ([LAPTOP.md](../ops/LAPTOP.md)) and `ops/deploy/lightsail/` for a Linux box. The move is the last upgrade that restarts the daemon. Later ones replace only the worker.

## Launch checks

Run these before announcing a shared server:

```bash
curl -fsS http://<server>:31415/_subrouter/health
curl -fsS http://<server>:31415/_subrouter/ready
sr box status team
```

These client-side checks are the launch gate. Infrastructure operators can inspect the service journal or Cloud Logging separately, but ordinary users never need shell access to the VM.

### Deployment visibility

`/_subrouter/health` includes a `build` object (version, commit, build time, and
link-time provenance) and hourly
`recovery_counters` per provider. Release builds stamp `origin/main`; binaries
built from a checkout report `local-build`. Upstream's `sr status` rollout and
version-warning block and `sr doctor` version and provenance checks are not
carried in this fork, since a local build would always read as provenance
drift. Compare `/_subrouter/health`'s `build` with the CLI's `sr version` by
hand.

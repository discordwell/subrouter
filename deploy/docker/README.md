# Docker

The image runs as UID 65532 by default on a read-only root filesystem. The Compose launcher uses the invoking non-root UID so private host secret and state files stay readable without broader permissions. Compose binds the proxy to loopback, caps it at 256 MiB and 256 processes, limits the Go heap to 192 MiB (`memory` in `config.json`) for native and WebSocket buffers, and drops Linux capabilities.

The image listens on every address of the container, so it does not start until a token is good on it: a published port cannot expose an open pool. Tokens are made with the image itself, on the same state folder, and each is shown once.

Make the folders and the tokens, then start local-account mode:

```bash
./deploy/docker/init-state.sh
./deploy/docker/compose.sh local build
./deploy/docker/compose.sh local run --rm subrouter-local token mint agents --role membership
./deploy/docker/compose.sh local run --rm subrouter-local token mint me --role admin
./deploy/docker/compose.sh local up -d
```

An agent sends the first token, and whoever adds accounts the second. The settings of the daemon are in `deploy/docker/state/local/config.json` ([the table of settings](../../docs/running.md#settings)).

Import Codex or Claude credentials through the authenticated `GET` and `POST /_subrouter/account-import` flow. The container never needs SSH access or a host credential directory mount.

Team mode reads an existing cmux.com team login from one read-only secret. Copy the config without printing it:

```bash
./deploy/docker/init-state.sh
install -m 0600 ~/.config/subrouter/cloud.json deploy/docker/secrets/team-cloud.json
./deploy/docker/compose.sh team build
./deploy/docker/compose.sh team run --rm subrouter-team token mint agents --role membership
./deploy/docker/compose.sh team up -d
```

The team profile selects team credential storage and the hosted cmux.com API in
memory. This lets it consume a workstation config that still names a loopback
development API or legacy routing mode without modifying the read-only secret.
Set `SUBROUTER_CLOUD_BASE_URL` on the Compose command only when testing another
cmux.com API deployment.

Run one profile at a time because both publish the same loopback port. Use `compose.sh` so the container UID matches the owner of the `0600` files and `0700` directories. To bind another private interface, set `SUBROUTER_BIND_IP` for the launcher. Do not bind a public address without a network firewall.

## A new machine

`./deploy/docker/new-linux.sh <linux build>` sets up two clean Ubuntu containers with a systemd of their own, one with `sr setup` and one with `sr install-systemd`, up to an answered turn. The second gets another service beside the first, and loses it again. The provider is made up, and the containers have no network. `big.yml` runs it each night.

`./deploy/docker/attach-host.sh <linux build>` plays `sr host` between clean Ubuntu containers with a real sshd, through a tunnel and directly: a cut and a silent line, a new token under running turns, restarts, and nothing left after `sr host detach`. It takes about two minutes. `big.yml` runs it too.

## Test runner caches

`./deploy/docker/test.sh`, which `make docker-test` runs, keeps two Docker volumes between runs. `subrouter-test-gomod` holds the downloaded modules, and `subrouter-test-gobuild` holds Go's build cache. When the build cache has more than 6 GB, the next run starts it anew and compiles everything once.

To clear a volume by hand, remove it while no test run uses it. The next run creates it again, empty:

```bash
docker volume rm subrouter-test-gobuild   # the build cache
docker volume rm subrouter-test-gomod     # the modules: needed after go.mod gains a dependency
```

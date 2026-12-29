# ops

Tools for whoever runs subrouter from a clone of this repository, on a Mac and, optionally, a Linux box. The documents for users are in [`docs/`](../docs/README.md).

| Path | What it does |
|---|---|
| `GETTING-STARTED.md` | Has each `claude` and `codex` on a Mac choose the pool or your own login, from a clone. |
| `OPERATING.md` | Day-to-day operation: status and meters, dangerous commands, deploys, peers, held turns, saved resets, troubleshooting. |
| `bin/sr-times` | Says from the log where the time to the first byte of a turn goes: to subrouter, the line or the provider. |
| `bin/sr-triage` | Explains, read-only, why `sr` does nothing. |
| `bin/sr-local-ci` | Runs the Go tests that need a Mac, out of reach of the live pool, the logins and the Keychain. |
| `bin/claude-route` | Switches new Claude Code and Codex launches between the pool and your own login, and turns the daemon's Claude socket on and off. |
| `bin/subrouter-quickstart` | Takes a Mac from nothing to a laptop daemon every client uses, and points no client at it until a separate process has proved a real turn through it. It can peer the laptop with your box. |
| `bin/subrouter-unbrick` | Finds and undoes client settings that point Claude Code or Codex at a daemon that does not answer. |
| `bin/public-scrub --check` | Lists the private values in the repo, by a map of yours that is kept outside it. The hooks use its matcher. |
| `skills/subrouter/` | A Claude Code skill for agents that inspect or operate a subrouter install. `skills/README.md` says how to install it. |
| `skills/revive-workflow-agents/` | A Claude Code skill and `wf_revive.py`: continues workflow agents that died in an outage from their saved transcripts, and starts their runs again without redoing finished stages. The skill also holds the standard prefix for workflow scripts. |
| `hooks/` | Privacy hooks. `pre-commit`, `commit-msg` and `pre-push` refuse a value they find on your machine (account names, tailnet addresses, your email). Install with `git config core.hooksPath ops/hooks`; `hooks/README.md` has the details. |
| `askcheck/` | Fails when the program makes a request in a place that is not on its list, which says for each whom it asks and why. |
| `docscheck/` | Fails when a page here, the front page or `AGENTS.md` names a path, link, setting or route that the tree does not have. |
| `plant/` | Says by machine which test is needed: it plants thousands of small mistakes in a copy of the program and looks who notices each. Linux only. |
| `publiccheck/` | Fails CI on a tailnet address outside the placeholder blocks. It holds no private values. |
| `deploy/macos/activate-laptop-supervisor.sh` | Moves the laptop job under `subrouter supervise` once, and `--rollback` moves it back. |
| `deploy/macos/deploy-laptop.sh` | Deploys a build to this Mac, checks its routes, and rolls back on failure. Under the supervisor it upgrades the worker without a restart. |
| `deploy/macos/rollback-laptop-peer.sh` | Puts the previous laptop build back. |
| `deploy/macos/laptop-deploy-lib.sh` | The route checks, launchd checks, lock and detached run that the laptop scripts share. |
| `deploy/macos/subrouter-watchdog.sh` | Loads the daemon's job again when something unloads it, unless a stop is announced; `hold` and `release` announce one. |
| `deploy/macos/install-watchdog.sh` | Installs, removes and shows the watchdog's own LaunchAgent, `ai.manaflow.subrouter-watchdog`. |
| `deploy/macos/install-standby.sh` | Installs, upgrades, removes and shows the stand-in's own LaunchAgent, `ai.manaflow.subrouter-standby`, which answers the Claude socket from a box while the daemon is gone, and writes its box tokens. |
| `deploy/lightsail/` | Bootstraps your box (Tailscale, the binary, systemd, tokens, the TLS listener) and deploys builds to it with a drain, checks and rollback. `box.py` makes the machine, measures it, chooses its plan and moves it to another. `deploy/lightsail/GUIDE.md` walks an agent through all of it. |
| `deploy/tests/` | Tests for the laptop and box scripts, stand-ins to rehearse the Lightsail guide on (`lightsail_world.py`), the watchdog, the stand-in's installer, the setup tools, `claude-route` and `sr-triage`, and rehearsals against scratch LaunchAgents. |
| `LAPTOP.md` | How to move the laptop under the supervisor, deploy, roll back, and recover. |
| `PATCHES.md` | Every change against upstream and why, by § number, condensed. |
| `KNOWN-ISSUES.md` | What misleads whoever looks inside, what older builds did, and the gaps that each change left. |

## Run the tools

Put `ops/bin` from a detached checkout of `origin/main` on `PATH`. After a deploy, `deploy-laptop.sh` moves that checkout forward to the deployed commit, but only when the commit is on `origin/main`.

## Test

The deploy cases drive scripts that call `launchctl`, kept from the real one by stubs on `PATH`. A stopped plain `go test ./...` in `ops/` on a Mac once left a detached `deploy-laptop.sh` running after its stubs were deleted, and it unloaded the developer's live service (PATCHES §76). The cases now use a label of their own, and a stopped test kills its detached runs. Still, run them in Docker, or on a Mac only in a sandbox. On macOS plain `go test` refuses them, and so does the harness run by itself; with a sandbox named, the harness first checks that the sandbox refuses exec of `launchctl` (PATCHES §76.6).

```bash
deploy/docker/test.sh ops ./deploy/tests           # every deploy case, on Linux in Docker
ops/bin/sr-local-ci deploy                         # the same on this Mac, sandboxed
(cd ops && DEPLOY_TESTS_SANDBOX=1 go test -count=1 ./deploy/tests)    # through go test, each script sandboxed
DEPLOY_TESTS_SANDBOX=1 bash ops/deploy/tests/deploy-scripts-test.sh   # the cases alone, each script sandboxed
bash ops/deploy/tests/rehearse-laptop-supervisor.sh <build-a> <build-b> <scratch-dir>   # real launchd, scratch job
bash ops/deploy/tests/rehearse-watchdog.sh <scratch-dir>        # the watchdog on real launchd, scratch jobs
bash ops/deploy/tests/rehearse-box-handover.sh <old-linux-build> <new-linux-build>   # a box's deploy on real systemd, in a container
bash ops/deploy/tests/rehearse-standby.sh <scratch-dir> <subrouter binary> <token-dir> <config.json>   # the stand-in on real launchd, scratch jobs
deploy/docker/test.sh ops                          # all of ops/ on Linux in Docker
python3 ops/skills/revive-workflow-agents/test_wf_revive.py
node --test ops/skills/revive-workflow-agents/test_wf_prefix.mjs
node --test internal/proxy/pool_ui_page_test.mjs   # the pool board page; go test ./internal/proxy runs it too
```

`ops/` is its own Go module, so `go test ./...` at the repo root does not run the deploy tests. They belong to the big tier (`.github/workflows/big.yml`): with `-short` they are skipped.

The Go suite runs on Linux: at GitHub on each push, and here in Docker with `deploy/docker/test.sh`. Some of it needs a Mac: launchd, codesign, the Keychain, the process table. `ops/bin/sr-local-ci` runs those packages on a Mac that serves a live pool, behind a fence, and names them at its top. The net, `go test ./internal/edge`, has a fence of its own.

Docker on a Mac may share only your home folder with its virtual machine, as Colima does. Keep the checkout there.

## Not here

The §63 code never reached `main` and is not in this repo. The §64 code reached `main` only with the change that ported it on 2026-11-22, after its section was written.

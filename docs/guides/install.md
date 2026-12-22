# Install Subrouter

Build from source when you want what these documents describe. The latest release, `v0.2.0`, is older than `main` and lacks some of its commands: `sr agent`, `sr completion` and the `sr codex <verb>` spellings.

[Getting started](../../ops/GETTING-STARTED.md) is the full tutorial for a Mac, with accounts, clients and a second machine.

## Build from source

You need Go 1.26 or newer. On a Mac, `make build` also needs the Xcode command-line tools:

```bash
git clone https://github.com/discordwell/subrouter.git
cd subrouter
make build
```

This writes `bin/subrouter` and signs it for this Mac. On Linux, build with Go alone:

```bash
CGO_ENABLED=0 go build -o bin/subrouter ./cmd/subrouter
```

The same binary answers to `subrouter`, `sr` and `cx`. The installers below link all three.

## Install the release

On macOS, Linux or a BSD:

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sh
```

The script downloads the latest release of this fork, checks it against the release's `SHA256SUMS`, and installs `subrouter` to `~/bin`, or to `/usr/local/bin` as root, with `sr` and `cx` linked to it. It installs no daemon. `SUBROUTER_VERSION=0.2.0` installs that release, and `SUBROUTER_INSTALL_DIR` changes the directory. Windows binaries are on the [releases page](https://github.com/discordwell/subrouter/releases).

The `subrouter` packages on npm and PyPI are upstream's builds, not this fork's.

## Run it as a daemon on a Mac

Install a LaunchAgent that listens on loopback only:

```bash
./bin/subrouter install-daemon
```

This copies the binary to `~/bin/subrouter`, links `~/bin/sr` and `~/bin/cx` to it, writes `~/Library/LaunchAgents/ai.manaflow.subrouter.plist`, starts the job, and runs:

```bash
~/bin/subrouter serve --addr 127.0.0.1:31415 --sr-switch-interval 10m
```

It does not touch the settings of Claude Code or Codex. Check that it answers:

```bash
curl -fsS http://127.0.0.1:31415/_subrouter/health
```

The answer includes `"ok": true`. Two options change the job:

- `--sr-switch-interval` is how often the daemon reads usage to rank accounts. `0` turns the reads off. `--cx-switch-interval` is its older name.
- `--transcripts ~/.subrouter/transcripts` records every request and answer. It is off by default ([Transcripts](../reference/transcripts.md)).

To serve other machines from this Mac, the daemon needs a tailnet address, an admin token and a proxy token. [Serve over a tailnet](../tailscale.md) has the steps.

`subrouter cleanup` lists what it would remove. `--yes` removes the daemon, and `--purge` also removes the stored logins.

## Run it as a service on Linux

`sr install-systemd` creates a `subrouter` system user, keeps state in `/var/lib/subrouter`, writes `/etc/systemd/system/subrouter.service`, installs `subrouter`, `sr` and `cx` in `/usr/local/bin`, and starts:

```bash
/usr/local/bin/subrouter serve --addr 0.0.0.0:31415 --sessions /var/lib/subrouter/sessions.json --sr-switch-interval 10m
```

That address is reachable from other machines, so give the server two tokens. The proxy token lets a caller spend the pool, and `serve` does not start on such an address without one. The admin token opens the account, session, dashboard and transcript routes:

```bash
PROXY_TOKEN="$(openssl rand -hex 32)"
ADMIN_TOKEN="$(openssl rand -hex 32)"
sudo sr install-systemd --proxy-token "$PROXY_TOKEN" --admin-token "$ADMIN_TOKEN"
sr server add team --url http://100.64.0.1:31415 --proxy-token "$PROXY_TOKEN" --admin-token "$ADMIN_TOKEN" --default
```

[Who may call what](../reference/http-api.md#who-may-call-what) says what each token opens. Add `--transcripts /var/lib/subrouter/transcripts` to record requests and answers.

If upstream's older `switchboard` or `gateway` services exist, `install-systemd` stops and disables them, merges their state into `/var/lib/subrouter`, and keeps their extra `serve` arguments.

For a small Linux server of your own beside a Mac, [`ops/deploy/lightsail/README.md`](../../ops/deploy/lightsail/README.md) builds this fork for the server and installs it with the tokens it needs. [Production readiness](../production.md) is the checklist for a server that several people share. [`deploy/docker/README.md`](../../deploy/docker/README.md) has the containers.

## Install or update a server from your own machine

`sr server install <name>` sets up a registered server and keeps the tokens in step on both sides. It reaches a Google Cloud instance through `gcloud`, and any other machine through SSH:

```bash
sr server add mac-mini --url http://100.64.0.9:31415 --ssh-host worker@mac-mini
sr server install mac-mini
```

On the host it installs this fork's latest release, or the one `--version` names, with `install.sh`. Then it runs `sudo sr install-systemd` on Linux and `sudo sr install-launchd` on macOS.

`install-launchd` writes credentials into a LaunchDaemon that already exists. It writes the tokens to 0600 files owned by the service user, points `SUBROUTER_ADMIN_TOKEN_FILE` and `SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE` at them, and reloads the job. It leaves every other key in the plist alone. This fork has no script that creates the LaunchDaemon.

Do not use it on a machine that the scripts in `ops/deploy/` set up. It rewrites the unit or plist that those scripts wrote.

The `sr server` commands exist only on a machine that holds a `remote.key` file ([Unlock the remote commands](../../ops/GETTING-STARTED.md#unlock-the-remote-commands)).

## Update

- **A release.** Run the install command again.
- **A source build on a Mac.** Run `git pull`, `make build`, and then [`ops/deploy/macos/deploy-laptop.sh bin/subrouter`](../../ops/OPERATING.md#deploy-and-roll-back-the-laptop). It checks the new daemon and puts the old one back if a check fails.
- **A Linux server.** Use [`ops/deploy/lightsail/deploy-box.sh`](../../ops/OPERATING.md#deploy-the-box).

Upstream's `sr update` and `sr rollback` are not part of this fork. `sr version` prints a binary's version, commit and build date. [Upgrades](../upgrades.md) explains what a restart costs and which older builds you must not go back to.

## Turn on tab completion

`sr completion zsh` and `sr completion bash` print a tab-completion script for
`sr` on standard output. The script asks the binary what to offer
(`sr __complete`), so it stays in step with the build you run. It completes
the commands, the Claude and Codex verbs, Claude profile names, Codex accounts
by their login email, and the add options. Server names, `--server` and the
account names a server holds appear only on a machine with `remote.key`, and
those account names only when this machine's daemon peers with that server and
runs a build that publishes them.

For zsh, the macOS shell, save the script in a folder of your own:

```bash
mkdir -p ~/.zfunc
sr completion zsh > ~/.zfunc/_sr
```

Then add these lines at the end of `~/.zshrc` and open a new terminal:

```bash
fpath=(~/.zfunc $fpath)
autoload -Uz compinit && compinit
compdef _sr sr
```

The last line is needed when `compinit` already ran earlier in the file, as it
does when a tool's own completion script calls it. zsh ships a completion for
`surfraw` that also claims the name `sr`. To check yours, run
`print $_comps[sr]` in a new terminal: it prints `_sr`.

Do not write the script to `${fpath[1]}`: on a stock Mac that is
`/usr/local/share/zsh/site-functions`, which does not exist.

For bash, save the script and source it from the file your login shell reads,
`~/.bash_profile` on a Mac, where Terminal starts bash as a login shell:

```bash
sr completion bash > ~/.sr-completion.bash
```

```bash
source ~/.sr-completion.bash
```

If `~/.bash_profile` does not exist yet, creating it stops bash from reading
`~/.profile`. If you have a `~/.profile`, add `source ~/.profile` to the new
file as well.

macOS's `/bin/bash` is version 3.2, where `source <(sr completion bash)`
registers nothing. `eval "$(sr completion bash)"` works there too. On bash 4.1
or later with bash-completion 2, you can save the script as
`~/.local/share/bash-completion/completions/sr` instead. For `subrouter`, run
`subrouter completion zsh|bash` and save the script as `_subrouter` or
`subrouter`.

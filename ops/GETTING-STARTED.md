# Every `claude` and `codex` on the pool, on a Mac

`sr setup` sends plain `claude` and `codex` to the pool ([the front page](../README.md)). This page is for somebody who works from a clone of this repository and wants more: each `claude` and `codex` chooses its way when it starts, the pool or your own login, and Claude Code keeps all of its own features on the pool. No file that a running agent reads is changed, so you can switch back at any time.

You need Go 1.26, the Xcode command-line tools (`xcode-select --install`), Claude Code from its own installer (`~/.local/bin/claude`), and the accounts that you want in the pool. Type everything in Terminal, signed in at the screen and not over ssh. It takes about 30 minutes, most of them browser logins.

## 1. Build it and start it

```bash
git clone https://github.com/discordwell/subrouter.git
cd subrouter
make build
./bin/subrouter install-daemon
echo "export PATH=\"\$HOME/bin:$PWD/ops/bin:\$PATH\"" >> ~/.zshrc
```

`install-daemon` puts the program into `~/bin` and starts it as the LaunchAgent `ai.manaflow.subrouter`. Take that and not `sr setup`, which writes the daemon's address into the clients' own files. Those go before `claude-route`. If you have typed it already, `sr cleanup --yes` puts the files back, and `install-daemon` starts the daemon again.

Open a new window, go back into the clone, and look whether it runs:

```bash
curl -fsS http://127.0.0.1:31415/_subrouter/health
command -v sr claude-route
```

The first says `"ok": true` among other things. The second prints two paths, one in `~/bin` and one in `ops/bin`.

## 2. Add the accounts

Do this before anything points at the daemon. An agent in front of an empty pool fails with every request.

```bash
sr claude addr home
sr codex add you@example.com
sr status
```

Type `addr` and not `add`: `sr claude add` stores a token for a year, which cannot show or use saved resets. [Logins](../docs/logins.md) has the rest. If an account is missing a minute later: `curl -fsS -X POST http://127.0.0.1:31415/_subrouter/reload-accounts`.

## 3. Give Claude Code its socket

Over a Unix socket Claude Code behaves as with Anthropic's own address. One account answers what it asks about its login. Without one it goes without WebFetch:

```bash
sr config set identity home
claude-route socket-on --restart-supervisor
```

The second command restarts the daemon once, checks it, and puts everything back if a check fails. It ends with `DEPLOY OK` and `socket: serving`. `claude_socket` in the health page is `owned_by_supervisor` then, and `control_plane_identity` names the account. Leave that account on this Mac when you move others to a box.

## 4. Point Claude Code and Codex at the pool

```bash
claude-route install
```

This puts two small programs called `claude` and `codex` in front of the real ones, in `~/.claude-route/bin`. They choose the way once, at the start. Until you switch, that is your own login. Open a new window and try it out. This makes some real, tiny requests:

```bash
claude-route test
claude-route check codex
```

The last line of the first counts the results. A check that is skipped counts as neither.

Then switch:

```bash
claude-route pool
claude-route codex pool
```

Agents that run already keep their way, so start them anew. `claude-route off` and `claude-route codex off` switch back. `claude local` starts one on your own login. `claude work` starts one on a certain account.

A pooled Claude Code has no advisor tool, until you type `claude-route advisor on`. [Use claude-route](OPERATING.md#use-claude-route) says what that costs, and what `claude-route flags` does.

## 5. See that it works

```bash
sid=$(uuidgen | tr '[:upper:]' '[:lower:]')
claude -p "Reply with one word: ready" --model haiku --session-id "$sid"
sr status "$sid"
```

Claude says `ready`, and `sr status` names one of your accounts, and why. Inside a chat, `sr status --chat` says it of the chat itself. For Codex, `codex exec --skip-git-repo-check "Reply with one word: ready"` prints the id of its chat near the top.

## Then

- A new build: `git pull && make build && sr update bin/subrouter`. No answer is cut. `sr update previous` goes back. A daemon that runs `serve` without a supervisor, as one from before 27 December 2026 does, gets one by `./bin/subrouter install-daemon`, which restarts it once. [LAPTOP.md](LAPTOP.md) has the deploy scripts.
- A second machine: [Several machines](../docs/machines.md), or [a server on AWS](deploy/lightsail/GUIDE.md).
- Every switch of `claude-route`, the log and the figures: [Operate subrouter](OPERATING.md).

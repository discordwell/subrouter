# A server

This page is for a Linux server that keeps accounts for other machines. [Several machines](machines.md#add-a-box) has the shortest way to one. Here is what that leaves out.

## Install it

```bash
curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sudo sh
sudo sr install-systemd
```

That makes the system user `subrouter`, the folder `/var/lib/subrouter`, the service `subrouter.service` with its socket, and the environment file `/etc/default/subrouter`. The program goes to `/usr/local/bin`. The daemon listens on `127.0.0.1:31415` only.

Type it again at any time. What you gave it before stays, and so does every line in the environment file that you added yourself. The service starts anew then: answers have 7 minutes to end, and new requests wait for that.

| Option | What it does |
|---|---|
| `--addr <address>:31415` | the address for this machine and its private network. One that others reach needs an administrator's token first ([how](machines.md#a-box-that-answers-on-tailscale-alone)) |
| `--extra-args "<words>"` | more words for `subrouter serve`. One that it does not know is refused before anything is written |
| `--install-path /opt/bin/subrouter` | where the program goes, on a machine that keeps `/usr` as it is |
| `--user`, `--group`, `--home` | whose the service and its files are, and where they lie |
| `--service <name>` | a second service beside the first (below) |
| `--replace-legacy` | ends any service called `switchboard` or `gateway`, as Subrouter was before it had its name, and takes over its accounts and its words. Without the option that is done only where `/etc/default/<name>` shows that it is one, by `SWITCHBOARD_EXTRA_ARGS` or `GATEWAY_EXTRA_ARGS`. With `=false` it is never done |
| `--dry-run` | prints the files of the service and writes nothing |

Settings are in `/var/lib/subrouter/config.json` ([the table](running.md#settings)). `sudo sr config` shows and changes them.

To sign in on the server itself, take the daemon's user and folder:

```bash
sudo -H -u subrouter env SUBROUTER_STATE_DIR=/var/lib/subrouter /usr/local/bin/sr claude addr work
```

## Before others can reach it

- Put it on a private network such as Tailscale, or open the address with TLS (`public_listen`). Never give the address without TLS to the internet.
- Give each caller a token of its own, with the smallest [role](machines.md#tokens) that does.
- An address that others reach is refused while nobody has an administrator's token. Do not write one into the file by hand before that: without any token the daemon does not start, and with other tokens alone whoever reaches the address is an administrator.
- `/_subrouter/health` and `/_subrouter/ready` answer without a token, for whoever watches the server.
- Logins travel in requests with a token, and never by ssh or a copy of files.

### A web server or a tunnel in front

A request that says that it was made for another machine needs a token. It says so by `X-Forwarded-For`, `X-Real-IP` or `Forwarded`, which web servers and tunnels write. Without one it gets a 401. Make one for each agent that comes that way: `subrouter token mint <name> --role membership`. Claude Code sends it when it stands in `ANTHROPIC_AUTH_TOKEN`, any other program as `Authorization: Bearer <token>`. Pages and commands need one with `--role admin`.

## A second service on the same machine

A second Subrouter has a name, an address and accounts of its own:

```bash
sudo sr install-systemd --service second --addr 127.0.0.1:31500
sudo -H -u subrouter env SUBROUTER_STATE_DIR=/var/lib/second /usr/local/bin/sr claude addr work
```

Its settings and logins lie in `/var/lib/second` (`--home` names another folder), its environment file is `/etc/default/second`, and systemd knows it as `second.service`. Give `--service second` again to install it anew, and `SUBROUTER_STATE_DIR=/var/lib/second` to any other `sr` command that is about it. Both services run the one program in `/usr/local/bin`, unless `--install-path` gives the second its own.

`sudo sr cleanup --service second --yes` takes it away and leaves the first alone, and `--purge` deletes its folder too.

## Who renews a Codex login

OpenAI takes each renewal of a login once. When a state folder is copied to a second server that runs too, both try, and the login ends. A name for each server guards against that:

```bash
sudo sr config set host_id team-east-1
```

The daemon writes the name into the record of each Codex login that it holds. A daemon with another name, or with none, uses such a login only until it has to be renewed. Then its chats go to other accounts, and `sr status` says which host has the login. The name counts on the machine where you set it, also when `config.json` is copied. Only in a container without a machine ID does it count in each copy: give each its own there. So keep the name, and type it again when the whole folder moves to a new machine. To move one account, sign it in on the new host with `sr codex add <email>`.

## Stop it with care

An update cuts nothing ([Updates](upgrades.md#how-an-update-goes)). Before you stop the machine for another reason, have the daemon take no new chats, and look what still runs:

```bash
sudo subrouter drain
sudo subrouter drain-status
```

`sudo subrouter resume` takes that back. When the service is stopped, its answers have 7 minutes to end.

## Is it well?

```bash
curl -fsS http://127.0.0.1:31415/_subrouter/ready
sudo -H -u subrouter env SUBROUTER_STATE_DIR=/var/lib/subrouter sr status
sudo journalctl -u subrouter -n 50
```

From another machine, `sr box status <name>` shows what it has.

## More

- [Serving other people](hosting.md), each with accounts of their own.
- [Save whole chats](transcripts.md). A file is deleted on the server only once every cloud that is set has all of it.
- [In a container](../deploy/docker/README.md).

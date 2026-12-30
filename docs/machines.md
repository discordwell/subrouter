# Several machines

You can have accounts on several machines and use them as one pool. (`sr server` and `sr remote`, as upstream has them, do what `sr box` and `sr daemon` do.) Three words:

- A **box** is another machine of yours whose daemon has accounts. A small Linux server that is always on is the usual one.
- The **front** is the part of the daemon that takes a chat to the box that has its account.
- A **relay** is the front alone, on a machine that has no accounts.

An account lives on one machine only ([why](logins.md#one-login-one-place)). An agent talks to its own machine, and the front there brings each request to the right box. In everyday work you notice nothing of it.

## What you get

- All accounts are ranked together. A new chat goes to the best one, wherever it is.
- A server goes on when the laptop is closed.
- When a box is away, its chats wait for it as long as their cache lives, an hour at most. Then they go on with an account of another machine. New ones go elsewhere within seconds.
- Only the new part of a long chat crosses the line.

## Add a box

For a small server on AWS, [the guide](../ops/deploy/lightsail/GUIDE.md) does all of this. It is written so that you can give it to your agent. What has been tried of it stands at its top: nobody has gone through all of it on AWS yet.

For any Linux server with systemd:

1. On the server, install the program and the service. It gets a system user of its own, and its folder is `/var/lib/subrouter`.

   ```bash
   curl -fsSL https://github.com/discordwell/subrouter/releases/latest/download/install.sh | sudo sh
   sudo sr install-systemd
   ```

2. Make two tokens for your laptop, one for its chats and one for its commands. Each is shown once, so copy it.

   ```bash
   S=/var/lib/subrouter/sessions.json
   sudo subrouter token mint laptop --role peer --sessions $S
   sudo subrouter token mint laptop-commands --role admin --sessions $S
   ```

3. Open an address that the laptop can reach. It has TLS, with a certificate that the server makes itself. The second line lets the laptop give commands over the internet ([what that means](#commands-for-a-box)); leave it out when both machines are on Tailscale. Then start the daemon anew, and print the pin of its certificate.

   ```bash
   sudo sr config set public_listen 0.0.0.0:31416
   sudo sr config set public_admin true
   sudo sr daemon restart
   sudo subrouter fingerprint --sessions $S
   ```

4. Open port 31416 in the firewall of the server, if it has one. On the laptop, put each token into a file that only you can read, and add the box. It counts within two seconds.

   ```bash
   sr box add server --address https://203.0.113.10:31416 --pin <pin> \
     --token-file chats.token --admin-token-file commands.token
   sr box
   ```

   `sr box` says `yes` under `TURNS` when it has a token for chats, and under `COMMANDS` whether commands get through. `sr status` shows whether the box answers. You can delete the two files then.

5. Give the box accounts: [move one](logins.md#move-an-account-to-another-machine), or sign in to a new one there. After some seconds `sr status` shows them below your own.

   ```bash
   sr claude move work server
   SUBROUTER_CODEX_SERVER=server sr codex add you@example.com
   ```

Take the pin from the server itself and from nowhere else. When another certificate answers there, nothing is sent.

With Tailscale on both machines, add `--near <its Tailscale address>`. It is tried first, with the same port and the same pin, and after 2 seconds without a connection the other address is tried beside it.

### Commands for a box

`sr status` shows the accounts of every box. `sr claude reset`, `sr status <account>` and `sr claude first` find the box that has the account by themselves. A command that adds or removes needs its name: `sr claude remove home --server server`, or `SUBROUTER_CODEX_SERVER=server sr codex remove you@example.com`.

From the internet a box takes such commands only after `sr config set public_admin true` on the box. Over Tailscale it always does. Think about that: whoever has the token for commands can then use up every saved reset on the box, from anywhere, until you take the token back.

### A box that answers on Tailscale alone

A daemon can listen on its Tailscale address in place of `127.0.0.1`, without TLS, since Tailscale encrypts what goes there. Agents on that machine itself do not reach it then. On the server:

```bash
sudo subrouter token mint me --role admin --sessions /var/lib/subrouter/sessions.json
sudo sr install-systemd --addr 100.64.0.9:31415
```

On a Mac it is `subrouter token mint me --role admin`, `sr config set listen 100.64.0.9:31415` and `sr daemon restart`. Either way the address needs an administrator's token first, and `sr` refuses it without one: until one exists, whoever reaches the address would be an administrator.

Give the address as a number and not as a name. It is there before Tailscale can answer for names, and a name can lead anywhere. On the other machine: `sr box add server --address http://100.64.0.9:31415`, with the two token files and no pin. While Tailscale is off there, or its interface has no address in `fd7a:115c:a1e0::/48`, nothing is sent. A Claude login never goes to an address without TLS.

Tailscale decides who reaches the daemon, and not what they may do. Each caller needs a token all the same. `tailscale_access` in `config.json` names people or tags of your tailnet who may give commands without one:

```json
{"tailscale_access": {"users": ["you@example.com"], "tags": ["tag:laptop"]}}
```

## A machine without accounts

Such a machine runs the relay and nothing else. Give it a token of the role `membership`, which is good for chats only. The first line is typed on a box, the others on the machine, with the token in the file:

```bash
sudo subrouter token mint build-7 --role membership --expires 30d --sessions $S
chmod 600 ~/.subrouter-token
subrouter relay --token-file ~/.subrouter-token --box https://203.0.113.10:31416#<pin>
```

With several boxes, name each with a `--box` of its own, because no box passes a chat on. For the token to be good at all of them, each box has to know the others with `--shares-clients`.

Point Claude Code and Codex at `http://127.0.0.1:31415` ([by hand](clients.md#by-hand)). `curl -s 127.0.0.1:31415/_subrouter/health` shows which boxes the relay reaches.

Whoever can use that machine can use the relay, with no token of their own. So run it only where you trust everybody.

### A machine that you reach by ssh

`sr host attach devbox` does all of that from here. It puts the program on `devbox`, gives it a token of its own for 90 days, and starts the relay under systemd or launchd, so it goes on when the line closes. No login goes there. Then `ssh -t devbox '~/.local/bin/sr claude'` works on the pool, and so does `sr codex`.

Where `devbox` reaches your boxes itself, it goes to them and does not need this machine. Its token is then made on the first of them, over ssh, by the name that `sr update --everywhere` uses too. If it reaches none, it goes through an ssh tunnel of this machine, to the accounts here or, if there are none, to your first box, and only while this machine is awake. After a change of network the tunnel is back within about a minute. For that the daemon opens an address on `127.0.0.1` that asks for a token. `--url https://<address>:<port>` names an address of this machine or of a box that `devbox` can reach.

| Command | What it does |
|---|---|
| `sr host attach devbox` | the same again: goes on where it was cut off, brings the build that runs here, and makes a new token before the old one ends |
| `sr host status` | says of each machine whether it reaches the pool, and until when its token is good |
| `sr host watch` | the same every minute, and in cmux beside each workspace there |
| `sr host detach devbox` | ends the token, and takes the relay and the program away |

`devbox` needs `curl`, and your ssh has to get in without a question. Connect once by hand first, so that your ssh knows its key. A tunnel runs without your ssh-agent, so it needs a key that has no passphrase.

After a restart of `devbox` the relay is back by itself where its user may run services while nobody is logged in. `sr host attach` allows that where it can, and says so. Where it can't, `sr claude` or `sr codex` starts the relay there, or you type there once `sudo loginctl enable-linger <user>` and here the same command again.

A new token takes the place of the old one while turns run, and none of them is cut.

The name of the token holds the names of both machines, as in `host-devbox.laptop`. You see it in `subrouter token list` and in the daemon's log, on the box or the machine that made the token. No provider sees it.

`sr host detach` leaves the chats and settings that Claude Code, Codex and `sr` have written on `devbox`, in `~/.claude`, `~/.codex` and `~/.subrouter`. It also leaves the permission to run services after a logout, since other services may need it by then, and says how to end it. On your side the ended token stays in `subrouter token list`, as `revoked`.

## Tokens

| Role | Opens |
|---|---|
| `membership` | chats, and nothing else |
| `peer` | chats, and reading what the accounts have left. For the daemon of another machine |
| `import` | adding and removing accounts, and nothing else |
| `admin` | commands: accounts, resets, stopping. Over an address that is not public it opens chats too |

Each token has a name and an end, 90 days unless you say otherwise. `subrouter token list` shows them, and `subrouter token revoke <name>` ends one from its next request on. On a server both need `sudo` and `--sessions $S`. Give each machine its own, so that you can take one back without the others.

`sr status` and the log name a token that ends within two weeks. To replace one, make another under a new name, give it to the machine (`sr box add server --token-file <file>`), and revoke the old one. Nothing has to be started anew.

On the machine itself no token is needed, unless you set one ([Settings](running.md#settings)).

## Update all of them

`sr update --everywhere` brings the boxes and this machine to one build, over ssh: the first box, then a few, then the rest. It stops where one fails. [Updates](upgrades.md#how-an-update-goes) says how.

## How it works inside

[The front](design/front.md) is one page on how a request travels, and on what happens when a box is silent. [How several machines choose one account](design/offers.md) is one page on the choice.

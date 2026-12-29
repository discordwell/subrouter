# Serving Subrouter over a tailnet

One machine runs the daemon and holds the accounts. Every other machine on the tailnet points its agents at that daemon instead of running its own. This is the shape to use when a pool of provider accounts should be shared by a few people, or by one person across a laptop, a desktop, and a VM, without copying provider credentials onto each of them.

The daemon it installs is the same `subrouter serve` that a loopback install runs. The only difference is `listen` in its `config.json`, and that each caller from another machine has a token.

## The tailnet is not the security boundary

Tailscale decides which hosts can *reach* the port. It does not decide what they can *do* once they reach it, and Subrouter does not treat tailnet membership as authorization.

Once an administrator's token is minted, `authorizeAdmin` trusts exactly one thing implicitly: a loopback peer. Every other caller — including one that is unambiguously on your tailnet, with a valid node key, admitted by your ACLs — must present one to touch `/_subrouter/accounts`, `/_subrouter/transcripts`, `/_subrouter/account-import`, or `/_subrouter/drain`.

That is deliberate, and it is a repaired bug rather than an original design. Tokenless remote admin used to be the silent default: a daemon bound to a tailnet address without an admin token handed every reachable host the full admin surface, including transcripts and account import. So `sr config set listen` refuses an address that other machines reach while the daemon has no administrator's token. `serve` itself takes one that somebody wrote into the file by hand (PATCHES §12, owner decision 8), and every host that can reach it is admin then. It does refuse an address like that while no token at all is good on it, and the public listener does not mount the admin routes, but for named admin tokens with `public_admin`.

Concretely: your ACLs are the second lock, not the first. A tailnet with a permissive `autogroup:member` rule is a normal, sensible tailnet and is still not sufficient on its own.

## Install on macOS

```bash
make build
./bin/subrouter install-daemon
./bin/subrouter token mint me --role admin
~/bin/sr config set listen 100.x.y.z:31415
~/bin/sr daemon restart
```

The token is shown once. It is the credential of whoever runs commands from another machine, and no file on this one holds it.

Bind the **tailnet IP**, not the MagicDNS name. The address is resolved once, at bind time, and a LaunchAgent can start before `tailscaled` has MagicDNS answering; the 100.x address on the interface is ready earlier and does not change. A box's address in `sr box add` is that IP too, unless it is `https`.

## Install on Linux

```bash
sudo sr install-systemd
sudo subrouter token mint me --role admin --sessions /var/lib/subrouter/sessions.json
sudo sr install-systemd --addr 100.x.y.z:31415
```

## Point the clients at it

Each other machine runs a daemon of its own, which has the host as a box. On the host, mint the machine two tokens, and take the pin of the host's certificate if it has a TLS listener (`public_listen`):

```bash
subrouter token mint laptop --role peer
subrouter token mint laptop-commands --role admin
```

On the machine, with each token in a file:

```bash
sr box add pool --address http://100.x.y.z:31415 --token-file turns.token --admin-token-file commands.token
sr box
```

The address is the host's Tailscale IP, since a name can lead anywhere and plain http is encrypted by Tailscale alone. While Tailscale is off on this machine, or its interface has no address in `fd7a:115c:a1e0::/48`, nothing is sent there and chats go to the other accounts. A host with a TLS listener is reached without Tailscale too: give its `https` address and its pin, and the Tailscale IP as `--near`.

Turns go to the host's accounts when they are the better pick, `sr` gives the host commands through the machine's daemon, and `sr box` says whether it takes them. A Claude login goes only to a host known by `https` and its pin (`--pin`).

## What remains loopback-only

`/_subrouter/drain` and `/_subrouter/resume` were refused from any non-loopback peer upstream; in this fork they also take a configured admin credential (an admin token, or a tailnet identity that `tailscale_access` names), because a daemon bound only to its tailnet address has no loopback peer at all, not even a curl on the host itself (`ops/PATCHES.md` §38). A daemon with neither an admin token nor `tailscale_access` keeps them loopback-only: the tokenless fallback does not open them. No resume, from anywhere, undoes the drain SIGTERM begins (409). On the daemon's own machine, `subrouter drain|resume|drain-status` need no token at all. They use the daemon's drain socket, `<state dir>/drain.sock` (`/var/lib/subrouter/drain.sock` under install-systemd). It is a mode-0600 Unix socket that root and the daemon's user can open, it serves those three routes and the pages that `subrouter status` reads, and it is never on TCP (`ops/PATCHES.md` §38.1).

`/_subrouter/health` stays unauthenticated in both directions so liveness probes work. `/_subrouter/ready` likewise, returning 503 while draining.

## Operating it

Logs are `~/Library/Logs/subrouter.log` and `~/Library/Logs/subrouter.err.log`. The plist sets `KeepAlive`, so a bind that loses the race with `tailscaled` at login does not leave the daemon dead — launchd restarts it until the address is available. The tell is a burst of start/exit pairs in the error log that stops on its own. A burst that *doesn't* stop is a real bind failure: wrong IP, or the Tailscale node changed address.

To replace a token, mint another under a new name and revoke the old one. Neither needs a restart. Clients fail closed and loudly on a stale token — a 401 on the admin endpoints, not a silent downgrade to unauthenticated.

## Before you expose one

[docs/production.md](production.md) is the checklist — listener, tokens, credential transfer, drain behaviour. This document covers the topology and the install; that one covers whether the result is fit to leave running.

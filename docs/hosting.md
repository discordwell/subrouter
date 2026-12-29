# Serving other people

This page is about parts that the original project built for its own service, cmux.com. They are in the program, and all of them are off. The owner's machines do not use them, and tests with made-up providers are all that we have seen of them.

Whether you may serve others from a plan is between you and its provider. With API keys the question does not come up.

## Tenants

One daemon can serve several people who do not see each other. Each has accounts, chats and figures of their own, under `tenants/<id>/` in the folder. Nothing of the server's own serves a tenant: not its accounts, its keys, its Azure or Bedrock, nor its other machines. Their saved resets are never used by themselves. Beside a plan, a tenant's own API keys of Claude and OpenAI wait for the server's setting [`pay_when_plans_are_spent`](providers.md#a-paid-way-out).

```bash
sudo -u subrouter env SUBROUTER_STATE_DIR=/var/lib/subrouter sr tenant create alice   # on the server. Prints the key once
```

No switch is needed for that. A tenant's key begins with `srt_`. It stands in the address, since many programs can change nothing else:

| Program | Address |
|---|---|
| Claude Code | `https://sr.example.com/t/<key>`, and the key as `ANTHROPIC_AUTH_TOKEN` too |
| Codex | `https://sr.example.com/t/<key>/v1` |

So the address is a secret, and has to stay out of logs. The key is also taken as a Bearer token or in `x-api-key`. An unknown one gets a 401. The server keeps only a hash of each, in `tenants.json`.

The `https://` comes from a web server in front, which hands on to the private address. With Caddy that is the whole of it:

```text
sr.example.com {
    reverse_proxy 127.0.0.1:31415
}
```

**From the first tenant on, the server trusts nobody for the place that they come from,** since whoever comes through the web server looks like the machine itself. So without a tenant's key each chat needs a token (`subrouter token mint <name> --role membership`), and each command an administrator's (`--role admin`). There is nothing to set for this. On the server itself `sr` needs none, and neither does Claude Code on the [socket](clients.md#claude-code-over-a-socket). Other agents there that use the server's own accounts send the `token` of `config.json` (`sr config set token --from <file>`, then start them again). `--allow-unauthenticated-proxy` takes this protection away, so leave it off.

`sr tenant key create` and `sr tenant key revoke` give a tenant another key and end one. With `--stack-legacy-key-grace 720h` a key that a Stack team got before such keys named their rights opens everything of that team, for 30 days from the first start with it.

### Work on somebody's server

Whoever has a tenant's key and `sr` types two lines, and needs no daemon of their own:

```bash
sr server add team --url https://sr.example.com --tenant-key <file>
sr server use team
```

`sr codex`, `sr claude`, `sr status`, `sr list`, `sr add-key`, and `sr codex add` and `remove` then work in their place on that server. A Claude login is made here with `sr claude addr work` and goes there with `sr claude move work team`. `sr claude remove work --server team` removes it. `sr server use local` ends all that.

Not to be had there: `sr plot`, `sr stats`, `sr errors`, `sr status --why`, and `first` and `reset` with an account.

### Members who bring their own machine

`--sharing-policy` is for a server that lends a team's logins to the daemons of its members, which then call the provider themselves. It says how many of them may share one account: six addresses in 30 days, and one at a time, until ten minutes after its last request. It refuses nobody until you start the server with `--multi-tenant --sharing-policy enforce`. With `--multi-tenant` alone it is `observe`, which only logs `machine sharing decision` with what it would have refused. `off` does not even count. Each team has a record of its own, `machine-bindings.json` in its folder. A laptop that moves to another network counts as another machine, as it does for the provider.

## Short permissions for a sandbox

`POST /internal/v1/session-leases` gives a program in a sandbox a token for one chat, one account and one model. It is good for 15 minutes and can be renewed. It opens answers of that account and nothing else. No login of a provider reaches the sandbox. With `serve --require-session-leases` nothing goes through without one. They live in memory, so a new start ends them all.

From another machine the call needs an administrator's token. `internal/proxy/session_lease.go` has the fields.

## Logins of a team at cmux.com

`sr login`, `sr team`, `sr account` and `sr storage team` belong to the service of cmux.com, which keeps the logins of a team and lends them out. Nothing of that service is in this repository. [Team vault with local egress](local-egress.md) says how it works and how to begin. `sr storage local` is the way back, and what `sr setup` chooses on a new machine.

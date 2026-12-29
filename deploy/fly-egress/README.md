# Exits for Codex in other regions, on Fly.io

OpenAI serves each model from pools in several regions. When the one near you says that it is at capacity (`server_is_overloaded`, 408 or 5xx), another often has room for the same account at the same moment. Subrouter then sends the turn again, on the same account, through an HTTP CONNECT proxy in another region. These machines are such proxies. They hold no login, and store nothing but their own place on your tailnet.

- One Fly app, and in each region that you name one `shared-cpu-1x` machine with 256 MB and a volume of 1 GB. Fly charges you for each.
- Each machine joins your tailnet as `fly-egress-<region>` with `tag:egress`, and tinyproxy listens on its tailnet address alone. It has no Fly service, so nobody reaches it from outside. It connects to port 443 of `chatgpt.com` and `*.openai.com`, and nowhere else.

You need `fly`, `jq`, a tailnet with MagicDNS, and `tailscale` on the machine that runs Subrouter.

## Set it up

1. Give your tailnet the tag, and Subrouter's machine the way there, in the policy file:

   ```json
   "tagOwners": {"tag:egress": ["autogroup:admin"]},
   "grants": [{"src": ["<your machine or its tag>"], "dst": ["tag:egress"], "ip": ["tcp:3128"]}]
   ```

2. Build the image: `FLY_EGRESS_APP=<a name of your own> ./fly-egress.sh build`. Keep that variable for all steps.
3. Make a key at Tailscale that is reusable, pre-approved, tagged `tag:egress` and ends within a day. It is for the first join only:

   ```bash
   read -rs KEY && printf 'TS_AUTHKEY=%s\n' "$KEY" | fly secrets import -a "$FLY_EGRESS_APP" --stage
   ./fly-egress.sh up fra nrt gru
   ./fly-egress.sh status
   ```

   Once `status` shows them on the tailnet, revoke the key and run `fly secrets unset TS_AUTHKEY -a "$FLY_EGRESS_APP" --stage`. A machine that starts again keeps its name and address, which lie on its volume.

4. On Subrouter's machine, `./fly-egress.sh proxies` prints the exits as Subrouter reads them. Put that into the environment of the service, which on Linux is `/etc/default/subrouter`, and start it anew when nobody works:

   ```bash
   SUBROUTER_CODEX_EGRESS_PROXIES=http://fly-egress-fra:3128,http://fly-egress-gru:3128,http://fly-egress-nrt:3128
   ```

Any other HTTP CONNECT proxy does as well. One that wants a password must be `https`.

## What Subrouter does with them

- A turn goes out by your own line first. Only a failure for want of room sends it on, never a spent plan or a refused login, which would be the same everywhere.
- `SUBROUTER_CODEX_EGRESS_MAX_ATTEMPTS` (4) is how many exits one turn tries. One that has just failed rests for a minute for that model.
- A chat that an exit has served stays with it. The daemon remembers that by the exit's place in the list, so put new ones at the end.
- The log says `serving codex via regional egress`, with the exit. `/_subrouter/health` has the exits that count as `codex_egress`.

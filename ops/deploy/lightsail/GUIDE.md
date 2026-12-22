# Set up, measure and resize a box on Lightsail

This guide is written for a coding agent. Follow it from the top to give the person you work for one or two subrouter boxes on AWS Lightsail, each on the plan that fits its load. Steps 1 to 7 set a box up. Steps 8 to 11 measure it and move it to a bigger or smaller plan, and back.

A box is a small Linux machine that runs a second subrouter daemon. It stays on while the laptop comes and goes. The laptop's daemon ranks the box's accounts beside its own and sends turns to them.

Run every command from the root of this repository. The examples use a box named `box` in `us-east-1`. Put your own name and region in their place, and the addresses that your run prints. A `bash` block is a command. The `text` block after it is what you should see, with `<...>` where a value differs. If you see something else, stop and read [When a step fails](#when-a-step-fails).

## Rules that hold throughout

- **One login lives on one daemon.** A login's refresh token changes each time it is used, and the old one is dead from then on. Two daemons that hold one login log each other out, and only a person at a browser can repair that. Never copy `/var/lib/subrouter` by hand, and never start a daemon on a machine that `box.py` has moved a box away from.
- **Ask the person first** before you create anything, since it costs money each month, and before you delete anything. They also have to open the Tailscale link in step 4 and do every browser login.
- **Keep tokens out of your output.** Step 4 writes them to a file that only the person can read, and later steps read them from there. Do not print that file.
- **Run a command again after a failure.** Every `box.py` command looks at what is there and does only what is missing.
- **Run a long command in the background**, with its output in a file, if your shell tool has a time limit. `create`, `resize` and `back` wait for AWS.

To try all of this first with no AWS account, see [Rehearse](#rehearse).

## 1. Check the laptop

The laptop needs a working subrouter ([Get started](../../GETTING-STARTED.md)), Go, Python 3, the AWS CLI with a login, an ssh key, and Tailscale with the person signed in.

```bash
aws sts get-caller-identity
go version
tailscale status
ls ~/.ssh/id_ed25519.pub
sr claude list
```

```text
"Arn": "<...>"
go version go1.<...>
100.<...>
<...>/.ssh/id_ed25519.pub
```

The AWS user needs the permission `lightsail:*`. With no ssh key, make one with `ssh-keygen -t ed25519 -N '' -f ~/.ssh/id_ed25519`. If the person's key has another name, add `--key <path>` to `create` in step 3. A key with a passphrase must be loaded with `ssh-add`, because the scripts cannot type it.

## 2. Choose a plan

Go by the average number of requests a second over the busiest day, not by the plan's processor count:

| Requests a second | Plan | $ a month | Sustained cores | Sustained Mbit/s each way | Memory |
|---|---|---|---|---|---|
| up to 2.5 | `small_3_0` | 12 | 0.4 | 128 | 2 GB |
| up to 2.5, and short of memory | `medium_3_0` | 24 | 0.4 | 256 | 4 GB |
| up to 3.8 | `large_3_0` | 44 | 0.6 | 512 | 8 GB |
| up to 10 | `xlarge_3_0` | 84 | 1.6 | 1,024 | 16 GB |
| up to 20 | `2xlarge_3_0` | 164 | 3.2 | 2,048 | 32 GB |

If you do not know the number, take `small_3_0`. One evening, 21 machines full of coding agents made 8 requests a second on one box. Step 8 measures the real number, and a move takes about a minute of downtime.

- The plan's page shows 2 processors for each of the first three rows. The numbers here are what AWS lets a plan use all day. A plan can go above them for a while, on credit.
- Do not use `nano_3_0` or `micro_3_0`. On 1 GB, a daemon in use was killed for memory five times in half an hour.
- Two small boxes sustain 0.8 cores for $24, more than one `large_3_0` for $44. The accounts are then split over two machines.

`box.py` makes the same choice from any number:

```bash
ops/deploy/lightsail/box.py choose --requests 2
```

```text
2.0 requests a second, at what they cost on one busy box:
  with a quarter to spare it needs 0.31 cores all day, 42.5 Mbit/s, 1.25 GB of memory and 12.5 GB of disk
  * small_3_0           12    0.4     128       2    60  fits
next: box.py create <box> --plan small_3_0 --region <region> --check
```

## 3. Make the machine

Pick the region nearest to the person. Every request goes there and back. First look at what the command would do:

```bash
ops/deploy/lightsail/box.py create box --plan small_3_0 --region us-east-1 --check
```

```text
small_3_0: $12 a month in us-east-1a. It sustains 0.4 cores and 128 Mbit/s, with 2 GB of memory.
It would do this:
[1/4] Make the instance box on small_3_0, with ubuntu_24_04
[2/4] Give it a static address, box-ip
[3/4] Close its firewall to everything but ssh
[4/4] Wait for ssh, then add swap
Checked. Nothing was changed
```

Tell the person the price and ask. After a yes:

```bash
ops/deploy/lightsail/box.py create box --plan small_3_0 --region us-east-1
```

```text
[1/4] Make the instance box on small_3_0, with ubuntu_24_04
       made. It runs Ubuntu
[2/4] Give it a static address, box-ip
       203.0.113.10
[3/4] Close its firewall to everything but ssh
       port 22 is open, and nothing else
[4/4] Wait for ssh, then add swap
       ssh answers. Added: 3 GB of swap
box is ready for push-box.sh bootstrap --host box-public
```

Note the static address. The box keeps it through every resize. `create` wrote an ssh alias, `box-public`. Let ssh read it, and check:

```bash
mkdir -p ~/.ssh && touch ~/.ssh/config
grep -q 'subrouter/boxes' ~/.ssh/config || { printf 'Include ~/.config/subrouter/boxes/*.ssh_config\n\n'; cat ~/.ssh/config; } > ~/.ssh/config.new
[ ! -s ~/.ssh/config.new ] || cat ~/.ssh/config.new > ~/.ssh/config; rm -f ~/.ssh/config.new
ssh box-public 'echo it answers'
```

```text
it answers
```

## 4. Install subrouter on it

Build this repository for the box. Do not install upstream's release, which lacks a guard that this script checks for.

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/subrouter-linux ./cmd/subrouter
grep -a -c 'refusing to bind' /tmp/subrouter-linux
```

```text
1
```

Any number from 1 up is right. Now start the installation in the background. It stops at a link that the person has to open:

```bash
umask 077
SUBROUTER_PUBLIC_PORT=31416 SUBROUTER_BOX_NAME=box nohup ops/deploy/lightsail/push-box.sh bootstrap \
  /tmp/subrouter-linux --host box-public > ~/.config/subrouter/boxes/box.bootstrap 2>&1 < /dev/null &
for i in $(seq 90); do grep -o 'https://login.tailscale.com/[^ ]*' ~/.config/subrouter/boxes/box.bootstrap && break; sleep 2; done
```

```text
https://login.tailscale.com/<...>
```

Give the person the link. It adds the box to their tailnet, with the name `box`. The installation goes on when they have opened it:

```bash
for i in $(seq 90); do grep -q '^== done' ~/.config/subrouter/boxes/box.bootstrap && break; sleep 2; done
grep -E 'tailnet address|healthy|confirmed|^== done|bootstrap:' ~/.config/subrouter/boxes/box.bootstrap
```

```text
    tailnet address: 100.<...>
    healthy after <...>s
    confirmed: admin port 31415 is bound to 100.<...> only
    confirmed: public API port 31416 is listening
== done
```

A line that starts with `bootstrap:` is a failure and says why. Run the installation again after you fix it. It keeps the tokens it made. No link appears when the box is on the tailnet already.

Note the tailnet address. Now the laptop can reach the daemon:

```bash
curl -fsS http://100.64.0.10:31415/_subrouter/health
```

```text
  "ok": true<...>
```

## 5. Register it on the laptop

`sr` hides its server commands until the laptop has a key file. Make it:

```bash
ops/bin/subrouter-remote-key
```

```text
wrote <...>/.subrouter/codex/remote.key
Remote is on here from the next `sr` call.
```

`Nothing to do` is right as well. Then do what its last lines say: the laptop's daemon reads the key when it starts, so it needs one restart. Tell the person before you restart it, since every agent on the laptop uses it.

The next command takes the box's `sr server add` line from the file of step 4 and runs it unseen:

```bash
awk '/^  sr server add/{p=1} p{print} p && /account-import-token/{exit}' ~/.config/subrouter/boxes/box.bootstrap | sh
```

```text
Added server: box
```

## 6. Give it accounts

The box starts with none. Move them from the laptop one at a time, and begin with the one that has the least of its week left. Ask the person which accounts should live on the box. Leave the one that `claude-route status` names as the identity on the laptop. No Claude Code may be running on the profile itself ([Move accounts to the box](../../OPERATING.md#move-accounts-to-the-box)).

```bash
sr claude move work box
```

```text
Moved "work" to box. box is now its only owner.
```

A failed move leaves the account on the laptop. Run the same command again. For a Codex account, the person signs in on the box directly: `SUBROUTER_CODEX_SERVER=box sr codex add <email>`.

## 7. Let the laptop's daemon use it

Over Tailscale the box works now. To keep it in reach when Tailscale is down, open its public port. The daemon answers there with TLS and asks for a token, and it serves no admin route there. Skip this command if everything that uses the box is on the tailnet:

```bash
aws lightsail open-instance-public-ports --region us-east-1 --instance-name box --port-info fromPort=31416,toPort=31416,protocol=TCP
curl -sk https://203.0.113.10:31416/_subrouter/health
curl -sk -o /dev/null -w '%{http_code}\n' https://203.0.113.10:31416/_subrouter/accounts
```

```text
  "ok": true<...>
404
```

Any other number than 404 on the last line means that the port shows an admin route. Close it again: `aws lightsail close-instance-public-ports`, with the same arguments.

Now add the box as a peer. The laptop's daemon checks the box's certificate against the fingerprint. If you left the port closed, use the tailnet address in the `--url`.

```bash
awk '/^Proxy token:/{print $3}' ~/.config/subrouter/boxes/box.bootstrap > ~/.config/subrouter/boxes/box.token
chmod 600 ~/.config/subrouter/boxes/box.token
sr peer add box --url https://203.0.113.10:31416 --token-file ~/.config/subrouter/boxes/box.token \
  --fingerprint "$(awk '/^ +pin:/{print $2}' ~/.config/subrouter/boxes/box.bootstrap)"
```

```text
saved peer box (https://203.0.113.10:31416) in <...>/.subrouter/peers.json
```

The daemon reads that file by itself. `srq pool --remote` now lists the box's accounts, and their turns go through the box. The box is done. For a second box, do steps 2 to 7 again with another name, such as `second`, and other accounts.

## 8. Measure it

Let the box work for a day first. Then:

```bash
ops/deploy/lightsail/box.py measure box
```

```text
measuring box for 60 seconds. Nothing is changed
on small_3_0, $12 a month, with <...> hours of AWS's readings
  requests    <...> a second
  processor   <...> cores now, <...> over the busiest day. The plan sustains 0.4
  burst       <...>% of the credit is left, and <...>% at the lowest
  network     <...> Mbit/s in and <...> out now, <...> in the busiest hour. The plan sustains 128 each way
  held back   AWS held back <...> packets in, <...> out and <...> for their number
  memory      <...> GB used of 2, <...> MB of it in swap, swapping in at <...> kB/s
  waiting     for the processor <...>% of the time, for memory <...>%, for the disk <...>%
  first byte  half of <...> turns within <...> s, 90% within <...> s
  traffic     <...> GB a month at this rate, both ways, of 3072 allowed. AWS would charge for <...> GB
saved. Next: box.py choose box
```

How to read it:

- **Processor.** Compare the busiest day with what the plan sustains. While credit is left, the plan goes above that. The credit holds one day of what the plan sustains. At 0% the box slows down to the sustained number.
- **Held back** counts packets that AWS delayed because the machine was over its network limit. It also counts very short peaks, and it rose on an $84 plan that had far more network than it used. It matters when the busiest hour is near what the plan sustains.
- **Swapping in** above a few hundred kB/s, or waiting for memory, means that the plan is short of memory.
- **First byte** is mostly the provider's own time. Compare it with itself, before and after a move.
- **Traffic.** Both directions use up the allowance. AWS charges only for what goes out beyond it, at $0.09 a GB in the US and Europe. Boxes in one region on the same plan share their allowances. Traffic between two private addresses is free and not counted, and Tailscale uses those between two boxes of one region when it can.

## 9. Choose from the measurement

```bash
ops/deploy/lightsail/box.py choose box
```

```text
box, measured at <...> requests a second:
  with a quarter to spare it needs <...> cores all day, <...> Mbit/s, <...> GB of memory and <...> GB of disk
    plan         $ a month  cores  Mbit/s  memory  disk
```

The line with `*` is the cheapest plan that fits. The last line is the command to run next, or `Nothing to do`.

## 10. Move it to that plan

Lightsail cannot change a machine's plan. `resize` makes a second machine, copies the box to it, stops the daemon on the first and starts it on the second. Bigger and smaller work the same way. The static address, the Tailscale name and address, and the ssh host keys move along, so nothing else has to be told.

First look:

```bash
ops/deploy/lightsail/box.py resize box --plan xlarge_3_0 --check
```

```text
from small_3_0, $12 a month: sustains 0.4 cores and 128 Mbit/s, 2 GB of memory, 60 GB of disk
to   xlarge_3_0, $84 a month: sustains 1.6 cores and 1024 Mbit/s, 16 GB of memory, 320 GB of disk
Steps 1 to 4 stop nothing. From the stop to the start nothing serves: it was 64 and 77 seconds in two moves
It would do this:
[1/10] Make box-2 on xlarge_3_0
[5/10] Stop the daemon on box, after at most 25 seconds for its running turns
[7/10] Start the daemon on box-2
[8/10] Move the static address box-ip
Checked. Nothing was changed
```

Tell the person what it costs. Both machines are paid for until you delete one. If it says that something else also runs on the machine, ask whether to take it along with `--whole-disk`. That copies the disk through a snapshot, which took 21 minutes for 60 GB, and it cannot go to a smaller disk. `--leave-behind` moves only subrouter and Tailscale.

After a yes, do the part that stops nothing:

```bash
ops/deploy/lightsail/box.py resize box --plan xlarge_3_0 --prepare
```

```text
[1/10] Make box-2 on xlarge_3_0
       made, at <...>
[2/10] Open the same ports there, and ssh
       ports <...>
[3/10] Lock the daemon and Tailscale there, then add swap and what the box needs
       locked. Added: 3 GB of swap, Tailscale, the user subrouter
[4/10] Copy the box there while box serves
       <...> MB of state. Nothing was stopped
prepared. box still serves. The same command without --prepare does the rest
```

A new machine starts with almost no burst credit: 0.2% and 0.3% were measured. It earns about 4% in each idle hour. So prepare a few hours ahead, above all when the new plan sustains no more processor than the old one. Such a move makes things slower at first.

Then pick a quiet moment with the person. Turns that run at the stop get 25 seconds to finish, and then they are cut. `--wait 120` gives them two minutes, all of it downtime for others. Run the same command without `--prepare`:

```bash
ops/deploy/lightsail/box.py resize box --plan xlarge_3_0
```

```text
[5/10] Stop the daemon on box, after at most 25 seconds for its running turns
       stopped after <...> seconds
[6/10] Copy what changed since
       copied
[7/10] Start the daemon on box-2
       it answers on its Tailscale address, <...> seconds after the stop
[8/10] Move the static address box-ip
       203.0.113.10 now leads to box-2
[9/10] Ask the box from outside
       https://203.0.113.10:31416/_subrouter/health answers, <...> seconds after the stop
[10/10] Tell your other boxes, and tidy up
       done
box runs on box-2, xlarge_3_0
```

If the last copy fails, the old daemon starts again by itself, and the command says so. Check the result as a client sees it, then measure again after a day:

```bash
curl -fsS http://100.64.0.10:31415/_subrouter/health
ssh box-public 'nproc'
```

```text
  "ok": true<...>
4
```

`nproc` prints the new plan's processors.

## 11. Go back, or clean up

The old machine is still there, locked, with its daemon off. To return to it:

```bash
ops/deploy/lightsail/box.py back box --check
ops/deploy/lightsail/box.py back box
```

```text
[1/10] Start box, the machine it was on before
Checked. Nothing was changed
[4/10] Copy the box there while box-2 serves
[7/10] Start the daemon on box
box runs on box, small_3_0
```

`back` copies the state home first. Never start the old daemon by hand instead: its logins are from before the move, and the box has used them up since. Before the move is finished, `back` undoes it.

When the person is happy with the new machine, ask whether to delete the old one. A stopped machine costs as much as a running one. The last lines of `resize` and `back` print the command. Check first that it names the machine which the box does **not** run on:

```bash
grep '"instance"' ~/.config/subrouter/boxes/box.json
```

```text
"instance": "box"
```

With that answer, the machine to delete is `box-2`:

```bash
aws lightsail delete-instance --region us-east-1 --instance-name box-2
```

```text
"status": "Succeeded"
```

After a deletion there is nothing to go back to, but `resize` can go to any plan again. After `--whole-disk`, delete the snapshot too. It holds the person's logins.

## A box that was made by hand

Give it a static address if it has none. Then tell `box.py` about it, and go on at step 8:

```bash
rm ~/.config/subrouter/boxes/box.json
ops/deploy/lightsail/box.py adopt box --instance box --region us-east-1
```

```text
box is the instance box at 203.0.113.10. Its daemon answers
```

The `rm` is there only because this example has the box on file already. If port 22 is closed to the public, add `--ssh ubuntu@box`, the way you reach it over Tailscale.

## When a step fails

`box.py` prints `STOP:` and the reason, and exits 1. Fix the reason and run the same command again.

| It says | Do this |
|---|---|
| `the last copy failed, so box serves again` | Nothing is lost. Run the same command again. |
| `NOTHING SERVES` | Run the same command again at once. The state is safe on the machine that had it. |
| `may both run the daemon on one state` | Somebody took the lock off one machine. Find out which one serves: `box.json` names it, and its daemon answers at the static address. The message has the commands that lock the other. |
| `refusing to start a second daemon on one state` | The other machine still runs one. Run the same command again, which stops it first. |
| `cannot reach box over ssh` | Check that port 22 is open and that `ssh box-public` works. If the person closed port 22, put `"ssh": "ubuntu@box"` in `~/.config/subrouter/boxes/box.json`. |
| `the daemon on box-2 does not answer` | `ssh box-public 'sudo journalctl -u subrouter -n 50 --no-pager'` says why. `box.py back box` returns to the old machine. |
| `another one is on its way` or `is on its way to` | An earlier move is not finished. Run that command again, or `box.py back box`. |

These cost time once, and the scripts now handle them:

- An ssh connection that is shared (`ControlMaster`) keeps talking to the old machine after the static address has moved. `box.py` never shares one, and each operation names the machine it is meant for.
- A machine made from a snapshot starts everything that ran on the old one, with the same logins and the same Tailscale name. The lock keeps both off.
- nginx may listen on the old private address. The move puts the new one in its files, and in the peers files of your other boxes.
- A stop can wait 10 minutes for a request that hangs. `--wait` bounds it.

## Rehearse

`ops/deploy/tests/lightsail_world.py` stands in for AWS, ssh and the boxes. It needs no account and reaches no network. The scripts themselves are the real ones.

```text
python3 ops/deploy/tests/lightsail_world.py new /tmp/rehearsal
python3 ops/deploy/tests/lightsail_world.py run /tmp/rehearsal '<a command of this guide>'
python3 ops/deploy/tests/lightsail_world.py load /tmp/rehearsal box 8
```

The last one gives the box 8 requests a second to serve, so that step 8 has something to measure.

## Where the numbers come from

| Number | Source |
|---|---|
| Sustained processor of each plan, and the burst credit's size and rate | AWS: [baseline](https://docs.aws.amazon.com/lightsail/latest/userguide/baseline-cpu-performance.html) and [credit](https://docs.aws.amazon.com/lightsail/latest/userguide/cpu-burst-capacity-accrual.html) |
| Sustained network | `aws ec2 describe-instance-types` for `t3.small` to `t3.2xlarge`. Two boxes named their type, `t3.micro` and `t3.small`. For the other plans it is inferred from their size. |
| Traffic and charges | The [Lightsail FAQ](https://aws.amazon.com/lightsail/faq/), under billing |
| 1.0 cores and 137 Mbit/s each way at 8 requests a second | One evening on one box with long conversations, 20 to 30 seconds at a time. A second box used 0.2 to 0.3 cores at 5 to 7 a second. The table goes by the first. |
| 64 and 77 seconds without service | Two moves on 2026-12-22, by hand with the same steps. The static address took 11 and 8 of them. The rest was the stop, the last copy and the start. |

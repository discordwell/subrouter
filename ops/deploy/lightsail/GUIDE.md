# Set up, measure and resize a box on Lightsail

This guide is written for a coding agent. Follow it from the top to give the person you work for one or two subrouter boxes on AWS Lightsail, each on the plan that fits its load. Steps 1 to 7 set a box up. Steps 8 to 11 measure it and move it to a bigger or smaller plan, and back.

A box is a small Linux machine that runs a second subrouter daemon. It stays on while the laptop comes and goes. The laptop's daemon ranks the box's accounts beside its own and sends turns to them.

Run every command from the root of this repository. The examples use a box named `box` in `us-east-1`. Put your own name and region in their place, and the addresses that your run prints. A `bash` block is a command. The `text` block after it is what you should see, with `<...>` where a value differs. An `sh` block is a command too, without a check of its own. If you see something else, stop and read [When a step fails](#when-a-step-fails).

## What has been tried

- **On AWS:** moving a box by hand, twice, on 2026-12-22, with the steps that `resize` takes. The times and loads in this guide are from those two boxes.
- **Not on AWS yet:** `box.py`. It ran against stand-ins for AWS, which fail each of its calls once, and between two containers with a real systemd, ssh, rsync and daemon. Nobody has followed this guide on AWS from its first step to its last either. Two agents that had never seen the project followed it on the stand-ins.

So look at each `--check` before the command itself. If AWS answers something that this guide does not foresee, stop and tell the person.

## Rules that hold throughout

- **One login lives on one daemon.** A login's refresh token changes each time it is used, and the old one is dead from then on. Two daemons that hold one login log each other out, and only a person at a browser can repair that. Never copy `/var/lib/subrouter` by hand, and never start a daemon on a machine that `box.py` has moved a box away from.
- **Ask the person first** before you create anything, since it costs money each month, and before you delete anything. They also have to open the Tailscale link in step 4 and do every browser login.
- **Keep tokens out of your output.** Step 4 writes them to a file that only the person can read, and step 5 reads them from there. Do not print that file.
- **Run a command again after a failure.** Every `box.py` command looks at what is there and does only what is missing.
- **Run a long command in the background**, with its output in a file, if your shell tool has a time limit. `create`, `resize` and `back` wait for AWS.

To try all of this first with no AWS account, see [Rehearse](#rehearse).

## 1. Check the laptop

The laptop needs a working subrouter ([Get started](../../GETTING-STARTED.md)), Go, Python 3, the AWS CLI with a login, an ssh key, and Tailscale with the person signed in. The last command lists the Claude accounts on the laptop.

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
work <...>
```

The AWS user needs the permission `lightsail:*`. With no ssh key, make one with `ssh-keygen -t ed25519 -N '' -f ~/.ssh/id_ed25519`. If the person's key has another name, add `--key <path>` to `create` in step 3. A key with a passphrase must be loaded with `ssh-add`, because the scripts cannot type it.

## 2. Choose a plan

Ask the person two numbers: how many requests a second their agents make as an average over the 24 hours of a busy day, and how many in the busiest hour. Somebody who makes 8 a second for three hours a day averages 1. The average decides about the processor, because a plan saves up a day of credit for busy hours. The busiest hour decides about the network, at 21 Mbit/s for each request a second.

| Requests a second, over the day | In the busiest hour | Plan | $ a month | Sustained cores | Sustained Mbit/s each way | Memory |
|---|---|---|---|---|---|---|
| up to 1.7 | up to 2.4 | `micro_3_0` | 7 | 0.2 | 64 | 1 GB |
| up to 3.5 | up to 4.8 | `small_3_0` | 12 | 0.4 | 128 | 2 GB |
| up to 3.5 | up to 9.7 | `medium_3_0` | 24 | 0.4 | 256 | 4 GB |
| up to 5.3 | up to 19 | `large_3_0` | 44 | 0.6 | 512 | 8 GB |
| up to 14 | up to 39 | `xlarge_3_0` | 84 | 1.6 | 1,024 | 16 GB |
| up to 28 | up to 78 | `2xlarge_3_0` | 164 | 3.2 | 2,048 | 32 GB |

If nobody knows the numbers, take `small_3_0`. Two boxes that serve about 20 machines full of coding agents handled 4 and 10 requests a second on a busy night. Step 8 measures the real number, and a move takes about a minute of downtime.

**Traffic can cost more than the plan.** Tell the person this before you create anything. Each plan includes 2,048 to 7,168 GB a month, and every request uses it twice, on its way in and on its way out. What goes out beyond that costs about $0.09 a GB. Count 9.45 GB out, and as much in, for each hour at 1 request a second. So 8 a second for 66 hours a month is 5,000 GB out and 10,000 GB both ways. For a load that never pauses, on `small_3_0`:

| Requests a second, all month long | GB out | Traffic on top of the plan |
|---|---|---|
| 0.2 | 1,400 | nothing |
| 1 | 6,900 | $620 |
| 2 | 13,800 | $1,240 |
| 8 | 55,200 | $4,970 |

Two real boxes made 1,500 and 3,900 GB a month, both ways together. If the sum is more than the person agreed to, stop and tell them. What lowers it is fewer requests through the box. Accounts that stay on the laptop cost no traffic here.

- The plan's page shows 2 processors for each of the first four rows. The numbers here are what AWS lets a plan use without credit.
- `micro_3_0` has little room in its 1 GB. A box on it was killed for memory five times in half an hour, by a build from before PATCHES §152. The daemon now holds 120 to 330 MB under the same load, but that was measured on a bigger machine. Nobody has gone back to 1 GB since, so read the memory line in step 8 soon after you start.
- Do not use `nano_3_0`. Nothing under 1 GB was tried.
- Two small boxes sustain 0.8 cores for $24, more than one `large_3_0` for $44, and together include as much traffic as one `xlarge_3_0` for $84. The accounts are then split over two machines.

`box.py` makes the same choice from the two numbers. Leave out `--peak` when the load is even:

```bash
ops/deploy/lightsail/box.py choose --requests 1 --peak 8
ops/deploy/lightsail/box.py choose --requests 2
```

```text
1.0 requests a second over the busiest day and 8.0 in its busiest hour, at what they cost on one busy box:
  * medium_3_0          24     +621    0.4     256       4    80  fits
2.0 requests a second over the busiest day and 2.0 in its busiest hour, at what they cost on one busy box:
  with a quarter to spare it needs 0.22 cores all day, 52.5 Mbit/s, 1 GB of memory and 12.5 GB of disk
  * small_3_0           12    +1242    0.4     128       2    60  fits
  traffic is what goes out beyond the plan's allowance in a month that is this busy all the time
next: box.py create <box> --plan small_3_0 --region <region> --check
```

## 3. Make the machine

Pick the region nearest to the person. Every request goes there and back. First look at what the command would do:

```bash
ops/deploy/lightsail/box.py create box --plan small_3_0 --region us-east-1 --check
```

```text
small_3_0: $12 a month in us-east-1a. It sustains 0.4 cores and 128 Mbit/s, with 2 GB of memory.
3072 GB of traffic a month are included, both ways. Each GB that goes out beyond that costs about $0.09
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

Build this repository for the box. A build of upstream lacks a guard that the script checks for.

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
grep -E '^    (tailnet|healthy|confirmed: )|^== done|^bootstrap:' ~/.config/subrouter/boxes/box.bootstrap
```

```text
    tailnet address: 100.<...>
    healthy after <...>s
    confirmed: admin port 31415 is bound to 100.<...> only
    confirmed: public API port 31416 is listening
== done
```

A line that starts with `bootstrap:` is a failure and says why. Run the installation again after you fix it. A run that fails takes back the tokens that it made, and the one that ends well shows both. No link appears when the box is on the tailnet already.

Note the tailnet address. Now the laptop can reach the daemon:

```bash
curl -fsS http://100.64.0.10:31415/_subrouter/health
```

```text
  "ok": true<...>
```

## 5. Tell the laptop of it

The box has a second port, 31416, for the laptop's daemon. It speaks TLS, asks for a token, and must show no admin route. Check that over Tailscale, before anybody else can reach it:

```bash
curl -sk https://100.64.0.10:31416/_subrouter/health
curl -sk -o /dev/null -w '%{http_code}\n' https://100.64.0.10:31416/_subrouter/sessions
```

```text
  "ok": true<...>
404
```

If the last line is not 404, stop and leave the port closed.

Now open the port to the internet, so that the box stays in reach when Tailscale is down on the laptop. If the person wants the box on their tailnet only, skip this command. Further down, use `100.64.0.10` in place of `203.0.113.10`, and leave out `--near`.

```bash
aws lightsail open-instance-public-ports --region us-east-1 --instance-name box --port-info fromPort=31416,toPort=31416,protocol=TCP
curl -sk https://203.0.113.10:31416/_subrouter/health
```

```text
  "ok": true<...>
```

The installation made two tokens for the laptop, one for turns and one for commands. This takes them, and the fingerprint of the box's certificate, from the file of step 4 without showing them:

```bash
(umask 077 && cd ~/.config/subrouter/boxes &&
 awk '/^Turns token:/{print $3}' box.bootstrap > box.token && awk '/^Commands token:/{print $3}' box.bootstrap > box.admin &&
 sr box add box --address https://203.0.113.10:31416 --near 100.64.0.10 --pin "$(awk '/^ +Pin:/{print $2}' box.bootstrap)" \
   --token-file box.token --admin-token-file box.admin)
```

```text
Added box in <...>/.subrouter/config.json. It counts within two seconds, without a restart.
box has no second way in: over Tailscale it takes commands, and at its address public_admin is off there.
```

The second line is right. Turns go to the box by both ways. Commands from the internet are off until the box says otherwise ([Give the laptop a box](../../OPERATING.md#give-the-laptop-a-box)).

## 6. Give it accounts

The box starts with none. Ask the person which accounts should live on it. Move them from the laptop one at a time, and begin with the one that has the least of its week left.

Leave at least one Claude account on the laptop. If `ops/bin/claude-route status` names an identity account, leave that one, because Claude Code's own account calls go through it. If the person has only one Claude account, tell them so and ask before you move it. No Claude Code may be running on the profile itself ([Move accounts to the box](../../OPERATING.md#move-accounts-to-the-box)).

```bash
sr claude move work box
```

```text
Moved "work" to box. box is now its only owner.
```

A failed move leaves the account on the laptop. Run the same command again. Then ask the box which accounts it has:

```bash
sr box status box
```

```text
work<...>
```

For a Codex account, the person signs in on the box directly: `SUBROUTER_CODEX_SERVER=box sr codex add <email>`.

## 7. Check the whole way

Send one short turn of the real Claude Code through the laptop's daemon, and ask where it went:

```sh
sid=$(uuidgen | tr '[:upper:]' '[:lower:]')
sr claude proxy -p 'Reply with one word: ready' --model haiku --session-id "$sid"
sr status "$sid"
```

Claude answers `ready`, and `sr status` names the account and the machine that has it. A new chat goes to the account whose week is lost first, wherever that is. If yours stayed on the laptop, `sr claude first work` sends new chats to `work` first, everybody's. Send the turn again, and take that back with `sr claude first work --off`. When `sr status` says `box`, the box's record, the laptop's daemon and the login on the box are proven together. The box's own log has the turn too:

```sh
ssh box-public "sudo journalctl -u subrouter --since '-10 min' --no-pager" | grep 'proxy request' | grep "$sid"
```

If no turn gets to the box, `sr box` says what its record holds and whether it answers. `sr status` lists its accounts as the laptop sees them.

Two things the box does only when it is told to. Ask the person, and run on the box what they want:

```sh
sudo sr config set start_codex_weeks true   # start a Codex week that has not begun, with one tiny turn
sudo sr config set claim_resets true        # claim a saved reset when the pool is short
```

The box is done. Port 22 stays open, and takes only keys. [Close public SSH](README.md#close-public-ssh) says how to close it. For a second box, do steps 2 to 7 again with another name, such as `second`, and other accounts.

With two boxes, a client machine that has no accounts of its own can go straight to the box that holds its session's account. [`subrouter relay`](../../OPERATING.md#give-a-client-machine-both-boxes) does that. It is on trial.

## Update it

A box takes a new build while it serves. It starts the new one beside the old, which ends its answers. A build that does not come up, that has lost an account, or that does not serve its clients is taken back. For the newest release:

```sh
ssh box-public 'sudo sr update'
```

For a build of your own, made as in step 4:

```sh
sr update --on box-public /tmp/subrouter-linux
```

It says which build serves now, and which served before. `ssh box-public 'sudo sr update previous'` goes back to that one. Update the laptop and the box soon after each other, since they talk to each other: `sr update --everywhere` on the laptop does both, the box first.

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
  burst       <...>% of the credit is left, and <...>% at the lowest<...>
  network     <...> Mbit/s in and <...> out now, <...> in the busiest hour. The plan sustains 128 each way
  held back   AWS held back <...> packets in, <...> out and <...> for their number
  memory      <...> GB used of 2, <...> MB of it in swap, swapping in at <...> kB/s
  waiting     for the processor <...>% of the time, for memory <...>%, for the disk <...>%
  first byte  half of <...> turns within <...> s, 90% within <...> s
  traffic     <...> GB a month at the rate of these hours, both ways, of 3072 included. The rest costs up to $<...>
saved. Next: box.py choose box
```

How to read it:

- **Processor.** Compare the busiest day with what the plan sustains. While credit is left, the plan goes above that. The credit holds one day of what the plan sustains. At 0% the box slows down to the sustained number. When the load has just grown, the busiest day does not show it yet, and the hours that the credit lasts do.
- **Held back** counts packets that AWS delayed because the machine was over its network limit. It also counts very short peaks, and it rose on an $84 plan that had far more network than it used. It matters when the busiest hour is near what the plan sustains.
- **Swapping in** above a few hundred kB/s, or waiting for memory, means that the plan is short of memory.
- **First byte** is mostly the provider's own time. Compare it with itself, before and after a move.
- **Traffic.** Both directions use up the allowance. AWS charges only for what goes out beyond it: $0.09 a GB in the US, Canada and Europe, and more elsewhere. Boxes in one region on the same plan share their allowances. The number is an upper limit, because traffic between two private addresses is free and is in it. If the cost is more than the person agreed to, stop and tell them, as in step 2. A bigger plan includes little more.

## 9. Choose from the measurement

```bash
ops/deploy/lightsail/box.py choose box
```

```text
box, measured at <...> requests a second:
  with a quarter to spare it needs <...> cores all day, <...> Mbit/s, <...> GB of memory and <...> GB of disk
    plan         $ a month  traffic  cores  Mbit/s  memory  disk
```

The line with `*` is the cheapest plan that fits, with its traffic counted. The last line is the command to run next, or `Nothing to do`. It does not go smaller on less than a day of readings.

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

If the last copy fails, the old daemon starts again by itself, and the command says so. Check that the new machine has the accounts:

```bash
ssh box-public 'nproc'
sr box status box
```

```text
4
work<...>
```

`nproc` prints the new plan's processors. Then send a turn of the real Claude Code to the account on the box, as at the end of step 7. Its line in the box's log comes from the new machine now. Measure again after a day.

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

Run `back` once more, and the box goes forward again to `box-2`. `resize` to a plan that the earlier machine has does the same, and makes no third one.

```bash
ops/deploy/lightsail/box.py back box
```

```text
[7/10] Start the daemon on box-2
box runs on box-2, xlarge_3_0
```

When the person is happy with the machine that the box is on, ask whether to delete the other. A stopped machine costs as much as a running one, and a deletion is final. First check the box as at the end of step 10. Then look up which machine is which:

```bash
grep -E '"(instance|previous)"' ~/.config/subrouter/boxes/box.json
```

```text
"instance": "box-2"
"previous": "box"
```

The box runs on `instance`. Delete `previous`, which is `box` here. The last lines of `resize` and `back` print the same command:

```bash
aws lightsail delete-instance --region us-east-1 --instance-name box
```

```text
"status": "Succeeded"
```

After `--whole-disk`, delete the snapshot too, with the command that `resize` printed. It costs money and holds the person's logins. Then look at what is left to pay for:

```bash
aws lightsail get-instances --region us-east-1 --query 'instances[].[name,bundleId,state.name]' --output text
aws lightsail get-static-ips --region us-east-1 --query 'staticIps[].[name,attachedTo]' --output text
aws lightsail get-instance-snapshots --region us-east-1 --query 'instanceSnapshots[].[name,sizeInGb]' --output text
```

```text
box-2<...>xlarge_3_0<...>running
box-ip<...>box-2
```

One machine, one address that is attached to it, and no snapshot. An address that is attached to nothing costs money as well.

After a deletion there is nothing to go back to, but `resize` can go to any plan again.

## A box that was made by hand

Give it a static address if it has none. Then tell `box.py` about it, and go on at step 8:

```bash
rm ~/.config/subrouter/boxes/box.json
ops/deploy/lightsail/box.py adopt box --instance box-2 --region us-east-1
```

```text
box is the instance box-2 at 203.0.113.10. Its daemon answers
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
| `is on its way to` | An earlier move is not finished. Run that command again, or `box.py back box`. |

These cost time once, and the scripts now handle them:

- An ssh connection that is shared (`ControlMaster`) keeps talking to the old machine after the static address has moved. `box.py` never shares one, and each operation names the machine it is meant for.
- A machine made from a snapshot starts everything that ran on the old one, with the same logins and the same Tailscale name. The lock keeps both off.
- nginx may listen on the old private address. The move puts the new one in its files, and in the `config.json` of your other boxes.
- A stop can wait 10 minutes for a request that hangs. `--wait` bounds it.

## Rehearse

`ops/deploy/tests/lightsail_world.py` stands in for AWS, ssh and the boxes. It needs no account and reaches no network. The scripts themselves are the real ones.

```sh
python3 ops/deploy/tests/lightsail_world.py new /tmp/rehearsal
python3 ops/deploy/tests/lightsail_world.py run /tmp/rehearsal '<a command of this guide>'
python3 ops/deploy/tests/lightsail_world.py load /tmp/rehearsal box 8
```

The last one gives the machine `box` 8 requests a second to serve, so that step 8 has something to measure. The stand-ins have no daemon on the laptop, so skip the turns of the real Claude Code in steps 7 and 10.

## Where the numbers come from

| Number | Source |
|---|---|
| Sustained processor of each plan, and the burst credit's size and rate | AWS: [baseline](https://docs.aws.amazon.com/lightsail/latest/userguide/baseline-cpu-performance.html) and [credit](https://docs.aws.amazon.com/lightsail/latest/userguide/cpu-burst-capacity-accrual.html) |
| Sustained network | `aws ec2 describe-instance-types` for `t3.micro` to `t3.2xlarge`. Two boxes named their type, `t3.micro` and `t3.small`. For the other plans it is inferred from their size. |
| Traffic and charges | The [Lightsail FAQ](https://aws.amazon.com/lightsail/faq/), under billing. The GB for each request are the 21 Mbit/s below. The two real months are AWS's readings of the 14 days before 2026-12-22. |
| 0.09 cores and 21 Mbit/s each way for one request a second | AWS's readings of two boxes over ten minutes on 2026-12-22, beside the turns that each handled. The busy one used 0.67 cores and 205 Mbit/s at 9.9 a second, of which it passed 3.9 on. That is 0.07 cores for each. It would be 0.11 if passing a turn on cost nothing. The other box used 0.03 cores and 11 Mbit/s for each. The table takes 0.09 and adds a quarter. |
| 120 to 330 MB for the daemon | One box at about 6 requests a second, with the build of 2026-12-22. |
| 64 and 77 seconds without service | Two moves on 2026-12-22, by hand with the same steps. The static address took 11 and 8 of them. The rest was the stop, the last copy and the start. |

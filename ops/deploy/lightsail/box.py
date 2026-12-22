#!/usr/bin/env python3
"""Make a subrouter box on AWS Lightsail, measure it, choose its plan, and move it to another plan and back.

  box.py create  <box> --plan <plan> --region <region> [--check]   a new machine, ready for push-box.sh bootstrap
  box.py adopt   <box> --instance <instance> --region <region>     a box that was made by hand
  box.py measure <box> [--seconds 60]                              what it uses, and what it is short of
  box.py choose  <box> | --requests <a second, over the busiest day> [--peak <in the busiest hour>]
                                                                   the cheapest plan that carries that
  box.py resize  <box> --plan <plan> [--check | --prepare]         move it to another plan, bigger or smaller
  box.py back    <box> [--check | --prepare]                       move it back to the machine it was on before

ops/deploy/lightsail/GUIDE.md walks through all of it. --check only reads. --prepare does every step that stops nothing. Run a
command again after a failure: each step looks at what is there and does only what is missing.

What it knows of a box is in ~/.config/subrouter/boxes/<box>.json (SUBROUTER_BOXES_DIR moves the folder),
outside the repository: names, addresses and the path of an ssh key, and no secret.

A resize does not change a machine, since Lightsail cannot. It makes a second one, copies the box to it over
their private addresses, stops the daemon on the first, copies what changed, and starts it on the second.
One machine at a time may run the daemon: on_box.py says how a lock on each machine keeps it so, and
start() here refuses unless the other machine has given the state away. The Tailscale identity, the static
address and the ssh host keys move along, so nothing that knows the box needs a change.
"""
import argparse
import datetime
import json
import os
import shlex
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.realpath(__file__))
BOXES = os.path.expanduser(os.environ.get("SUBROUTER_BOXES_DIR") or "~/.config/subrouter/boxes")
BLUEPRINT = "ubuntu_24_04"
SPARE = 1.25  # a plan must carry a quarter more than was measured
LEAST_MEMORY = 1  # GB. Nothing smaller was tried
PER_GB = 0.09  # dollars for each GB that goes out beyond the allowance, in the US, Canada and Europe

# The plans with a public IPv4 address: dollars a month, processors, GB of memory, GB of disk and GB of traffic
# (aws lightsail get-bundles, 2026-12), then what the plan's page leaves out. The share of each processor it
# sustains: docs.aws.amazon.com/lightsail/latest/userguide/baseline-cpu-performance.html. The Mbit/s it sustains
# each way: aws ec2 describe-instance-types for t3.nano to t3.2xlarge, the machines these plans run on.
PLANS = {
    "nano_3_0": (5, 2, 0.5, 20, 1024, 0.05, 32),
    "micro_3_0": (7, 2, 1, 40, 2048, 0.10, 64),
    "small_3_0": (12, 2, 2, 60, 3072, 0.20, 128),
    "medium_3_0": (24, 2, 4, 80, 4096, 0.20, 256),
    "large_3_0": (44, 2, 8, 160, 5120, 0.30, 512),
    "xlarge_3_0": (84, 4, 16, 320, 6144, 0.40, 1024),
    "2xlarge_3_0": (164, 8, 32, 640, 7168, 0.40, 2048),
}
# What one request a second takes, from AWS's readings of 2026-12-22, 09:41 to 09:51Z, on two boxes that serve coding
# agents with long conversations. The busy one handled 9.9 a second, 3.9 of them by passing them on, with 0.67 cores
# and 205 Mbit/s each way: 0.07 and 21. The other took half of that. 0.09 cores is what the busy one would take if
# passing a turn on cost it nearly nothing. A daemon held 0.12 to 0.33 GB at 6 a second, beside a system of 0.3 to 0.5.
CORES_PER_REQUEST, MBIT_PER_REQUEST = 0.09, 21
GB_AT_REST, GB_PER_REQUEST = 0.45, 0.06


class Stop(Exception):
    """Why the command ends here. The message says what was left as it is."""


class Unreachable(Stop):
    pass


def plan(name):
    if name not in PLANS:
        raise Stop("no plan %s. The plans are %s" % (name, ", ".join(PLANS)))
    price, cpus, memory, disk, traffic, share, mbit = PLANS[name]
    return {"name": name, "price": price, "cpus": cpus, "memory": memory, "disk": disk, "traffic": traffic,
            "cores": round(cpus * share, 2), "mbit": mbit}


def extra(p, traffic):
    """Dollars a month for traffic on a plan. Both ways use the allowance up; only what goes out is charged."""
    return PER_GB * min(traffic["out"], max(0, traffic["both"] - p["traffic"]))


def say(text=""):
    print(text, flush=True)


def note(text):
    say("       " + text)


def pause(seconds):
    subprocess.run(["sleep", str(seconds)])


def wait(what, ready, seconds, every=5):
    for _ in range(max(1, seconds // every)):
        got = ready()
        if got:
            return got
        pause(every)
    raise Stop("%s, still not after %d seconds. Run the same command again" % (what, seconds))


# --- a box, as the file outside the repository has it ----------------------------------------------------

def path_of(name, ending="json"):
    return os.path.join(BOXES, "%s.%s" % (name, ending))


def write_private(path, text):
    os.makedirs(BOXES, mode=0o700, exist_ok=True)
    with open(path + ".new", "w") as f:
        os.chmod(f.fileno(), 0o600)
        f.write(text)
    os.replace(path + ".new", path)


def load(name):
    try:
        with open(path_of(name)) as f:
            return json.load(f)
    except FileNotFoundError:
        raise Stop("no box %s in %s. Make it with create, or name one that exists with adopt" % (name, BOXES))


def save(box):
    write_private(path_of(box["name"]), json.dumps(box, indent=2) + "\n")


def aws(box, *args):
    """One Lightsail call. None when it asks for something that does not exist."""
    p = subprocess.run(["aws", "lightsail", *args, "--region", box["region"], "--output", "json"],
                       stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True)
    if p.returncode:
        if "NotFoundException" in p.stderr:
            return None
        lines = [l for l in p.stderr.splitlines() if l.strip()] or ["exited %d" % p.returncode]
        raise Stop("aws lightsail %s: %s" % (args[0], lines[0].strip()))
    return json.loads(p.stdout or "{}")


def static_ip(box):
    got = aws(box, "get-static-ip", "--static-ip-name", box["static_ip"])
    return got and got["staticIp"]


# --- a machine -------------------------------------------------------------------------------------------

class Machine:
    """One Lightsail instance, by name. `via` is a machine that holds a key for this one: in a move the new
    machine reaches the old one over their private addresses, whatever happens to its public ones."""

    def __init__(self, box, name):
        self.box, self.name, self.via, self.known = box, name, None, None

    def info(self, fresh=False):
        """What AWS says of it, asked once: a call takes a second or two, and between a stop and a start nothing serves."""
        if fresh or not self.known:
            got = aws(self.box, "get-instance", "--instance-name", self.name)
            self.known = got and got["instance"]
        return self.known

    def on(self):
        info = self.info()
        if not info:
            raise Stop("there is no instance %s in %s" % (self.name, self.box["region"]))
        if info["state"]["name"] != "running":
            raise Stop("%s is %s. Start it: aws lightsail start-instance --region %s --instance-name %s"
                       % (self.name, info["state"]["name"], self.box["region"], self.name))
        return info

    def ports(self):
        got = aws(self.box, "get-instance-port-states", "--instance-name", self.name)["portStates"]
        return [{k: p[k] for k in ("fromPort", "toPort", "protocol", "cidrs", "ipv6Cidrs", "cidrListAliases") if p.get(k) not in (None, [])}
                for p in got if p["state"] == "open"]

    def set_ports(self, ports):
        aws(self.box, "put-instance-public-ports", "--instance-name", self.name, "--port-infos", json.dumps(ports))

    def running(self):
        return ((self.info() or {}).get("state") or {}).get("name") == "running"

    def routes(self, info):
        """The ways to this machine, best first: an ssh command, and what goes before the remote command. None
        shares a connection: a shared one outlives a moved address, and goes on talking to the machine that had it."""
        plain = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "-o", "ControlMaster=no", "-o", "ControlPath=none",
                 "-o", "ServerAliveInterval=15", "-o", "LogLevel=ERROR"]
        user = self.box["user"]

        def direct(name, address):
            return plain + ["-o", "StrictHostKeyChecking=accept-new", "-o", "UserKnownHostsFile=" + path_of(self.box["name"], "known_hosts"),
                            "-o", "HostKeyAlias=" + name, "-i", os.path.expanduser(self.box["key"]), "%s@%s" % (user, address)]
        if self.via:
            yield (direct(self.via.name, self.via.on()["publicIpAddress"]),
                   "sudo -n ssh -i /root/.ssh/subrouter-move -o BatchMode=yes -o ConnectTimeout=15 -o LogLevel=ERROR "
                   "-o UserKnownHostsFile=/root/.ssh/subrouter-move-known %s@%s " % (user, info["privateIpAddress"]))
        if info.get("publicIpAddress"):
            yield direct(self.name, info["publicIpAddress"]), ""
        if self.box.get("ssh") and self.name == self.box["instance"]:
            yield plain + [self.box["ssh"]], ""

    def op(self, operation, *args):
        """Run one operation of on_box.py there. It carries this machine's private address, so one that
        reaches another machine does nothing."""
        info = self.on()
        command = shlex.join(["sudo", "-n", "python3", "-", info["privateIpAddress"], operation, *map(str, args)])
        why = "it has no address"
        for ssh, hop in self.routes(info):
            with open(os.path.join(HERE, "on_box.py")) as script:
                p = subprocess.run(ssh + [hop + shlex.quote(command) if hop else command], stdin=script,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True)
            if p.returncode == 0:
                return json.loads(p.stdout)
            why = p.stderr.strip()[-600:] or "ssh exited %d" % p.returncode
            if p.returncode not in (255, 3):  # ssh's own failure, and another machine at that address
                raise Stop("%s on %s: %s" % (operation, self.name, why))
        raise Unreachable("cannot reach %s over ssh: %s" % (self.name, why))

    def look(self):
        return self.op("look")

    def answers(self):
        try:
            return self.look()
        except Unreachable:
            return None


def owns(seen):
    """Whether a machine may run the daemon on its state. A new one has no state, whatever its lock says."""
    return seen["lock"] == "this" or (seen["lock"] == "none" and bool(seen["listens"]))


def forget_key(box, old, new):
    """Take the key of a move off the old machine, and then off the new one, which reaches the old one with it.
    The old one may be off or gone by now, and without the new one's half its own opens nothing."""
    try:
        old.op("distrust", box["user"])
    except Stop as why:
        note("%s still knows the key of this move, which is deleted now: %s" % (old.name, why))
    if new:
        new.op("distrust", box["user"])


def start(machine, other):
    """Start the daemon on machine, once the other one is seen to have given the state away."""
    seen = other.look()
    if seen["running"] or owns(seen):
        raise Stop("refusing to start a second daemon on one state: %s %s. A login's refresh token dies when two daemons use it"
                   % (other.name, "runs one" if seen["running"] else "may still start one"))
    machine.op("start")


def learn(box, name, keys=None):
    """Add host keys that a machine may show. With none, forget those of an earlier machine of that name."""
    path = path_of(box["name"], "known_hosts")
    try:
        with open(path) as f:
            lines = f.read().splitlines()
    except FileNotFoundError:
        lines = []
    lines = lines + ["%s %s" % (name, key) for key in keys] if keys else [l for l in lines if l.split()[0] != name]
    write_private(path, "".join(l + "\n" for l in dict.fromkeys(lines)))


def make(machine, on, blueprint=None, snapshot=None):
    """An instance on a plan, running. One that is there already is kept."""
    box = machine.box
    info = machine.info()
    if not info:
        learn(box, machine.name)
        if snapshot:
            aws(box, "create-instances-from-snapshot", "--instance-names", machine.name, "--availability-zone", box["zone"],
                "--instance-snapshot-name", snapshot, "--bundle-id", on)
        else:
            with open(os.path.expanduser(box["key"]) + ".pub") as f:
                key = f.read().strip()
            home = "/home/%s/.ssh" % box["user"]
            aws(box, "create-instances", "--instance-names", machine.name, "--availability-zone", box["zone"],
                "--blueprint-id", blueprint, "--bundle-id", on, "--user-data",
                "mkdir -p %s\necho %s >> %s/authorized_keys\nchown -R %s: %s\nchmod 700 %s\nchmod 600 %s/authorized_keys\n"
                % (home, shlex.quote(key), home, box["user"], home, home, home))
    elif info["state"]["name"] == "stopped":
        aws(box, "start-instance", "--instance-name", machine.name)

    def running():
        got = machine.info(fresh=True)
        return got if got and got["state"]["name"] == "running" and got.get("publicIpAddress") else None
    return wait("%s is not running" % machine.name, running, 300), not info


def snapshot_of(machine, name):
    """A finished snapshot of a machine's disk, made unless it is there."""
    box = machine.box

    def state():
        got = aws(box, "get-instance-snapshot", "--instance-snapshot-name", name)
        return got and got["instanceSnapshot"]
    if not state():
        aws(box, "create-instance-snapshot", "--instance-name", machine.name, "--instance-snapshot-name", name)

    def done():
        got = state()
        if got and got["state"] == "error":
            raise Stop("AWS could not make the snapshot %s. Delete it, then run this again" % name)
        return got and got["state"] == "available"
    wait("the snapshot %s is not finished" % name, done, 3600, every=15)


def give_address(box, machine):
    ip = static_ip(box)
    if not ip:
        aws(box, "allocate-static-ip", "--static-ip-name", box["static_ip"])
        ip = static_ip(box)
    if ip.get("attachedTo") != machine.name:
        if ip.get("isAttached"):
            aws(box, "detach-static-ip", "--static-ip-name", box["static_ip"])
        aws(box, "attach-static-ip", "--static-ip-name", box["static_ip"], "--instance-name", machine.name)
    wait("%s does not have the address %s" % (machine.name, ip["ipAddress"]),
         lambda: machine.info(fresh=True).get("publicIpAddress") == ip["ipAddress"], 120, every=2)
    return ip["ipAddress"]


def is_open(ports, port):
    return any(p["fromPort"] <= port <= p["toPort"] and p["protocol"] in ("tcp", "all") for p in ports)


SSH_ONLY = [{"fromPort": 22, "toPort": 22, "protocol": "tcp"}]


def run_steps(steps, first=0, last=None):
    for i, (title, act) in enumerate(steps):
        if first <= i < (last or len(steps)):
            say("[%d/%d] %s" % (i + 1, len(steps), title))
            act()


# --- create and adopt ------------------------------------------------------------------------------------

def ssh_config(box, address):
    """An ssh alias that works without a question: the host keys that create saw are the ones it trusts."""
    write_private(path_of(box["name"], "ssh_config"),
                  "Host %s-public\n  HostName %s\n  User %s\n  IdentityFile %s\n  HostKeyAlias %s\n  UserKnownHostsFile %s\n"
                  % (box["name"], address, box["user"], box["key"], box["instance"], path_of(box["name"], "known_hosts")))


def create(args):
    try:
        box = load(args.box)
    except Stop:
        box = {"name": args.box, "region": args.region, "zone": args.zone or (args.region or "") + "a", "instance": args.box,
               "static_ip": args.box + "-ip", "user": args.user, "key": args.key, "making": args.plan}
        if not args.region or not args.plan:
            raise Stop("a new box needs --region and --plan")
    machine = Machine(box, box["instance"])
    if not box.get("making"):
        say("%s is made already, on %s. Nothing was changed" % (box["name"], machine.on()["bundleId"]))
        return
    if args.plan and args.plan != box["making"]:
        raise Stop("%s was begun on %s. Finish it with --plan %s, then resize it" % (box["name"], box["making"], box["making"]))
    on = plan(box["making"])
    if not os.path.exists(os.path.expanduser(box["key"]) + ".pub"):
        raise Stop("no ssh key at %s.pub. Make one with ssh-keygen -t ed25519, or name yours with --key" % box["key"])
    if not os.path.exists(path_of(box["name"])) and machine.info():
        raise Stop("an instance named %s exists already. Use another name, or box.py adopt" % machine.name)

    def build():
        info, new = make(machine, on["name"], blueprint=BLUEPRINT)
        note("%s. It runs %s" % ("made" if new else "it is there", info["blueprintName"]))

    def address():
        note(give_address(box, machine))

    def firewall():
        machine.set_ports(SSH_ONLY)
        note("port 22 is open, and nothing else")

    def prepare():
        wait("%s does not answer ssh" % machine.name, machine.answers, 300)
        made = machine.op("ready")["made"]
        note("ssh answers. Added: %s" % (", ".join(made) or "nothing, all of it was there"))
        ssh_config(box, static_ip(box)["ipAddress"])
        del box["making"]
        save(box)

    steps = [("Make the instance %s on %s, with %s" % (machine.name, on["name"], BLUEPRINT), build),
             ("Give it a static address, %s" % box["static_ip"], address),
             ("Close its firewall to everything but ssh", firewall),
             ("Wait for ssh, then add swap", prepare)]
    say("%s: $%d a month in %s. It sustains %s cores and %d Mbit/s, with %s GB of memory."
        % (on["name"], on["price"], box["zone"], on["cores"], on["mbit"], on["memory"]))
    say("%d GB of traffic a month are included, both ways. Each GB that goes out beyond that costs about $%s" % (on["traffic"], PER_GB))
    if args.check:
        return would(steps)
    save(box)
    run_steps(steps)
    say("%s is ready for push-box.sh bootstrap --host %s-public" % (box["name"], box["name"]))


def adopt(args):
    if os.path.exists(path_of(args.box)):
        raise Stop("%s is known already: %s" % (args.box, path_of(args.box)))
    box = {"name": args.box, "region": args.region, "instance": args.instance, "user": args.user, "key": args.key}
    if args.ssh:
        box["ssh"] = args.ssh
    machine = Machine(box, args.instance)
    box["zone"] = machine.on()["location"]["availabilityZone"]
    ips = [ip for ip in aws(box, "get-static-ips")["staticIps"] if ip.get("attachedTo") == args.instance]
    if not ips:
        raise Stop("%s has no static address, and a move would change its address. Attach one first: "
                   "aws lightsail allocate-static-ip, then attach-static-ip" % args.instance)
    box["static_ip"] = ips[0]["name"]
    os.makedirs(BOXES, mode=0o700, exist_ok=True)  # ssh keeps the host key there
    seen = machine.look()
    save(box)
    ssh_config(box, ips[0]["ipAddress"])
    say("%s is the instance %s at %s. Its daemon %s" % (box["name"], args.instance, ips[0]["ipAddress"],
                                                        "answers" if seen["healthy"] else "does not answer"))


# --- measure and choose ----------------------------------------------------------------------------------

def history(box, name, metric, unit, statistic):
    """AWS's hourly readings of the last 14 days, oldest first."""
    now = datetime.datetime.now(datetime.timezone.utc).replace(minute=0, second=0, microsecond=0)
    got = aws(box, "get-instance-metric-data", "--instance-name", name, "--metric-name", metric, "--period", "3600",
              "--start-time", (now - datetime.timedelta(days=14)).strftime("%Y-%m-%dT%H:%M:%SZ"),
              "--end-time", now.strftime("%Y-%m-%dT%H:%M:%SZ"), "--unit", unit, "--statistics", statistic)
    return [p[statistic.lower()] for p in sorted((got or {}).get("metricData", []), key=lambda p: p["timestamp"])]


def busiest_day(hours):
    days = [hours[i:i + 24] for i in range(max(1, len(hours) - 23))]
    return max((sum(d) / len(d) for d in days if d), default=0)


def measure(args):
    box = load(args.box)
    machine = Machine(box, box["instance"])
    on = plan(machine.on()["bundleId"])
    say("measuring %s for %d seconds. Nothing is changed" % (box["name"], args.seconds))
    m = machine.op("measure", args.seconds)
    cores = [v / 100 * on["cpus"] for v in history(box, machine.name, "CPUUtilization", "Percent", "Average")]
    came = history(box, machine.name, "NetworkIn", "Bytes", "Sum")
    went = history(box, machine.name, "NetworkOut", "Bytes", "Sum")
    credit = history(box, machine.name, "BurstCapacityPercentage", "Percent", "Average")
    mem = m["memory"]
    m.update(plan=on["name"], hours=len(cores), cores=round(m["busy"] * on["cpus"], 2), cores_day=round(busiest_day(cores), 2),
             traffic={"both": round(sum(came + went) / max(1, len(came)) * 730 / 1e9), "out": round(sum(went) / max(1, len(went)) * 730 / 1e9)},
             mbit_hour=round(max((v * 8 / 3600 / 1e6 for v in came + went), default=0), 1),
             memory_gb=round((mem["total_mb"] - mem["available_mb"] + mem["swap_used_mb"]) / 1024, 1))
    write_private(path_of(box["name"], "measured.json"), json.dumps(m, indent=2) + "\n")
    say("on %s, $%d a month, with %d hours of AWS's readings" % (on["name"], on["price"], m["hours"]))
    say("  requests    %s a second%s" % (m["requests_per_second"], ", %s of them passed on to another box" % m["passed_per_second"] if m["passed_per_second"] else ""))
    say("  processor   %s cores now, %s over the busiest day. The plan sustains %s" % (m["cores"], m["cores_day"], on["cores"]))
    if credit:
        over = m["cores"] - on["cores"]  # the credit holds a day of what the plan sustains
        say("  burst       %d%% of the credit is left, and %d%% at the lowest%s" % (credit[-1], min(credit),
            ". As busy as now, it lasts %d hours" % (credit[-1] / 100 * 24 * on["cores"] / over) if over > 0 else ""))
    say("  network     %s Mbit/s in and %s out now, %s in the busiest hour. The plan sustains %d each way"
        % (m["mbit_in"], m["mbit_out"], m["mbit_hour"], on["mbit"]))
    say("  held back   AWS held back %d packets in, %d out and %d for their number"
        % (m["held_in"], m["held_out"], m["held_pps"]))
    say("  memory      %s GB used of %s, %d MB of it in swap, swapping in at %d kB/s"
        % (m["memory_gb"], on["memory"], mem["swap_used_mb"], m["swap_in_kb_s"]))
    say("  waiting     for the processor %d%% of the time, for memory %d%%, for the disk %d%%"
        % tuple(100 * m["waits"][k] for k in ("cpu", "memory", "io")))
    first = m["first_byte"]
    if first["turns"]:
        say("  first byte  half of %d turns within %s s, 90%% within %s s" % (first["turns"], first["half"], first["ninety"]))
    if came:
        say("  traffic     %d GB a month at the rate of these hours, both ways, of %d included. The rest costs up to $%.0f"
            % (m["traffic"]["both"], on["traffic"], extra(on, m["traffic"])))
    say("saved. Next: box.py choose %s" % box["name"])


def shortages(p, need):
    return [what for what, have, wants in (("processor", p["cores"], need["cores"]), ("network", p["mbit"], need["mbit"]),
                                           ("memory", p["memory"], need["memory"]), ("disk", p["disk"], need["disk"])) if have < wants]


def choose(args):
    if args.requests is not None:
        r = args.requests
        peak = max(r, args.peak or 0)
        used, now = {"cores": r * CORES_PER_REQUEST, "mbit": peak * MBIT_PER_REQUEST, "memory": GB_AT_REST + GB_PER_REQUEST * peak, "disk": 10}, None
        month = {"both": 2 * r * MBIT_PER_REQUEST / 8000 * 3600 * 730, "out": r * MBIT_PER_REQUEST / 8000 * 3600 * 730}
        say("%s requests a second over the busiest day and %s in its busiest hour, at what they cost on one busy box:" % (r, peak))
    else:
        box = load(args.box)
        try:
            with open(path_of(box["name"], "measured.json")) as f:
                m = json.load(f)
        except FileNotFoundError:
            raise Stop("%s was not measured yet: box.py measure %s" % (box["name"], box["name"]))
        now, day, month = m["plan"], m["hours"] >= 24, m["traffic"]
        # The burst credit holds a day of what the plan sustains, so a day's average is what has to fit.
        # Network credit is gone in minutes, so there it is the busiest hour. Without a day of readings, the sample counts too.
        used = {"cores": m["cores_day"] if day else max(m["cores_day"], m["cores"]),
                "mbit": m["mbit_hour"] if day else max(m["mbit_hour"], m["mbit_in"], m["mbit_out"]),
                "memory": m["memory_gb"], "disk": m["disk_used_gb"]}
        say("%s, measured at %s requests a second:" % (box["name"], m["requests_per_second"]))
    need = {k: round(v * SPARE, 2) for k, v in used.items()}
    need["memory"] = max(need["memory"], LEAST_MEMORY)
    say("  with a quarter to spare it needs %s cores all day, %s Mbit/s, %s GB of memory and %s GB of disk"
        % (need["cores"], need["mbit"], need["memory"], need["disk"]))
    say("    plan         $ a month  traffic  cores  Mbit/s  memory  disk")
    fits = [p for p in map(plan, PLANS) if not shortages(p, need)]
    # Without a box nobody knows the month's traffic, and the plan's own price decides.
    pick = min(fits, key=lambda p: p["price"] + (extra(p, month) if now else 0), default=None)
    for p in map(plan, PLANS):
        short = shortages(p, need)
        say("  %s %-12s %9d  %+7.0f  %5s  %6d  %6s  %4d  %s%s" % (
            "*" if p == pick else " ", p["name"], p["price"], extra(p, month), p["cores"], p["mbit"], p["memory"], p["disk"],
            "short of " + ", ".join(short) if short else "fits", ", is now" if p["name"] == now else ""))
    say("  traffic is what goes out beyond the plan's allowance in a month %s" % ("like the measured hours" if now else "that is this busy all the time"))
    if not pick:
        say("no plan here carries that. Split the accounts over two boxes")
    elif pick["name"] == now:
        say("%s is right. Nothing to do" % now)
    elif now and not day and pick["price"] < PLANS[now][0]:
        say("only %d hours of readings, too few to go smaller. Measure again when it has served for a day" % m["hours"])
    elif now:
        say("next: box.py resize %s --plan %s --check" % (args.box, pick["name"]))
    else:
        say("next: box.py create <box> --plan %s --region <region> --check" % pick["name"])


# --- resize and back -------------------------------------------------------------------------------------

class Move:
    """A box on its way from one machine to another: src is the one box["instance"] names, dst is move["to"].

    The locks on the two machines say how far it is, whatever run did it:
      src owns the state   it serves; everything up to `stop` may be done again
      neither owns it      src has stopped; copy the rest and start dst
      dst owns it          dst serves; what is left is the address and the tidying
    """

    def __init__(self, box, seconds):
        self.box, self.seconds = box, seconds
        self.src, self.dst = Machine(box, box["instance"]), Machine(box, box["move"]["to"])
        self.on = box["move"]["plan"]
        self.stopped_at, self.taken = None, False
        going = "Start %s, the machine it was on before" % self.dst.name if box["move"]["back"] else \
            "Make %s on %s from a snapshot of %s" % (self.dst.name, self.on, self.src.name) if box["move"]["whole_disk"] else \
            "Make %s on %s" % (self.dst.name, self.on)
        self.steps = [
            (going, self.make),
            ("Open the same ports there, and ssh", self.firewall),
            ("Lock the daemon and Tailscale there, then add swap and what the box needs", self.ready),
            ("Copy the box there while %s serves" % self.src.name, self.first_copy),
            ("Stop the daemon on %s, after at most %d seconds for its running turns" % (self.src.name, seconds), self.stop),
            ("Copy what changed since", self.last_copy),
            ("Start the daemon on %s" % self.dst.name, self.take_over),
            ("Move the static address %s" % box["static_ip"], self.address),
            ("Ask the box from outside", self.ask),
            ("Tell your other boxes, and tidy up", self.tidy)]

    PREPARE, STOP, START = 4, 4, 6  # the steps that stop nothing, and where a move goes on that got further

    def far(self):
        """The first step a run has to do."""
        d = self.dst.answers() if self.dst.running() else None
        self.taken = bool(d) and owns(d)
        if self.taken:
            self.src.via = self.dst
            s = self.src.answers() if self.src.running() else None
            if s and owns(s):
                raise Stop("%s and %s may both run the daemon on one state. Nothing was done. Decide which one serves, and on the other: "
                           "echo held | sudo tee /etc/subrouter-machine, then sudo systemctl stop subrouter.socket subrouter.service tailscaled"
                           % (self.src.name, self.dst.name))
            return self.START
        if d and d["lock"] in ("held", "another"):
            self.src.via = self.dst
        return 0 if owns(self.src.look()) else self.STOP

    def make(self):
        self.src.op("own")
        snapshot = None
        if self.box["move"]["whole_disk"] and not self.dst.info():
            snapshot = self.dst.name + "-disk"
            note("a snapshot of 60 GB took 21 minutes. %s serves meanwhile" % self.src.name)
            snapshot_of(self.src, snapshot)
        info, new = make(self.dst, self.on, blueprint=self.src.info()["blueprintId"], snapshot=snapshot)
        note("%s at %s" % ("made," if new else "it is there,", info["publicIpAddress"]))

    def firewall(self):
        ports = self.src.ports()
        self.dst.set_ports(ports + ([] if is_open(ports, 22) else SSH_ONLY))
        note("ports %s" % ", ".join(str(p["fromPort"]) for p in self.dst.ports()))

    def ready(self):
        wait("%s does not answer ssh" % self.dst.name, self.dst.answers, 300)
        self.dst.op("hold")
        note("locked. Added: %s" % (", ".join(self.dst.op("ready", "tailscale")["made"]) or "nothing, all of it was there"))

    def first_copy(self):
        s, src, dst = self.src.look(), self.src.info(), self.dst.info()
        # The new machine takes the old one's host keys with the last copy, and is known by either.
        learn(self.box, self.dst.name, s["host_keys"])
        key = self.dst.op("move-key", src["privateIpAddress"], *[k.replace(" ", "~") for k in s["host_keys"]])["key"]
        self.src.op("trust", self.box["user"], dst["privateIpAddress"], key)
        self.src.via = self.dst
        got = self.dst.op("pull", self.box["user"], src["privateIpAddress"], "first")
        self.dst.op("readdress", src["privateIpAddress"], dst["privateIpAddress"])
        note("%d MB of state. Nothing was stopped" % got["state_mb"])

    def stop(self):
        self.stopped_at = time.time()
        got = self.src.op("stop", self.seconds)
        note("stopped after %d seconds%s" % (got["waited"], ", with turns cut" if got["cut"] else ""))

    def last_copy(self):
        try:
            self.dst.op("pull", self.box["user"], self.src.info()["privateIpAddress"], "last")
        except Stop as why:
            try:
                start(self.src, self.dst)
            except Stop as worse:
                raise Stop("the last copy failed: %s\nand %s could not be started again: %s\nNOTHING SERVES. Run the same command again now, or box.py back %s"
                           % (why, self.src.name, worse, self.box["name"]))
            raise Stop("the last copy failed, so %s serves again: %s\nRun the same command again" % (self.src.name, why))
        note("copied")

    def take_over(self):
        if self.taken:
            self.dst.op("start")
        else:
            start(self.dst, self.src)
        note("it answers on its Tailscale address%s" % self.gap())

    def gap(self):
        return ", %d seconds after the stop" % (time.time() - self.stopped_at) if self.stopped_at else ""

    def address(self):
        note("%s now leads to %s" % (give_address(self.box, self.dst), self.dst.name))
        self.src.info(fresh=True)  # it has an address of its own again

    def ask(self):
        seen, ports = self.dst.look(), self.dst.ports()
        if not seen["public_port"] or not is_open(ports, seen["public_port"]):
            if not seen["healthy"]:
                raise Stop("the daemon on %s does not answer. Go back with box.py back %s" % (self.dst.name, self.box["name"]))
            note("no public port is open. Its daemon answers on its Tailscale address")
            return
        url = "https://%s:%d/_subrouter/health" % (static_ip(self.box)["ipAddress"], seen["public_port"])

        def answers():
            p = subprocess.run(["curl", "-sk", "-m", "4", "-o", os.devnull, "-w", "%{http_code}", url], stdout=subprocess.PIPE, universal_newlines=True)
            return p.stdout.strip() == "200"
        wait("%s does not answer" % url, answers, 120, every=1)
        note("%s answers%s" % (url, self.gap()))

    def tidy(self):
        old, new = self.src.info(), self.dst.info()
        for name in sorted(n[:-5] for n in os.listdir(BOXES) if n.endswith(".json") and not n.endswith(".measured.json")):
            if name == self.box["name"] or not old:
                continue
            other = load(name)
            try:
                changed = Machine(other, other["instance"]).op("readdress", old["privateIpAddress"], new["privateIpAddress"])["changed"]
                note("%s: %s" % (name, "new private address in " + ", ".join(changed) if changed else "it does not use the private address"))
            except Stop as why:
                note("%s was not asked (%s). If a file there names %s, put %s in its place" % (name, why, old["privateIpAddress"], new["privateIpAddress"]))
        forget_key(self.box, self.src, self.dst)
        if old:
            self.dst.set_ports(self.src.ports())
        self.box.update(instance=self.dst.name, previous=self.src.name)
        del self.box["move"]
        save(self.box)
        note("done")

    def run(self, prepare_only):
        first = self.far()
        if prepare_only and first >= self.STOP:
            raise Stop("this move is past its preparation: %s has stopped. Finish it without --prepare" % self.src.name)
        if first:
            say("steps 1 to %d were done by an earlier run" % first)
        run_steps(self.steps, first, self.PREPARE if prepare_only else None)


def would(steps):
    say("It would do this:")
    for i, (title, _) in enumerate(steps):
        say("[%d/%d] %s" % (i + 1, len(steps), title))
    say("Checked. Nothing was changed")


def delete_hint(box, name):
    say("%s still costs its price, stopped or not. Once you are sure, delete it: aws lightsail delete-instance --region %s --instance-name %s"
        % (name, box["region"], name))


def free_name(box):
    n = 2
    while aws(box, "get-instance", "--instance-name", "%s-%d" % (box["name"], n)):
        n += 1
    return "%s-%d" % (box["name"], n)


def resize(args):
    box = load(args.box)
    if box.get("making"):
        raise Stop("%s is not finished. Run create again" % box["name"])
    src = Machine(box, box["instance"])
    now, on = plan(src.on()["bundleId"]), plan(args.plan)
    move = box.get("move")
    if move and move["plan"] != on["name"]:
        raise Stop("%s is on its way to %s (%s). Finish that with the same command as before, or undo it with box.py back %s"
                   % (box["name"], move["to"], move["plan"], box["name"]))
    if not move and now["name"] == on["name"]:
        say("%s is on %s already. Nothing to do" % (box["name"], on["name"]))
        return
    if not move:
        seen = src.look()
        say("from %s, $%d a month: sustains %s cores and %d Mbit/s, %s GB of memory, %d GB of disk"
            % (now["name"], now["price"], now["cores"], now["mbit"], now["memory"], now["disk"]))
        say("to   %s, $%d a month: sustains %s cores and %d Mbit/s, %s GB of memory, %d GB of disk"
            % (on["name"], on["price"], on["cores"], on["mbit"], on["memory"], on["disk"]))
        if now["cores"] >= on["cores"]:
            say("  careful: it sustains no more processor than now, and a new machine starts with no burst credit. Under load it is slower at first")
        if not seen["healthy"]:
            raise Stop("the daemon on %s does not answer, so there is nothing to move. Look at: sudo journalctl -u subrouter -n 50" % src.name)
        if args.whole_disk and on["disk"] < now["disk"]:
            raise Stop("a disk of %d GB cannot come from a snapshot of one of %d GB. Leave out --whole-disk: the box is then copied to a fresh machine"
                       % (on["disk"], now["disk"]))
        if args.whole_disk and not seen["machine_id"].startswith("i-"):
            raise Stop("%s does not show its instance ID, so a copy of its disk could not tell that it is a copy, and would start a second daemon. "
                       "Leave out --whole-disk" % src.name)
        if seen["disk_used_gb"] + 4 > on["disk"]:
            raise Stop("%s uses %s GB of disk, which does not fit" % (src.name, seen["disk_used_gb"]))
        if seen["others"] and not args.whole_disk and not args.leave_behind:
            raise Stop("%s also runs %s, which this does not move. Take the whole disk along with --whole-disk, or say --leave-behind"
                       % (src.name, ", ".join(seen["others"])))
        before = box.get("previous") and Machine(box, box["previous"]).info()
        if before and before["bundleId"] == on["name"] and not args.whole_disk:
            say("%s is still there, on %s. The box goes back to it, and no new machine is made" % (before["name"], on["name"]))
            box["move"] = {"to": before["name"], "plan": on["name"], "whole_disk": False, "back": True}
        else:
            box["move"] = {"to": free_name(box), "plan": on["name"], "whole_disk": args.whole_disk, "back": False}
    go(box, args)


def go(box, args):
    move = Move(box, args.wait)
    if args.check:
        say("Steps 1 to %d stop nothing. From the stop to the start nothing serves: it was 64 and 77 seconds in two moves" % Move.PREPARE)
        return would(move.steps)
    save(box)
    whole_disk, before = box["move"]["whole_disk"], box.get("previous")
    move.run(args.prepare)
    if args.prepare:
        say("prepared. %s still serves. The same command without --prepare does the rest" % move.src.name)
        return
    say("%s runs on %s, %s" % (box["name"], move.dst.name, move.on))
    delete_hint(box, move.src.name)
    if whole_disk:
        say("So does the snapshot, which holds your logins: aws lightsail delete-instance-snapshot --region %s --instance-snapshot-name %s-disk"
            % (box["region"], move.dst.name))
    if before not in (None, move.src.name, move.dst.name) and Machine(box, before).info():
        delete_hint(box, before)
    say("Until then box.py back %s returns to %s, with the state as it is by then" % (box["name"], move.src.name))


def back(args):
    box = load(args.box)
    move = box.get("move")
    if move and not move["back"]:
        old, new = Machine(box, box["instance"]), Machine(box, move["to"])
        seen = new.answers() if new.info() else None
        if seen and owns(seen):  # it got as far as the start, so the state is there and has to come back
            box.update(instance=new.name, previous=old.name)
            del box["move"]
            move = None
        else:
            return undo(box, old, new, seen, args)
    if not move:
        if not box.get("previous") or not Machine(box, box["previous"]).info():
            raise Stop("%s has no earlier machine to go back to. Resize it instead" % box["name"])
        previous = Machine(box, box["previous"])
        box["move"] = {"to": previous.name, "plan": previous.info()["bundleId"], "whole_disk": False, "back": True}
    go(box, args)


def undo(box, old, new, seen, args):
    """Give up a move whose new machine never had the state."""
    def serve():
        if seen:
            new.op("hold")
            old.via = new
        there = old.look()
        if owns(there) and there["healthy"]:
            note("it never stopped")
            return
        if seen:
            start(old, new)
        elif new.info():
            raise Stop("%s has stopped and %s does not answer, so nobody can tell that only one would run. Wait for %s, or delete it, then run this again"
                       % (old.name, new.name, new.name))
        else:
            old.op("start")
        note("it serves again")

    def address():
        note(give_address(box, old))

    def forget():
        forget_key(box, old, new if seen else None)
        del box["move"]
        save(box)
        note("done")
    steps = [("Serve from %s" % old.name, serve), ("Keep the static address there", address), ("Forget the move", forget)]
    if args.check:
        return would(steps)
    run_steps(steps)
    say("%s runs on %s, as before the resize" % (box["name"], old.name))
    if new.info():
        delete_hint(box, new.name)


def main():
    p = argparse.ArgumentParser(prog="box.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    verbs = p.add_subparsers(dest="verb", required=True)

    def verb(name, act, box_optional=False):
        v = verbs.add_parser(name)
        v.set_defaults(act=act)
        v.add_argument("box", nargs="?" if box_optional else None)
        return v
    for name, act in (("create", create), ("adopt", adopt)):
        v = verb(name, act)
        v.add_argument("--region", required=name == "adopt")
        v.add_argument("--key", default="~/.ssh/id_ed25519", help="your private ssh key; its .pub goes to the machine")
        v.add_argument("--user", default="ubuntu")
        if name == "create":
            v.add_argument("--plan")
            v.add_argument("--zone", help="the default is the region's zone a")
            v.add_argument("--check", action="store_true")
        else:
            v.add_argument("--instance", required=True)
            v.add_argument("--ssh", help="how ssh reaches the box when port 22 is closed to the public, such as ubuntu@box over Tailscale")
    verb("measure", measure).add_argument("--seconds", type=int, default=60)
    v = verb("choose", choose, box_optional=True)
    v.add_argument("--requests", type=float, help="requests a second, as an average over the 24 hours of the busiest day")
    v.add_argument("--peak", type=float, help="requests a second in the busiest hour, when that is more")
    for name, act in (("resize", resize), ("back", back)):
        v = verb(name, act)
        v.add_argument("--wait", type=int, default=25, help="seconds that running turns may take to finish")
        only = v.add_mutually_exclusive_group()
        only.add_argument("--check", action="store_true")
        only.add_argument("--prepare", action="store_true")
        if name == "resize":
            v.add_argument("--plan", required=True)
            v.add_argument("--whole-disk", action="store_true", help="copy the disk by a snapshot, with everything else that runs there")
            v.add_argument("--leave-behind", action="store_true", help="move only subrouter and Tailscale")
    args = p.parse_args()
    if args.verb == "choose" and (args.box is None) == (args.requests is None):
        p.error("choose takes a box or --requests")
    try:
        args.act(args)
    except Stop as why:
        say("STOP: %s" % why)
        return 1


if __name__ == "__main__":
    sys.exit(main())

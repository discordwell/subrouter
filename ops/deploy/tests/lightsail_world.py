#!/usr/bin/env python3
"""Stand-ins for AWS, ssh and the boxes, to test ops/deploy/lightsail/box.py and to rehearse ops/deploy/lightsail/GUIDE.md.

  lightsail_world.py new <folder>                 an empty Lightsail account, and a laptop with an ssh key
  lightsail_world.py run <folder> <command ...>   run one command on that laptop
  lightsail_world.py load <folder> <instance> <requests a second>   give a box that much work

Nothing here reaches a network or an account. `aws` keeps its instances in <folder>/aws.json. `ssh` checks
the key, the host key, the firewall and the address, then runs the command for real, in <folder>/machines/
<instance>, where systemctl, tailscale, rsync and the rest are stand-ins too. So the kit's own scripts run
as they are.

A daemon on a box refreshes its login whenever it starts, and once after each copy of its files. Two daemons
on one state, a daemon with a login that another has refreshed since, and two machines with one Tailscale
identity are written to <folder>/violations.

<folder>/fault makes one call of the laptop's aws or ssh fail: "<n> before" fails the nth without doing
anything, "<n> after" does it and loses the answer. "rsync <first|last>" fails that copy.
"""
import glob
import json
import os
import re
import sys
import time

SELF = os.path.realpath(__file__)
LAPTOP = ["aws", "ssh", "curl", "sleep", "go", "sr", "tailscale"]
BOX = ["ssh", "curl", "sleep", "sudo", "systemctl", "pgrep", "kill", "ip", "ss", "ethtool", "journalctl", "swapon", "mkswap", "fallocate",
       "useradd", "getent", "df", "nproc", "apt-get", "cloud-init", "nginx", "id", "flock", "sync", "chown"]
UNITS = "/etc/systemd/system/"
PLANS = {"nano_3_0": (2, .5, 20), "micro_3_0": (2, 1, 40), "small_3_0": (2, 2, 60), "medium_3_0": (2, 4, 80),
         "large_3_0": (2, 8, 160), "xlarge_3_0": (4, 16, 320), "2xlarge_3_0": (8, 32, 640)}
PIN = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
FAKE_BUILD = r'''#!/bin/sh
# A stand-in for a build of subrouter: refusing to bind, attest-legacy
case "${1:-}" in
  version) echo "subrouter v0.0.0-rehearsal" ;;
  fingerprint) echo "PIN" ;;
  token) f="$(dirname "$7")/access-tokens"; ! grep -q "^$3 " "$f" 2>/dev/null || exit 1
    echo "$3 srk_$3-of-$$" >> "$f"; echo "srk_$3-of-$$" ;;
  codex) echo '{"ok":true,"accounts_requiring_migration":0}' ;;
  install-systemd)
    shift; addr=127.0.0.1:31415; start=1; f="$BOX_ROOT/etc/default/subrouter"; state="$BOX_ROOT/var/lib/subrouter"
    while [ $# -gt 0 ]; do case "$1" in --addr) addr=$2; shift 2 ;; --start=false) start=0; shift ;; --dry-run) exit 0 ;; *) shift ;; esac; done
    mkdir -p "$BOX_ROOT/etc/default" "$BOX_ROOT/etc/systemd/system" "$state" "$BOX_ROOT/var/log/subrouter"
    [ -e "$state/config.json" ] || echo '{}' > "$state/config.json"
    printf 'SUBROUTER_ADDR=%s\n' "$addr" > "$f"
    printf '[Service]\nExecStart=/usr/local/bin/subrouter serve\n' > "$BOX_ROOT/etc/systemd/system/subrouter.service"
    printf '[Socket]\nListenStream=%s\n' "$addr" > "$BOX_ROOT/etc/systemd/system/subrouter.socket"
    systemctl daemon-reload; [ "$start" = 0 ] || { systemctl enable subrouter.socket subrouter.service; systemctl restart subrouter.service; } ;;
  config) [ "$2 $3" != "set public_listen" ] || printf '{\n  "public_listen": "%s"\n}\n' "$4" > "$SUBROUTER_STATE_DIR/config.json" ;;
esac
'''.replace("PIN", PIN)


def slurp(path, default=""):
    try:
        with open(path) as f:
            return f.read()
    except OSError:
        return default


def spew(path, text, mode=None):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as f:
        f.write(text)
    if mode:
        os.chmod(path, mode)


def out(text):
    sys.stdout.write(text if text.endswith("\n") else text + "\n")


class Late:
    """A module that most calls do not need, and that would take half their time to import."""

    def __init__(self, name):
        self.name = name

    def __getattr__(self, what):
        return getattr(__import__(self.name), what)


shutil, subprocess = Late("shutil"), Late("subprocess")


class World:
    def __init__(self, folder):
        self.dir = os.path.realpath(folder)
        self.here = os.environ.get("WORLD_MACHINE", "")  # empty on the laptop
        self.a = json.loads(slurp(self.dir + "/aws.json", "{}"))

    def save(self):
        spew(self.dir + "/aws.json", json.dumps(self.a, indent=1))

    def root(self, name=None):
        return "%s/machines/%s" % (self.dir, name or self.here)

    def violate(self, what):
        with open(self.dir + "/violations", "a") as f:
            f.write(what + "\n")

    # --- machines -------------------------------------------------------------------------------------

    def boxed(self, name):
        root = self.root(name)
        return {"PATH": "%s/usr/bin:%s/box-bin:/usr/bin:/bin" % (root, self.dir), "HOME": root + "/home/ubuntu", "LC_ALL": "C",
                "BOX_ROOT": root, "BOOTSTRAP_TEST_ROOT": root, "WORLD_MACHINE": name, "TMPDIR": self.dir + "/tmp"}

    def m(self, name=None):
        return json.loads(slurp(self.root(name) + "/.machine", '{"units": {}, "enabled": [], "clock": 1000, "draining": 0}'))

    def set_m(self, m, name=None):
        spew(self.root(name) + "/.machine", json.dumps(m))

    def boot(self, name, first):
        """What a machine does when it starts: its first boot makes new host keys, and enabled units start."""
        root, inst = self.root(name), self.a["instances"][name]
        cpus, gb, _ = PLANS[inst["bundleId"]]
        if first:
            spew(root + "/sys/class/dmi/id/board_asset_tag", inst["machine"] + "\n")
            for f in glob.glob(root + "/etc/ssh/ssh_host_*"):
                os.remove(f)
            spew(root + "/etc/ssh/ssh_host_ed25519_key", "private half of " + inst["machine"])
            spew(root + "/etc/ssh/ssh_host_ed25519_key.pub", "ssh-ed25519 HOST%s root@%s\n" % (inst["machine"], name))
            self.tool(root + "/usr/bin/rsync", "rsync", "/../../../..")
            for d in ("/run/lock", "/tmp", "/usr/local/bin", "/etc/default"):
                os.makedirs(root + d, exist_ok=True)
        swap = 3 * 1024 * 1024 if "/swapfile" in slurp(root + "/etc/fstab") else 0
        m = dict(self.m(name), units={}, draining=0, cpus=cpus, memory=int(gb * 1e6), swap=swap)
        self.set_m(m, name)
        self.proc(name)
        for unit in m["enabled"]:
            self.start_unit(unit, name)

    def proc(self, name):
        """/proc as the machine's work leaves it: counters that grow with its own clock."""
        root, m = self.root(name), self.m(name)
        t, rps, cpus = m["clock"], m.get("rps", 0), m["cpus"]
        busy = min(cpus, rps * .07) * 100
        spew(root + "/proc/stat", "cpu  %d 0 0 %d 0 0 0 0 0 0\n" % (t * busy, t * (cpus * 100 - busy)))
        spew(root + "/proc/uptime", "%d.00 0.00\n" % t)
        spew(root + "/proc/vmstat", "pswpin 0\npswpout 0\n")
        sent = int(t * rps * 20e6 / 8)
        spew(root + "/proc/net/dev", "  ens5: %d 0 0 0 0 0 0 0 %d 0 0 0 0 0 0 0\n" % (sent, sent))
        for k in ("cpu", "memory", "io"):
            spew(root + "/proc/pressure/" + k, "some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n" % (t * (20000 if k == "cpu" else 0)))
        used = 450000 + int(rps * 60000)
        spew(root + "/proc/meminfo", "MemTotal: %d kB\nMemAvailable: %d kB\nSwapTotal: %d kB\nSwapFree: %d kB\n"
             % (m["memory"], max(m["memory"] - used, 100000), m["swap"], m["swap"]))

    def login(self, name):
        path = self.root(name) + "/var/lib/subrouter/claude/work.json"
        return path, json.loads(slurp(path, "null"))

    def refresh(self, name):
        """The daemon there refreshes its login: the one it held before is dead from now on."""
        path, held = self.login(name)
        if not held:
            return
        if held["generation"] != self.a["login"]:
            self.violate("the daemon on %s used a login that another one has refreshed" % name)
        self.a["login"] += 1
        self.save()
        spew(path, json.dumps({"generation": self.a["login"]}))

    def start_unit(self, unit, name=None):
        name = name or self.here
        root, m = self.root(name), self.m(name)
        if m["units"].get(unit) == "active":
            return
        if unit.startswith("subrouter") and not os.path.exists(root + UNITS + unit):
            return
        if unit == "tailscaled.service" and not os.path.exists(root + "/usr/bin/tailscale"):
            return
        for path in glob.glob(root + UNITS + unit + ".d/*.conf"):  # the lock, as systemd would read it
            for condition in re.findall(r"^ExecCondition=/bin/sh -c '(.*)'$", slurp(path), re.M):
                script = condition.replace("$$", "$").replace("/etc/subrouter", root + "/etc/subrouter").replace("/sys/", root + "/sys/")
                if subprocess.run(["/bin/sh", "-c", script]).returncode:
                    return
        others = [n for n, i in self.a["instances"].items() if n != name and i["state"]["name"] == "running" and self.m(n)["units"].get(unit) == "active"]
        if unit == "subrouter.service":
            if not os.path.exists(root + "/usr/local/bin/subrouter"):
                return
            if self.login(name)[1] and any(self.login(n)[1] for n in others):
                self.violate("a daemon started on %s while one ran on %s" % (name, ", ".join(others)))
        if unit == "tailscaled.service":
            state = slurp(root + "/var/lib/tailscale/tailscaled.state")
            if state and any(state == slurp(self.root(n) + "/var/lib/tailscale/tailscaled.state") for n in others):
                self.violate("%s and %s have one Tailscale identity" % (name, ", ".join(others)))
        m["units"][unit] = "active"
        self.set_m(m, name)
        if unit == "subrouter.service":
            self.start_unit("subrouter.socket", name)
            self.refresh(name)

    def tailnet(self, name=None):
        up = self.m(name)["units"].get("tailscaled.service") == "active"
        return json.loads(slurp(self.root(name) + "/var/lib/tailscale/tailscaled.state", "null")) if up else None

    def listens(self, name):
        """The address its settings name: config.json's before the service's."""
        said = re.search(r'"listen": "(.*)"', slurp(self.root(name) + "/var/lib/subrouter/config.json"))
        said = said or re.search(r"^SUBROUTER_ADDR=(.*)$", slurp(self.root(name) + "/etc/default/subrouter"), re.M)
        return said.group(1) if said else ""

    def serves(self, name):
        """Whether the daemon there answers, at the address its settings name."""
        tailnet = self.tailnet(name)
        return self.m(name)["units"].get("subrouter.service") == "active" and tailnet and tailnet["ip"] == self.listens(name).rsplit(":", 1)[0]

    def at(self, address, port=22):
        """The running machine that has an address, as seen from here."""
        for name, i in self.a["instances"].items():
            if i["state"]["name"] != "running" or not os.path.isdir(self.root(name)):
                continue
            if self.here and address == i["privateIpAddress"]:
                return name
            if address == i.get("publicIpAddress") and any(p["fromPort"] <= port <= p["toPort"] for p in i["ports"]):
                return name
            net = self.tailnet(name)
            if net and address in (net["ip"], net["host"]):
                return name

    # --- the tools: each gets its arguments and returns its exit code ---------------------------------------

    def aws(self, args):
        if args[:2] == ["sts", "get-caller-identity"]:
            out(json.dumps({"UserId": "REHEARSAL", "Account": "000000000000", "Arn": "arn:aws:iam::000000000000:user/rehearsal"}, indent=4))
            return 0
        if args[:1] == ["--version"]:
            out("aws-cli/2.34.9 rehearsal")
            return 0
        if args[:1] != ["lightsail"]:
            sys.stderr.write("the stand-in has no aws %s\n" % " ".join(args[:2]))
            return 252
        verb, opt, key = args[1], {}, None
        for word in args[2:]:
            if word.startswith("--"):
                key = word[2:]
                opt[key] = []
            else:
                opt[key].append(word)
        opt = {k: v[0] if len(v) == 1 else v for k, v in opt.items()}
        act = getattr(self, "aws_" + verb.replace("-", "_"), None)
        if not act:
            sys.stderr.write("the stand-in has no aws lightsail %s\n" % verb)
            return 252
        try:
            got = act(opt)
        except LookupError as missing:
            sys.stderr.write("\naws: [ERROR]: An error occurred (NotFoundException) when calling the %s operation: does not exist: %s\n" % (verb, missing))
            return 254
        except ValueError as wrong:
            sys.stderr.write("\naws: [ERROR]: An error occurred (InvalidInputException) when calling the %s operation: %s\n" % (verb, wrong))
            return 254
        self.save()
        rows = re.match(r"(\w+)\[\]\.\[?([\w.,]+)\]?$", opt.get("query", ""))
        if rows:  # the one form of --query that the guide uses, as text
            for item in got[rows.group(1)]:
                values = []
                for path in rows.group(2).split(","):
                    value = item
                    for part in path.split("."):
                        value = (value or {}).get(part)
                    values.append(str(value))
                out("\t".join(values))
        else:
            out(json.dumps(got if got is not None else {"operations": [{"status": "Succeeded"}]}, indent=4))
        return 0

    def the(self, kind, name):
        if name not in self.a[kind]:
            raise LookupError(name)
        return self.a[kind][name]

    def new_instance(self, o, blueprint):
        name = o["instance-names"]
        if name in self.a["instances"]:
            raise ValueError("Some names are already in use: %s" % name)
        self.a["count"] += 1
        n, (cpus, gb, disk) = self.a["count"], PLANS[o["bundle-id"]]
        self.a["instances"][name] = {
            "name": name, "machine": "i-0rehearsal%d" % n, "bundleId": o["bundle-id"], "blueprintId": blueprint, "blueprintName": "Ubuntu",
            "location": {"availabilityZone": o["availability-zone"], "regionName": o["region"]}, "privateIpAddress": "172.26.0.%d" % (10 + n),
            "publicIpAddress": "198.51.100.%d" % (10 + n), "own": "198.51.100.%d" % (10 + n), "state": {"code": 0, "name": "pending"},
            "hardware": {"cpuCount": cpus, "ramSizeInGb": gb, "disks": [{"sizeInGb": disk}]},
            "ports": [{"fromPort": p, "toPort": p, "protocol": "tcp", "state": "open", "cidrs": ["0.0.0.0/0"], "ipv6Cidrs": ["::/0"], "cidrListAliases": []} for p in (22, 80)]}
        return self.a["instances"][name], self.root(name)

    def aws_create_instances(self, o):
        inst, root = self.new_instance(o, o["blueprint-id"])
        os.makedirs(root + "/home/ubuntu")
        self.save()
        subprocess.run(["/bin/sh", "-e", "-c", o["user-data"].replace("/home/ubuntu", root + "/home/ubuntu")], check=True, env=self.boxed(inst["name"]))
        self.boot(inst["name"], True)

    def aws_create_instances_from_snapshot(self, o):
        snap = self.the("snapshots", o["instance-snapshot-name"])
        if PLANS[o["bundle-id"]][2] < snap["fromDisk"]:
            raise ValueError("The bundle is smaller than the snapshot's")
        inst, root = self.new_instance(o, "ubuntu_24_04")
        shutil.copytree(self.dir + "/snapshots/" + o["instance-snapshot-name"], root, symlinks=True)
        self.save()
        self.boot(inst["name"], True)

    def aws_get_instance(self, o):
        i = self.the("instances", o["instance-name"])
        got = json.loads(json.dumps(i))
        if i["state"]["name"] == "pending":
            i["state"] = {"code": 16, "name": "running"}
        if i["state"]["name"] == "stopped" and not self.attached(i["name"]):
            got.pop("publicIpAddress", None)
        return {"instance": {k: v for k, v in got.items() if k not in ("machine", "own", "ports")}}

    def aws_get_instances(self, o):
        return {"instances": [self.aws_get_instance({"instance-name": n})["instance"] for n in self.a["instances"]]}

    def aws_start_instance(self, o):
        i = self.the("instances", o["instance-name"])
        if i["state"]["name"] == "stopped":
            i["state"] = {"code": 16, "name": "running"}
            self.save()
            self.boot(i["name"], False)

    def aws_stop_instance(self, o):
        i = self.the("instances", o["instance-name"])
        i["state"] = {"code": 80, "name": "stopped"}
        self.set_m(dict(self.m(i["name"]), units={}), i["name"])

    def aws_delete_instance(self, o):
        self.the("instances", o["instance-name"])
        del self.a["instances"][o["instance-name"]]
        shutil.rmtree(self.root(o["instance-name"]))

    def aws_get_instance_port_states(self, o):
        return {"portStates": self.the("instances", o["instance-name"])["ports"]}

    def aws_put_instance_public_ports(self, o):
        ports = json.loads(o["port-infos"])
        self.the("instances", o["instance-name"])["ports"] = [
            dict({"cidrs": ["0.0.0.0/0"], "ipv6Cidrs": ["::/0"], "cidrListAliases": []}, state="open", **p) for p in ports]

    def aws_open_instance_public_ports(self, o):
        p = dict(kv.split("=") for kv in o["port-info"].split(","))
        self.the("instances", o["instance-name"])["ports"].append(
            {"fromPort": int(p["fromPort"]), "toPort": int(p["toPort"]), "protocol": p["protocol"].lower(), "state": "open", "cidrs": ["0.0.0.0/0"], "ipv6Cidrs": ["::/0"], "cidrListAliases": []})

    def attached(self, name):
        return next((ip["ipAddress"] for ip in self.a["static_ips"].values() if ip.get("attachedTo") == name), None)

    def aws_allocate_static_ip(self, o):
        if o["static-ip-name"] in self.a["static_ips"]:
            raise ValueError("Some names are already in use")
        self.a["static_ips"][o["static-ip-name"]] = {"name": o["static-ip-name"], "ipAddress": "203.0.113.%d" % (10 + len(self.a["static_ips"])), "isAttached": False}

    def aws_get_static_ip(self, o):
        return {"staticIp": self.the("static_ips", o["static-ip-name"])}

    def aws_get_static_ips(self, o):
        return {"staticIps": list(self.a["static_ips"].values())}

    def aws_detach_static_ip(self, o):
        ip = self.the("static_ips", o["static-ip-name"])
        had = self.a["instances"].get(ip.pop("attachedTo", ""))
        ip["isAttached"] = False
        if had:
            had["publicIpAddress"] = had["own"]

    def aws_attach_static_ip(self, o):
        ip, i = self.the("static_ips", o["static-ip-name"]), self.the("instances", o["instance-name"])
        if ip["isAttached"]:
            raise ValueError("The StaticIp is already attached: %s" % ip["name"])
        ip.update(attachedTo=i["name"], isAttached=True)
        i["publicIpAddress"] = ip["ipAddress"]

    def aws_create_instance_snapshot(self, o):
        i = self.the("instances", o["instance-name"])
        shutil.copytree(self.root(i["name"]), self.dir + "/snapshots/" + o["instance-snapshot-name"], symlinks=True)
        self.a["snapshots"][o["instance-snapshot-name"]] = {"name": o["instance-snapshot-name"], "state": "pending", "progress": "0", "fromDisk": PLANS[i["bundleId"]][2]}
        if self.m(i["name"])["units"].get("subrouter.service") == "active":
            self.refresh(i["name"])

    def aws_get_instance_snapshot(self, o):
        s = self.the("snapshots", o["instance-snapshot-name"])
        got = dict(s)
        s.update(state="available", progress="100")
        return {"instanceSnapshot": got}

    def aws_get_instance_snapshots(self, o):
        return {"instanceSnapshots": list(self.a["snapshots"].values())}

    def aws_delete_instance_snapshot(self, o):
        self.the("snapshots", o["instance-snapshot-name"])
        del self.a["snapshots"][o["instance-snapshot-name"]]

    def aws_get_instance_metric_data(self, o):
        i = self.the("instances", o["instance-name"])
        m = self.m(i["name"])
        rps, hours, cpus = m.get("rps", 0), m.get("hours", 0), PLANS[i["bundleId"]][0]
        value = {"CPUUtilization": min(100, rps * 7 / cpus), "NetworkIn": rps * 20e6 / 8 * 3600, "NetworkOut": rps * 20e6 / 8 * 3600,
                 "BurstCapacityPercentage": 88.0}[o["metric-name"]]
        now = time.time() // 3600 * 3600
        return {"metricName": o["metric-name"], "metricData": [
            {o["statistics"].lower(): value, "timestamp": time.strftime("%Y-%m-%dT%H:00:00+00:00", time.gmtime(now - 3600 * n)), "unit": o["unit"]}
            for n in range(hours, 0, -1)]}

    def ssh_config(self, host):
        """The laptop's ~/.ssh/config, with Include and exact Host names, which is all the guide uses."""
        home, got, on = os.environ["HOME"], {}, True
        lines = []

        def read(path):
            for line in slurp(path).splitlines():
                words = line.split(None, 1)
                if words and words[0].lower() == "include":
                    for p in sorted(glob.glob(words[1].replace("~", home, 1))):
                        read(p)
                elif words:
                    lines.append(words)
        read(home + "/.ssh/config")
        for word, value in lines:
            if word.lower() == "host":
                on = host in value.split() or value == "*"
            elif on:
                got.setdefault(word.lower(), value.strip('"'))
        return got

    def connect(self, opts, target, default_key):
        """The machine an ssh with these options reaches, or why it does not."""
        user, _, host = target.rpartition("@")
        had = {} if self.here else self.ssh_config(host)
        opts = dict(had, **opts)
        user, address = user or opts.get("user", "me"), opts.get("hostname", host)
        name = self.at(address)
        if not name:
            return None, "ssh: connect to host %s port 22: Operation timed out" % address
        prefix = self.root() if self.here else ""
        home = os.environ["HOME"]
        known = [prefix + p.replace("~", home, 1) for p in opts.get("userknownhostsfile", home + "/.ssh/known_hosts").split()]
        alias, key = opts.get("hostkeyalias", address), slurp(self.root(name) + "/etc/ssh/ssh_host_ed25519_key.pub").split()[:2]
        lines = [l.split() for p in known for l in slurp(p).splitlines()]
        mine = [l[1:3] for l in lines if l and l[0] == alias]
        if mine and key not in mine:
            return None, "WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED! Host key verification failed."
        if not mine:
            if opts.get("stricthostkeychecking") != "accept-new":
                return None, "Host key verification failed."
            with open(known[0], "a") as f:
                f.write(" ".join([alias] + key) + "\n")
        pub = slurp((prefix if self.here else "") + opts.get("identityfile", default_key).replace("~", home, 1) + ".pub").split()[:2]
        for line in slurp("%s/home/%s/.ssh/authorized_keys" % (self.root(name), user)).splitlines():
            allowed = re.match(r'from="([^"]+)"', line)
            if pub and " ".join(pub) in line and (not allowed or allowed.group(1) == self.a["instances"].get(self.here, {}).get("privateIpAddress")):
                return name, ""
        if self.tailnet(name) and address in (self.tailnet(name)["ip"], self.tailnet(name)["host"]):
            return name, ""  # Tailscale's own ssh
        return None, "%s@%s: Permission denied (publickey)." % (user, address)

    @staticmethod
    def ssh_words(args):
        opts, args = {}, list(args)
        while args and args[0].startswith("-"):
            word = args.pop(0)
            if word == "--":
                break
            if word == "-o":
                k, v = args.pop(0).split("=", 1)
                opts.setdefault(k.lower(), v)
            elif word == "-i":
                opts["identityfile"] = args.pop(0)
        return opts, args

    def ssh(self, args):
        opts, args = self.ssh_words(args)
        name, why = self.connect(opts, args[0], "~/.ssh/id_ed25519")
        if not name:
            sys.stderr.write(why + "\n")
            return 255
        command = " ".join(args[1:]).replace("/tmp/subrouter-push-", self.root(name) + "/tmp/subrouter-push-")
        return subprocess.run(["/bin/sh", "-c", command], env=self.boxed(name)).returncode

    def rsync(self, args):
        sources, into = [a for a in args[:-1] if re.match(r"\w+@[\d.]+:", a)], args[-1]
        which = "last" if any("ssh_host" in s for s in sources) else "first"
        if slurp(self.dir + "/fault").split() == ["rsync", which]:
            os.remove(self.dir + "/fault")
            sys.stderr.write("rsync: connection unexpectedly closed\n")
            return 12
        opts, _ = self.ssh_words(args[args.index("-e") + 1].split()[1:] + ["x"])
        name = None
        for source in sources:
            who, path = source.split(":", 1)
            name, why = self.connect(opts, who, "")
            if not name:
                sys.stderr.write(why + "\n")
                return 255
            for found in glob.glob(self.root(name) + path.rstrip("/")):
                dest = into.rstrip("/") + found[len(self.root(name)):]
                if os.path.isdir(found):
                    shutil.rmtree(dest, ignore_errors=True)
                    shutil.copytree(found, dest, symlinks=True, ignore=shutil.ignore_patterns("*.sock"))
                else:
                    os.makedirs(os.path.dirname(dest), exist_ok=True)
                    if os.path.lexists(dest):
                        os.remove(dest)
                    shutil.copy2(found, dest, follow_symlinks=False)
        if self.m(name)["units"].get("subrouter.service"):
            self.refresh(name)
        return 0

    def curl(self, args):
        url = next(a for a in args if "://" in a)
        code, body = "000", ""
        if self.here and url == "https://tailscale.com/install.sh":
            code, body = "200", 'cp "%s/tailscale-tool" "$BOX_ROOT/usr/bin/tailscale" && systemctl enable --now tailscaled.service' % self.dir
        elif self.here and "checkip" in url:
            code, body = "200", self.a["instances"][self.here]["publicIpAddress"]
        elif "/_subrouter/" in url:
            address, port, path = re.match(r"https?://([^:/]+):(\d+)/_subrouter/(.*)", url).groups()
            name = self.at(address, int(port))
            settings = slurp(self.root(name) + "/var/lib/subrouter/config.json") if name else ""
            private = name and port == self.listens(name).rsplit(":", 1)[-1]
            if name and self.serves(name) and (private or '"public_listen"' in settings and port == "31416"):
                code, body = ("200", '{\n  "ok": true\n}') if path == "health" else ("404", "404 page not found")
                if private and path == "accounts":
                    admin = "Authorization: Bearer " + (re.search(r"^laptop-commands (\S+)$", slurp(self.root(name) + "/var/lib/subrouter/access-tokens"), re.M) or [0, "none"])[1]
                    given = sys.stdin.read().strip() if "@-" in args else args[args.index("-H") + 1] if "-H" in args else ""
                    code, body = ("200", json.dumps([{"id": "work", "provider": "claude", "label": "work"}] if self.login(name)[1] else [])) if given == admin else ("401", "unauthorized")
        if "-o" not in args and body:
            out(body)
        if "-w" in args:
            sys.stdout.write(args[args.index("-w") + 1].replace("%{http_code}", code).replace("\\n", "\n"))
        return 0 if code != "000" else 7

    def sleep(self, args):
        if self.here:
            m = self.m()
            m["clock"] += float(args[0])
            if m["units"].get("subrouter.service") == "deactivating":
                m["draining"] -= 1
                if m["draining"] <= 0:
                    m["units"]["subrouter.service"] = "inactive"
            self.set_m(m)
            self.proc(self.here)
        else:
            time.sleep(min(float(args[0]), .2))
        return 0

    def sudo(self, args):
        while args and args[0].startswith("-"):
            args = args[2:] if args[0] == "-u" else args[1:]
        os.execvp(args[0], args)

    def systemctl(self, args):
        verb, units = args[0], [a if "." in a else a + ".service" for a in args[1:] if not a.startswith("-")]
        m = self.m()
        if verb == "enable":
            m["enabled"] = sorted(set(m["enabled"]) | set(units))
            self.set_m(m)
        if verb == "is-active":
            out(m["units"].get(units[0], "inactive"))
            return 0 if m["units"].get(units[0]) == "active" else 3
        if verb in ("stop", "restart"):
            for unit in units:
                if verb == "stop" and unit == "subrouter.service" and m["units"].get(unit) and m["draining"] > 0:
                    m["units"][unit] = "deactivating"
                else:
                    m["units"].pop(unit, None)
            self.set_m(m)
        if verb in ("start", "restart") or "--now" in args:
            for unit in units:
                self.start_unit(unit)
        return 0

    def pgrep(self, args):
        m = self.m()
        if m["units"].get("subrouter.service") in ("active", "deactivating") and re.fullmatch(args[-1], m.get("worker", "subrouter")):
            out("4242")
            return 0
        return 1

    def kill(self, args):
        m = self.m()
        m["units"].pop("subrouter.service", None)
        self.set_m(m)
        return 0

    def ip(self, args):
        out("default via 172.26.0.1 dev ens5 proto dhcp" if "route" in args else
            "1: lo    inet 127.0.0.1/8 scope host lo\n2: ens5    inet %s/20 brd 172.26.15.255 scope global ens5" % self.a["instances"][self.here]["privateIpAddress"])
        return 0

    def ss(self, args):
        lines = [("0.0.0.0:22", "sshd")]
        if self.serves(self.here):
            worker = self.m().get("worker", "subrouter")
            lines.append((self.listens(self.here), worker))
            lines += [("*:" + p, worker) for p in re.findall(r'"public_listen": "[^"]*:(\d+)"', slurp(self.root() + "/var/lib/subrouter/config.json"))]
        if os.path.isdir(self.root() + "/etc/nginx"):
            lines.append(("0.0.0.0:443", "nginx"))
        for address, who in lines:
            out('LISTEN 0 4096 %s 0.0.0.0:* users:(("%s",pid=1,fd=3))' % (address, who))
        return 0

    def ethtool(self, args):
        m = self.m()
        over = max(0, m.get("rps", 0) * 20 - 128) if m["cpus"] == 2 else 0
        out("     bw_in_allowance_exceeded: 0\n     bw_out_allowance_exceeded: %d\n     pps_allowance_exceeded: 0" % (m["clock"] * over))
        return 0

    def journalctl(self, args):
        seconds = re.search(r"-(\d+) sec", " ".join(args))
        for _ in range(int(self.m().get("rps", 0) * int(seconds.group(1))) if seconds else 0):
            out('time=2026-12-22T00:00:00Z level=INFO msg="proxy request" agent=claude')
        return 0

    def swapon(self, args):
        self.set_m(dict(self.m(), swap=3 * 1024 * 1024))
        self.proc(self.here)
        return 0

    def fallocate(self, args):
        spew(args[-1], "")
        return 0

    def useradd(self, args):
        with open(self.root() + "/etc/passwd", "a") as f:
            f.write(args[-1] + ":x:999:999::/var/lib/subrouter:/usr/sbin/nologin\n")
        return 0

    def nproc(self, args):
        out(str(self.m()["cpus"]))
        return 0

    def df(self, args):
        out("Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/root 60000000 6400000 53600000 11% /")
        return 0

    def getent(self, args):
        found = re.search("^%s:.*" % args[-1], slurp(self.root() + "/etc/passwd"), re.M)
        if found:
            out(found.group(0))
        return 0 if found else 2

    def id(self, args):
        out("0")
        return 0

    def flock(self, args):
        return 0

    mkswap = apt_get = cloud_init = nginx = sync = chown = flock

    def tailscale(self, args):
        if not self.here:
            out(json.dumps({"BackendState": "Running"}) if "--json" in args else "100.64.0.2  laptop  you@  macOS  -")
            return 0
        path = self.root() + "/var/lib/tailscale/tailscaled.state"
        if args[0] == "up":
            sys.stderr.write("\nTo authenticate, visit:\n\n\thttps://login.tailscale.com/a/rehearsal\n\n(the stand-in signs in by itself)\nSuccess.\n")
            self.a["tailnet"] = self.a.get("tailnet", 9) + 1
            self.save()
            spew(path, json.dumps({"ip": "100.64.0.%d" % self.a["tailnet"], "id": "nREHEARSAL%dCNTRL" % self.a["tailnet"], "host": args[args.index("--hostname") + 1]}))
            return self.systemctl(["enable", "--now", "tailscaled.service"])
        net = self.tailnet()
        if not net:
            return 1
        if args[0] == "ip":
            out(net["ip"])
        elif "--json" in args:
            out(json.dumps({"Self": {"ID": net["id"]}}))
        return 0

    def go(self, args):
        if args[:1] == ["version"]:
            out("go version go1.26.0 rehearsal")
        elif args[:1] == ["build"] and "-o" in args:
            spew(args[args.index("-o") + 1], FAKE_BUILD, 0o755)
        else:
            return 2
        return 0

    def sr(self, args):
        """The few sr commands that the guide uses, with sr's own words."""
        home = os.environ["HOME"]
        path = home + "/.sr-rehearsal"
        boxes = json.loads(slurp(path, "{}"))
        here = json.loads(slurp(path + "-claude", '["home", "work"]'))

        def reached(name):
            """The machine that takes a command for a box: over the tailnet, else at its address. Its certificate and the token are checked."""
            box = boxes[name]
            for host in (box["--near"], re.match(r"https://([^:]+)", box["--address"]).group(1)):
                on = self.at(host, 31416)
                if on and self.serves(on) and box["--pin"] == PIN and "laptop-commands " + box["--admin-token-file"] in slurp(self.root(on) + "/var/lib/subrouter/access-tokens"):
                    return on
            sys.stderr.write("%s does not answer\n" % name)

        if args[:2] == ["box", "add"]:
            given = dict(zip(args[3::2], args[4::2]))
            for option in ("--token-file", "--admin-token-file"):
                given[option] = slurp(given[option].replace("~", home, 1)).strip()
            boxes[args[2]] = given
            spew(path, json.dumps(boxes))
            out("Added %s in %s/.subrouter/config.json. It counts within two seconds, without a restart." % (args[2], home))
            if reached(args[2]):
                out("%s has no second way in: over Tailscale it takes commands, and at its address public_admin is off there." % args[2])
        elif args[:2] == ["box", "status"] and len(args) == 3 and args[2] in boxes:
            on = reached(args[2])
            if not on:
                return 1
            out("Server: %s (%s)" % (args[2], boxes[args[2]]["--address"]))
            out("work     100%  active" if self.login(on)[1] else "No accounts")
        elif args[:2] == ["claude", "move"] and len(args) == 4 and args[3] in boxes and args[2] in here:
            name = reached(args[3])
            if not name:
                return 1
            spew(self.login(name)[0], json.dumps({"generation": self.a["login"]}))
            spew(path + "-claude", json.dumps([n for n in here if n != args[2]]))
            out('Moved "%s" to %s. %s is now its only owner.' % (args[2], args[3], args[3]))
        elif args[:2] == ["claude", "list"]:
            for name in here:
                out("%s  %s@example.com  Max" % (name, name))
        else:
            sys.stderr.write("the stand-in has no sr %s\n" % " ".join(args))
            return 2
        return 0

    # --- setting it up ---------------------------------------------------------------------------------

    def tool(self, path, name, up="/.."):
        spew(path, '#!/bin/sh\nexec "%s" -S -E -c "import sys; sys.path.insert(0, \\"%s\\"); import lightsail_world as w; w.main()" "${0%%/*}%s" "%s" "$@"\n'
             % (sys.executable, os.path.dirname(SELF), up, name), 0o755)

    def new(self):
        self.a = {"count": 0, "login": 1, "instances": {}, "static_ips": {}, "snapshots": {}}
        self.save()
        for name in LAPTOP:
            self.tool(self.dir + "/laptop-bin/" + name, name)
        for name in BOX:
            self.tool(self.dir + "/box-bin/" + name, name)
        self.tool(self.dir + "/tailscale-tool", "tailscale", "/../../../..")
        for d in ("laptop-bin", "box-bin"):
            os.symlink(sys.executable, "%s/%s/python3" % (self.dir, d))
        for d in ("/tmp", "/snapshots", "/machines"):
            os.makedirs(self.dir + d)
        key = self.dir + "/home/.ssh/id_ed25519"
        os.makedirs(os.path.dirname(key), mode=0o700)
        spew(key, "rehearsal", 0o600)
        spew(key + ".pub", "ssh-ed25519 LAPTOPKEY you@laptop\n")

    def laptop(self):
        return {"PATH": self.dir + "/laptop-bin:/usr/bin:/bin", "HOME": self.dir + "/home", "TMPDIR": self.dir + "/tmp", "LC_ALL": "C", "USER": "you"}


def call(world, name, args):
    """One use of a tool. On the laptop it is counted, and may be the one that fails."""
    mode = ""
    if not world.here and name in ("aws", "ssh"):
        with open(world.dir + "/calls", "a") as f:
            f.write("%s %s\n" % (name, " ".join(args).replace("\n", " ")))
        fault = slurp(world.dir + "/fault").split()
        if len(fault) == 2 and fault[0].isdigit():
            left = int(fault[0]) - 1
            spew(world.dir + "/fault", "%d %s" % (left, fault[1])) if left else os.remove(world.dir + "/fault")
            mode = "" if left else fault[1]
    if mode:
        sys.stderr.write("Could not connect to the endpoint URL\n" if name == "aws" else "Connection closed by remote host\n")
    if mode == "before":
        return 255
    if mode == "after":
        os.dup2(os.open(os.devnull, os.O_WRONLY), 1)
    rc = getattr(world, name.replace("-", "_"))(args)
    sys.stdout.flush()
    return 255 if mode else rc


def main():
    verb, args = sys.argv[1], sys.argv[2:]
    if verb == "new":
        World(args[0]).new()
        out("A Lightsail account and a laptop to rehearse on are in %s. Run each command on them with:\n  %s run %s <command>" % (args[0], sys.argv[0], args[0]))
    elif verb == "run":
        world = World(args[0])
        command = ["/bin/sh", "-c", args[1]] if len(args) == 2 else args[1:]
        sys.exit(subprocess.run(command, env=world.laptop()).returncode)
    elif verb == "load":
        world = World(args[0])
        world.set_m(dict(world.m(args[1]), rps=float(args[2]), hours=48), args[1])
        world.proc(args[1])
        now = time.strftime("%Y-%m-%dT%H:00:00Z", time.gmtime())
        spew(world.root(args[1]) + "/var/lib/subrouter/token-usage.jsonl", json.dumps({"hour": now, "ttfb_ms_buckets": [0, 10, 100, 1000, 400, 40]}) + "\n")
    else:
        sys.exit(call(World(verb), args[0], args[1:]))


if __name__ == "__main__":
    main()

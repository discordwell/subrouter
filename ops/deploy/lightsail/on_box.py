"""The part of box.py that runs on a box, as root, sent over ssh's stdin:

  ssh <box> 'sudo -n python3 - <private address> <operation> [argument ...]' < on_box.py

It prints one JSON object. An operation that fails prints its reason on stderr and exits 1. The address
says which machine the caller means: a static address moves, and an operation that lands on another
machine changes nothing.

THE LOCK. A refresh token dies when a second daemon uses it, so one machine at a time may run the daemon
on a copy of the state. /etc/subrouter-machine names that machine by its EC2 instance ID, and a drop-in on
subrouter.service and on tailscaled.service compares the two at every start, a reboot's included:

  no file      nobody has moved this box yet; both run
  this one     both run
  another one  neither starts. A copy made from a snapshot boots like this
  held         neither starts. A machine that waits for the state, or has given it away
"""
import glob
import json
import os
import re
import subprocess
import sys
import time

# Test hook: prefixes the fixed paths. Empty in real use.
ROOT = os.environ.get("BOX_ROOT", "")
LOCK = "/etc/subrouter-machine"
MACHINE_ID = "/sys/class/dmi/id/board_asset_tag"
STATE = "/var/lib/subrouter"
ENV_FILE = "/etc/default/subrouter"
KEY = "/root/.ssh/subrouter-move"
KNOWN = "/root/.ssh/subrouter-move-known"
UNITS = ("subrouter.socket", "subrouter.service")
DROP_IN = """# Written by ops/deploy/lightsail/box.py. Only the machine that %s names may start this.
[Service]
ExecCondition=/bin/sh -c 'test "$$(cat %s 2>/dev/null || cat %s)" = "$$(cat %s)"'
""" % (LOCK, LOCK, MACHINE_ID, MACHINE_ID)

# What a box is: the program and the one to go back to, its settings and units, the word to Ubuntu's own
# updates that leaves it running, the state, and the Tailscale identity, whose address the daemon listens on. The host keys come last, since they change who the machine is to ssh.
PROGRAM = ["/usr/local/bin/subrouter", "/usr/local/bin/subrouter.previous", "/usr/local/bin/sr", ENV_FILE,
           "/etc/needrestart/conf.d/50-subrouter.conf", "/etc/systemd/system/subrouter.service", "/etc/systemd/system/subrouter.socket",
           "/etc/systemd/system/subrouter.service.d/"]
STATES = [STATE + "/", "/var/log/subrouter/", "/var/lib/tailscale/"]
HOST_KEYS = ["/etc/ssh/ssh_host_*"]


def fail(why):
    sys.exit(why)


def sh(*args, check=True):
    try:
        p = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True)
    except FileNotFoundError:
        if check:
            fail("there is no %s here" % args[0])
        return ""
    if check and p.returncode:
        fail("%s exited %d: %s" % (" ".join(args[:3]), p.returncode, (p.stderr or p.stdout).strip()[-400:]))
    return p.stdout


def read(path, default=""):
    try:
        with open(ROOT + path) as f:
            return f.read()
    except OSError:
        return default


def write(path, text, mode=0o644):
    os.makedirs(os.path.dirname(ROOT + path), exist_ok=True)
    with open(ROOT + path + ".new", "w") as f:
        os.chmod(f.fileno(), mode)
        f.write(text)
    os.replace(ROOT + path + ".new", ROOT + path)


def pause(seconds):
    sh("sleep", str(seconds))


def setting(name):
    m = re.search(r'^%s="?(.*?)"?$' % name, read(ENV_FILE), re.M)
    return m.group(1) if m else ""


def address():
    """Where the daemon listens for this tailnet. `sr config set listen` writes it into config.json alone."""
    m = re.search(r'"listen": *"([^"]+)"', read(STATE + "/config.json"))
    return m.group(1) if m else setting("SUBROUTER_ADDR")


# A process keeps the name of the file that it was started by, and `sr update` starts a worker from subrouter.new.
OURS = r"subrouter(\..*)?"


def daemons():
    """Every process of the program: the supervisor and its workers."""
    return [int(p) for p in sh("pgrep", "-x", OURS, check=False).split()]


def machine_id():
    return read(MACHINE_ID).strip()


def lock_state():
    named = read(LOCK).strip()
    return "none" if not named else "held" if named == "held" else "this" if named == machine_id() else "another"


def set_lock(named):
    write(LOCK, named + "\n")
    for unit in ("subrouter.service", "tailscaled.service"):
        write("/etc/systemd/system/%s.d/10-one-machine.conf" % unit, DROP_IN)
    sh("systemctl", "daemon-reload")


def healthy():
    return '"ok"' in sh("curl", "-fsS", "-m", "3", "http://%s/_subrouter/health" % address(), check=False)


def public_port():
    return int((re.search(r'"public_listen": *"[^"]*:(\d+)"', read(STATE + "/config.json")) or [0, 0])[1])


def memory():
    kb = {k: int(v) for k, v in re.findall(r"^(\w+): +(\d+)", read("/proc/meminfo"), re.M)}
    return {"total_mb": kb.get("MemTotal", 0) // 1024, "available_mb": kb.get("MemAvailable", 0) // 1024,
            "swap_mb": kb.get("SwapTotal", 0) // 1024,
            "swap_used_mb": (kb.get("SwapTotal", 0) - kb.get("SwapFree", 0)) // 1024}


def disk_used_gb():
    return round(int(sh("df", "-Pk", "/").splitlines()[1].split()[2]) / 1e6, 1)


# --- operations -----------------------------------------------------------------------------------------

def look():
    system = {"sshd", "tailscaled", "systemd-resolve", "systemd", "systemd-network", "chronyd"}
    listeners = set(re.findall(r'\(\("([^"]+)"', sh("ss", "-Hltnp", check=False)))
    return {"lock": lock_state(), "machine_id": machine_id(), "running": bool(daemons()), "healthy": healthy(),
            "listens": address(), "public_port": public_port(), "memory": memory(),
            "disk_used_gb": disk_used_gb(), "others": sorted(n for n in listeners - system if not re.fullmatch(OURS, n)),
            "host_keys": [" ".join(open(p).read().split()[:2]) for p in sorted(glob.glob(ROOT + "/etc/ssh/ssh_host_*_key.pub"))]}


def own():
    """Name this machine in the lock. Nothing starts or stops."""
    if lock_state() in ("held", "another"):
        fail("the lock on this machine says %s: it has given its state away, or waits for one" % lock_state())
    set_lock(machine_id())
    sh("sync")  # a snapshot made next holds the lock
    return {}


def hold():
    if daemons() and lock_state() in ("none", "this"):
        fail("a daemon runs here and this machine owns its state; stop it instead")
    set_lock("held")
    sh("systemctl", "stop", *UNITS, "tailscaled.service", check=False)
    return {}


def ready(*wanted):
    """Swap, rsync, the service's user, and Tailscale when asked, each only where it is missing."""
    sh("cloud-init", "status", "--wait", check=False)  # the first boot still holds apt's lock
    made = []
    if not memory()["swap_mb"]:
        swap = ROOT + "/swapfile"
        sh("fallocate", "-l", "3G", swap)
        os.chmod(swap, 0o600)
        sh("mkswap", swap)
        sh("swapon", swap)
        if "/swapfile" not in read("/etc/fstab"):
            write("/etc/fstab", read("/etc/fstab") + "/swapfile none swap sw 0 0\n")
        made.append("3 GB of swap")
    if not have("rsync"):
        sh("apt-get", "update", "-q")
        sh("apt-get", "install", "-yq", "rsync")
        made.append("rsync")
    if "tailscale" in wanted:
        if not have("tailscale"):
            sh("/bin/sh", "-c", "curl -fsSL https://tailscale.com/install.sh | sh")
            made.append("Tailscale")
        if not sh("getent", "passwd", "subrouter", check=False):
            sh("useradd", "--system", "--user-group", "--home-dir", STATE, "--shell", "/usr/sbin/nologin", "subrouter")
            made.append("the user subrouter")
    return {"made": made}


def have(command):
    return bool(sh("/bin/sh", "-c", "command -v " + command, check=False).strip())


def move_key(other, *host_keys):
    """This machine's own key for reading the other one, and the host keys to know it by."""
    os.makedirs(ROOT + "/root/.ssh", mode=0o700, exist_ok=True)
    if not read(KEY + ".pub"):
        sh("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "subrouter-move", "-f", ROOT + KEY)
    write(KNOWN, "".join("%s %s\n" % (other, k.replace("~", " ")) for k in host_keys), 0o600)
    return {"key": "~".join(read(KEY + ".pub").split()[:2])}


def trust(user, other, key):
    """Let the other machine's move key in, from its private address only."""
    distrust(user)
    path = "/home/%s/.ssh/authorized_keys" % user
    old = read(path)
    st = os.stat(ROOT + path)
    write(path, old + 'from="%s",no-agent-forwarding,no-port-forwarding,no-pty %s subrouter-move\n' % (other, key.replace("~", " ")), 0o600)
    os.chown(ROOT + path, st.st_uid, st.st_gid)
    return {}


def distrust(user):
    path = "/home/%s/.ssh/authorized_keys" % user
    old = read(path)
    kept = "".join(l for l in old.splitlines(True) if not l.rstrip().endswith(" subrouter-move"))
    if kept != old:
        st = os.stat(ROOT + path)
        write(path, kept, 0o600)
        os.chown(ROOT + path, st.st_uid, st.st_gid)
    for name in (KEY, KEY + ".pub", KNOWN):
        if os.path.exists(ROOT + name):
            os.remove(ROOT + name)
    return {}


def pull(user, other, which):
    """Copy the box from the other machine over their private addresses. `first` runs beside a daemon that
    writes, so a file may vanish; `last` runs after it stopped, and must copy everything."""
    if daemons():
        fail("a daemon runs here; its state is not overwritten")
    if lock_state() not in ("held", "another"):
        fail("the lock on this machine says %s, not held" % lock_state())
    paths = PROGRAM + STATES + (HOST_KEYS if which == "last" else [])
    p = subprocess.run(
        ["rsync", "-aR", "--no-implied-dirs", "--delete", "--ignore-missing-args", "--exclude=*.sock", "--timeout=60",
         "-e", "ssh -i %s -o BatchMode=yes -o ConnectTimeout=15 -o UserKnownHostsFile=%s" % (KEY, KNOWN),
         "--rsync-path=sudo -n rsync"] + ["%s@%s:%s" % (user, other, path) for path in paths] + [ROOT + "/"],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True)
    if p.returncode and not (p.returncode == 24 and which == "first"):
        fail("rsync exited %d: %s" % (p.returncode, p.stderr.strip()[-400:]))
    set_lock("held")  # the copied drop-ins may lack this machine's
    if not sh(ROOT + "/usr/local/bin/subrouter", "version", check=False):
        fail("the copied program does not run here")
    if which == "last":
        sh("systemctl", "restart", "ssh", check=False)
    return {"state_mb": int(sh("du", "-sm", ROOT + STATE).split()[0])}


def stop(seconds):
    """Give the state away: nothing here starts again, and what runs has some seconds to finish."""
    set_lock("held")
    sh("systemctl", "stop", "--no-block", *UNITS)
    waited = 0
    while daemons() and waited < int(seconds):
        pause(1)
        waited += 1
    cut = daemons()
    for pid in cut:
        sh("kill", "-KILL", str(pid), check=False)
    for _ in range(10):
        if not daemons():
            break
        pause(1)
    if daemons():
        fail("the daemon still runs after it was killed")
    sh("systemctl", "stop", "tailscaled.service")
    return {"waited": waited, "cut": bool(cut)}


def start():
    """Take the state: name this machine in the lock, then start Tailscale and the daemon."""
    set_lock(machine_id())
    sh("systemctl", "enable", *UNITS, check=False)
    sh("systemctl", "reset-failed", *UNITS, check=False)
    host = address().rsplit(":", 1)[0]
    sh("systemctl", "start", "tailscaled.service")
    for _ in range(60):
        if not host.startswith("100.") or host in sh("tailscale", "ip", "-4", check=False).split():
            break
        pause(1)
    else:
        fail("Tailscale did not come up with the address %s that the daemon listens on: sudo tailscale status" % host)
    sh("systemctl", "start", *UNITS)
    for _ in range(60):
        if healthy():
            return {}
        pause(1)
    fail("the daemon does not answer on %s: sudo journalctl -u subrouter -n 50" % address())


def readdress(old, new):
    """Put a machine's new private address where files here name its old one: the settings, and nginx."""
    changed = []
    nginx = [p[len(ROOT):] for p in glob.glob(ROOT + "/etc/nginx/**", recursive=True) if os.path.isfile(p) and not os.path.islink(p)]
    for path in [STATE + "/config.json"] + nginx:
        text = read(path)
        fixed = re.sub(r"(?<![\d.])%s(?!\.?\d)" % re.escape(old), new, text)
        if fixed != text:
            st = os.stat(ROOT + path)
            write(path, fixed, st.st_mode & 0o777)
            os.chown(ROOT + path, st.st_uid, st.st_gid)
            changed.append(path)
    if any(p.startswith("/etc/nginx") for p in changed):
        sh("nginx", "-t")
        sh("systemctl", "restart", "nginx")
    return {"changed": changed}


def counters():
    cpu = [int(v) for v in read("/proc/stat").split("\n")[0].split()[1:9]]
    vm = dict(l.split() for l in read("/proc/vmstat").splitlines() if l.startswith("pswp"))
    card = sh("ip", "route", "show", "default").split("dev ")[1].split()[0]
    net = next(l for l in read("/proc/net/dev").splitlines() if l.strip().startswith(card + ":")).split(":")[1].split()
    held = dict(re.findall(r"(\w+)_allowance_exceeded: (\d+)", sh("ethtool", "-S", card, check=False)))
    pressure = {k: int((re.search(r"some .*total=(\d+)", read("/proc/pressure/" + k)) or [0, 0])[1]) for k in ("cpu", "memory", "io")}
    return {"at": float(read("/proc/uptime").split()[0]), "total": sum(cpu), "idle": cpu[3] + cpu[4], "steal": cpu[7],
            "in": int(net[0]), "out": int(net[8]), "swap_in": int(vm.get("pswpin", 0)),
            "held_in": int(held.get("bw_in", 0)), "held_out": int(held.get("bw_out", 0)), "held_pps": int(held.get("pps", 0)),
            **{"wait_" + k: v for k, v in pressure.items()}}


def first_byte():
    """The time to the first byte of the turns of the last hour and this one, from the daemon's own buckets."""
    bounds, total = [.25, .5, 1, 2, 4, 8, 16, 32, 64, 128, 256, 512], [0] * 12
    since = time.strftime("%Y-%m-%dT%H", time.gmtime(time.time() - 3600))
    for line in read(STATE + "/token-usage.jsonl").splitlines():
        try:
            row = json.loads(line)
        except ValueError:
            continue
        if row.get("hour", "") >= since:
            for i, n in enumerate((row.get("ttfb_ms_buckets") or [])[:12]):
                total[i] += n
    count, out = sum(total), {}
    for name, share in (("half", .5), ("ninety", .9)):
        seen = 0
        for i, n in enumerate(total):
            if n and seen + n >= share * count:
                low = bounds[i - 1] if i else 0
                out[name] = round(low + (bounds[i] - low) * (share * count - seen) / n, 1)
                break
            seen += n
    return dict(out, turns=count)


def measure(seconds):
    if not daemons():
        fail("no daemon runs here, so there is nothing to measure")
    a = counters()
    pause(seconds)
    b = counters()
    d = {k: b[k] - a[k] for k in a}
    t, ticks = max(d["at"], 1e-9), max(d["total"], 1)
    log = sh("journalctl", "-u", "subrouter", "--since", "-%s sec" % seconds, "--no-pager", "-o", "cat", check=False)
    return {"seconds": round(t), "requests_per_second": round(log.count('msg="proxy request" ') / t, 1),
            "busy": round((d["total"] - d["idle"] - d["steal"]) / ticks, 3), "stolen": round(d["steal"] / ticks, 3),
            "mbit_in": round(d["in"] * 8 / t / 1e6, 1), "mbit_out": round(d["out"] * 8 / t / 1e6, 1),
            "held_in": d["held_in"], "held_out": d["held_out"], "held_pps": d["held_pps"],
            "swap_in_kb_s": round(d["swap_in"] * 4 / t), "memory": memory(), "disk_used_gb": disk_used_gb(),
            "waits": {k: round(d["wait_" + k] / t / 1e6, 3) for k in ("cpu", "memory", "io")}, "first_byte": first_byte()}


OPERATIONS = {f.__name__.replace("_", "-"): f for f in
              (look, own, hold, ready, move_key, trust, distrust, pull, stop, start, readdress, measure)}

if __name__ == "__main__":
    meant, name, args = sys.argv[1], sys.argv[2], sys.argv[3:]
    if meant not in re.findall(r"inet (\S+?)/", sh("ip", "-4", "-o", "addr")):
        print("this is not the machine at %s: an address has moved. Nothing was done" % meant, file=sys.stderr)
        sys.exit(3)
    print(json.dumps(OPERATIONS[name](*args)))

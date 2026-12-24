#!/usr/bin/env python3
"""on_machine.py VERB [JSON]: what roll.py asks of a machine, asked on that machine. A box runs it as root, over ssh; the laptop
runs it as its user. The answer is one line of JSON. No token is ever printed, in an error neither."""
import collections, datetime, glob, hashlib, http.client, json, os, plistlib, re, shutil, stat, subprocess, sys, time

ENV_FILE = "/etc/default/subrouter"
BOX = os.path.exists(ENV_FILE)
# What a copy of the state holds. Nothing with a login or a token in it: an old login is dead as soon as the program has renewed it.
KEPT = ("sessions.json", "session-burn.json", "admission.json", "peer-holds*.json", "usage-history.jsonl", "token-usage.jsonl", "error-events.jsonl",
        "codex-usage-scores.json", "worker-config.json", "standby-policy.json", "standby-state.json", "standby-supervisor.json", "auto-reset/*")


def box_env():
    out = subprocess.run(["env", "-i", "PATH=/usr/bin:/bin", "sh", "-c", 'set -a; . "$1" 2>/dev/null; env -0', "sh", ENV_FILE], capture_output=True, text=True).stdout
    return dict(e.split("=", 1) for e in out.split("\0") if "=" in e)


def seconds(text):
    """How often the daemon reads all its Codex accounts: 10m on every machine, and by default."""
    return sum(int(n) * {"h": 3600, "m": 60, "s": 1}[u] for n, u in re.findall(r"(\d+)([hms])", text)) or 600


class Machine:
    def __init__(self):
        if not BOX:
            home = os.path.expanduser("~")
            with open(home + "/Library/LaunchAgents/ai.manaflow.subrouter.plist", "rb") as f:
                job = plistlib.load(f)
            args = job["ProgramArguments"]
            said = lambda name, usual: args[args.index(name) + 1] if name in args else usual
            self.program, self.address, self.token = said("--worker-bin", args[0]), said("--addr", "127.0.0.1:31415"), ""
            self.state = (job.get("EnvironmentVariables") or {}).get("SUBROUTER_STATE_DIR") or home + "/.subrouter"
            self.sweeps = seconds(said("--sr-switch-interval", ""))
            self.log_file = job.get("StandardErrorPath") or home + "/Library/Logs/subrouter.err.log"
        else:
            env = box_env()
            self.program, self.address, self.token = "/usr/local/bin/subrouter", env.get("SUBROUTER_ADDR", ""), env.get("SUBROUTER_ADMIN_TOKEN", "")
            self.state = env.get("SUBROUTER_STATE_DIR") or "/var/lib/subrouter"
            self.sweeps = seconds(env.get("SUBROUTER_SR_SWITCH_INTERVAL", ""))

    def get(self, path, timeout=20):
        """An admin page of the worker that serves now, or None."""
        try:
            c = http.client.HTTPConnection(self.address, timeout=timeout)
            c.request("GET", "/_subrouter/" + path, headers={"Authorization": "Bearer " + self.token} if self.token else {})
            r = c.getresponse()
            body = r.read()
            return json.loads(body) if r.status in (200, 503) else None
        except (OSError, ValueError, http.client.HTTPException):
            return None

    def log(self, since, until=None):
        """The log's lines of a short time. A box's journal holds gigabytes: two days of it are minutes of work for the box."""
        until = until or time.time()
        since = max(since, until - 1800)
        if BOX:
            return subprocess.run(["timeout", "60", "journalctl", "-u", "subrouter", "--since", "@%d" % since, "--until", "@%d" % (until + 1), "-o", "cat", "--no-pager"], capture_output=True, text=True, errors="replace").stdout.splitlines()
        with open(self.log_file, "rb") as f:
            f.seek(max(0, os.path.getsize(self.log_file) - (64 << 20)))
            lines = f.read().decode("utf-8", "replace").splitlines()
        start = time.strftime("%Y/%m/%d %H:%M:%S", time.localtime(since))
        return [l for l in lines if l[:19] >= start and l[4:5] == "/"]


def digest(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for part in iter(lambda: f.read(1 << 20), b""):
            h.update(part)
    return h.hexdigest()


def built_from(path):
    """The commit that Go wrote into a program, and whether its tree was clean."""
    with open(path, "rb") as f:
        text = f.read()
    revision, changed = re.search(rb"vcs\.revision=([0-9a-f]{40})", text), re.search(rb"vcs\.modified=(true|false)", text)
    return revision and revision[1].decode(), bool(changed and changed[1] == b"false")


def when(text):
    try:
        return datetime.datetime.fromisoformat(re.sub(r"(\.\d{1,6})\d*", lambda m: m[1].ljust(7, "0"), text).replace("Z", "+00:00")).timestamp()
    except (TypeError, ValueError):
        return 0


def scores_age(m, rows):
    """How long ago the daemon last read all its Codex accounts, None when it has none. The supervisor takes a new worker only while that
    reading is younger than the time between two of them (gap-morning-1); one that failed is none."""
    if not any(r.get("provider") == "codex" and r.get("auth_mode") == "oauth" and r.get("serving") is not False for r in rows if isinstance(r, dict)):
        return None
    try:
        with open(m.state + "/codex-usage-scores.json") as f:
            last = json.load(f)
    except (OSError, ValueError):
        return 1e6
    return 1e6 if last.get("failed") else time.time() - when(last.get("fetched_at"))


def account(r):
    """A row of the status page: whether its login is dead, whether it takes a new chat now, and when its meters were read."""
    figures = r.get("normalized") or {}
    dead = r.get("revoked_since") or r.get("revoked_kind") or r.get("login_unusable") or r.get("serving") is False or (r.get("auth_checked") and not r.get("auth_valid"))
    return {"id": r.get("id"), "provider": r.get("provider"), "dead": bool(dead), "room": bool((figures.get("new_session") or {}).get("eligible")),
            "week": figures.get("weekly_headroom") or 0, "read": when(r.get("usage_fetched_at"))}


def facts(m, ask):
    health, traffic, rows = m.get("health") or {}, m.get("traffic") or {}, m.get("usage-status")
    ready, responses = m.get("ready") or {}, traffic.get("responses") or {}
    accounts = []
    for r in rows if isinstance(rows, list) else []:
        accounts.append(account(r))
    peers = [{"name": p.get("name"), "reachable": bool(p.get("reachable")), "accounts": [account(r) for r in p.get("accounts") or []]}
             for p in (m.get("peers/usage-status") or {}).get("peers") or []] if not BOX else []
    return {"now": time.time(), "commit": (health.get("build") or {}).get("commit") or "", "ok": bool(health.get("ok")), "ready": bool(ready.get("ok")),
            "installed": (built_from(m.program)[0] or "")[:12], "free_gb": round(shutil.disk_usage(m.state).free / 1e9, 1), "accounts": accounts, "peers": peers, "sweeps": m.sweeps,
            "scores_age": scores_age(m, rows if isinstance(rows, list) else []),
            "started": when(traffic.get("started_at")), "asked": traffic.get("requests", 0), "answered": responses.get("2xx", 0), "refused_4xx": responses.get("4xx", 0),
            "refused_5xx": traffic.get("proxy_5xx", 0), "provider_5xx": traffic.get("upstream_5xx", 0), "sockets": responses.get("other", 0), "gave_up": traffic.get("client_aborts", 0)}


def log(m, ask):
    """What the log says since then: turns sent on for each kind of agent, refusals for want of an account, and the commonest complaints."""
    turns, refusals, complaints, seen = collections.Counter(), collections.Counter(), collections.Counter(), 0
    for l in m.log(ask["since"]):
        if " INFO proxy request " in l or " INFO serving from remote pool " in l:  # on an account of its own, or on another machine's
            turns[(re.search(r" agent=(\S+)", l) or [0, "?"])[1]] += " method=POST " in l
            seen += bool(ask.get("session")) and ask["session"] in l
        if "account selection failed" in l:
            refusals[(re.search(r" reason=(\S+)", l) or [0, "?"])[1]] += 1
        c = re.match(r"\S+ \S+ (?:WARN|ERROR) (.*?)(?= [a-z_]+=|$)", l)
        if c:
            complaints[c[1][:90]] += 1
    return {"turns": +turns, "refusals": refusals, "complaints": complaints.most_common(6), "seen": seen}


def claims(m, ask):
    """Claims of a saved reset that run now. The record of a worker that left in the middle of one says "not finished" for good, so an old one does not count."""
    running = []
    for path in glob.glob(m.state + "/auto-reset/*.json"):
        try:
            with open(path) as f:
                d = json.load(f)
        except ValueError:
            continue  # being written, or torn: the program itself reads it as none
        if not d.get("finished") and not d.get("back_at") and time.time() - when(d.get("started_at")) < 900:
            running.append("%s since %s" % (d.get("account"), d.get("started_at")))
    return {"running": running}


def keep(m, ask):
    """Copies the program that runs, and the state without logins, to a folder that nothing else touches."""
    to = "%s-before-%s" % (m.state, ask["stamp"])
    os.makedirs(to + "/state/auto-reset", mode=0o700, exist_ok=True)
    os.chmod(to, 0o700)
    for pattern in KEPT:
        for path in glob.glob(os.path.join(m.state, pattern)):
            if os.path.isfile(path):
                shutil.copy2(path, os.path.join(to, "state", os.path.relpath(path, m.state)))
    shutil.copy2(m.program, to + "/subrouter")
    commit, clean = built_from(to + "/subrouter")
    return {"dir": to, "sha256": digest(to + "/subrouter"), "commit": commit, "clean": clean}


def take(m, ask):
    """Hands the kept program to the user who deploys it: a copy, which the deploy deletes."""
    shutil.copy2(ask["from"], ask["to"])
    os.chown(ask["to"], ask["uid"], -1)
    return {"sha256": digest(ask["to"])}


def aside(m, ask):
    """Before an older build starts. It takes the record of a refused claim by hand for a claim that may have used the reset, and would never claim there again."""
    moved, lost = [], []
    for path in glob.glob(m.state + "/auto-reset/*.json"):
        try:
            with open(path) as f:
                d = json.load(f)
        except ValueError:
            continue
        if d.get("by_hand") and d.get("sent") and not d.get("landed") and not d.get("back_at"):
            if d.get("refused"):
                os.replace(path, path + ".refused-by-hand-" + ask["stamp"])
                moved.append(d.get("account"))
            else:
                lost.append("%s, sent %s" % (d.get("account"), d.get("sent_at") or d.get("started_at")))
    return {"moved": moved, "lost": lost}


def door_state(m, ask):
    """Whether admin commands are open on the public address: what the setting says, what the worker said when it began, and whose tokens open them."""
    env = box_env()
    f = m.get("traffic") or {}
    began = when(f.get("started_at"))
    said = any("PUBLIC ADMIN IS ON" in l for l in m.log(began - 60, began + 60)) if began else False
    listed = subprocess.run([m.program, "token", "list", "--sessions", env.get("SUBROUTER_SESSIONS") or m.state + "/sessions.json"], capture_output=True, text=True).stdout
    admins = [l.split()[0] for l in listed.splitlines() if re.match(r"\S+\s+admin\s+active\b", l)]
    port = re.search(r"--public-addr[ =]\S*:(\d+)", env.get("SUBROUTER_EXTRA_ARGS", ""))
    return {"setting": env.get("SUBROUTER_PUBLIC_ADMIN", ""), "worker_says_on": said, "admins": admins, "listed": bool(listed.strip()), "port": int(port[1]) if port else 0}


def door_set(m, ask):
    """Writes or removes the one line, after a copy of the file. A running worker does not notice; the next one does."""
    with open(ENV_FILE) as f:
        lines = f.read().splitlines()
    want = [l for l in lines if not re.match(r"\s*(export\s+)?SUBROUTER_PUBLIC_ADMIN=", l)] + (["SUBROUTER_PUBLIC_ADMIN=1"] if ask["on"] else [])
    if want == lines:
        return {"changed": False}
    was, backup = os.stat(ENV_FILE), "%s.bak-%s" % (ENV_FILE, ask["stamp"])
    shutil.copy2(ENV_FILE, backup)
    os.chown(backup, was.st_uid, was.st_gid)
    new = ENV_FILE + ".new"
    with open(os.open(new, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, stat.S_IMODE(was.st_mode)), "w") as f:
        f.write("\n".join(want) + "\n")
    os.chown(new, was.st_uid, was.st_gid)
    os.chmod(new, stat.S_IMODE(was.st_mode))
    os.replace(new, ENV_FILE)
    return {"changed": True, "backup": backup}


VERBS = {f.__name__.replace("_", "-"): f for f in (facts, log, claims, keep, take, aside, door_state, door_set)}
if __name__ == "__main__":
    print(json.dumps(VERBS[sys.argv[1]](Machine(), json.loads(sys.argv[2]) if len(sys.argv) > 2 else {})))

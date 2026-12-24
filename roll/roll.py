#!/usr/bin/env python3
"""One build to one machine, the look afterwards, and the way back. Nothing here goes on to a next machine by itself.

  roll.py build COMMIT             builds it for the boxes and for this Mac, and keeps it in builds/
  roll.py upload MACHINE COMMIT    only brings the file to a box. Nothing that runs there notices
  roll.py to MACHINE COMMIT        brings that build there, watches for ten minutes what the clients get, and stops
  roll.py look MACHINE             the watch alone, for the build that runs there
  roll.py back MACHINE             to exactly the build that ran there before the last `to`
  roll.py door list|on|off|laptop|check BOX    admin commands over a box's public address, one step at a time

The last line begins with GO, BACK, DONE or STOP, and the exit code is 0 for all but STOP. A command that was cut off, or that
stopped because it could not reach a machine, can be given again: it goes on from what the machine says.
The machines stand in `machines` beside this file, what ran before in before/, each run's output in logs/."""
import calendar, fcntl, glob, hashlib, http.client, json, os, re, shlex, shutil, socket, ssl, subprocess, sys, tempfile, time, uuid

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.dont_write_bytecode = True
from on_machine import built_from, digest  # noqa: E402

MINUTES = float(os.environ.get("ROLL_MINUTES", 10))  # how long the clients are watched after a change. ROLL_ variables are for the rehearsal
MEASURE = int(os.environ.get("ROLL_MEASURE", 120))  # the least time, in seconds, that says how busy a machine is before a change
PATIENCE = int(os.environ.get("ROLL_PATIENCE", 600))  # how long a machine may be out of reach, in seconds
SSH = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=20", "-o", "ControlPath=none", "-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3"]
utc = lambda text: calendar.timegm(time.strptime(text, "%Y-%m-%d %H:%M"))
# When nothing may change: until the saved resets have ended (their last hours are 12-25 05:00 to 08:30), and the last hour of the Codex credits.
CLOSED = ((utc("2026-12-23 09:00"), utc("2026-12-25 08:30"), "saved resets end at 07:59"), (utc("2026-12-26 05:00"), utc("2026-12-26 06:30"), "Codex credits end at 05:51 and 06:11"))
TAKES = 50 * 60  # a run that begins must also be over before such a time
LOST = """What is lost by going back:
  - the new build's own repairs and commands. `sr` on this Mac belongs to the laptop's build.
  - for 4 to 9 minutes the daemon knows of no saved reset, until each account's page was read again. A chat that needs one waits or moves.
  - chats keep their accounts and logins stay. Turns that are running end where they are.
  - a claim by hand that got no answer on the new build holds back the old build's own claims on that account (named above, if any)."""


class Stop(Exception):
    pass


class Unreachable(Stop):
    pass


def say(text):
    line = "%s %s" % (time.strftime("%H:%M:%S", time.gmtime()), text)
    print(line, flush=True)
    if LOG:
        LOG.write(line + "\n")
        LOG.flush()


LOG = None
WAITED = []  # what the last line says about waiting


# ---- the clock -------------------------------------------------------------------------------------------------------------

def closed(now, takes=TAKES):
    """Why nothing may be changed now, or None."""
    for start, end, why in CLOSED:
        if start - takes < now < end:
            return "nothing may change from %s to %s UTC (%s), and a run takes up to %d minutes" % (
                time.strftime("%m-%d %H:%M", time.gmtime(start)), time.strftime("%m-%d %H:%M", time.gmtime(end)), why, takes // 60)


def the_time():
    pretend = os.environ.get("ROLL_NOW")
    return utc(pretend) if pretend else time.time()


# ---- machines and builds ---------------------------------------------------------------------------------------------------

class Machine:
    """One of the machines. `ask` runs a verb of on_machine.py there."""

    def __init__(self, name):
        for line in open(HERE + "/machines"):
            f = line.split()
            if len(f) >= 2 and f[0] == name:
                self.name, self.box, self.ssh = name, f[1] == "box", f[2] if len(f) > 2 else None
                return
        raise Stop("no machine %s in %s/machines" % (name, HERE))

    def run(self, command, data=None, patience=PATIENCE):
        """A command on the box that may be given twice. A connection that fails is tried again until patience runs out."""
        until = time.time() + patience
        while True:
            r = subprocess.run(SSH + [self.ssh, command], input=data, capture_output=True)
            if r.returncode != 255:
                return r
            why = (r.stderr.decode("utf-8", "replace").strip().splitlines() or ["ssh ended with 255"])[-1]
            if time.time() > until:
                raise Unreachable("%s could not be reached for %d s: %s" % (self.name, patience, why))
            say("   no connection to %s (%s), again in 10 s" % (self.name, why[:90]))
            time.sleep(10)

    def ask(self, verb, **ask):
        with open(HERE + "/on_machine.py", "rb") as f:
            program = f.read()
        if self.box:
            r = self.run("sudo -n python3 -I - %s %s" % (verb, shlex.quote(json.dumps(ask))), program)
        else:
            r = subprocess.run([sys.executable, "-I", "-", verb, json.dumps(ask)], input=program, capture_output=True)
        try:
            return json.loads(r.stdout.decode().strip().splitlines()[-1])
        except (IndexError, ValueError):
            raise Stop("%s did not answer `%s`: %s" % (self.name, verb, (r.stderr.decode("utf-8", "replace").strip().splitlines() or ["nothing said"])[-1][:200]))

    def before(self):
        try:
            with open("%s/before/%s.json" % (HERE, self.name)) as f:
                return json.load(f)
        except FileNotFoundError:
            return {}


class Build:
    """A build that is kept: builds/<commit>/ has the program for a box, the one for this Mac, and the deploy scripts of that commit."""

    def __init__(self, commit):
        found = glob.glob("%s/builds/%s*" % (HERE, commit)) if re.fullmatch(r"[0-9a-f]{8,40}", commit) else []
        if len(found) != 1:
            raise Stop("no build of %s is kept here. First: roll.py build %s" % (commit, commit))
        self.dir, self.commit = found[0], os.path.basename(found[0])
        self.scripts = self.dir + "/ops/deploy"

    def program(self, box):
        path = self.dir + ("/subrouter-linux-amd64" if box else "/subrouter")
        if not os.path.exists(path):
            raise Stop("%s is missing. Again: roll.py build %s" % (path, self.commit))
        commit, clean = built_from(path)
        if commit != self.commit or not clean:
            raise Stop("%s says that it was built from %s%s, not from %s" % (path, commit, "" if clean else " with changes", self.commit))
        return path


def build(commit):
    """From a plain clone: a build made in a linked worktree of this Mac has no commit written in it."""
    source = next((l.split()[1] for l in open(HERE + "/machines") if l.startswith("source ")), None)
    source = source and os.path.expanduser(source)
    git = lambda *a: subprocess.run(("git", "-C", source) + a, capture_output=True, text=True)
    if git("cat-file", "-e", commit + "^{commit}").returncode:
        git("fetch", "-q", "origin")
    full = git("rev-parse", "--verify", "-q", commit + "^{commit}").stdout.strip()
    if not full:
        raise Stop("%s has no commit %s" % (source, commit))
    to = "%s/builds/%s" % (HERE, full)
    if git("status", "--porcelain", "--untracked-files=no").stdout.strip():
        raise Stop("%s has changes: a build would not be %s" % (source, commit))
    if git("checkout", "-q", "--detach", full).returncode:
        raise Stop("could not check out %s in %s" % (commit, source))
    say("building %s, %s" % (full[:12], git("log", "-1", "--format=%s").stdout.strip()[:100]))
    for target in ("build", "build-linux"):
        r = subprocess.run(["make", "-C", source, target], capture_output=True, text=True)
        if r.returncode:
            raise Stop("make %s failed: %s" % (target, r.stderr.strip()[-400:]))
    os.makedirs(to, exist_ok=True)
    for name in ("subrouter", "subrouter-linux-amd64"):
        shutil.copy2("%s/bin/%s" % (source, name), to)
    tree = subprocess.run("git -C %s archive %s ops | tar -x -C %s" % (shlex.quote(source), full, shlex.quote(to)), shell=True)
    b = Build(full)
    b.program(True), b.program(False)
    if tree.returncode or not os.path.exists(b.scripts + "/lightsail/deploy-box.sh"):
        raise Stop("the deploy scripts of %s could not be unpacked" % commit)
    on_main = not git("merge-base", "--is-ancestor", full, "origin/main").returncode
    return "DONE: %s is built for the boxes and this Mac, in %s%s" % (full[:12], to, "" if on_main else ". It is NOT on origin/main as this clone knows it")


# ---- what the clients get --------------------------------------------------------------------------------------------------

def share(f):
    return (f["refused_4xx"] + f["refused_5xx"]) / max(1, f["answered"] + f["refused_4xx"] + f["refused_5xx"])


def refusing(now, before, over=False):
    """Why the clients are refused, or None. These counters see every answer of the worker, a 401 or 503 without a line in the log too.
    Some refusals are usual, so they are held against the time before."""
    refused = now["refused_4xx"] + now["refused_5xx"]
    told = "in the watched time %d requests were answered and %d refused (%d with 4xx, %d with the router's own 5xx); before the change %.1f%% were refused" % (
        now["answered"], refused, now["refused_4xx"], now["refused_5xx"], 100 * before.get("share", 0))
    if refused >= 10 and refused > now["answered"] or over and refused >= 5 and share(now) > 2 * before.get("share", 0) + 0.05:
        return told


def since(f, start):
    return {k: f[k] - start[k] for k in ("asked", "answered", "refused_4xx", "refused_5xx")}


def quiet(asked, answered, minutes, before):
    """Why too little came in to say that the machine is well, or None. No traffic is not good news."""
    usual = before.get("answered_a_minute", 0)
    if asked == 0 or answered == 0:
        return "no client %s in the last %d minutes (before the change %.1f a minute were answered), so nothing shows that clients are served" % (
            "asked anything" if asked == 0 else "got an answer", minutes, usual)
    if answered / minutes < usual / 3:
        return "only %.1f answers a minute, where it was %.1f before the change: clients are missing" % (answered / minutes, usual)


def clean_env(**more):
    """As a new terminal has it, and nothing of the agent that runs this."""
    keep = {k: os.environ[k] for k in ("HOME", "USER", "LOGNAME", "SHELL", "LANG", "TMPDIR") if k in os.environ}
    return dict(keep, TERM="dumb", PATH=os.path.expanduser("~/.local/bin") + ":/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", **more)


def real_turn(m, provider, account, here, meanwhile):
    """One word from the real Claude Code or Codex on this Mac, through the laptop's router, held to one account. What went wrong, or None.
    The clients get a home of their own that goes afterwards: a turn held to an account would write its organization into the owner's files,
    and `claude ACCOUNT` of claude-route refuses an account that lives on a box. Codex gets no socket for one that is not here: the laptop's
    router refuses that seven times before Codex asks without one."""
    began, said, session, ask = time.time() - 2, "", str(uuid.uuid4()), "Reply with exactly one word, in lowercase: ready"
    router = "http://127.0.0.1:31415"
    with tempfile.TemporaryDirectory() as own:
        os.makedirs(own + "/work")
        if provider == "claude":
            command = ["claude", "-p", ask, "--model", "haiku", "--session-id", session]
            env = clean_env(CLAUDE_CONFIG_DIR=own, CLAUDE_SECURESTORAGE_CONFIG_DIR=own, ANTHROPIC_BASE_URL=router, ANTHROPIC_AUTH_TOKEN="subrouter", DISABLE_AUTOUPDATER="1", CLAUDE_CODE_MAX_RETRIES="2",
                            CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1", ANTHROPIC_CUSTOM_HEADERS="X-Subrouter-Agent: claude\nX-Subrouter-Account-ID: " + account)
        else:
            table = 'model_providers.subrouter={name="Subrouter",base_url="%s/v1",experimental_bearer_token="subrouter",wire_api="responses",supports_websockets=%s,http_headers={"X-Subrouter-Agent"="codex","X-Subrouter-Account-ID"="%s"}}' % (router, "true" if here else "false", account)
            command = ["codex", "exec", "--skip-git-repo-check", "-s", "read-only", "-o", own + "/said", "-c", 'model_provider="subrouter"', "-c", table, ask]
            env = clean_env(CODEX_HOME=own)
        command[0] = shutil.which(command[0], path=env["PATH"]) or command[0]
        with open(own + "/out", "w+", errors="replace") as out, open(own + "/err", "w+", errors="replace") as err:
            try:
                p = subprocess.Popen(command, cwd=own + "/work", env=env, stdin=subprocess.DEVNULL, stdout=out, stderr=err)
            except OSError as e:
                return str(e)
            try:
                while p.poll() is None:  # a client asks again and again, and everybody else is refused as well in that time
                    if time.time() - began > 240:
                        return "no answer in 240 s"
                    time.sleep(3)
                    meanwhile()
            finally:
                p.kill()
                p.wait()
            out.seek(0), err.seek(0)
            said, more = out.read(), err.read()
        if provider == "codex":
            session = (re.search(r"^session id: (\S+)", more + said, re.M) or [0, ""])[1]
            said = open(own + "/said").read() if os.path.exists(own + "/said") else ""
    if "ready" not in said.lower():
        return "it answered: " + ((said + " " + more).strip().replace("\n", " ")[-300:] or "nothing, exit %d" % p.returncode)
    if not session or not m.ask("log", since=began, session=session)["seen"]:
        return "it was answered, but the log of %s has no turn of that chat (%s): something else answered" % (m.name, session or "no session id")


def turns(m, f, meanwhile):
    """A real turn of each provider that the machine has. (failed, not tried), both in words."""
    failed, untried = [], []
    for provider in ("claude", "codex"):
        mine = [a for a in f["accounts"] if a["provider"] == provider and not a["dead"]]
        held = mine if m.box else mine + [a for p in f["peers"] if p["reachable"] for a in p["accounts"] if a["provider"] == provider and not a["dead"]]
        able = sorted((a for a in held if a["room"]), key=lambda a: (a not in mine, -a["week"]))
        if not able:
            say("   a real turn of %s: not tried, %s" % (provider, "no account there has room" if held else "the machine has no such account"))
            untried += [provider + " (no account with room)"] if held else []
            continue
        for a in able[:2]:  # the second one because a provider may be busy
            wrong = real_turn(m, provider, a["id"], not m.box and a in mine, meanwhile)
            say("   a real turn of %s on %s: %s" % (provider, a["id"], wrong or "answered"))
            if not wrong:
                break
        else:
            failed.append("a real turn of %s failed: %s" % (provider, wrong))
    return failed, untried


def watch(m, commit, before, minutes=MINUTES):
    """Looks for some minutes what the clients of a machine get from this build. Raises Stop, or says what stays unproven."""
    def well():
        f = m.ask("facts")
        same(f, commit)
        if why := refusing(f, before):
            raise Stop(why)
        return f
    f, until = well(), time.time() + 30
    while f["answered"] + f["refused_4xx"] + f["refused_5xx"] < 20 and time.time() < until:  # enough to see whether all are refused
        time.sleep(3)
        f = well()
    failed, untried = turns(m, f, well)
    if failed:
        raise Stop("; ".join(failed))
    start = m.ask("facts")  # from here on no turn of our own is among the counted
    said, left = 0, minutes * 60
    while True:
        time.sleep(min(20, max(0, left)))
        f = well()
        left = start["now"] + minutes * 60 - f["now"]
        if why := refusing(since(f, start), before):
            raise Stop(why)
        if time.time() - said > 120 or left <= 0:
            said = time.time()
            say("   %d s: %d asked, %d answered, %d refused, %d gave up waiting" % (f["now"] - f["started"], f["asked"], f["answered"], f["refused_4xx"] + f["refused_5xx"], f["gave_up"]))
        if left <= 0:
            break
    l = m.ask("log", since=f["started"])
    say("   the log since then: turns %s; no account to give: %s; complaints: %s" % (l["turns"] or "none", l["refusals"] or "never", "; ".join("%s (%d)" % (w, n) for w, n in l["complaints"]) or "none"))
    new = since(f, start)
    if why := refusing(f, before, over=True) or refusing(new, before, over=True) or quiet(new["asked"], new["answered"], minutes, before):
        raise Stop(why)
    if not f["ready"]:
        raise Stop("the machine does not say that it is ready")
    known = before.get("accounts") or logins(f)
    for i in range(31):  # after a start the pages are read one after the other, for up to nine minutes
        have = logins(f)
        old = ["%s %s" % (a["provider"], a["id"]) for a in f["accounts"] if a["read"] < f["started"] and not a["dead"]]
        if not old or i == 30:
            break
        if i % 5 == 0:
            say("   waiting for new figures of %d account(s)" % len(old))
        time.sleep(20)
        f = m.ask("facts")
    if gone := [a for a in known if a not in have]:
        raise Stop("accounts that it had before are gone: " + ", ".join(gone))
    if dead := [a for a in known if known[a] and not have[a]]:
        raise Stop("logins that worked before do not work now: " + ", ".join(dead))
    if old:
        raise Stop("no new figures since the change for: " + ", ".join(old))
    laptop = f if not m.box else Machine("laptop").ask("facts")
    if away := [p["name"] for p in laptop["peers"] if not p["reachable"]] or ([] if laptop["peers"] else ["any box"]):
        raise Stop("the laptop does not reach " + ", ".join(away))
    say("   %d accounts, all with new figures, no login lost; the laptop reaches %s" % (len(have), " and ".join(p["name"] for p in laptop["peers"])))
    return untried


def logins(f):
    """Each account by provider and name, which may be one address with both, and whether its login works."""
    return {"%s %s" % (a["provider"], a["id"]): not a["dead"] for a in f["accounts"]}


def same(f, commit):
    if not f["ok"]:
        raise Stop("the machine does not answer as a router")
    if not commit.startswith(f["commit"] or "-"):
        raise Stop("%s serves there, not %s" % (f["commit"] or "nobody knows what", commit[:12]))


# ---- to a machine and back -------------------------------------------------------------------------------------------------

def taken(age, sweeps, forward):
    """Whether a worker that starts now is taken by the supervisor, and for a change forward also whether the way back then stays open for the
    ten minutes that the clients are watched. A new worker is ready only by a reading of all Codex accounts that is younger than the time
    between two of them, and makes its own first one only that long after its start (gap-morning-1)."""
    return age is None or age < (max(20, sweeps / 10) if forward else sweeps * 0.9)


def after_the_sweep(m, forward):
    """Waits until taken() holds, but not much longer than one round. Whether it holds."""
    began, told = time.time(), False
    while True:
        f = m.ask("facts")
        good = taken(f["scores_age"], f["sweeps"], forward)
        if good or time.time() - began > f["sweeps"] * 1.2 + 60:
            break
        if not told:
            say("   waiting for %s's own reading of its Codex accounts, every %d minutes: only right after it %s" % (
                m.name, f["sweeps"] // 60, "the way back stays open" if forward else "the supervisor takes another worker"))
        told = True
        time.sleep(min(60, max(5, f["sweeps"] - f["scores_age"])) if f["scores_age"] < f["sweeps"] else 8)
    if told:
        WAITED.append("%d min %02d s for %s's own reading of its Codex accounts" % (*divmod(int(time.time() - began), 60), m.name))
    return good


def no_claim(m, wait=600):
    until = time.time() + wait
    while running := m.ask("claims")["running"]:
        if time.time() > until:
            raise Stop("a claim of a saved reset has been running for ten minutes: " + "; ".join(running))
        say("   a claim is running (%s), waiting" % "; ".join(running))
        time.sleep(10)


def nobody_signs_in(wait=600):
    """The laptop's program must not change under a sign-in. Only sr itself counts, not a text that mentions it."""
    until, told = time.time() + wait, False
    while True:
        listed = subprocess.run(["ps", "-Awwo", "pid=,args="], capture_output=True, text=True, check=True).stdout
        found = [l.strip() for l in listed.splitlines() if re.match(r"\s*\d+\s+(\S*/)?(sr|cx|subrouter)\s+(server\s+login\b|(claude|codex)\s+(addr|add|move|remove|login)\b)", l)]
        if not found:
            return
        if time.time() > until:
            raise Stop("a sign-in has been open for ten minutes: " + "; ".join(found))
        if not told:
            say("   waiting for: " + "; ".join(found))
        told = True
        time.sleep(5)


def upload(m, b):
    """Brings the program to a folder of its own on the box. Again and again until it is whole there."""
    program = b.program(True)
    sha, to = digest(program), "roll/%s" % b.commit[:12]
    have = lambda: m.run("sha256sum %s/subrouter 2>/dev/null | cut -c1-64" % to).stdout.decode().strip()
    for i in range(6):
        if have() == sha:
            return sha
        say("   uploading %d MB to %s" % (os.path.getsize(program) >> 20, m.name))
        zipped = subprocess.Popen(["gzip", "-c", program], stdout=subprocess.PIPE)
        part = "%s/part-%s" % (to, uuid.uuid4().hex[:8])
        r = subprocess.run(SSH + [m.ssh, "mkdir -p -m 700 roll %s && rm -f %s/part-* && gunzip > %s && mv %s %s/subrouter" % (to, to, part, part, to)], stdin=zipped.stdout, capture_output=True)
        zipped.stdout.close()
        zipped.kill()
        zipped.wait()
        if r.returncode:
            say("   the upload broke off: %s" % (r.stderr.decode("utf-8", "replace").strip().splitlines() or ["exit %d" % r.returncode])[-1][:120])
            time.sleep(10)
    raise Unreachable("the build could not be brought to %s in six tries. Nothing was changed there" % m.name)


def deploy_box(m, scripts, sha, fetch):
    """deploy-box.sh, started on the box under a name that starts only once, so that a broken connection can neither stop nor double it."""
    run = "roll/run-" + stamp()
    with open(scripts + "/lightsail/deploy-box.sh", "rb") as f:
        script = f.read()
    m.run("mkdir -p -m 700 roll %s && cat > %s/deploy-box.sh" % (run, run), script)
    fetch(run + "/new")
    once = "mkdir started 2>/dev/null || exit 0; bash deploy-box.sh %s - $PWD/new > out 2>&1; echo $? > rc.next; rm -f new; mv rc.next rc" % sha
    start = "cd %s && (setsid sh -c '%s' </dev/null >/dev/null 2>&1 &)" % (run, once)
    say("   deploy-box.sh begins on %s (its output: ~/%s/out there)" % (m.name, run))
    shown, until = 0, time.time() + 1800
    m.run(start)
    while True:
        time.sleep(3)
        try:
            m.run("[ -d %s/started ] || { %s; }" % (run, start))  # a connection that broke before it began
            out = m.run("cat %s/rc 2>/dev/null || echo running; cat %s/out" % (run, run)).stdout.decode("utf-8", "replace").splitlines()
        except Unreachable as e:
            raise Unreachable("%s. Nobody knows how the deploy ended: it does not need this Mac, so it should go on there. When the box answers again: roll.py look %s says which build runs" % (e, m.name))
        shown = tell(out[1:], shown)
        if out[0] != "running":
            return int(out[0]), out[1:]
        if time.time() > until:
            raise Stop("deploy-box.sh has been running for 30 minutes. Its output: ~/%s/out on %s" % (run, m.name))


def tell(lines, shown):
    for l in lines[shown:]:
        if re.match(r"== |!!|DEPLOY|\s+(worker pid|accounts visible|public admin|isolation-check|rolled back|WARNING|backup)", l):
            say("   | " + l.rstrip()[:200])
    return len(lines)


def deploy_laptop(scripts, program):
    r = subprocess.run(["bash", scripts + "/macos/deploy-laptop.sh", program], stdin=subprocess.DEVNULL, capture_output=True, text=True,
                       env=dict(os.environ, GIT_CEILING_DIRECTORIES=HERE + "/builds"))  # or it takes the repository around this folder for its own
    out = (r.stdout + r.stderr).splitlines()
    tell(out, 0)
    return r.returncode, out


def change(m, scripts, program, sha, fetch):
    code, out = deploy_box(m, scripts, sha, fetch) if m.box else deploy_laptop(scripts, program)
    last = next((l.strip() for l in reversed(out) if re.match(r"DEPLOY (FAILED|INCOMPLETE)|!!", l)), out[-1].strip() if out else "it said nothing")
    return code, last


def runs(m):
    f = m.ask("facts")
    return f["commit"] if f["ok"] and f["commit"] else None


def stamp():
    return time.strftime("%Y%m%d-%H%M%S", time.gmtime())


def to(name, commit):
    b, m = Build(commit), Machine(name)
    if why := closed(the_time()):
        raise Stop("%s. Nothing was changed" % why)
    program, first = b.program(m.box), m.ask("facts")
    if not first["ok"] or not first["ready"]:
        raise Stop("%s is not well as it is now (%s). Nothing was changed" % (name, "not ready" if first["ok"] else "it does not answer"))
    say("%s runs %s, asked %d times since it started, %.1f%% refused, %d accounts, %.0f GB free" % (name, first["commit"], first["asked"], 100 * share(first), len(first["accounts"]), first["free_gb"]))
    if b.commit.startswith(first["commit"]):
        say("it has that build already: only the watch")
        return look(name)
    if first["installed"] != first["commit"]:
        raise Stop("%s runs %s, but %s is installed there: the build to go back to would not be the one that runs. Nothing was changed" % (name, first["commit"], first["installed"]))
    if first["free_gb"] < 2:
        raise Stop("%s has %.1f GB free. Nothing was changed" % (name, first["free_gb"]))
    sha = upload(m, b) if m.box else None
    if not m.box:
        nobody_signs_in()
    kept = m.ask("keep", stamp=stamp())
    if not kept["commit"] or not kept["commit"].startswith(first["commit"]):
        raise Stop("the copy of the running program is %s, not %s. Nothing was changed" % (kept["commit"], first["commit"]))
    say("kept: %s and the state without logins, in %s on %s" % (first["commit"], kept["dir"], name))
    second = m.ask("facts")
    while second["now"] - first["now"] < MEASURE:
        time.sleep(5)
        second = m.ask("facts")
    minutes = (second["now"] - first["now"]) / 60
    before = dict(kept, to=b.commit, at=time.strftime("%Y-%m-%d %H:%M:%S UTC", time.gmtime()), share=share(second), answered_a_minute=(second["answered"] - first["answered"]) / minutes,
                  accounts=logins(second))
    if not m.box:
        before["tools"] = subprocess.run(["git", "-C", tools() or "/", "rev-parse", "HEAD"], capture_output=True, text=True).stdout.strip()
    say("before the change: %.1f answers a minute, %.1f%% refused" % (before["answered_a_minute"], 100 * before["share"]))
    for _ in range(3):  # a claim may begin while it waits for the sweep, and take longer than the sweep is new
        if not after_the_sweep(m, True):
            raise Stop("%s has had no good reading of its Codex accounts for longer than usual, so its supervisor would not take a new worker. Nothing was changed" % name)
        if not m.ask("claims")["running"]:
            break
        no_claim(m)
    else:
        raise Stop("one claim after the other runs on %s. Nothing was changed" % name)
    if why := closed(the_time(), TAKES // 2):
        raise Stop("%s. Nothing was changed" % why)
    with open("%s/before/.%s.next" % (HERE, name), "w") as f:
        json.dump(before, f, indent=1)
    os.replace("%s/before/.%s.next" % (HERE, name), "%s/before/%s.json" % (HERE, name))
    code, last = change(m, b.scripts, program, sha, lambda new: m.run("cp roll/%s/subrouter %s" % (b.commit[:12], new)))
    now = runs(m)
    if not now or not b.commit.startswith(now):
        raise Stop("the deploy ended with %d (%s). %s" % (code, last, "The old build %s serves as before" % now if now and kept["commit"].startswith(now) else "Now %s serves there" % (now or "NOTHING")))
    if code:
        raise Stop("the new build serves, but the deploy ended with %d: %s" % (code, last))
    return look(name)


def look(name):
    m = Machine(name)
    before, commit = m.before(), runs(m)
    if not commit:
        raise Stop("%s does not answer as a router. The way back: roll.py back %s" % (name, name))
    if not before.get("to", "-").startswith(commit):
        if before.get("commit", "-").startswith(commit):
            raise Stop("%s runs %s, the build from before the last change to it, so that change did not go through or was taken back%s. It serves as before" % (
                name, commit, "" if not m.box else ". What the deploy said: " + last_words(m)))
        before = {}
        say("%s runs %s, of which no time before is known: only its own refusals and the traffic are judged" % (name, commit))
    untried = watch(m, commit, before)
    if before and m.box:
        m.run("rm -rf roll/%s" % commit)
    elif before:
        move_tools(before["to"])
    return "GO: %s runs %s and its clients are served%s%s" % (name, commit, ". NOT PROVEN: " + ", ".join(untried) if untried else "", ". The way back: roll.py back " + name if before else "")


def last_words(m):
    """The end of what the last deploy on a box said, with its exit code."""
    said = m.run("cd roll && d=$(ls -d run-* | tail -1) && echo \"$(cat $d/rc 2>/dev/null || echo no exit code)\" && tail -n 2 $d/out").stdout.decode("utf-8", "replace").split("\n")
    return "%s, %s" % (said[0] or "nothing", " ".join(l.strip() for l in said[1:] if l.strip())[-300:] or "without a word")


def back(name):
    m = Machine(name)
    was = m.before()
    if not was:
        raise Stop("nothing is kept of what ran on %s before: no before/%s.json" % (name, name))
    if why := closed(the_time()):
        say("CAREFUL: %s. After this, replace the worker a second time ten minutes before the last end" % why)
    now = m.ask("facts")
    if now["ok"] and now["commit"] and was["commit"].startswith(now["commit"]):
        return "BACK: %s runs %s already" % (name, now["commit"])
    a = m.ask("aside", stamp=stamp())
    if a["moved"]:
        say("put aside, so that the old build claims there again: the refused claim by hand on " + ", ".join(a["moved"]))
    if a["lost"]:
        say("LOOK: a claim by hand without an answer on %s. The old build will not claim there. If a reading ten minutes after it still lists the reset, claim it by hand" % "; ".join(a["lost"]))
    say(LOST)
    say("%s goes from %s back to %s, kept in %s" % (name, now["commit"] or "a build that does not answer", was["commit"][:12], was["dir"]))
    scripts = Build(was["to"]).scripts
    uid = lambda: int(m.run("id -u").stdout)
    after_the_sweep(m, False)
    until = time.time() + 720
    while True:
        code, last = change(m, scripts, was["dir"] + "/subrouter", was["sha256"], lambda new: m.ask("take", **{"from": was["dir"] + "/subrouter", "to": m.run("pwd").stdout.decode().strip() + "/" + new, "uid": uid()}))
        f = m.ask("facts")
        if not re.search("supervisor (did not take|kept the old worker)", last) or time.time() > until:
            break
        say("   the supervisor did not take the old build. A try harms nothing: again in 30 s")
        time.sleep(30)
    if not f["ok"] or not f["commit"] or not was["commit"].startswith(f["commit"]):
        raise Stop("going back ended with %d (%s), and %s serves there" % (code, last, f["commit"] or "NOTHING"))
    if not m.box and was.get("tools"):
        move_tools(was["tools"], forward=False)
    try:
        watch(m, was["commit"], {"share": was["share"]}, minutes=min(3, MINUTES))
    except Unreachable:
        raise
    except Stop as e:
        raise Stop("%s runs %s again, but %s" % (name, f["commit"], e))
    return "BACK: %s runs %s again and its clients are served" % (name, f["commit"])


def tools():
    """The checkout that this Mac's agents read their instructions about the router from."""
    link = os.path.expanduser("~/.claude/skills/subrouter")
    return subprocess.run(["git", "-C", os.path.realpath(link), "rev-parse", "--show-toplevel"], capture_output=True, text=True).stdout.strip() if os.path.exists(link) else ""


def move_tools(commit, forward=True):
    """The instructions follow the build. deploy-laptop.sh moves them only when srq changed."""
    top = tools()
    if not top:
        return
    git = lambda *a: subprocess.run(("git", "-C", top) + a, capture_output=True, text=True)
    git("fetch", "-q", "origin")
    if git("symbolic-ref", "-q", "HEAD").returncode == 0 or git("status", "--porcelain", "--untracked-files=no").stdout.strip() or forward and git("merge-base", "--is-ancestor", commit, "origin/main").returncode:
        return say("BY HAND: %s is on a branch, has changes, or %s is not on main, so the agents' instructions stay as they are" % (top, commit[:12]))
    say("the agents' instructions (%s) are now those of %s" % (top, commit[:12]) if git("checkout", "-q", "--detach", commit).returncode == 0 else "BY HAND: could not move %s to %s" % (top, commit[:12]))


# ---- admin commands over a box's public address ------------------------------------------------------------------------------

def public(address, pin, path, token=None):
    """The status of a public page, over a connection that is only used if its certificate is the known one."""
    host, _, port = address.partition(":")
    raw = socket.create_connection((host, int(port or 443)), timeout=20)
    loose = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    loose.check_hostname, loose.verify_mode = False, ssl.CERT_NONE
    with loose.wrap_socket(raw, server_hostname=None) as s:
        if hashlib.sha256(s.getpeercert(binary_form=True)).hexdigest() != pin:
            raise Stop("the certificate at the public address is not the pinned one. Nothing was sent")
        c = http.client.HTTPConnection(host)
        c.sock = s
        c.request("GET", path, headers={"Authorization": "Bearer " + token} if token else {})
        r = c.getresponse()
        r.read()
        return r.status


def door(step, name):
    m, codex = Machine(name), os.path.expanduser("~/.subrouter/codex/servers.json")
    if not m.box:
        raise Stop("only a box has a public address")
    if step in ("on", "off"):
        if why := closed(the_time()):
            raise Stop("%s. Nothing was changed" % why)
        r = m.ask("door-set", on=step == "on", stamp=stamp())
        s = m.ask("door-state")
        return "DONE: the setting on %s is %s%s. The worker that runs now says %s; the next one goes by the setting" % (
            name, s["setting"] or "not there", " (a copy of the file as it was: %s)" % r["backup"] if r["changed"] else ", as it was", "ON" if s["worker_says_on"] else "nothing of it")
    s = m.ask("door-state")
    if step == "list":
        if not s["listed"]:
            raise Stop("the tokens of %s could not be listed" % name)
        return "DONE: %s has the setting %s, its worker says %s, and these admin tokens would open it from anywhere: %s" % (name, s["setting"] or "not set", "ON" if s["worker_says_on"] else "off", ", ".join(s["admins"]) or "none")
    with open(codex) as f:
        entry = next((e for e in json.load(f)["servers"] if e["name"] == name), None)
    with open(os.path.expanduser("~/.subrouter/remote-pools.json")) as f:
        peer = next((p for p in json.load(f)["peers"] if p["name"] == name), None)
    if not entry or not peer:
        raise Stop("the laptop knows no %s in servers.json or remote-pools.json" % name)
    address, pin, named = peer["url"].split("://", 1)[1].rstrip("/"), peer["fingerprint"].lower(), entry.get("adminToken", "")
    if not named.startswith("srk_"):
        raise Stop("the admin token that servers.json holds for %s is not a named one, and a box takes no other over its public address" % name)
    if step == "laptop":
        shutil.copy2(codex, "%s.bak-%s" % (codex, stamp()))
        r = subprocess.run([os.path.expanduser("~/bin/sr"), "server", "set-public", name, "--url", peer["url"], "--fingerprint", pin, "--token-file", "-"], input=named + "\n", capture_output=True, text=True, env=clean_env())
        if r.returncode:
            raise Stop("sr server set-public: " + (r.stderr or r.stdout).replace(named, "...").strip()[-300:])
        return "DONE: the laptop has %s's public address, pin and named token. The file as it was: %s.bak-*" % (name, codex)
    if step != "check":
        raise Stop("door has the steps list, on, off, laptop and check")
    if not s["worker_says_on"]:
        raise Stop("the worker on %s did not say that public admin is on (the setting is %s)" % (name, s["setting"] or "not there"))
    wrong = "srk_" + hashlib.sha256(os.urandom(32)).hexdigest()
    page, bad = "/_subrouter/drain-status", []
    for what, path, token, want in (("no token", page, None, 401), ("a wrong token", page, wrong, 401), ("the laptop's peer token", page, peer["token"], 401), ("no token, a claim", "/_subrouter/claude-reset", None, 401),
                                    ("the named admin token, transcripts", "/_subrouter/transcripts", named, 404), ("the named admin token", page, named, 200)):
        got = public(address, pin, path, token)
        say("   %s: %d, wanted %d" % (what, got, want))
        bad += [] if got == want else ["%s got %d" % (what, got)]
    if bad:
        raise Stop("%s. To close it: roll.py door off %s, then roll.py to with the build that runs, or a reload of its service" % ("; ".join(bad), name))
    r = subprocess.run([os.path.expanduser("~/bin/sr"), "server", "status", name], capture_output=True, text=True, env=dict(clean_env(), SUBROUTER_TAILSCALE_BIN="/usr/bin/false"))
    if "via public admin" not in r.stdout + r.stderr:
        raise Stop("the door is right, but without Tailscale `sr server status %s` does not go through it. First: roll.py door laptop %s" % (name, name))
    say("   without Tailscale `sr server status %s` goes through it" % name)
    return "DONE: %s takes admin commands over its public address, from a named admin token alone" % name


def main(args):
    global LOG
    verbs = {"build": (build, 1), "upload": (lambda n, c: "DONE: the build is on %s, sha256 %s" % (n, upload(Machine(n), Build(c))[:16]), 2), "to": (to, 2), "look": (look, 1), "back": (back, 1), "door": (door, 2)}
    if not args or args[0] not in verbs or len(args) - 1 != verbs[args[0]][1]:
        print(__doc__)
        return 2
    for d in ("logs", "before", "builds"):
        os.makedirs("%s/%s" % (HERE, d), exist_ok=True)
    LOG = open("%s/logs/%s-%s.log" % (HERE, stamp(), "-".join(args)), "a")
    lock = open(HERE + "/logs/.lock", "w")
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        last = verbs[args[0]][0](*args[1:])
    except BlockingIOError:
        last = "STOP: another roll.py is running"
    except Unreachable as e:  # says nothing about the build, so it names no way back
        last = "STOP: %s%s" % (e, "" if "roll.py look" in str(e) or "Nothing was changed" in str(e) else ". That is no fault of the build. When it answers again: roll.py look %s" % args[1])
    except Stop as e:
        last = "STOP: %s" % e
        if args[0] in ("to", "look") and not re.search("Nothing was changed|serves as before", last) and os.path.exists("%s/before/%s.json" % (HERE, args[1])) and "roll.py back" not in last:
            last += ". The way back, if it runs the new build: roll.py back %s" % args[1]
    except KeyboardInterrupt:
        last = "STOP: interrupted. A deploy that had begun goes on by itself: roll.py look %s" % (args[1] if len(args) > 1 else "")
    except Exception as e:  # noqa: BLE001
        last = "STOP: roll.py itself failed (%s: %s). What the machine runs: roll.py look" % (type(e).__name__, e)
    if WAITED:
        last += ". It waited " + " and ".join(WAITED)
    say(last)
    return 1 if last.startswith("STOP") else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

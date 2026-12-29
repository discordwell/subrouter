#!/usr/bin/env python3
"""Tests of ops/deploy/lightsail/GUIDE.md and of box.py and on_box.py beside it, on the stand-ins of lightsail_world.py.

  python3 ops/deploy/tests/lightsail_test.py                    all of them
  python3 ops/deploy/tests/lightsail_test.py -k <part of a name>
  python3 ops/deploy/tests/lightsail_test.py --names            one name a line, for lightsail_test.go

The scripts run as they are. Every test ends by asking that no two daemons ran on one state, that no daemon
used a login another had refreshed, and that no two machines had one Tailscale identity.
"""
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.realpath(__file__))
REPO = os.path.realpath(HERE + "/../../..")
WORLD = HERE + "/lightsail_world.py"
KIT = REPO + "/ops/deploy/lightsail/"
sys.path.insert(0, HERE)
sys.dont_write_bytecode = True
from lightsail_world import PIN, World, slurp, spew  # noqa: E402


class Kit(unittest.TestCase):
    maxDiff = None

    def setUp(self):
        top = tempfile.mkdtemp(prefix="lightsail-kit.")
        self.addCleanup(shutil.rmtree, top, ignore_errors=True)
        self.dir = top + "/world"
        subprocess.run([sys.executable, WORLD, "new", self.dir], check=True, stdout=subprocess.DEVNULL)

    def tearDown(self):
        if not getattr(self, "expects_violations", False):
            self.assertEqual(slurp(self.dir + "/violations"), "")

    # --- the laptop

    def run_(self, *command, folder=None):
        p = subprocess.run([sys.executable, WORLD, "run", folder or self.dir, *command], cwd=REPO,
                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT, universal_newlines=True)
        return p.returncode, p.stdout

    def box(self, *args, rc=0, folder=None):
        got, text = self.run_(KIT + "box.py", *args, folder=folder)
        self.assertEqual(got, rc, "box.py %s said:\n%s" % (" ".join(args), text))
        return text

    def calls(self):
        return slurp(self.dir + "/calls").splitlines()

    # --- the machines

    def world(self, folder=None):
        return World(folder or self.dir)

    def units(self, name, folder=None):
        return sorted(u for u, s in self.world(folder).m(name)["units"].items() if s == "active" and re.match("subrouter|tailscaled", u))

    def on(self, name, command):
        """Run a command on a machine, as a person on it would."""
        w = self.world()
        return subprocess.run(["/bin/sh", "-c", command], env=w.boxed(name), stdout=subprocess.PIPE, stderr=subprocess.STDOUT, universal_newlines=True).stdout

    def a_box(self, name="box", plan="small_3_0", public=True):
        """A finished box that serves with a login: made by create and the real bootstrap.sh."""
        self.box("create", name, "--plan", plan, "--region", "us-east-1")
        self.run_("mkdir -p ~/.ssh ~/.subrouter && echo 'Include ~/.config/subrouter/boxes/*.ssh_config' > ~/.ssh/config")
        rc, text = self.run_("go build -o $TMPDIR/subrouter ./cmd/subrouter && SUBROUTER_PUBLIC_PORT=31416 SUBROUTER_BOX_NAME=%s "
                             "ops/deploy/lightsail/push-box.sh bootstrap $TMPDIR/subrouter --host %s-public" % (name, name))
        self.assertEqual(rc, 0, text)
        address = re.search(r"tailnet address: (\S+)", text).group(1)
        if public:
            self.run_("aws lightsail open-instance-public-ports --region us-east-1 --instance-name %s --port-info fromPort=31416,toPort=31416,protocol=TCP" % name)
        if name == "box":
            rc, text = self.run_("echo %s > ~/turns; echo %s > ~/commands; sr box add %s --address https://%s:31416 --near %s --pin %s --token-file ~/turns --admin-token-file ~/commands && sr claude move work %s"
                                 % (tuple(re.findall(r"^(?:Turns|Commands) token: +(\S+)", text, re.M)) + (name, address, address, PIN, name)))
            self.assertEqual(rc, 0, text)
        return address

    def answers(self, folder=None, address="203.0.113.10"):
        return self.run_("curl", "-sk", "https://%s:31416/_subrouter/health" % address, folder=folder)[0] == 0

    def ends_on(self, name, off=None, folder=None):
        """One machine serves at the box's address, and the other has given everything away."""
        w = self.world(folder)
        self.assertEqual(self.units(name, folder), ["subrouter.service", "subrouter.socket", "tailscaled.service"])
        self.assertEqual(w.a["static_ips"]["box-ip"]["attachedTo"], name)
        self.assertTrue(self.answers(folder))
        self.assertNotIn("subrouter-move", slurp(w.root(name) + "/home/ubuntu/.ssh/authorized_keys"))
        self.assertFalse(os.path.exists(w.root(name) + "/root/.ssh/subrouter-move"))
        if off:
            self.assertEqual(self.units(off, folder), [])
            self.assertNotIn("subrouter-move", slurp(w.root(off) + "/home/ubuntu/.ssh/authorized_keys"))
        self.assertEqual(slurp(w.dir + "/violations"), "")

    # --- create

    def test_create_makes_a_machine_that_bootstrap_takes(self):
        self.a_box(public=False)
        w = self.world()
        self.assertEqual([p["fromPort"] for p in w.a["instances"]["box"]["ports"]], [22])
        self.assertIn("SwapTotal: 3145728 kB", slurp(w.root("box") + "/proc/meminfo"))
        self.assertIn("/swapfile none swap", slurp(w.root("box") + "/etc/fstab"))
        self.assertIn("Nothing was changed", self.box("create", "box"))

    def test_create_check_changes_nothing(self):
        text = self.box("create", "box", "--plan", "small_3_0", "--region", "us-east-1", "--check")
        self.assertIn("[1/4] Make the instance box on small_3_0", text)
        self.assertEqual(self.world().a["instances"], {})
        self.assertFalse(os.path.exists(self.dir + "/home/.config"))

    def test_create_leaves_a_machine_of_that_name_alone(self):
        self.a_box()
        os.remove(self.dir + "/home/.config/subrouter/boxes/box.json")
        self.assertIn("exists already", self.box("create", "box", "--plan", "small_3_0", "--region", "us-east-1", rc=1))

    def test_adopt_a_box_made_by_hand(self):
        self.a_box()
        shutil.rmtree(self.dir + "/home/.config")
        self.assertIn("Its daemon answers", self.box("adopt", "box", "--instance", "box", "--region", "us-east-1"))
        self.box("resize", "box", "--plan", "medium_3_0")
        self.ends_on("box-2", off="box")

    # --- resize and back

    def test_resize_up_then_back_brings_the_state_home(self):
        self.a_box()
        text = self.box("resize", "box", "--plan", "xlarge_3_0")
        self.ends_on("box-2", off="box")
        self.assertIn("box runs on box-2, xlarge_3_0", text)
        self.assertIn("Nothing to do", self.box("resize", "box", "--plan", "xlarge_3_0"))
        self.box("back", "box")
        self.ends_on("box", off="box-2")
        self.box("back", "box")
        self.ends_on("box-2", off="box")

    def test_a_box_that_was_updated_and_given_another_port_can_be_moved(self):
        """sr update has the new worker started as subrouter.new, and a process keeps the name that it was started by. A new
        port stands in config.json alone. Both made resize refuse a box that was well."""
        self.a_box()
        w = self.world()
        root = w.root("box")
        w.set_m(dict(w.m("box"), worker="subrouter.new"), "box")
        settings = slurp(root + "/var/lib/subrouter/config.json")
        spew(root + "/var/lib/subrouter/config.json", settings.replace("{", '{\n  "listen": "100.64.0.10:31500",', 1))
        spew(root + "/usr/local/bin/subrouter.previous", "the build of before")
        spew(root + "/etc/needrestart/conf.d/50-subrouter.conf", "not the router")
        self.box("resize", "box", "--plan", "medium_3_0")
        self.ends_on("box-2", off="box")
        for left_behind in ("/usr/local/bin/subrouter.previous", "/etc/needrestart/conf.d/50-subrouter.conf"):
            self.assertEqual(slurp(w.root("box-2") + left_behind), slurp(root + left_behind))

    def test_resize_to_the_plan_of_the_earlier_machine_makes_no_third(self):
        self.a_box()
        self.box("resize", "box", "--plan", "medium_3_0")
        self.assertIn("no new machine is made", self.box("resize", "box", "--plan", "small_3_0"))
        self.ends_on("box", off="box-2")
        self.assertEqual(sorted(self.world().a["instances"]), ["box", "box-2"])

    def test_a_third_and_a_fourth_machine(self):
        self.a_box()
        self.box("resize", "box", "--plan", "medium_3_0")
        text = self.box("resize", "box", "--plan", "large_3_0")
        self.ends_on("box-3", off="box-2")
        for left in ("box-2", "box"):  # both still cost money
            self.assertIn("delete-instance --region us-east-1 --instance-name %s\n" % left, text)
        self.run_("aws lightsail delete-instance --region us-east-1 --instance-name box-2")
        self.box("resize", "box", "--plan", "xlarge_3_0")  # a new machine of an old name, with other host keys
        self.ends_on("box-2", off="box-3")

    def test_resize_down_copies_to_a_smaller_disk(self):
        self.a_box(plan="large_3_0")
        self.assertIn("cannot come from a snapshot", self.box("resize", "box", "--plan", "small_3_0", "--whole-disk", rc=1))
        self.box("resize", "box", "--plan", "small_3_0")
        self.ends_on("box-2", off="box")

    def test_check_and_prepare_stop_nothing(self):
        self.a_box()
        before = json.dumps(self.world().a["instances"], sort_keys=True)
        self.box("resize", "box", "--plan", "medium_3_0", "--check")
        self.assertEqual(json.dumps(self.world().a["instances"], sort_keys=True), before)
        self.assertIn("box still serves", self.box("resize", "box", "--plan", "medium_3_0", "--prepare"))
        self.assertTrue(self.answers())
        self.assertFalse([c for c in self.calls() if re.search(r" stop \d+", c)])
        self.box("resize", "box", "--plan", "medium_3_0")
        self.ends_on("box-2", off="box")

    def test_a_failed_first_copy_never_stops_the_old_daemon(self):
        self.a_box()
        spew(self.dir + "/fault", "rsync first")
        self.assertIn("STOP: pull on box-2: rsync exited 12", self.box("resize", "box", "--plan", "medium_3_0", rc=1))
        self.assertTrue(self.answers())
        self.assertFalse([c for c in self.calls() if re.search(r" stop \d+", c)])
        self.box("resize", "box", "--plan", "medium_3_0")
        self.ends_on("box-2", off="box")

    def test_a_failed_last_copy_starts_the_old_daemon_again(self):
        self.a_box()
        spew(self.dir + "/fault", "rsync last")
        self.assertIn("the last copy failed, so box serves again", self.box("resize", "box", "--plan", "medium_3_0", rc=1))
        self.assertTrue(self.answers())
        self.box("resize", "box", "--plan", "medium_3_0")
        self.ends_on("box-2", off="box")

    def test_a_stuck_turn_is_cut_after_the_wait(self):
        self.a_box()
        w = self.world()
        w.set_m(dict(w.m("box"), draining=600), "box")
        self.assertIn("stopped after 7 seconds, with turns cut", self.box("resize", "box", "--plan", "medium_3_0", "--wait", "7"))
        self.ends_on("box-2", off="box")

    def test_the_whole_disk_takes_nginx_along_and_its_copy_boots_silent(self):
        self.a_box()
        w = self.world()
        conf = w.root("box") + "/etc/nginx/sites-available/site"
        spew(conf, "listen 172.26.0.11:443; # not 172.26.0.110\n")
        self.assertIn("also runs nginx", self.box("resize", "box", "--plan", "medium_3_0", rc=1))
        tag = w.root("box") + "/sys/class/dmi/id/board_asset_tag"
        own = slurp(tag)
        spew(tag, "Not Specified\n")
        self.assertIn("would start a second daemon", self.box("resize", "box", "--plan", "medium_3_0", "--whole-disk", rc=1))
        self.assertEqual(w.a["snapshots"], self.world().a["snapshots"])
        spew(tag, own)
        self.box("resize", "box", "--plan", "medium_3_0", "--whole-disk")
        self.ends_on("box-2", off="box")
        self.assertEqual(slurp(conf.replace("machines/box/", "machines/box-2/")), "listen 172.26.0.12:443; # not 172.26.0.110\n")

    def test_the_other_box_learns_the_new_private_address(self):
        self.a_box()
        self.a_box("second")
        state = self.world().root("second") + "/var/lib/subrouter/"
        spew(state + "config.json", '{"boxes": [{"name": "box", "address": "https://172.26.0.11:31416"}]}', 0o600)
        self.box("resize", "box", "--plan", "medium_3_0")
        self.assertIn("https://172.26.0.13:31416", slurp(state + "config.json"))
        self.assertEqual(os.stat(state + "config.json").st_mode & 0o777, 0o600)

    def test_resize_a_box_whose_public_ssh_is_closed(self):
        self.a_box()
        path = self.dir + "/home/.config/subrouter/boxes/box.json"
        spew(path, json.dumps(dict(json.loads(slurp(path)), ssh="ubuntu@box")))
        key = slurp(self.world().root("box") + "/etc/ssh/ssh_host_ed25519_key.pub").split()
        spew(self.dir + "/home/.ssh/known_hosts", "box %s %s\n" % tuple(key[:2]))
        self.run_("aws lightsail put-instance-public-ports --region us-east-1 --instance-name box --port-infos '[{\"fromPort\": 31416, \"toPort\": 31416, \"protocol\": \"tcp\"}]'")
        self.box("resize", "box", "--plan", "medium_3_0")
        self.ends_on("box-2", off="box")
        self.assertEqual([p["fromPort"] for p in self.world().a["instances"]["box-2"]["ports"]], [31416])
        self.box("back", "box")
        self.ends_on("box", off="box-2")

    # --- one daemon on one state

    def test_a_machine_that_gave_its_state_away_starts_nothing(self):
        self.a_box()
        self.box("resize", "box", "--plan", "medium_3_0")
        self.on("box", "systemctl start subrouter.socket subrouter.service tailscaled.service")
        self.assertNotIn("subrouter.service", self.units("box"))
        self.run_("aws lightsail stop-instance --region us-east-1 --instance-name box; aws lightsail start-instance --region us-east-1 --instance-name box")
        self.assertNotIn("subrouter.service", self.units("box"))
        self.assertNotIn("tailscaled.service", self.units("box"))

    def test_a_second_daemon_on_one_state_is_refused(self):
        self.a_box()
        self.box("resize", "box", "--plan", "medium_3_0")
        # Somebody takes the lock off the old machine. Its daemon would now start at the next boot.
        shutil.copy(self.world().root("box") + "/sys/class/dmi/id/board_asset_tag", self.world().root("box") + "/etc/subrouter-machine")
        for verb in (["back", "box"], ["back", "box", "--prepare"]):
            self.assertRegex(self.box(*verb, rc=1), "may both run the daemon on one state. Nothing was done")
        self.assertEqual(self.units("box-2"), ["subrouter.service", "subrouter.socket", "tailscaled.service"])
        self.assertEqual(self.units("box"), [])

    def test_start_asks_the_other_machine_first(self):
        """The last guard, for a daemon that comes up on the other machine after everything before it was right."""
        sys.path.insert(0, KIT)
        self.addCleanup(sys.path.remove, KIT)
        import box

        class Seen:
            def __init__(self, **seen):
                self.name, self.seen, self.did = "box", dict({"running": False, "lock": "held", "listens": "100.64.0.10:31415"}, **seen), []

            def look(self):
                return self.seen

            def op(self, operation):
                self.did.append(operation)
        for other in (Seen(running=True), Seen(lock="this"), Seen(lock="none")):
            new = Seen()
            with self.assertRaisesRegex(box.Stop, "refusing to start a second daemon on one state: box"):
                box.start(new, other)
            self.assertEqual(new.did, [])
        for other in (Seen(), Seen(lock="another"), Seen(lock="none", listens="")):
            new = Seen()
            box.start(new, other)
            self.assertEqual(new.did, ["start"])

    def test_a_daemon_started_by_hand_on_the_prepared_machine_is_noticed(self):
        self.expects_violations = True
        self.a_box()
        self.box("resize", "box", "--plan", "medium_3_0", "--prepare")
        self.on("box-2", "rm $BOX_ROOT/etc/subrouter-machine; systemctl start tailscaled.service subrouter.service")
        self.assertIn("a daemon started on box-2 while one ran on box", slurp(self.dir + "/violations"))
        self.assertRegex(self.box("resize", "box", "--plan", "medium_3_0", rc=1), "may both run the daemon")
        self.assertRegex(self.box("back", "box", rc=1), "may both run the daemon")

    def test_the_stand_in_notices_an_old_login(self):
        """What a machine started on its old state would do. The other tests rest on this."""
        self.expects_violations = True
        self.a_box()
        self.box("resize", "box", "--plan", "medium_3_0")
        self.on("box-2", "systemctl stop tailscaled.service subrouter.service")
        self.on("box", "rm $BOX_ROOT/etc/subrouter-machine; systemctl start tailscaled.service subrouter.service")
        self.assertIn("used a login that another one has refreshed", slurp(self.dir + "/violations"))

    def test_an_operation_that_lands_on_another_machine_does_nothing(self):
        self.a_box()
        with open(KIT + "on_box.py") as script:
            p = subprocess.run([sys.executable, WORLD, "run", self.dir, "ssh box-public sudo -n python3 - 172.26.0.99 stop 5"], stdin=script,
                               stdout=subprocess.PIPE, stderr=subprocess.STDOUT, universal_newlines=True)
        self.assertEqual(p.returncode, 3, p.stdout)
        self.assertTrue(self.answers())

    def test_back_undoes_a_move_that_was_only_prepared(self):
        self.a_box()
        self.box("resize", "box", "--plan", "medium_3_0", "--prepare")
        text = self.box("back", "box")
        self.assertIn("it never stopped", text)
        self.assertIn("delete-instance --region us-east-1 --instance-name box-2", text)
        self.ends_on("box", off="box-2")

    # --- running again after each failure

    def after_each_failure(self, base, command, check, only=""):
        """Fail each call that changes something, once before it did and once after, and run the command again.
        A `look` changes nothing, so it fails once."""
        w = self.world(base)
        shutil.copytree(base, self.dir + "-count", symlinks=True)
        spew(self.dir + "-count/calls", "")
        self.box(*command, folder=self.dir + "-count")
        changes = [(i, c) for i, c in enumerate(slurp(self.dir + "-count/calls").splitlines(), 1)
                   if (c.startswith("ssh") or not re.match(r"aws lightsail get-", c)) and re.search(only, c)]
        self.assertGreater(len(changes), 5)
        for n, call in changes[SLICE]:
            for mode in ("before", "after")[:1 if call.endswith(" look") else 2]:
                with self.subTest(call=n, mode=mode):
                    folder = "%s-%d-%s" % (self.dir, n, mode)
                    shutil.copytree(base, folder, symlinks=True)
                    spew(folder + "/fault", "%d %s" % (n, mode))
                    rc, first = self.run_(KIT + "box.py", *command, folder=folder)
                    self.assertFalse(os.path.exists(folder + "/fault"))
                    if rc:
                        self.assertIn("STOP: ", first)
                        self.assertNotIn("Traceback", first)
                    if rc and not self.serving(folder):
                        self.assertRegex(first, r"\[[5-9]/10\]|\[10/10\]|\[./4\]", "nothing serves, before the stop")
                    second = self.box(*command, folder=folder) if rc else "none was needed"
                    try:
                        check(folder)
                    except AssertionError as why:
                        raise AssertionError("%s\nthe run that failed:\n%s\nthe next:\n%s" % (why, first, second))
                    shutil.rmtree(folder)

    def serving(self, folder):
        w = self.world(folder)
        return any(w.serves(n) for n in w.a["instances"])

    def test_create_again_after_each_failure(self):
        def made(folder):
            w = self.world(folder)
            self.assertEqual(list(w.a["instances"]), ["box"])
            self.assertEqual(w.a["static_ips"]["box-ip"]["attachedTo"], "box")
            self.assertEqual([p["fromPort"] for p in w.a["instances"]["box"]["ports"]], [22])
            self.assertIn("SwapTotal: 3145728", slurp(w.root("box") + "/proc/meminfo"))
        self.after_each_failure(self.dir, ["create", "box", "--plan", "small_3_0", "--region", "us-east-1"], made)

    def test_resize_again_after_each_failure(self):
        self.a_box()

        def moved(folder):
            self.assertEqual(sorted(self.world(folder).a["instances"]), ["box", "box-2"])
            self.ends_on("box-2", off="box", folder=folder)
        self.after_each_failure(self.dir, ["resize", "box", "--plan", "medium_3_0"], moved)

    def test_back_again_after_each_failure(self):
        self.a_box()
        self.box("resize", "box", "--plan", "medium_3_0")

        def returned(folder):
            self.ends_on("box", off="box-2", folder=folder)
        # The other steps are a resize's own.
        self.after_each_failure(self.dir, ["back", "box"], returned, only=r" (stop \d+|pull .*|start|own)\b|static-ip")

    def test_undo_a_resize_after_each_failure(self):
        self.a_box()
        spew(self.dir + "/fault", "rsync last")
        self.box("resize", "box", "--plan", "medium_3_0", rc=1)

        def undone(folder):
            self.ends_on("box", off="box-2", folder=folder)
        base = self.dir
        shutil.copytree(base, base + "-count", symlinks=True)
        spew(base + "-count/calls", "")
        self.box("back", "box", folder=base + "-count")
        undone(base + "-count")
        calls = slurp(base + "-count/calls").splitlines()
        for n in [i for i, c in enumerate(calls, 1) if c.startswith("ssh")][SLICE]:
            for mode in ("before", "after"):
                with self.subTest(call=n, mode=mode):
                    folder = "%s-%d-%s" % (base, n, mode)
                    shutil.copytree(base, folder, symlinks=True)
                    spew(folder + "/fault", "%d %s" % (n, mode))
                    if self.run_(KIT + "box.py", "back", "box", folder=folder)[0]:
                        self.box("back", "box", folder=folder)
                    undone(folder)

    # --- the guide

    def test_the_guide_does_what_it_says(self):
        """Run each command of ops/deploy/lightsail/GUIDE.md in order, and ask for the lines that it promises, in their order."""
        self.maxDiff = None
        os.makedirs(self.dir + "/home/.subrouter/codex")
        text = slurp(REPO + "/ops/deploy/lightsail/GUIDE.md")
        steps = re.findall(r"```bash\n(.*?)```\n(?:\n```text\n(.*?)```)?", text, re.S)
        self.assertGreater(len(steps), 20)
        for command, promised in steps:
            command = command.replace("/tmp/subrouter-linux", self.dir + "/tmp/subrouter-linux")
            if "box.py measure" in command:
                subprocess.run([sys.executable, WORLD, "load", self.dir, "box", "8"], check=True)
            rc, said = self.run_(command)
            self.assertEqual(rc, 0, "%s\nsaid:\n%s" % (command, said))
            lines = said.splitlines()
            for line in promised.splitlines():
                want = re.compile(r"\s*" + ".*".join(re.escape(part) for part in re.split(r"<[^>]*>", line.strip())) + r"\s*,?$") \
                    if "<box>" not in line else re.compile(re.escape(line))
                while lines and not want.match(lines[0]):
                    lines.pop(0)
                self.assertTrue(lines, "%s\ndid not say, or not in this order:\n%s\nbut:\n%s" % (command, line, said))
        self.assertEqual(list(self.world().a["instances"]), ["box-2"])
        self.assertTrue(self.answers())

    # --- measure and choose

    def test_measure_and_choose(self):
        self.a_box()
        self.assertIn("was not measured yet", self.box("choose", "box", rc=1))
        # At 0.5 the smallest plan would do, but the traffic beyond its allowance costs more than a big plan.
        for load, plan in ((8, "xlarge_3_0"), (2, "micro_3_0"), (3, "small_3_0"), (6, "large_3_0"), (20, "2xlarge_3_0"), (0.5, "xlarge_3_0")):
            subprocess.run([sys.executable, WORLD, "load", self.dir, "box", str(load)], check=True)
            self.box("measure", "box")
            text = self.box("choose", "box")
            self.assertRegex(text, r"\* %s .* fits" % plan)
            self.assertIn("is right. Nothing to do" if plan == "small_3_0" else "next: box.py resize box --plan %s --check" % plan, text)
        self.assertTrue(self.answers())

    def test_choose_goes_smaller_only_on_a_day_of_readings(self):
        self.a_box(plan="large_3_0")
        w = self.world()
        w.set_m(dict(w.m("box"), rps=0.1, hours=5), "box")
        self.box("measure", "box")
        self.assertIn("only 5 hours of readings, too few to go smaller", self.box("choose", "box"))
        w.set_m(dict(w.m("box"), hours=24), "box")
        self.box("measure", "box")
        self.assertIn("resize box --plan micro_3_0", self.box("choose", "box"))

    def test_choose_agrees_with_the_guides_table(self):
        rows = re.findall(r"^\| up to ([\d.]+) \| up to ([\d.]+) \| `(\w+)` \|", slurp(REPO + "/ops/deploy/lightsail/GUIDE.md"), re.M)
        self.assertEqual(len(rows), 6)
        for (day, peak, plan), (more, busier, _) in zip(rows, rows[1:] + [("40", "100", "")]):
            self.assertRegex(self.box("choose", "--requests", day, "--peak", peak), r"\* %s .* fits" % plan)
            self.assertNotRegex(self.box("choose", "--requests", more, "--peak", busier), r"\* %s " % plan)
        self.assertIn("Split the accounts over two boxes", self.box("choose", "--requests", "40"))
        # Three busy hours a day: the processor lives on credit, and the network does not.
        self.assertRegex(self.box("choose", "--requests", "1", "--peak", "8"), r"\* medium_3_0 .* fits")


SLICE = slice(*[int(v) if v else None for v in os.environ.get("LIGHTSAIL_TEST_CALLS", ":").split(":")])

if __name__ == "__main__":
    if sys.argv[1:] == ["--names"]:
        print("\n".join(unittest.TestLoader().getTestCaseNames(Kit)))
    else:
        unittest.main()

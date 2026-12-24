"""python3 test_roll.py: when a run is refused, what counts as refused clients, and which claims hold a change. No machine is asked."""
import json, os, tempfile, time, types, unittest
import on_machine, roll

f = lambda **k: dict(dict(asked=0, answered=0, refused_4xx=0, refused_5xx=0), **k)


class Rolls(unittest.TestCase):
    def test_when_nothing_may_change(self):
        for at, may in (("2026-12-24 07:00", False), ("2026-12-25 08:29", False), ("2026-12-25 08:30", True), ("2026-12-26 04:09", True), ("2026-12-26 04:11", False), ("2026-12-26 06:29", False), ("2026-12-26 06:30", True)):
            self.assertEqual(roll.closed(roll.utc(at)) is None, may, at)

    def test_a_run_that_waited_may_still_begin(self):
        self.assertIsNone(roll.closed(roll.utc("2026-12-25 08:45"), roll.TAKES // 2))
        self.assertIsNone(roll.closed(roll.utc("2026-12-26 04:30"), roll.TAKES // 2))
        self.assertTrue(roll.closed(roll.utc("2026-12-26 04:40"), roll.TAKES // 2))

    def test_when_the_supervisor_takes_a_worker(self):
        for age, forward, way_back in ((None, True, True), (40, True, True), (120, False, True), (530, False, True), (585, False, False), (1e6, False, False)):
            self.assertEqual((roll.taken(age, 600, True), roll.taken(age, 600, False)), (forward, way_back), age)
        self.assertEqual([on_machine.seconds(t) for t in ("10m", "2m", "1h30m", "10m0s", "")], [600, 120, 5400, 600, 600])

    def test_the_last_reading_of_the_codex_accounts(self):
        codex = [dict(provider="codex", auth_mode="oauth")]
        with tempfile.TemporaryDirectory() as d:
            m = types.SimpleNamespace(state=d)
            self.assertIsNone(on_machine.scores_age(m, [dict(provider="claude", auth_mode="oauth")]))
            self.assertGreater(on_machine.scores_age(m, codex), 1e5)
            for failed in (False, True):
                json.dump(dict(fetched_at=time.strftime("%Y-%m-%dT%H:%M:%S.109436Z", time.gmtime(time.time() - 40)), failed=failed), open(d + "/codex-usage-scores.json", "w"))
                self.assertEqual(on_machine.scores_age(m, codex) < 45, not failed)

    def test_refused_clients(self):
        usual = {"share": 0.006, "answered_a_minute": 60}
        for name, now, over, bad in (("all 401", f(refused_4xx=40), False, True), ("all 503", f(refused_5xx=40), False, True), ("one refusal so far", f(refused_5xx=1), False, False),
                                     ("a usual share", f(answered=1000, refused_5xx=6), True, False), ("one in ten", f(answered=900, refused_4xx=100), True, True), ("one in ten, early", f(answered=90, refused_4xx=10), False, False)):
            self.assertEqual(bool(roll.refusing(now, usual, over)), bad, name)
        self.assertIsNone(roll.refusing(f(answered=700, refused_4xx=300), {"share": 0.3}, True))  # as before the change

    def test_old_numbers_hide_nothing(self):
        start = f(asked=90000, answered=89500, refused_4xx=500)
        now = f(asked=90040, answered=89500, refused_4xx=540)
        self.assertIsNone(roll.refusing(now, {"share": 0.006}, True))
        self.assertTrue(roll.refusing(roll.since(now, start), {"share": 0.006}))

    def test_one_address_with_both_providers(self):
        rows = [dict(provider=p, id="a@example.com", dead=d) for p, d in (("claude", True), ("codex", False))]
        self.assertEqual(roll.logins({"accounts": rows}), {"claude a@example.com": False, "codex a@example.com": True})

    def test_no_traffic_is_not_good(self):
        self.assertIn("nothing shows", roll.quiet(0, 0, 10, {}))
        self.assertIn("nothing shows", roll.quiet(50, 0, 10, {"answered_a_minute": 60}))  # turns that hang
        self.assertIn("missing", roll.quiet(100, 100, 10, {"answered_a_minute": 60}))
        self.assertIsNone(roll.quiet(400, 390, 10, {"answered_a_minute": 60}))

    def test_a_claim_that_runs(self):
        local = lambda ago: time.strftime("%Y-%m-%dT%H:%M:%S.176821%z", time.localtime(time.time() - ago))
        with tempfile.TemporaryDirectory() as d:
            os.mkdir(d + "/auto-reset")
            for name, r in {"now": dict(started_at=local(60), finished=False), "left hours ago": dict(started_at=local(9000), finished=False), "settled": dict(started_at=local(60), finished=False, back_at=local(1)), "over": dict(started_at=local(60), finished=True)}.items():
                json.dump(dict(r, account=name), open("%s/auto-reset/%s.json" % (d, name), "w"))
            self.assertEqual([c.split(" since")[0] for c in on_machine.claims(types.SimpleNamespace(state=d), {})["running"]], ["now"])


unittest.main()

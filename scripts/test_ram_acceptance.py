"""Small deterministic tests. No workers or host measurements."""
from copy import deepcopy
from pathlib import Path
import unittest

import ram_acceptance as ram


def fixture(number):
    cal = dict(relative_free=[0]*121, t=list(range(0, 30001, 250)),
               p95_drop=0, max_drop=0, reserve=16*ram.MIB)
    rows = [dict(phase="protocol", series=number, trials=10, pilot=False, margin=ram.MARGIN,
                 threshold=ram.THRESHOLD, limit=ram.LIMIT, calibration=cal)]
    for role in "AB":
        for i in range(1, 5):
            trace = [dict(t=at, p=1, m=[50*ram.MIB if k == role and 40 <= at <= 780 else None
                                         for k in "AB"]) for at in range(0, 801, 50)]
            rows.append(dict(phase="train", branch="train", trial=i, trace=trace, elapsed=800,
                             cpu_us=5000, rss=20000, swap_in=0, swap_out=0, tasks=[dict(
                                 role=role, ready=0, accepted=10, start=20, wait_ms=10,
                                 loaded=40, done=780, end=800, state="succeeded", probes=0, prior=None,
                                 pressure_max=1, peak=50*ram.MIB, quality="sampled", samples=3,
                                 verified=True)]))
    rows.append(dict(phase="model", median=[50*ram.MIB]*2))
    for trial in range(11):
        for index in (0, 1, 3, 2):
            name = ram.BRANCHES[(number-1+trial+index) % 4]
            tasks = [dict(role=role, ready=i*250, accepted=i*250+10, start=i*250+20, wait_ms=10,
                          end=i*250+800, loaded=i*250+40, done=i*250+780,
                          state="succeeded", verified=True, peak=51*ram.MIB, samples=4,
                          quality="sampled", initial_reason="", prior=None, pressure_max=1,
                          probes=int(name in ("host", "limit"))) for i, role in enumerate("AB")]
            trace = [dict(t=at, p=1, m=[50*ram.MIB if t["loaded"] <= at < t["done"] else None
                                         for t in tasks]) for at in range(0, 1051, 50)]
            rows.append(dict(phase="warm" if not trial else "test", branch=name, trial=trial,
                             tasks=tasks, trace=trace, elapsed=1050, cpu_us=5000, rss=20000,
                             swap_in=0, swap_out=0))
    return rows


class Acceptance(unittest.TestCase):
    def test_totals(self):
        runs = [fixture(n) for n in range(1, 5)]
        stats = ram.analyze(runs)
        self.assertTrue(stats["complete"] and stats["throughput_90"] and stats["latency_120"])
        self.assertFalse(stats["overload_proven"] or stats["synthetic_decrease"])
        host = stats["branches"]["host"]
        self.assertEqual((host["planned"], host["b_verified"], host["overlap_pairs"]), (80, 40, 40))
        self.assertEqual((host["queue_p95"], host["b_start_p95"], host["b_result_p95"]), (10, 20, 800))
        self.assertEqual(host["above_ms"], 40*450)
        self.assertEqual(host["mae"], ram.MIB)
        self.assertEqual(host["swap_in"], 0)
        self.assertEqual((host["swap_out"], host["swap_in_missing"]), (0, 0))
        self.assertEqual(ram.p95(list(range(1, 41))), 38)

    def test_incomplete(self):
        rows = fixture(1)
        row = rows[-1]
        row["error"] = "worker"
        row["swap_in"] = None
        row.pop("trace")
        row["tasks"][1]["verified"] = False
        result = ram.analyze([rows])
        branch = result["branches"][row["branch"]]
        self.assertEqual((branch["planned"], branch["verified"]), (20, 19))
        self.assertIsNone(branch["per_hour"])
        self.assertIsNone(branch["swap_in"])
        self.assertEqual(branch["swap_in_missing"], 1)
        self.assertIsNone(result["latency_120"])
        with self.assertRaises(ValueError):
            ram.analyze([rows, rows])

    def test_integrity(self):
        original = fixture(1)
        for modify in (lambda r: r.pop(), lambda r: r[9]["median"].pop(),
                       lambda r: r[1]["tasks"][0].update(verified=False),
                       lambda r: r[10]["tasks"][0].update(verified=False),
                       lambda r: r[14]["tasks"][0].update(probes=-1),
                       lambda r: r[21].update(trial=42),
                       lambda r: r[21]["tasks"][0].update(wait_ms=0),
                       lambda r: r[21]["tasks"][1].update(prior=dict(t=0, reserved=1, measured=0))):
            rows = deepcopy(original)
            modify(rows)
            with self.assertRaises(ValueError):
                ram.analyze([rows])

    def test_non_normal_or_missing(self):
        for modify in (lambda r: r[1]["trace"][0].update(p=2),
                       lambda r: r[10].update(trace=[]),
                       lambda r: r[14].update(trace=[]),
                       lambda r: r[14]["trace"][0].update(p=None),
                       lambda r: r[14]["trace"][-1].update(p=4),
                       lambda r: r[14]["tasks"][1].update(pressure_max=4),
                       lambda r: r[14]["tasks"][0].update(pressure_max=None),
                       lambda r: r[14]["tasks"][1].update(peak=None),
                       lambda r: r[14].update(swap_out=None)):
            runs = [fixture(n) for n in range(1, 5)]
            modify(runs[0])
            result = ram.analyze(runs)
            self.assertFalse(result["complete"])
            self.assertIsNone(result["throughput_90"])
            self.assertIsNone(result["latency_120"])

    def test_clock_rounding(self):
        runs = [fixture(n) for n in range(1, 5)]
        row = runs[0][14]
        row["trace"][0]["t"] = 1
        row["tasks"][1]["end"] += 1
        self.assertTrue(ram.analyze(runs)["complete"])

    def test_missing_and_pressure(self):
        r = fixture(1)[14]
        r["trace"][8]["m"][0] = None
        r["trace"][9]["p"] = r["trace"][10]["p"] = 4
        r["trace"].append(dict(t=1050, m=[None, None], p=1))
        s = ram.exposure(r)
        self.assertEqual((s["critical_ms"], s["pressure_unknown_ms"]), (50, 100))
        self.assertEqual(s["above_ms"], 350)
        r["trace"] = r["trace"][:1] + r["trace"][-1:]
        s = ram.exposure(r)
        self.assertEqual((s["pressure_unknown_ms"], s["synthetic_unknown_ms"]), (1050, 1050))

    def test_cold(self):
        data = ram.load(Path(__file__).resolve().parents[1]/"docs/memory-matrix.jsonl")
        cold = ram.first_project(data)
        self.assertEqual((cold["training"], cold["forecast"]), (9, 320881840))
        self.assertTrue(all(not r["class_start"] and r["trial_excess"] > 0
                            for r in cold["tests"] if r["capacity"] == 128*ram.MIB))
        for row in data:
            if row["scenario"] == "new":
                row["runs"][0]["eligible"] = 1
        self.assertEqual(ram.first_project(data)["forecast"], cold["forecast"])


if __name__ == "__main__":
    unittest.main()

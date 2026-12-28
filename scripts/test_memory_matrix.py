"""Pure checks of the RAM acceptance method. No services or compilers."""
from pathlib import Path
import tempfile
import unittest

import memory_matrix as mm


def launch():
    return {"at-ms": 100, "version": "group-median-v1", "scope": "process-group",
            "samples": 4, "peak-bytes": 15, "growth-bytes": 15, "outcome": "scored",
            "decision": "insufficient", "reason": "active_growth_unknown",
            "observed-bytes": 17, "error-bytes": 2, "underestimate-bytes": 2,
            "host": {"pressure-level": 1, "other-jobs": 1}}


class MatrixTest(unittest.TestCase):
    def test_cells(self):
        rows = list(mm.matrix())
        self.assertEqual(len(rows), 15)
        self.assertEqual(len({r[3] for r in rows}), 15)
        self.assertTrue(all(r[3] >= 100 for r in rows))
        for trial, size in enumerate(mm.CONTROL_SIZES, 1):
            targets = [m for _, i, m, _, s in rows if trial == i and size == s]
            self.assertCountEqual(targets, [("full",), ("incremental",), ("full", "full"),
                ("incremental", "incremental"), ("full", "incremental")])

    def test_preparation(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            args, first = mm.prepare(root, "full", 10, 5)
            self.assertEqual(args[-1], "full")
            for name in ("stable.o", "edit.o", "program", "proof", "stable.json", "edit.json"):
                (root/name).write_bytes(b"old")
            args, second = mm.prepare(root, "incremental", 11, 5)
            self.assertNotEqual(first, second)
            self.assertEqual(args[-3:], ["-W", "edit.c", "incremental"])
            self.assertEqual((root/"stable.o").read_bytes(), b"old")
            self.assertFalse((root/"program").exists())
            self.assertFalse((root/"proof").exists())
            self.assertFalse((root/"stable.json").exists())
            (root/"program").write_bytes(b"old")
            mm.prepare(root, "full", 12, 5)
            self.assertFalse(any((root/file).exists() for file in ("stable.o", "edit.o", "program")))

    def test_refuse_unrelated_files_and_symlinks(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            for role in ("A", "B"):
                (base/role).mkdir(mode=0o700)
            roots = [(role, base/role) for role in ("A","B")]
            (base/"A/Makefile").write_text("unchanged")
            (base/"B").rmdir()
            (base/"B").symlink_to(base/"A")
            with self.assertRaises(mm.Invalid):
                mm.verify_fixture(base/"binary", base, roots)
            (base/"B").unlink()
            (base/"B").mkdir(mode=0o700)
            (base/"B/program").symlink_to(base/"A/Makefile")
            with self.assertRaises(mm.Invalid):
                mm.verify_fixture(base/"binary", base, roots)
            (base/"A/README").touch()
            with self.assertRaises(mm.Invalid):
                mm.prepare(base/"A", "full", 1, 5)
            self.assertEqual((base/"A/Makefile").read_text(), "unchanged")

    def test_compiler_overlap(self):
        a = dict(start=10, end=20, compiler=[[12000,14000], [16000,18000]])
        b = dict(start=10, end=25, compiler=[[13000,17000]])
        self.assertEqual(mm.paired([a,b], True), dict(job_overlap_ms=10, compiler_overlap_us=2000))
        b["compiler"] = [[14000,16000]]
        with self.assertRaises(mm.Invalid):
            mm.paired([a,b], True)
        with self.assertRaises(mm.Invalid):
            mm.paired([a,b], False)

    def test_fixed_history(self):
        self.assertIsNone(mm.median([10, 12]))
        self.assertEqual(mm.median([1000, 10, 12]), 12)
        peaks = [20, 10, 11, 19]
        f = launch()
        self.assertEqual(mm.prediction(f, 100, peaks)["under"], 2)
        with self.assertRaises(mm.Invalid):
            mm.prediction(f, 100, peaks + [17])  # held-out result leaked into history
        with self.assertRaises(mm.Invalid):
            mm.prediction(f, 99, peaks)
        f.update({"observed-bytes": 11, "error-bytes": -4, "underestimate-bytes": 0})
        self.assertEqual(mm.prediction(f, 101, peaks)["under"], 0)
        f["underestimate-bytes"] = -4
        with self.assertRaises(mm.Invalid):
            mm.prediction(f, 101, peaks)

    def test_unknown_is_not_zero(self):
        f = launch()
        f.update({"blocked-by": "pool_full", "outcome": "unknown"})
        with self.assertRaises(mm.Invalid):
            mm.prediction(f, 110, blocked=True)
        for k in ("observed-bytes", "error-bytes", "underestimate-bytes"):
            del f[k]
        self.assertIsNone(mm.prediction(f, 110, blocked=True)["under"])
        f["outcome"] = "no_forecast"
        with self.assertRaises(mm.Invalid):
            mm.prediction(f, 110, blocked=True)
        self.assertIsNone(mm.prediction(None, 110))
        f.update({"peak-bytes": 0, "growth-bytes": 0})
        with self.assertRaises(mm.Invalid):
            mm.prediction(f, 110)
        f.update({"samples": None, "peak-bytes": None, "growth-bytes": None,
                  "reason": "shared_jvm_unknown"})
        self.assertIsNone(mm.prediction(f, 110)["forecast"])


if __name__ == "__main__":
    unittest.main()

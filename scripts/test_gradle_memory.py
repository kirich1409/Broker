"""Pure fixture tests: never start a server, Gradle, or a JVM."""
import hashlib
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import zipfile

import gradle_memory as gm


class MatrixTest(unittest.TestCase):
    def test_pairs_reverse(self):
        args = SimpleNamespace(layout="both", build="both", mode="both", repeat=2)
        cases = list(gm.matrix(args))
        self.assertEqual(len(cases), 16)
        self.assertEqual(len(set(cases)), 16)
        self.assertTrue(all(case[2] == "parallel" for case in cases[:4]))
        for i in range(0, 8, 2):
            self.assertEqual(cases[i][1:], cases[i+9][1:])

    def test_private_markers(self):
        root = Path("/private/tmp/rbj-demo")
        name = "org.gradle.launcher.daemon.bootstrap.GradleDaemon"
        self.assertIsNone(gm.role(f"java -XX:ErrorFile={root}-not-ours/err {name}", root))
        self.assertIsNone(gm.role(f"broker submit --env JAVA_OPTS=-XX:ErrorFile={root}/client-%p.log", root))
        self.assertEqual(gm.role(f"java -XX:ErrorFile={root}/ide/err {name}", root), "ide")
        self.assertEqual(gm.role(f"java -XX:ErrorFile={root}/test/err {name}", root), "gradle")
        self.assertEqual(gm.role(f"java -XX:ErrorFile={root}/test/err org.jetbrains.kotlin.daemon.KotlinCompileDaemon", root), "kotlin")

    def test_slow_discovery_and_short_memory_window(self):
        root = Path("/private/tmp/rbj-demo")
        command = f"7 java -XX:ErrorFile={root}/test/client-%p.log".encode()

        def capture(search_ms=400, read_ms=5, current=(4, 70), ps=command):
            now = [120000]
            reasons = gm.Counter()

            def invoke(argv, **kwargs):
                if argv[0].endswith("pgrep"):
                    return SimpleNamespace(returncode=0, stdout=b"7")
                now[0] += search_ms
                return SimpleNamespace(returncode=0, stdout=ps)

            def level():
                now[0] += read_ms
                return 1

            with patch.object(gm.subprocess, "run", invoke), patch.object(gm, "pressure", level), \
                    patch.object(gm, "usage", side_effect=[(4, 10), current]), \
                    patch.object(gm.time, "monotonic", lambda: now[0] / 1000), \
                    patch.object(gm.time, "time_ns", lambda: now[0] * 1_000_000):
                return gm.scan(root, reasons), reasons

        sample, reasons = capture()
        self.assertFalse(reasons)
        self.assertEqual((sample.at, sample.discovery_ms, sample.window_ms), (120400, 400, 5))
        self.assertEqual(sample.aggregate()["work"], 70)
        self.assertEqual(capture(search_ms=1001), (None, {"discovery-timeout": 1}))
        self.assertEqual(capture(read_ms=101), (None, {"window-timeout": 1}))
        self.assertEqual(capture(current=(5, 10)), (None, {"process-change": 1}))
        self.assertEqual(capture(current=None), (None, {"process-change": 1}))
        self.assertEqual(capture(ps=b""), (None, {"incomplete-list": 1}))

    def test_reject_pid_reuse(self):
        job = gm.Build(0, 500, 10, (2, 20), 30, 400)
        trace = [gm.Sample(10, {(2, 2): ("gradle", 10)}, 1), gm.Sample(40, {(2, 3): ("gradle", 20)}, 1)]
        with self.assertRaises(gm.Invalid):
            gm.observed(job, trace)

    def test_require_two_residual_snapshots(self):
        control = (11, 1)
        idle = gm.Sample(30100, {control: ("ide", 100)}, 1)
        missed = gm.Sample(30300, {control: ("ide", 100), (7, 4): ("kotlin", 70)}, 1)
        with patch.object(gm.time, "sleep"), patch.object(gm, "stable", side_effect=[idle, missed, idle, idle]):
            with self.assertRaisesRegex(gm.Invalid, "unstable-residual"):
                gm.residual(None, control, 100, 30)
            self.assertEqual(gm.residual(None, control, 100, 30)["work"], 0)
        late = gm.Sample(120100, idle.processes, 1)
        empty = gm.Sample(120100, {}, 1)
        with patch.object(gm.time, "sleep"), patch.object(gm, "stable", side_effect=[late, late, empty]):
            self.assertEqual(gm.residual(None, control, 100, 120)["offset_ms"], 120000)
            with self.assertRaisesRegex(gm.Invalid, r"idle-control-lost \+120s"):
                gm.residual(None, control, 100, 120)
        with patch.object(gm.time, "sleep"), patch.object(gm, "stable", return_value=late):
            late.at += 950
            self.assertEqual(gm.residual(None, control, 100, 120)["offset_ms"], 120950)
            late.at += 600
            with self.assertRaisesRegex(gm.Invalid, r"late-residual \+120s"):
                gm.residual(None, control, 100, 120)

    def test_drain_retries_without_assuming_exit(self):
        worker = gm.Sample(0, {(7, 4): ("kotlin", 70)}, 1)
        empty = gm.Sample(0, {}, 1)
        # A slow worker can drain after 100 s. The last control can take
        # its entire idle timeout plus a subsequent shutdown interval.
        for keep, elapsed in ((True, 110), (False, 390)):
            with patch.object(gm.time, "monotonic", side_effect=[0, 0, 1, 2, elapsed, elapsed + 1]), \
                    patch.object(gm.time, "sleep"), \
                    patch.object(gm, "scan", side_effect=[worker, empty, None, empty, empty]) as scan:
                gm.drain(None, keep)
                self.assertEqual(scan.call_count, 5)
        with patch.object(gm.time, "monotonic", side_effect=[0, 0, 1, 121]), \
                patch.object(gm.time, "sleep"), patch.object(gm, "scan", return_value=None):
            with self.assertRaisesRegex(gm.Invalid, "worker-idle-timeout"):
                gm.drain(None, True)

    def test_reuse_requires_the_same_kernel_start(self):
        a = gm.Build(100, 300, 0, (22, 200), 130, 210)
        b = gm.Build(320, 500, 0, (22, 200), 360, 470)
        control = (11, 1)
        common = {control: ("ide", 100), (22, 2): ("gradle", 120), (44, 4): ("kotlin", 10)}
        trace = [gm.Sample(150, {**common, (55, 5): ("client", 5)}, 1),
                 gm.Sample(450, {**common, (66, 6): ("client", 5)}, 1)]
        warm = [gm.observed(j, trace) for j in (a, b)]
        result = gm.summarize("daemon", "sequential", warm, [a, b], trace, control)
        self.assertEqual(result["gradle_jvms"], 1)
        trace[1].processes[22, 9] = trace[1].processes.pop((22, 2))
        with self.assertRaisesRegex(gm.Invalid, "warm-daemon-not-reused"):
            gm.summarize("daemon", "sequential", warm, [a, b], trace, control)

    def test_simultaneous_peak(self):
        a = gm.Build(100, 1000, 0, (22, 200), 350, 800)
        b = gm.Build(300, 1200, 50, (33, 300), 410, 900)
        control = (11, 1)
        running = {control: ("ide", 100), (22, 2): ("gradle", 120), (33, 3): ("gradle", 20),
                   (44, 4): ("kotlin", 10), (55, 5): ("client", 5), (66, 6): ("client", 5)}
        trace = [gm.Sample(400, running, 1), gm.Sample(500, {**running, (22, 2): ("gradle", 20),
                 (33, 3): ("gradle", 100), (77, 7): ("other", 60)}, 2)]
        warm = [gm.observed(j, trace) for j in (a, b)]
        result = gm.summarize("daemon", "parallel", warm, [a, b], trace, control)
        self.assertEqual(result["peak"]["work"], 160)
        self.assertEqual(result["peak_with_ide"], 300)
        self.assertEqual(result["overlap_ms"], 700)
        self.assertEqual(result["compile_overlap_ms"], 390)
        self.assertEqual(result["pressure_levels"], [1, 2])
        self.assertEqual(result["sample_hz"], 10)
        self.assertEqual(result["max_gap_ms"], 100)
        self.assertTrue(result["unclassified"])
        self.assertNotIn("pid", json.dumps(result))
        with self.assertRaises(gm.Invalid):
            gm.summarize("daemon", "sequential", warm, [a, b], trace, control)
        with self.assertRaises(gm.Invalid):
            gm.summarize("daemon", "parallel", warm, [a, b], trace, (11, 2))
        with self.assertRaises(gm.Invalid):
            gm.summarize("no-daemon", "parallel", warm, [a, b], trace, control)
        del trace[0].processes[22, 2]
        del trace[1].processes[33, 3]
        with self.assertRaisesRegex(gm.Invalid, "gradle-jvms-not-concurrent"):
            gm.summarize("daemon", "parallel", warm, [a, b], trace, control)
        b.start = 1001
        with self.assertRaises(gm.Invalid):
            gm.summarize("daemon", "parallel", warm, [a, b], trace, control)

    def test_offline_build_and_verified_artifact(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            a, shared = gm.fixture(base, "a", "common")
            b, other = gm.fixture(base, "b", "common")
            self.assertNotEqual(a, b)
            self.assertEqual(shared, other)
            self.assertEqual((a/"gradle.properties").read_bytes(), (b/"gradle.properties").read_bytes())
            self.assertIn(f"runFilesPath={shared}/kd", (a/"gradle.properties").read_text())
            config = (a/"gradle.properties").read_text()
            self.assertIn("org.gradle.daemon.idletimeout=160000", config)
            self.assertIn("autoshutdownIdleSeconds=165,autoshutdownUnusedSeconds=165", config)
            ide, _ = gm.fixture(base, "ide", "ide")
            self.assertIn("org.gradle.daemon.idletimeout=360000", (ide/"gradle.properties").read_text())
            gm.source(a, "after")
            self.assertNotEqual((a/"src/main/kotlin/Probe.kt").read_bytes(), (b/"src/main/kotlin/Probe.kt").read_bytes())
            calls = []
            args = SimpleNamespace(broker="broker", java_home="java", gradle="gradle", cache="cache")
            item = {"job-id":"j", "name":gm.JAR, "artifact-id":"a"}
            jar = base/"sample.jar"
            with zipfile.ZipFile(jar, "w") as archive:
                archive.writestr("Probe.class", b"rb-after")
            item["sha256"] = hashlib.sha256(jar.read_bytes()).hexdigest()

            def fake(command, op, *params):
                calls.append(op)
                if op == "submit":
                    self.assertEqual(params[0], "build")
                    for flag in ("--json", "--root", "--request-id", "--task-id", "--timeout", "--artifact",
                                 "--offline", "--no-daemon", "--no-build-cache", "clean", ":jar"):
                        self.assertIn(flag, params)
                    (a/"witness.json").write_text(json.dumps(dict(pid=12, start=80, begin=130, end=160, cache=False)))
                    return {"job-id":"j"}
                if op == "wait":
                    if len(calls) == 2:
                        return {"state":"running"}
                    return {"job-id":"j", "task-id":"t", "state":"succeeded", "exit-code":0,
                            "started-at-ms":100, "finished-at-ms":205, "duration-ms":100,
                            "wait-ms":20, "artifacts":[item]}
                self.assertEqual(op, "artifact")
                params[-1].write_bytes(jar.read_bytes())

            with patch.object(gm, "broker", fake):
                job = gm.run_build(args, "t", (a, shared), "no-daemon", "after", True)
                self.assertEqual(job.finish, 200)
                self.assertEqual(calls, ["submit", "wait", "wait", "artifact"])
                with self.assertRaisesRegex(gm.Invalid, "wrong-compiled-value"):
                    gm.run_build(args, "t", (a, shared), "no-daemon", "before", True)
                item["sha256"] = "bad"
                with self.assertRaisesRegex(gm.Invalid, "digest-mismatch"):
                    gm.run_build(args, "t", (a, shared), "no-daemon", "after", True)


if __name__ == "__main__":
    unittest.main()

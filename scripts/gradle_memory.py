"""Offline macOS Gradle/Kotlin acceptance matrix. Only the configured broker runs builds."""
from __future__ import annotations

import argparse
from collections import Counter
import concurrent.futures as futures
import ctypes
from dataclasses import dataclass
import hashlib
import itertools
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
import uuid
import zipfile


JAR = "build/libs/fixture.jar"
KOTLIN = "2.4.21"
INTERVAL = .25
DISCOVERY_LIMIT = 1.0
READ_LIMIT = .1
IDE_IDLE = 360
GRADLE_IDLE = 160
KOTLIN_IDLE = 165
ROLES = ("client", "gradle", "kotlin", "worker", "other", "ide")


class Invalid(Exception):
    """Only predefined diagnostic strings may be printed."""


def require(condition, reason):
    if not condition:
        raise Invalid(reason)


class Usage(ctypes.Structure):
    # Darwin rusage_info_v0, as in providers/android_emulator.py
    _fields_ = [("uuid", ctypes.c_uint8 * 16), ("unused", ctypes.c_uint64 * 7),
                ("footprint", ctypes.c_uint64), ("start", ctypes.c_uint64),
                ("exit", ctypes.c_uint64)]


def usage(pid):
    value = Usage()
    if ctypes.CDLL(None).proc_pid_rusage(pid, 0, ctypes.byref(value)) or not value.start or value.exit:
        return None
    return value.start, value.footprint


def pressure():
    level = ctypes.c_int32()
    size = ctypes.c_size_t(ctypes.sizeof(level))
    result = ctypes.CDLL(None).sysctlbyname(b"kern.memorystatus_vm_pressure_level",
                                             ctypes.byref(level), ctypes.byref(size), None, 0)
    return level.value if result == 0 and size.value == ctypes.sizeof(level) else None


def role(command, directory):
    # Every JVM is marked at launch. Never infer ownership from a name alone.
    # The broker submit client itself has JAVA_OPTS=-XX:ErrorFile=... in argv.
    if f" -XX:ErrorFile={directory}/" not in command:
        return None
    if f"-XX:ErrorFile={directory}/ide/" in command:
        return "ide"
    if "/client-%p.log" in command:
        return "client"
    for main, kind in (("org.gradle.launcher.GradleMain", "client"),
                       ("org.gradle.launcher.daemon.bootstrap.GradleDaemon", "gradle"),
                       ("org.jetbrains.kotlin.daemon.KotlinCompileDaemon", "kotlin"),
                       ("GradleWorkerMain", "worker")):
        if main in command:
            return kind
    return "other"


@dataclass
class Sample:
    at: int
    processes: dict  # (pid, kernel start) -> (role, current footprint)
    pressure: int | None
    discovery_ms: float = 0
    window_ms: float = 0

    def identities(self, *roles):
        return {key for key, (kind, _) in self.processes.items() if kind in roles}

    def aggregate(self):
        values = {kind: 0 for kind in ROLES}
        for kind, size in self.processes.values():
            values[kind] += size
        # The IDE control and unclassified JVMs are always shown separately.
        work = sum(values[k] for k in ("client", "gradle", "kotlin", "worker"))
        return dict(**values, work=work, all_marked=sum(values.values()))


def scan(directory, skipped=None):
    def reject(reason):
        if skipped is not None:
            skipped[reason] += 1
        return None

    started = time.monotonic()
    kinds = {}
    try:
        listing = subprocess.run(["/usr/bin/pgrep", "-u", str(os.getuid()), "-f", directory.name],
                                 capture_output=True, timeout=DISCOVERY_LIMIT)
        pids = [int(p) for p in listing.stdout.split()]
        if listing.returncode != (0 if pids else 1):
            return reject("pgrep")
        # Only use the initial reads for identity. They may precede a slow ps.
        initial = {pid: usage(pid) for pid in pids}
        if any(value is None for value in initial.values()):
            return reject("process-change")
        if pids:
            budget = DISCOVERY_LIMIT - (time.monotonic() - started)
            if budget <= 0:
                return reject("discovery-timeout")
            result = subprocess.run(["/bin/ps", "-ww", "-p", ",".join(map(str, pids)),
                                     "-o", "pid=,command="], capture_output=True, timeout=budget)
            if result.returncode:
                return reject("ps")
            for line in result.stdout.decode(errors="replace").splitlines():
                raw, command = line.strip().split(None, 1)
                kinds[int(raw)] = role(command, directory)
            if kinds.keys() != initial.keys() or len(kinds) != len(pids):
                return reject("incomplete-list")
    except subprocess.TimeoutExpired:
        return reject("discovery-timeout")
    except ValueError:
        return reject("incomplete-list")

    window = time.monotonic()
    if window - started > DISCOVERY_LIMIT:
        return reject("discovery-timeout")
    processes = {}
    at = time.time_ns() // 1_000_000
    for pid, kind in kinds.items():
        current = usage(pid)
        if not current or initial[pid][0] != current[0] or (kind and not current[1]):
            return reject("process-change")
        if kind:
            processes[pid, current[0]] = kind, current[1]
    level = pressure()
    elapsed = time.monotonic() - window
    if elapsed > READ_LIMIT:
        return reject("window-timeout")
    return Sample(at, processes, level, round((window - started) * 1000, 3), round(elapsed * 1000, 3))


def stable(directory):
    skipped = Counter()
    for _ in range(10):
        sample = scan(directory, skipped)
        if sample is not None:
            return sample
        time.sleep(.05)
    raise Invalid("unstable-sample " + json.dumps(skipped))


def broker(command, *args):
    result = subprocess.run([command, *map(str, args)], capture_output=True, timeout=20)
    require(result.returncode == 0, "broker-" + args[0])
    return json.loads(result.stdout)


# An action on the actual compile task, not a lifecycle task. This witness is
# private to the fixture. The only published artifact is the verified jar.
PROOF = """
tasks.named('%s') {
    doFirst { project.ext.rbStart = System.currentTimeMillis() }
    doLast {
        def runtime = java.lang.management.ManagementFactory.runtimeMXBean
        file('witness.json').text = groovy.json.JsonOutput.toJson([
            pid: ProcessHandle.current().pid(), start: runtime.startTime,
            begin: project.ext.rbStart, end: System.currentTimeMillis(),
            cache: gradle.startParameter.buildCacheEnabled
        ])
    }
}
"""


def source(root, version):
    (root / "src/main/kotlin/Probe.kt").write_text(
        f'object Probe {{ fun stamp(): String = "rb-{version}" }}\n')


def fixture(directory, name, shared):
    root, home = directory / name, directory / shared
    for folder in (root, home / "gradle", home / "home", home / "kd", home / "tmp"):
        folder.mkdir(parents=True, exist_ok=True)
    (root / "settings.gradle").write_text(
        "pluginManagement { repositories { gradlePluginPortal(); mavenCentral() } }\n"
        "rootProject.name = 'fixture'\n")
    if name == "ide":
        build = "plugins { id 'java' }\n" + PROOF % "jar"
        path = root / "src/main/resources"
        path.mkdir(parents=True)
        (path / "control.txt").write_text("rb-control")
    else:
        build = ("plugins { id 'org.jetbrains.kotlin.jvm' version '" + KOTLIN + "' }\n"
                 "repositories { mavenCentral() }\n" + PROOF % "compileKotlin")
        path = root / "src/main/kotlin"
        path.mkdir(parents=True)
        for i in range(32):
            (path / f"Part{i}.kt").write_text(
                f"data class Part{i}(val n: Int) {{ fun next() = copy(n = n + 1) }}\n")
        source(root, "before")
    (root / "build.gradle").write_text(build)
    common = (f"-XX:ErrorFile={home}/error-%p.log -Duser.home={home}/home "
              f"-Djava.io.tmpdir={home}/tmp -Dkotlin.daemon.runFilesPath={home}/kd")
    idle = IDE_IDLE if name == "ide" else GRADLE_IDLE
    (root / "gradle.properties").write_text(
        f"org.gradle.daemon.idletimeout={idle * 1000}\n"
        f"org.gradle.jvmargs=-Xmx768m {common} "
        f"-Dkotlin.daemon.options=runFilesPath={home}/kd,autoshutdownIdleSeconds={KOTLIN_IDLE},"
        f"autoshutdownUnusedSeconds={KOTLIN_IDLE}\n"
        f"kotlin.daemon.jvmargs=-Xmx512m {common}\n"
        "kotlin.incremental=true\nkotlin.daemon.useFallbackStrategy=false\n")
    return root, home


@dataclass
class Build:
    start: int
    finish: int
    wait: int
    jvm: tuple
    begin: int
    end: int


def run_build(args, task, project, mode, version, clean=False):
    root, home = project
    request = str(uuid.uuid4())
    witness = root / "witness.json"
    witness.unlink(missing_ok=True)
    env = dict(JAVA_HOME=args.java_home, GRADLE_USER_HOME=home / "gradle", GRADLE_RO_DEP_CACHE=args.cache,
               HOME=home / "home", TMPDIR=home / "tmp",
               JAVA_OPTS=f"-XX:ErrorFile={home}/client-%p.log -Duser.home={home}/home",
               JAVA_TOOL_OPTIONS="", JDK_JAVA_OPTIONS="", GRADLE_OPTS="", _JAVA_OPTIONS="")
    env_args = [v for k, value in env.items() for v in ("--env", f"{k}={value}")]
    tasks = (["clean"] if clean else []) + [":jar"]
    receipt = broker(args.broker, "submit", "build", "--json", "--root", root, "--request-id", request,
                     "--task-id", task, "--timeout", "3m", "--artifact", JAR, *env_args, "--",
                     args.gradle, "--" + mode, "--offline", "--max-workers=1", "--no-scan",
                     "--no-watch-fs", "--console=plain", "--no-build-cache", "--no-configuration-cache", *tasks)
    key = receipt["job-id"]
    while True:
        job = broker(args.broker, "wait", key, "--json", "--timeout", "8s")
        if job.get("finished-at-ms") and not job.get("cleanup-pending"):
            break
    require(job.get("job-id") == key and job.get("task-id") == task, "unexpected-job")
    if job["state"] != "succeeded" or job.get("exit-code") != 0:
        stage = {"before": "warmup", "after": "measured", "control": "control"}[version]
        reason = "timeout" if job["state"] == "timed_out" else "failed"
        raise Invalid(f"{stage}-build-{reason}")
    artifact, = job["artifacts"]
    require(artifact["name"] == JAR and artifact["job-id"] == key, "wrong-artifact")
    dest = root / (request + ".jar")
    broker(args.broker, "artifact", artifact["artifact-id"], "--out", dest)
    require(hashlib.sha256(dest.read_bytes()).hexdigest() == artifact["sha256"], "digest-mismatch")
    with zipfile.ZipFile(dest) as jar:
        entry = "control.txt" if version == "control" else "Probe.class"
        require(("rb-" + version).encode() in jar.read(entry), "wrong-compiled-value")
    require(witness.is_file(), "compile-not-executed")
    proof = json.loads(witness.read_text())
    start = job["started-at-ms"]
    finish = start + job["duration-ms"]
    require(not proof["cache"] and start <= proof["begin"] <= proof["end"] <= job["finished-at-ms"],
            "invalid-compile-witness")
    return Build(start, finish, job["wait-ms"], (proof["pid"], proof["start"]), proof["begin"], proof["end"])


def wave(directory, args, task, projects, mode, version, layout, clean):
    samples = []
    skipped = Counter()

    def execute():
        def build(project):
            return run_build(args, task, project, mode, version, clean)
        if layout == "sequential":
            return list(map(build, projects))
        with futures.ThreadPoolExecutor(max_workers=2) as pair:
            return list(pair.map(build, projects))

    with futures.ThreadPoolExecutor(max_workers=1) as pool:
        result = pool.submit(execute)
        while not result.done():
            started = time.monotonic()
            sample = scan(directory, skipped)
            if sample:
                samples.append(sample)
            futures.wait([result], timeout=max(0, INTERVAL - (time.monotonic() - started)))
        builds = result.result()
    return builds, samples, skipped


def observed(build, samples):
    # The task identifies the JVM inside Gradle; the kernel confirms a single
    # lifetime for its PID in the corresponding command window.
    matches = {identity for s in samples if build.start <= s.at <= build.finish
               for identity in s.identities("gradle", "client") if identity[0] == build.jvm[0]}
    require(len(matches) == 1, "compiler-jvm-not-observed")
    return build.jvm, matches.pop()


def summarize(mode, layout, warmed, builds, samples, control):
    a, b = builds
    overlap = max(0, min(a.finish, b.finish) - max(a.start, b.start))
    require((overlap > 0) == (layout == "parallel"), "unexpected-command-overlap")
    active = [s for s in samples if any(j.start <= s.at <= j.finish for j in builds)]
    require(active and all(control in s.identities("ide") for s in active), "control-lost")
    identities = [observed(j, active) for j in builds]
    if mode == "daemon":
        require(identities == warmed, "warm-daemon-not-reused")
        require((identities[0] == identities[1]) == (layout == "sequential"), "daemon-count")
    else:
        require(not set(identities).intersection(warmed) and identities[0] != identities[1], "unexpected-reuse")
    clients = set().union(*(s.identities("client") for s in active))
    kotlin = set().union(*(s.identities("kotlin") for s in active))
    require(len(clients) >= 2, "clients-not-observed")
    require(kotlin, "kotlin-not-observed")
    if layout == "parallel":
        concurrent = [s for s in active if max(a.start, b.start) <= s.at <= min(a.finish, b.finish)
                      and len(s.identities("client")) >= 2]
        require(concurrent, "clients-not-concurrent")
        executors = {key for _, key in identities}
        require(any(executors <= s.identities("client", "gradle") for s in concurrent),
                "gradle-jvms-not-concurrent")
    values = [s.aggregate() for s in active]
    span = active[-1].at - active[0].at
    return dict(duration_ms=[j.finish-j.start for j in builds], wait_ms=[j.wait for j in builds],
                elapsed_ms=max(a.finish, b.finish)-min(a.start, b.start),
                overlap_ms=overlap, compile_overlap_ms=max(0, min(a.end, b.end)-max(a.begin, b.begin)),
                jvm_reused=mode == "daemon", gradle_jvms=len(set(identities)),
                compiler_in_client=sum(key in clients for _, key in identities), kotlin_jvms=len(kotlin),
                sample_hz=round((len(active)-1) * 1000 / span, 3) if span > 0 else None,
                max_discovery_ms=max(s.discovery_ms for s in active), max_window_ms=max(s.window_ms for s in active),
                max_gap_ms=max((y.at - x.at for x, y in zip(active, active[1:])), default=None),
                samples=len(active), pressure_levels=sorted({s.pressure for s in active if s.pressure is not None}),
                missing_pressure=sum(s.pressure is None for s in active),
                peak=max(values, key=lambda x: x["work"]), peak_with_ide=max(x["all_marked"] for x in values),
                unclassified=any(x["other"] for x in values))


def residual(directory, control, end, seconds):
    target = end + seconds * 1000
    time.sleep(max(0, (target - time.time_ns() // 1_000_000) / 1000))
    sample = stable(directory)
    require(control in sample.identities("ide"), f"idle-control-lost +{seconds}s")
    # A JVM absent from one process listing is not proof of exit.
    time.sleep(.2)
    repeat = stable(directory)
    require(sample.processes.keys() == repeat.processes.keys(), f"unstable-residual +{seconds}s")
    require(control in repeat.identities("ide"), f"idle-control-lost +{seconds}s")
    require(abs(sample.at - target) < 1500, f"late-residual +{seconds}s")
    return dict(**sample.aggregate(), pressure=sample.pressure, offset_ms=sample.at - end,
                discovery_ms=sample.discovery_ms, window_ms=sample.window_ms)


def drain(directory, keep_control):
    # Never signal a JVM or remove live daemon directories. Wait for the
    # configured idle deadlines before crossing into a different cell.
    deadline = time.monotonic() + (120 if keep_control else IDE_IDLE + 60)
    clear = False
    skipped = Counter()
    while time.monotonic() < deadline:
        sample = scan(directory, skipped)
        empty = sample is not None and all(keep_control and kind == "ide" for kind, _ in sample.processes.values())
        if clear and empty:
            return
        clear = empty
        time.sleep(.2 if clear else 2)
    stage = "worker" if keep_control else "final"
    raise Invalid(f"{stage}-idle-timeout skipped={json.dumps(skipped)}")


def matrix(args):
    def selected(value, choices):
        return choices if value == "both" else (value,)
    for repeat in range(args.repeat):
        pairs = itertools.product(selected(args.layout, ("parallel", "sequential")),
                                  selected(args.build, ("full", "incremental")))
        for index, (layout, build) in enumerate(pairs):
            modes = selected(args.mode, ("daemon", "no-daemon"))
            for mode in (modes[::-1] if (index + repeat) % 2 else modes):
                yield repeat + 1, build, layout, mode


def run(args, directory):
    task = str(uuid.uuid4())
    control_project = fixture(directory, "ide", "ide")
    for number, (repeat, build, layout, mode) in enumerate(matrix(args)):
        print(f"warmup {repeat} {build} {layout} {mode}", file=sys.stderr, flush=True)
        shared = f"cache{number}"
        projects = [fixture(directory, f"copy{number}{side}", shared if layout == "sequential" else shared+side)
                    for side in ("a", "b")]
        warm, trace, _ = wave(directory, args, task, projects, mode, "before", layout, False)
        if layout == "parallel":
            require(max(j.start for j in warm) < min(j.finish for j in warm), "no-parallel-warmup")
        warmed = [observed(j, trace) for j in warm]
        for root, _ in projects:
            source(root, "after")
        # A separate, pre-existing Gradle daemon is the controlled IDE analogue.
        idle = run_build(args, task, control_project, "daemon", "control", True)
        before = stable(directory)
        controls = before.identities("ide")
        require(len(controls) == 1 and next(iter(controls))[0] == idle.jvm[0], "no-ide-control")
        control = controls.pop()
        builds, samples, skipped = wave(directory, args, task, projects, mode, "after", layout, build == "full")
        result = summarize(mode, layout, warmed, builds, samples, control)
        warm_kotlin = set().union(*(s.identities("kotlin") for s in trace))
        active_kotlin = set().union(*(s.identities("kotlin") for s in samples))
        print(f"verified builds, elapsed_ms={result['elapsed_ms']} skipped={json.dumps(skipped)}, sampling residuals",
              file=sys.stderr, flush=True)
        end = max(j.finish for j in builds)
        report = dict(repeat=repeat, build=build, layout=layout, mode=mode,
                      skipped=sum(skipped.values()), skipped_reasons=skipped,
                      cache="warmed-offline-no-build-cache", baseline=before.aggregate(),
                      kotlin_survived_warmup=len(warm_kotlin & before.identities("kotlin") & active_kotlin),
                      ide_idle_before_ms=min(j.start for j in builds)-idle.finish,
                      pressure_before=before.pressure, **result)
        for seconds in (30, 120):
            report[f"after_{seconds}"] = residual(directory, control, end, seconds)
        print(json.dumps(report), flush=True)
        drain(directory, True)
    drain(directory, False)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--broker", default="broker")
    parser.add_argument("--gradle", type=Path, required=True)
    parser.add_argument("--java-home", type=Path, required=True)
    parser.add_argument("--cache", type=Path, required=True, help="read-only Gradle cache containing modules-2")
    parser.add_argument("--mode", choices=["daemon", "no-daemon", "both"], default="both")
    parser.add_argument("--layout", choices=["sequential", "parallel", "both"], default="both")
    parser.add_argument("--build", choices=["full", "incremental", "both"], default="both")
    parser.add_argument("--repeat", type=int, default=1)
    args = parser.parse_args()
    args.gradle, args.java_home, args.cache = (x.resolve() for x in (args.gradle, args.java_home, args.cache))
    require(args.repeat > 0 and args.gradle.is_file() and (args.java_home / "bin/java").is_file()
            and (args.cache / "modules-2").is_dir() and sys.platform == "darwin", "prerequisites")
    directory = Path(tempfile.mkdtemp(prefix="rbj" + uuid.uuid4().hex, dir="/private/tmp"))
    run(args, directory)
    shutil.rmtree(directory)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        # Never print broker replies, command lines, logs, PIDs, or private paths.
        print("invalid:", str(exc) if isinstance(exc, Invalid) else type(exc).__name__, file=sys.stderr)
        sys.exit(1)

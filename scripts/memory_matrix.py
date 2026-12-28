"""Isolated macOS acceptance run for the shadow RAM forecast (no device operations)."""
from contextlib import closing, contextmanager
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess as sp
import tempfile
import time
import uuid

from benchmark_common import Client


class Invalid(Exception):
    pass


def check(ok, reason):
    if not ok:
        raise Invalid(reason)


@contextmanager
def broker(binary, state, slots=2, telemetry=True, broken=False, save=None):
    with tempfile.TemporaryDirectory(dir="/private/tmp", prefix="rb-mm-") as tmp:
        directory = Path(tmp)
        db = directory/"broker.sqlite"
        if state is not None:
            shutil.copyfile(state/"seed.sqlite", db)
        if broken:
            with closing(sqlite3.connect(db)) as conn:
                conn.execute("""CREATE TRIGGER broken BEFORE INSERT ON memory_forecasts
                    BEGIN SELECT RAISE(FAIL,'forecast'); END""")
        (directory/"broker.toml").write_text(f"[pools.test]\ncapacity={slots}\n"
            f"[workloads.build]\npool='test'\n[telemetry]\nmemory={str(telemetry).lower()}\n")
        env = dict(PATH="/usr/bin:/bin", HOME=tmp, TMPDIR=tmp)
        proc = sp.Popen([binary, "serve", "--state-dir", tmp], env=env, stderr=sp.DEVNULL)
        try:
            for _ in range(600):
                check(proc.poll() is None, "broker startup")
                if (directory/"broker.sock").exists():
                    break
                time.sleep(.025)
            with closing(Client(directory)) as client:
                yield client, directory
        finally:
            proc.terminate()
            proc.wait(timeout=15)
        if save is not None:
            check(proc.returncode == 0, "broker shutdown")
            with closing(sqlite3.connect(db)) as original, closing(sqlite3.connect(save)) as copy:
                original.backup(copy)


def submit(client, root, argv, proof=True):
    result = client.call("submit", **{"request-id": uuid.uuid4().hex, "task-id": "matrix",
        "workload": "build", "root": str(root), "cwd": ".", "timeout": "45s",
        "argv": [str(v) for v in argv], "artifacts": ["proof"] if proof else []})
    return result["job-id"]


def wait(client, key, expected=None):
    until = time.monotonic()+60
    while time.monotonic() < until:
        job = client.call("wait", **{"job-id": key, "timeout-ms": 2000})
        if job["finished-at-ms"] and not job["cleanup-pending"]:
            check(job["state"] == "succeeded" and job["exit-code"] == 0, "job failed")
            if expected is not None:
                digest = hashlib.sha256(f"{expected}\n".encode()).hexdigest()
                check(len(job["artifacts"]) == 1 and job["artifacts"][0]["sha256"] == digest, "wrong result")
            return job
    raise Invalid("job timeout")


MAKEFILE = """\
.PHONY: full incremental
full incremental: program
	./program > proof
program: stable.o edit.o
	/usr/bin/clang stable.o edit.o -o program
%.o: %.c
	/usr/bin/clang -O1 -ftime-trace -ftime-trace-granularity=5000 -c $< -o $@
"""


def unit(name, size, seed):
    # A generated table of separate integer transforms. Python independently
    # applies them in order so the final executable must reflect this edit.
    lines = []
    value = seed
    for i in range(size):
        k = ((seed+i+1)*2654435761) & 0xffffffff
        lines.append(f"static unsigned f{i}(unsigned x){{return (x*33u+{k}u)^(x>>3);}}")
        value = ((value*33+k) ^ (value >> 3)) & 0xffffffff
    lines += ["static unsigned (*const table[])(unsigned)={" +
              ",".join(f"f{i}" for i in range(size)) + "};",
              f"unsigned {name}(void){{unsigned x={seed}u;",
              f"for(int i=0;i<{size};i++) x=table[i](x); return x;}}"]
    return "\n".join(lines)+"\n", value


EDIT_SIZE = 4600
CONTROL_SIZES = (3680, EDIT_SIZE, 5980)
TRAIN = 5
FILES = {"Makefile", "stable.c", "edit.c", "stable.o", "edit.o", "program", "proof",
         "stable.json", "edit.json"}


def fixture_dir(path, names, private=False):
    check(not path.is_symlink() and path.is_dir() and path.stat().st_uid == os.getuid()
          and (not private or not path.stat().st_mode & 0o077), "unsafe fixture directory")
    for item in path.iterdir():
        check(item.name in names and not item.is_symlink(), "unexpected fixture entry")
        if item.name not in ("A", "B"):
            check(item.is_file() and item.stat().st_nlink == 1, "unsafe fixture file")


def prepare(root, target, seed, size):
    full = target == "full"
    root.mkdir(mode=0o700, exist_ok=True)
    fixture_dir(root, FILES)
    (root/"Makefile").write_text(MAKEFILE)
    stable, a = unit("stable", 5400, 1)
    edit, b = unit("edit", size, seed)
    if full:
        (root/"stable.c").write_text(stable)
        for obj in ("stable.o", "edit.o"):
            (root/obj).unlink(missing_ok=True)
    else:
        check((root/"stable.c").read_text() == stable and (root/"stable.o").exists(), "no base")
    # -W forces compilation but make can still skip linking if the object
    # and old executable have the same whole-second timestamp.
    for item in ("program", "proof", "stable.json", "edit.json"):
        (root/item).unlink(missing_ok=True)
    (root/"edit.c").write_text(edit +
        'extern int printf(const char *,...); extern unsigned stable(void);\n'
        'int main(void){printf("%u\\n",stable()^edit());return 0;}\n')
    argv = ["/usr/bin/make", "-r", "-j1"]
    # macOS make can miss an edit within the same second.
    return argv+([target] if full else ["-W", "edit.c", target]), a ^ b


def overlap(left, right):
    return sum(max(0, min(b, d)-max(a, c)) for a, b in left for c, d in right)


def trace(root, target):
    intervals = []
    for name in ("stable", "edit"):
        path = root/(name+".json")
        if name == "stable" and target == "incremental":
            check(not path.exists(), "unexpected recompile")
            continue
        data = json.loads(path.read_text())
        event, = [e for e in data["traceEvents"] if e["name"] == "ExecuteCompiler"]
        start = data["beginningOfTime"]+event["ts"]
        intervals.append([start, start+event["dur"]])
    return intervals


def median(values):
    if len(values) < 3:
        return None
    peaks = sorted(values)
    return (peaks[(len(values)-1)//2]+peaks[len(values)//2])//2


def prediction(f, before, peaks=None, blocked=False, origin=0):
    if not f:
        return None
    check(f["version"] == "group-median-v1" and f["scope"] == "process-group" and
          f["at-ms"] <= before, "forecast after start or wrong model")
    p, seen = f["growth-bytes"], f.get("observed-bytes")
    check(f["peak-bytes"] == p and (p is None or p > 0), "forecast scope")
    if peaks is not None and f["reason"] != "history_unavailable":
        check(f["samples"] == len(peaks) and p == median(peaks), "training mismatch")
    gap = f.get("error-bytes")
    under = f.get("underestimate-bytes")
    if blocked:
        check(f["blocked-by"] == "pool_full" and f["outcome"] == "unknown", "blocked result")
    if f["outcome"] == "scored":
        check(seen is not None and seen > 0 and p is not None
              and gap == seen-p and under == max(0, gap), "score")
    else:
        check(seen is gap is under is None, "false score")
    h = f["host"]
    return dict(at=f["at-ms"]-origin, blocked_by=f.get("blocked-by"),
                n=f["samples"], forecast=p, observed=seen, error=gap, under=under,
                outcome=f["outcome"], decision=f["decision"], reason=f["reason"],
                pressure=h["pressure-level"], other=h["other-jobs"])


def record(db, job, origin, role, target, intervals, peaks=None):
    start, end = job["started-at-ms"], job["finished-at-ms"]
    check(all(start*1000 <= a < b <= (end+1)*1000 for a,b in intervals), "compile outside job")
    g = job.get("group-memory", {})
    shadow = job.get("memory-shadow", {})
    launch = prediction(shadow.get("launch"), start, peaks, origin=origin)
    blocked = prediction(shadow.get("blocked"), start, peaks, blocked=True, origin=origin)
    peak = g.get("peak-footprint-bytes")
    check(peak is None or peak > 0, "invalid group peak")
    with closing(sqlite3.connect(db.as_uri()+"?mode=ro", uri=True)) as sql:
        rows = sql.execute("""SELECT phase,growth_bytes,observed_bytes FROM memory_results
                           WHERE job_id=?""", (job["job-id"],)).fetchall()
    checked = {phase: (p, value) for phase, p, value in rows}
    check(set(checked) == set(shadow), "missing SQL result")
    for phase, f in (("blocked", blocked), ("launch", launch)):
        if f is None:
            continue
        p, actual = checked[phase]
        check(p == f["forecast"] and f["observed"] == (actual if p else None), "SQL disagreement")
        if actual is not None:
            check(actual == g["peak-footprint-bytes"], "group disagreement")
    return dict(role=role, target=target, accepted=job["accepted-at-ms"]-origin,
                start=start-origin, end=end-origin,
                duration=job["duration-ms"], compiler=[[a-origin*1000,b-origin*1000] for a,b in intervals],
                leader_rss=job["peak-rss-bytes"], peak=peak,
                samples=g.get("samples"), missed=g.get("missed"), quality=g.get("quality"),
                shared=g.get("shared-attribution"), pressure=g.get("max-pressure-level"),
                eligible=checked.get("launch", (None,None))[1], launch=launch, blocked=blocked)


def paired(runs, parallel):
    jobs = overlap(*[[(r["start"], r["end"])] for r in runs])
    compile_us = overlap(*[r["compiler"] for r in runs])
    check((jobs > 0) == parallel and (compile_us > 0) == parallel, "wrong overlap")
    return dict(job_overlap_ms=jobs, compiler_overlap_us=compile_us)


def build(client, directory, roots, targets, seed, size, samples, queue=None):
    todo = []
    for (role, root), mode in zip(roots, targets):
        argv, value = prepare(root, mode, seed, size)
        todo.append((role, root, mode, argv, value))
    keys = [submit(client, root, argv) for _,root,_,argv,_ in todo]
    if queue:
        pending = client.call("status", **{"job-id": keys[1]})
        check(pending["state"] == "queued" and pending["reason"] == "pool_full", "not queued")
    jobs = [wait(client, key, task[4]) for key, task in zip(keys, todo)]
    origin = jobs[0]["accepted-at-ms"]
    runs = [record(directory/"broker.sqlite", j, origin, role, mode, trace(root, mode),
                   samples.get(role+mode, [])) for j,(role,root,mode,_,_) in zip(jobs, todo)]
    if queue:
        check(runs[0]["end"] <= runs[1]["start"], "order")
        if queue == "on":
            check(runs[1]["blocked"] and all(r["launch"] for r in runs), "missing queue forecasts")
            check(pending.get("memory-shadow") == {"blocked": jobs[1]["memory-shadow"]["blocked"]}
                  and runs[1]["blocked"]["at"] <= runs[0]["end"]
                  and runs[1]["launch"]["at"] >= runs[0]["end"], "blocked record changed")
        else:
            check(not any(r["blocked"] or r["launch"] for r in runs), "unexpected queue forecasts")
        check(all((r["quality"] is not None) == (queue != "off") for r in runs), "group toggle")
    pair = paired(runs, not queue) if len(runs) == 2 else {}
    if queue:
        pair["queued_by"] = pending["reason"]
    return dict(edit_size=size, runs=runs, **pair)


def shared_compiler(client, directory, java_home):
    # The service is already listening when the two client jobs are submitted.
    # It runs as a third, independent job so its footprint is counted only there.
    service = directory/"J"
    service.mkdir()
    shutil.copyfile(Path(__file__).with_name("MatrixCompiler.java"), service/"MatrixCompiler.java")
    wait(client, submit(client, service, [java_home/"bin/javac", "-proc:none", "MatrixCompiler.java"], False))
    expected = {}
    for role, k in (("A", 3), ("B", 7)):
        (directory/role).mkdir()
        terms = [i*k+12345 for i in range(5000)]
        src = [f"class Work{role} {{"]
        src.extend(f"static long f{i}(){{return {v}L;}}" for i,v in enumerate(terms))
        src += ["public static long value(){long x=0;"]
        src.extend(f"x+=f{i}();" for i in range(len(terms)))
        src += ["return x;}}"]
        (service/f"Work{role}.java").write_text("\n".join(src))
        expected[role] = sum(terms)
    java = [java_home/"bin/java", "-XX:ActiveProcessorCount=2", "-Xmx192m", "-cp", "../J", "MatrixCompiler"]
    key = submit(client, service, java+["serve"])
    until = time.monotonic()+15
    while not (service/"ready").exists():
        check(time.monotonic() < until, "compiler not ready")
        time.sleep(.025)
    keys = [submit(client, directory/name, java+[name]) for name in expected]
    jobs = [wait(client, k, v) for k,v in zip(keys, expected.values())]
    server = wait(client, key, 2)
    origin = server["accepted-at-ms"]
    db = directory/"broker.sqlite"
    runs = []
    for job, name in zip(jobs, expected):
        a,b = map(int,(service/(name+".us")).read_text().split())
        check(server["started-at-ms"]*1000 <= a < b <= (server["finished-at-ms"]+1)*1000,
              "compiler lifetime")
        runs.append(record(db, job, origin, name, "client", [[a,b]]))
    host = record(db, server, origin, "J", "compiler", [])
    for run in runs+[host]:
        f = run["launch"]
        check(f and f["reason"] == "shared_jvm_unknown" and
              f["forecast"] is None and f["n"] is None, "unsafe JVM attribution")
    return dict(runs=runs, service=host, **paired(runs, True))


def matrix():
    cases = (("solo-full", ("full",)),
             ("solo-incremental", ("incremental",)),
             ("pair-full", ("full","full")),
             ("pair-incremental", ("incremental","incremental")),
             ("mixed", ("full","incremental")))
    for trial, size in enumerate(CONTROL_SIZES, 1):
        for i, (name, targets) in enumerate(cases):
            yield name, trial, targets, 100*trial+i, size


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def identity(roots):
    return [[root.stat().st_dev, root.stat().st_ino] for _,root in roots]


def train(binary, state, roots, emit):
    state.mkdir(mode=0o700)
    history = {}
    snapshot = state/"seed.sqlite"
    with broker(binary, None, save=snapshot) as (client, directory):
        for role,root in roots:
            for i in range(TRAIN):
                for mode in ("full","incremental"):
                    row = build(client, directory, [(role,root)], [mode], 10+2*i+int(mode=="incremental"),
                                EDIT_SIZE, history)
                    emit("fit", i+1, **row)
                    value = row["runs"][0]["eligible"]
                    if value is not None:
                        history.setdefault(role+mode, []).append(value)
    snapshot.chmod(0o400)
    manifest = dict(fixture="memory-matrix-v1", script=digest(Path(__file__)),
                    binary=digest(binary), seed=digest(snapshot), roots=identity(roots), peaks=history)
    (state/"manifest.json").write_text(json.dumps(manifest))


def verify_fixture(binary, state, roots):
    fixture_dir(state, {"manifest.json", "seed.sqlite", "A", "B"}, private=True)
    for _, root in roots:
        fixture_dir(root, FILES, private=True)
    meta = json.loads((state/"manifest.json").read_text())
    check(meta.get("fixture") == "memory-matrix-v1" and meta["script"] == digest(Path(__file__))
          and meta["binary"] == digest(binary) and meta["seed"] == digest(state/"seed.sqlite")
          and meta["roots"] == identity(roots), "training snapshot or root changed")
    return meta


def controls(binary, state, roots, emit, java_home, baseline, meta):
    history = meta["peaks"]
    # A new database for every cell. Each pair uses distinct directory
    # identities, so neither the other job nor a previous cell can train it.
    for name, trial, targets, seed, size in matrix():
        with broker(binary, state) as (client, directory):
            emit(name, trial, **build(client, directory, roots, targets, seed, size, history))
    with broker(binary, state) as (client, directory):
        fresh = build(client, directory, [("C",directory/"new")], ["full"], 400, EDIT_SIZE, history)
        f = fresh["runs"][0]["launch"]
        check(f and f["n"] == 0 and f["reason"] == "history_short", "new project forecast")
        emit("new", 1, **fresh)
    if java_home is None:
        java_home = Path(sp.check_output(["/usr/libexec/java_home", "-v", "21"], text=True,
                                         stderr=sp.DEVNULL).strip())
    with broker(binary, state, slots=3) as (client, directory):
        emit("shared", 1, **shared_compiler(client, directory, java_home.resolve()))
    if baseline:
        for mode in ("off","on","broken"):
            with broker(binary, state, slots=1, telemetry=mode!="off", broken=mode=="broken") as (client,directory):
                emit("queue-"+mode, 1, **build(client, directory, roots, ["full"]*2, 500, EDIT_SIZE,
                                              history, queue=mode))
    check(meta["seed"] == digest(state/"seed.sqlite"), "snapshot mutated")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--broker", type=Path, default=Path("broker"))
    parser.add_argument("--state", type=Path, required=True, help="new private training directory, then reuse")
    parser.add_argument("--report", type=Path, required=True, help="new JSONL file for this phase")
    parser.add_argument("--phase", choices=("train","baseline","emulator"), required=True,
                        help="external condition only, never starts a device")
    parser.add_argument("--java-home", type=Path, help="JDK 21")
    opt = parser.parse_args()
    check(not opt.state.is_symlink(), "symlink state")
    state, binary = opt.state.resolve(), opt.broker.resolve()
    check(state not in opt.report.resolve().parents, "report must be outside fixture")
    roots = [(role,state/role) for role in ("A","B")]
    if opt.phase == "train":
        check(not state.exists(), "training directory must be new")
    else:
        meta = verify_fixture(binary, state, roots)
    fingerprint = digest(binary)
    with opt.report.open("x") as report:
        def emit(scenario, trial, **row):
            print(json.dumps(dict(phase=opt.phase, scenario=scenario, trial=trial,
                                  binary=fingerprint, **row)), file=report, flush=True)
            print(opt.phase, scenario, trial, flush=True)
        if opt.phase == "train":
            train(binary, state, roots, emit)
        else:
            controls(binary, state, roots, emit, opt.java_home, opt.phase == "baseline", meta)


if __name__ == "__main__":
    try:
        main()
    except Invalid as exc:
        raise SystemExit(f"invalid: {exc}") from None
    except Exception as exc:
        raise SystemExit(f"invalid: {type(exc).__name__}") from None

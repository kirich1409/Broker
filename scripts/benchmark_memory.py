"""Paired macOS memory telemetry acceptance run, with only synthetic jobs."""
from concurrent.futures import ThreadPoolExecutor, wait
from contextlib import closing, contextmanager, ExitStack
import argparse
import ctypes as ct
import hashlib
import http.client
import json
from pathlib import Path
import select
import socket
import sqlite3
import statistics
import subprocess as sp
import tempfile
import time
import urllib.parse

from benchmark_common import Client, base, history, seed


def require(ok, reason):
    if not ok:
        raise RuntimeError(reason)


class Usage(ct.Structure):
    # Darwin rusage_info_v0, sys/resource.h. CPU counters use Mach ticks.
    _fields_ = [("uuid", ct.c_ubyte * 16)] + [(name, ct.c_uint64) for name in
        "user system idle interrupts pageins wired rss footprint started exited".split()]


def sample(proc):
    lib = ct.CDLL(None)
    scale, u = (ct.c_uint32 * 2)(), Usage()
    require(proc.poll() is None and lib.mach_timebase_info(scale) == 0 and
            lib.proc_pid_rusage(proc.pid, 0, ct.byref(u)) == 0 and u.rss and
            u.started and not u.exited, "process sample")
    return time.monotonic(), u.started, (u.user+u.system)*scale[0]/scale[1]/1e9, u.rss


def usage(samples):
    t, start, cpu, rss = samples[0]
    elapsed = samples[-1][0]-t
    spent = samples[-1][2]-cpu
    require(all(s[1] == start for s in samples) and spent >= 0 and elapsed > 0, "identity")
    return dict(seconds=round(elapsed, 4), cpu_s=round(spent, 6),
                cpu_pct=round(100*spent/elapsed, 5), samples=len(samples),
                rss_initial=rss, rss_final=samples[-1][3], rss_max=max(s[3] for s in samples))


def database(state):
    path = state/"broker.sqlite"
    wal = state/"broker.sqlite-wal"
    with closing(sqlite3.connect(path.as_uri()+"?mode=ro", uri=True)) as db:
        db.execute("BEGIN")
        size, pages, free = [db.execute("PRAGMA "+p).fetchone()[0]
                             for p in ("page_size", "page_count", "freelist_count")]
        return dict(main=path.stat().st_size, used=(pages-free)*size, page_size=size,
                    pages=pages, free=free, wal=wal.stat().st_size if wal.exists() else 0)


def phase(state, processes, work, interval):
    before = database(state)
    data = {k: [sample(p)] for k, p in processes.items()}
    with ThreadPoolExecutor(1) as pool:
        future = pool.submit(work)
        while True:
            done, _ = wait([future], timeout=interval)
            for k, p in processes.items():
                data[k].append(sample(p))
            if done:
                break
        result = future.result() or {}
    after = database(state)
    return dict(before=before, after=after, delta={k: after[k]-before[k] for k in ("main","used","wal")},
                **{k: usage(v) for k, v in data.items()}, **result)


def statuses(state):
    with ThreadPoolExecutor(4) as threads:
        elapsed = sum(threads.map(history, [state]*4, range(4)), [])
    return dict(requests=len(elapsed), p95_ms=round(statistics.quantiles(elapsed, n=100)[94], 3))


def commands(state, rounds):
    def worker(n):
        root = state/str(n)
        root.mkdir()
        with closing(Client(state)) as c:
            results = []
            for i in range(rounds):
                j = c.run(f"run{n}-{i}", root, ["/bin/sleep", "0.85"])
                require(j["state"] == "succeeded" and j["exit-code"] == 0, "command")
                results.append((j["started-at-ms"], j["finished-at-ms"]))
            return results
    with ThreadPoolExecutor(4) as threads:
        jobs = sum(threads.map(worker, range(4)), [])
    active = peak = 0
    for _, step in sorted([(t, 1) for t, _ in jobs]+[(t, -1) for _, t in jobs]):
        active += step
        peak = max(active, peak)
    require(peak == 4, "no four-way overlap")
    return dict(commands=len(jobs), concurrent=peak)


def coverage(state, enabled, count):
    with closing(sqlite3.connect((state/"broker.sqlite").as_uri()+"?mode=ro", uri=True)) as db:
        rss, groups, samples, missed = db.execute("""SELECT count(peak_rss_bytes),count(group_memory),
            coalesce(sum(json_extract(group_memory,'$.samples')),0),
            coalesce(sum(json_extract(group_memory,'$.missed')),0) FROM jobs WHERE state='succeeded'""").fetchone()
        decisions, estimates = db.execute("SELECT count(*), count(growth_bytes) FROM memory_forecasts").fetchone()
    require(rss == count and (groups == count and samples and decisions if enabled else
            not (groups or samples or decisions)), "telemetry coverage")
    return dict(rss_jobs=rss, group_jobs=groups, group_samples=samples, missed=missed,
                decisions=decisions, estimates=estimates)


@contextmanager
def process(binary, mode, state):
    proc = sp.Popen([binary, mode, "--state-dir", state], stdout=sp.PIPE, stderr=sp.DEVNULL)
    try:
        yield proc
    finally:
        if proc.poll() is None:
            proc.terminate()
        proc.wait(timeout=15)
        proc.stdout.close()


def dashboard(link, duration):
    with ExitStack() as stack:
        def connect():
            return stack.enter_context(closing(http.client.HTTPConnection(link.hostname, link.port, timeout=12)))
        conn, page = connect(), connect()
        conn.request("POST", "/session", headers={"Origin": "http://"+link.netloc,
                     "X-Broker-Login": link.fragment.split("=")[1]})
        reply = conn.getresponse()
        reply.read()
        require(reply.status == 200, "login")
        auth = {"Cookie": reply.getheader("Set-Cookie").split(";")[0]}
        conn.request("GET", "/api/v1/events", headers=auth)
        stream = stack.enter_context(closing(conn.getresponse()))
        require(stream.status == 200 and stream.readline() == b"event: change\n" and
                stream.readline().startswith(b"data: ") and stream.readline() == b"\n", "events")
        ticks = refreshes = 0
        refresh = time.monotonic()
        end = refresh+duration
        while time.monotonic() < end:
            if time.monotonic() >= refresh:
                for route in ("overview", "metrics", "jobs?limit=6"):
                    page.request("GET", "/api/v1/"+route, headers=auth)
                    r = page.getresponse()
                    require(r.status == 200, "panel")
                    json.loads(r.read())
                refresh += 15
                refreshes += 1
            if select.select([stream], [], [], max(0, min(refresh, end)-time.monotonic()))[0]:
                line = stream.readline()
                require(line, "SSE closed")
                if line == b": heartbeat\n":
                    ticks += 1
                while line != b"\n":
                    line = stream.readline()
                    require(line, "SSE frame")
        require(duration < 10 or ticks, "no heartbeat")
        return dict(heartbeats=ticks, refreshes=refreshes)


def run(opt, mode, emit):
    with tempfile.TemporaryDirectory(dir="/private/tmp", prefix="rb-mem-") as tmp:
        state = Path(tmp)
        seed(state)
        (state/"broker.toml").write_text("[pools.compute]\ncapacity=4\n[workloads.build]\npool='compute'\n"
                                         f"[telemetry]\nmemory={str(mode == 'on').lower()}\n")
        with process(opt.broker, "serve", state) as server:
            for _ in range(600):
                if (state/"broker.sock").exists():
                    break
                time.sleep(.025)
            with closing(Client(state)) as c:
                host = c.call("overview").get("host") is not None
            core = dict(core=server)
            emit("history", host_present=host, **phase(state, core, lambda: statuses(state), .25))
            result = phase(state, core, lambda: commands(state, opt.rounds), .25)
            emit("commands", **result, **coverage(state, mode == "on", result["commands"]))
            with process(opt.broker, "web", state) as web:
                require(select.select([web.stdout], [], [], 15)[0], "web startup")
                link = urllib.parse.urlsplit(web.stdout.readline().decode().strip())
                require(link.hostname == "127.0.0.1" and link.port, "loopback")
                panel = phase(state, dict(web=web, **core), lambda: dashboard(link, opt.panel), 1)
            with socket.socket() as test:
                require(test.connect_ex((link.hostname, link.port)) != 0, "listener still open")
            emit("panel", closed=True, **panel)
            time.sleep(6)  # let the final long poll finish before measuring idle
            emit("idle", **phase(state, core, lambda: time.sleep(opt.idle), 10))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--broker", type=Path, default=base/"broker")
    parser.add_argument("--report", type=Path, help="new JSON Lines file")
    parser.add_argument("--order", metavar="off,on|on,off|on|off", choices=("off,on", "on,off", "off", "on"), default="off,on")
    parser.add_argument("--rounds", type=int, default=16)
    parser.add_argument("--idle", type=int, default=600)
    parser.add_argument("--panel", type=int, default=60)
    opt = parser.parse_args()
    require(min(opt.rounds, opt.idle, opt.panel) > 0, "durations")
    opt.broker = opt.broker.resolve()
    digest = hashlib.sha256(opt.broker.read_bytes()).hexdigest()
    with ExitStack() as stack:
        report = stack.enter_context(opt.report.open("x")) if opt.report else None
        for mode in opt.order.split(","):
            def emit(name, **values):
                line = json.dumps(dict(memory=mode, phase=name, sha256=digest, **values))
                print(line, flush=True)
                if report:
                    print(line, file=report, flush=True)
            require(hashlib.sha256(opt.broker.read_bytes()).hexdigest() == digest, "binary changed")
            run(opt, mode, emit)


if __name__ == "__main__":
    main()

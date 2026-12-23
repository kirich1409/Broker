"""Reproducible macOS acceptance run. Uses temporary state and loopback only."""
import argparse
import concurrent.futures
import json
import os
from pathlib import Path
import socket
import sqlite3
import statistics
import subprocess as sp
import tempfile
import time
import urllib.parse
import http.client

base = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser()
parser.add_argument("--broker", type=Path, default=base / "broker")
parser.add_argument("--idle", type=int, default=600, help="idle test duration, seconds")
parser.add_argument("--count", type=int, default=1000)
parser.add_argument("--report", type=Path, help="write JSON Lines to a new file")
options = parser.parse_args()
report = options.report.open("x") if options.report else None
binary = options.broker.resolve()


def sample(proc):
    rss, cpu = sp.check_output(["ps", "-p", str(proc.pid), "-o", "rss=,time="],
                               text=True).split()
    minutes, seconds = cpu.split(":")
    lines = sp.check_output(["lsof", "-nP", "-a", "-p", str(proc.pid), "-Ff"],
                            text=True).splitlines()
    return dict(rss_mib=round(int(rss)/1024, 2), cpu_s=round(60*int(minutes)+float(seconds), 3),
                fds=sum(line.startswith("f") and line[1:].isdigit() for line in lines))


def emit(name, **values):
    line = json.dumps(dict(test=name, **values))
    print(line, flush=True)
    if report:
        print(line, file=report, flush=True)


class Client:
    def __init__(self):
        self.socket = socket.socket(socket.AF_UNIX)
        self.socket.settimeout(12)
        self.socket.connect(str(state / "broker.sock"))
        self.file = self.socket.makefile("rb")
        while not self.call("hello")["ready"]:
            time.sleep(.025)

    def call(self, method, **params):
        request = dict(jsonrpc="2.0", id=1, method="v1."+method, params=params)
        self.socket.sendall(json.dumps(request).encode()+b"\n")
        reply = json.loads(self.file.readline())
        if "error" in reply:
            raise RuntimeError(reply["error"])
        return reply["result"]

    def close(self):
        self.file.close()
        self.socket.close()

    def run(self, key, work, argv, cancel=False):
        result = self.call("submit", **{"request-id": key, "workload": "build",
                           "root": str(work), "cwd": ".", "argv": argv})
        ref = {"job-id": result["job-id"]}
        if cancel:
            self.call("cancel", **ref)
        while True:
            j = self.call("wait", **ref, **{"timeout-ms": 2000})
            if j["finished-at-ms"] and not j["cleanup-pending"]:
                return j


def seed():
    with sqlite3.connect(state/"broker.sqlite") as db:
        db.executescript((base/"internal/store/migrations/001_jobs.sql").read_text())
        db.executemany("""INSERT INTO jobs(job_id,request_id,request_digest,workload,pool,tool,
            root_path,cwd,state,accepted_at_ms,finished_at_ms,released_at_ms,reason)
            VALUES(?,?,zeroblob(32),'build','compute','demo','/p','/p','failed',1,5,6,'spawn_failed')""",
            [(f"fixture{i}", f"seed{i}") for i in range(10000)])
    db.close()


def history(n):
    c = Client()
    elapsed = []
    for i in range(2500):
        job = "fixture"+str(4*i+n)
        started = time.perf_counter()
        j = c.call("status", **{"job-id": job})
        elapsed.append(1000*(time.perf_counter()-started))
        assert j["job-id"] == job and j["state"] == "failed"
    c.close()
    return elapsed


def churn(n):
    root = state/str(n)
    root.mkdir(exist_ok=True)
    c = Client()
    count = 0
    for i in range(n, options.count, 4):
        cancel = i%17 == 0
        if i%29 == 0:
            c.close()
            c = Client()
        j = c.run(f"run{i}", root, ["/bin/sleep", ".3"] if cancel else ["/usr/bin/true"], cancel)
        assert j["state"] == ("cancelled" if cancel else "succeeded"), j
        count += int(cancel)
        if i%250 == 249:
            emit("checkpoint", approximate_count=i+1, **sample(server))
    c.close()
    return count


def probe_web():
    web = sp.Popen([binary, "web", *flags], stdout=sp.PIPE, text=True)
    try:
        link = urllib.parse.urlsplit(web.stdout.readline().strip())
        conn = http.client.HTTPConnection(link.hostname, link.port, timeout=10)
        conn.request("POST", "/session", headers={"Origin": "http://"+link.netloc,
                     "X-Broker-Login": link.fragment.split("=")[1]})
        reply = conn.getresponse()
        reply.read()
        assert reply.status == 200
        auth = {"Cookie": reply.getheader("Set-Cookie").split(";")[0]}
        conn.request("GET", "/api/v1/events", headers=auth)
        stream = conn.getresponse()
        assert stream.status == 200 and stream.readline().startswith(b"event:")
        page = http.client.HTTPConnection(link.hostname, link.port, timeout=10)
        t = time.monotonic()
        initial = sample(web)
        for _ in range(3):
            for route in ("overview", "jobs", "metrics"):
                page.request("GET", "/api/v1/"+route, headers=auth)
                r = page.getresponse()
                assert r.status == 200, r.read()
                json.loads(r.read())
            time.sleep(5)
        current = sample(web)
        emit("web_sse", **current, core=sample(server),
             cpu_pct=round(100*(current["cpu_s"]-initial["cpu_s"])/(time.monotonic()-t), 3))
        page.close()
        stream.close()
        conn.close()
    finally:
        web.terminate()
        web.wait(timeout=10)
    with socket.socket() as test:
        assert test.connect_ex((link.hostname, link.port)) != 0
    time.sleep(5.5)
    emit("web_closed", **sample(server))


with tempfile.TemporaryDirectory(dir="/tmp", prefix="rb-bench-") as tmp:
    state = Path(tmp)
    seed()
    (state/"broker.toml").write_text("[pools.compute]\ncapacity=2\n[workloads.build]\npool='compute'\n")
    flags = ["--state-dir", tmp]
    server = sp.Popen([binary, "serve", *flags])
    try:
        for i in range(500):
            if (state/"broker.sock").exists():
                break
            time.sleep(.01)
        with concurrent.futures.ThreadPoolExecutor(4) as threads:
            results = sum(threads.map(history, range(4)), [])
            emit("history", samples=len(results), p95_ms=round(statistics.quantiles(results, n=100)[94], 3),
                 **sample(server))
            t = time.perf_counter()
            cancelled = sum(threads.map(churn, range(4)))
            emit("commands", requests=options.count, cancelled=cancelled,
                 wall_s=round(time.perf_counter()-t, 3), **sample(server))
        c = Client()
        j = c.run("output", state, ["/bin/dd", "if=/dev/zero", "bs=1048576", "count=1024"])
        length = (state/"jobs"/j["job-id"]/"stdout").stat().st_size
        assert j["state"] == "succeeded" and j["stdout-truncated"] and length == 8 << 20
        c.close()
        emit("output_1GiB", bytes_kept=length, **sample(server))
        probe_web()
        before = sample(server)
        t = time.monotonic()
        while time.monotonic()-t < options.idle:
            time.sleep(min(60, max(0, options.idle-(time.monotonic()-t))))
            after = sample(server)
            span = time.monotonic()-t
            emit("idle", elapsed_s=round(span), cpu_pct=round(100*(after["cpu_s"]-before["cpu_s"])/span, 4),
                 **after)
    finally:
        server.terminate()
        server.wait(timeout=15)

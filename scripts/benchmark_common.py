"""Shared synthetic history and Unix RPC client for local acceptance runs."""
import json
from pathlib import Path
import socket
import sqlite3
import time

base = Path(__file__).resolve().parents[1]


class Client:
    def __init__(self, state):
        self.socket = socket.socket(socket.AF_UNIX)
        self.socket.settimeout(12)
        self.socket.connect(str(state / "broker.sock"))
        self.file = self.socket.makefile("rb")
        deadline = time.monotonic() + 15
        while not self.call("hello")["ready"]:
            if time.monotonic() >= deadline:
                raise TimeoutError("hello")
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


def seed(state):
    with sqlite3.connect(state/"broker.sqlite") as db:
        db.executescript((base/"internal/store/migrations/001_jobs.sql").read_text())
        db.executemany("""INSERT INTO jobs(job_id,request_id,request_digest,workload,pool,tool,
            root_path,cwd,state,accepted_at_ms,finished_at_ms,released_at_ms,reason)
            VALUES(?,?,zeroblob(32),'build','compute','demo','/p','/p','failed',1,5,6,'spawn_failed')""",
            [(f"fixture{i}", f"seed{i}") for i in range(10000)])
    db.close()


def history(state, n):
    c = Client(state)
    elapsed = []
    for i in range(2500):
        job = "fixture"+str(4*i+n)
        started = time.perf_counter()
        j = c.call("status", **{"job-id": job})
        elapsed.append(1000*(time.perf_counter()-started))
        assert j["job-id"] == job and j["state"] == "failed"
    c.close()
    return elapsed

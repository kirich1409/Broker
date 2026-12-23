"""One real MCP wait per client across four serialized jobs, without model quota."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from pathlib import Path
import json
import subprocess as sp
import tempfile
import time

binary = Path(__file__).resolve().parents[1] / "broker"


def client(stack, state):
    proc = stack.enter_context(sp.Popen([binary, "mcp", "--state-dir", state],
                                        stdin=sp.PIPE, stdout=sp.PIPE, text=True))
    stack.callback(proc.terminate)

    def send(method, params, seq=None):
        msg = dict(jsonrpc="2.0", method=method, params=params)
        if seq is not None:
            msg["id"] = seq
        print(json.dumps(msg), file=proc.stdin, flush=True)
        if seq is None:
            return
        while True:
            reply = json.loads(proc.stdout.readline())
            if reply.get("id") == seq:
                if "error" in reply or reply["result"].get("isError"):
                    raise RuntimeError(reply)
                return reply["result"]

    send("initialize", dict(protocolVersion="2025-06-18", capabilities={},
                            clientInfo=dict(name="queue-test", version="1")), 1)
    send("notifications/initialized", {})
    return lambda n, tool, args: send("tools/call", dict(name=tool, arguments=args), n)["structuredContent"]


def run():
    with tempfile.TemporaryDirectory(dir="/tmp") as tmp, ExitStack() as stack:
        state = Path(tmp).resolve()
        broker = stack.enter_context(sp.Popen([binary, "serve", "--state-dir", state]))
        stack.callback(broker.terminate)
        for _ in range(250):
            if (state/"broker.sock").exists():
                break
            time.sleep(.02)
        clients = [client(stack, state) for _ in range(4)]
        receipts = []
        for i, call in enumerate(clients):
            root = state/str(i)
            root.mkdir()
            receipt = call(2, "submit", {"request-id": f"test-{i}", "workload": "build",
                                         "root": str(root), "cwd": ".", "argv": ["/bin/sleep", "9"]})
            receipts.append(receipt)
        assert all(r.get("reason") == "pool_full" for r in receipts[1:]), receipts
        with ThreadPoolExecutor(4) as pool:
            waits = [pool.submit(call, 3, "wait", {"job-id": r["job-id"], "timeout-ms": 45000})
                     for call, r in zip(clients, receipts)]
            end = 0
            for wait, receipt in zip(waits, receipts):
                job = wait.result()
                assert job["job-id"] == receipt["job-id"] and job["state"] == "succeeded", job
                assert job["started-at-ms"] >= end, job
                end = job["finished-at-ms"]
                print(job["sequence"], job["state"], job["wait-ms"], job["duration-ms"], flush=True)


if __name__ == "__main__":
    run()

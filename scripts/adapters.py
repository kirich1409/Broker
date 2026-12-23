"""Measure incremental RSS for the optional local clients and demo drivers."""
import argparse
import json
from pathlib import Path
import re
import subprocess as sp
import tempfile
import time

base = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser()
parser.add_argument("--broker", type=Path, default=base / "broker")
parser.add_argument("--park", action="store_true", help="also verify idle provider exit after one minute")
options = parser.parse_args()
binary = options.broker.resolve()


def rss(pid):
    return int(sp.check_output(["ps", "-p", str(pid), "-o", "rss="])) / 1024


def free_pages():
    snapshot = sp.check_output(["vm_stat"], text=True)
    page_size = int(re.search(r"page size of (\d+)", snapshot).group(1))
    free = int(re.search(r"Pages free:\s+(\d+)", snapshot).group(1))
    return round(free * page_size / (1 << 20), 2)


def send(p, seq, method, params):
    msg = dict(jsonrpc="2.0", method=method, params=params)
    if seq:
        msg["id"] = seq
    p.stdin.write(json.dumps(msg)+"\n")
    p.stdin.flush()
    if not seq:
        return
    while True:
        response = json.loads(p.stdout.readline())
        if response.get("id") == seq:
            if "error" in response or response["result"].get("isError"):
                raise RuntimeError("unexpected MCP error")
            return response["result"]


def attach():
    p = sp.Popen([binary, "mcp", *flags], stdin=sp.PIPE, stdout=sp.PIPE, text=True)
    clients.append(p)
    send(p, 1, "initialize", dict(protocolVersion="2025-11-25",
         capabilities={}, clientInfo=dict(name="acceptance", version="1")))
    send(p, None, "notifications/initialized", {})
    send(p, 2, "tools/list", {})
    # Read a real job from each adapter before loading optional providers.
    send(p, 3, "tools/call", dict(name="status", arguments={"job-id": job_id}))


def measure(stage, drivers=(), web=None):
    core = rss(server.pid)
    mcp = [rss(c.pid) for c in clients]
    providers = [rss(pid) for pid in drivers]
    panel = rss(web.pid) if web else 0
    print(json.dumps(dict(stage=stage, core_mib=round(core,2),
        clients_mib=[round(n,2) for n in mcp], providers_mib=[round(n,2) for n in providers],
        web_mib=round(panel,2), total_mib=round(core+sum(mcp)+sum(providers)+panel,2),
        system_free_mib=free_pages())), flush=True)


with tempfile.TemporaryDirectory(dir="/tmp", prefix="rb-adapters-") as tmp:
    state = Path(tmp)
    (state/"broker.toml").write_text((base/"examples/broker.toml").read_text())
    flags = ["--state-dir", tmp]
    clients = []
    web = None
    server = sp.Popen([binary, "serve", *flags], cwd=base)
    try:
        for i in range(500):
            if (state/"broker.sock").exists():
                break
            time.sleep(.01)
        job_id = json.loads(sp.check_output(
            [binary,"run","build",*flags,"--json","--root",tmp,"--","/usr/bin/true"],
            stderr=sp.DEVNULL))["job-id"]
        measure("core")
        attach()
        measure("one")
        for _ in range(3):
            attach()
        measure("four")
        send(clients[0],4,"tools/call",dict(name="capabilities",arguments={}))
        drivers = sp.check_output(["pgrep","-P",str(server.pid)],text=True).split()
        assert len(drivers) == 2, drivers
        measure("drivers",drivers)
        web=sp.Popen([binary,"web",*flags],stdout=sp.PIPE)
        assert b"#access=" in web.stdout.readline()
        measure("all",drivers,web)
        if options.park:
            time.sleep(63)
            check = sp.run(["pgrep","-P",str(server.pid)],capture_output=True)
            assert check.returncode == 1, "idle provider was not unloaded"
            measure("parked",web=web)
            send(clients[0],5,"tools/call",dict(name="capabilities",arguments={}))
            assert len(sp.check_output(["pgrep","-P",str(server.pid)]).split()) == 2
            print("Both providers reconnected", flush=True)
    finally:
        if web:
            web.terminate()
            web.wait(timeout=10)
        for c in clients:
            c.stdin.close()
            c.wait(timeout=10)
        server.terminate()
        server.wait(timeout=10)

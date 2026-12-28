"""Broker VM provider. Only the owner inventory contains names of denied VMs."""
import argparse
import json
import os
from pathlib import Path
import platform
import re
import socket
import subprocess
import sys
import time
from urllib.parse import urlsplit
from uuid import UUID, uuid4

# utmctl list lacks architecture and RAM. Read only the required fields in one
# Apple event session, without parsing localized table columns or VM names.
INVENTORY = """
JSON.stringify(Application("UTM").virtualMachines().map(v => {
    const c = v.configuration();
    return {uuid:v.id(), name:v.name(), backend:v.backend(), status:v.status(),
            arch:c.architecture, memory:c.memory};
}))
"""


def require(condition):
    if not condition:
        raise ValueError("invalid or unavailable VM")


def inventory():
    raw = subprocess.check_output([args.osascript, "-l", "JavaScript", "-e", INVENTORY],
                                  timeout=4, text=True)
    found = {}
    for vm in json.loads(raw):
        uid = str(UUID(vm["uuid"])).upper()
        require(uid not in found)
        arch = platform.machine() if vm["backend"] == "apple" else vm.get("arch")
        vm["arch"] = "arm64" if arch == "aarch64" else arch
        vm["uuid"] = uid
        found[uid] = vm
    return found


def ctl(*argv):
    return subprocess.check_output([args.utmctl, *argv], timeout=30, text=True,
                                   stdin=subprocess.DEVNULL).strip().lower()


def load():
    if not state.exists():
        return {}
    return json.loads(state.read_text())


def save(records):
    tmp = state.with_suffix(".tmp")
    with tmp.open("w") as out:
        json.dump(records, out)
        out.flush()
        os.fsync(out.fileno())
    os.replace(tmp, state)


def policy(vm, p):
    mode = p.get("mode", "persistent")
    require(mode == "persistent" or (mode == "disposable" and vm["backend"] == "qemu"))
    tags = p.get("tags", [])
    require(len(tags) <= 24)
    for tag in tags:
        require(re.fullmatch(r"[a-z0-9][a-z0-9._-]{0,127}", tag))
        require(tag not in {"persistent", "disposable", "ssh", "guest-agent",
                            "arm64", "x86_64", "utm", "apple", "qemu"})
    conn = {"kind": "guest-agent", "address": vm["uuid"], "driver": "utm"}
    if p.get("ssh"):
        dest = urlsplit("ssh://" + p["ssh"])
        require(dest.hostname and dest.port and dest.username and dest.password is None
                and not (dest.path or dest.query or dest.fragment))
        require(re.fullmatch(r"[a-zA-Z0-9_][a-zA-Z0-9_.-]*", dest.username))
        require(re.fullmatch(r"[a-zA-Z0-9:][a-zA-Z0-9.:-]*", dest.hostname))
        conn = {"kind": "ssh", "address": dest.hostname, "port": str(dest.port),
                "user": dest.username}
    return {"mode": mode, "tags": tags, "connection": conn, "revision": uuid4().hex}


def tags(vm, record):
    base = ["utm", vm["backend"], vm["arch"] or "unknown"]
    if "mode" in record:
        base += [record["mode"], record["connection"]["kind"], *record["tags"]]
    return list(dict.fromkeys(base))


def admin(p, records):
    action = p["action"]
    # Revocation must also work when UTM is offline or the VM was removed.
    machines = {} if action == "deny" else inventory()
    if action != "list":
        uid = str(UUID(p["uuid"])).upper()
        record = records.get(uid, {})
        if action == "allow":
            require("generation" not in record)
            records[uid] = policy(machines[uid], p)
        elif action == "deny":
            if "generation" in record:
                record["denied"] = True  # Preserve cleanup and the existing lease.
            else:
                records.pop(uid, None)
        else:
            raise ValueError()
        save(records)
        if action == "deny":
            return [dict(uuid=uid, allowed=False, tags=[], status="denied")]
        machines = {uid: machines[uid]}
    rows = []
    for uid, vm in machines.items():
        record = records.get(uid, {})
        rows.append(dict(uuid=uid, name=vm["name"], status=vm["status"],
                         backend=vm["backend"], tags=tags(vm, record),
                         allowed=bool(record) and not record.get("denied", False),
                         **{"memory-mib": vm["memory"]}))
    return rows


def remaining(machines, records):
    # Include external UTM runs and outstanding starts. Never reclaim them
    # to fit a request. Missing observations cannot increase the budget.
    used = 0
    for uid in machines.keys() | records.keys():
        vm = machines.get(uid)
        if "generation" in records.get(uid, {}) or (vm and vm["status"] != "stopped"):
            if not vm or not vm["memory"]:
                return 0
            used += vm["memory"] + args.overhead
    return args.budget - used


def resource(vm, record, available):
    uid = vm["uuid"]
    mib = vm["memory"]
    memory = {"node": "local"}
    if isinstance(mib, int) and mib > 0:
        memory["local-forecast-bytes"] = (mib + args.overhead) << 20
    # Invalidate outstanding offers after an owner edit or a RAM change.
    instance = f"{record['revision']}-{mib}-{vm['backend']}-{vm['arch']}"
    r = dict(id=uid, instance=instance, type="vm", tags=tags(vm, record),
             state="unavailable", memory=memory)
    if "generation" in record:
        r.update(generation=record["generation"], instance=record["instance"])
        memory.update({"run-id": record["generation"], "at-ms": int(time.time()*1000)})
        if record["phase"] == "ready" and vm["status"] == "started":
            r.update(state="busy", connection=record["connection"])
    elif (vm["status"] == "stopped" and "local-forecast-bytes" in memory
          and mib + args.overhead <= available
          and (record["mode"] == "persistent" or vm["backend"] == "qemu")):
        r["state"] = "cold"
    return r


def ready(uid, record):
    conn = record["connection"]
    if conn["kind"] == "ssh":
        with socket.create_connection((conn["address"], int(conn["port"])), timeout=2) as sock:
            with sock.makefile("rb") as stream:
                return stream.readline(256).startswith(b"SSH-")
    windows = any(t == "windows" or t.startswith("windows-") for t in record["tags"])
    probe = ["cmd.exe", "/c", "exit", "0"] if windows else ["/usr/bin/true"]
    ctl("exec", uid, "--cmd", *probe)
    return True


def prepare(p, records):
    uid = p["id"]
    record = records[uid]
    machines = inventory()
    vm = machines[uid]
    r = resource(vm, record, remaining(machines, records))
    require(p["instance"] == r["instance"])
    if "generation" in record:
        require(record["generation"] == p["generation"] and r["state"] == "busy")
        return r
    require(r["state"] == "cold" and ctl("status", uid) == "stopped")
    record.update(generation=p["generation"], phase="starting", instance=r["instance"])
    save(records)
    flags = ["--disposable"] if record["mode"] == "disposable" else []
    ctl("start", "--hide", uid, *flags)
    record["phase"] = "owned"
    save(records)
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        status = ctl("status", uid)
        require(status in ("starting", "started"))
        try:
            if status == "started" and ready(uid, record):
                vm = inventory()[uid]
                require(vm["status"] == "started")
                record["phase"] = "ready"
                save(records)
                return resource(vm, record, 0)
        except (OSError, subprocess.SubprocessError):
            pass
        time.sleep(1)
    raise TimeoutError()


def release(p, records):
    uid, gen = p["id"], p["generation"]
    record = records.get(uid, {})
    result = {"generation": gen, "clean": True}
    if record.get("generation") != gen:
        return result
    status = ctl("status", uid)
    if status != "stopped":
        # Ambiguous start: never stop a VM that might belong to the operator.
        require(record["phase"] != "starting")
        if status == "started":
            ctl("stop", uid, "--request")
        deadline = time.monotonic() + 60
        while ctl("status", uid) != "stopped":
            require(time.monotonic() < deadline)
            time.sleep(1)
    for key in ("generation", "instance", "phase"):
        del record[key]
    if record.get("denied"):
        del records[uid]
    save(records)
    result["memory"] = {"node": "local", "run-id": gen, "stopped": True,
                        "at-ms": int(time.time()*1000)}
    return result


def dispatch(method, p):
    if method == "initialize":
        return dict(protocol=1, types=["vm"], operations=["list", "vm", "prepare", "release"])
    records = load()
    if method == "list":
        if not records:
            return {"resources": []}
        machines = inventory()
        available = remaining(machines, records)
        return {"resources": [resource(vm, records[uid], available) for uid, vm in machines.items()
                              if uid in records]}
    return {"vm": admin, "prepare": prepare, "release": release}[method](p, records)


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser()
    parser.add_argument("--utmctl", default="/Applications/UTM.app/Contents/MacOS/utmctl")
    parser.add_argument("--osascript", default="/usr/bin/osascript")
    parser.add_argument("--budget", type=int, default=8192, help="UTM RAM budget in MiB")
    parser.add_argument("--overhead", type=int, default=0, help="extra MiB per VM")
    args = parser.parse_args()
    require(args.budget > 0 and args.overhead >= 0)
    state = Path(os.environ["BROKER_PROVIDER_DIR"]) / "vm.json"
    for line in sys.stdin:
        reply = {"jsonrpc": "2.0", "id": None}
        try:
            request = json.loads(line)
            reply["id"] = request["id"]
            reply["result"] = dispatch(request["method"], request["params"])
        except Exception:
            reply["error"] = {"code": -32000, "message": "VM operation failed"}
        print(json.dumps(reply, ensure_ascii=False), flush=True)

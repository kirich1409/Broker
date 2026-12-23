"""Resource Broker v1 driver for an Android slot managed by Simlock.

An enrollment or an installed virtual image is an operator prerequisite.
Never start the platform tools directly. Never take over another lease.
"""
import argparse
import json
import os
from pathlib import Path
import re
import select
import subprocess
import sys
import time

parser = argparse.ArgumentParser()
parser.add_argument("--model", required=True)
parser.add_argument("--physical", action="store_true")
parser.add_argument("--manual", action="store_true",
                    help="require register-existing before advertising a physical phone")
parser.add_argument("--package", action="append", default=[],
                    help="disposable test package, initially absent, removed on release")
args = parser.parse_args()
if args.manual and not args.physical:
    parser.error("--manual requires --physical")
if any(not re.fullmatch(r"[a-zA-Z]\w*(?:\.[a-zA-Z]\w*)+", p) for p in args.package):
    parser.error("invalid package name")
root = Path(os.environ["BROKER_PROVIDER_DIR"])
file = root / "android.json"
state = json.loads(file.read_text()) if file.exists() else {}
slot = "physical" if args.physical else "virtual"
slot_id = slot + "-" + args.model


def persist():
    temp = file.with_suffix(".tmp")
    with temp.open("w") as f:
        json.dump(state, f)
        f.flush()
        os.fsync(f.fileno())
    temp.replace(file)


def simlock(*argv, timeout=12):
    return subprocess.run(["simlock", *argv], timeout=timeout, check=True,
                          capture_output=True, text=True).stdout


def adb(*argv):
    return simlock("adb", "-s", state["address"], *argv, timeout=30)


def inventory():
    return json.loads(simlock("status", "--json"))


def physical(status):
    found = [d for d in status["devices"] if d.get("physical")
             and d["spec"]["platform"] == "android"
             and d["spec"]["model"] == args.model and d["state"] != "deleted"]
    # Simlock chooses by model. Ambiguous enrollment must not select another phone.
    return found[0] if len(found) == 1 else None


def current(status):
    return next((l for l in status["leases"] if l["id"] == state.get("lease")), None)


def resource():
    status = inventory()
    d = physical(status) if args.physical else None
    item = dict(id=slot_id, type="android", tags=[slot, args.model],
                instance="slot:" + slot_id, state="unavailable")
    if state.get("lease"):
        active = current(status)
        if (active and state.get("ready") and active["deviceId"] == state["instance"]
                and active["ttlDeadline"] > time.time() * 1000):
            item.update(state="busy", generation=state["generation"], instance=state["instance"],
                        connection=state["connection"])
    elif args.physical:
        if d and d["state"] == "ready" and (not args.manual or state.get("registered") == d["id"]):
            item.update(state="free", instance=d["id"])
    elif images.get("virtualDevices", True) and args.model in images["models"]:
        item["state"] = "cold"
    return item


def installed(package):
    # Query only the exact disposable package. An ambiguous response is unsafe.
    output = adb("shell", "pm", "list", "packages", package)
    if any(not line.startswith("package:") for line in output.splitlines() if line.strip()):
        raise ValueError()
    return ("package:" + package) in output.splitlines()


def prepare(p):
    if state.get("lease"):
        if state["generation"] != p["generation"] or not state.get("ready"):
            raise ValueError()
        return resource()
    before = resource()
    if before["state"] not in ("free", "cold") or before["instance"] != p["instance"]:
        raise ValueError()
    state.update(lease="rb-" + p["generation"], generation=p["generation"], ready=False)
    persist()
    options = ["lease", "--platform", "android", "--device", args.model,
               "--detach", "--ttl", "5m", "--lease-id", state["lease"], "--no-wait"]
    if args.physical:
        options.append("--physical")
    grant = json.loads(simlock(*options, timeout=150))
    lease, device = grant["lease"], grant["device"]
    if lease["id"] != state["lease"]:
        raise ValueError()
    if args.physical and lease["deviceId"] != before["instance"]:
        raise ValueError()
    env = grant.get("environment", {})
    address = env.get("ANDROID_SERIAL") or device.get("address")
    if not address:
        raise ValueError()
    connection = {"address": address, "ANDROID_SERIAL": address}
    for k in ("ANDROID_ADB_SERVER_PORT", "ADB_SERVER_SOCKET"):
        if k in env:
            connection[k] = str(env[k])
    state.update(address=address, connection=connection, instance=lease["deviceId"])
    persist()
    if args.physical and any(installed(pkg) for pkg in args.package):
        raise ValueError()  # previously installed data is never adopted or removed
    state.update(ready=True, managed=args.package)
    persist()
    return resource()


def release(p):
    generation = p["generation"]
    if state.get("lease"):
        if state["generation"] != generation:
            raise ValueError()
        active = current(inventory())
        if active:
            if active["deviceId"] != state.get("instance", active["deviceId"]):
                raise ValueError()
            if args.physical and state.get("ready"):
                for package in reversed(state["managed"]):
                    if installed(package):
                        adb("shell", "am", "force-stop", package)
                        if "Success" not in adb("uninstall", package) or installed(package):
                            raise ValueError()
            state["cleaned"] = True
            persist()
            simlock("release", state["lease"])
            if current(inventory()):
                raise ValueError()
        elif state.get("ready") and args.physical and not state.get("cleaned"):
            raise ValueError()  # lost upstream lease, cannot attest cleanup
        keep = state.get("registered")
        state.clear()
        if keep:
            state["registered"] = keep
        persist()
    return {"generation": generation, "clean": True}


def handle(method, p):
    if method == "initialize":
        ops = ["list", "prepare", "release"]
        if args.physical:
            ops.append("register-existing")
        return {"protocol": 1, "types": ["android"], "operations": ops}
    if method == "list":
        return {"resources": [resource()]}
    if method == "register-existing" and args.physical:
        d = physical(inventory())
        if not d or d["state"] != "ready" or state.get("lease"):
            raise ValueError()
        if p["address"] not in (d["id"], d.get("driverDeviceId"), args.model):
            raise ValueError()
        state["registered"] = d["id"]
        persist()
        return resource()
    if p.get("id") != slot_id or not re.fullmatch("gen_[a-f0-9]{32}", p["generation"]):
        raise ValueError()
    if method == "prepare":
        return prepare(p)
    if method == "release":
        return release(p)
    raise ValueError()


if __name__ == "__main__":
    simlock("whoami")
    images = json.loads(simlock("catalog", "--platform", "android", "--json"))["platforms"][0]
    # The upstream lease is independent of the broker's idle TTL. Renew only
    # while the driver is attached, never beyond loss of the original grant.
    renew = time.monotonic() + 60
    while True:
        ready, _, _ = select.select([sys.stdin], [], [], max(0, renew - time.monotonic()))
        if not ready:
            if state.get("ready") and not state.get("cleaned"):
                simlock("lease", "renew", state["lease"], "--ttl", "5m")
            renew = time.monotonic() + 60
            continue
        line = sys.stdin.readline()
        if not line:
            break
        request = json.loads(line)
        response = dict(jsonrpc="2.0", id=request["id"])
        try:
            response["result"] = handle(request["method"], request["params"])
        except (ValueError, KeyError, OSError, subprocess.SubprocessError):
            response["error"] = dict(code=-32000, message="Android operation refused")
        print(json.dumps(response), flush=True)

"""Offline protocol example. No Android SDK or real device is accessed."""
import json
import os
from pathlib import Path
import re
import shutil
import sys
import time
import uuid

root = Path(os.environ["BROKER_PROVIDER_DIR"])
manifest = root / "devices.json"


def save():
    temp = manifest.with_suffix(".tmp")
    temp.write_text(json.dumps(devices))
    temp.replace(manifest)


def device(name, cold):
    return dict(id=name, instance=str(uuid.uuid4()), type="phone",
                state="cold" if cold else "free", tags=["demo", name])


if manifest.exists():
    devices = json.loads(manifest.read_text())
else:
    devices = {"one": device("one", True)}
    save()


def handle(method, p):
    if method == "initialize":
        return dict(protocol=1, types=["phone"],
                    operations=["list", "register-existing", "prepare", "release"])
    if method == "list":
        # A test bench may swap the instance behind a stable slot ID.
        current = json.loads(manifest.read_text())
        devices.clear()
        devices.update(current)
        return dict(resources=list(devices.values()))
    if method == "register-existing":
        name = p["address"]
        if not re.fullmatch(r"[a-zA-Z0-9_-]{1,48}", name):
            raise ValueError()
        devices.setdefault(name, device(name, False))
        save()
        return devices[name]
    d = devices[p["id"]]
    if p["instance"] != d["instance"]:
        raise ValueError()
    gen = p["generation"]
    if not re.fullmatch(r"gen_[a-f0-9]{32}", gen):
        raise ValueError()
    if method == "prepare":
        if d["state"] == "busy":
            if d["generation"] != gen:
                raise ValueError()
            return d
        if (root / "stall").exists():
            time.sleep(120)
        session = root / gen
        session.mkdir(mode=0o700, exist_ok=True)
        d.update(generation=gen, state="busy", connection={"directory": str(session)})
        save()
        if (root / "lose-reply").exists():
            sys.exit(12)
        return d
    if method == "release":
        if (root / "fail-cleanup").exists() or d.get("generation", gen) != gen:
            raise ValueError()
        if (root / "slow-cleanup").exists():
            time.sleep(0.35)
        session = root / gen
        if session.exists():
            shutil.rmtree(session)
        d.pop("generation", None)
        d.pop("connection", None)
        d["state"] = "free"
        save()
        return dict(generation=gen, clean=True)
    raise ValueError()


for line in sys.stdin:
    call = json.loads(line)
    response = dict(jsonrpc="2.0", id=call["id"])
    try:
        response["result"] = handle(call["method"], call["params"])
    except (ValueError, KeyError, OSError):
        response["error"] = dict(code=-32000, message="operation refused")
    print(json.dumps(response), flush=True)

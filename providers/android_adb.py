"""Broker v1 provider for one dedicated, already connected Android target.

Only inspects ADB. Never installs applications, starts AVDs or erases user data.
Use on an independent ADB host, never alongside another manager of this target.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
import uuid


def digest(value):
    return hashlib.sha256(value.encode()).hexdigest()


class Device:
    def __init__(self, root, serial, executable, tags):
        self.serial = serial
        self.adb = executable
        self.slot = "adb-" + digest(serial)
        self.tags = list(dict.fromkeys(tags))
        # Atomic claim across duplicate provider entries in this broker profile.
        self.claim = root.parent / ("." + self.slot + ".json")
        self.root = root

    def inspect(self):
        # The broker has a two-second discovery deadline for the whole list.
        deadline = time.monotonic() + 1.7

        def run(*argv):
            return subprocess.run([self.adb, *argv], check=True, capture_output=True,
                                  text=True, timeout=max(.01, deadline-time.monotonic())).stdout

        rows = [line.split() for line in run("devices", "-l").splitlines()]
        matches = [r for r in rows if r and r[0] == self.serial]
        if len(matches) != 1 or matches[0][1:2] != ["device"]:
            raise ValueError()
        ids = [s.split(":", 1)[1] for s in matches[0][2:] if s.startswith("transport_id:")]
        if len(ids) != 1 or not re.fullmatch(r"[1-9][0-9]*", ids[0]):
            raise ValueError()
        # Pin the probe to this transport, even if the serial reconnects.
        output = run("-t", ids[0], "shell",
                     "getprop sys.boot_completed; cat /proc/sys/kernel/random/boot_id")
        ready, boot = output.strip().splitlines()
        if ready.strip() != "1":
            raise ValueError()
        instance = digest(self.slot + ":" + ids[0] + ":" + str(uuid.UUID(boot.strip())))
        return instance, ids[0]

    def current(self):
        try:
            return json.loads(self.claim.read_text())
        except FileNotFoundError:
            return None

    def resource(self):
        result = dict(id=self.slot, type="android", tags=self.tags,
                      instance=self.slot, state="unavailable")
        try:
            instance, transport = self.inspect()
        except (ValueError, OSError, subprocess.SubprocessError):
            return result
        result["instance"] = instance
        held = self.current()
        if held is None:
            result["state"] = "free"
        elif held["provider"] == self.root.name and held["instance"] == instance:
            result.update(state="busy", generation=held["generation"],
                          connection=dict(address=self.serial, ANDROID_SERIAL=self.serial,
                                          transport_id=transport))
        return result

    def handle(self, method, params):
        if method == "initialize":
            return dict(protocol=1, types=["android"], operations=["list", "prepare", "release"])
        if method == "list":
            return dict(resources=[self.resource()])
        generation = params["generation"]
        if params["id"] != self.slot or not re.fullmatch(r"gen_[0-9a-f]{32}", generation):
            raise ValueError()
        record = dict(provider=self.root.name, generation=generation, instance=params["instance"])
        held = self.current()
        if method == "release":
            # Allocation-only. A stale release must never remove another claim.
            if held == record:
                self.claim.unlink()
            elif held is not None and held["generation"] == generation:
                raise ValueError()
            return dict(generation=generation, clean=True)
        if method != "prepare" or (held is not None and held != record):
            raise ValueError()
        r = self.resource()
        if r["instance"] != record["instance"] or r["state"] == "unavailable":
            raise ValueError()
        if held is None:
            temp = self.root / "pending.json"
            with temp.open("w") as f:
                json.dump(record, f)
                f.flush()
                os.fsync(f.fileno())
            try:
                os.link(temp, self.claim)
            finally:
                temp.unlink()
        r = self.resource()
        if r.get("generation") != generation or r["instance"] != record["instance"]:
            raise ValueError()
        return r


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--serial", required=True)
    parser.add_argument("--adb", default="adb", help="path to Android SDK platform-tools adb")
    parser.add_argument("--tag", action="append", default=[])
    args = parser.parse_args()
    if not re.fullmatch(r"[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}", args.serial):
        parser.error("expected a USB serial or emulator-NNNN")
    if len(args.tag) > 32 or any(not t or len(t.encode()) > 128 for t in args.tag):
        parser.error("invalid tags")
    device = Device(Path(os.environ["BROKER_PROVIDER_DIR"]), args.serial, args.adb, args.tag)
    for line in sys.stdin:
        reply = dict(jsonrpc="2.0", id=None)
        try:
            request = json.loads(line)
            reply["id"] = request["id"]
            reply["result"] = device.handle(request["method"], request["params"])
        except (OSError, KeyError, TypeError, ValueError):
            reply["error"] = dict(code=-32000, message="Android target unavailable")
        print(json.dumps(reply), flush=True)


if __name__ == "__main__":
    main()

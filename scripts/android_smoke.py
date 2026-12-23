"""Opt-in end-to-end check with two CLI clients and a dedicated Simlock phone."""
import argparse
import concurrent.futures
import json
import os
from pathlib import Path
import subprocess
import tempfile
import time

base = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser()
parser.add_argument("--broker", type=Path, default=base / "broker")
parser.add_argument("--model", help="explicit enrolled physical test phone model")
args = parser.parse_args()
binary = args.broker.resolve()


def cli(name, *argv, token=None):
    cmd = [binary, name, *argv]
    if token:
        cmd.extend(["--lease-file", "-"])
    result = subprocess.run(cmd, capture_output=True, timeout=160,
                            input=token, text=True)
    if result.returncode:
        raise RuntimeError(f"{name} exited with {result.returncode}: "
                           f"{result.stderr[-500:]} {result.stdout[:400]}")
    return json.loads(result.stdout)


def wait(acq, target):
    for _ in range(25):
        result = cli("wait", acq, *flags, "--timeout", "2s")
        if result["state"] == target:
            return
        if result["state"] not in ["queued", "preparing", "releasing"]:
            raise RuntimeError(str(result))
    raise TimeoutError(target)


def build(agent):
    work = state / agent
    work.mkdir()
    j = cli("run", "build", *flags, "--json", "--root", work, "--task-id", agent,
            "--artifact", "App.apk", "--artifact", "Probe.apk",
            "--", "python3", base / "examples/android/build_smoke.py")
    assert j["state"] == "succeeded" and len(j["artifacts"]) == 2, j
    files = []
    for a in j["artifacts"]:
        dest = state / (agent + "-" + a["name"])
        cli("artifact", a["artifact-id"], *flags, "--out", dest)
        files.append(dest)
    print(agent, "build and fetch OK", j["duration-ms"], "ms", flush=True)
    return files


def test_on_phone(acq, files):
    wait(acq, "offered")
    grant = cli("confirm", acq, *flags)
    if "lease-id" not in grant:
        if grant["state"] == "releasing":
            wait(acq, "failed")
        raise RuntimeError(f"confirm failed: {grant['state']} {grant.get('reason')}")
    token = grant["lease-id"]
    try:
        conn = grant["targets"][0]["connection"]
        address = conn["address"]
        env = os.environ.copy()
        env.update({k: v for k, v in conn.items() if k != "address"})
        # The installed CLI's screen-size subcommand uses a positional platform.
        subprocess.run(["mcp-devices-cli", "screen-size", "android", "--device", address],
                       env=env, check=True, timeout=20, stdout=subprocess.DEVNULL)
        print("MCP Devices reached the granted target", flush=True)

        def adb(*argv):
            check = cli("access", *flags, token=token)
            assert check["state"] == "granted"
            p = subprocess.run(["simlock", "adb", "-s", address, *argv], env=env,
                               text=True, capture_output=True, timeout=30)
            if p.returncode:
                raise RuntimeError(f"simlock adb {argv[0]}: {p.stderr[:220]}")
            return p.stdout

        for apk in files:
            assert "Success" in adb("install", "-t", apk)
        for visit in (1, 2):
            out = adb("shell", "am", "instrument", "-w", "dev.resourcebroker.smoke.test/.Probe")
            if f"visits={visit}" not in out or "INSTRUMENTATION_CODE: -1" not in out:
                raise RuntimeError(out[:250])
        print("Android instrumentation visits 1, 2 OK", flush=True)
    finally:
        cli("release", *flags, token=token)
        wait(acq, "released")
        print("Returned and verified clean", flush=True)


with tempfile.TemporaryDirectory(prefix="rb-smoke-", dir="/tmp") as tmp:
    state = Path(tmp)
    flags = ["--state-dir", tmp]
    profile = """
[pools.compute]
capacity = 2
[workloads.build]
pool = "compute"
[leases]
ttl = "2m"
offer = "45s"
prepare = "90s"
"""
    if args.model:
        params = [str(base / "providers/android.py"), "--model", args.model,
                  "--physical", "--manual", "--package", "dev.resourcebroker.smoke",
                  "--package", "dev.resourcebroker.smoke.test"]
        profile += '\n[providers.android]\ncommand = "python3"\nargs = ' + json.dumps(params)
    (state / "broker.toml").write_text(profile)
    server = subprocess.Popen([binary, "serve", *flags])
    try:
        for i in range(300):
            if (state / "broker.sock").exists():
                break
            time.sleep(.01)
        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            bundles = list(pool.map(build, ["agent-a", "agent-b"]))
        if args.model:
            print("Register", cli("register-existing", *flags, "--provider", "android",
                                  "--address", args.model), flush=True)
            requests = [cli("acquire", *flags, "--type", "android", "--task-id", agent)
                        for agent in ("agent-a", "agent-b")]
            assert [r["state"] for r in requests] == ["offered", "queued"], requests
            for r, files in zip(requests, bundles):
                test_on_phone(r["acquire-id"], files)
    finally:
        server.terminate()
        server.wait(timeout=12)

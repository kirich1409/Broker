"""Move explicitly selected Android SDK packages to an offline broker cache."""
import argparse
import fcntl
import json
from pathlib import Path
import platform
import subprocess
import sys
import tempfile
import tomllib

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "providers"))
from android_images import Images, PACKAGE


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--state-dir", type=Path, default=Path.home() / ".resource-broker")
    parser.add_argument("--provider", default="emulator")
    parser.add_argument("packages", nargs="+")
    args = parser.parse_args()
    state = args.state_dir.resolve()
    provider = args.provider
    root = state / "providers" / provider
    if root.parent != state / "providers" or root.resolve() != root or not root.is_dir():
        parser.error("expected an initialized provider directory")
    config = tomllib.loads((state / "broker.toml").read_text())["providers"][provider]
    argv = config["args"]
    if not any(Path(a).name == "android_emulator.py" for a in argv):
        parser.error("expected Android Emulator provider")
    sdk = Path(argv[argv.index("--sdk") + 1]).resolve()
    android = argv[argv.index("--android") + 1]
    abi = {"arm64": "arm64-v8a", "x86_64": "x86_64"}[platform.machine()]
    packages = []
    for name in args.packages:
        match = PACKAGE.fullmatch(name)
        if not match or match[3] != abi or match.groups() in packages:
            parser.error("expected distinct system image paths for the host ABI")
        packages.append(match.groups())

    # Listing an empty SDK excludes installed packages absent from the repository.
    with tempfile.TemporaryDirectory() as empty:
        output = subprocess.check_output(
            [android, "--sdk=" + empty, "sdk", "list", "--all", "system-images/*"],
            text=True, timeout=60, stdin=subprocess.DEVNULL)
    available = {m.groups() for line in output.splitlines()
                 if line.strip() and (m := PACKAGE.fullmatch(line.split()[0])) and m[3] == abi}
    with (state / "broker.lock").open("r+") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        for name in args.packages:
            opened = subprocess.run(["lsof", "-nP", "+D", str(sdk / name)],
                                    capture_output=True)
            if opened.returncode != 1 or opened.stdout or opened.stderr:
                parser.error("cannot confirm idle package: " + name)
        images = Images(root, sdk, abi, android, 30, 16384)
        if not set(packages) <= available:
            parser.error("package missing from remote catalog")
        tmp = images.index.with_suffix(".tmp")
        tmp.write_text(json.dumps(sorted("system-images/" + "/".join(p) for p in available)))
        tmp.replace(images.index)
        images.adopt(packages, available)
    print("Transferred packages:", len(packages))


if __name__ == "__main__":
    main()

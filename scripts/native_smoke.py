"""Build two temporary Git worktrees with local Gradle and Xcode, offline."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess as sp
import tempfile
import time
import zipfile

base = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser()
parser.add_argument("--broker", type=Path, default=base / "broker")
options = parser.parse_args()
binary = options.broker.resolve()


def git(*args):
    sp.run(["git", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgSign=false",
            "-c", "user.name=Agent", "-c", "user.email=demo@example.invalid", *args],
           cwd=source, check=True, stdout=sp.DEVNULL, env={**os.environ,
           "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1"})


def cli(method, key, *args):
    return json.loads(sp.check_output([binary, method, key, "--state-dir", state,
                                      "--json", *args], timeout=15))


def check(receipt):
    key = receipt["job-id"]
    for _ in range(50):
        job = cli("wait", key, "--timeout", "4s")
        if job["finished-at-ms"]:
            if job["state"] != "succeeded":
                for stream in ("stderr", "stdout"):
                    log = sp.check_output([binary, "logs", key, "--state-dir", state,
                                           "--stream", stream])
                    print(log.decode(errors="replace")[-2000:])
                raise AssertionError(job)
            print(job["tool"], job["state"], "wait", job["wait-ms"], "ms, run",
                  job["duration-ms"], "ms", flush=True)
            return job
    raise TimeoutError(key)


def fetch(job):
    item, = job["artifacts"]
    dest = temp / Path(item["name"]).name
    sp.check_output([binary, "artifact", item["artifact-id"], "--state-dir", state, "--out", dest])
    assert hashlib.sha256(dest.read_bytes()).hexdigest() == item["sha256"]
    return dest


with tempfile.TemporaryDirectory(dir="/tmp", prefix="rb-native-") as tmp:
    temp = Path(tmp).resolve()
    state, source, swift = (temp / n for n in ("state", "java", "swift"))
    state.mkdir(mode=0o700)
    (state / "broker.toml").write_text("[pools.compute]\ncapacity=2\n[workloads.build]\npool='compute'\n")
    source.mkdir()
    git("init", "--quiet")
    (source / "settings.gradle").write_text("rootProject.name = 'BrokerJava'\n")
    (source / "build.gradle").write_text("plugins { id 'java' }\n")
    hello = source / "src/main/java/Hello.java"
    hello.parent.mkdir(parents=True)
    hello.write_text("public class Hello {}\n")
    (source / "Package.swift").write_text("""// swift-tools-version: 5.9
import PackageDescription
let package = Package(name: "BrokerSwift", targets: [.executableTarget(name: "BrokerSwift")])
""")
    main = source / "Sources/BrokerSwift/main.swift"
    main.parent.mkdir(parents=True)
    main.write_text('print("broker swift")\n')
    git("add", ".")
    git("commit", "--quiet", "-m", "temporary fixture")
    git("worktree", "add", "--quiet", "--detach", str(swift))
    # An uncommitted edit must be picked up by the Java compiler.
    hello.write_text('public class Hello { static final String VALUE = "live-workspace"; }\n')
    alias = temp / "alias"
    alias.symlink_to(source)
    server = sp.Popen([binary, "serve", "--state-dir", state], env={**os.environ,
                      "GRADLE_USER_HOME": str(temp/"gradle-cache")})
    try:
        for i in range(300):
            if (state / "broker.sock").exists():
                break
            time.sleep(.02)
        gradle = cli("submit", "build", "--root", source, "--task-id", "native",
                     "--timeout", "3m", "--artifact", "build/libs/BrokerJava.jar",
                     "--", "gradle", "--offline", "--no-daemon", "--no-watch-fs",
                     "--max-workers=1", "-Dorg.gradle.jvmargs=-Xmx384m", "jar")
        blocked = cli("submit", "build", "--root", alias, "--cwd", "src",
                      "--", "/usr/bin/grep", "edited-in-queue", "queued.txt")
        assert blocked.get("reason") == "workspace_busy", blocked
        (source / "src/queued.txt").write_text("edited-in-queue\n")
        xcode = cli("submit", "build", "--root", swift, "--task-id", "native",
                    "--timeout", "3m", "--artifact", "Derived/Build/Products/Debug/BrokerSwift",
                    "--", "xcodebuild", "-scheme", "BrokerSwift", "-configuration", "Debug",
                    "-destination", "platform=macOS", "-derivedDataPath", str(swift / "Derived"),
                    "-disableAutomaticPackageResolution", "-skipPackageUpdates",
                    "-jobs", "1", "CODE_SIGNING_ALLOWED=NO", "build")
        assert xcode["state"] != "queued", xcode
        third = cli("submit", "build", "--root", temp, "--", "/usr/bin/true")
        assert third.get("reason") == "pool_full", third
        cli("cancel", third["job-id"])
        assert cli("wait", third["job-id"])["state"] == "cancelled"
        assert cli("status", blocked["job-id"])["state"] == "queued"
        java_job = check(gradle)
        swift_job = check(xcode)
        check(blocked)
        assert swift_job["started-at-ms"] < java_job["finished-at-ms"]
        assert java_job["started-at-ms"] < swift_job["finished-at-ms"]
        shutil.rmtree(source / "build")
        shutil.rmtree(swift / "Derived")
        with zipfile.ZipFile(fetch(java_job)) as jar:
            assert b"live-workspace" in jar.read("Hello.class")
        assert b"broker swift" in fetch(swift_job).read_bytes()
        print("OK: overlapping builds, shared slot limit, workspace lock, live inputs, both artifacts verified")
    finally:
        server.terminate()
        server.wait(timeout=15)

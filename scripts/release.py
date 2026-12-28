"""Build and check a native macOS archive. Never creates tags or publishes."""
from __future__ import annotations

import argparse
import gzip
import hashlib
import io
import os
from pathlib import Path
import platform
import re
import shutil
import struct
import subprocess
import sys
import tarfile
import tempfile
import zlib

ROOT = Path(__file__).resolve().parents[1]
ASSETS = (
    "LICENSE",
    "providers/android.py",
    "providers/android_adb.py",
    "providers/android_emulator.py",
    "providers/android_images.py",
    "providers/chrome.cjs",
    "providers/local-slot.cjs",
    "providers/preview.cjs",
    "providers/utm.py",
    "skills/resource-broker/SKILL.md",
    "examples/codex-hooks/gradle_guard.py",
    "examples/codex-hooks/hooks.json",
)
EXECUTABLES = {"broker", "smoke.sh"}
FILES = sorted({*ASSETS, *EXECUTABLES, "THIRD_PARTY_NOTICES", "SHA256SUMS"})
MAX_BYTES = 64 << 20
TARGET = "15.0"
GO_LICENSE = "911f8f5782931320f5b8d1160a76365b83aea6447ee6c04fa6d5591467db9dad"


def require(ok, message):
    if not ok:
        raise ValueError(message)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def version(sha, tag):
    require(re.fullmatch("[0-9a-f]{40}", sha), "expected a full commit SHA")
    if tag is None:
        return "dev-" + sha[:12]
    require(re.fullmatch(r"v(?:0|[1-9][0-9]*)(?:[.](?:0|[1-9][0-9]*)){2}", tag)
            and len(tag) <= 64, "expected vX.Y.Z")
    return tag


def git(root, *args, data=None):
    return subprocess.check_output(
        ["git", "--no-replace-objects", "--no-optional-locks", "-c", "core.fsmonitor=false", *args],
        cwd=root, input=data)


def check_source(root, sha, tag):
    version(sha, tag)
    require(git(root, "rev-parse", "--verify", "HEAD").strip().decode() == sha, "unexpected HEAD")
    require(not git(root, "status", "--porcelain", "--untracked-files=normal"), "dirty checkout")
    if tag is not None:
        oid = git(root, "show-ref", "--hash", "--verify", "refs/tags/"+tag).strip().decode()
        commit = git(root, "rev-parse", "--verify", oid+"^{commit}").strip().decode()
        require(commit == sha, "tag does not identify this commit")
        main = git(root, "show-ref", "--hash", "--verify", "refs/remotes/origin/main").strip().decode()
        git(root, "merge-base", "--is-ancestor", sha, main)
        return oid


def snapshot(root, dest, sha):
    # Materialize regular Git blobs directly. No checkout filters, export
    # substitutions, untracked files, submodules or symlink traversal.
    tree = git(root, "ls-tree", "-rz", sha, "--", "cmd", "internal", "go.mod", "go.sum",
               "skills/resource-broker/embed.go", "examples/codex-hooks/embed.go",
               "scripts/archive-smoke.sh", "scripts/release.py", *ASSETS)
    entries = []
    for line in tree.rstrip(b"\0").split(b"\0"):
        meta, name = line.split(b"\t", 1)
        mode, kind, oid = meta.split()
        name = name.decode()
        require(mode in (b"100644", b"100755") and kind == b"blob"
                and not name.startswith("/") and ".." not in name.split("/"), "unexpected source entry")
        entries.append((oid, name))
    blobs = io.BytesIO(git(root, "cat-file", "--batch", data=b"".join(k+b"\n" for k, _ in entries)))
    for oid, name in entries:
        found, kind, size = blobs.readline().split()
        data = blobs.read(int(size))
        require(found == oid and kind == b"blob" and len(data) == int(size)
                and blobs.read(1) == b"\n", "invalid source object")
        src = root/name
        require(not src.is_symlink() and src.resolve() == src and src.read_bytes() == data,
                "source differs from commit")
        target = dest/name
        target.parent.mkdir(parents=True, exist_ok=True)
        with target.open("xb") as f:
            f.write(data)
    require((dest/"scripts/release.py").is_file(), "builder missing from commit")


def macho(data):
    # Native thin MH_EXECUTE, CPU_TYPE_ARM64, macOS LC_BUILD_VERSION.
    magic, cpu, subtype, kind, count, size = struct.unpack_from("<6I", data)
    require((magic, cpu, subtype, kind) == (0xfeedfacf, 0x100000c, 0, 2), "expected Mach-O arm64")
    pos = 32
    minimum = []
    for _ in range(count):
        cmd, n = struct.unpack_from("<2I", data, pos)
        require(n >= 8 and pos+n <= 32+size <= len(data), "invalid load command")
        if cmd == 0x32:
            require(n >= 24, "short LC_BUILD_VERSION")
            minimum.append(struct.unpack_from("<2I", data, pos+8))
        if cmd in (0xc, 0x80000018, 0x8000001f, 0x80000023):
            offset, = struct.unpack_from("<I", data, pos+8)
            path = data[pos+offset:pos+n].split(b"\0", 1)[0]
            require(path.startswith((b"/usr/lib/", b"/System/Library/")) and b"/../" not in path,
                    "external runtime dependency")
        pos += n
    require(pos == 32+size and minimum == [(1, 15 << 16)], "expected macOS 15.0 deployment target")


def notices(go, binary, source):
    # The binary, not the top-level require list, defines the linked modules.
    lines = go("version", "-m", str(binary)).decode().splitlines()
    toolchain = lines[0].split()[-1]
    require(not any(line.strip().startswith("=>") for line in lines), "module replacement")
    deps = [line.split()[1:] for line in lines if line.lstrip().startswith("dep\t")]
    require(deps and all(len(row) == 3 for row in deps), "missing module identity")
    goroot = Path(go("env", "GOROOT").decode().strip())
    license_file = goroot/"LICENSE"
    if goroot.name == "libexec" and not license_file.exists():
        license_file = goroot.parent/"LICENSE"
    require(digest(license_file.read_bytes()) == GO_LICENSE, "unknown Go license")
    parts = []

    def add(component, path):
        data = path.read_bytes()
        require(data.strip() and not path.is_symlink(), "invalid license file")
        parts.append(f"=== {component} / {path.name} ===\n".encode()+data+b"\n")

    add(toolchain, license_file)
    add(toolchain, goroot/"PATENTS")
    packages = go("list", "-mod=readonly", "-deps", "./cmd/broker").decode().splitlines()
    vendor = {"/".join(pkg.split("/")[:4]) for pkg in packages if pkg.startswith("vendor/golang.org/x/")}
    for package in sorted(vendor):
        for name in ("LICENSE", "PATENTS"):
            add(toolchain+" "+package, goroot/"src"/package/name)
    sums = (source/"go.sum").read_text().splitlines()
    template = "{{if and .Module (not .Module.Main)}}{{.Module.Path}} {{.Module.Dir}}{{end}}"
    modules = go("list", "-mod=readonly", "-deps", "-f", template, "./cmd/broker").decode()
    roots = dict(line.split(" ", 1) for line in modules.splitlines() if line)
    require(roots.keys() == {row[0] for row in deps}, "module list mismatch")
    for module, ver, checksum in sorted(deps):
        require(f"{module} {ver} {checksum}" in sums, "module absent from go.sum")
        base = Path(roots[module])
        add(module+" "+ver, base/"LICENSE")
        for extra in ("NOTICE", "PATENTS", "COPYING"):
            if (base/extra).exists():
                add(module+" "+ver, base/extra)
        if module == "github.com/mattn/go-sqlite3":
            parts.append(b"SQLite amalgamation (sqlite3-binding.c), public domain. https://sqlite.org/copyright.html\n")
    return b"\n".join(parts)


def compile_files(source, temp, label, sha):
    # Isolate all build flags and the object cache, including cgo. Only
    # dependencies fetched and verified against the commit may be reused.
    go_bin = shutil.which("go")
    require(go_bin, "Go required on the build host")
    env = dict(PATH="/usr/bin:/bin:/usr/sbin:/sbin", HOME=os.environ["HOME"],
               GOENV="off", GOWORK="off", GOTOOLCHAIN="local", GOFLAGS="", GOPROXY="off",
               GOCACHE=str(temp/"cache"), GOOS="darwin", GOARCH="arm64", CGO_ENABLED="1",
               MACOSX_DEPLOYMENT_TARGET=TARGET)
    for k in ("GOMODCACHE", "GOPATH"):
        if k in os.environ:
            env[k] = os.environ[k]
    for k in ("CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS"):
        env[k] = f"-O2 -g -mmacosx-version-min={TARGET}"

    def go(*args):
        return subprocess.check_output([go_bin, *args], env=env, cwd=source)

    binary = temp/"broker"
    go("mod", "verify")
    flags = f"-s -w -X resourcebroker/internal/version.Name={label} -X resourcebroker/internal/version.Commit={sha}"
    go("build", "-mod=readonly", "-buildvcs=false", "-trimpath", "-ldflags", flags,
       "-o", str(binary), "./cmd/broker")
    files = {path: (source/path).read_bytes() for path in ASSETS}
    files["smoke.sh"] = (source/"scripts/archive-smoke.sh").read_bytes()
    files["broker"] = binary.read_bytes()
    files["THIRD_PARTY_NOTICES"] = notices(go, binary, source)
    files["SHA256SUMS"] = manifest(files)
    return files


def manifest(files):
    return "".join(f"{digest(files[k])}  {k}\n" for k in FILES if k != "SHA256SUMS").encode()


def mode(name):
    return 0o755 if name in EXECUTABLES else 0o644


def pack(files):
    require(sorted(files) == FILES, "archive allowlist mismatch")
    raw = io.BytesIO()
    with tarfile.open(fileobj=raw, mode="w", format=tarfile.USTAR_FORMAT) as tar:
        for name in FILES:
            item = tarfile.TarInfo(name)
            item.size, item.mode = len(files[name]), mode(name)
            tar.addfile(item, io.BytesIO(files[name]))
    return raw.getvalue()


def unpack(blob, expected):
    require(digest(blob) == expected, "wrong archive checksum")
    gz = zlib.decompressobj(16 + zlib.MAX_WBITS)
    data = gz.decompress(blob, MAX_BYTES+1)
    require(gz.eof and not gz.unused_data and len(data) <= MAX_BYTES, "invalid or oversized gzip")
    with tarfile.open(fileobj=io.BytesIO(data), mode="r:") as tar:
        require(tar.getnames() == FILES, "unexpected member list")
        files = {}
        for m in tar.getmembers():
            require(m.type == tarfile.REGTYPE and 0 < m.size <= MAX_BYTES
                    and m.mode == mode(m.name), "unsafe member")
            files[m.name] = tar.extractfile(m).read()
    require(data == pack(files), "noncanonical tar")
    require(files["SHA256SUMS"] == manifest(files), "member checksum mismatch")
    macho(files["broker"])
    return files


def checked_files(blob, expected):
    files = unpack(blob, expected)
    for name in ASSETS:
        require(files[name] == (ROOT/name).read_bytes(), "asset differs from checkout")
    require(files["smoke.sh"] == (ROOT/"scripts/archive-smoke.sh").read_bytes(),
            "smoke test differs from checkout")
    return files


def verify(blob, expected, label, sha):
    files = checked_files(blob, expected)
    with tempfile.TemporaryDirectory(dir="/private/tmp") as tmp:
        dest = Path(tmp)
        for name, data in files.items():
            f = dest/name
            f.parent.mkdir(parents=True, exist_ok=True)
            f.write_bytes(data)
            f.chmod(mode(name))
        subprocess.run(["/bin/sh", "smoke.sh", label, sha], cwd=dest, check=True, timeout=30,
                       env=dict(PATH="/usr/bin:/bin", BROKER_SOURCE=str(ROOT),
                                GOROOT=os.environ.get("GOROOT", str(dest/"missing"))))


def compress(files):
    buf = io.BytesIO()
    with gzip.GzipFile(fileobj=buf, mode="wb", mtime=0) as archive:
        archive.write(pack(files))
    return buf.getvalue()


def archive_name(label):
    return f"broker-{label}-darwin-arm64.tar.gz"


def write_archive(output, label, blob):
    name = archive_name(label)
    checksum = digest(blob)
    output.mkdir(mode=0o700)
    with (output/name).open("xb") as f:
        f.write(blob)
    with (output/(name+".sha256")).open("xb") as f:
        f.write(f"{checksum}  {name}\n".encode())
    print(checksum, name)


def build(args, label):
    output = args.output.resolve()
    require(not output.exists() and not output.is_relative_to(ROOT), "new output directory outside checkout required")
    oid = check_source(ROOT, args.sha, args.tag)
    with tempfile.TemporaryDirectory(dir="/private/tmp") as tmp:
        temp = Path(tmp)
        source = temp/"src"
        snapshot(ROOT, source, args.sha)
        files = compile_files(source, temp, label, args.sha)
        blob = compress(files)
        verify(blob, digest(blob), label, args.sha)
    require(check_source(ROOT, args.sha, args.tag) == oid, "tag changed during build")
    write_archive(output, label, blob)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="action", required=True)
    for action in ("build", "verify"):
        command = sub.add_parser(action)
        command.add_argument("--sha", required=True)
        refs = command.add_mutually_exclusive_group(required=True)
        refs.add_argument("--tag")
        refs.add_argument("--rehearsal", action="store_true")
        if action == "build":
            command.add_argument("--output", type=Path, required=True)
        else:
            command.add_argument("--archive", type=Path, required=True)
            command.add_argument("--sha256", required=True)
    args = parser.parse_args()
    require(sys.platform == "darwin" and platform.machine() == "arm64", "requires native macOS arm64")
    label = version(args.sha, args.tag)
    if args.action == "build":
        build(args, label)
    else:
        require(args.archive.stat().st_size <= MAX_BYTES, "oversized archive")
        verify(args.archive.read_bytes(), args.sha256, label, args.sha)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, zlib.error, subprocess.SubprocessError, struct.error, tarfile.TarError) as e:
        sys.exit(f"Archive check failed: {e}")

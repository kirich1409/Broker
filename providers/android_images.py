"""Private, expendable Android SDK roots. Only the provider writes this cache."""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import threading
import time
import uuid

DAY = 86400
PACKAGE = re.compile(r"system-images/(android-[0-9]+(?:\.[0-9]+)?)/"
                     r"([a-zA-Z0-9_-]+)/(arm64-v8a|x86_64)")


def image_key(parts):
    name = "/".join(("system-images", *parts))
    if not PACKAGE.fullmatch(name):
        raise ValueError("invalid image")
    return name.replace("/", "_")


def valid_image(root, parts):
    path = root.joinpath("system-images", *parts)
    return (path.resolve() == path and (path / "package.xml").is_file() and
            (path / "system.img").is_file() and (path / "system.img").stat().st_size > 0)


class Images:
    def __init__(self, root, sdk, abi, android, days, space):
        if days < 1 or space < 1:
            raise ValueError("invalid image policy")
        self.base = root.resolve() / "image-cache"
        self.base.mkdir(mode=0o700, exist_ok=True)
        if self.base.is_symlink():
            raise ValueError("unsafe image cache")
        self.sdk, self.abi, self.android = sdk, abi, android
        self.ttl, self.space = days * DAY, space << 20
        self.index = self.base / "catalog.json"
        self.retry = 0

    def refresh(self):
        # A list RPC has a two-second deadline. Never wait for the SDK network here.
        try:
            result = subprocess.run(
                [self.android, "--sdk=" + str(self.sdk), "sdk", "list", "--all", "system-images/*"],
                text=True, capture_output=True, stdin=subprocess.DEVNULL, check=True, timeout=45)
            packages = sorted({line.split()[0] for line in result.stdout.splitlines()
                               if line.strip() and PACKAGE.fullmatch(line.split()[0])
                               and line.split()[0].endswith("/" + self.abi)})
            if packages:
                tmp = self.index.with_suffix(".tmp")
                tmp.write_text(json.dumps(packages))
                tmp.replace(self.index)
        except (OSError, ValueError, subprocess.SubprocessError):
            pass  # Keep the last complete catalog for offline use.

    def available(self):
        packages, updated = set(), 0
        try:
            for name in json.loads(self.index.read_text()):
                m = PACKAGE.fullmatch(name)
                if m and m[3] == self.abi:
                    packages.add(m.groups())
            updated = self.index.stat().st_mtime
        except (OSError, TypeError, ValueError):
            pass
        now = time.time()
        if now >= max(updated + DAY, self.retry):
            self.retry = now + 300
            threading.Thread(target=self.refresh, daemon=True).start()
        return packages

    def entries(self):
        for path in self.base.glob("system-images_*"):
            try:
                marker = path / ".broker-image"
                if path.is_symlink() or marker.is_symlink():
                    continue
                parts = tuple(json.loads(marker.read_text()))
                if len(parts) == 3 and image_key(parts) == path.name:
                    yield parts, path, marker.stat().st_mtime
            except (OSError, TypeError, ValueError):
                continue

    def collect(self, records):
        held = {tuple(r["variant"][:3]) for r in records.values()}
        for parts, path, used in self.entries():
            if parts not in held and time.time() - used >= self.ttl:
                # Move out of the catalog before deletion, even across a crash.
                path.rename(self.base / (".discard-" + uuid.uuid4().hex))
        # One serialized provider per root. No install runs during discovery.
        for path in self.base.iterdir():
            if re.fullmatch(r"\.(install|discard)-[0-9a-f]{32}", path.name) and not path.is_symlink():
                shutil.rmtree(path, ignore_errors=True)

    def variants(self, installed, free):
        cached = {p for p, path, _ in self.entries()
                  if p[2] == self.abi and valid_image(path, p)}
        remote = self.available() if free >= self.space else set()
        # Prefer existing packages, then standard phone images over special targets.
        def preference(p):
            return (p not in cached, p[1] != "google_apis", p[1], p[0])
        for parts in sorted(remote | cached, key=preference):
            if (*parts, "new") not in installed:
                yield (*parts, "new", "on-demand")

    def ensure(self, parts, free):
        target = self.base / image_key(parts)
        for key, path, _ in self.entries():
            if key == parts and valid_image(path, parts):
                (path / ".broker-image").touch()
                return path
        if target.exists() or free < self.space or parts not in self.available():
            raise ValueError("image unavailable")
        stage = self.base / (".install-" + uuid.uuid4().hex)
        stage.mkdir(mode=0o700)
        try:
            # Do not accept new agreements or give the installer a link to the host SDK.
            licenses = self.sdk / "licenses"
            if licenses.is_dir():
                shutil.copytree(licenses, stage / "licenses")
            # Android CLI resolves the emulator as a dependency. Give it a
            # private copy of the installed version metadata, never a writable
            # link into the real SDK during installation.
            for filename in ("package.xml", "source.properties"):
                metadata = self.sdk / "emulator" / filename
                if metadata.is_file():
                    (stage / "emulator").mkdir(exist_ok=True)
                    shutil.copy2(metadata, stage / "emulator")
            env = dict(os.environ, ANDROID_HOME=str(stage), ANDROID_SDK_ROOT=str(stage))
            subprocess.run([self.android, "--sdk=" + str(stage), "sdk", "install",
                            "/".join(("system-images", *parts))], env=env,
                           stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                           check=True, timeout=900)
            if not valid_image(stage, parts):
                raise ValueError("incomplete SDK package")
            # A CLI may still have installed its own emulator. Only publish
            # the image, never a second emulator or transient SDK objects.
            for item in stage.iterdir():
                if item.name != "system-images":
                    if item.is_dir() and not item.is_symlink():
                        shutil.rmtree(item)
                    else:
                        item.unlink()
            # avdmanager derives its SDK root from the launcher's physical directory.
            tools = Path("cmdline-tools/latest")
            (stage / tools / "bin").mkdir(parents=True, exist_ok=True)
            shutil.copy2(self.sdk / tools / "bin/avdmanager", stage / tools / "bin")
            for item in (tools / "lib", Path("emulator"), Path("platform-tools")):
                (stage / item).symlink_to(self.sdk / item)
            (stage / ".broker-image").write_text(json.dumps(parts))
            stage.rename(target)
            return target
        finally:
            if stage.exists():
                shutil.rmtree(stage)

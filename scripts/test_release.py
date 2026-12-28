"""Small offline regression tests. Git writes occur only in temporary repositories."""
import gzip
import io
import os
from pathlib import Path
import struct
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import release as r


def executable(cpu=0x100000c, target=15, extra=b""):
    build = struct.pack("<6I", 0x32, 24, 1, target << 16, 0, 0)
    return struct.pack("<8I", 0xfeedfacf, cpu, 0, 2, 1+bool(extra), 24+len(extra), 0, 0)+build+extra


def unpack(raw):
    blob = gzip.compress(raw)
    return r.unpack(blob, r.digest(blob))


class ArchiveTest(unittest.TestCase):
    def setUp(self):
        self.files = {name: b"content" for name in r.FILES}
        self.files["broker"] = executable()
        self.files["SHA256SUMS"] = r.manifest(self.files)
        self.raw = r.pack(self.files)

    def test_names(self):
        sha = "a"*40
        self.assertEqual(r.version(sha, None), "dev-"+"a"*12)
        self.assertEqual(r.version(sha, "v1.0.10"), "v1.0.10")
        for value in ("", "1.2.3", "v1.2", "v01.2.3", "v1.2.3-rc", "v1.2.3\n", "v1.2.3^{commit}"):
            with self.assertRaises(ValueError):
                r.version(sha, value)
        with self.assertRaises(ValueError):
            r.version("main", None)

    def test_macho(self):
        dylib = b"/opt/other.dylib\0"
        load = struct.pack("<6I", 12, 24+len(dylib), 24, 0, 0, 0)+dylib
        for bad in (executable(cpu=0x1000007), executable(target=27), executable(extra=load)):
            with self.assertRaises(ValueError):
                r.macho(bad)

    def test_checksums(self):
        self.assertEqual(unpack(self.raw), self.files)
        self.files["LICENSE"] = b"changed"
        with self.assertRaisesRegex(ValueError, "member checksum"):
            unpack(r.pack(self.files))
        blob = gzip.compress(self.raw)
        with self.assertRaisesRegex(ValueError, "archive checksum"):
            r.unpack(blob, "0"*64)
        with self.assertRaises(ValueError):
            r.unpack(blob*2, r.digest(blob*2))
        with self.assertRaises(ValueError):
            unpack(self.raw + b"hidden")

    def test_provider_allowlist(self):
        # Match the provider types distributed by scripts/install.py. Only
        # this test discovers files; the builder always names each one.
        shipped = sorted(path.relative_to(r.ROOT).as_posix() for path in (r.ROOT/"providers").iterdir()
                         if path.suffix in (".py", ".cjs"))
        self.assertIn("providers/utm.py", shipped)
        self.assertEqual(sorted(name for name in r.ASSETS if name.startswith("providers/")), shipped)
        with self.assertRaisesRegex(ValueError, "allowlist"):
            r.pack({**self.files, "providers/private.py": b"private"})

    def test_members(self):
        for bad in ("extra", "missing", "duplicate", "link", "mode", "path"):
            buf = io.BytesIO()
            with tarfile.open(fileobj=buf, mode="w") as tar:
                names = list(r.FILES)
                if bad == "extra":
                    names.append(".state")
                elif bad == "missing":
                    names.pop()
                elif bad == "duplicate":
                    names.append("LICENSE")
                elif bad == "path":
                    names[0] = "../LICENSE"
                for name in names:
                    data = self.files.get(name, b"private")
                    item = tarfile.TarInfo(name)
                    item.size, item.mode = len(data), r.mode(name)
                    if name == "broker" and bad == "mode":
                        item.mode = 0o777
                    if name == "LICENSE" and bad == "link":
                        item.type, item.linkname = tarfile.SYMTYPE, "../outside"
                    tar.addfile(item, io.BytesIO(data))
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                unpack(buf.getvalue())

    def test_repacked_asset(self):
        for name in (*r.ASSETS, "smoke.sh"):
            src = "scripts/archive-smoke.sh" if name == "smoke.sh" else name
            self.files[name] = (r.ROOT/src).read_bytes()
        self.files["smoke.sh"] = b"exit 0"
        self.files["SHA256SUMS"] = r.manifest(self.files)
        blob = gzip.compress(r.pack(self.files))
        with self.assertRaisesRegex(ValueError, "smoke test differs"):
            r.verify(blob, r.digest(blob), "dev", "a"*40)


class SourceTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        env = patch.dict(os.environ, dict(PATH=os.environ["PATH"], HOME=tmp.name,
                                         TMPDIR=tempfile.gettempdir(), GIT_CONFIG_NOSYSTEM="1",
                                         GIT_CONFIG_GLOBAL=os.devnull), clear=True)
        env.start()
        self.addCleanup(env.stop)
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.org")
        (self.root/"scripts").mkdir()
        (self.root/"scripts/release.py").write_text("trusted")
        self.git("add", "scripts")
        self.sha = self.commit()
        self.git("update-ref", "refs/remotes/origin/main", self.sha)

    def git(self, *args):
        return r.git(self.root, *args).strip().decode()

    def commit(self):
        self.git("commit", "-qm", "test", "--allow-empty")
        return self.git("rev-parse", "HEAD")

    def test_setup_sources(self):
        sources = ("skills/resource-broker/embed.go", "examples/codex-hooks/embed.go")
        for name in sources:
            path = self.root/name
            path.parent.mkdir(parents=True)
            path.write_bytes((r.ROOT/name).read_bytes())
        self.git("add", *sources)
        dest = self.root/"out"
        r.snapshot(self.root, dest, self.commit())
        for name in sources:
            self.assertEqual((dest/name).read_bytes(), (r.ROOT/name).read_bytes())
            self.assertNotIn(name, r.FILES)

    def test_tag_identity(self):
        self.git("tag", "v1.0.0")
        self.git("tag", "-a", "v1.0.1", "-m", "annotated")
        self.assertEqual(r.check_source(self.root, self.sha, "v1.0.0"), self.sha)
        self.assertNotEqual(r.check_source(self.root, self.sha, "v1.0.1"), self.sha)
        self.assertIsNone(r.check_source(self.root, self.sha, None))
        next_sha = self.commit()
        with self.assertRaisesRegex(ValueError, "HEAD"):
            r.check_source(self.root, self.sha, None)
        with self.assertRaisesRegex(ValueError, "tag does not identify"):
            r.check_source(self.root, next_sha, "v1.0.1")
        self.git("tag", "v1.0.2")
        with self.assertRaises(subprocess.CalledProcessError):
            r.check_source(self.root, next_sha, "v1.0.2")

    def test_workflow_tag_event(self):
        # Exercise the actual pre-build gate on macOS Bash 3.2, including
        # on Intel. The local origin advertises both tags and the main branch.
        self.git("tag", "-a", "v1.0.1", "-m", "annotated")
        self.git("tag", "v01.0.1")
        self.git("remote", "add", "origin", ".")
        oid = self.git("rev-parse", "refs/tags/v1.0.1")
        workflow = (r.ROOT/".github/workflows/archive.yml").read_text()
        block = workflow.split("        run: |\n", 1)[1].split("\n      - ", 1)[0]
        script = "sw_vers() { :; }; uname() { echo arm64; }; go() { :; }; make() { exit 42; }\n" + block
        event = dict(os.environ, GITHUB_EVENT_NAME="push", NEW_TAG="true", GITHUB_SHA=self.sha,
                     GITHUB_REF_NAME="v1.0.1", GITHUB_REF="refs/tags/v1.0.1", AFTER=oid)
        for expected, changes in (
            (42, {}), (42, dict(AFTER=self.sha)),
            (1, dict(GITHUB_REF="refs/heads/main", GITHUB_REF_NAME="main", AFTER=self.sha)),
            (1, dict(GITHUB_REF="refs/tags/v01.0.1", GITHUB_REF_NAME="v01.0.1", AFTER=self.sha)),
            (1, dict(GITHUB_REF_NAME="v1.0.2")), (1, dict(AFTER="a"*40)),
            (1, dict(NEW_TAG="false")), (1, dict(GITHUB_SHA="b"*40)),
        ):
            with self.subTest(changes=changes):
                result = subprocess.run(["/bin/bash", "-c", script], cwd=self.root, env={**event, **changes})
                self.assertEqual(result.returncode, expected)

    def test_hidden_changes(self):
        dest = self.root/"out"
        src = self.root/"scripts/release.py"
        self.git("update-index", "--assume-unchanged", "scripts/release.py")
        src.write_text("changed")
        r.check_source(self.root, self.sha, None)
        with self.assertRaisesRegex(ValueError, "differs from commit"):
            r.snapshot(self.root, dest, self.sha)
        src.write_text("trusted")
        (self.root/"private").write_text("not tracked")
        with self.assertRaisesRegex(ValueError, "dirty checkout"):
            r.check_source(self.root, self.sha, None)
        r.snapshot(self.root, dest, self.sha)
        self.assertEqual((dest/"scripts/release.py").read_text(), "trusted")
        self.assertFalse((dest/"private").exists())


if __name__ == "__main__":
    unittest.main()

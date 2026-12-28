"""Offline checks for the tap generator. No executable, network or brew is used."""
from argparse import Namespace
from pathlib import Path
import re
import tempfile
import unittest
from unittest.mock import patch

import homebrew as tap
import release as r
from test_release import executable


class FormulaTest(unittest.TestCase):
    def setUp(self):
        def replace(target, name, **kwargs):
            p = patch.object(target, name, **kwargs)
            self.addCleanup(p.stop)
            return p.start()

        replace(tap.subprocess, "Popen", side_effect=AssertionError("unexpected external process"))
        self.tool = replace(tap.subprocess, "check_output", side_effect=self.version)
        self.signature = replace(tap.sign_release, "verify_signature")
        self.fetch = replace(tap, "download", side_effect=self.download)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        replace(r, "ROOT", new=self.root/"source")
        r.ROOT.mkdir()
        self.formula = r.ROOT/"Formula"/tap.FORMULA
        self.args = Namespace(mode="generate", tag="v1.2.3", commit="a"*40, team_id="Z"*10, check=False)
        self.files = {name: b"content from release" for name in r.FILES}
        self.files["broker"] = executable()
        self.update_archive()

    def update_archive(self):
        self.files["SHA256SUMS"] = r.manifest(self.files)
        self.blob = r.compress(self.files)
        self.args.sha256 = r.digest(self.blob)
        self.sidecar = f"{self.args.sha256}  {r.archive_name(self.args.tag)}\n".encode()

    def download(self, url, limit):
        return self.sidecar if url.endswith(".sha256") else self.blob

    def version(self, command, **kwargs):
        self.assertEqual(command[1:], ["--version"])
        self.assertEqual(command[0].read_bytes(), self.files["broker"])
        self.assertEqual(kwargs["env"], {})
        if self.args.mode == "generate":
            self.signature.assert_called_with(command[0], self.args.team_id, online=True)
        return f"broker {self.args.tag} ({self.args.commit})\n".encode()

    def local(self):
        archive = self.root/"two versions #1"/r.archive_name(self.args.tag)
        archive.parent.mkdir()
        archive.write_bytes(self.blob)
        self.args.mode = "rehearse"
        self.args.archive = archive
        self.args.output = self.root/"test tap"/"Formula"/tap.FORMULA

    def test_published_formula(self):
        tap.generate(self.args)
        url = "https://github.com/kirich1409/Broker/releases/download/v1.2.3/broker-v1.2.3-darwin-arm64.tar.gz"
        self.assertEqual([c.args[0] for c in self.fetch.call_args_list], [url, url+".sha256"])
        text = self.formula.read_text()
        for field in ('class ResourceBroker < Formula', f'url "{url}"', 'version "1.2.3"',
                      f'sha256 "{self.args.sha256}"', r.digest(self.files["broker"]),
                      'MacOS.full_version', '"15.8.3"', 'bin.install_symlink libexec/"broker"',
                      'broker v1.2.3 ('+self.args.commit+')', '"-c", "SHA256SUMS"'):
            self.assertIn(field, text)
        self.assertEqual(re.findall(r"^  depends_on (.*)$", text, re.M),
                         ["arch: :arm64", "macos: :sequoia"])
        paths = text.split("libexec.install", 1)[1].split("bin.install_symlink", 1)[0]
        self.assertIn('cp "LICENSE", libexec/"LICENSE"', paths)
        self.assertNotIn('"LICENSE"', paths.split('cp "LICENSE"', 1)[0])
        self.assertEqual(set(re.findall(r'"([^"]+)"', paths)), {p.split("/")[0] for p in r.FILES})
        self.assertNotIn("file://", text)

    def test_independent_digest_and_published_checksum(self):
        original = self.args.sha256
        self.files["LICENSE"] = b"substitution"
        self.update_archive()
        self.args.sha256 = original
        with self.assertRaisesRegex(ValueError, "published checksum"):
            tap.generate(self.args)
        self.sidecar = f"{original}  {r.archive_name(self.args.tag)}\n".encode()
        with self.assertRaisesRegex(ValueError, "archive checksum"):
            tap.generate(self.args)
        self.signature.assert_not_called()
        self.tool.assert_not_called()
        self.assertFalse(self.formula.exists())

    def test_check_does_not_fix_an_edited_formula(self):
        tap.generate(self.args)
        self.args.check = True
        tap.generate(self.args)
        self.formula.write_text("changed")
        with self.assertRaisesRegex(ValueError, "formula differs"):
            tap.generate(self.args)
        self.assertEqual(self.formula.read_text(), "changed")

    def test_invalid_inputs(self):
        for key, value in (("tag", "v1.0.0-rc"), ("tag", "v01.2.3"), ("tag", 'v1.0.0"'),
                           ("commit", "main"), ("team_id", ""), ("sha256", "0")):
            with patch.dict(vars(self.args), {key: value}), self.assertRaises(ValueError):
                tap.generate(self.args)
        self.fetch.assert_not_called()

    def test_missing_asset_signature_and_cli_mismatch(self):
        self.fetch.side_effect = OSError("no public artifact")
        with self.assertRaises(OSError):
            tap.generate(self.args)
        self.fetch.side_effect = self.download
        self.signature.side_effect = ValueError("unapproved signature")
        with self.assertRaisesRegex(ValueError, "unapproved signature"):
            tap.generate(self.args)
        self.tool.assert_not_called()
        self.signature.side_effect = None
        self.tool.side_effect = lambda *a, **k: b"broker dev (unknown)\n"
        with self.assertRaisesRegex(ValueError, "unexpected CLI"):
            tap.generate(self.args)
        self.assertFalse(self.formula.exists())

    def test_only_newer_version(self):
        tap.generate(self.args)
        original = self.formula.read_bytes()
        self.files["LICENSE"] = b"other release"
        for tag in ("v1.2.3", "v1.2.2"):
            self.args.tag = tag
            self.update_archive()
            with self.assertRaisesRegex(ValueError, "newer"):
                tap.generate(self.args)
            self.assertEqual(self.formula.read_bytes(), original)
        self.args.tag = "v1.2.10"
        self.update_archive()
        tap.generate(self.args)
        self.assertIn('version "1.2.10"', self.formula.read_text())

    def test_local_rehearsal(self):
        self.local()
        tap.generate(self.args)
        text = self.args.output.read_text()
        self.assertTrue(text.startswith(tap.LOCAL))
        self.assertIn(self.args.archive.as_uri(), text)
        self.assertFalse(self.formula.exists())
        self.fetch.assert_not_called()
        self.signature.assert_not_called()

    def test_rehearsal_cannot_update_tap(self):
        self.local()
        alias = self.root/"alias"
        alias.symlink_to(r.ROOT)
        for directory in (r.ROOT, alias):
            self.args.output = directory/"Formula"/tap.FORMULA
            with self.assertRaises(ValueError):
                tap.generate(self.args)
        self.assertFalse(self.formula.exists())


if __name__ == "__main__":
    unittest.main()

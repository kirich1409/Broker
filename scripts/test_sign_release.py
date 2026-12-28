"""Offline gate tests. No credentials, subprocesses, Keychain or network."""
import base64
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import zipfile

import release as r
import release_gate as gate
import sign_release as signing
from test_release import executable

SHA, OID, TEAM, TAG = "a"*40, "b"*40, "Z"*10, "v1.2.3"
JOB = "01234567-aaaa-bbbb-cccc-abcdef012345"
FAKE = base64.b64encode(b"fixture").decode()
INFO = f"""Identifier={signing.IDENTIFIER}
CodeDirectory v=20500 size=400 flags=0x10000(runtime) hashes=1+1
Authority=Developer ID Application: Example ({TEAM})
TeamIdentifier={TEAM}
Timestamp=Jan 1, 2026
""".encode()


class GateTests(unittest.TestCase):
    def setUp(self):
        def replace(target, name, **kwargs):
            p = patch.object(target, name, **kwargs)
            self.addCleanup(p.stop)
            return p.start()

        replace(r.subprocess, "Popen", side_effect=AssertionError("unexpected external process"))
        replace(r, "print", create=True)
        replace(signing, "print", create=True)
        self.tool = replace(signing, "tool", side_effect=self.apple)
        self.gh = replace(gate, "gh", side_effect=self.github)
        self.ref = replace(r, "check_source", return_value=OID)
        self.remote = replace(r, "git", return_value=f"{SHA}\trefs/heads/main\n{OID}\trefs/tags/{TAG}".encode())
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.temp = Path(tmp.name)
        self.env = dict(GITHUB_REPOSITORY=gate.REPO, GITHUB_REF="refs/heads/main",
                        GITHUB_REF_PROTECTED="true", GITHUB_EVENT_NAME="workflow_dispatch",
                        GITHUB_RUN_ATTEMPT="1", GITHUB_ACTIONS="true", COMMIT=SHA, GITHUB_SHA=SHA,
                        TAG=TAG, RUNNER_TEMP=tmp.name, GITHUB_OUTPUT=str(self.temp/"output"),
                        APPLE_TEAM_ID=TEAM,
                        DEVELOPER_ID_P12_PASSWORD="fixture", DEVELOPER_ID_SHA1="e"*40,
                        DEVELOPER_ID_P12_BASE64=FAKE, ASC_KEY_BASE64=FAKE,
                        ASC_ISSUER_ID=JOB, ASC_KEY_ID=TEAM, PUBLISH="true", CANDIDATE_RUN="123")
        self.info = INFO
        self.status = "Accepted"
        self.ticket = True
        self.tamper = False
        self.files = {name: (r.ROOT/name).read_bytes() for name in r.ASSETS}
        self.files.update({"smoke.sh": (r.ROOT/"scripts/archive-smoke.sh").read_bytes(),
                           "broker": executable(), "THIRD_PARTY_NOTICES": b"fixture"})
        self.files["SHA256SUMS"] = r.manifest(self.files)
        self.run = dict(id=123, workflow_id=88, path=gate.WORKFLOW, repository=dict(full_name=gate.REPO),
                        head_repository=dict(full_name=gate.REPO), head_sha=SHA, head_branch="main",
                        event="workflow_dispatch", status="completed", conclusion="success", run_attempt=2)
        self.drafts = []
        self.published = False

    def apple(self, *args, **kwargs):
        if args[0] == signing.SECURITY:
            return b""
        if args[0] == signing.CODESIGN:
            if "--sign" in args:
                self.assertIn("--timestamp", args)
                self.assertIn("runtime", args)
                self.signed = args[-1]
                self.signed.write_bytes(executable()+b"signed")
            if "--display" in args:
                return self.info
            if "--check-notarization" in args and not self.ticket:
                raise ValueError("unavailable")
            return b""
        self.assertEqual(args[:2], ("/usr/bin/xcrun", "notarytool"))
        if args[2] == "submit":
            self.assertIn("--wait", args)
            self.zip_hash = r.digest(args[3].read_bytes())
            with zipfile.ZipFile(args[3]) as archive:
                self.assertEqual(archive.namelist(), ["broker"])
                self.assertEqual(archive.read("broker"), executable()+b"signed")
            if self.tamper:
                self.signed.write_bytes(executable()+b"changed")
            return json.dumps(dict(id=JOB, status=self.status))
        self.assertEqual(args[2:4], ("log", JOB))
        return json.dumps(dict(jobId=JOB, sha256=getattr(self, "log_hash", self.zip_hash),
                               status="Accepted"))

    def github(self, *args):
        if args[0] == "release":
            self.assertEqual(args[1:3], ("create", TAG))
            self.assertIn("--draft", args)
            self.assertIn("--verify-tag", args)
            assets = [dict(name=p.name, state="uploaded", digest="sha256:"+r.digest(p.read_bytes()))
                      for p in args[-2:]]
            self.drafts.append(dict(id=44, draft=True, tag_name=TAG, assets=assets))
            if self.tamper:
                assets[0]["digest"] = "changed"
            return b""
        path = args[1].split(gate.REPO+"/")[1]
        if path == "actions/artifacts/99/zip":
            return self.zip
        if path == "releases/44":
            self.assertIn("draft=false", args)
            self.published = True
            return b"{}"
        return json.dumps({"actions/runs/123": self.run, "actions/workflows/release.yml":
                           dict(id=88, path=gate.WORKFLOW), "releases?per_page=100": [self.drafts],
                           "actions/runs/123/artifacts": dict(artifacts=[self.artifact])}[path])

    def unsigned(self):
        blob = r.compress(self.files)
        self.env["DIGEST"] = r.digest(blob)
        r.write_archive(self.temp/"unsigned", TAG, blob)

    def candidate(self):
        blob = r.compress(self.files)
        self.env["DIGEST"] = r.digest(blob)
        buf = io.BytesIO()
        with zipfile.ZipFile(buf, "w") as archive:
            name = r.archive_name(TAG)
            archive.writestr(name, blob)
            archive.writestr(name+".sha256", f"{r.digest(blob)}  {name}\n")
        self.zip = buf.getvalue()
        self.artifact = dict(name=f"candidate-{OID}-2", id=99, expired=False,
                             size_in_bytes=len(self.zip), digest="sha256:"+r.digest(self.zip))

    def test_signed_bytes(self):
        self.unsigned()
        signing.main("sign", self.env)
        out = self.temp/"candidate"
        sha = r.digest((out/r.archive_name(TAG)).read_bytes())
        self.assertNotEqual(sha, self.env["DIGEST"])
        self.assertEqual((self.temp/"output").read_text(), f"digest={sha}\n")
        files = signing.read_pair(out, TAG, sha)
        self.assertEqual(files["broker"], executable()+b"signed")
        self.assertEqual(files["SHA256SUMS"], r.manifest(files))
        rules = [c.args[c.args.index("-R")+1] for c in self.tool.call_args_list if "-R" in c.args]
        for part in ("anchor apple generic", "1.2.840.113635.100.6.1.13", "1.2.840.113635.100.6.2.6",
                     signing.IDENTIFIER, TEAM, " and notarized"):
            self.assertIn(part, rules[-1])
        self.assertFalse(self.signed.exists())

    def test_untrusted_signature(self):
        for part in (b"Identifier=", b"TeamIdentifier=", b"runtime", b"Timestamp=", b"Developer ID Application"):
            self.info = INFO.replace(part, b"wrong")
            with self.subTest(part=part), self.assertRaises(ValueError):
                signing.verify_signature("broker", TEAM, True)
        self.info = INFO+b"Signature=adhoc\n"
        with self.assertRaises(ValueError):
            signing.verify_signature("broker", TEAM, True)

    def test_keychain_removed_on_failed_import(self):
        self.unsigned()
        def fail(*args, **kwargs):
            if args[1] == "import":
                raise ValueError("import failed")
            return self.apple(*args, **kwargs)
        self.tool.side_effect = fail
        with self.assertRaises(ValueError):
            signing.main("sign", self.env)
        self.assertEqual(self.tool.call_args.args[1], "delete-keychain")
        self.assertFalse(self.tool.call_args.args[-1].parent.exists())
        self.assertFalse((self.temp/"candidate").exists())

    def test_no_candidate_on_error(self):
        self.unsigned()
        for change in (dict(status="Invalid"), dict(status="In Progress"), dict(ticket=False),
                       dict(tamper=True), dict(log_hash="0"*64)):
            with self.subTest(change=change), patch.dict(self.__dict__, change), self.assertRaises(ValueError):
                signing.main("sign", self.env)
            self.assertFalse((self.temp/"candidate").exists())
            self.assertTrue(any("delete-keychain" in c.args for c in self.tool.call_args_list))

    def test_missing_secret_or_changed_digest(self):
        self.unsigned()
        for key in ("DEVELOPER_ID_P12_PASSWORD", "ASC_KEY_BASE64", "APPLE_TEAM_ID", "DIGEST"):
            with self.assertRaises(ValueError):
                signing.main("sign", {**self.env, key: ""})
        self.tool.assert_not_called()

    def test_dispatch(self):
        for key in ("GITHUB_REF", "GITHUB_SHA", "GITHUB_REF_PROTECTED", "GITHUB_REPOSITORY", "GITHUB_EVENT_NAME"):
            with self.assertRaises(ValueError):
                gate.source({**self.env, key: "pull_request"})
        self.remote.return_value = b""
        with self.assertRaises(ValueError):
            gate.source(self.env)

    def test_invalid_source_run(self):
        self.candidate()
        for key, value in (("id", 1), ("workflow_id", 1), ("path", "other.yml"), ("run_attempt", 3),
                           ("event", "pull_request"), ("head_sha", OID), ("head_branch", "other"),
                           ("head_repository", dict(full_name="another")), ("conclusion", "failure")):
            with self.subTest(key=key), patch.dict(self.run, {key: value}), self.assertRaises(ValueError):
                gate.main("publish", self.env)
        self.assertFalse(self.drafts)

    def test_publish_only_verified_assets(self):
        self.candidate()
        gate.main("publish", self.env)
        self.assertTrue(self.published)
        self.assertTrue(all(c.args[0] == signing.CODESIGN and "--sign" not in c.args
                            for c in self.tool.call_args_list))

    def test_no_upload_without_ticket(self):
        self.candidate()
        self.ticket = False
        with self.assertRaises(ValueError):
            gate.main("publish", self.env)
        self.assertFalse(self.drafts)

    def test_expired_or_changed_artifact(self):
        self.candidate()
        for change in (dict(expired=True), dict(digest="wrong"), dict(name="unsigned")):
            with patch.dict(self.artifact, change), self.assertRaises(ValueError):
                gate.main("publish", self.env)
        with self.assertRaises(ValueError):
            gate.main("publish", {**self.env, "DIGEST": "0"*64})
        self.assertFalse(self.drafts)

    def test_never_replace_a_release(self):
        self.candidate()
        self.drafts.append(dict(tag_name=TAG, draft=False))
        with self.assertRaises(ValueError):
            gate.main("publish", self.env)
        self.assertEqual(len(self.drafts), 1)
        self.assertFalse(self.published)

    def test_ref_change_blocks_upload(self):
        self.candidate()
        self.ref.side_effect = [OID, SHA]
        with self.assertRaises(ValueError):
            gate.main("publish", self.env)
        self.assertFalse(self.drafts)

    def test_no_publish_if_asset_changed(self):
        self.candidate()
        self.tamper = True
        with self.assertRaises(ValueError):
            gate.main("publish", self.env)
        self.assertFalse(self.published)

    def test_workflow_boundaries(self):
        workflows = r.ROOT/".github/workflows"
        for name in ("archive.yml", "verify.yml"):
            text = (workflows/name).read_text()
            for value in ("secrets.", "contents: write", "macos-signing", "macos-publication"):
                self.assertNotIn(value, text)
        text = (workflows/"release.yml").read_text()
        self.assertIn("  workflow_dispatch:", text)
        self.assertNotIn("pull_request", text)
        self.assertNotIn("  push:", text)
        build, tail = text.split("\n  sign:\n")
        sign, publish = tail.split("\n  publish:\n")
        self.assertIn("environment: macos-signing", sign)
        self.assertIn("environment: macos-publication", publish)
        self.assertNotIn("contents: write", build+sign)
        self.assertIn("contents: write", publish)
        self.assertNotIn("secrets.", build+publish)
        self.assertNotIn("scripts/release.py verify", publish)
        self.assertIn("scripts/release.py verify", sign)


if __name__ == "__main__":
    unittest.main()

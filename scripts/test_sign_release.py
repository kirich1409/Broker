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
CERT = "E"*40
PAIR = f'  1) {CERT} "Developer ID Application: Example ({TEAM})"'.encode()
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
        self.log = replace(signing, "print", create=True)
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
                        DEVELOPER_ID_P12_BASE64=base64.b64encode(b"\x30fixture").decode(), ASC_KEY_BASE64=FAKE,
                        ASC_ISSUER_ID=JOB, ASC_KEY_ID=TEAM, PUBLISH="true", CANDIDATE_RUN="123")
        self.info = INFO
        self.search = ["/Users/Example A/login.keychain-db", "/Library/Keychains/System.keychain"]
        self.certs = f"SHA-1 hash: {CERT}\n".encode()
        self.all_pairs = b"Matching identities\n"+PAIR+b"\nValid identities only\n"+PAIR+b"\n"
        self.trusted = PAIR+b"\n     1 valid identities found\n"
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
            if args[1] == "list-keychains":
                self.assertEqual(args[2:4], ("-d", "user"))
                if len(args) > 4:
                    self.assertEqual(args[4], "-s")
                    self.search = list(args[5:])
                return "".join(f'    "{p}"\n' for p in self.search).encode()
            if args[1] == "create-keychain":
                self.search.append(str(args[-1]))
            if args[1] == "find-certificate":
                return self.certs
            if args[1] == "find-identity":
                return self.trusted if "-v" in args else self.all_pairs
            return b""
        if args[0] == signing.CODESIGN:
            if "--sign" in args:
                self.assertEqual(self.search[0], str(args[args.index("--keychain")+1]))
                if "--dryrun" in args:
                    self.assertIn("--timestamp=none", args)
                    self.assertNotIn("--timestamp", args)
                    self.assertEqual(args[-1].read_bytes(), Path("/usr/bin/true").read_bytes())
                    self.assertEqual(args[-1].parent.stat().st_mode & 0o777, 0o700)
                    if self.tamper:
                        args[-1].write_bytes(b"changed")
                    return b""
                self.assertIn("--timestamp", args)
                self.assertNotIn("--timestamp=none", args)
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
        self.env["CODESIGN_DRYRUN"] = "true"  # Never influences the real signing path.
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

    def test_diagnose_only_one_temporary_keychain(self):
        env = {k: v for k, v in self.env.items() if not k.startswith("ASC_")
               and k not in ("TAG", "RUNNER_TEMP", "GITHUB_OUTPUT")}
        original = self.search.copy()
        signing.main("diagnose", env)
        calls = [c.args for c in self.tool.call_args_list]
        self.assertTrue(all(c[0] == signing.SECURITY for c in calls))
        self.assertEqual(calls[0][1:], ("list-keychains", "-d", "user"))
        self.assertEqual(calls[2][4:], ("-s", str(calls[1][-1]), *original))
        self.assertEqual(calls[-3][4:], ("-s", *original))
        self.assertEqual(self.search, original)
        calls = [c for c in calls if c[1] != "list-keychains"]
        self.assertEqual([c[1] for c in calls], [
            "create-keychain", "unlock-keychain", "import", "find-certificate",
            "find-identity", "set-key-partition-list", "find-identity", "delete-keychain"])
        chain = calls[0][-1]
        self.assertTrue(all(chain in c for c in calls))
        self.assertEqual(calls[2][-2:], ("-T", signing.CODESIGN))
        self.assertEqual(calls[4][2:], ("-p", "codesigning", chain))
        self.assertEqual(calls[6][2:], ("-v", "-p", "codesigning", chain))
        self.assertFalse(chain.parent.exists())
        self.log.assert_called_once_with("Developer ID checks passed", flush=True)
        self.gh.assert_not_called()
        self.assertFalse(list(self.temp.iterdir()))

    def test_explicit_dry_run(self):
        self.search = []
        signing.main("diagnose", dict(self.env, CODESIGN_DRYRUN="false"))
        self.assertFalse(any(c.args[0] == signing.CODESIGN for c in self.tool.call_args_list))
        self.tool.reset_mock()
        for changed in (False, True):
            self.tamper = changed
            env = dict(self.env, CODESIGN_DRYRUN="true")
            if changed:
                with self.assertRaises(ValueError):
                    signing.main("diagnose", env)
                self.log.assert_called_with("FAILED dryrun_changed", flush=True)
            else:
                signing.main("diagnose", env)
                self.log.assert_called_with("Developer ID dry run passed", flush=True)
            calls = [c.args for c in self.tool.call_args_list if c.args[0] != signing.SECURITY]
            self.assertEqual(len(calls), 1)
            self.assertEqual(calls[0][0], signing.CODESIGN)
            self.assertIn("--dryrun", calls[0])
            self.assertFalse(calls[0][-1].parent.exists())
            self.assertEqual(self.search, [])
            self.tool.reset_mock()
        self.assertFalse(list(self.temp.iterdir()))

    def test_search_list_errors(self):
        for bad in (b'/unquoted\n', b' "/one" "/two"\n', b'"relative"\n', b'"/a\\b"\n',
                    b'"/bad\x00"\n', b'"/ok"\ninvalid\n', b'\xff'):
            self.tool.reset_mock()
            self.tool.side_effect = lambda *args: bad
            with self.assertRaises(ValueError):
                signing.main("diagnose", self.env)
            self.assertEqual(self.tool.call_count, 1)
            self.log.assert_called_with("FAILED search_list_read", flush=True)
        self.unsigned()
        for restore in (False, True):
            for silent in (False, True):
                self.search = []
                def fail(*args):
                    if args[1] == "list-keychains" and "-s" in args and (len(args) == 5) == restore:
                        if silent:
                            self.search = ["/unexpected"]
                            return b""
                        raise OSError("private")
                    return self.apple(*args)
                self.tool.side_effect = fail
                with self.assertRaises(ValueError):
                    signing.main("sign", self.env)
                label = "search_list_restore" if restore else "search_list_set"
                self.log.assert_called_with("FAILED "+label, flush=True)
                self.assertEqual(self.tool.call_args.args[1], "delete-keychain")
                self.assertFalse((self.temp/"candidate").exists())
                if restore:
                    self.assertTrue(hasattr(self, "signed"))
                    self.assertFalse(self.signed.exists())
                    self.assertFalse(hasattr(self, "zip_hash"))

    def test_codesign_failure_labels(self):
        self.unsigned()
        original = self.search.copy()
        for code, text in [("chain", b"unable to build chain to self-signed root\nerrSecInternalComponent"),
                           ("identity", b"The specified item could not be found in the keychain."),
                           ("identity", b"no identity found"), ("access", b"User interaction is not allowed"),
                           ("internal", b"errSecInternalComponent"), ("timestamp", b"timestamp service"),
                           ("timeout", None), ("other", b"unexpected failure")]:
            def fail(*args):
                if args[0] == signing.CODESIGN:
                    if text is None:
                        raise signing.subprocess.TimeoutExpired(args, 120)
                    raise signing.subprocess.CalledProcessError(1, args, stderr=text+b" private details")
                return self.apple(*args)
            self.tool.side_effect = fail
            for action in ("diagnose", "sign"):
                self.log.reset_mock()
                with self.subTest(action=action, code=code), self.assertRaises(ValueError):
                    signing.main(action, dict(self.env, CODESIGN_DRYRUN="true"))
                self.log.assert_called_with("FAILED codesign_"+code, flush=True)
                self.assertNotIn("private", str(self.log.call_args_list))
                self.assertEqual(self.search, original)
                self.assertEqual(self.tool.call_args.args[1], "delete-keychain")
                self.assertFalse((self.temp/"candidate").exists())

    def test_diagnose_rejects_bad_inputs_before_import(self):
        for key in ("GITHUB_REF", "GITHUB_SHA", "GITHUB_REF_PROTECTED", "GITHUB_REPOSITORY",
                    "GITHUB_EVENT_NAME", "GITHUB_ACTIONS"):
            with self.subTest(key=key), self.assertRaises(ValueError):
                signing.main("diagnose", {**self.env, key: "untrusted"})
        for change, code in [
                (dict(GITHUB_SHA="x", COMMIT="x"), None),
                (dict(CODESIGN_DRYRUN="yes"), "dryrun_option"),
                (dict(APPLE_TEAM_ID=""), "team_format"),
                (dict(DEVELOPER_ID_SHA1=""), "sha1_missing"),
                (dict(DEVELOPER_ID_SHA1="a"*39), "sha1_format"),
                (dict(DEVELOPER_ID_P12_PASSWORD=""), "password_missing"),
                (dict(DEVELOPER_ID_P12_BASE64=""), "p12_missing"),
                (dict(DEVELOPER_ID_P12_BASE64=FAKE+"\n"), "base64_whitespace"),
                (dict(DEVELOPER_ID_P12_BASE64=base64.b64encode(b"MII-encoded-text").decode()), "p12_not_sequence"),
                (dict(DEVELOPER_ID_P12_BASE64="bad-secret"), "base64_invalid")]:
            self.log.reset_mock()
            with self.subTest(code=code), self.assertRaises(ValueError):
                signing.main("diagnose", {**self.env, **change})
            if code:
                self.log.assert_called_once_with("FAILED "+code, flush=True)
        self.tool.assert_not_called()

    def test_identity_failures_are_distinct_and_shared(self):
        self.unsigned()
        other = PAIR.replace(CERT.encode(), b"A"*40)
        invalid = PAIR+b" (CSSMERR_TP_NOT_TRUSTED)\n"
        for change, code in [
                (dict(certs=b"SHA-1 hash: "+b"A"*40), "certificate_sha1_mismatch"),
                (dict(all_pairs=other), "key_pair_missing"),
                (dict(all_pairs=PAIR.replace(b"Application:", b"Installer:")), "not_developer_id_application"),
                (dict(all_pairs=PAIR.replace(TEAM.encode(), b"A"*10)+b"\n"+other), "team_mismatch"),
                (dict(all_pairs=invalid, trusted=other), "identity_not_trusted"),
                (dict(trusted=invalid), "identity_not_trusted")]:
            for action in ("diagnose", "sign"):
                self.tool.reset_mock()
                self.log.reset_mock()
                with self.subTest(code=code, action=action), patch.dict(self.__dict__, change), self.assertRaises(ValueError):
                    signing.main(action, self.env)
                self.log.assert_called_with("FAILED "+code, flush=True)
                self.assertEqual(self.tool.call_args.args[1], "delete-keychain")
                self.assertTrue(all(c.args[0] == signing.SECURITY for c in self.tool.call_args_list))

    def test_private_tool_failure_and_cleanup(self):
        original = self.search.copy()
        for operation, code in [("create-keychain", "keychain_create"),
                                ("unlock-keychain", "keychain_unlock"),
                                ("import", "p12_import_password_or_format"),
                                ("set-key-partition-list", "key_partition_access"),
                                ("delete-keychain", "keychain_delete")]:
            self.search = original.copy()
            def fail(*args, **kwargs):
                if args[1] == "create-keychain":
                    args[-1].touch()
                cleanup = args[1] == "delete-keychain" or args[1:] == ("list-keychains", "-d", "user", "-s", *original)
                if args[1] == operation or operation == "import" and cleanup:
                    raise signing.subprocess.CalledProcessError(1, args, stderr=b"private diagnostics")
                return self.apple(*args, **kwargs)
            self.log.reset_mock()
            self.tool.side_effect = fail
            with self.subTest(operation=operation), self.assertRaises(ValueError) as err:
                signing.main("diagnose", self.env)
            expected = ["FAILED "+code]
            if operation == "import":
                expected += ["FAILED search_list_restore", "FAILED keychain_delete"]
            self.assertEqual([c.args for c in self.log.call_args_list], [(label,) for label in expected])
            self.assertNotIn("private", str(err.exception))
            self.assertEqual(self.tool.call_args.args[1], "delete-keychain")
            self.assertFalse(self.tool.call_args.args[-1].parent.exists())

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

    def test_diagnostics_boundary(self):
        workflows = r.ROOT/".github/workflows"
        text = (workflows/"signing-diagnostics.yml").read_text()
        for forbidden in ("pull_request", "push:", "write", "macos-publication", "artifact",
                          "ASC_", "ENABLE_MACOS", "github.token", "release_gate"):
            self.assertNotIn(forbidden, text)
        before, step = text.split("- name: Check Developer ID")
        self.assertIn("run-name: ${{ inputs.dry_run && 'Developer ID check with codesign --dryrun "
                      "(uses private key)' || 'Developer ID check without codesign' }}", before.splitlines())
        self.assertIn("dry_run:", before)
        self.assertIn("type: boolean\n        default: false", before)
        self.assertIn("CODESIGN_DRYRUN: ${{ inputs.dry_run }}", step)
        for guard in ("workflow_dispatch:", "environment: macos-signing", "contents: read",
                      "github.repository == 'kirich1409/Broker'", "github.ref == 'refs/heads/main'",
                      "github.ref_protected && github.sha == inputs.sha", "persist-credentials: false",
                      "ref: ${{ github.sha }}", "git ls-remote --exit-code"):
            self.assertIn(guard, before)
        self.assertNotIn("secrets.", before)
        self.assertNotIn("vars.", before)
        self.assertEqual(step.count("secrets."), 2)
        self.assertEqual(step.count("vars."), 2)
        for key in ("DEVELOPER_ID_P12_BASE64", "DEVELOPER_ID_P12_PASSWORD"):
            self.assertIn(key+": ${{ secrets."+key+" }}", step)
        for key in ("APPLE_TEAM_ID", "DEVELOPER_ID_SHA1"):
            self.assertIn(key+": ${{ vars."+key+" }}", step)
        self.assertTrue(step.endswith("run: /usr/bin/python3 -I -B scripts/sign_release.py diagnose\n"))


if __name__ == "__main__":
    unittest.main()

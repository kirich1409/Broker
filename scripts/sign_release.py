"""Private signing step and independent verification. Never invoke the payload."""
from __future__ import annotations

import base64
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
import zipfile

# The workflow runs /usr/bin/python3 -I -B. Import only the reviewed checkout.
sys.path.insert(0, str(Path(__file__).resolve().parent))
import release as r
from release import require

IDENTIFIER = "io.github.kirich1409.broker"
TEAM = r"[A-Z0-9]{10}"
UUID = r"[a-fA-F0-9]{8}(?:-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}"
CODESIGN = "/usr/bin/codesign"
SECURITY = "/usr/bin/security"


def tool(*args, timeout=120):
    # No inherited workflow tokens or secrets. Never print argv or diagnostics.
    result = subprocess.run(args, check=True, timeout=timeout, capture_output=True,
                            stdin=subprocess.DEVNULL,
                            env=dict(HOME=os.environ["HOME"], PATH="/usr/bin:/bin", LC_ALL="C"))
    return result.stderr if "--display" in args else result.stdout


def verify_signature(binary, team, online):
    require(re.fullmatch(TEAM, team), "invalid Team ID")
    rule = (f'=identifier "{IDENTIFIER}" and anchor apple generic '
            'and certificate 1[field.1.2.840.113635.100.6.2.6] exists '
            'and certificate leaf[field.1.2.840.113635.100.6.1.13] exists '
            f'and certificate leaf[subject.OU] = "{team}"')
    if online:
        tool(CODESIGN, "--verify", "--strict", "--check-notarization", binary)
        rule += " and notarized"
    tool(CODESIGN, "--verify", "--strict", "-R", rule, binary)
    info = tool(CODESIGN, "--display", "--verbose=4", binary).decode().splitlines()
    require(f"Identifier={IDENTIFIER}" in info and f"TeamIdentifier={team}" in info
            and any(s.startswith("Authority=Developer ID Application: ") for s in info)
            and any(re.match(r"Timestamp=.*[0-9]", s) for s in info)
            and any(re.match(r"CodeDirectory .* flags=0x10000\(runtime\) ", s) for s in info)
            and not any("adhoc" in s.lower() for s in info), "unexpected signature")


def check(ok, code):
    # Only literal labels may cross the diagnostics boundary.
    if not ok:
        print("FAILED "+code, flush=True)
        raise ValueError("check failed")


@contextmanager
def stage(code):
    try:
        yield
    except Exception:
        print("FAILED "+code, flush=True)
        raise ValueError("step failed") from None


def identities(chain, fingerprint, valid=False):
    # Without -v security can list the same identity twice and append a
    # parenthesized trust error to a matching (but invalid) identity.
    with stage("identity_query"):
        flags = ("-v",) if valid else ()
        data = tool(SECURITY, "find-identity", *flags, "-p", "codesigning", chain)
        rows = re.findall(r'^[ \t]*\d+\)[ \t]+([a-fA-F0-9]{40})[ \t]+"([^\r\n]+)"'
                          r'(?:[ \t]+\(([^)\r\n]+)\))?[ \t]*$', data.decode(), re.M)
        return {name for sha, name, error in rows if sha.upper() == fingerprint
                and not (valid and error)}


def search_list():
    raw = tool(SECURITY, "list-keychains", "-d", "user").decode()
    paths = []
    for line in raw.splitlines():
        match = re.fullmatch(r'[ \t]*"(/[^"\\\x00-\x1f\x7f]+)"[ \t]*', line)
        require(match, "ambiguous keychain list")
        paths.append(match[1])
    return paths


def set_search_list(paths):
    tool(SECURITY, "list-keychains", "-d", "user", "-s", *paths)
    require(search_list() == paths, "keychain list changed")


@contextmanager
def identity(team, env):
    encoded = env.get("DEVELOPER_ID_P12_BASE64", "")
    password = env.get("DEVELOPER_ID_P12_PASSWORD")
    fingerprint = env.get("DEVELOPER_ID_SHA1", "")
    check(fingerprint, "sha1_missing")
    check(re.fullmatch("[0-9A-Fa-f]{40}", fingerprint), "sha1_format")
    fingerprint = fingerprint.upper()
    check(password, "password_missing")
    check(encoded, "p12_missing")
    check(not any(c.isspace() for c in encoded), "base64_whitespace")
    with stage("base64_invalid"):
        payload = base64.b64decode(encoded, validate=True)
        require(base64.b64encode(payload).decode() == encoded, "noncanonical base64")
    # A PFX starts with an ASN.1 SEQUENCE. Leave parsing to security import.
    check(payload.startswith(b"\x30"), "p12_not_sequence")
    with tempfile.TemporaryDirectory(dir="/private/tmp") as tmp:
        p12, chain = Path(tmp)/"certificate.p12", Path(tmp)/"build.keychain-db"
        p12.write_bytes(payload)
        unlock = secrets.token_hex(32)
        # create-keychain itself can modify the user search list.
        with stage("search_list_read"):
            original = search_list()
        created = False
        completed = False
        try:
            with stage("keychain_create"):
                tool(SECURITY, "create-keychain", "-p", unlock, chain)
                created = True
            with stage("search_list_set"):
                set_search_list([str(chain)] + [p for p in original if p != str(chain)])
            with stage("keychain_unlock"):
                tool(SECURITY, "unlock-keychain", "-p", unlock, chain)
            with stage("p12_import_password_or_format"):
                tool(SECURITY, "import", p12, "-k", chain, "-P", password, "-T", CODESIGN)
            with stage("certificate_query"):
                certs = tool(SECURITY, "find-certificate", "-a", "-Z", chain)
                hashes = re.findall(rb"^[ \t]*SHA-1 hash:[ \t]*([A-F0-9]{40})[ \t]*$",
                                    certs, re.M | re.I)
            check(fingerprint.encode() in (h.upper() for h in hashes), "certificate_sha1_mismatch")
            names = identities(chain, fingerprint)
            check(names, "key_pair_missing")
            developer = {name for name in names if name.startswith("Developer ID Application: ")}
            check(developer, "not_developer_id_application")
            matches = {name for name in developer if name.endswith(f" ({team})")}
            check(matches, "team_mismatch")
            with stage("key_partition_access"):
                tool(SECURITY, "set-key-partition-list", "-S", "apple-tool:,apple:,codesign:",
                     "-s", "-k", unlock, chain)
            check(matches & identities(chain, fingerprint, valid=True), "identity_not_trusted")
            yield chain, fingerprint
            completed = True
        finally:
            cleanup_failed = False
            try:
                set_search_list(original)
            except Exception:
                print("FAILED search_list_restore", flush=True)
                cleanup_failed = True
            if created or chain.exists():
                try:
                    tool(SECURITY, "delete-keychain", chain)
                except Exception:
                    print("FAILED keychain_delete", flush=True)
                    cleanup_failed = True
            if cleanup_failed and completed:
                raise ValueError("cleanup failed")


def codesign_error(error):
    if isinstance(error, subprocess.TimeoutExpired):
        return "codesign_timeout"
    if isinstance(error, subprocess.CalledProcessError):
        message = (error.stderr or b"").lower()
        for code, patterns in (
            ("codesign_chain", (b"build chain", b"certificate chain", b"not trusted",
                                b"errsecnottrusted", b"cssmerr_tp_")),
            ("codesign_identity", (b"no identity", b"identity not found", b"no matching identity",
                                   b"specified item could not be found in the keychain",
                                   b"ambiguous", b"errsecitemnotfound")),
            ("codesign_access", (b"user interaction", b"errsecinteraction", b"errsecauthfailed",
                                 b"authorization denied", b"permission denied", b"operation not permitted")),
            ("codesign_timestamp", (b"timestamp", b"time stamp")),
            ("codesign_internal", (b"errsecinternalcomponent",)),
        ):
            if any(pattern in message for pattern in patterns):
                return code
    return "codesign_other"


def codesign(binary, chain, fingerprint, *, dry_run=False):
    flags = ("--dryrun", "--timestamp=none") if dry_run else ("--timestamp",)
    try:
        tool(CODESIGN, "--force", "--keychain", chain, "--sign", fingerprint,
             *flags, "--options", "runtime", "--identifier", IDENTIFIER, binary)
    except Exception as error:
        print("FAILED "+codesign_error(error), flush=True)
        raise ValueError("codesign failed") from None


def probe(chain, fingerprint):
    print("Checking Developer ID key with codesign --dryrun", flush=True)
    with tempfile.TemporaryDirectory(dir="/private/tmp") as tmp:
        binary = Path(tmp)/"true"
        with stage("dryrun_copy"):
            original = Path("/usr/bin/true").read_bytes()
            binary.write_bytes(original)
            binary.chmod(0o700)
        codesign(binary, chain, fingerprint, dry_run=True)
        with stage("dryrun_changed"):
            require(binary.read_bytes() == original, "dry run modified binary")


def sign(binary, team, env):
    with identity(team, env) as (chain, fingerprint):
        codesign(binary, chain, fingerprint)
    with stage("signature_verification"):
        verify_signature(binary, team, online=False)


def notarize(signed, env):
    key_id, issuer = env["ASC_KEY_ID"], env["ASC_ISSUER_ID"]
    require(re.fullmatch(TEAM, key_id) and re.fullmatch(UUID, issuer), "invalid API identity")
    with tempfile.TemporaryDirectory(dir="/private/tmp") as tmp:
        key, package = Path(tmp)/"AuthKey.p8", Path(tmp)/"broker.zip"
        key.write_bytes(base64.b64decode(env["ASC_KEY_BASE64"], validate=True))
        auth = ("--key", key, "--key-id", key_id, "--issuer", issuer)
        with zipfile.ZipFile(package, "x") as archive:
            item = zipfile.ZipInfo("broker")
            item.external_attr = 0o100755 << 16
            archive.writestr(item, signed)
        checksum = r.digest(package.read_bytes())
        cmd = ("/usr/bin/xcrun", "notarytool")
        response = json.loads(tool(*cmd, "submit", package, "--wait", "--output-format", "json",
                                   *auth, timeout=1200))
        require(response["status"] == "Accepted" and re.fullmatch(UUID, response["id"]),
                "notarization not accepted")
        log = json.loads(tool(*cmd, "log", response["id"], *auth))
        require(log["jobId"] == response["id"] and log["status"] == "Accepted"
                and log["sha256"] == checksum, "notarization does not match submitted ZIP")


def seal(files, team, env):
    with tempfile.TemporaryDirectory(dir="/private/tmp") as tmp:
        binary = Path(tmp)/"broker"
        binary.write_bytes(files["broker"])
        binary.chmod(0o755)
        print("Checking Developer ID signature", flush=True)
        sign(binary, team, env)
        signed = binary.read_bytes()
        print("Checking notarization submission", flush=True)
        notarize(signed, env)
        print("Checking online ticket", flush=True)
        verify_signature(binary, team, online=True)
        require(binary.read_bytes() == signed, "binary changed during notarization")
    files = {**files, "broker": signed}
    files["SHA256SUMS"] = r.manifest(files)
    blob = r.compress(files)
    require(r.unpack(blob, r.digest(blob)) == files, "repacked bytes changed")
    return blob


def read_pair(directory, tag, digest):
    name = r.archive_name(tag)
    files = sorted(directory.iterdir())
    require([p.name for p in files] == [name, name+".sha256"]
            and all(p.is_file() and not p.is_symlink() and p.stat().st_size <= r.MAX_BYTES
                    for p in files), "unexpected artifact")
    require(files[1].read_bytes() == f"{digest}  {name}\n".encode(), "unexpected sidecar")
    return r.checked_files(files[0].read_bytes(), digest)


def main(action, env):
    os.umask(0o077)
    require(env["GITHUB_ACTIONS"] == "true" and env["GITHUB_EVENT_NAME"] == "workflow_dispatch"
            and env["GITHUB_REF"] == "refs/heads/main" and env["GITHUB_REF_PROTECTED"] == "true"
            and env["GITHUB_SHA"] == env["COMMIT"] and env["GITHUB_REPOSITORY"] == "kirich1409/Broker",
            "unprotected source")
    team = env.get("APPLE_TEAM_ID", "")
    check(re.fullmatch(TEAM, team), "team_format")
    if action == "diagnose":
        r.version(env["COMMIT"], None)
        dry_run = env.get("CODESIGN_DRYRUN", "false")
        check(dry_run in ("true", "false"), "dryrun_option")
        with identity(team, env) as (chain, fingerprint):
            if dry_run == "true":
                probe(chain, fingerprint)
        print("Developer ID dry run passed" if dry_run == "true" else "Developer ID checks passed", flush=True)
        return
    tag = r.version(env["COMMIT"], env["TAG"])
    temp = Path(env["RUNNER_TEMP"])
    if action == "sign":
        check(all(env.get(k) for k in ("ASC_ISSUER_ID", "ASC_KEY_ID", "ASC_KEY_BASE64")),
              "notary_credentials_missing")
        files = read_pair(temp/"unsigned", tag, env["DIGEST"])
        blob = seal(files, team, env)
        r.write_archive(temp/"candidate", tag, blob)
        with Path(env["GITHUB_OUTPUT"]).open("a") as out:
            out.write(f"digest={r.digest(blob)}\n")
    else:
        require(action == "verify", "invalid action")
        files = read_pair(temp/"candidate", tag, env["DIGEST"])
        with tempfile.TemporaryDirectory(dir="/private/tmp") as tmp:
            binary = Path(tmp)/"broker"
            binary.write_bytes(files["broker"])
            binary.chmod(0o755)
            verify_signature(binary, team, online=True)


if __name__ == "__main__":
    try:
        main(sys.argv[1], os.environ)
    except Exception:
        if sys.argv[1:2] == ["diagnose"]:
            sys.exit("Developer ID diagnostics failed.")
        sys.exit("Signing or notarization check failed. No release authorized.")

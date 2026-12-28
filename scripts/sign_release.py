"""Private signing step and independent verification. Never invoke the payload."""
from __future__ import annotations

import base64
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


def sign(binary, team, env):
    fingerprint = env["DEVELOPER_ID_SHA1"]
    password = env["DEVELOPER_ID_P12_PASSWORD"]
    require(password and re.fullmatch("[0-9A-Fa-f]{40}", fingerprint), "invalid signing inputs")
    with tempfile.TemporaryDirectory(dir="/private/tmp") as tmp:
        p12, chain = Path(tmp)/"certificate.p12", Path(tmp)/"build.keychain-db"
        p12.write_bytes(base64.b64decode(env["DEVELOPER_ID_P12_BASE64"], validate=True))
        unlock = secrets.token_hex(32)
        tool(SECURITY, "create-keychain", "-p", unlock, chain)
        try:
            tool(SECURITY, "unlock-keychain", "-p", unlock, chain)
            tool(SECURITY, "import", p12, "-k", chain, "-P", password, "-T", CODESIGN)
            tool(SECURITY, "set-key-partition-list", "-S", "apple-tool:,apple:,codesign:",
                 "-s", "-k", unlock, chain)
            tool(CODESIGN, "--force", "--keychain", chain, "--sign", fingerprint,
                 "--timestamp", "--options", "runtime", "--identifier", IDENTIFIER, binary)
        finally:
            tool(SECURITY, "delete-keychain", chain)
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
    tag = r.version(env["COMMIT"], env["TAG"])
    team, temp = env["APPLE_TEAM_ID"], Path(env["RUNNER_TEMP"])
    require(re.fullmatch(TEAM, team), "invalid Team ID")
    if action == "sign":
        require(all(env[k] for k in ("ASC_ISSUER_ID", "ASC_KEY_ID", "ASC_KEY_BASE64",
                                     "DEVELOPER_ID_P12_BASE64", "DEVELOPER_ID_P12_PASSWORD",
                                     "DEVELOPER_ID_SHA1")), "missing credentials")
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
        sys.exit("Signing or notarization check failed. No release authorized.")

"""Only workflow_dispatch on current protected main, never PR artifacts."""
from __future__ import annotations

import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import zipfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
import release as r
from release import require
import sign_release as signing

REPO = "kirich1409/Broker"
WORKFLOW = ".github/workflows/release.yml"
SHA256 = r"[a-f0-9]{64}"


def gh(*args):
    return subprocess.check_output(["gh", *args], stderr=subprocess.DEVNULL, timeout=120)


def api(path, *args):
    return json.loads(gh("api", "repos/"+REPO+"/"+path, *args))


def source(env):
    sha, tag = env["COMMIT"], env["TAG"]
    require(env["GITHUB_REPOSITORY"] == REPO and env["GITHUB_REF"] == "refs/heads/main"
            and env["GITHUB_REF_PROTECTED"] == "true" and env["GITHUB_SHA"] == sha
            and env["GITHUB_EVENT_NAME"] == "workflow_dispatch"
            and re.fullmatch("[1-9][0-9]*", env["GITHUB_RUN_ATTEMPT"]), "invalid dispatch")
    oid = r.check_source(r.ROOT, sha, tag)
    ref = "refs/tags/"+tag
    remote = r.git(r.ROOT, "ls-remote", "--refs", "https://github.com/"+REPO+".git",
                   "refs/heads/main", ref).decode().splitlines()
    require(sorted(remote) == sorted([sha+"\trefs/heads/main", oid+"\t"+ref]), "remote refs changed")
    if env.get("EXPECTED_OID"):
        require(oid == env["EXPECTED_OID"], "tag object changed")
    return oid


def download(run_id, name, tag, dest):
    # Both jobs use immutable artifact IDs. Never extract paths from a ZIP.
    rows = api(f"actions/runs/{run_id}/artifacts")["artifacts"]
    artifact, = [a for a in rows if a["name"] == name]
    require(artifact["expired"] is False and type(artifact["id"]) is int
            and 0 < artifact["size_in_bytes"] <= r.MAX_BYTES, "invalid artifact")
    blob = gh("api", f"repos/{REPO}/actions/artifacts/{artifact['id']}/zip")
    require("sha256:"+r.digest(blob) == artifact["digest"], "wrong artifact digest")
    filename = r.archive_name(tag)
    dest.mkdir(mode=0o700)
    with zipfile.ZipFile(io.BytesIO(blob)) as archive:
        require(sorted(archive.namelist()) == [filename, filename+".sha256"], "unexpected ZIP members")
        for member in archive.infolist():
            require(0 < member.file_size <= r.MAX_BYTES, "invalid ZIP member")
            (dest/member.filename).write_bytes(archive.read(member))


def check_run(run_id, sha):
    require(re.fullmatch("[1-9][0-9]{0,19}", run_id), "invalid run ID")
    run = api("actions/runs/"+run_id)
    workflow = api("actions/workflows/release.yml")
    require(run["id"] == int(run_id) and run["workflow_id"] == workflow["id"]
            and run["path"] == workflow["path"] == WORKFLOW
            and run["repository"]["full_name"] == run["head_repository"]["full_name"] == REPO
            and run["event"] == "workflow_dispatch" and run["head_branch"] == "main"
            and run["head_sha"] == sha and type(run["run_attempt"]) is int and run["run_attempt"] > 0
            and run["status"] == "completed" and run["conclusion"] == "success",
            "candidate was not built by an approved run")
    return run["run_attempt"]


def existing(tag):
    pages = api("releases?per_page=100", "--paginate", "--slurp")
    require(isinstance(pages, list) and pages and all(isinstance(p, list) for p in pages),
            "unconfirmed release inventory")
    return [release for page in pages for release in page if release["tag_name"] == tag]


def publish(env, oid):
    sha, tag, expected = env["COMMIT"], env["TAG"], env["DIGEST"]
    require(env["PUBLISH"] == "true" and re.fullmatch(SHA256, expected), "missing approval")
    run_id = env["CANDIDATE_RUN"]
    attempt = check_run(run_id, sha)
    dest = Path(env["RUNNER_TEMP"])/"candidate"
    download(run_id, f"candidate-{oid}-{attempt}", tag, dest)
    signing.main("verify", env)  # No payload execution under a write token.
    require(not existing(tag), "release already exists")
    name = r.archive_name(tag)
    sums = {name: "sha256:"+expected,
            name+".sha256": "sha256:"+r.digest(f"{expected}  {name}\n".encode())}
    upload = [dest/filename for filename in sums]
    require({p.name: "sha256:"+r.digest(p.read_bytes()) for p in upload} == sums, "candidate changed")
    require(source(env) == oid, "tag moved")
    gh("release", "create", tag, "--repo", REPO, "--verify-tag", "--draft",
       "--title", tag, "--notes", f"Commit {sha}\n\nSHA-256 {expected}", *upload)
    draft, = existing(tag)
    assets = draft["assets"]
    require(draft["draft"] is True and type(draft["id"]) is int and len(assets) == 2
            and all(a["state"] == "uploaded" for a in assets)
            and {a["name"]: a["digest"] for a in assets} == sums, "uploaded assets mismatch")
    require(check_run(run_id, sha) == attempt, "candidate run replaced")
    require(source(env) == oid, "tag moved")
    api(f"releases/{draft['id']}", "--method", "PATCH", "-F", "draft=false", "-f", "make_latest=false")


def main(action, env):
    oid = source(env)
    if action == "source":
        print(oid)
    elif action == "download":
        attempt = env["BUILD_ATTEMPT"]
        require(0 < int(attempt) <= int(env["GITHUB_RUN_ATTEMPT"]), "invalid build attempt")
        download(env["GITHUB_RUN_ID"], f"unsigned-{oid}-{attempt}", env["TAG"],
                 Path(env["RUNNER_TEMP"])/"unsigned")
    elif action == "publish":
        publish(env, oid)
    else:
        raise ValueError("invalid action")


if __name__ == "__main__":
    try:
        main(sys.argv[1], os.environ)
    except Exception:
        sys.exit("Release checks failed. Check refs, run, artifact, credentials and any remaining draft.")

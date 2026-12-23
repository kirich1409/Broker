"""Opt-in live Codex CLI test. Uses the user's login and model quota."""
import base64
import json
import os
from pathlib import Path
import sqlite3
import subprocess as sp
import tempfile
import time
import uuid

base = Path(__file__).resolve().parents[1]
binary = base / "broker"


def check(ok, message):
    if not ok:
        raise RuntimeError(message)


def cli(action, key, *args):
    return json.loads(sp.check_output([binary, action, key, "--state-dir", state,
                                      "--json", *args], timeout=10))


def agent_test():
    for _ in range(250):
        if (state / "broker.sock").exists():
            break
        time.sleep(.02)
    blocker = cli("submit", "build", "--root", tmp, "--", "/bin/sleep", "180")["job-id"]
    payload = uuid.uuid4().hex
    (work / "input.txt").write_text(payload)
    (work / "Makefile").write_text("build:\n\t@cp input.txt result.txt\n\t@echo built\n")
    (work / "AGENTS.md").write_text((base / "skills/resource-broker/SKILL.md").read_text())
    server = "mcp_servers.resource_broker"
    prompt = f"""Test the resource_broker MCP integration in {work}.
Use only resource_broker MCP tools, no shell or file editing. Check capabilities.
Submit the build with request-id agent-1, task-id demo, root {work}, cwd .,
argv ["/usr/bin/make","build"], required artifact result.txt. Retry the identical
submission once with the same request-id and verify the same job-id.
The test harness will free the slot. Use wait or status to verify succeeded, read stdout with logs,
then use artifact to export the file to {work}/export.txt.
Reply with the job-id and artifact-id only. If blocked report the error."""
    args = ["codex", "exec", "--ephemeral", "--ignore-user-config", "--skip-git-repo-check",
            "--approve-for-me", "--json", "-C", work,
            "-c", server + ".command=" + json.dumps(str(binary), ensure_ascii=False),
            "-c", server + '.args=' + json.dumps(["mcp", "--state-dir", str(state)]),
            "-c", server + ".required=true", prompt]
    with (tmp / "events").open("w+") as events, (tmp / "diagnostic").open("w+") as diag:
        agent = sp.Popen(args, cwd=work, stdin=sp.DEVNULL, stdout=events, stderr=diag)
        queued = False
        try:
            with sqlite3.connect((state / "broker.sqlite").as_uri()+"?mode=ro", uri=True) as db:
                for _ in range(1500):
                    if agent.poll() is not None:
                        break
                    if not queued and db.execute("SELECT state,reason FROM jobs WHERE request_id='agent-1'").fetchone() == ("queued", "pool_full"):
                        queued = True
                        print("Agent queued behind a CLI job. Releasing slot.", flush=True)
                        cli("cancel", blocker)
                    time.sleep(.1)
                else:
                    raise TimeoutError("Codex took over 150 seconds")
                rows = db.execute("SELECT job_id,state,task_id,tool FROM jobs WHERE job_id!=?", (blocker,)).fetchall()
                artifacts = db.execute("SELECT artifact_id FROM artifacts").fetchall()
        finally:
            if agent.poll() is None:
                agent.terminate()
                agent.wait(timeout=10)
        events.seek(0)
        log = [json.loads(line) for line in events if line.startswith("{")]
        items = [e["item"] for e in log if e.get("type") == "item.completed"]
        calls = [i for i in items if i["type"] == "mcp_tool_call"
                 and i["server"] == "resource_broker" and i.get("status") == "completed"]
        tools = [i["tool"] for i in calls]
        print("Codex tools:", tools)
        if not queued or agent.returncode:
            diag.seek(0)
            print(diag.read()[-500:])
            print([e.get("message","")[:300] for e in log if e.get("type")=="error"][-2:])
            print([i.get("text","")[:400] for i in items if i["type"]=="agent_message"][-1:])
        check(queued and agent.returncode == 0, "agent did not complete queued build")
        check(len(rows)==1 and rows[0][1:]==("succeeded","demo","make"), "unexpected jobs")
        check(len(artifacts)==1 and (work/"export.txt").read_text()==payload, "artifact mismatch")
        check(tools.count("submit")==2 and {"capabilities","logs","artifact"}<=set(tools), "missing MCP calls")
        results = [(i["tool"], i["result"]["structured_content"]) for i in calls]
        first, retry = [r for tool, r in results if tool == "submit"]
        check(first["job-id"] == retry["job-id"] == rows[0][0] and not first["replayed"]
              and retry["replayed"] and first["reason"] == "pool_full", "incorrect replay")
        check(any(tool in ("wait", "status") and r["state"] == "succeeded"
                  and r["job-id"] == rows[0][0] for tool, r in results), "missing result check")
        check(any(tool == "logs" and base64.b64decode(r["data-base64"]) == b"built\n"
                  for tool, r in results), "incorrect build output")
        check(not any(i["type"]=="command_execution" for i in items), "unexpected shell usage")
        final = [i["text"] for i in items if i["type"]=="agent_message"][-1]
        check(rows[0][0] in final and artifacts[0][0] in final, "agent reported incorrect IDs")
        print("OK: two MCP submissions, one job, verified artifact and IDs")


with tempfile.TemporaryDirectory(dir="/tmp", prefix="rb-agent-") as directory:
    tmp = Path(directory).resolve()
    work, state = tmp/"project", tmp/"state"
    work.mkdir()
    broker = sp.Popen([binary, "serve", "--state-dir", state], cwd=work,
                      env={k:os.environ[k] for k in ("PATH","HOME","TMPDIR") if k in os.environ})
    try:
        agent_test()
    finally:
        broker.terminate()
        broker.wait(timeout=15)

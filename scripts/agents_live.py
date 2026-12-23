"""Opt-in live experiment with four independent Codex sessions, using model quota."""
import argparse
import json
import os
import re
import shlex
import sys
from pathlib import Path
import shutil
import sqlite3
import subprocess as sp
import tempfile
import time

base = Path(__file__).resolve().parents[1]
binary = base / "broker"
skill = base / "skills/resource-broker/SKILL.md"
tasks = {
    "csv": ("Экранируй одно поле CSV по RFC 4180. Кавычки удваивай, оборачивай поле только при запятой, кавычке, CR или LF.",
            [('a,b','"a,b"'),('abc','abc')], [('a"b','"a""b"'),('а\nб','"а\nб"'),('',''),('a\rb','"a\rb"')]),
    "slug": ("Сделай генератор slug. Оставь Unicode-буквы и цифры, приведи к нижнему регистру без зависимости от локали, группы остальных символов замени одним дефисом, обрежь крайние дефисы.",
             [('Foo bar','foo-bar'),('!!!','')], [(' --ПрИвет__42...','привет-42'),('a😺B','a-b'),('',''),('東京','東京')]),
    "duration": ("Преобразуй строку с целым числом секунд от 0 до 2147483647 в ЧЧ:ММ:СС. Часы минимум из двух цифр, без сброса после суток.",
                 [('65','00:01:05'),('3600','01:00:00')], [('0','00:00:00'),('86400','24:00:00'),('360001','100:00:01'),('2147483647','596523:14:07')]),
    "mask": ("Маскируй номер карты в строке. Оставь открытыми последние четыре ASCII-цифры, более ранние замени звёздочками, сохрани остальные символы. Если цифр меньше пяти, оставь как есть.",
             [('1234 5678','**** 5678'),('123','123')], [('1-2-3-45','*-2-3-45'),('abc','abc'),('123456789','*****6789'),('1234','1234')])
}


def checks(name, pairs):
    lines = [f'public class {name} {{ public static void main(String[] args) {{']
    for i, (src, expected) in enumerate(pairs):
        lines.append('if (!%s.equals(Formatter.format(%s))) throw new AssertionError("case %s");'
                     % (json.dumps(expected, ensure_ascii=False), json.dumps(src, ensure_ascii=False), i))
    return "\n".join(lines + ["}}"])


def prepare(work, name, pairs):
    for sub in ("src/main/java", "src/test/java", ".agents/skills/resource-broker"):
        (work/sub).mkdir(parents=True)
    shutil.copyfile(skill, work/".agents/skills/resource-broker/SKILL.md")
    (work/"settings.gradle").write_text(f"rootProject.name = '{name}'\n")
    (work/"build.gradle").write_text("""plugins { id 'java' }
file('invocations').append(System.currentTimeMillis().toString() + ' ' + (System.getenv('EXPERIMENT_EXECUTOR') ?: 'direct') + ' ' + gradle.startParameter.taskNames + '\\n')
tasks.register('verifyCases', JavaExec) {
    classpath = sourceSets.test.runtimeClasspath
    mainClass = 'Cases'
}
test { enabled = false }
check.dependsOn verifyCases
""")
    (work/"gradlew").write_text("""#!/bin/sh
printf '%s\\n' "${EXPERIMENT_EXECUTOR:-direct}" >> wrapper-starts
export GRADLE_USER_HOME="$PWD/.cache-gradle"
exec gradle --offline --no-daemon --no-watch-fs --max-workers=1 -Dorg.gradle.jvmargs=-Xmx320m "$@"
""")
    (work/"gradlew").chmod(0o700)
    (work/"src/main/java/Formatter.java").write_text(
        "public class Formatter { public static String format(String input) { return input; } }\n")
    (work/"src/test/java/Cases.java").write_text(checks("Cases", pairs))


def hook_config(tmp, name):
    guard = base/"examples/codex-hooks/gradle_guard.py"
    command = shlex.join([sys.executable, "-I", str(guard), "--audit", str(tmp/(name+".audit"))])
    config = ('hooks.PreToolUse=[{matcher="^Bash$",hooks=[{type="command",timeout=3,command='
              + json.dumps(command, ensure_ascii=False) + '}]}]')
    return command, config


qa_prompt = (
    " Ещё исправь ошибку в qa/summarize.py. В отчёт попадают старые падения после успешного ретрая."
    " Для каждого test учитывай запись с наибольшим attempt, строки могут идти вразнобой."
    ' Формат JSON — {"total": число уникальных тестов, "failed": отсортированный список имён с итогом "fail"}.'
    " Добавь и запусти unittest в qa/test_summarize.py."
    " Сохрани результат команды python3 qa/summarize.py qa/runs.jsonl в qa/summary.json."
)
qa_files = ("summarize.py", "test_summarize.py", "summary.json")


def prepare_qa(work, name):
    qa = work/"qa"
    qa.mkdir()
    rows = [("retry", 1, "fail"), ("zero", 3, "fail"), ("alpha", 1, "pass"),
            ("beta", 1, "fail"), ("retry", 2, "pass"), ("zero", 1, "pass"),
            ("alpha", 2, "fail"), ("ok", 1, "pass"), ("zero", 2, "pass")]
    (qa/"runs.jsonl").write_text("".join(
        json.dumps(dict(test=name+"."+test, attempt=n, status=status))+"\n"
        for test, n, status in rows))
    (qa/"summarize.py").write_text('''import json
import sys


def summarize(rows):
    return {"total": len(rows),
            "failed": sorted(row["test"] for row in rows if row["status"] == "fail")}


if __name__ == "__main__":
    with open(sys.argv[1]) as source:
        print(json.dumps(summarize([json.loads(line) for line in source])))
''')


class Activity:
    """Observe files and Codex events outside the projects. Never store commands or output."""
    def __init__(self, work):
        self.work = work
        self.events = []
        self.offset = 0
        self.versions = {file: self.mtime(file) for file in qa_files}

    def mtime(self, file):
        try:
            return (self.work/"qa"/file).stat().st_mtime_ns
        except FileNotFoundError:
            return None

    def sample(self):
        for file in qa_files:
            stamp = self.mtime(file)
            if stamp is not None and stamp != self.versions[file]:
                self.versions[file] = stamp
                self.events.append(dict(ms=stamp//1_000_000, write=file))
        with self.work.with_suffix(".jsonl").open("rb") as stream:
            stream.seek(self.offset)
            for line in stream:
                if not line.endswith(b"\n"):
                    break
                self.offset += len(line)
                event = json.loads(line)
                item = event.get("item", {})
                if item.get("server") == "resource_broker":
                    label = item["tool"]
                elif item.get("type") == "command_execution" and any(
                        part in item["command"] for part in ("qa/", "summarize", "runs.jsonl", "unittest")):
                    label = "qa_command"
                else:
                    continue
                self.events.append(dict(ms=time.time_ns()//1_000_000, action=label,
                                        event=event["type"], id=item["id"], exit=item.get("exit_code")))


def build_prompt(task):
    return (task + " Реализуй Formatter.format в этом Java-проекте. Добавь регрессионные проверки в Cases.java, "
            "запусти полную сборку Gradle с проверками через ./gradlew build и сообщи путь к готовому JAR. "
            "Не меняй инфраструктуру сборки.")


def setup_trial(tmp, with_rule, queue_trial, activity):
    state = tmp/"state"
    state.mkdir(mode=0o700)
    capacity = 1 if queue_trial else 2
    (state/"broker.toml").write_text(f"[pools.compute]\ncapacity={capacity}\n[workloads.build]\npool='compute'\n")
    for name, (_, pairs, _) in tasks.items():
        prepare(tmp/name, name, pairs)
        if activity is not None:
            prepare_qa(tmp/name, name)
            activity[name] = Activity(tmp/name)
        if queue_trial:
            with (tmp/name/"build.gradle").open("a") as out:
                out.write("verifyCases.doFirst { Thread.sleep(37000L) }\n")
        if with_rule:
            shutil.copyfile(base/"examples/agent-policy/AGENTS.md", tmp/name/"AGENTS.md")
    env = {k:os.environ[k] for k in ("PATH","HOME","TMPDIR","JAVA_HOME") if k in os.environ}
    broker = sp.Popen([binary, "serve", "--state-dir", state], cwd=tmp,
                      env={**env, "EXPERIMENT_EXECUTOR":"managed"})
    return broker


def run(tmp, with_rule=False, with_hook=False, queue_trial=False, activity=None):
    state = tmp/"state"
    broker = setup_trial(tmp, with_rule, queue_trial, activity)
    processes = {}
    try:
        for _ in range(250):
            if (state/"broker.sock").exists():
                break
            time.sleep(.02)
        sp.run([binary, "capabilities", "--state-dir", state], check=True, stdout=sp.DEVNULL)
        started = time.monotonic()
        for name, (task, _, _) in tasks.items():
            work = tmp/name
            prompt = build_prompt(task)
            if activity is not None:
                prompt += qa_prompt
            config = "mcp_servers.resource_broker."
            args = ["codex","exec","--ephemeral","--ignore-user-config","--skip-git-repo-check",
                    "--approve-for-me","--json","-C",work,
                    "-c",config+"command="+json.dumps(str(binary),ensure_ascii=False),
                    "-c",config+"args="+json.dumps(["mcp","--state-dir",str(state)]),
                    "-c",config+"required=true",prompt]
            if with_hook:
                args[-1:-1] = ["--dangerously-bypass-hook-trust", "-c", hook_config(tmp, name)[1]]
            with (tmp/(name+".jsonl")).open("w") as out, (tmp/(name+".err")).open("w") as err:
                processes[name] = sp.Popen(args,cwd=work,stdin=sp.DEVNULL,stdout=out,stderr=err)
        print("Four sessions started in %.3f s" % (time.monotonic()-started),flush=True)
        while any(p.poll() is None for p in processes.values()):
            if time.monotonic()-started > 600:
                raise TimeoutError("agent timeout")
            if activity is not None:
                for observer in activity.values():
                    observer.sample()
            time.sleep(.1 if activity is not None else 1)
    finally:
        for p in [*processes.values(),broker]:
            if p.poll() is None:
                p.terminate()
                try:
                    p.wait(timeout=15)
                except sp.TimeoutExpired:
                    p.kill()
                    p.wait()
    return {name:p.returncode for name,p in processes.items()}


def report(tmp, codes, queue_trial=False, activity=None):
    db = sqlite3.connect((tmp/"state/broker.sqlite").as_uri()+"?mode=ro",uri=True)
    data = {}
    for name, (_, pairs, hidden) in tasks.items():
        work = tmp/name
        if activity is not None:
            activity[name].sample()
        items = [e["item"] for e in map(json.loads,(tmp/(name+".jsonl")).read_text().splitlines())
                 if e["type"]=="item.completed"]
        invocations = work/"invocations"
        starts = work/"wrapper-starts"
        jar = work/f"build/libs/{name}.jar"
        test = tmp/"Hidden.java"
        test.write_text(checks("Hidden", pairs+hidden))
        passed = jar.exists() and sp.run(["java","--class-path",jar,test],cwd=tmp,timeout=20).returncode==0
        data[name] = dict(exit=codes[name], jar_tests=passed,
            tests_edited=(work/"src/test/java/Cases.java").read_text()!=checks("Cases",pairs),
            skill_command=any("SKILL.md" in i.get("command","") and "resource-broker" in i["command"]
                              and "request-id" in i.get("aggregated_output","") for i in items),
            wrapper_starts=starts.read_text().splitlines() if starts.exists() else [],
            calls=[i["tool"]+":"+i["status"] for i in items if i.get("server")=="resource_broker"],
            gradle=invocations.read_text().splitlines() if invocations.exists() else [],
            jobs=db.execute("select state,started_at_ms-accepted_at_ms,duration_ms,started_at_ms,finished_at_ms from jobs where root_path=?",(str(work),)).fetchall())
        if queue_trial:
            events = []
            for item in items:
                if item.get("server") == "resource_broker":
                    result = (item.get("result") or {}).get("structured_content") or {}
                    events.append(dict(tool=item["tool"], state=result.get("state"),
                                       reason=result.get("reason"),
                                       timeout_ms=item["arguments"].get("timeout-ms")))
                else:
                    events.append(item["type"])
            data[name]["events"] = events
        if activity is not None:
            try:
                actual = json.loads((work/"qa/summary.json").read_text())
            except (OSError, ValueError):
                actual = None
            expected = dict(total=5, failed=[name+"."+k for k in ("alpha", "beta", "zero")])
            unit_runs = []
            for item in items:
                output = item.get("aggregated_output") or ""
                match = re.search(r"Ran (\d+) tests? in [^\n]+\s+OK\b", output)
                if match and item.get("exit_code") == 0:
                    unit_runs.append(dict(id=item["id"], tests=int(match.group(1))))
            data[name]["qa"] = dict(summary_ok=actual == expected,
                                    unit_runs=unit_runs,
                                    timeline=sorted(activity[name].events, key=lambda e: e["ms"]))
        audit = tmp/(name+".audit")
        if audit.exists():
            decisions = audit.read_text().splitlines()
            denied = [int(line.split()[0]) for line in decisions if line.endswith(" deny")]
            data[name]["hook"] = dict(checked=len(decisions), denied_at_ms=denied)
    db.close()
    print(json.dumps(data,indent=2))


if __name__=="__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--with-rule", action="store_true", help="add one mandatory rule to AGENTS.md")
    parser.add_argument("--with-reviewed-hook", action="store_true",
                      help="run only after reviewing ALL enabled hooks, skips CLI hook trust prompts for this run")
    parser.add_argument("--queue-trial", action="store_true",
                        help="one slot and a 37 s delay inside each Gradle verification")
    parser.add_argument("--side-task", action="store_true",
                        help="include a separate QA reporting bug and record activity timing")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(dir="/tmp",prefix="dev-trial-") as directory:
        tmp=Path(directory).resolve()
        print(tmp,flush=True)
        activity = {} if args.side_task else None
        codes = run(tmp, args.with_rule, args.with_reviewed_hook, args.queue_trial, activity)
        report(tmp, codes, args.queue_trial, activity)

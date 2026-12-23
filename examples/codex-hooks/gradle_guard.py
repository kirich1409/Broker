"""Optional Codex PreToolUse reminder for common literal Gradle invocations."""
import json
import os
from pathlib import Path
import re
import shlex
import sys
import time


def direct(command, depth=0):
    # Inspect lines separately so a command following a heredoc is visible.
    for line in command.replace("\\\n", "").splitlines():
        lexer = shlex.shlex(line, posix=True, punctuation_chars=";&|()")
        lexer.whitespace_split = True
        first = True
        try:
            tokens = list(lexer)
        except ValueError:
            continue
        for n, token in enumerate(tokens):
            if re.fullmatch(r"[;&|()]+", token):
                first = True
                continue
            if not first:
                continue
            if re.match(r"[a-zA-Z_]\w*=", token) or token in ("!", "then", "do", "if"):
                continue
            name = os.path.basename(token)
            if name in ("env", "exec", "command", "time", "rtk", "bypass"):
                continue
            if name in ("gradle", "gradlew"):
                return True
            if name in ("sh", "bash", "zsh") and depth < 3:
                args = tokens[n+1:]
                if args and os.path.basename(args[0]) == "gradlew":
                    return True
                if len(args) >= 2 and re.fullmatch("-[a-zA-Z]*c", args[0]) and direct(args[1], depth+1):
                    return True
            first = False
    return False


if __name__ == "__main__":
    event = json.load(sys.stdin)
    if sys.argv[1:] == ["--project-only"]:
        cwd = Path(event.get("cwd") or os.getcwd()).resolve()
        if not any((d/".agents/skills/resource-broker/SKILL.md").is_file()
                   for d in (cwd, *cwd.parents) if d != Path.home().resolve()):
            sys.exit(0)
    deny = (event.get("hook_event_name") == "PreToolUse" and event.get("tool_name") == "Bash"
            and direct(event["tool_input"]["command"]))
    if len(sys.argv) == 3 and sys.argv[1] == "--audit":
        with open(sys.argv[2], "a") as out:
            print(time.time_ns() // 1000000, "deny" if deny else "pass", file=out)
    if deny:
        print(json.dumps({"hookSpecificOutput": {
            "hookEventName": "PreToolUse",
            "permissionDecision": "deny",
            "permissionDecisionReason": "Запусти Gradle через Resource Broker, класс build. См. .agents/skills/resource-broker/SKILL.md. Остальные команды выполни отдельно."
        }}, ensure_ascii=False))

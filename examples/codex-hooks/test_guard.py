"""Feed simulated Codex events to the guard without running any builds."""
import json
from pathlib import Path
import subprocess
import sys
import unittest
import tempfile


class GuardTest(unittest.TestCase):
    def blocked(self, command, tool="Bash"):
        payload = dict(hook_event_name="PreToolUse", tool_name=tool, tool_input={"command": command})
        out = subprocess.check_output([sys.executable, Path(__file__).with_name("gradle_guard.py")],
                                      input=json.dumps(payload), text=True)
        return bool(out) and json.loads(out)["hookSpecificOutput"]["permissionDecision"] == "deny"

    def test_project_only(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            marker = root/".agents/skills/resource-broker/SKILL.md"
            command = [sys.executable, Path(__file__).with_name("gradle_guard.py"), "--project-only"]
            event = dict(hook_event_name="PreToolUse", tool_name="Bash", cwd=str(root/"app"),
                         tool_input={"command": "./gradlew build"})
            def check():
                return subprocess.check_output(command, input=json.dumps(event), text=True)
            self.assertFalse(check())
            marker.parent.mkdir(parents=True)
            marker.touch()
            self.assertIn("deny", check())

    def test_denied(self):
        for command in ("./gradlew build", "cat > Cases.java <<'EOF'\nclass Cases {}\nEOF\n./gradlew build && ls build/libs",
                        "cd app && ./gradlew test", "env JAVA_HOME=/jdk gradle build",
                        "zsh -lc './gradlew build'", "sh gradlew check"):
            with self.subTest(command=command):
                self.assertTrue(self.blocked(command))

    def test_pass(self):
        for command in ("cat gradlew", "command -v gradle", "git status", "echo './gradlew build'",
                        "broker run build --root . -- ./gradlew build"):
            with self.subTest(command=command):
                self.assertFalse(self.blocked(command))
        self.assertFalse(self.blocked("./gradlew build", "mcp__resource_broker__submit"))


if __name__ == "__main__":
    unittest.main()

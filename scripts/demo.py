"""Disposable local demo of the real CLI, scheduler, vault and providers."""
import argparse
import json
from pathlib import Path
import shutil
import signal
import subprocess as sp
import tempfile
import time

base = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser()
parser.add_argument("--broker", type=Path, default=base / "broker")
parser.add_argument("--check", action="store_true", help="short verification, exit automatically")
args = parser.parse_args()
binary = args.broker.resolve()


def cli(action, key=None, *options):
    argv = [binary, action, *([key] if key else []), "--state-dir", state, *options]
    proc = sp.run(argv, capture_output=True, text=True, timeout=15)
    if proc.returncode:
        raise RuntimeError(f"{action} failed ({proc.returncode}) {proc.stderr.strip()}")
    return json.loads(proc.stdout)


def wait(key, goal):
    while True:
        status = cli("wait", key, "--json", "--timeout", "5s")
        if status["state"] == goal:
            return status
        if status["state"] not in ("queued", "starting", "running", "publishing", "releasing"):
            raise RuntimeError(f"{key} — {status['state']}, {status.get('reason')}")


def submit(kind, name, seconds, extra=(), script=":"):
    delay = 0.8 if args.check else seconds
    return cli("submit", kind, "--json", "--task-id", name, "--root", project, *extra,
               "--", "/bin/sh", "-ec", f"sleep {delay}\n{script}")


def stop(p):
    if p is not None and p.poll() is None:
        p.terminate()
        p.wait(timeout=15)


def demo():
    panel = None
    broker = sp.Popen([binary, "serve", "--state-dir", state], cwd=base, start_new_session=True)
    try:
        for _ in range(250):
            if (state / "broker.sock").exists():
                break
            if broker.poll() is not None:
                raise RuntimeError("Не удалось запустить брокер")
            time.sleep(.02)
        offer = cli("acquire", None, "--type", "phone", "--task-id", "Проверка устройства")
        if offer["state"] != "offered":
            raise RuntimeError("Для демо нужны python3 и node в PATH")
        ticket = state / "ticket.json"
        ticket.touch(mode=0o600)
        grant = cli("confirm", offer["acquire-id"])
        if not grant.get("lease-id"):
            raise RuntimeError("Демонстрационное устройство недоступно")
        ticket.write_text(json.dumps(grant))
        first = submit("build", "Приложение · сборка", 15, ("--artifact", "result.txt"),
                       "echo 'Готово' > result.txt")
        video = submit("video", "Видео · превью", 22)
        test = submit("build", "Приложение · проверка", 12, ("--lease-file", ticket),
                      'test -n "$BROKER_TARGETS" && grep Готово result.txt')
        last = submit("video", "Видео · экспорт", 10)
        if args.check:
            assert test.get("reason") == "workspace_busy" and last.get("reason") == "pool_full"
        panel = sp.Popen([binary, "web", "--state-dir", state], text=True,
                         stdout=sp.PIPE, start_new_session=True)
        link = panel.stdout.readline().strip()
        if "#access=" not in link:
            raise RuntimeError("Панель не запустилась")
        if not args.check:
            print("Откройте одноразовую ссылку в браузере\n" + link, flush=True)
            print("Два слота, четыре команды и тестовое устройство. Для выхода нажмите Ctrl+C.", flush=True)
        result = wait(first["job-id"], "succeeded")
        dest = state / "copy.txt"
        cli("artifact", result["artifacts"][0]["artifact-id"], "--out", dest)
        assert dest.read_text().strip() == "Готово"
        wait(test["job-id"], "succeeded")
        cli("release", None, "--lease-file", ticket)
        wait(offer["acquire-id"], "released")
        for r in (video, last):
            wait(r["job-id"], "succeeded")
        print("Четыре команды выполнены, артефакт проверен, аренда возвращена.", flush=True)
        if not args.check:
            print("Вкладка «История» показывает результаты. Изменения настроек останутся в демо до выхода.", flush=True)
            panel.wait()
    finally:
        try:
            stop(panel)
        finally:
            stop(broker)


def interrupt(signum, frame):
    raise KeyboardInterrupt


signal.signal(signal.SIGTERM, interrupt)
with tempfile.TemporaryDirectory(dir="/tmp", prefix="rb-demo-") as tmp:
    state = Path(tmp)
    project = state / "project"
    project.mkdir()
    shutil.copyfile(base / "examples/broker.toml", state / "broker.toml")
    try:
        demo()
    except KeyboardInterrupt:
        print("\nДемонстрация остановлена.")
